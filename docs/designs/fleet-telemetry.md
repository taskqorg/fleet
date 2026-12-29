# Fleet telemetry: one span per operation, problems found from spans

*   **Author:** Alex Kirs
*   **Status:** Proposed
*   **Date:** 2026-11-11
*   **Linked design:** [system management](fleet-system-management.md). This document owns spans, the rules pass and the read half of the System screen. System management owns the audit journal, problems as questions and the action half of the screen. Shared parts are designed once, in the section named in [Shared parts](#shared-parts).

--------------------------------------------------------------------------------

## Overview

Every Fleet service and host records each unit of work it does as one `span` row in ClickHouse, always on. A rules pass in the coordinator reads the spans every minute. When a rule fires, the owner or the project director gets one needs-you question, which closes itself when the rule stops firing. People, the PM agent and the System screen read the same spans through coordinator operations.

The design copies proven patterns and names: wide structured events per operation (Honeycomb), the OpenTelemetry (OTel) trace and span model with its semantic convention attribute names, W3C `traceparent`, RED (rate, errors, duration) for services and USE (utilization, saturation, errors) for hosts, multi-window burn-rate alerts (Google SRE workbook), exemplars, and Alertmanager-style grouping. It uses the Go standard library and no OTel SDK.

### Terms

*   **Span:** one row for one unit of timed work: an HTTP request, a pass, an outbound call, a model call, a heartbeat. Fields are in [Record model](#1-record-model).
*   **Trace:** all spans that share a `trace_id`; they form a tree by `parent_span_id`.
*   **Operation:** the pair `(service, name)`, for example `(coordinator, GET /api/tasks)`. Rates, error ratios and percentiles are computed per operation.
*   **Pass:** a periodic loop in a service (dispatch, reconcile, placement, update check, the rules pass itself).
*   **Rule:** one embedded SQL query that returns rows `(subject, value, baseline, exemplars, host_id, store_id, project_id)`; the last three drive grouping and the recipient. A returned row is a finding.
*   **Finding:** one rule firing for one subject, with up to five exemplar `trace_id`s. Findings are listed by `telemetry_findings`.
*   **Problem:** a finding (or a direct signal such as a refused insert) turned into a problem with a `cause` key and a bot owner; it is not a question. Problems are owned by [system management, Problems](fleet-system-management.md#problems-anomalies-with-a-bot-owner).
*   **Audit journal:** durable Postgres record of who changed what. It is not telemetry. See [Spans and the journal](#7-spans-and-the-audit-journal).

## The Problem

Fleet records almost nothing about its own work. The Go code uses stdlib `log` in eight coordinator files with about 15 `log.Printf` calls; the executor and gateway log nothing structured. There is no request timing, no outcome count, no ClickHouse client. The [data foundation §4](fleet-data-foundation.md#4-clickhouse-events-spans-measurements) plans ClickHouse tables for executions only (Phase 4, not built). Coordinator routes, passes, dispatch decisions, gateway calls and host health have no planned record. The gateway writes a local spool file (`<state>/spool/<day>.jsonl`) that nothing ships.

The result: when Fleet is slow, a host goes quiet, a provider fails or a run costs more than usual, nobody learns about it until a person notices, and then the answer is in shell logs on three hosts. [fleet.md R5](../../fleet.md#principles) asks for every component and operation instrumented with queryable history; nothing meets it today.

## Goals

1.  One span shape for coordinator, executor, gateway and harness, with the columns of [Record model](#1-record-model).
2.  Trace context across every hop in the [hop table](#3-trace-context), so one trace runs from dispatch to a harness tool call.
3.  Always-on capture of work in [What is recorded](#2-what-is-recorded). Go runtime profiling uses the sampling described under [Go profiles](#go-profiles).
4.  Telemetry never blocks or fails a request: with ClickHouse stopped, every request still succeeds and the spans wait on disk until it answers.
5.  Stage 1 rules (absence, stuck, error spike, unknown) open one needs-you question per cause and close it when the cause clears.
6.  Operations `telemetry_summary`, `telemetry_query`, `telemetry_trace`, `telemetry_findings` for the app and the PM agent, under the data foundation permission model. `telemetry_query` answers [questions about the past](#questions-about-the-past) over any stored time.
7.  The read half of the System screen: services with RED and version, hosts with heartbeat age and USE readings, open findings, trace view.

## Non-Goals

*   OpenTelemetry SDK or Collector ([data foundation A12](fleet-data-foundation.md#a12-an-opentelemetry-collector-on-every-host-writing-to-clickhouse) rejected the collector).
*   Prometheus or any second metrics store.
*   ML anomaly detection, a separate alert service, an external watchdog.
*   Sampling of operation spans.
*   Content in telemetry: no prompts, task text, model output, file contents, host paths or secrets.
*   Free SQL text from people or agents. Free questions go through the fields of [`telemetry_query`](#questions-about-the-past).
*   Compatibility with specq, CoreQ, AssetQ or DashQ stores (prototypes, inputs only).
*   One span per Postgres query.

## Critical User Journeys (CUJs)

### CUJ 1: A host goes quiet

*   **Given:** the Windows/WSL executor sends a heartbeat span every minute.
*   **When:** no heartbeat arrives for 3 minutes.
*   **Then:** the owner gets one needs-you question "Host windows-wsl: no heartbeat since 14:02", with the last heartbeat's readings. Error-spike findings for executions on that host fold into the same question. When heartbeats resume, the question is withdrawn.

### CUJ 2: A provider starts failing

*   **Given:** the gateway records one `client` span per provider call.
*   **When:** more than 50% of calls to one provider fail over 5 minutes, with at least 10 calls.
*   **Then:** one problem per provider (`problem:error-spike:gateway.call:<connection>`), with up to five exemplar traces, owned by the system duty bot, which reads the traces and fixes or escalates it.

### CUJ 3: Why was this task slow

*   **Given:** a task ran on the owner's Mac.
*   **When:** the director opens the task's trace from the task view.
*   **Then:** `telemetry_trace` returns one tree: the dispatch pass span, the executor command span, the harness turns, model calls and tool calls, each with duration and outcome.

### CUJ 4: ClickHouse is down

*   **Given:** ClickHouse refuses connections.
*   **When:** 3 insert attempts in a row fail.
*   **Then:** requests succeed and hosts get their usual reply. The spans wait in the [store on the coordinator's disk](#store-on-the-coordinators-disk). The coordinator opens `problem:telemetry:clickhouse` in Postgres directly, without a ClickHouse query; its text says that the spans are waiting. When ClickHouse answers, everything that waited is stored, one `check` span `telemetry.recovered` carries the number of spans lost meanwhile (normally 0), and the Problem closes.

### CUJ 5: The PM looks at its director's projects

*   **Given:** a member's PM agent with `fleetOperations`.
*   **When:** it calls `telemetry_summary {window: "1h"}`.
*   **Then:** the reply holds operations of that member's projects only. System spans (no `project_id`) are left out because the member is not the owner.

## Technical Plan (Architecture)

```text
 executor ──spans file──▶ POST /api/hosts/spans ─┐
 gateway  ──spool──────▶ POST /api/hosts/spans ─┤         ClickHouse
 harness  ──OTLP JSON──▶ executor ─────────┘           span (MergeTree)
 coordinator obs ─────────── batched INSERT ──────────▶  span_minute (stage 2)
                                                          │
 rules pass (1/min) ◀─────────── SELECT ──────────────────┘
      │ findings
      ▼
 problems (cause questions, Postgres)  ──▶ needs-you list, System screen
 telemetry_* ops ◀──── app, PM agent
```

### 1. Record model

One unit of timed work is one `span` row. Rates, error ratios and percentiles come from spans at read time; no separate metric series exist.

| Column | Type | Meaning |
|---|---|---|
| `trace_id`, `span_id`, `parent_span_id` | `FixedString(32)`, `FixedString(16)`, `FixedString(16)` | W3C ids as lower-case hex; root has empty parent |
| `service` | `LowCardinality(String)` | `coordinator`, `executor`, `gateway`, `publisher`, `fleet-update`, `fleet-backup`, `harness:<name>` |
| `host_id`, `version` | `LowCardinality(String)` | where it ran and the release version |
| `name` | `LowCardinality(String)` | operation name, see naming rules |
| `kind` | `Enum8` | `server` (handles an incoming request), `client` (outbound call), `internal` (work inside a service), `pass` (one run of a periodic loop), `check` (a reading: heartbeat, store probe, recovered drop count) |
| `start`, `duration_ns` | `DateTime64(6)`, `UInt64` | |
| `outcome` | `Enum8` | `ok`, `error`, `refused`, `cancelled` |
| `error_class` | `LowCardinality(String)` | short stable code; empty when ok |
| `actor` | `String` | person email, `agent:<execution_id>` or `fleet` |
| `project_id`, `task_id`, `execution_id`, `experiment_id`, `account_id` | `Nullable(String)` | copied from context, never joined |
| `tokens_in`, `tokens_out`, `tokens_cache_read`, `tokens_cache_write` | `Nullable(UInt64)` | model calls |
| `units`, `unit_kind` | `Nullable(Float64)`, `LowCardinality(String)` | gateway cost units, credits |
| `bytes`, `items`, `retries` | `Nullable(UInt64)` | |
| `pg_calls`, `pg_ms` | `Nullable(UInt32)`, `Nullable(Float32)` | database statements under the span, see [Programs and doors](#programs-and-doors) |
| `load1`, `mem_free`, `disk_free`, `store_free` | `Nullable(Float64)` | `check` spans only |
| `cpu_seconds`, `rss_bytes`, `peak_rss_bytes`, `open_files` | `Nullable(Float64)`, `Nullable(UInt64)`, `Nullable(UInt64)`, `Nullable(UInt32)` | `process.reading` spans (CPU since last beat, RSS, open files) and execution spans (CPU and peak memory of the harness process tree) |
| `attrs` | `Map(LowCardinality(String), String)` | everything else |

Rules for the values:

*   **Names are stable and low-cardinality.** HTTP spans use the route pattern (`GET /api/tasks/{id}`), never the raw path. Passes use `pass.<name>` (`pass.dispatch`). Outbound calls use `<system>.<call>` (`clickhouse.insert`, `garage.put`, `github.pr`, `gateway.call`). A renamed operation starts a new series.
*   **Task lifecycle phases.** When coordinator span storage and the pass trace are available, `pass.task-lifecycle-audit` records elapsed-time child spans `task-lifecycle.terminal-link-backlog`, `blockers`, `automatic-deadlines`, `liveness`, `work-stalls`, `wake-reconciliation`, `closed-conversations`, `design-pictures`, and `run-budgets` (each prefixed `task-lifecycle.`). They carry no phase payload or error details. The backlog still gates the other phases; those phases run in order even after a phase error. Each phase duration includes its work and waits. The `run-budgets` phase also records `fleet.task_lifecycle.global_hold_ns` and `fleet.task_lifecycle.global_hold_count` as the sum and number of successful GLOBAL transaction attempts, including holds shorter than one second. Each interval runs from the coordinator observing lock acquisition to observing successful transaction settlement. It excludes admission and acquisition waits and subsequent hooks. Acquisition times before the server response and release times inside PostgreSQL are not observable from this interval. `fleet.task_lifecycle.global_hold_unknown` counts acquired attempts for which Store returned an error, including callback errors returned after rollback. A nonzero unknown count leaves the total for all holds incomplete. Queue and lock acquisition waits remain separate spans. With tracing unavailable, the pass executes without these child spans. In the existing Store journal line for a GLOBAL lock held longer than one second, a task lifecycle audit write includes the static phase name as `audit_phase`. This field is available with or without tracing. Other Store hold records omit the field.
*   **Work-stall lock timing.** The existing GLOBAL journal line for a work-stalls hold longer than one second includes `stall_branch` (`signal`, `system`, or `advance`) and `stall_timing` for that physical transaction attempt. For `complete` timing, `stall_signal_reads` and `stall_signal_ns` count and time all single-task signal queries during the callback, including the work-stall decision and handoff expiry rechecks. For the same attempt, `stall_other_work_ns` covers the remaining elapsed time from observed DISPATCH acquisition through callback return, `stall_settlement_ns` spans callback return until Store observes the transaction attempt return, and `stall_global_to_dispatch_ns` covers the interval between observed acquisitions. The intervals partition the observed GLOBAL hold. The initial read-only sweep is outside these timings. `complete` means the client-side timing boundaries were observed. The transaction outcome is separate and can remain ambiguous after a commit error. `unknown` omits the numeric fields when a boundary is missing or inconsistent. The added fields carry fixed labels and numbers. The existing DISPATCH journal line remains separate.
*   **Queue hold spans.** Each hold of the GLOBAL or DISPATCH queue (and of the connections import queue) behind which somebody waited is one `tx.queue-hold.global`, `tx.queue-hold.dispatch` or `connections.ingest.queue-hold` span: its duration is the hold, and `fleet.queue.holder` names the operation that held. To find the writes that block, group these spans by holder and read the sum and the maximum of their durations. A hold that nobody waited behind has no span.
*   **Static asset latency.** The existing coordinator server span for `GET /assets/` (also used by HEAD) records `fleet.assets.before_handler_us` from span start through entry to the asset handler, including update admission and routing. `fleet.assets.handler_us` covers the handler, including `fleet.assets.pool_read_us` for the shared UI pool's full file read when attempted and `fleet.assets.write_us` for the sum of response header and body calls to the underlying Go HTTP writer. `fleet.assets.source` is `pool` after a successful pool read or `bundled` when the bundled file server handles the request, including misses. Subtract the reached read and write times from handler time to see the remaining work, including bundled filesystem access and HTTP file serving. Subtract the pre-handler and handler times from the root duration to see remaining middleware and span bookkeeping. These elapsed times include any pause during each interval. The writer time ends when the server's calls return and can include buffered writes. The attributes carry only durations and fixed labels. For a slow trace, compare the intervals with neighboring server spans and the same host's [Go profiles](#go-profiles) to investigate shared contention. An interval alone cannot establish disk latency, client receipt, or the cause of a process-wide pause.
*   **Host route delivery.** Executor client spans and coordinator server spans use the host route as their name, so `telemetry_summary` shows volume, median and p95 for each service and route, including successful requests. Coordinator spans retain the native operation name in `fleet.operation` when available. The executor reports span-upload latency buckets on `host.heartbeat` to avoid generating a span for each telemetry upload. The executor sends the span batch gzip-compressed (`Content-Encoding: gzip`): for a far host the wait for the body was most of the request. The 1 MiB cap holds for the sent bytes and for what they unpack to, and `fleet.body_bytes` counts the sent bytes. After a 400 that does not refuse the batch, the next attempt goes as plain JSON, so a coordinator from before this still takes it. The coordinator server span of `POST /api/hosts/spans` names the sender in `fleet.sender_host` (its `host_id` is the coordinator's) and records `fleet.body_read_ms` (waiting for the body's bytes), `fleet.body_bytes`, `fleet.spans`, `fleet.decode_ms` (body received to handler), `fleet.handle_ms` (the handler) and `fleet.store_ms` (the write to the disk store, part of `handle_ms`). A refused or stalled body has the first three.
*   **Artifact reservations.** On the coordinator server span for `POST /api/hosts/artifacts/reserve`, record the execution and its project from the execution record after verifying ownership by the authenticated host. Leave the project unset for a projectless execution. A failed ownership check leaves both fields unset. For HTTP 409, record `fleet.reserve_refusal` as `no_store` when no eligible store is reachable for a new or reopened reservation, `purged` when content was purged, `id_conflict` when the ID belongs to another execution, `role_conflict` or `identity_changed` when a retry differs from its reservation, `task_accepted` for a required file or a blocked diagnostic after the task accepted its result, `task_binding_changed` when the run's task changed, `diagnostic_not_live` for a blocked diagnostic of an ended run, or `outcome_unknown` when an earlier store request has no known outcome and the store of that attempt did not answer for its upload sessions or is not recorded. For HTTP 503 record the same attribute as `in_progress` while another initiation holds the claim, `changed` when the reservation changed under the request, or `awaiting_verification` while the stored bytes wait for their check. Use only these fixed values. Keep the existing HTTP status, span outcome and upload retry behavior. A reserve that fails with 500 records `fleet.reserve_failed_step` as `prepare`, `reopen`, `claim`, `store_create` or `write`, and logs the error with the artifact and execution, also when the caller has left and the route answers 499.
*   **Store reachability.** Record `store.probe` on each executor cache refresh. Its trace ID identifies the result reused by subsequent polls. The fixed results are `http_reply`, `timeout`, `transport_error` and `missing_endpoint`. The probe's anonymous GET of the local store endpoint has no client span of its own: the store's 403 to it is a normal `http_reply`. For an authenticated poll, retain `store.report` per valid store ID before any observation reads or admission waits. A poll reusing the preceding probe ID on that host emits a new report only when it flushes. Legacy and multi-store polls carry arrival evidence for each valid report without a probe ID. The report's start marks decoded poll arrival. Its HTTP poll span records settlement as `debounced`, `superseded`, `failed`, `unchanged` or `committed`. Probe identity has no effect on debounce or persisted host observations. The dedicated startup store report route also records arrival before its write waits. Those reports carry no cached probe ID.
*   **Startup store report latency.** On the existing coordinator span for `POST /api/hosts/stores/report`, fixed `fleet.store_report.*_us` attributes record local elapsed microseconds. `auth_us` includes `roster_us`. `body_us` covers body reading and the existing JSON and host identity checks, including `body_read_us` spent in reader calls and `body_parse_us` spent outside them. `decode_us` covers checked decoding. `write_us` includes Store write admission, observation and transaction settlement. Only reached stages have timings, and `fleet.sender_host` comes from the authenticated host. The existing `store.commit` on the same trace confirms a changed row committed. A successful request can leave a row unchanged.
*   **Startup store report sender.** The existing executor client span uses that trace and records `fleet.store_report.{got_conn,wrote_headers,wrote_request,first_response_byte}_us`, elapsed from the start of the local post. Each milestone records the first corresponding HTTP transport callback for connection acquisition, header writing, successful request writing or first response byte. They can be absent on interrupted requests. A local write can be buffered and does not establish when bytes reached the coordinator. Compare local durations on the matching trace, without subtracting timestamps from different hosts. The timing fields carry no report values or credentials.
*   **Store commits.** After a poll, startup store report or stale sweep commits, record `store.commit` for each updated row with its store host, prior and resulting state, persisted freshness timestamp when present, and reason `positive_report`, `negative_report` or `stale_sweep`. The span starts after commit. Equal states indicate a refresh or capacity change. Registration can seed the freshness timestamp. Poll commits share the poll trace and carry the probe trace ID when supplied. Startup commits share the store report request trace. Sweep commits share the placement trace. The checks use a SHA-256 store key and existing span retention. The payload excludes endpoints, credentials, poll bodies and raw errors.
*   **Outbox delay.** The state rules use the latest host poll outbox observation. An oldest row aged five minutes or more opens one Problem per host with route, age, failed attempts and the latest classified error. A missing snapshot leaves an existing signal unconfirmed. A fresh observation below the threshold clears it through normal Problem reconciliation. A host diagnosis can also raise the same Problem if it observes a queued row older than one hour and no newer complete poll supersedes it. The same Problem names recently set-aside rows whose delivery timed out, including the observed route and row number.
*   **Attribute names follow OTel semantic conventions** where one exists: `http.route`, `http.response.status_code`, `server.address`, `db.operation.name`, `gen_ai.request.model`. Fleet attributes use the `fleet.` prefix.
*   **Outcome mapping.** HTTP: 2xx and 3xx are `ok`; 400, 401, 404, 423, 429 and marked 403 or 409 decisions are `refused`; other 4xx are `error` with `error_class` `http_4xx`; 5xx is `error` `http_5xx`. Client disconnect is `cancelled`, and so is a request to the coordinator that the executor ended itself, such as a poll cut by the host's own update. The coordinator maps from the HTTP status `writeError` writes; `HTTPError` gains a `reason` field (`limit`, `paused`, `grant`) that marks a 409 or 403 as `refused`; the gateway maps provider statuses the same way. The 503 with `Retry-After` that the coordinator answers while it drains for its own update is marked `refused` too; every other 5xx stays an `error`. `refused` (a decision by design: a limit, a paused host, a missing grant) never counts as an error.
*   **`error_class`** is one of a closed list kept in package `obs`: `timeout`, `auth`, `http_4xx`, `http_5xx`, `pg_conflict`, `pg`, `network`, `decode`, `panic`, `internal`. A new class is a code change. A failed database statement's row carries its SQLSTATE instead ([Statement meter](#statement-meter)).
*   **`fleet.error`** on an `error` span is the system's own text for the cause: how a program ended by a signal (`signal: killed`), a system call's error (`connection refused`), `no such host`, a timeout or a closed connection. Any other message can quote content and is not recorded here. A failed pass and a panic send their full message to [error tracking](fleet-error-tracking.md#3-server-errors), tagged with the `trace_id` of the span.
*   **Unknown is never zero.** A value not collected is NULL, with the reason in `attrs['missing.<field>']`.
*   **Metadata only.** Content stays in transcripts under [data foundation §3 and §5](fleet-data-foundation.md#5-executor-harness-adapters-outbox-and-redaction).

**Task chain.** `fleet_task_span`, a trigger on `task` and `task_delivery_result`, is the one place a task's history passes, and `fleet_execution_wait`, a trigger on `execution`, the one place a run's wait passes. Each hands each span to the coordinator through `wake_outbox` (channel `fleet_task_span`, sent only when the change commits), so a new write path or state needs no change here. Spans are kind `check`, service `coordinator`, in one trace per task:

*   `task.created`, then `task.<state>` when a state, wait reason or pause reason ends: start and end of that interval, `fleet.wait_reason`, `fleet.pause_reason`, `fleet.held_by`, `fleet.waited_on` (question codes with their addressee, or blocker task codes), `fleet.next_state` and `fleet.next_wait_reason`. `task.completed`, `task.failed` and `task.cancelled` are instants. The state a task is in now is not listed until it ends.
*   `task.delivery.<stage>`: an instant when the stored delivery proof changes stage (pull request, merge, installation), with `fleet.pr`, `fleet.merged_at` and `fleet.release`.
*   `task.run_wait`: the time a run of the task, or a review of it, stood in `preparing` under one `wait_reason` (`placement` covers hosts, limits and quota; `auth`, `permission`, `bot-paused`), also a pipeline step's run of the task's primary pipeline, with its execution id, `fleet.wait_reason`, `fleet.next_state` and `fleet.next_wait_reason`. `execution.wait_since` keeps the start; the same reason written again does not restart it.
*   A run is its `execution` span; `fleet.role` tells a review from the work.

An error inside either trigger is a PostgreSQL warning and loses the span; the task write goes on. No title, text, hold reason or error goes into these spans. `telemetry_trace {taskId}` (code or id) returns the chain in time order.

**Tables.** Data foundation keeps `event` (the ordered per-execution stream) and `measurement` (cost with `basis`, `connection_id`). `span` becomes the home of all timed work across all services, not only inside executions. `host_metric` is dropped: host and store readings are `check` spans. Data foundation §4 is amended in this change.

### 2. What is recorded

| Source | Spans |
|---|---|
| Coordinator HTTP | one `server` span per request, wrapper outside both route tables (registered operations and the trial table) |
| Coordinator operations | the same `server` span, `name` = operation name, `actor` set |
| Coordinator passes | one `pass` span per run with `items` and outcome; dispatch, reconcile, totals, placement, update check, rules, backup |
| Database statements | `check` spans once a minute, see [Statement meter](#statement-meter) |
| Route decisions | `internal` span `dispatch.route` per execution placed: host and subscription chosen in attrs; rejected candidate count in `items` (reasons per candidate: stage 2, in `event` rows) |
| Outbound calls | `client` span per ClickHouse, Garage, GitHub and provider call, via the `RoundTripper` wrapper |
| Executor | each command, execution start and end, each artifact upload, each failed poll; polls that carry work are recorded each |
| Execution event delivery | One `fleet.event.delivery` span per event request with a later queued agent tool or project operation observed in the same FIFO lane. The span links the batch head's opaque row fingerprint to the first such tool's existing `fleet.request` fingerprint. It records batch row count, HTTP duration and outcome, and whether the request held, retried, dequeued or set aside its rows. The request propagates the span when the tool is already known at send time. A tool observed only after the exchange still gets an executor span on its execution trace. Scans that send nothing emit no attempt span. |
| Project browser MCP | one `project-browser.call` executor span per forwarded tool reply. `bytes` counts the UTF-8 bytes of the adapter's JSON-RPC `result` or `error` value. The same count appears as `fleet.reply_bytes` in trace reads. The span records the tool name, explicit `includeText` request and execution attribution. An error reply that says `Action refused before dispatch` gives outcome `refused` with its reason code in `fleet.reason`; any other error reply gives `error`, with the reason code (such as `operation-timeout`) in `fleet.reason`. |
| Executor heartbeat | idle polls fold into one `check` span `host.heartbeat` per host per minute with load, memory, swap, [top CPU and RAM consumers](fleet-host-cleanup.md#5-readings), disk free of the data dir, worktree roots and releases dir, harness versions, reachable stores |
| Process readings | one `check` span `process.reading` per Fleet process per heartbeat, child of `host.heartbeat`, `attrs['fleet.process']` = `coordinator`, `gateway`, `executor`, `fleet-update`, `postgres`, `clickhouse`, `garage`, `cloudflared`: CPU seconds since the last beat, RSS, open files. See [Process readings](#process-readings) |
| Execution resources | the execution end span carries `cpu_seconds` and `peak_rss_bytes` of the harness process tree |
| Detached harness cleanup | When the worker observed stdout EOF and still reports cleanup unknown, the execution end span carries `fleet.worker.cleanup.stage` and `fleet.worker.cleanup.reason`. The worker keeps the first reason that made cleanup unknown, even if it was observed before EOF or a later check succeeded. The original start receipt joins on `fleet.command_id`, `execution_id` and `host_id`. |
| Gateway | `server` span per request, `client` span per provider call, `internal` span `gateway.snapshot-refresh` per new snapshot. A call's spans, the caller's too, name `fleet.connection` and `fleet.tool` |
| Harness | turns, model calls, tool calls and shell commands (stage 3, data foundation Phase 4 adapters) |
| Lab | trials are executions; scores join by `execution_id` at read time |
| Self-update and backup | one `update.<command>` span per fleet-update run with a child `update.<step>` per step; one `backup.<stage>` span per stage of the nightly backup |
| Telemetry itself | one `check` span `telemetry.recovered` after an outage, with the number of spans lost during it; one `telemetry.gap` after rows were removed at a bound, with their number, from the arrival of the first removed batch to the last |

Detached harness cleanup uses fixed reason codes. `observe_owned` records `process_scan_failed`, `settle_owned` records `settlement_scan_failed`, `owned_identity_unreadable` or `owned_processes_remaining`, and `shutdown_grace` records `harness_exit_unconfirmed`. `mcp_owner`, `mcp_groups`, `cleanup_owned` and `protocol` record `owner_close_failed`, `group_cleanup_unconfirmed`, `owned_cleanup_failed` and `protocol_outcome_unconfirmed` respectively. The observation carries no process identifiers, error text, arguments or output. Interrupted drains, other reader exits without EOF, successful cleanup and workers without this evidence omit the attributes. Use `process.closed` for the close flags and the command record for receipt state. This span does not attest to delivery of either.

The minute telemetry heartbeat waits up to 10 seconds for its host and process readings. If the collector is still running, the heartbeat records unknown readings with `missing.load1` and a collection reason. Subsequent heartbeats skip that collector while it remains in flight. The next heartbeat after it exits takes a fresh sample. Late readings are discarded and counter deltas restart after the gap.

**Volume.** Per minute: 3 executors x 1 heartbeat plus up to 8 process readings each (about 35,000 rows a day); coordinator passes about 6 x 60 = 360 (each pass runs about every 10 s); requests and calls as they happen. Without heartbeat folding, 4 pollers x 3 spans x 86,400 s would be about 1M no-op rows a day; with folding, idle load is about 0.5M pass rows a day, about 20 MB a day compressed. Pass spans with `items = 0` and outcome `ok` are kept: the absence rule needs them.

### Linux memory activity

The executor samples two Linux kernel files once per `host.heartbeat`. The paging and PSI values below are deltas from the preceding heartbeat in the same executor process.

| Kernel counter | Span attribute | `telemetry_summary.hosts` field | Unit |
|---|---|---|---|
| `/proc/vmstat` `pswpin` | `fleet.swap_in_pages` | `swapInPages` | pages swapped in |
| `/proc/vmstat` `pswpout` | `fleet.swap_out_pages` | `swapOutPages` | pages swapped out |
| `/proc/pressure/memory` `some total` | `fleet.memory_stall_some_us` | `memoryStallSomeUs` | microseconds with at least one task stalled on memory |
| `/proc/pressure/memory` `full total` | `fleet.memory_stall_full_us` | `memoryStallFullUs` | microseconds with all non-idle tasks stalled on memory |

On a host with worker scopes the same heartbeat reads the cgroup of all runs together, `fleetwork.slice`. Read these attributes with `telemetry_query {name: "host.heartbeat"}`.

| File in the slice | Span attribute | Meaning |
|---|---|---|
| `memory.current`, `memory.max` | `fleet.slice_memory_current`, `fleet.slice_memory_max` | bytes charged now, and the limit (`max` when there is none) |
| `memory.events.local` `high`, `max` | `fleet.slice_memory_high_events`, `fleet.slice_memory_max_events` | times since the preceding heartbeat that the runs together went over the slice's soft limit, and that they reached its hard limit |
| `memory.events` `oom_kill` | `fleet.slice_oom_kills` | processes of any run killed for memory since the preceding heartbeat |

Each counter is tracked independently. The first valid sample and a decreased counter establish a baseline without emitting a delta. An unreadable file or absent or invalid counter clears that counter's baseline, so the first valid sample after a gap also emits no delta. The span records the reason under `missing.` with the same suffix. Equal consecutive valid values emit zero. Non-Linux executors omit these attributes and their missing markers.

The summary exposes the fields from the latest heartbeat at the reported time and version under its existing system telemetry permission. An absent field is unknown for that heartbeat. The summary does not substitute values from earlier heartbeats. See [host readings](fleet-host-cleanup.md#5-readings) for swap occupancy and other pressure readings.

#### Linux memory onset

The Linux executor passively reads host paging, memory PSI, and direct, kswapd, anon and file reclaim scans and steals alongside visible cgroup v2 memory charges every five seconds. It keeps the rolling samples in memory. A heartbeat that sees a rise in any of these host counters retains up to the preceding minute and the observed active intervals as child `host.memory.sample` spans, using the existing span outbox and trace reader. Continued activity retains fresh samples. The host rule, heartbeat cadence, and host settings are independent of this observer.

Each sample records UTC read start and end, monotonic read duration, and the previous endpoint and elapsed time when present. The elapsed time and read duration bound the order that can be inferred from sequential kernel reads. A read taking at least one cadence or an interval spanning two cadences or more has no comparable deltas. Missing files, unsupported fields, counter resets, topology changes, and overwritten samples remain unknown. Zero is a measured delta. The heartbeat records `fleet.memory_onset` as `retained` or `quiet` when observed and `missing.memory_onset` when coverage has a gap. Both retention and a gap can be present. Check the trace against `fleet.memory_onset_samples`, the expected number of sample spans.

Descend through systemd slices and user managers to read their units, which include the Fleet executor and other user services. Read the first other group on each branch. Its hierarchical memory counters include its descendants. The root and the parents traversed to reach these groups are outside the measured cut. Restrict interpretation to the visible cgroup tree and readable counters. Each group key is an opaque fingerprint of the boot, path and kernel directory identity. The sample also carries an opaque boot tag. Retain curated workload classes and verified Fleet execution IDs. Omit raw paths, unit instances, job identifiers, user names and command lines. A new or replaced group has no delta baseline. If a single sample exceeds the span transport size, its host fields are retained and its cgroup evidence is marked missing.

A scoped worker records the fingerprint of its verified Linux execution scope and its process incarnation in its private worker directory. The sampler uses open local launches to find expected scopes. Each endpoint must find the recorded worker as a direct member of the exact sampled directory, with readable current charge, unchanged observed process membership around the counters, and no live or dying child cgroups. Compare each direct member by PID and kernel start time. Retain ownership for a comparable interval only when both endpoints agree on boot, group, worker and observed membership. An absent association means unknown, including for services, guest jobs, older workers without a binding, missing observations and observed membership changes. Ownership identifies the execution associated with the scope over the sampled interval. Kernel reads cannot resolve transients between observations.

| Sample attribute | Contents |
|---|---|
| `fleet.memory.<counter>` | Host interval delta. Names are the vmstat keys and `psi_some_us` / `psi_full_us`. A `missing.memory.<counter>` marker gives the reason for an unavailable delta. |
| `fleet.memory.cgroup.<id>.charge` | JSON array of class, current, anon, file, swap current, then their four signed changes in the same order. Charges and changes are bytes. |
| `fleet.memory.cgroup.<id>.activity` | JSON array of deltas for swap-in, swap-out, scans, steals, anon refaults, file refaults, and the `high`, `max`, `oom`, `oom_kill` events from `memory.events.local`. Counts use the kernel's native units. Unavailable array entries are null. |
| `fleet.memory.cgroup.<id>.execution_id` | Verified Fleet execution ID for this boot, cgroup and observation interval. Join to the Fleet execution by ID. Available through the system trace reader. |

Charge growth in a reliably earlier interval identifies a pressure-source candidate. Paging and refaults identify displaced work. Growth and reclaim in the same interval leave their order unknown. A cgroup appearing in a sample brackets when it was first observed. Exact workload starts, short-lived activity between reads, memory charged outside the visible cut, and the allocator that initiated reclaim remain unknown unless corroborated by other evidence.

### Host metrics series

`host_metrics_series` reads one host's executor check heartbeats from ClickHouse. It requires full system access and takes `hostId` and an optional `window` of `1h` (default), `6h` or `24h`. The reply includes the end of the query window in Unix milliseconds as `to`. Points are ordered by heartbeat start and report load, CPU count, memory and swap occupancy in bytes, Linux swap-in and swap-out pages, and Linux memory PSI some and full deltas in microseconds. For Linux onset observation, `memoryOnset` and `memoryOnsetMissing` mirror the heartbeat status and gap. `memoryOnsetTraceId` links retained samples to `telemetry_trace` under the same system access boundary. Absent metrics stay absent, measured zero stays zero, and intervals with no heartbeat have no point. An unavailable store returns 503.

#### Live host history

`live_host_history` serves agents and the web through one operation. The default is the deployed twelve five-minute buckets for visible hosts. A Web request for these buckets that omits `projectIds` uses the person's saved Focus. Saved Focus uses only projects that are still active and authorized. If none remain, the in-focus count is zero. An explicit empty selection requests All. A personal setting change invalidates the host history read through the change feed. The hourly form takes `hostId`, `hours` (24 or 168), and `toMs`, with the same UTC bounds as [Live series](fleet-analytics.md#live-series). Query each host by its registered ID. Display labels have no effect on attribution. A host outside the caller's visible nonremoved set returns 404.

- **Starts.** Both forms apply the Live series Focus contract, including the caller's saved exclusions even when the request omits `excludeProjectIds`. PostgreSQL RLS and the agent's session boundary apply before any count or harness breakdown. Only authorized, nonignored rows contribute. Each retained execution with a recorded start and host contributes once, with the same execution kinds as the five-minute form. The hourly form counts starts by recorded harness, with `unknown` for missing harness. A selected Focus receives the authorized nonignored complement separately as `outsideStarts`, including per harness in the hourly form. Empty successful buckets count zero. The reply provides no out-of-focus run IDs, titles or links.
- **Read lifetime.** Refresh caller access, resolve visible hosts and Focus, and read starts and any slot counts in one scoped PostgreSQL snapshot. Release that connection before looking up resource history in ClickHouse. The resource lookup uses the hosts, time bounds and access decision from that snapshot.
- **Hourly resources.** Per closed hour, return the maximum of `100 × load1 / logical CPUs`, maximum RAM occupancy percentage derived from available and total bytes, and minimum available physical disk bytes with its matching total and volume source, when reported. CPU load may exceed 100%. The disk observation comes from the executor's heartbeat volume, including the Windows backing volume on WSL when reported. It is separate from Fleet allocation and idle footprint. Read only retained `host.heartbeat` observations under full system telemetry access. No new retention or reply cache is needed.
- **Freshness and coverage.** The hourly reply supplies `asOfMs`, exactly 24 or 168 closed buckets, the open hour and the rolling 15 minutes up to that read. Each interval names its bounds. Resource extrema carry their observation timestamp and the number of interval-relative minute cells with a valid sample, out of the interval's minute cells (including a trailing partial minute). Missing metrics have no value, and missing cells are gaps. Identical observation times contribute only once. Replays read retained evidence again, so late reports can fill gaps at their original observation time. The latest heartbeat inside the existing two-minute freshness window is also available, with only the values present on that heartbeat. Failure or lack of telemetry access leaves starts readable and reports why resource history is unavailable.
- **Capacity and health.** Current effective slot limit, occupied slots and free slots are host-wide when full system access permits them. Free slots require a known limit and occupancy. These counts are independent of the Focus start count. Existing host refusal and recovery state remain available through the host operations. History adds no dispatch or disk policy and does not use Fleet footprint as physical headroom.

- **Run history.** The opt-in `activityVersion: 1` read uses one authorized host and the same closed UTC hours as the charts. Recorded intervals overlap when their start is before the right boundary and their end is after the left boundary. Keep original endpoints and identities. Open executions with a recorded start can overlap closed history and also have one current card. An execution with a recorded terminal event but missing timing can appear as an event with unavailable duration. Each track and hour reports coverage explicitly. An untimed event makes timing partial when measured activity is available and missing otherwise. Its identity remains available in the details. An empty successful hour means zero retained scoped records for the requested measure. An unavailable read leaves history unknown. Never infer durations from Starts, heartbeat gaps or command dispatch times.
- **Detail.** A plot reply contains every measured run and session interval for the one host and window. Jobs use counts, with a keyboard-accessible detail control even when only untimed events are recorded. Run and session counts in the hour detail use overlap. Job bars count starts. Detail pages start with the newest recorded sequence so a late insertion can appear in an open list. A selected UTC hour or failure summary opens a bounded continuation over all matching records, including left-edge overlaps and untimed events. Scope from the execution's recorded project and apply the same authorized Focus and exclusions on every request. Exclude tools, pipeline bookkeeping and route tests. Re-read retained data after updates so late arrivals appear at their recorded times. Only an expanded host requests activity.

### Go profiles

The coordinator and the command-running executor use Go's standard-library pprof. CPU is sampled for 10 seconds in each minute of process uptime. Block and mutex sampling run throughout the minute, at the Go block rate of one sample per millisecond of blocked time and a mutex fraction of one in ten contention events. Their readings are differences between cumulative snapshots. Set `FLEET_GO_PROFILING=off` in the service environment and restart it to stop sampling without a release.

Each profile keeps functions whose cumulative time reaches 1% of the bucket's total attributed self time. This lets significant callees appear alongside the callers that include their time. Self time is attributed to the innermost frame. Cumulative time includes callers and counts each function once per sample, including recursive calls. The block profile attributes completed waits to the waiting stack. The mutex profile attributes contention delay to the holder's stack. Time is sampled or estimated Go runtime time and can exceed wall time across concurrent work. Sampling omits work, so a missing function is not evidence of zero time.

Rows use the existing span transport and are system readings restricted to callers with full telemetry access. The name is `go.profile.<cpu|block|mutex>/<Go symbol>`, the start marks the bucket, `durationMs` is cumulative time, and `fleet.profile.self_ms` is self time. A `go.profile.<cpu|block|mutex>` reading marks a successful capture even when it has no sampled frames. The profiler ships no raw pprof data, arguments, labels, source paths or keys. ClickHouse expires profile rows after 14 days.

Call `telemetry_query` with `from`, `to`, `host`, `service` and `namePrefix: "go.profile.cpu/"` (or `go.profile.block/` or `go.profile.mutex/`). With `view: "groups"` and `attributes: ["fleet.profile.self_ms"]`, `sumMs` ranks functions by retained cumulative time and the attribute sum gives retained self time. Windows select readings by bucket start. Query the exact capture name to check collection coverage.

### Process readings

USE method (utilization, saturation, errors) per process, read cheaply with no new module.

*   **Linux:** for each systemd unit of a Fleet process, `systemctl show <unit> -p CPUUsageNSec -p MemoryCurrent -p MainPID` (cgroup accounting); open files from counting `/proc/<MainPID>/fd`. CPU seconds since the last beat is the `CPUUsageNSec` difference. The unit list is a host setting with the defaults above; a unit that does not exist is skipped, not reported as zero.
*   **macOS:** `ps -o pid=,rss=,time= -p <pids>` via `os/exec` for processes found by name; open files from `lsof -p <pid> -Fn` only every tenth beat (it is slow), otherwise NULL with `missing.open_files = sampled`.
*   **Per execution:** The executor samples the owned process tree on Linux and macOS. It keeps the peak summed resident bytes and each observed process's last CPU total. The process-close resources report `peakMemoryBytes` when the tree was measured. The execution span reports the same observation in `peak_rss_bytes`. It describes sampled RSS and can miss spikes between samples. The terminal span records the count of escaped processes killed at run end in `attrs['fleet.orphans']`.
*   **Windows/WSL:** the executor runs inside WSL, so the Linux path applies; WSL VM memory is the host `mem_free`.

Not built: a heartbeat `execution.alive` check with CPU seconds since the last beat would distinguish a busy run from a stalled one during a long model call.

### 3. Trace context

W3C `traceparent` on every hop. The coordinator starts a trace per incoming request and per pass run.

| Hop | Carrier | When absent |
|---|---|---|
| Browser or agent to coordinator | `traceparent` header if sent; else a new root | new root |
| Coordinator to executor | fields `traceparent` and `run` (`projectId`, `taskId`, `executionId`, `experimentId`, `accountId`, `actor`) on each `Command` in `PollReply` (`contracts/host-protocol.schema.json`); the executor copies `run` onto every span of that command and passes it to the gateway as W3C `baggage` | executor starts a root with `missing.parent` |
| Executor to coordinator | header on outbox and `/api/hosts/spans` posts | new root on the coordinator side |
| Executor to gateway | `traceparent` header (not in the per-run token: a token gives one parent per run, not per call) | gateway root with `missing.parent` |
| Executor to harness | env `TRACEPARENT` at process start; harness native OTel exports to the executor loopback endpoint | harness spans parent to the execution span |

Old executors ignore the new `Command` field (the schema allows unknown fields to be skipped on decode by old code; new code adds it as optional). One execution is a subtree of the dispatch trace that started it. Lab `execution.request_id` is a trial id, not a trace id; it stays separate.

For the [supported browser requests](fleet-error-tracking.md#2-browser-tunnel), a valid propagated trace on a same-origin Fetch or XHR request records a coordinator `browser.request.arrival` check as soon as the request enters the HTTP handler, before reading its body, authenticating the operation or waiting for its response. The check shares the request trace ID and uses the existing asynchronous writer and trace-read access. Its success means only that the coordinator saw the request headers. A completed server span can add the handling outcome. When `POST /api/errors` receives a validated `request-departure` event (`document_departure=pagehide` and `departure_evidence=signal_abort` on a traced `transport` or 2xx `body_aborted` reply), it records a `browser.request.departure` check span (`outcome=cancelled`) on the same `trace_id` with the fixed operation, failure stage, optional 2xx status and app release instead of forwarding it to Bugsink. Cloudflare and proxy forwarding are outside this observation. The origin proxy's access line, installed by an operator, is the record past the coordinator ([lost replies](../../deploy/README.md#lost-replies-name-the-hop)). Missing checks or spans leave arrival unknown, including when telemetry is delayed, dropped or unavailable. A Chromium error or cancellation describes the browser outcome. It cannot establish arrival, forwarding or whether a mutation committed. Use a correlated durable receipt for a mutation outcome and treat nearby timestamps as correlation only.

**Package `obs`** (stdlib only, in the Go module): `obs.Start(ctx, name, kind) (ctx, *Span)`, `(*Span).Set(key, value)`, `(*Span).End(err)`, `obs.Handler(http.Handler)`, `obs.Transport(http.RoundTripper)`, `obs.Pass(ctx, name, func(ctx) (items int, err error))`. Context carries trace and run identity (project, task, execution, actor). Trace data rides in the request context. `log/slog` replaces `log` in a stage 0 change, and every line carries `trace_id` from context.

### Inside a run

The run's worker derives spans from the normalized events of every harness ([`go/executor/run_spans.go`](../../go/executor/run_spans.go)) and hangs them under the run's `execution` span, as it does the worker's and the Fleet subcommands' own spans (`FLEET_RUN_TRACE`). The worker records no `exec.ps`: it samples its processes many times a second. All are kind `check`, so a failed tool call raises no error-spike problem. They hold names, states and times, never input or output.

| Span | Meaning |
| --- | --- |
| `tool` | one tool call. `fleet.tool` is the harness's own tool name (`Bash`, `commandExecution`), or `server/tool` for a server's. An Antigravity or ACP built-in's name is free text, so its protocol kind stands in (`execute`, `read`, `edit`) |
| `wait` | from the start until the harness's session is set up, and the time after a turn ended until the run went on |
| `model` | run time that no call or wait covers; written when the run ends |
| `tool_servers` | written at the first call: `fleet.mcp.<server>` = reported state. Antigravity reports none: `listed` or `not_listed`, from the server's MCP receipt |

A Claude Code call's time runs from the call's record to the record of its result: the harness reports no start of a single call, and in a batch it gives results in the order of the calls or runs some one after another. A call that did not end before an earlier call that was open when it was issued has `fleet.tool_time` = `batch`: its time may hold the time of that call.

A Codex call's time is its `durationMs`, else the time since its `item/started`. A Codex call cut off by a stopped run counts as `model`.

### Coordinator passes

`every` and `everyWake` run one invocation at a time and wrap named passes in `obs.Pass`. The unnamed execution-lock diagnostic reports on the observed payload-storage trace. The item runner isolates each item's transactional work and records the identity and reason for each failure in the pass error. Independent operations still run after a failure. Bounded scans pin the upper key for each sweep, advance past attempted items regardless of outcome, and wrap at the end so failed items can retry even when more items arrive. Scan errors leave the cursor in place.

Item failures use the existing Problems path with a stable cause per pass. Further failures update that cause with the failed items and reasons observed so far in the sweep. A failed Problem write leaves those observations pending for the next pass, even if that pass cannot load its candidates. A complete clean sweep clears the cause after pending observations have been recorded. Partial success and unavailable observations, including refusals or omissions of eligible usage keys, leave recovery unknown. Pending observations and cursors live in the scheduled pass process. The [work kit](fleet-standard.md#the-standards) still owns durable retry queues.

#### Drift

| Scope | Progress toward the contract |
| --- | --- |
| Lost execution reconciliation, stranded start receipts, stalled turn shutdown and stale lifecycle decision audit | Use the common item runner. The three lost-execution scans run independently on the same schedule. |
| Gateway execution-token cleanup and per-key usage reconciliation | Use the common item runner for token and key writes. |
| Idle session archive | The separate retention change owns its scan and isolation. |
| CI recovery admission | Measured by [admission stage spans](#5-query-surface); GLOBAL wait contributors are not yet attributed. |
| Task lifecycle audit | Measured by [phase spans](#1-record-model) for the backlog and eight phases. The run-budget phase reports measured GLOBAL holds separately from the existing wait spans. |
| Other scheduled scans | Some loops retain shared snapshots or checkpoint transactions. Bounded task audits outside stale-decision withdrawal still start each tick from the first page. The delivery audit records each pass's behavior. |

### Programs and doors

Every Go program of Fleet enters through `obs.Main(service, version)` and names where its spans go. Spans are made at the doors in [`go/obs/doors.go`](../../go/obs/doors.go), so new code records itself. `TestGoroutineRule` in `go/errtrack` fails a program without `obs.Main`, and a raw goroutine, child program or HTTP client outside its door. It has no exceptions.

| Program | Where its spans go |
|---|---|
| coordinator | its own store |
| executor | the staged span file in its data folder, sent to `POST /api/hosts/spans` |
| executor subcommands | the same file; a subcommand that cannot see the folder (a sandbox, another user) records nothing |
| project publisher | memory (newest 5,000); the executor takes them over the publisher's socket every minute. The request and client spans use `publisher.<operation>`, with the validated action for an operation request, distinct CI and readiness probes, and a separate push span. They carry `fleet.repo`, `fleet.operation` and, once known, `fleet.pull`; their git children are in the request's trace |
| gateway and its Access guard | a span file in the gateway's state folder, which the coordinator drains every minute |
| fleet-update as the executor's user | the executor's staged file |
| fleet-update as root on PDS18 | a batch file in `/var/lib/fleet-update/spans`, which the coordinator reads; the updater keeps 24 h and at most 2,000 files |
| nightly backup | one receipt file per stage beside the backup receipts; the coordinator turns it into a span |
| fleet-watch | a bounded span file in the user's cache folder; it has no host credential, so nothing reads it yet (known gap) |

| Door | Span |
|---|---|
| HTTP request | `server`, by route (`obs.Handler`) |
| Outbound call (`obs.Client`) | `client` `<system>.<method>`; none inside another client span |
| Child program (`obs.Command`, `supervise.Spawn`) | `exec.<program>` with `fleet.program` and `fleet.exit_code`; arguments are never recorded. A child that Fleet ended itself is `ok` when its answer was complete and used, `error` when it gave no usable answer or a probe got no proof, `error` `timeout` at a limit, and `cancelled` otherwise; an end by a signal Fleet did not send is `error` |
| Background pass | `pass.<name>`; `coalesced.<name>`, `startup.<name>`, `pass-item.<name>` for the other background runs; a long loop has one span per turn |
| Queue item | `pass.work.<queue>` when something is claimed, `work.<queue>` per item (`fleet.item`) or `work.<queue>.batch` |
| Wait (`obs.Wait`) | `wait.<name>` inside a span: lock waits of the work kit, retry pauses |
| Database statement | no span of its own: the calling span and those above it get `pg_calls`, `pg_ms`, `db.slowest_statement` and `db.slowest_statement_us`. A batch counts as one call under the names of its statements: pgx reports only its end. |

The `executions_list` span carries `fleet.executions_list.filters`, a comma-separated list of supplied filter and cursor field names or `none`, and `fleet.executions_list.limit`, the requested page limit or `unbounded` when omitted. These attributes omit filter values, cursor contents and additional request fields. Statement time includes waits, whose type is unknown for these reads.

A delivery pass has a `delivery.repo` span per repository and recovery a `delivery.pull` span per pull request. Spans under them carry `fleet.repo` and `fleet.pull`, database blocks included.

Host checks record `project.readiness` and a `project.repo.read` for each repository fetch or listing they check. Both carry host, project, duration and outcome. They use the readiness command's trace and project attribution. A completed check that reports a missing prerequisite has outcome `refused`.

The browser app reports the page load (until the load event ends, not reported for a tab loaded in the background) and the wait for an action: a write sent while the person's click or key press is fresh, until its reply. They travel through the [error tunnel](fleet-error-tracking.md#2-browser-tunnel) and become `browser.page.load` and `browser.action.wait` spans with `fleet.route` (screen name, `/:id` with an item open) and the outcome, an action also with `fleet.operation`: no person, code or text. Each request keeps its own trace. An action wait takes the trace and span id that its call sent as `traceparent`, so the server span is its child. A page load names the traces of the requests made before the load ended as `fleet.request_trace.1`, `.2` and so on; open one with `telemetry_trace`. The wait ends at the reply to the call: a file transfer after it and retries of a write are not timed (known gap).

### Statement meter

Owner decision 2026-12-23. The pool tracer (`go/coordinator/db_pool.go`) times every statement of the coordinator's three PostgreSQL pools. [`db_meter.go`](../../go/coordinator/db_meter.go) adds the times up in memory under pool, operation and statement. It holds names, times and a hash, never parameters or values. New timings by hand are for waits, file reads and commits, not for SQL.

Host-history and stored-result traces record PostgreSQL checkout separately from statements. The HTTP credential check and the operation or route access check have separate phases. Host history also records the ClickHouse exchange (request through body read), JSON decoding, resource aggregation and JSON reply. A stored-result read records metadata and copy selection, copy opening through the first byte (including `result.copy-client`, `s3.get` through headers, and `result.first-byte`), and the body transfer. The freshness write after verified EOF is inside the transfer interval. These intervals can overlap with statement timings and are not additive.

Once a minute, and at a stop after the last request, it writes `check` spans of service `coordinator` that start with the covered period:

| Span | Content |
|---|---|
| `db.statement.<name>` | `items`: calls that ended. `duration_ns`: total time. `fleet.pool` and `fleet.operation`: the pair that spent most of that time, `db.statement.operation_us` its share. A row that several operations called adds `db.statement.op.<operation>`, the time of each in microseconds, so a `where` of `fleet.operation` finds every statement an operation called. `db.statement.longest_us`: the longest single call so far, counted from its start. A call that runs across write-outs adds only that minute's share to each row's `duration_ns`, so `longest_us` can exceed it; both numbers are right. `db.statement.errors`: failed calls, with the SQLSTATE of one of them as `error_class` (`cancelled` or a class of `obs.Classify` when PostgreSQL gave none). `db.statement.hash`: start of the SHA-256 of the SQL text, so a changed statement shows. The release is the `version` column. |
| `db.meter` | `duration_ns`: the period covered. `items`: keys in memory. A minute without a statement thus differs from a minute without a meter. |

*   **Failure trace.** A statement row with failed calls includes `db.statement.error_trace` when the sampled failure had a trace. The trace and `error_class` describe the same failure.
*   **Names.** The sqlc name or the same name marker on a named SQL builder. A batch is one entry with the names of its statements, because pgx reports only its end. SQL without a name uses `sql.<command word>` from a closed list of words (`sql.begin`, `sql.commit`, `sql.savepoint`, `sql.set`, `sql.select` and so on), without a hash, so no other text of it is recorded; a statement that starts with another word is `unnamed`.
*   **Running statements.** A statement that has not ended adds its time so far to each write-out, with no call. `statementMeter.now` lists the running ones with pool, operation and start time.
*   **What the time includes.** Row lock waits, triggers and functions, and the reading of the rows by the caller. `AdvisoryXactLock` is a wait for a lock and is marked so.
*   **Rows.** One per statement, not one per pool and operation. An estimate from the statements each operation runs in the test suite and the operations active in production gives up to 2,000 pairs a minute, against at most about 600 statement names, some 0.9 million rows a day.
*   **Bound.** 5,000 keys a minute; calls of further keys count under `db.statement.rest`.
*   **Cost.** Below 1 microsecond per statement. The meter only adds under a mutex, and a full span channel drops and counts, so it never delays or fails a statement.
*   **Not seen.** Migrations, the lock observer and connection grants use other connections. A hard kill loses up to a minute.

**What added time.** `risingStatements` names the statements that rose in a window. A statement rose when it took longer than in the same window of every one of up to seven earlier days, by more than any statement on one of those days exceeded all the others. The second half matters because a few of hundreds of statements always pass their own highest day by chance. Only a statement that rose gets a beginning and the release that ran then, as either beside a normal statement points at an innocent release. The beginning is searched in the window and the day before it, and is unknown when the rise is older than that. When nothing rose, the answer says so and lists the statements with the most time. With fewer than two earlier days nobody can tell a rise from noise: the answer says that and ranks by the most time. A fault that already ran at the same time on an earlier day counts as usual for the seven days that see it, so it and smaller rises then appear only in the list by most time. All times are scaled by the metered time. An unreachable or late span store is an error, never an empty answer. It judges nothing and opens no Problem. The pass `database-time` reads it once a minute for the last 10 minutes, and the earlier days once in 10 minutes, and once more for exactly the present window before it names a rise, so that a daily job is compared with its own time of day. Each read runs with at most 20 seconds and 2 threads. `telemetry_findings` returns it as `databaseTime` to callers with full access who name no project: plain lines with the numbers, the number of earlier days, what is unknown, and the statements running at that moment for a second or longer. A failed read gives its error in its own words beside the last good answer, and an answer older than 3 minutes starts with OLD. **On the cards.** Each rules pass writes the same answer below the own text of every open `absence-pass`, `latency`, `inbox-read-budget` and `work-stalled` Problem that belongs to no project, after a line "Database now:", with a line on who waits on whom, from the recorded waits of that pass; a `work-stalled` card has the waits in its own text. A card judges an hour or a day and the answer ten minutes. So the card keeps the largest rise that it named, by the most added time, with its date, as "Largest rise while this card was open". A smaller later one stands beside it. A batch takes the text of the card with the largest rise. It comes from memory, so a store that cannot be read changes the answer and never the card, and a card whose own rule could not run gets it too. It says what the database does now. It does not say that this caused the slowness.

### Host health and pressure attribution

Host health uses the authenticated minute heartbeat and ClickHouse span retention (90 days). Existing executors on PDS18, Mac and Windows/WSL keep their host IDs. PDS20 is the service and CI host in the reported incident. Enroll it as a telemetry-only host so it reports under its own identity and receives no execution commands. A service-only host needs its own reporting identity even when another Fleet host runs that project's agents. Enroll the host with the `telemetry` role and its own secret. Run `fleet-executor health-reporter` with that `FLEET_HOST_ID`, a dedicated `FLEET_DATA_DIR`, and `FLEET_SESSIONS_ROOT` pointing to the service or CI work volume. Set `FLEET_HOST_SECRET_FILE` to the reporter credential. Enrolling a reporter changes no resource limits or project services.

A heartbeat includes available memory, swap used and total, disk free for the data and work volumes, and the largest visible resident processes by command name. Linux reads the kernel's memory, CPU and I/O PSI averages. WSL reports Linux guest counters and labels them as such. macOS reports native available memory and pressure level, swap, disk and resident sizes. Unsupported and failed readings are unknown. An observed zero is retained. Process arguments and environment values are excluded.

The coordinator rules pass evaluates observations under a host-specific policy. Defaults are 5% memory PSI (some, 10-second average) on Linux or warning level on macOS, 80% swap occupancy, 8 GiB resident for the same visible process name, and four elapsed minutes. Each signal must meet its own threshold on consecutive minute heartbeats. macOS grows and shrinks its swap, so occupancy can cross the threshold while used bytes stay the same. On macOS, a heartbeat that reports normal memory pressure therefore does not count its swap occupancy and confirms recovery of the swap signal, whatever `macMemoryLevel` is set to. Occupancy counts at warning or critical level, and also when the level is missing. This decision also applies to `host-saturation`. Gaps longer than 90 seconds break the streak. Missing fields, duplicate samples and alternating signals cannot qualify a streak. Findings use the existing Problem and notification path. A missing or stale reading preserves an open pressure Problem for that signal until a fresh reading confirms recovery. The host collector has no alert timer. Set per-host overrides in the coordinator environment, for example `FLEET_HOST_HEALTH_POLICIES='{"pds20":{"memoryPsi":5,"macMemoryLevel":"warning","swapShare":0.8,"residentBytes":8589934592,"hold":"4m"}}'`. Omitted keys take the defaults. Invalid configuration makes the health read and rule unavailable.

This policy diagnoses sustained stalls, swap occupancy and resident consumers and attributes their overlap with work. Its per-signal windows and host overrides serve that diagnosis. [Host saturation and dispatch](fleet-host-cleanup.md#6-host-saturation) have separate responsibilities: saturation alerts on repeated threshold crossings, while dispatch decides whether there is room for the next assignment.

An operator or authorized coordinator calls `host_health {hostId, fromMs, toMs}` with an inclusive UTC interval in Unix milliseconds. The host ID must be nonblank, and `fromMs` must be positive, at or before `toMs`, and at or before the server's current time. The server uses its current time for a future `toMs` and returns that effective endpoint in the reply with the raw samples and qualified pressure windows. An authorized execution reader calls `execution_host_pressure {executionId}` for signal types, overlap times and its recorded timing and failure reason. Old samples can arrive late. Derive overlap from sample time, the host identity on record and the current policy. A pressure window runs from the first qualifying sample to the latest contiguous qualifying sample. Reads return the portion that overlaps the effective interval. An execution uses its retained host and start and end times. Missing attribution and missing samples remain unknown.

Host-wide samples and process names retain the existing system telemetry access boundary. Project-scoped execution reads expose the pressure signal, time and host already authorized for the work. Pressure overlap provides context for the recorded outcome. A failed execution with observed overlap also reports the derived classification `host_pressure_overlap` through `execution_host_pressure`. The stored outcome and reason remain authoritative.

The [selected host health design](../design-system/pages/hosts.md) adds a ten-minute history to Host detail and uses an inline disclosure on selected execution and CI job details only when an overlap is observed. Keep the recorded reason visible. Full system readers can open the measured values for the overlapping interval through `host_health`. Project readers see the host, signal and interval.

System › Runners uses the existing Fleet GitHub Actions snapshot for active jobs and recently failed jobs. `ci_job_host_pressure {jobId}` reads the same snapshot within the Fleet project visibility boundary. It joins a self-hosted job by its provider runner ID to an explicitly configured host through `FLEET_HOST_HEALTH_RUNNERS`, for example `{"github.com/taskqorg/fleet":{"runner:123":{"hostId":"pds20","from":"2026-12-08T00:00:00Z"}}}` (invented runner ID and date). Unmapped, hosted, or unstarted jobs carry no inferred host or pressure mark. Opening **CI jobs** in GitLab merge request detail reads the individual merge request through `gitlab_ci_pipeline`, verifies its head against the displayed commit, and resolves its head pipeline in the configured repository. `gitlab_ci_jobs` reads one page of jobs and prior attempts from that pipeline through the project's GitLab connection. The selected job and mutable jobs from older pages refresh by job ID using `ci_job_host_pressure {projectId, repo, host, jobId}`. That read returns the GitLab job's current state, interval and failure reason alongside pressure evidence from the same observation. A confirmed terminal job attempt takes precedence over an active snapshot. Other observed states use the provider observation time. A failed exact read leaves the current first-page observation in view and marks an older active snapshot unconfirmed. GitLab attribution uses the job's `runner_manager.system_id` as `manager:<system_id>` under the forge host and repository slug in the same mapping. A binding applies only to jobs started at or after its verified UTC `from` time. A reassigned runner needs the new observation time. Jobs predating that binding leave host attribution unknown. Active jobs end their observation at the timestamp of the forge response.

**Acceptance.** Verify the three executor reporters and PDS20 independently. On an authorized disposable fixture, feed synthetic sustained memory pressure through heartbeat ingestion while an execution overlaps the interval. Show the host Problem and the exact replies from the host health and execution overlap reads. Include a clear sample, a missing reading and a gap in deterministic checks.


### 4. Storage, transport, retention

*   **Table** `span`: plain `MergeTree`, `PARTITION BY toYYYYMM(start)`, `ORDER BY (service, name, start)`, bloom-filter skip indexes on `trace_id`, `execution_id`, `project_id`. Plain `MergeTree` because `ReplacingMergeTree` dedups by sort key, and `span_id` is not in it. Table setting `non_replicated_deduplication_window = 1000` (a plain `MergeTree` ignores insert tokens without it). A repeated group is idempotent through `insert_deduplication_token` set to its saved id, within the last 1,000 inserted blocks. Only the store's sender inserts, and it repeats an unconfirmed group before any other, so the window does not move in between. The rollup `coordinator_request_minute` has no such window: a repeat after an insert that failed between the table and its view can count a group twice there. That small error is accepted; the `span` table is exact.
*   **Coordinator writes.** A finished span goes into a memory channel; the request goroutine never waits. When the channel is full, the span is dropped and counted. The [store on the coordinator's disk](#store-on-the-coordinators-disk) takes the spans from there.
*   **Sidecar drops.** Query `telemetry.drops` by service. The publisher and root updater report `fleet.span_dropped` for memory-buffer evictions, cumulative for the publisher process and per run for the updater. The gateway reports the shared spool's recorded write and capacity losses. Updaters using the executor spool share the executor's counters. A lost transfer or expired unread updater file is outside these counters.
*   **Waiting and lost.** For callers with full system access, `telemetry_summary.waiting` reports the rows and bytes on the coordinator's disk and when the oldest reached it. It is absent while the process does not hold the store. `telemetry_summary.writerLoss` counts lost spans by cause: `queueDropped` (full memory channel), `boundDropped` (removed at a bound) and `setAside` (a row ClickHouse refuses). The store keeps these counts, so they survive a restart. For a caller with full access, `droppedSpans` is the span losses first reported in the asked window: the growth of the host heartbeats' `fleet.span_outbox_dropped`, `fleet.span_staging_dropped` and `fleet.span_staging_cap_dropped`, and of the coordinator's sum, which each `db.meter` row carries as `fleet.span_dropped`. A value counts only from an earlier one: the sample before it, up to a week before the window, or zero for an executor process that started in the window (the heartbeat's `fleet.process_started` tells the first two counts apart by process). Without either nothing is counted. Growth after a silence counts when it is first reported, so it can include losses from before the window. Losses of a process that ends before a heartbeat are not counted. Other callers, and telemetry off, get the coordinator's sum. The latest failed insert reports its time, row count and a fixed error category: `timeout`, `cancelled`, `network`, `http_4xx`, `http_5xx`, `http_other`, or `internal`. It is process-local and is not a loss: its rows wait. The snapshot can be read when ClickHouse queries fail and contains no error text, request data or credentials.
*   **Payload-storage visibility diagnostics.** Full-access callers can opt in with `telemetry_summary {payloadStorageDiagnostics: true}`. The coordinator keeps observations for up to 64 `pass.payload-storage` roots that an insert has carried, with completion, enqueue attempt, dequeue, and the dispatch and return times of the latest INSERT, joined by trace ID. An insert failure includes only its error class. The latest absence SELECT records its dispatch and return, success, and, when it selected a payload-storage root, that trace ID and the ClickHouse clock used for the age calculation. The SELECT establishes that the selected root was visible during the read. Its clock is sampled during query analysis, so the precise snapshot and first visibility remain unknown. `telemetry_trace` can independently bracket visibility of the same root. Times use Unix microseconds. These process-local diagnostics emit no spans or extra queries. Queue-full events remain in the writer loss counters.
*   **Host ingest.** `POST /api/hosts/spans` validates and attributes the batch and writes it to the store before it answers. The host deletes its copy on the 200. ClickHouse is not involved, so its outage does not reach the hosts. A batch is known by host and batch id: a repeat gets 200 and is not stored again, also after the batch was sent. The reply is 503 only when the write to the store fails or this process does not hold the store; the host then keeps the batch. `accepted` counts the valid spans of the batch, `skipped` the invalid or unauthorized ones.
*   **Executor outbox.** The minute pass moves the staged JSONL spans into the `outbox` table of the journal under stable batch ids. A batch has at most 1,000 spans and 960 KiB. It stays, under its id, until the coordinator answers 200 or refuses its content. A refusal is the coordinator's own JSON error that says `batchId`, or its 413 `Body over 1 MiB`. Every other answer keeps the batch: a proxy's page, a refusal of the host, a server error, and `Invalid JSON body`, which an older coordinator also answers when an upload stalls. This coordinator answers 504 `Body not received` for a stalled upload, on every route; a host then retries that row alone, while 503 would stop all its lanes.
    *   **Bound.** The table holds up to 200 MB of span batches. owner-mac wrote 62 KB a minute, 90 MB a day (measured 2026-12-23), so the bound is a day at twice that rate. Above it the oldest batches go, never the one being sent. In the same transaction one `telemetry.gap` span is queued with their number, from the queueing of the first to that of the last. A refused batch leaves such a span too; `fleet.drop_reason` says `bound` or `refused`. Only a refused gap leaves none, or it would repeat without end. It reaches the coordinator with the other spans and survives a restart. When a waiting gap is itself removed, the next one with its reason takes over its number and interval. The heartbeat's `fleet.span_outbox_dropped` still counts every loss since the process start.
    *   **After an outage.** The pause between attempts grows to one minute at most. Batches go one at a time, at most ten a second for a host, in their own lane beside commands, receipts and polls: a day of 1,440 batches takes at least 2.5 minutes. The batch of the last minute goes first, so readings of the host are current at once; then the oldest first. When the coordinator takes a later batch, then the oldest fails, then another later batch is taken, the oldest gets a pause of its own, from 2 seconds doubling to 5 minutes, and the lane goes on with the others. It keeps its place for the bound.
    *   **Cost.** The outbox is scanned every 100 ms, and the columns behind a body are only found by walking all its pages. The scan, the poll's snapshot and the update check therefore read one span batch and skip the others. With 1,440 batches of 62 KB a scan takes 0.6 ms (65 ms before), a snapshot 1 ms (270 ms), the trim once a minute 7 ms (`BenchmarkIdleJournal`).
    *   **Outbox report.** The poll counts all rows in its depth. A span batch counts for the oldest row only while its last delivery failed although the polls are answered, with the time since both hold as its age. The age in a host diagnosis leaves span batches out. So a backlog after an outage opens no Problem; a coordinator that answers polls but takes no spans for five minutes does. So does a batch that alone does not get through: a day after it was queued, and after at least 10 minutes of failing alone, it is reported with its batch id, age and last answer. That needs no other Problem: `host-outbox` shows the row's age and last error.
    *   **Staging.** The shared staged file holds up to 30 MiB across the executor and its sidecars. When the file is full, a shared counter in the spool lock file records dropped spans. A writer waits up to 1 s for the lock, which each holder keeps for one file step, and drops the span after that. A span lost to the lock or to a failed write adds one byte to `spans/lost`, from any writer; the executor empties the file when it starts and reports its size as `fleet.span_staging_dropped`. A byte the file does not take (a full disk) stays in the writer's memory: the executor adds its own to that count, the other writers' are not reported. Without the wait, writers side by side lost spans (261 on three hosts in 7.5 hours, measured 2026-12-26). The minute pass consumes one rotation at a time and removes the source before enqueue so a restart or unlink failure cannot replay it. A crash between unlink and journal commit can lose that file's spans.
    *   **Mixed releases.** An older executor works with this coordinator unchanged. This executor works with an older coordinator, which knows a repeated batch only within ClickHouse's last 1,000 inserts, and which refuses `telemetry.gap` from a telemetry-only host. An executor rolled back to an older release keeps its newest 32 batches and drops and counts the rest.
*   **End-time index:** `end_idx` serves [questions about the past](#questions-about-the-past).
*   **Retention:** spans expire 90 days after their start time, with the shorter period specified for [Go profiles](#go-profiles). A self-growth line in `telemetry_summary` shows bytes per day.
*   **ClickHouse's own service logs:** the `system` log tables that grow without a limit and have no reader are switched off in [fleet-clickhouse-logs.xml](../../deploy/infrastructure/fleet-clickhouse-logs.xml) (owner decision 2026-12-23). For a slow query or merge, read the server's rotated log file in the container; it is lost when the container is recreated.
*   **Request latency rollup:** the `coordinator_request_minute` materialized view keeps counts and p95 merge states by UTC minute and coordinator request name. It starts collecting on installation. The latency baseline reads this rollup. Both count `span.latency_ns`: `duration_ns` less two waits that are not Fleet's slowness. `board_read` records in `fleet.requested_wait_ns` the time its long-poll (`waitSeconds`) was blocked; reads between two waits stay counted. A browser access request (`POST /api/hosts/browser/access`) that signs in to an outside site, for a pass or for the executor's readiness check, records that time in `fleet.outside_wait_ns`: its own sign-in and, for a pass, its wait for another call's sign-in to the same target. A slower outside site therefore opens no latency Problem. The `site_access` spans stay, and `duration_ns` stays the whole call for every other reader. Minutes stored before a wait was recorded keep it until they leave the seven-day baseline. Raw spans supply exemplars from the latest hour. Other baseline rules still require the general `span_minute` rollup.
*   **Off switch:** setting `telemetry.enabled` (default on). Off stops writes and the rules pass; the drop counter keeps counting.

#### Store on the coordinator's disk

Owner decision 2026-12-23. All spans, the coordinator's own and those of the hosts, are on the coordinator's disk before they go to ClickHouse (`go/obs/spool.go`, `Writer` in `go/obs/clickhouse.go`).

*   **File.** SQLite at `/home/fleet/data/telemetry/spans.sqlite`, in WAL mode with `synchronous=FULL` and `auto_vacuum=INCREMENTAL`; one row per batch. The process holds it with SQLite's exclusive lock. A process without the lock serves requests, sends nothing, answers host batches with 503 and tries the lock again each second. A build without a release version uses a temporary file, so a trial coordinator never takes the released one's.
*   **Two goroutines.** One moves the channel into the store each second or at 1,000 rows. The other sends. A hanging insert therefore does not hold up the channel, and no store transaction is open during an insert.
*   **Sending** starts after the schema is applied and goes oldest first. Waiting batches form a group of up to 10,000 rows. The group and its random id are saved before its first insert. When the outcome is unknown, the same group goes again under the same id before any other. A pause after a failure starts at 1 s, doubles up to 30 s, and half of it is random. `async_insert` is set to 0 for these inserts, because the server's default is 1 since version 26.2.
*   **Errors** are read from ClickHouse's exception code, never from the HTTP status alone. The codes for the content of a row (`rowErrorCodes`) split the group in two saved halves, down to the one bad row. That row is set aside, counted, and the rest goes on; the store keeps the last 100 such rows. After every other error the group waits and goes again: network, timeout, memory, too many parts, login, missing table, and any code not in the list.
*   **Bounds.** The store holds at most 10 GB. After 3 failed inserts in a row it also gives way when the disk is below the free-space floor of its host. At a bound the free space inside the file goes back to the disk first, in steps of 2,000 pages, then the oldest rows go in steps of 100 batches. Hosts still get 200. The removed interval becomes one `telemetry.gap` span with the next stored group. While sending works, a low disk removes nothing: the rows leave within a second or two anyway.
*   **Stop and start.** At a stop the channel goes into the store and a running insert is cut off; its group goes again after the start. A crash loses what was in memory, about a second of the coordinator's own spans, and does not count it.
*   **Unusable file.** When the file cannot be opened or written, hosts get 503 and keep their batches, the coordinator's own spans stay in the memory channel and then drop and count, and the write is tried again each second. The rules pass fails with the store's error in its text, which reaches the error tracker. When the file opens but the next group cannot be read or settled, `problem:telemetry:clickhouse` opens after 3 attempts, as for a refused insert.
*   **Purge.** The insert under way settles, the rows of purged executions leave the store, then the delete runs in ClickHouse. No new group forms in between. While a group is unconfirmed, nothing is deleted, because the group may still bring rows back. The purge task stays, `system_purge` reports it in `retryLater`, and the next purge takes it up.
*   **Host batch keys** are kept for 90 days, the retention of the `span` table. A repeat later than that brings rows that expire at once.
*   **Rollback.** An older release does not know the file. It sends its own spans directly to ClickHouse, and the file stays as it is. The next release with the store sends the rows and forgets nothing: keys and counts are in the file. Without such a release the waiting rows are lost, normally about one second of them. Two duplicates are possible. A group unconfirmed at the rollback can be stored twice when the older release has made more than 1,000 inserts since. A host batch whose answer was lost exactly at the change between the releases can be stored by both, because the older release does not read the keys.

### 5. Query surface

Operations, under the [data foundation §6](fleet-data-foundation.md#6-operations-for-people-and-agents) permission model. Contract `$defs` are listed below for `contracts/ops.schema.json` (wave 2).

| Operation | Stage | Reply |
|---|---|---|
| `telemetry_summary` | 1 (baseline column in 2) | RED per operation for a window, change against the previous window, drop counter, rules-pass last run, bytes per day |
| `telemetry_trace` | 1 | spans ordered by `start` for a task code or ID, trace ID, execution ID, delivery window, completed coordinator pass or store window |
| `telemetry_findings` | 1 | current findings with exemplars, grouped findings marked with their group cause |
| `telemetry_query` | 1 | spans, or groups per operation, of any stored time range or moment, with filters; no SQL text |

**Permissions.** Project spans need the project grant; system spans (no `project_id`) need the owner. For non-owners the coordinator adds `project_id IN (<granted>)` to every query. **PM agent:** sees all telemetry within its director's rights; the owner's PM sees the whole system. Metadata only; transcripts only through its own transcript grant.

#### Questions about the past

`telemetry_query` asks what was recorded at any time within [retention](#4-storage-transport-retention): what ran at a moment, what took longest, what failed, what a host reported. It adds no recording. Its contract description is enough to use it, and it is offered to agents in Fleet and, with `telemetry_trace`, to [outside agents](fleet-people-access.md#agent-access-hub-outside-agents).

*   **Time.** `at` returns the spans whose interval covers the moment. `from` and `to` return the spans that overlap `[from, to)`, also those that began before `from`. A span is stored when it ends, so running work is absent.
*   **Readings** are the rows written once a minute: `db.statement.<name>`, `db.meter`, `host.heartbeat`, `process.reading` and [Go profiles](#go-profiles). Their `duration_ns` is no interval of work: a statement row's is a sum. A range takes those that start in it, `at` those that started in the minute up to it. Without `name`, `namePrefix` or `kind` they are left out, except that `outcome=error` keeps the statement rows with failed calls. Every other span, a timed `check` span too, counts by its interval.
*   **Failed statements.** A statement row with `db.statement.errors` reads as outcome `error` in every answer, `ok` and `error` filters included, although the stored outcome is `ok`. A group's `errors` counts its failed calls.
*   **Views.** `spans` returns single spans, longest first, by start, newest first or by a statement's longest call, with end, trace, project, task, execution and attributes. `groups` returns one row per service and name with count, errors, refused, items, sum, median, p95, maximum, a statement's longest call and up to five traces, the slowest first. `stepSeconds` splits a row by time step of the span's start. Named `attributes` add their count and, where numeric, sum, median, p95 and maximum.
*   **Filters.** Service, host, name or prefix, kind, outcome, error class, minimum duration, project, task (code or ID), execution, and an attribute present or equal to a value. A task, project or execution that does not exist for the caller is refused with 400.
*   **CI jobs and steps** are not spans. Ask the `github` connection: `workflow_runs_sha` (or `workflow_runs_day`) for the run, then `run_jobs` with its `run_id` for every job and step with start, end and result.
*   **Unknown fields** are refused with the allowed names. This holds for every operation whose schema forbids further fields, at each entry that takes a caller's arguments (`refuseUnknownFields`). Nested objects are checked as their schemas say. A filter whose fields depend on a list (`list_membership`) is checked by that list.
*   **Permissions.** Those of this section, added by the coordinator to every query.
*   **Limits.** Each statement is read only, with 1 GB of memory, 2 threads, 20 s and 400 million rows read; two questions run at once. A reply holds at most 500 rows (50 by default) and 60 KiB of whole rows. `truncated` marks a cut reply, `refused` one without rows, and `narrow` says what to change. `next` is the `cursor` of the same question for the following rows; it counts rows, so spans recorded in between can shift a page. A limit never returns part of a result.
*   **Long spans.** The index `end_idx` keeps the lowest and highest end time of each granule of `span`, so a range question skips the granules that ended before it, wherever their spans began. It needs no upper bound on a span's duration. The schema step adds it and builds it for existing parts in the background; until then the reply is the same and slower.

Measured on 2026-12-25 with ClickHouse 26.8 on an Apple Silicon Mac, 8 cores, on 180 million invented rows (2 million a day for 90 days, 12.8 GiB), with a warm file cache; the production server can be slower:

| Question | With `end_idx` | Without |
| --- | --- | --- |
| Longest 10 in one hour of the day before | 0.19 s, 8 million rows read | 1.58 s, 156 million |
| Spans covering one moment of the day before | 0.11 s, 8 million rows read | 1.30 s, 149 million |

Through the operation: statement groups of one hour 0.8 s, all groups of 7 days 1.6 s and of 30 days 7.3 s, one name over 90 days 0.1 s, the longest spans of 90 days 1.2 s. All groups of 90 days reach the 20 s limit and are refused.

**Completed pass lookup.** A request names exactly one selector: `traceId`, `executionId`, `deliveryWindow` (the longest completed `pass.delivery` in a Unix-millisecond start window, full access only), `pass` or `storeWindow`. Send the exact emitted coordinator pass name in `pass.name`, such as `pass.dispatch` or `pass.payload-storage`. The name must start with `pass.` and have at least one character after the prefix. An invalid name returns HTTP 400 with `Specify the full pass span name` when the window is valid. To inspect a child span such as `payload-storage.process`, look up its containing pass `pass.payload-storage` or read the containing trace by `traceId`. Use `traceId` for known traces of host spans or HTTP requests. Lookups and returned spans follow the permissions above.

Pass lookup takes RFC 3339 `from` and `until` timestamps. The start window includes `from` and excludes `until` at microsecond precision. The default `order: "slowest"` returns the longest visible completed coordinator pass. Use `order: "earliest"` to select the first visible completed root by start time, with trace ID breaking ties. For a dispatch completion gap, query `pass.dispatch` with `from` at the preceding exemplar's start plus one microsecond. With no visible match the reply has empty spans and omits the trace ID. The first actual successor remains unknown if its root is still running, missing or outside the window. A disabled or unavailable span store returns 503. An absence finding's exemplar links to the last observed completion.

**Store reachability lookup.** Full-access callers can send `storeWindow: {storeId, fromMs, beforeMs}` to `telemetry_trace`. It returns up to 500 probe, report and commit checks in start order within the half-open UTC window, with `truncated` when more match. Join the probe trace ID to `fleet.store_probe_trace` and use the report's trace ID to find the HTTP request and any committed update. Probe and report hosts identify the producers. Use the host on the committed row for historical ownership. Confirm a positive probe with a matching probe result or positive report. Missing, dropped and legacy evidence remains unknown.

**Payload-storage write stages.** `payload-storage.process` reports client elapsed time under `fleet.payload_storage.write_`. Each reached stage has a pass total (`<stage>_us`) and the largest sum for one Store write across its attempts (`<stage>_max_us`). The fixed stages are `admission` (pool checkout through BEGIN), `execution_lock`, `archive_lock`, `sql_work`, `settlement` (commit or rollback and pool release), `end_hooks` (synchronous callbacks), and `backoff`. SQL work is the remaining transaction callback time, including setup, SQL round trips, decoding and local bookkeeping, with advisory lock waits, text preparation and Garage verification removed. The deduplicated content INSERT stays in SQL work. SQL work can include waits inside PostgreSQL statements. When writes are attempted, the span also reports `write_attempts`, `write_begun`, `write_committed` and `write_retries` under `fleet.payload_storage.`. Retries count backoffs entered, including a backoff interrupted by cancellation. Failed attempts contribute to the timings for stages they reached. These fixed aggregates omit SQL arguments, row and lock identifiers, and payloads. They require no extra queries or changes to scheduling or retry behavior.

**Payload-storage execution lock attribution.** A coordinator periodic check offers a still-pending initial execution advisory lock acquisition one best-effort sample once it has waited for at least 100 ms. The check reads the current pending attempt without a transaction wake. Its result goes on the payload-storage trace. The coordinator uses a separate PostgreSQL connection, verifies the writer's server endpoint and enables read-only mode after connection validation. The write transaction never waits for the diagnostic query, connection or cleanup. The sample binds the active Store attempt to its server endpoint and backend. For TCP, it also matches the live client address and port inside PostgreSQL. It matches the direct PostgreSQL blocker edge on the waiting lock's database and advisory key. It distinguishes a granted holder, a granted holder itself waiting on another lock, and a blocker queued ahead. The chain's root cause stays unknown. The label comes from the same coordinator's active write transaction, using registered operation names, route patterns or fixed background pass names. An unrecognized transaction or a binding that changes during observation has operation `unknown`. A busy observer, unavailable or different server endpoint, or missed sample leaves attribution unknown. Binding state stays in process memory and clears at settlement. Acquisition, retries, cancellation and settlement keep their existing behavior.

`payload-storage.execution-lock-blocker` rows are child spans of `payload-storage.process`. They carry `fleet.payload_storage.blocker_kind` (`held`, `held_chained`, `queued` or `unknown`), `blocker_operation`, `acquisition_us` and, for a completed observation, `sample_received_us`, the client elapsed time from acquisition start to receipt of the diagnostic query result. The latter fields share the same `fleet.payload_storage.` prefix. A slow acquisition with no matching sample records unknown. A fast acquisition has no sample and provides no blocker attribution. One sample establishes an edge during that acquisition, with no claim about its full duration. The spans carry no database or backend identifiers, lock key or hash, SQL, arguments, or payloads.

**Dispatch stages.** Within `dispatch.place`, `dispatch.queued-ids` measures the queued-ID read and `dispatch.context-read` measures loading placement context when IDs exist. These reads share a snapshot. The context read has up to four sequential children. `dispatch.context.host-snapshots` covers host settings, observations and their in-memory overlays. `dispatch.context.running-counts` covers running counts by host. `dispatch.context.accounts` covers loading and decoding accounts. `dispatch.context.quota-readings` covers quota links and readings. Each measures wall time including query round trips and associated processing on the existing transaction. Transaction admission precedes these stages, and the timings do not separate server execution, waits or client processing. `dispatch.execution-pre-read` measures each execution's read transaction and lock selection before `dispatch.execution`, including read transaction admission and completion. These spans use fixed names. An absent child span supplies no timing for that stage.

Within `promote.enqueue`, `promote.agent-enqueue` measures the enqueue call after session and message preparation. When the task admission check defers a stopped task, both spans record `fleet.hold` with the reason. The message stays queued until the task can run again, and unexpected enqueue failures still record errors.

`dispatch.execution` carries the fixed attribute `fleet.dispatch.quota_wait_unchanged=true` after commit when placement recalculates an effective quota wait that matches the existing wait. The same span's execution identifier can correlate repeated evaluations with decision history. An absent attribute alone leaves an unchanged quota reevaluation unconfirmed.

The quota phase has up to three sequential children. `dispatch.context.quota-links` covers candidate links and current binding-proof validation.
It records total wall time and attempted calls for `AccountQuotaAliases`, account-row reads including decoding, and binding-proof lookups
including any scope changes. The fixed attributes are `fleet.quota_links.<stage>_us` and `fleet.quota_links.<stage>_calls` for the stages
`candidates`, `account_rows` and `binding_proof`. Zero calls means that stage was not reached.
`dispatch.context.quota-binding-proof.sql` is a child span for each `AccountBindingQuotaIdentity` call through row scan.
Its `db.call.ordinal` attribute counts from one within the quota-links span. Dispatch uses a coordinator background
transaction, so the scope helper executes no scope SQL here.
`dispatch.context.quota-route-latest` measures the `ArtLimitReadings` call for the latest visible readings.
`dispatch.context.quota-verified-history` measures the `AccountQuotaReadingsLatest` call and its argument preparation, only when verified quota
members exist. Its child `dispatch.context.quota-verified-history.sql` measures that call through row consumption, after argument preparation.
Decoding reading payloads and merging readings in Go remain in the quota phase. The SQL spans are owner-only system telemetry and measure
client-observed elapsed time. They contain no SQL text, binds, rows, account or binding data, fingerprints, raw errors or backend identifiers.
The cause of elapsed time within these calls remains unknown without positive database evidence.

**CI delivery recovery admission stages.** When coordinator telemetry is configured and an existing trace context is present, `delivery.recovery.readiness` measures the recovery readiness check and each `delivery.recovery.submit-rung` measures one attempted recovery submission rung. These spans are siblings under the existing context, not children of a rung: correlate their time intervals rather than assuming a rung identity. No span means its duration is unknown, including when the stage was not reached, telemetry was off or no parent trace existed. Fixed names add no task data, payload attributes or error outcome (the spans record timing only); ordinary inherited trace identifiers may be present. Their timing is client observed and does not itself identify the cause of a delay.

The existing `delivery.forge-request` span carries `fleet.delivery.ci_recovery_pull_get=true` when GitHub CI recovery calls the gateway for its initial PR read. Cached and deferred reads, token preparation, later recovery reads and other callers omit the attribute. The span measures the coordinator's gateway round trip and carries no added identifiers or request data. To verify concurrency, look for a separate GLOBAL write whose lock acquisition and confirmed commit both fall inside the marked span. A `store.commit` with reason `stale_sweep` confirms a committed change when paired with the successful sweep lock acquisition in its `pass.placement` trace.

**Session title stages.** The `pass.session-titles` trace records candidate and reply reads, claim, gateway preparation, the gateway round trip including the provider response, and settlement as each runs. Database stages include transaction admission and completion. Gateway preparation covers the read token and any snapshot publication it requires. The client span measures the combined round trip and records the gateway's outcome, including `unknown`. These system spans use fixed names and contain no conversation data or session or call IDs.

**Spend summary stages.** The `spend_summary` operation trace measures each read-transaction attempt in `spend_summary.admission`, from before acquisition through setup on success or cleanup on an admission error. Its children record successful pool checkout through the pool's acquisition hook, the interval from checkout to a successful BEGIN callback, and the initial RLS scope-setting call when required. The sibling `spend_summary.rls-refresh` measures the scope-setting call after access refresh, including when the caller uses the owner scope. `spend_summary.handler` measures the typed handler. Its `summary-query` and `completed-tasks-query` children each include the database round trip and sqlc row decoding. Subtract both child durations from the handler duration to obtain remaining handler work, including any other reads. Request work outside the measured stages includes transaction settlement and HTTP handling. These fixed spans add no attributes. An absent stage has no timing.

**Question-list timing.** The `questions_list` operation's existing span records elapsed microseconds under fixed `fleet.questions.` keys. `rows_us` covers SQL and row decoding for the list and the optional owner-only selection. `eligibility_us` sums answer eligibility checks and the question rereads they need. `delivery_context_us` sums acceptance context and answer-delivery receipt reads used to display the reply. `publication_observation_us` sums review-convergence publication lookups and retained change observations. Publication observation time can fall inside eligibility time. `active_linked_executions_us` is the client-observed time of the exact linked-execution query after any scope switch, including scanning its boolean result. It excludes the preceding pending-work query, scope setup and restoration, and the write-side lock check. This time falls inside eligibility. The companion `active_linked_executions_count`, `active_linked_executions_hits`, `active_linked_executions_misses`, and `active_linked_executions_errors` count attempts, true results, false results, and query errors. The operation reports totals once after its read, summing work across all transaction attempts. An unvisited phase has no attributes. The linked-execution measurements contain no per-question breakdown, identifiers, SQL text, error details, or question data.

On the ordinary work-stall card's read-only projection, `generic_stall_observe_us` measures the existing stall observation and `generic_stall_retry_us` measures the whole eligibility check for the Retry action, including its authority check. These two intervals are disjoint within eligibility. The companion `generic_stall_observe_count` and `generic_stall_retry_count` count visited intervals, including calls that return an error. Inside Retry, `generic_stall_pending_before_linked_us` measures the pending-work query just before the linked-execution check, after any widening of scope. `generic_stall_pending_authority_us` measures the later pending-work query under the original scope. These timings cover SQL and result scanning and exclude scope changes. On a homogeneous read of ordinary work-stall cards, linked-execution time and the two pending-work timings can be subtracted from Retry if their calls were all inside this phase. On a mixed read, the existing linked-execution total can include other cards. Publication timing may overlap these phases. Totals for each visited phase include all transaction attempts and report once; a missing attribute means no timing was recorded. These six fixed numeric attributes add no identifiers, per-card values, new queries or new spans.

**Changes-since stages.** A `changes_since` request with no cursor (head) has one child `changes_since.head`; one with a cursor (incremental) has one child `changes_since.read`, covering the change-row lookups and the held check. The operation's server span carries `fleet.changes_since.mode` = `head` or `incremental`. Server-span time outside the child is the surrounding request handling (admission, transaction, reply encoding, HTTP). The spans carry no cursor, project data or payload; no timing is recorded for an absent stage. Fixtures verify the spans on both modes and that a slow phase lengthens only its own span; no pass threshold is set and the production bottleneck is not yet known — read the child against its parent in `telemetry_trace` after deploy.

**Outside-agent MCP phases.** A `POST /mcp` request span has children `mcp.auth` (bearer verification, roster refresh and access resolution; a 401 is outcome refused, a 500 an internal error), `mcp.body` (body read) and `mcp.rpc`. `mcp.rpc` carries `fleet.mcp.method`, one of `initialize`, `ping`, `tools/list`, `tools/call`, `notification` (including any request without an id, which runs no method) or `other`; a caller-chosen method is never an attribute. A `tools/call` adds `mcp.tool.dispatch` (the tool's work, including gateway and database waits), with `fleet.mcp.tool_class` of `fleet-op`, `read`, `artifact`, `database`, `bugsink`, `youtrack`, `site` or `unknown` (unregistered name), `fleet.mcp.tool` with the tool's name (only for a registered tool; a caller-chosen string is never an attribute), and `mcp.tool.audit` (the separate attribution write of a read or failed call; a successful Fleet write records attribution inside its mutation, so that time is part of `mcp.tool.dispatch`). The dispatch span records the verified project when available. It carries no argument, payload, SQL, credential, path or person. A tool refusal is recorded as a service decision and the dispatch span keeps its transport timing outcome. An absent phase supplies no timing. The `database` class is `sql_schema`, `sql_query` and `sql_execute`: the last two run the caller's own statement on a project's database, so their time is the statement's, up to the call's limit; `sql_schema` is one catalog read.

**Overlap with existing operations.** Boundary: telemetry queries spans (operations, latency, errors); [`analytics_query`](fleet-analytics.md#analytics_query) queries work records (executions, tokens, cost, experiments). `telemetry_query` never reports cost, and `analytics_query` never reads spans; a question needing both links them by `executionId`. `usage_summary` was never implemented; cost totals come from `analytics_query`. `executions_get` keeps state; it gains a `traceId` field that links to `telemetry_trace`.

```json
{
  "TelemetryWindow": {"type": "string", "enum": ["5m", "1h", "24h", "7d"]},
  "SpanOutcome": {"type": "string", "enum": ["ok", "error", "refused", "cancelled"]},
  "SpanKind": {"type": "string", "enum": ["server", "client", "internal", "pass", "check"]},
  "OperationStats": {"type": "object", "required": ["service", "name", "count", "errors", "refused", "p50Ms", "p95Ms"], "properties": {
    "service": {"type": "string"}, "name": {"type": "string"}, "count": {"type": "integer"}, "errors": {"type": "integer"},
    "refused": {"type": "integer"}, "p50Ms": {"type": "number"}, "p95Ms": {"type": "number"},
    "previousCount": {"type": "integer"}, "previousErrors": {"type": "integer"}, "baselineP95Ms": {"type": "number"}}},
  "TelemetrySummaryRequest": {"type": "object", "properties": {"window": {"$ref": "#/$defs/TelemetryWindow"}, "projectId": {"type": "string"}, "service": {"type": "string"}}},
  "TelemetrySummaryReply": {"type": "object", "required": ["window", "operations", "droppedSpans", "rulesLastRun"], "properties": {
    "window": {"$ref": "#/$defs/TelemetryWindow"}, "operations": {"type": "array", "items": {"$ref": "#/$defs/OperationStats"}},
    "droppedSpans": {"type": "integer"}, "waiting": {"type": "object"}, "rulesLastRun": {"type": "string", "format": "date-time"}, "bytesPerDay": {"type": "integer"}}},
  "Span": {"type": "object", "required": ["traceId", "spanId", "service", "name", "kind", "start", "durationMs", "outcome"], "properties": {
    "traceId": {"type": "string"}, "spanId": {"type": "string"}, "parentSpanId": {"type": "string"}, "service": {"type": "string"},
    "hostId": {"type": "string"}, "name": {"type": "string"}, "kind": {"$ref": "#/$defs/SpanKind"}, "start": {"type": "string", "format": "date-time"},
    "durationMs": {"type": "number"}, "outcome": {"$ref": "#/$defs/SpanOutcome"}, "errorClass": {"type": "string"},
    "end": {"type": "string", "format": "date-time"}, "projectId": {"type": "string"}, "taskId": {"type": "string"},
    "executionId": {"type": "string"}, "attrs": {"type": "object", "additionalProperties": {"type": "string"}}}},
  "DeliveryTraceWindow": {"type": "object", "required": ["fromMs", "beforeMs"], "properties": {"fromMs": {"type": "integer", "minimum": 1}, "beforeMs": {"type": "integer", "minimum": 1}}},
  "TelemetryPassLookup": {"type": "object", "required": ["name", "from", "until"], "properties": {"name": {"type": "string"}, "from": {"type": "string"}, "until": {"type": "string"}, "order": {"type": "string", "enum": ["slowest", "earliest"]}}},
  "TelemetryTraceRequest": {"type": "object", "properties": {"traceId": {"type": "string"}, "executionId": {"type": "string"}, "deliveryWindow": {"$ref": "#/$defs/DeliveryTraceWindow"}, "pass": {"$ref": "#/$defs/TelemetryPassLookup"}}},
  "TelemetryTraceReply": {"type": "object", "required": ["spans", "hidden"], "properties": {"spans": {"type": "array", "items": {"$ref": "#/$defs/Span"}}, "hidden": {"type": "integer"}, "traceId": {"type": "string"}}},
  "TelemetryQueryRequest": {"type": "object", "properties": {"at": {"type": "string"}, "from": {"type": "string"}, "to": {"type": "string"}, "view": {"enum": ["spans", "groups"]}, "order": {"enum": ["longest", "start", "total", "p95", "max", "count"]}, "service": {"type": "string"}, "host": {"type": "string"}, "name": {"type": "string"}, "namePrefix": {"type": "string"}, "kind": {"$ref": "#/$defs/SpanKind"}, "outcome": {"$ref": "#/$defs/SpanOutcome"}, "errorClass": {"type": "string"}, "minDurationMs": {"type": "number"}, "projectId": {"type": "string"}, "executionId": {"type": "string"}, "where": {"type": "array"}, "attributes": {"type": "array", "items": {"type": "string"}}, "limit": {"type": "integer"}}},
  "TelemetryQueryReply": {"type": "object", "required": ["spans", "groups", "truncated"], "properties": {"spans": {"type": "array", "items": {"$ref": "#/$defs/Span"}}, "groups": {"type": "array"}, "truncated": {"type": "boolean"}, "refused": {"type": "string"}, "narrow": {"type": "string"}}},
  "Finding": {"type": "object", "required": ["rule", "subject", "value", "since", "exemplars"], "properties": {
    "rule": {"type": "string"}, "subject": {"type": "string"}, "value": {"type": "number"}, "baseline": {"type": "number"},
    "valueIsLowerBound": {"type": "boolean"},
    "since": {"type": "string", "format": "date-time"}, "exemplars": {"type": "array", "items": {"type": "string"}},
    "hostId": {"type": "string"}, "storeId": {"type": "string"}, "projectId": {"type": "string"},
    "cause": {"type": "string"}, "groupCause": {"type": "string"}, "questionId": {"type": "string"}}},
  "TelemetryFindingsRequest": {"type": "object", "properties": {"projectId": {"type": "string"}}},
  "TelemetryFindingsReply": {"type": "object", "required": ["findings", "rulesLastRun"], "properties": {
    "findings": {"type": "array", "items": {"$ref": "#/$defs/Finding"}}, "rulesLastRun": {"type": "string", "format": "date-time"}}},
  "SpanBatchRequest": {"type": "object", "required": ["batchId", "spans"], "properties": {"batchId": {"type": "string"}, "spans": {"type": "array", "items": {"type": "object"}}}},
  "SpanBatchReply": {"type": "object", "required": ["accepted", "skipped"], "properties": {"accepted": {"type": "integer"}, "skipped": {"type": "integer"}}}
}
```

`TelemetryTraceReply.hidden` counts spans of the trace the caller may not see (another project). `SpanBatchRequest.spans` items are the ClickHouse column names of [Record model](#1-record-model) in JSON; the route checks them against the host's own `host_id` and refuses rows that claim another host or an `execution_id` not assigned to that host. `SpanBatch*` belongs in `contracts/host-protocol.schema.json`, not `ops`.

### 6. Rules

One rules pass in the coordinator runs every minute (`pass.rules`). Rules read ClickHouse spans or retained PostgreSQL state.

A coordinator checkout that reaches its own timeout while every slot in that pool is checked out emits a
`db.pool.exhausted` check span with the pool name and slot count. It also sends a Bugsink error through the existing
[alert path](fleet-error-tracking.md#5-alerts-become-problems) at most once per pool per minute. Emission does not need a PostgreSQL
connection. A client cancellation or a checkout timeout with unoccupied slots does not establish pool exhaustion.

On read- or write-pool exhaustion, the span includes `fleet.pool.holder_count` and one pair of attributes per observed
checkout, oldest first. The zero-based `fleet.pool.holder.<n>.operation` contains a registered operation name,
matched route pattern, named background pass, fixed work handler name, or `unknown` for an unlabelled caller.
Write checkouts prefer the Store's write-operation label when available.
`fleet.pool.holder.<n>.age_ms` measures elapsed milliseconds from successful pgx checkout to the snapshot.
The release hook clears the holder when pgx starts returning or discarding its connection. Slots in
acquisition or release can count toward saturation without an observed holder. Each snapshot has at most one
entry per slot at the time it is taken. Holder attributes contain only fixed operation labels, ages and a count.
The snapshot describes checkout ownership at expiry. It supplies no history of earlier holders or PostgreSQL wait reasons.
Existing telemetry access, trace linkage and Bugsink alert fields apply.

| Rule | Stage | Fires when | Subject | Cause key |
|---|---|---|---|---|
| `absence-host` | 1 | no `host.heartbeat` for 3 minutes from a host not `removed` and with `intake` not `paused` | host | `problem:host:<id>:silent` |
| `absence-pass` | 1 | by the scheduler's own clock, a waiting pass completed over 3 of its intervals ago, or a running pass has run longer than its longest run of the last 7 days (a run cut short by a release does not count, nor does a run during which the pass had an `absence-pass` Problem, by the history of that Problem). Without such a run, or when the separate read of the longest runs fails, 3 intervals apply to a running pass too; that failure stops no other rule. An open Problem keeps the longest run it was opened against. The clock starts anew with the coordinator process (a release restart is not a stuck pass) | pass name | `problem:absence:pass.<name>` |
| `absence-program` | 1 | on the machine where fleet-update runs as root, no `telemetry.drops` reading for 30 minutes from `gateway`, `publisher` or `fleet-update`, or none at all in 7 days. The nightly backup has its own Problem (`problem:backup:missing`); fleet-watch is the known gap of [programs and doors](#programs-and-doors) | program | `problem:absence:program.<service>` |
| `absence-store` | 1 | the store registry has observed a store, its persisted state is unreachable, and it has had no reachable report for 10 minutes; a store holding sole verified copies of stored artifacts fires at once. A shorter miss shows only in store views. Its Problem shows the count of stored artifacts with their only verified copy there, even when the host has a separate absence Problem | store | `problem:store:<id>:offline` |
| `store-fill` | 1 | latest `store_free` or `disk_free` below the store's `free_space_warning` | store or host disk | `problem:store:<id>:fill` |
| `stuck` | 1 | a running execution its host still confirms, with no stop requested and no activity for 30 minutes (`fleet_run_activity` for `agent_run`, non-delta events other than `resource.observation` for other kinds, or fresh pipeline handoff). A pipeline step whose own pipeline run is stuck is the same signal and gets no Problem of its own; any other child run does. A pipeline run or step with a reserved child already reporting a placement wait is excluded. Span activity and CPU progress from `execution.alive` are target inputs. | execution | `problem:execution:<id>:stuck` |
| `error-spike` | 1 | an operation's error ratio over 5 minutes above 50% with at least 10 calls | operation (client spans: `server.address`) | `problem:error-spike:<service>:<name>` |
| `error-spike` (coordinator HTTP) | 1 | the same five-minute error-spike condition over coordinator server spans | coordinator HTTP operation or route | `problem:error-spike:coordinator:http:<name>` |
| `unknown` | 1 | executions ended with no terminal span; `outbox_failed` rows; spans lost in the last 10 minutes, by any cause; waiting spans are not lost | kind | `problem:unknown:<kind>` |
| `orphan` | 1 | an execution end span with `fleet.orphans` above 0, or a `fleet-launch@…:<execution>` unit still running for an ended execution | execution | `problem:execution:<id>:orphans` |
| `host-saturation` | 1 | each of 5 beats has load above core count, free memory below 5%, or [swap pressure](#host-health-and-pressure-attribution) above 80% occupancy | host | `problem:host:<id>:saturated` |
| `host-cpu-hog` | 1 | same non-worker process sustains at least 80% of a logical CPU across 5 beats | host | `problem:host:<id>:cpu-hog` |
| `host-swap-thrash` | 1 | Linux reports at least 1,024 pages in and 1,024 out in each of 5 beats | host | `problem:host:<id>:swap-thrash` |
| `resource-failing` | 1 | a resource processor item whose retry pause reached its maximum ([prepared resources](fleet-analytics.md#publication-contract)); one system question names them all | resource processor | `problem:resource:failing` |
| `work-stalled` | 1 | a work kit queue whose own selection or failure writes keep failing, at its maximum pause ([prepared resources](fleet-analytics.md#publication-contract)), or whose oldest busy-skipped due item has been overdue for more than 5 minutes (even while other steps commit; naming the queue, lock and overdue age), or a pipeline run that is due and that no worker has taken for 5 minutes | work kit | `problem:work:stalled` |
| `work-stalled` (recorded wait) | 1 | somebody has waited for 5 minutes in the import, GLOBAL or DISPATCH queue of this process, or the oldest gateway call not imported is that old | queue | `problem:wait:<queue>` |
| `process-cpu` | 2 | a process's CPU seconds per beat above 0.9 x the CPU count for 10 beats, or above 3 x its own 7-day median | process on host | `problem:process-cpu:<host>:<process>` |
| `process-leak` | 2 | a process's RSS rises in at least 50 of the last 60 beats and is above 2 x its 7-day median | process on host | `problem:process-leak:<host>:<process>` |
| `error-burn` | 2 | 1-hour and 5-minute error ratios both above 14.4 x the operation's 7-day ratio | operation | `problem:error-burn:<service>:<name>` |
| `inbox-read-budget` | 1 | 24-hour p95 above the operation budget with at least 200 calls | inbox read | `problem:inbox-read-budget:<name>` |
| `latency` | 2 | 1-hour p95 above 2 x the preceding 7-day p95 and above 100 ms, at least 20 calls in the latest hour | coordinator HTTP operation or route | `problem:latency:coordinator:<name>` |
| `cost` | 2 | tokens or credits per task, per experiment, per hour above 3 x the 7-day median; a subscription limit projected to run out before reset | project or subscription | `problem:cost:<subject>` |
| `disk-growth`, `leftovers`, `personal-output`, `cleanup-failing`, `run-frequency` | 1 | as in [host cleanup, section 13](fleet-host-cleanup.md#13-rules) | host, project or subject | `problem:host:<id>:disk-growth`, `problem:host:<id>:leftovers`, `problem:project:<id>:personal-output`, `problem:host:<id>:cleanup-failing`, `problem:frequency:<subject>` |
| `activity-flood` | 1 | one `(kind, group_key, title)` pattern exceeds 50 rows and 25% of all activity rows in the last three hours | system activity | `problem:digest:activity-flood` |
| `indices-coverage-gap` | 1 | the last six hours contain eligible completions and none are represented in Live Lead, or more than 20% of eligible known Live Waste USD for completed tasks is unattributed | live indices | `problem:digest:indices-coverage-gap` |
| `youtrack-stale-open` | 1 | a linked Fleet task has been completed or cancelled for over 24 hours, no follow-up task of the issue is open, and the active YouTrack binding has no confirmed resolution for the issue, or the latest provider observation is unresolved | YouTrack handoff | `problem:digest:youtrack-stale-open` |
| `flow-idle` | 1 | at least 3 tasks are queued or in progress and agent runs total under 0.5 hours in the last 3 hours, with no agent run confirmed in the last 10 minutes | flow of work | `problem:digest:flow-idle` |
| `flow-slowdown` | 1 | agent run hours in the last 24 hours are under half the daily average of the 7 days before, that average is at least 8 hours, and a task is open or failed | flow of work | digest line only (trend rule, no Problem) |
| `flow-wait-share` | 1 | a project has at least 3 tasks completed in the last 24 hours and the median share of their time from creation to completion with no agent run is over 75% | flow of work | digest line only (trend rule, no Problem) |
| `flow-failed-backlog` | 1 | at least 5 failed tasks have had their [triage decision](../contracts/task-lifecycle.md#failed-task-triage) open for over 24 hours | flow of work | `problem:digest:flow-failed-backlog` |
| `flow-owner-wait` | 1 | a question to a person (acceptance, an operator decision not addressed to a bot, an agent question addressed to a person) has been open for over 4 hours; one that states `wait.observeUntil` counts from that time | flow of work | `problem:digest:flow-owner-wait` |
| `owner-question-routing` | 1 | a question addressed to the Fleet owner has blocker `technical` or was taken back unanswered by an agent or a person while its task went on | question | `problem:digest:owner-question-routing` (question IDs in Problem data) |
| `subscription-stall` | 1 | dispatch leaves queued agent work without a candidate, no route takes it by itself, and it reports `subscription:<id>:limit`, `:paused`, `:not-ready` or `:refused` | dispatch cause | `problem:subscription:<id>:<reason>` |

The coordinator evaluates the digest rules from PostgreSQL without model calls. Trend digest rules (`flow-slowdown`, `flow-wait-share`) stay in the digest line and daily owner summary without opening Problems. Other `problem:digest:*` rules create or reuse a held task in project `fleet` and link it as `work` when the Problem opens (phase `watching`, no wake), without a model call. Activity, coverage, stale YouTrack and non-trend flow rules refresh system Problems through the usual rule sync. The digest uses the same queries scoped to the bot conversation’s project. Fleet-wide rule results remain under the existing system findings permissions. Lead coverage is the percentage of recently completed tasks represented in Live Lead. Waste coverage is the attributed percentage of known USD for those tasks, using Live Waste's hourly buckets. An empty denominator reads unknown. Partial spend is marked as such. YouTrack resolution evidence comes from existing provider reads and confirmed acceptance readback. Stuck summaries follow [HAL0 duty](../contracts/fleet-operations.md#hal0-operations-duty). The digest includes the total cluster and victim counts plus the leading clusters that fit.

**Recorded waits.** Each entry of the import, GLOBAL and DISPATCH queues has its operation, its work kit item and its start, from the moment it comes; the first entry is the holder. The work kit records which items its workers run. When every pipeline run in work is in one of these queues, the other due runs wait for it too, because the pass takes further runs only after its workers end. The finding of the queue names the holder, how long it has held, and the runs and passes that wait. Their own `stuck` and `absence-pass` findings get its cause as `groupCause` and open no Problem of their own; an open one closes as usual. Nothing joins by time, text or statement. A pass that is in a queue only for a moment did not cause a long wait. So the finding names a holder only when it has held for at least half of the longest wait that it reports, the due runs join only when every worker has been in the queue for at least half of the oldest due run's wait, and a direct waiter is listed after 5 minutes. Otherwise it says that no holder has held long enough to explain it, and "unknown" where no holder is recorded. The record is in memory, so a restart clears it together with the waits. A queue whose producer has died looks empty.

**Subscription stalls.** The digest rules use dispatch's existing candidate skips only for agent runs left queued without a candidate. A subscription does not block a run that another route takes without anyone acting: a route that passed the subscription checks and waits for a full, overloaded or updating host, or one whose quota is read by a probe on any of its online hosts that had not settled when the pass read the quotas, whether that probe is still in flight or has finished since. Such a run counts for no subscription; a route held by a budget stop does not count as such a route. Each cause that blocks opens one critical system Problem across hosts and projects, at once and without an automatic question. The Problem names the subscription, gives the number of distinct waiting runs and the oldest queue time, and for a limit shows the next reset in UTC from the latest blocking reading's `resetsAt` or reports an unknown reset. Its data names the waiting runs (`runs`) by their conversation and task codes. A reader sees the runs of the projects it has a grant on; the text names none, because the Problem belongs to no project. A skip at the configured `switchPct` uses the same limit cause. The first digest pass after a complete dispatch observation clears a Problem whose cause has disappeared. An incomplete observation keeps open Problems and marks wait details unknown for causes it could not observe. It reports observed counts as a minimum, with `valueIsLowerBound` in the finding and the Problem's data. A digest that opens a Problem under the new key closes its legacy dispatch Problem in the same transaction.

**Flow of work.** The `flow-*` rules answer whether work moves. They read tasks, agent runs and questions in PostgreSQL and need no span store. Agent run time is the time of `agent_run` executions bound to a task, clipped to the window and summed over runs, so two agents working at once count twice. A run that has started and is still preparing or running counts while its host confirms it, up to 10 minutes after the last confirmation; the same end applies in a closed task's waiting share. A run that started over 15 days earlier is not read. `flow-idle` does not fire while the host of any task's agent run, preparing or running, confirmed it in the last 10 minutes. A held task is not counted as queued or in progress. Completed tasks are read for 8 days. A completed task's waiting share is the part of its time from creation to acceptance, or to completion when no acceptance is recorded, outside the union of its agent runs. The rule and the digest use the median over tasks, and the rule reads each project on its own, because a fleet-wide total hides a project that waits behind one that flows. The Problem text carries the number of such projects and the worst share, never a project's name. `flow-idle` is `critical`; the other four are `normal`. A failed flow read leaves the Flow line unknown and raises no flow finding; the other digest rules still run. It keeps the open flow Problems and breaks their clean-pass sequence. An open `flow-idle` Problem closes after two consecutive observed passes without the finding. The digest carries one `Flow 24h` line with the same values: agent hours and tasks closed against their 7-day daily averages, the median waiting share with the worst project's, open tasks, failed tasks awaiting triage, and questions to a person open for over 4 hours. A project-scoped digest reads the project's tasks, runs and questions only.

**Receipt rate.** The PostgreSQL Flow read groups started agent runs by assigned host and UTC day of first settlement. The numerator requires a confirmed execution outcome and a terminal start receipt or a handed-out start or stop command confirmed as stopped without a coordinator stop reason. Use the retained abandonment time for a restored run, even when its actual process end is unknown. Report it in the denominator and in `restored`. Preserve its original `process_closed_no_receipt` classification in `relabelled`. The `flow_receipt_rates` operation returns the counts and fraction for each observed host and day over the requested window. A system read requires full access. A project read requires the project grant. The digest’s Flow line adds the same counts over the trailing 24 hours in its own scope. An empty window has no rate and a failed read leaves the receipt observation unknown. These numbers set no alert threshold.

**Owner questions.** The target is zero technical questions addressed to the owner. The rules pass selects live question rows whose addressee is the Fleet owner's recorded identity. The operations digest adds one line for the current UTC day. It counts questions asked that day by their stored blocker and escalation pair, with missing fields shown as unclassified. It also counts technical questions asked that day, unanswered withdrawals recorded that day, and currently open questions of any age with the longest wait since asking. Project digests scope these counts to their project. The line keeps its totals when the digest size budget requires shortening the class breakdown. If the owner or the query is unavailable, the line reads unknown and existing open routing Problems keep their state.

Question admission enforces the [task lifecycle routing rule](../contracts/task-lifecycle.md#question-classification). The digest retains detection for earlier rows and routing regressions. The rule evaluates every open technical question and technical questions asked or closed since 2026-12-08 00:00 UTC. It evaluates unanswered withdrawals recorded from that same date, using the withdrawal update time. A withdrawal by Fleet itself (no recorded actor, `fleet`, `system:*` or `automatic`) and one after the end of the task do not count, here and in the digest line. This starts duty work at the owner decision and includes older questions still reaching the owner. Matching questions aggregate into one defect-level normal Problem (`problem:digest:owner-question-routing`) with the question IDs and codes in `data` and an auto-linked held task in project `fleet`. Once duty closes the Problem, later passes exclude the already-covered question IDs while new misrouted questions still fire.


The system `indices-coverage-gap` Problem keeps two observations of its current occurrence in `problem_get` data. `indexCoverageFirst` is the first captured alert and `indexCoverage` is the latest. Clean passes preserve both, and reopening starts a new pair. An already active occurrence begins with the first pass that captures evidence. Full-access readers can read the observations. Scoped reads and bot wake text carry the existing summary. Evidence contains task codes and timestamps and omits titles, execution IDs and raw delivery or pricing payloads.

Each observation records its UTC as-of, the completion interval `(from, asOf]`, the Lead milestone interval `[from, asOf)`, and the Waste bounds rounded outward to include both edge hours. Lead coverage excludes completions whose canonical milestone falls outside the Lead interval. Lead evidence retains the total and eligible completion counts, counts exclusions by canonical milestone and reason and includes up to five task codes with completion and canonical milestone times.

Waste coverage excludes from both sides of the ratio known USD of unattributed runs that ended after the latest linked site confirmation and started, or ended, by task completion, when every retained release link has known site timing. This work falls outside the index's delivery interval. Failed and retried runs retain their attribution. When any linked release has missing site timing, unattributed USD still counts against coverage. Waste evidence retains the original known and unattributed USD, the amount excluded as post-site work, and run-hour counts for incomplete timing or hourly allocation, incomplete USD pricing and unattributed work. The counts can overlap. For each spend hour it records gaps in Fleet site history and whether spend extends outside that coverage. The partial flag uses the existing hourly spend calculation. A running run and a run without a USD price add nothing to either side of the ratio.

All new keys start with `problem:` so the dispatch sweep, which withdraws any `host:`, `execution:`, `subscription:`, `placement:` or `budget:…:reached` cause it did not compute, never touches them. Rule results feed [Problems](fleet-system-management.md#problems-anomalies-with-a-bot-owner), which groups them, shows their present text and value next to the value at opening, and closes them as conditions clear. `stuck` uses 30 minutes until stage 2 replaces it with the execution kind's own 7-day p99. A rule with no baseline yet (cold start: less than 7 days of rollup) does not fire.

Coordinator HTTP findings use server spans named for the known operation or the matched route pattern. The app shell has one normalized route, and unmatched requests use a fixed name. HTTP error spikes use the recorded HTTP outcome, with refusals contributing only to volume. Coordinator server spans for `GET /mcp` with HTTP 405 signal that the optional MCP GET stream is unavailable. That 405 is recorded as a refusal. These spans stay in HTTP telemetry and are excluded from the spike's call count, error count and exemplars. Other spans keep their existing error-spike grouping. Latency uses completed successful and failed calls in whole UTC minutes. The host poll and browser stream use transport wait time, so neither contributes to request latency. Refusals are outside the latency sample and its baseline. A long-poll contributes its duration without the requested wait, a browser access request without its wait for an outside site's sign-in, and a `GET /mcp?file=` download without the time its writes wait for the client. Opening and reading the stored copy stay counted, and the download records them as `result.*` child spans ([rollup](#4-storage-transport-retention)). A latency rule needs seven days of rollup coverage and baseline observations for its subject. Its absolute floor is 100 ms, the usual limit below which a person perceives a response as instant and the smallest [inbox read budget](#inbox-read-budgets): without it, `GET /{_}` at 0.2 ms against 0.08 ms reopened one Problem five times. A p95 at or below the floor opens and reopens nothing and counts as a clean pass, so a slowdown that stays under it is not reported. Findings and Problems include exemplar trace IDs. A successful evaluation without the finding advances the existing clean-pass count. An unavailable span store or a cold rollup preserves the affected request Problems and breaks their clean-pass sequence.

### Inbox read budgets

Every rules pass checks the last 24 hours of completed coordinator server calls for the five [inbox budgets](fleet-data-layer.md#what-keeps-it-from-drifting). The query includes successful and failed calls. For `questions_list`, it counts only spans marked as list reads. A rule opens one Problem per operation when p95 exceeds its budget and reports the sample count and slow trace examples. An unavailable telemetry read leaves the operation unknown and preserves any open budget Problem. Fewer than 200 calls open no Problem, and an open one stays while their p95 is above the budget. An observed p95 within budget, from any number of calls, and a day without calls advance the normal clean-pass count.

**When the span table is behind.** Rows wait on the coordinator's disk during and after an outage, so a missing row need not mean silence. The rules know the age of the oldest waiting row, or since when the store takes no writes, if that is earlier. `absence-host` measures silence up to that moment, so a pause of a few seconds changes nothing; `absence-pass` reads the scheduler's own clock. From the silence limit of a host (3 minutes) on, the span rules, the latency rule and the inbox budgets do not evaluate and keep their previous findings, as they do when the span store does not answer. Their open Problems stay too, also when a restart has emptied the findings in memory; only that of a removed or paused host closes. Host health and disk capacity need no such check: they already treat a host without a fresh heartbeat as unknown and keep its open Problems.

**When the watcher is down.** After 3 failed insert attempts in a row the coordinator opens `problem:telemetry:clickhouse` in Postgres directly. The first stored group closes it, also when the coordinator restarted during the outage. Telemetry reads report the last successful rules evaluation. The findings reply marks its snapshot stale when the span store is unconfigured, after a failed evaluation, before the first successful pass, or when the last successful pass is older than 3 minutes. If the coordinator itself is down, nothing fires; `/api/health` and the existing provider checks remain the outside view.

### 7. Spans and the audit journal

These are two records with two jobs. Neither replaces the other.

| | Span | Audit journal entry |
|---|---|---|
| Question it answers | how long, did it work, where | who changed what, from what to what |
| Store | ClickHouse | Postgres, same transaction as the change |
| Loss | possible at a bound (counted) and in a crash (about the last second, not counted) | never: the change fails if the entry fails |
| Volume | every unit of work | only state changes by people, agents or Fleet |
| Content | metadata | previous and new value of the changed field |

An operation that writes a journal entry also gets a `server` span; the journal entry stores the span's `trace_id`, and the span gets `attrs['fleet.journal_id']`. The journal is designed in [system management, Audit journal](fleet-system-management.md#audit-journal).

### Service decisions

A decision is what one service observed at a boundary. A request can reach several boundaries. Count the request once at the boundary under examination, and correlate related evidence by the service's call ID, trace and span, command, or execution ID. Never join records by similar text or times. Request admission, provider effect, recovery and receipt of an expected result are distinct observations.

| Boundary | Existing record | Before project or attempt binding |
|---|---|---|
| Coordinator HTTP and operation admission | Server span, operation's own receipts and state | Routing, authentication and parsing can finish with only a server span |
| Executor command admission and settlement | Command receipts, preparation events and execution spans | An invalid command can be refused before the host journal accepts it |
| Gateway call | Server span, call spool, ingested call row | A malformed route has only a span. An unbound call may have a spool line and no attributable execution |
| Bot and conversation | Coordinator operation span, scheduled bot admission span, committed bot run or queued request and execution history | Validation or authorization can end before admission. A queued request confirms intake, not a started turn |
| Outside agent | Hub server and RPC spans, Hub `tool_run` with its existing Gateway join when applicable | Origin, bearer, session and RPC validation can finish before a tool run or authorized project exists |

Use a closed outcome (`ok`, `refused`, `error`, `cancelled`, `unknown`) and reason (`none`, `parameters`, `permission`, `conflict`, `cancelled`, `timeout`, `unavailable`, `unknown`). Ambiguous responses, including a concealed 404 and an unconfirmed external effect, preserve what the boundary actually knows. Store the classification version with the decision. The evidence carries its observation time, its source-local attempt identity and any authorized work identity already bound there. Missing fields remain unknown. Trace decisions use `fleet.decision.version`, `fleet.decision.outcome` and `fleet.decision.reason` on the existing span. The end time is the observation time. These attributes describe the decision even when the outer protocol reports successful delivery of a refusal. Transport counts and existing health classifiers keep their meanings.

A coordinator request body that fails to arrive answers 504 `Body not received`. Its decision follows the read failure, which the reply does not carry: a cancelled request is `cancelled`/`cancelled`, a network failure that is no timeout is `unknown`/`unavailable`, and a deadline is `error`/`timeout`, as is any other read failure.

The safe evidence reference is the source's own identity. Trace detail uses the existing authorized trace read. A gateway call and its Hub row can describe two boundaries of one attempt. The shared call ID relates them, and the existing `agent_gap` may explain a refusal without adding an attempt. Keep `tool_run` outside the ordinary work feed. Unknown project stays unset. Only an already-authorized system read can see unbound observations, and a project scope is required before giving an observation to a project reader. Withhold the observation, not the span that carries it: every request's root span carries a decision. An outside agent with full access reads such a span without its `fleet.decision.*` attributes, its filters and aggregates over those attributes count only spans with a project, and `hidden` of `telemetry_trace` counts every span of the trace that the reader does not see. Retain no command, argument, message, secret, or new identity claim in a decision.

Read trace decisions with `telemetry_query` and an attribute filter on `fleet.decision.version`, then open the trace in `telemetry_trace`. Use the gateway call ID for the spool and its ingested row. The spool's `decisionVersion` describes the stored status, outcome, error code and SQLSTATE. Bound call rows may carry `gatewayDecision` and `hubDecision` independently. A restamp of connection health classification is separate from either decision.

For a shared call ingested before the Hub binds its project, the provisional row keeps the spool's version with its original reply fields. The Hub uses those fields during the merge, before replacing the shared outcome. If the Hub writes first, ingest attaches the gateway decision to the scoped row. A transfer's recorded start is preserved under `gatewayStartedDecision`, alongside its terminal `gatewayDecision`. Each carries its own observation time.

Scheduled bot intake records `bot.wake.admission` for each attempted admission, with a project and known bot, trigger and conversation references. A running turn or a queued Problems wake can produce a conflict without a new run. The span describes the admission decision. Committed queue or run history confirms what persisted.

The existing change feed keeps work transitions in the transaction that observed them. State-bearing Problem and execution changes carry the observed state, so a closed Problem or recovered execution cannot overwrite an earlier transition before a reader returns. Task transitions use the existing task snapshot. Ordinary change rows without a state transition and older rows without state evidence carry no new transition. A correction is a later observation with its own sequence or source ID. Retain the earlier observation, including the started and completed phases of one call when the source records both. Existing wake routes and owners apply. Readers for new reactions stay silent until the SHADOW agreement passes.

#### Control scenarios

For each boundary in the table, run the ordinary successful request and refuse one before start. Use an isolated dependency and check cancellation, deadline and unavailability wherever the boundary can observe them. Exercise wrong scope separately from bad arguments and conflict. Compare submitted counts at each boundary with distinct persisted source IDs, and report rows lost before the service was reached, in telemetry transport or at ingest as gaps. An unavailable recipient can be observed by the caller. It cannot confirm receipt.

With a disconnected reader, record failure and recovery, then read both work transitions in sequence and check the referenced work. Check the original failure, recovery and receipt of a required result separately. Repeat a read and check that it adds no work. Compare a scoped read with an authorized service read of an unbound refusal. Include a gateway call represented by both Hub and ingest, plus a classified gap for that call. Verify existing ownership and Q-FLT-2173 against the same data. These scenarios are executable acceptance checks for RECORD and its consumers. Unexercised routes and missing observations are reported with the installed version.

### Subscriptions and replay

`signals_read` and `signals_ack` serve every subscription from the change feed and its existing owners. They are agent and Hub tools. They wake nobody and add no rights, page or pipeline. Wakes stay off until the SHADOW agreement passes.

**What an event records.** `fleet_change()` stores, on the row of a task, run or Problem transition, the state, the cause and the owner observed in that transaction. A read never takes them from the current row. A new row follows a change of state, cause or owner. A correction is a later row with its own sequence, and the earlier one stays. The `episode` names the failing object (`task:<id>`, `execution:<id>`, `problem:<id>:<reopened>`), and `version` is the row's sequence. `id` is stable across reads. The reply carries closed cause codes (the run's cause from [the vocabulary](../../contracts/vocabulary.json), the task's wait kind, the Problem's cause or rule), IDs and states. It carries no command, argument, message, conversation ID or secret.

**Channels.** Each event belongs to one channel. The reply names the channel's recipient and action.

| Channel | Recipient | Action | Carries |
|---|---|---|---|
| `launch` | dispatcher | Check why placement refused and the time to start | runs that wait for a host (`preparing` with a wait reason), placement Problems |
| `services` | duty | See which executor, gateway or browser refused and which work it hit | failed or unconfirmed runs from a host, provider or preparation cause, other Problems |
| `tools` | agent | Fix the parameters, permission or conflict, or take the allowed next step | runs refused for input, permission, secret, key, budget or reference, agent gap Problems |
| `results` | task owner | Check the required result and resume the work | task transitions, runs that delivered nothing or ended otherwise, result recovery Problems |
| `completeness` | master | See lag, gap or an uncovered source and start reconciliation | absence and telemetry Problems; `gap`, `held` and `notes` of every reply |

A single refused tool call is not in the feed: the agent has its reply, and `analytics_impact` counts it.

**Views.** `worker` shows the caller's own work: the task of a proven task run, else the tasks and runs they direct. A task run gets this view whatever it asks for. `duty` adds groups by cause with the affected task IDs, so three tasks with one cause are one group; a group covers one page. `master` defaults to the consequences `failed`, `blocked`, `held`, `succeeded` and `resolved` and filters by project and consequence. `operator` shows everything. Details stay behind `task_get`, `problem_get` and `telemetry_trace` with their own checks. Events of a conversation without a task reach only the person who directs it.

**Position.** A subscription is a name of one person with one view and filter; a changed filter is a new subscription. A task run's names are its own. `signals_read` returns the events after the stored position and a `cursor`, and changes nothing: a repeated page holds the same IDs. `signals_ack` stores the cursor after the reader processed the page, and only moves forward. Read the next page with `after` before acknowledging it, or acknowledge and read again. A page ends at the row limit or at 48 KiB of events, under the Hub's reply limit, and `more` says so; the cursor never passes an event the reply does not hold. A snapshot over 32 KiB sets `snapshotTruncated`: list the rest with `tasks_list` and `problems_list`.

**Gap and reconciliation.** The feed keeps 24 hours. A new subscription, or one whose position is older than 23 hours, gets `gap` with the reason and a `snapshot`: the waiting, held and failed tasks, the open Problems and the runs that are unconfirmed, waiting, or failed since the lost position. The snapshot is current state, marked `current`; an expired position still gets the rows the feed holds after it, and only the pruned ones are lost. `held` means committed rows wait behind a running transaction; the position does not pass them.

**Rights.** Row-level security applies at each read, so a removed grant ends delivery. Through the Hub one call names one granted project, and the connection is checked again on each call. A record without a project reaches only a caller with all projects.

**Replay check.** Whether a repeated read of one position returns the same events is observed by Fleet itself for an outside Hub reader: [signal replay receipt](../contracts/task-lifecycle.md#signal-replay-receipt).

**Control scenarios.** Read and acknowledge, disconnect, cause a failure and a recovery, read again: both rows arrive in order, and a second read without acknowledgement repeats the same IDs. Three failed tasks with one cause make one duty group. A worker sees only its own task. A grant removed between reads ends delivery. A position older than the kept history answers `gap` and a snapshot.

#### Shadow reconciliation

Addressed reactions to signals are [triggers](fleet-triggers.md#data-model). A new one starts with `shadow: true` and is switched on only after its record matches the feed.

**Record.** Each shadow pass writes one `trigger_log` row with reason `shadow`. Its `cause` lists two kinds of entry. An entry with `text` is a message the trigger would send. An entry with `episode` is a feed event of the trigger's project: its channel, consequence and cause code, `woke` when this pass would send for that row, and `own` when it is the target's own run. `progress` events and conversations without a task are left out. The row's time minus the entry's `at` is the delay. One record therefore holds, for one interval, what the duty rule would do and what the `master` view shows. An external master has no wake: its side is its own `signals_read` over the same interval.

**Comparison.** Take a full 24 hours of rows. Report the failed and blocked episodes without `woke` and why, episodes sent more than once, any `woke` on an `own` entry, gap entries, the delay, the number of distinct threads per pass, and the tokens of the runs on the affected tasks. `woke` is the condition's match. It does not model pause, debounce or a busy target. Problem events never match a shadow rule: a duty's Problem wakes come from its pending list. A single refused tool call is in no entry; count project-selection and permission refusals apart with `analytics_impact`, and a `409` means the decision is read again.

**Switching on and back.** After every condition matches, save the trigger with `shadow: false`. It starts from the current head, kept in a `live:<revision>` row. Events between the last shadow pass and that position are in the feed and wake nobody. With any mismatch, leave it in shadow. To roll back, save `shadow: true`: the cursor stays. Do not roll back by disabling, because enabling starts from the head again.

**Collector failure.** A shadow pass that cannot read a work fact fails alone: the trigger keeps its cursor and shows `lastError`, other triggers and task execution go on, and the next readable pass records the missed rows. A live trigger does not read these facts.

### 8. System screen: read half

One System screen (owner decision), built from `packages/ui`. Telemetry supplies the read panels; [system management](fleet-system-management.md#system-screen) supplies the actions and the layout.

*   **Services:** one row per service and host: version, RED for the last hour from `telemetry_summary`, drop counter.
*   **Hosts:** heartbeat age, load, memory, disk free, store free from the latest `host.heartbeat`.
*   **Findings:** `telemetry_findings`, each with exemplar trace links; stale marker from `rulesLastRun`.
*   **Trace view:** `telemetry_trace` as a tree with durations; reachable from findings, tasks and executions.

### 9. Browser errors

Spans cover server-side work and the browser's two waits ([Programs and doors](#programs-and-doors)); JavaScript errors of the operator app, and unexpected errors and panics of the coordinator and the executor, go to Bugsink, the shared error tracker. Agents read them through the `bugsink` connection and the owner gets new issues in Needs you ([error tracking](fleet-error-tracking.md)). Fleet keeps no error store of its own.

### 10. Agent gaps

What agents lack, read as data: failed agent tool calls and dispatch skips use [gap rules](../../config/agent-gaps.json). Failed gateway calls use the [call outcome class](fleet-connections.md#call-outcome-class). A caller code must recur across multiple callers on the same connection and tool in the observation window to count as a developer finding (`gateway-rejected`).

*   **Sources.** Agent: a tool block with state `failed` in a stored event of an agent run (`fleetNormalized.blocks`); its text is the tool's output, or the Codex item's error when the output is empty; its server is the MCP name prefix or the Codex item's server. Gateway: a `tool_run` row of spool ingest with outcome other than `ok`; its text is the call's `errorCode`. Dispatch: a queued agent run whose wait detail only a changed setting clears ([dispatch](fleet-people-access.md#6-dispatch)); its text is the skip reason, its tool the cause kind (`forge`, `placement`, `roots`, ...), one row per execution and cause (id `dispatch:<execution>:<cause>`); reclassification reads the row's stored line again.
*   **Rules.** In order, the first whose source, `shell`, optional `tools` list and `match` hold wins; `class` may take match groups, `{tool}` and `{connection}`. `skip` records nothing (a gateway error the agent saw is counted from the call row; a local server not up is no gap; a `problem_update` HTTP 409 `"The problem is closed"` is an expected concurrency conflict rather than a gap, including when returned as a settled rejection through `agent_tool_result`, while owner/authority refusals and unrelated 409s remain `fleet-refused:problem_update`). A shell command no rule names is no gap: its exit status is the program's answer. Any other unmatched failure is `other` with its decisive line (the first line naming an error).
    Node's `listen EPERM: operation not permitted` retains the socket failure line under `sandbox-network`. That class records a network symptom whose cause still needs confirmation.
*   **Classes.** `missing-command:<name>`, `missing-module:<name>`, `sandbox-write`, `sandbox-shm`, `sandbox-network`, `sandbox-code`, `approval-denied`, `tool-unavailable:<tool>`, `browser-unready`, `auth-unready`, `model-unsupported`, `fleet-refused:<tool>`, `fleet-unconfirmed:<tool>`, `mcp-refused:<connection>/<tool>`, `gateway-unknown-tool`, `gateway-quota`, `gateway-rejected:<connection>/<tool>`, `database-error:<connection>/<tool>` (a SQL call the database itself refused, with its SQLSTATE as the line; never counted as `gateway-rejected`; an unavailable or broken database stays `gateway-provider-down`), `gateway-provider-down:<connection>`, `other`. Each family names its controlling setting (`setting`: kind, the file or operation, what a fix there does for every future agent).
*   **Storage.** `agent_gap`: one row per classified failure (event id and block index, or the call id), on the agent run that lacked something (a gateway call's parent run, else the call's row), with the rules digest. Host, harness, profile and project come from the run. `agent_gap_pass` records each classification of a window with the rules it used; the `agent-gaps` pass (at start, then hourly) classifies the recorded gaps of the last 30 days again when no pass used the current rules. Only `rules` and `shellTools` count as the rules here: an edited label, setting, reason or finding threshold classifies nothing again. The pass reads the runs that hold a gap of other rules, so a restart continues with the runs that are left. A failure that recorded no gap before (a `skip`, or a shell command no rule named) keeps none until `agent_gaps_reclassify` (owner) reads every run of the window on request.
*   **Findings.** A `database-error` refusal whose SQLSTATE class (its first two characters) the family lists in `noFinding` (42, 22 and 21: a mistake in the agent's own statement, not a missing ability) never counts towards a finding or its verdict, corrected or not (owner decision Q-FLT-2173 for 42703, 42P01 and 42501; the others are our extension of it for the same reason); `agent_gaps` still shows it. A class other than `other` with at least `finding.minCount` failures in `finding.minExecutions` agent runs over `finding.days` (defaults 10, 3, 7) opens a finding (`agent_gap_finding`, Fleet project) and a problem, cause `gap:<class>`, source `agent-gaps`, owned by the system duty bot. The bot works it in its problem conversation with the class's counts, breakdowns, examples and setting; the bot has the fix made as a pull request in taskqorg/fleet and names it with `agent_gaps_link {class, pr}`. The finding waits for a versioned native release sighting on the coordinator and every version-reporting host seen in the last hour. A sighting may be an exact install or a retained availability observation of a later build. The release target must contain the pull request's merge commit, confirmed by exact SHA equality or GitHub ancestry. Missing sightings or unconfirmed ancestry leave the finding linked. The latest of the first qualifying sightings supplies the change point (`changeAt`, the sparkline marker) and its observed build supplies the finding's release. `finding.watchDays` (3) after it, the class's failures per agent run in the same span after and before decide: at most `finding.fixedRatio` (0.5) of the before rate closes the finding and its problem as fixed; otherwise the problem reopens as still failing with both rates. An open or still-failing finding whose class falls below the threshold is dropped with its problem; a fixed class that passes the threshold again opens a new finding that names the earlier pull request. States: open, investigating, dismissed, linked, watching, fixed, still-failing (`agentGapFindingTransition`, the only writer).
*   **Read.** `agent_gaps` (agent tool): per class the count, the previous window's count, daily counts with empty days, distinct executions, counts by host, harness, profile, tool and project, the five newest examples (one per execution, with the app path of its conversation, task or Lab experiment), the setting and the class's finding (a finding's class shows even with no failure in the window); filters by class or family, host, profile and project.

#### Run health

- Ingest checks the classified Fleet tool errors in the current batch against retained Agent gap rows for that execution. Two distinct calls of the same Fleet error class in a preparing or running agent execution open one Problem for that run and class. The Problem retains the host, harness and account. Ordinary shell exits and unclassified failures contribute no run alert.
- The executor samples the worktree before the harness starts, at each turn boundary and at exit. A sample records HEAD, the changed-file count and a worktree digest, and whether the local remote-tracking ref confirms the current branch head. The publisher's retained delivery evidence covers publication through Fleet. An unavailable sample stays unknown.
- Fleet compares samples with the start of this execution and retains the last observed edit, commit or push and its observation time. A successful native edit or commit report without a corresponding observed effect opens a Problem at the turn boundary. Fleet also checks the exit sample. For the Fleet project, a Codex file change confined to the worktree's Git-ignored [working-paper directory](fleet-docs-governance.md) `.egm/` carries no worktree edit claim. Mixed changes and changes with unknown paths still carry the claim.
- The existing no-source-edits Problem opens on the same worktree observation and follows the same routing. Its class is `blocked, diagnostic kept` when a stored `blocked-diagnostic` artifact has the same execution ID, and `no source edits` otherwise. The Problem names the class and links the stored diagnostic. Fleet classifies by execution ID without comparing paths or clocks. Storage that finishes after the Problem opens and purges of its diagnostic refresh the classification, text and link in place while preserving the Problem's state and routing.
- A Fleet Codex commit confined to a linked working-paper checkout carries no commit claim on the sampled checkout. The classifier requires a successful same-turn creation of that linked checkout, the same recorded command working directory, and one successful Git commit report matching the linked branch. Unknown targets, mixed command chains and other commit claims retain the existing observation check. Publication and task delivery use their own evidence.
- After the normal artifact wait, a task worker with a confirmed empty run and no stored result, open question or observed delivery finishes as failed with cause `nothing_delivered`. The existing work-stall path routes that cause. An open question carries work only while it awaits an answer. A change closed without merge is not an observed delivery: a run after a review replan that leaves only that closed change, as T-CBZ-173 did, is `nothing_delivered`. Delegations and conversations started by the run, or by an earlier run of the same task conversation, that are still working are an outstanding handoff. A wake or child-result turn that started no helper itself waits on the earlier ones, such as a child-result wake while another helper works; an owner's message does not. A helper run held by a defect-class placement cause is not active work. A turn that starts a helper gets that credit once per conversation: when the previous turn there already passed on a handoff, it is `nothing_delivered`. On a task that awaits no delivery, a wake or child-result turn keeps a result that an earlier run of the same task conversation delivered: that run succeeded, reported success, stored a result original and was not rejected. Such a turn is not checked against the task's artifact rules, which the delivering run met. An owner's message answered with no change gets no such credit. A diagnostic run can deliver a stored result without changing a repository. Executor diagnostics never count as results. Review reports and visual regression evidence alone do not deliver implementation work. A run with a successful worker report, a non-blank summary and an unchanged worktree is finished, not `nothing_delivered` ([finished run with no change](../contracts/task-lifecycle.md)). A result-only brief declares `completionRequirements.resultOnly` so worktree effects alone do not satisfy it. A new host that cannot sample the worktree leaves an explicit failure cause when no result, question or delivery establishes progress. Older hosts without samples remain unknown.

## Settings

All numbers in this design are settings; these are their defaults, tuned from the first week of data.

| Key | Default |
|---|---|
| `telemetry.enabled` | true |
| `telemetry.flushSeconds`, `telemetry.flushRows` | 1, 1000 |
| `telemetry.staleMinutes` | 3 |
| `telemetry.attrMaxBytes` | 256 |
| `telemetry.lsofEvery` | 10 beats |
| `telemetry.processUnits` | coordinator, gateway, executor, fleet-update, postgres, clickhouse, garage, cloudflared |
| `rules.<rule>.*` | the factors in the [rules table](#6-rules) |

## Shared parts

| Part | Designed in | Used by |
|---|---|---|
| Audit journal, and how it differs from spans | [system management](fleet-system-management.md#audit-journal); difference in [§7 here](#7-spans-and-the-audit-journal) | both |
| Problems: rule results and direct signals with a bot owner | [system management](fleet-system-management.md#problems-anomalies-with-a-bot-owner) | rules here, cause list there |
| System screen | layout and actions in [system management](fleet-system-management.md#system-screen); read panels in [§8 here](#8-system-screen-read-half) | both |
| Host readings (disk, store free) | `host.heartbeat` here | `store-fill` rule, System screen, purge preview |

## Alternatives Considered

### specq telemetry contract as given (CoreQ observation, DashQ global store)

*   **Pros:** written already.
*   **Cons:** built for prototypes Fleet replaces; a second store.
*   **Reason for rejection:** Rejected by author (owner direction): specq, CoreQ and AssetQ are prototypes; Fleet replaces DashQ.

### OpenTelemetry Go SDK and Collector on every host

*   **Pros:** standard exporters, wide tool support.
*   **Cons:** many modules and a process per host for what a few hundred stdlib lines do.
*   **Reason for rejection:** Rejected by author: stdlib first ([fleet-stack](fleet-stack.md)); data foundation A12 already rejected the collector. Fleet keeps OTel names and the W3C format, so a later switch is a mapping, not a redesign.

### Metrics as separate series (Prometheus, OTel metrics)

*   **Pros:** cheap long-term counters.
*   **Cons:** a second store and shape; RED is derivable from wide spans.
*   **Reason for rejection:** Rejected by author: one store; the rollup view gives the cheap read path.

### All four data foundation tables merged into one `span` table

*   **Reason for rejection:** Rejected after review: `event` is the ordered per-execution stream Phase 4 relies on; `measurement` carries cost with `basis`.

### `ReplacingMergeTree` dedup by `span_id`

*   **Reason for rejection:** Rejected after review: it dedups by sort key only, and reading with `FINAL` on every aggregate costs every query. Insert tokens instead.

### Spans inside the execution outbox

*   **Reason for rejection:** Rejected after review: outbox requires `executionId`, and telemetry must not delay state events.

### One span per idle poll

*   **Reason for rejection:** Rejected by author: about 1M no-op rows a day; folded into one heartbeat per host per minute.

### Baseline rules scanning raw rows every minute

*   **Reason for rejection:** Rejected after review: baselines read the per-minute rollup.

### Spans as the audit journal

*   **Pros:** one record.
*   **Cons:** spans are dropped under failure by design; an audit must never be.
*   **Reason for rejection:** Rejected by author: different loss rules; the two link by `trace_id`.

--------------------------------------------------------------------------------

## Non-Functional Requirements

*   **Never blocks.** The writer channel is non-blocking; a full channel drops. The writes to the store and the inserts run off request goroutines. Measured by the stage 1 test "ClickHouse stopped".
*   **Overhead.** One span is about 300 bytes in memory and one map; the target is under 1% CPU on the coordinator at current load, checked with `go test -bench` on the handler wrapper.
*   **Privacy.** Attributes are set only through `Span.Set`, which refuses keys outside an allow list per kind (counted in `attrs['missing.attrs']`, not silently lost) (`http.*`, `server.*`, `db.*`, `gen_ai.request.model`, `fleet.*`) and values longer than 256 bytes. Error messages never go into spans; `error_class` does, and `fleet.error` where the operating system or the Go library has fixed words for the cause.
*   **Cardinality.** `name` comes from route patterns and fixed pass and call names. A test fails when a span name contains a digit run longer than 6 or a UUID.
*   **Rollback.** `telemetry.enabled = false` stops writes and rules. The table and routes stay.

## Risks & Mitigations

*   **Span loss during an outage.** A ClickHouse failure loses nothing until the [store on the coordinator's disk](#store-on-the-coordinators-disk) reaches a bound, and changes no work outcome. If an executor cannot reach Fleet, its span outbox keeps more than a day of batches and then the newest. Host-side evictions and coordinator-side drops are observed separately. SQLite reuses freed journal pages and checkpoints the WAL automatically. The span payload bound does not compact the journal or cap the space used by other tables.
*   **A rule that fires on noise.** Every factor is a setting; the owner bot changes it through a pull request, and a noisy problem never reaches Needs you.
*   **Attrs growing without bound.** The allow list and value cap in `Span.Set`.

## Detailed Implementation

Wave 1 renames Go files, so this list names packages and areas, not file paths.

### Stage 0: structured logs

1.  Coordinator: replace every `log.Printf` with `log/slog` using a JSON handler; executor and gateway get the same handler. Why: one log format with `trace_id` before spans exist.

### Stage 1

1.  **Package `obs`** (create): span type, context keys, `Start`, `End`, `Set` with the allow list, `Handler`, `Transport`, `Pass`, the writer (channel, store, sender, loss counters), W3C `traceparent` parse and format, `error_class` list, HTTP outcome mapping. Tests: parse and format round trip; outcome mapping table; full channel drops and counts; `Set` refuses keys outside the allow list.
2.  **Coordinator main and router:** wrap the whole mux with `obs.Handler` outside both route tables; set span `name` from the matched route pattern or operation name; map the status and the new `HTTPError.reason` to outcomes. Wrap the HTTP clients for ClickHouse, Garage, GitHub and providers with `obs.Transport`.
3.  **Coordinator passes:** wrap each pass call site with `obs.Pass`: dispatch, reconcile, totals, placement, update check, connections refresh, Lab scheduler loops, rules, backup. Stage 1 starts by listing every `go`-started loop in the coordinator package with a grep for `time.NewTicker` and `time.Tick`; each found loop is wrapped or recorded as not a pass in the PR description.
4.  **Coordinator dispatch:** `dispatch.route` span per placed execution.
5.  **Coordinator ClickHouse writer:** synchronous HTTP insert from the store, settings `clickhouse.url` and `telemetry.enabled`; on 3 failed attempts open `problem:telemetry:clickhouse` with `problems.open`, close it with `problems.close` on the next stored group.
6.  **Coordinator route `POST /api/hosts/spans`:** host-secret auth as other host routes; decode `SpanBatchRequest`, refuse rows with another `host_id`, write the rest to the store under host and batch id.
7.  **Coordinator rules pass:** embedded SQL per stage 1 rule; each returns `(subject, value, baseline, exemplars)`; results go to `problems.sync` of system management with source `rules`.
8.  **Coordinator operations:** `telemetry_summary`, `telemetry_trace`, `telemetry_findings`, with the project filter for non-owners; `executions_get` gains `traceId`.
9.  **ClickHouse schema** (the coordinator's ClickHouse migration area): create `span` with the indexes of §4.
10. **Executor:** span file writer and shipper; process readings and per-execution CPU and peak memory per [Process readings](#process-readings), with orphan count at end ([host cleanup](fleet-host-cleanup.md) adds the run marker, swap and top consumers); command, execution, upload and failed-poll spans; heartbeat folding with readings; read `traceparent` from `Command`; send `traceparent` on outbox, gateway and span posts; set `TRACEPARENT` for the harness.
11. **Gateway:** `gateway.call` and snapshot-refresh spans written to the spool in span shape; ship the spool through the executor shipper code to `/api/hosts/spans`.
12. **Self-update:** one trace per run, one span per step, written to the executor span file.
13. **Contracts:** `contracts/host-protocol.schema.json` gains `Command.traceparent` (optional string), `Command.run` (optional object) and `SpanBatchRequest`/`SpanBatchReply`; the `ops` `$defs` of §5 go into `contracts/ops.schema.json` in wave 2.
14. **App (`packages/ui` only):** the System screen read panels of §8 and the trace view.
15. **Docs:** [data foundation §4](fleet-data-foundation.md#4-clickhouse-events-spans-measurements) amended in this change; [self-update](fleet-self-update.md) R5 and [PM agent](fleet-pm-agent.md) signals point here when those files are next edited.

### Stage 2 (after a week of data)

1.  `coordinator_request_minute` and the coordinator HTTP `latency` rule are implemented. The general `span_minute` rollup, `error-burn`, `cost`, latency for other services, `stuck` from p99 and the baseline column in `telemetry_summary` remain targets.
2.  Per-candidate route reasons as `event` rows.
3.  The duty bot reads a problem's exemplar links in its problem conversation.

### Stage 3

1.  Harness adapters and the native OTel loopback (OTLP/HTTP JSON) from data foundation Phase 4, writing to `span`; Lab and cost views.

### Tests (Go, `tests/go` and package tests)

1.  ClickHouse stopped: 100 requests succeed and their spans wait on disk; `problem:telemetry:clickhouse` opens; after restart every span is stored once, one `telemetry.recovered` span follows and the Problem closes.
2.  A span batch posted twice with the same `batchId` yields one set of rows.
3.  One trace spans dispatch pass, executor command and a fake harness span through `TRACEPARENT`.
4.  An injected error ratio on one operation opens one question; a clean window closes it.
5.  A non-owner `telemetry_summary` contains no system spans and no other project.

### Done when

Stage 1: the five tests pass in CI; on PDS18 the System screen shows RED for every coordinator route and heartbeat age for all three hosts; stopping the Windows executor for 3 minutes opens one question that closes when it returns.

## Open Questions

*   Whether the executor span file reuses the outbox file format. Default: a separate JSONL file with the same rotation code.
*   Starting rule factors are tuned from the first week; the values above are defaults.
