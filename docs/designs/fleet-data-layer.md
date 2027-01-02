# Data layer: instant screens by default

Status: accepted (owner picked option A, 2026-11-25). Steps 0 to 2 are shipped; the remaining screens move one per pull request.

## Problem

On 2026-11-25 the web app loaded slowly and in pieces again, and reloaded on Alt-Tab, after an earlier fix. Measured on prod:

- A hidden tab reloaded itself on every release (59 a day), and the in-memory store was lost with it. Returning after Alt-Tab meant a cold load: 16-23 reads, 4-8 s.
- A focus during a coordinator restart cleared every view.
- Screens assembled 5-12 independent reads each and reread whole replies on every touching change. HAL0's `session_get` was 7.6 MB and was reread on every execution change.
- Server reads aggregated in Go and scanned whole tables. Under RLS they were 3-5 times slower than an EXPLAIN as postgres showed.

It drifted back because every guarantee lived in prose or in a per-view choice. Nothing measured requests per screen.

## Design

**A read mirror.** `app/src/persist.ts` keeps the last answer of every read, list and the person's settings in IndexedDB, under a hash of the person and grants that read them. A reload renders from it before any read answers. Another person or changed grants purge it.

**One read per screen.** A screen reads one view operation, marked `view: true` in its contract (`session_view` first). The server composes it from summaries: the head, the composer target, items as rows, cursors for lists. Details load on demand (`tool_output`, `execution_get`). `useView(name, request, {quiet})` in `app/src/store.ts` is that read. It takes no `every`. `quiet` is the shortest time between rereads of that read, shared by every part of the screen that asks for it. Each mounted read and its deferred refreshes stay bound to the request that produced their canonical key, including when the selection changes during an access check. A view counts on the server and sends rows only for what the screen shows (`home_view`: no finished sessions or runs to count). `contracts/gen-ts.mjs` generates `ViewName`.

**The change stream is the only reread.** A read is reread when a change's `touches` names its operation and the change concerns its entities (`store.ts:touchedBy`). The app never rereads on focus or visibility. A hidden tab reads nothing: reads asked for while it is hidden run once when it shows again, and `useOp` timers skip their ticks. A failed person check keeps the page. Only another person or changed grants clear it. A release never reloads a tab the person is away from. Reads keep object identity across rereads (`share.ts`). With each `: ping` comment, the stream sends a `pulse` for Atlas to advance its 15-minute window for spans outside the PostgreSQL change cursor. A pulse carries no rows or cursor and uses the same mounted-reader throttle and hidden-tab deferral.

**Server queries that indexes serve under RLS.** Measure as the app reads, under role `fleet_app` with RLS. A user condition can start from an index under RLS only when its functions are leakproof. Plain comparisons of timestamps and text are. Regular expressions, most casts and enum comparisons are not. So choose a page's rows by such columns first, then build only those rows (`ThreadRowsBefore`, `RunnerCallGroups`). Read costs priced once per execution (`execution_spend`) instead of pricing in Go.

Dispatch uses the active execution states to find candidates for registration problems. Active queue reads include the partial index's state predicate so prepared plans can skip settled messages. Recent Results pages, navigation counts and spend window counts use timestamp ranges. Bot visibility and spend refresh read the deleted project set once per scan.

The work board reads its roster executions through a partial session and sequence index for agent runs, host jobs and child agents. The read keeps each execution and its totals and spend subject to row-level security.

Artifact lists and state counts plan with the supplied filters so PostgreSQL can use the project, execution or task key. The project index orders live listable artifacts by sequence and carries row identity, state, tombstone and role so paged lists stream page keys by backward index-only scan under row-level security before fetching full rows and applying media-type or name filters, and state counts stay index-only. Both reads run under the artifact visibility policies.

## What keeps it from drifting

Help, not block: the right path is the easy one, and rules exist only where a regression would be silent.

- `useView` and `ViewName` are the documented read for a screen. `scripts/ui-context.ts` names them for every page.
- Review: a view reply carries no stored blob field (`projectSnapshot`, `dispatch`, `workspaceSnapshot`, `agentConfig`, `botContext`, `nativeSessions`, `handoffs`, `definitions`, tool `input` or `output`).
- `scripts/page-budget.ts <path>...` measures screen reads, bytes, Server-Timing and settle time over 20 runs with 300 ms of emulated network latency. Home, Projects and Questions mark the first frame with read data using `fleet:content`, with its stored or current source. Use the local fixture for controlled changes and coordinator restarts. Data-layer pull requests quote it. After a deploy, the migrated page and its neighbours are walked on prod (dark, 1440 and 390) and compared with their canvas.

CI's Go gate measures the server's total time under `fleet_app` with row security on seeded inbox and historical data. CI takes 200 samples per guarded request shape, including the Questions “Only you” list and navigation counts with a project focus. The p95 budgets are 100 ms for `questions_list` list requests, 300 ms each for `home_view` and `projects_view`, 500 ms for `daily_summary_view`, and 150 ms for `nav_counts`. The same fixture fails on sequential scans of question, execution or artifact in the recorded RLS EXPLAIN plans. Open questions use a partial index and the daily information count uses the question time range. Task and session aggregates still have sequential plans in the fixture. The guard exercises a deliberately delayed server read to verify that it fails the timing assertion. [Production inbox alerts](fleet-telemetry.md#inbox-read-budgets) use the same budgets.

## Stored facts

The Questions queue uses a content-only question list. Its detail view asks for a fresh eligibility observation for one question. Home, Conversations, Projects and session views retain eligibility for their current inline answer cards. The target for those cards is to read eligibility for just the question the person opens, with list responses carrying question content alone. Submission checks the current answer authority and action prerequisites in both stages. Daily summary and its overflow share the same owner-action filter and ordering. Answer receipts resolve their reply context under the same row scope as the question list. For scoped readers, the receipt read loads waiting reply runs together and applies the same wait-detail redaction as a single run read.

Work-stall eligibility can reuse the latest stored publication read for the same task within one card in a read-only repeatable-read transaction. This includes recovery cards with a retry action in Home and Live. Reuse requires the same caller and database visibility. Eligibility still evaluates current provider observations and every action prerequisite. Each card starts with a fresh publication lookup, and submission reads the publication in its own transaction when needed.

Periodic passes use a separate PostgreSQL read pool. The inbox browser operations have a 20-second per-request deadline that covers pool admission and the read itself. The change stream keeps its own connection lifetime. The focus control reads the count of questions and runs needing attention outside the focus from `nav_counts.outside`.

A list that a screen rereads reads stored facts, not a recount:

- `session_summary` (migration 116) holds a session's state, activity, run count and open questions. Triggers on execution, message, event, question and session keep it in the same transaction as those writes. A row is visible when its session is. It is a table of its own, so a session or thread redesign can re-key it.
- `runner_call_hour` (migration 115) holds tool calls summed per closed hour. The `runner_call_hours` pass sums each closed hour once, the last two closed hours each minute, and the whole last day every 10 minutes (late ingest or pricing). The current hour and active calls are read live.
- `execution_spend` holds each execution's cost, priced once and read index-only (`spend_summary`, runners spend). Tasks joins its row spend in `task_page` and `list_membership` using the same valuations as the agent's `list_spend`. Selection and paging precede valuation. Task lineage still resolves under the caller's row policies: the first visible execution can assign a legacy session to a different task, and a hidden intermediate session or spawned task can break the path to an otherwise visible execution. A single privileged sum or a filtered set of its leaves would change the answer. The read walks only the selected task lineages and uses stored spend and incomplete counts for their visible leaves, with the existing live pricing fallback for legacy leaves. The pricing writer publishes leaf changes when stored figures change. The task list maps those leaves to the rows it has read, and settles them through the existing membership path. Structural changes whose impact the feed cannot prove still reconcile the loaded task rows.
- `execution_problem_payload` holds the report and run work of problem executions other than tool calls. The execution's write keeps those fields current in the same transaction. The unbounded Needs You list uses them after selecting its rows, under the execution's visibility policy, so the read skips unpacking full run payloads for those fields.

Home and Conversations share the session page query. It applies the page filters and order before reading first messages and deriving origins, except when a filter uses those fields. Project Overview uses the same scope and order to count conversations and select its first three rows and the first PM among the latest 200. It reads the full list fields only for those selected conversations. The navigation conversation counter applies the list filters without materializing list rows. A counter with an explicit state filter that excludes idle and has no search can filter summary rows before joining sessions. Views that can include idle still count sessions without a summary as idle. Home counts done sessions from succeeded summaries and the later of the session update and summary activity. The single-bot lookup reads the latest and active runs from its own bounded queries.

A list that asks the same facts for each of its rows wraps its loop in `memoReads` (`go/coordinator/read_memo.go`): inside one read transaction, a listed statement with the same arguments and row scope is sent once. `balance_summary` reads a waiting run's subscription this way, `projects_view` a project's setup. The answer ends with the transaction, so no other caller can receive it.

## Lessons

- **A policy calls no volatile function.** A function without a mark is volatile, and PostgreSQL then computes a whole subquery before its filter. `list_membership` built the first message of every session in the store to count the open ones (2.6 s). A policy function that only reads is `STABLE`; `TestMigrationSchemaFiles` checks it.
- **Measure under RLS through `db_explain`.** `db_explain {view, args}` (owner or full access, `go/coordinator/db_explain.go`) runs a view operation, `questions_list`, `nav_counts`, `analytics_series`, `analytics_work_report` or `access_grants` as the caller in a read-only transaction under RLS, records each statement it sends and answers the handler's time and each statement's EXPLAIN (ANALYZE, BUFFERS) with a 20 s timeout. The tool description and the invalid-view refusal list the same accepted values in alphabetical order. Normal operation authorization still applies. Inbox reads report pool checkout and handler phases in Server-Timing and log pool checkout as a trace span. Writes report advisory lock admission on the write that takes the lock. Read transactions do not take write advisory locks.
- **Measure under RLS.** Run EXPLAIN as `fleet_app` with `fleet.project_ids` set and a `statement_timeout` ([standard S2a](fleet-standard.md)). As postgres, the runners' queries looked 3-5 times faster than the app's.
- **Leakproof conditions reach an index; others do not.** Under RLS, an index serves a condition only when its functions are leakproof. Timestamps, numbers, text and `IS NULL` are; regular expressions, most casts and enum comparisons are not. So choose rows by such columns first, then join and build. A jsonb containment (`@>`) is not leakproof either: `DefUsage` scanned every execution under RLS until `DefUsageRecent` chose the window by `started_at`. `COALESCE` is not leakproof; a `CASE` is only when everything in it is, so one with `substr()` or `split_part()` is not, also over an outer value. `id = coalesce(a, b)` read all of `task` for every run of the work report. Compute such an id in a step of its own, `CROSS JOIN LATERAL (SELECT ... AS id OFFSET 0) x`, and compare with `x.id`.
- **Fix the number of values of an enum with rare values.** For an enum condition under RLS the planner knows only how many different values the last sample held. The number for `execution.state` can change with every autoanalyze (six values, three of them on a few rows), and at three `execution_active_seq` looked as large as the table: `BalanceSummaryWork` went from 9 ms to 150 ms, with every other read of the active runs. The column now has `n_distinct = 6`; change it with the enum, and put `ANALYZE execution (state);` in the same migration: the number applies only at the next ANALYZE, hours away on this table.
- **Execution changes are a stream.** A busy Fleet writes over 100 execution changes in 20 s (prod, 2026-11-26), and a view touched by `execution` rereads once per `quiet`. Home rereads at most every 2 s; Projects and Lab, whose counts are a glance, every 5 s.
- **Keep object identity.** A reread goes through `share(prev, next)` (`app/src/share.ts`). A screen that renders with `<For>` by reference otherwise rebuilds its rows and loses input text.
- **Each request costs a round trip through Access** (~350 ms from the owner's network, even for a static file). Many parallel reads also contend, so a screen of 15 reads of ≤0.25 s each still settles in 1-1.5 s. One view operation per screen removes that. The mirror makes the cold open feel instant meanwhile.
- **Ship summaries, not rows for counts.** A screen that counts or picks one item from hundreds of rows asks the server for the count or the item.

## Proof so far

| Screen | Before | After |
|---|---|---|
| Reload (Tasks, Conversations) | 5.8-6.7 s, 16-23 reads | 0.5 s from the mirror, 0 answers before render |
| Alt-Tab on a running HAL0 session | 29 reads, 248 KB | 1 read (`me`) |
| HAL0 session screen | `session_get` 7.6 MB, 2-14 s; 9-12 reads | `session_view` 15.5 KB; 5 reads |
| HAL0 thread page | 3.4 s server | ~1 s (rows by index, one publishing read per page) |
| `executions_runners` | ~4 s server | ~2.5 s; the rest is summing 20000 calls a poll |
| Home | 15 reads, 106 KB; 10 of them Home's | 9 reads, 22 KB; one, `home_view`, p50 157 ms server |
| Projects | 12 reads, 49 KB | 9 reads, 19 KB; one, `projects_view`, p50 165 ms server |
| Library | 13 reads, 47 KB; `definition_list` p50 1.6 s server | 9 reads, 33 KB; one, `library_view`, still p50 1.4-1.6 s server (cause not found without a database EXPLAIN) |
| Lab | 10 reads, 52 KB | 9 reads, 50 KB; one, `lab_view`, p50 673 ms server (most of it the 30-day leaderboard) |

The remaining reads on every screen are the shell's: `me`, `person_settings_get`, `project_list`, `nav_counts`, `system_versions`, the pins' `list_membership` and the rail's `bot_list`.

## Next

- The shell's reads as one view.
- Library's `library_view` time (1.4-1.6 s server): EXPLAIN its reads under `fleet_app` on prod.
- Tasks and Conversations share the paged list store. The Projects catalogue uses the shell's unpaged `project_list` for its rows and shares `projects_view` for setup and counts with the Summary. Moving it needs a catalogue membership and ordering contract that preserves local filtering, pins and project readiness. Conversations and Projects have no row spend.
- The opened project in Projects, Live and Hosts, task detail, History, Results, Questions, settings, bots and accounts.
- Incremental call groups for Runners: sums kept by the gateway ingest, not recomputed per poll.
- `ThreadTotal` counts blocks from each event's payload.
