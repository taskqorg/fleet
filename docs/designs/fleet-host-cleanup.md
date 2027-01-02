# Fleet host cleanup: every run leaves nothing behind, and telemetry names what uses a host

*   **Author:** Alex Kirs
*   **Status:** Accepted (owner decisions 2026-11-25; retention, section 9, the same day; worktree lifecycle, inventory, disk readings and their rules, sections 10 to 13, 2026-11-26)
*   **Date:** 2026-11-25
*   **Linked design:** [telemetry](fleet-telemetry.md) owns spans, host readings and the rules pass; this document adds the cleanup mechanism, the readings it needs and the `host-saturation` extension. [Executor](../../go/executor/README.md) owns the process journal this builds on.

--------------------------------------------------------------------------------

## Overview

Each Fleet run carries one marker, its execution id, in the environment of every process it starts. It also gets its own temporary directory. When the run ends, and when the executor starts, the executor kills every process that carries the marker of a run that is no longer live, and removes the run's temporary directory. Close releases settled working areas and the hourly inventory retries missed releases; `fleet-update` keeps only the releases rollback needs. Each cleanup pass records what it removed. Host readings gain swap, compressed memory, `/tmp` use and the top memory and CPU consumers. Host pressure findings name both rankings.

Tests reuse one template database per schema version. They normally share a long-lived PostgreSQL cluster. The Linux Fleet heavy-check path creates and removes its own cluster.

## The Problem

The audit of 2026-11-25 found every host's swap full:

*   **owner-mac** (swap 37 of 38 GB): a six-day-old `docker run` from a prototype workspace held 20 GB in the Docker Desktop VM. Twelve test PostgreSQL clusters from test runs were still running (`~/.cache/fleet-trial/pg-*`, `$TMPDIR/fleet-coord-pg-*`). Their orphaned SysV shared memory segments had earlier exhausted the 32-segment limit. Prototype processes six days old were still running, and each Claude Code session kept four `fleet-executor mcp connection` processes (137 in all).
*   **pds18** (swap 8 of 8 GB): `/tmp` is tmpfs and held 9.6 GB of per-task Go and pnpm caches that agents had made (`t-flt-52-gocache`, `fleet-t-flt-54-check`). A `fleet-executor mcp connection` from a release that no longer existed was still running.
*   **windows (WSL)**: 2.5 GB of per-task leftovers in `/tmp`.

Fleet's telemetry said only "owner-mac saturated". `HostLoad` has CPU count, load, free memory and total memory. It has no swap. On macOS, free memory ignores the compressor. On Linux, `MemAvailable` ignores tmpfs. `host-saturation` watches load and free memory only. The coordinator reads `attrs['fleet.orphans']`, but the executor never writes it.

Process ownership has gaps. The executor tracks a run's descendants by parent link, so a double-forked or `setsid` child (`pg_ctl`, `nohup`) reparents to pid 1 and escapes. Files in `/tmp` and SysV shared memory have no owner. `mcp connection` processes have no owner and survive release changes.

## Goals

1.  A process started by a run does not outlive the run, whatever it forks.
2.  A run's temporary files go with the run.
3.  On a host where the executor has its own user, nothing that user leaves in `/tmp` survives a day.
4.  An `mcp connection` process exits when its parent is gone (or stdin closes); a managed run's server also exits when its release executable is gone, while a local agent's server stays alive across release rotations until its chat session ends.
5.  Host readings show swap, compressed memory (macOS), `/tmp` tmpfs use and the top five memory consumers, each flagged as Fleet's or not.
6.  `host-saturation` fires on swap pressure too, and its finding names the top consumers.
7.  Each cleanup pass records what it removed (`host.cleanup` span); each execution span carries `fleet.orphans`.
8.  Shared tests reuse their cluster. A heavy check's temporary cluster goes with that check.
9.  A host keeps only the releases rollback needs, and a session directory goes once it holds no worktree and nothing uses it.
10. A worktree goes once its session is settled and its work is closed; a run's outputs never stay in a worktree after they are stored, and a `personal` project's run-local staging goes at confirmed run end after its outputs are queued.
11. A worktree the coordinator does not know, or no longer needs, is found and removed without a person.
12. Fleet's disk use on every host is telemetry: bytes by category and by project, with trends.
13. Leaving or taking too much space, failing to clean up, and starting work too often raise problems owned by a bot (HAL0 by default).

## Non-Goals

*   Killing Docker containers. A container cannot carry the run marker reliably, and the owner's own containers on owner-mac may be needed. Containers are shown in readings through the Docker VM process, not killed.
*   Sweeping `/tmp` on a host where the executor shares the owner's user (owner-mac, and WSL, where the executor runs as the owner's `alexk`). There only the per-run directory is removed.
*   One shared `mcp connection` server per host. That is a separate task.
*   Moving tests onto one shared database isolated by ids. That rewrite (about 100 Go call sites and 50 TypeScript files that expect an empty database) is a separate task; this design takes the first step.

## Technical Plan

### 1. Run marker

The executor sets `FLEET_EXECUTION_ID=<execution>` and `FLEET_EXECUTION_OWNER=<its data directory>` in the environment of every harness and script process it starts. The owner part keeps one executor (a test executor inside a run, say) from killing another executor's runs. Children inherit it, including those that double-fork or call `setsid`.

A cleanup pass lists the processes of the executor's user and reads each one's environment: `/proc/<pid>/environ` on Linux, `sysctl kern.procargs2` on macOS. A process whose marker names this executor and an execution that is not live and has no journaled launch is frozen and killed. The pass runs:

*   at the end of each run, after the existing owned-tree cleanup (`live.cleanup`);
*   at executor start, after `reconcileProcesses`.

macOS hides the environment of Apple's own programs (`sleep`, `tail`, `perl`) from `kern.procargs2`, so on macOS those are found only through the owned tree and the process group; every other program (Homebrew, Node, Go, PostgreSQL, Docker CLI) carries a readable marker. Linux reads every process of the executor's user.

The count killed for one run goes into that run's execution span as `attrs['fleet.orphans']`, which the coordinator already reads.

### 2. Run temporary directory

Each run gets `TMPDIR=<executor data dir>/run-tmp/<execution>`, mode 0700, created before spawn. The executor removes the directory at run end, and at start removes every such directory of a run that is not unresolved. Codex's workspace-write sandbox already allows `$TMPDIR`.

### 3. `/tmp` sweep on a dedicated user

With `FLEET_TMP_SWEEP=owned` in `executor.env`, the executor removes top-level entries of `/tmp` that its user owns and that were last modified more than `FLEET_TMP_SWEEP_AGE_HOURS` (default 1) ago. It runs this sweep at start and every hour, in the same pass as the session sweep (section 9). Only pds18 sets it: there the executor runs as the dedicated user `fleet-agent`, so everything that user owns is Fleet's.

On every host the same pass applies the same age to the temporary Git folders of publishing servers, `<executor data dir>/spool/.private-publishing-*`. A server removes its folder itself; the sweep takes what a crash left. The age keeps the folder of a push that runs while an executor starts.

### 4. `mcp connection` lifetime

An `mcp connection` server exits on stdin EOF once in-flight calls finish and checks once a minute whether its parent pid has changed since start (its owner exited and it was reparented). A managed run's server (started with a run file or `FLEET_EXECUTION_ID`) also checks whether its executable still exists and exits within a minute if its release directory is removed. A local agent's server (started without a run file or run marker via `~/releases/current/fleet-executor mcp connection <name>`) does not exit on release binary deletion, so long-lived Codex, Claude Code and Antigravity sessions keep working across Fleet release updates without restarting the chat or re-authenticating; new sessions start from `~/releases/current/fleet-executor` without re-running `local-agent`, and `fleet-update` still prunes old release directories normally.

A local agent's server started through `~/releases/current` keeps the chat's stdio channel and picks the handling release per call. When `current` is another release, the call runs in a child, `fleet-executor connection relay call <connection>` of that release: a call that already runs keeps its release, the next one takes the new one, and the child exits with its call, or as soon as the server is gone (its stdin ends), which cuts the request as the server's own death does. The server serves the call with its own code while `current` is its own release, or when the other release does not answer `connection relay ready` within 10 s (asked once per release; a rollback to a release without the relay is such a case). A child that started and ended without a result line answers `unknown` (`relay-lost`), the call is never repeated, and later calls of that release stay in the server. The tool list stays the one the chat read at start. Cancellation and progress notifications are not handled by this server, in the parent or the child. A server that started before this behaviour keeps the code it started with until its chat ends (one older than v1.261228.36 exits when its release is removed), so its first move needs a new server process. Managed-run servers are not relayed.

### 5. Readings

`contract.HostLoad` gains:

| Field | Linux | macOS |
|---|---|---|
| `swapUsed`, `swapTotal` | `/proc/meminfo` `SwapTotal - SwapFree` | `sysctl vm.swapusage` |
| `memCompressed` | absent | `vm_stat` "Pages occupied by compressor" |
| `tmpUsed`, `tmpTotal` | `statfs /tmp` when it is tmpfs | absent |
| `top` | five processes by resident plus swapped memory (`/proc/<pid>/status` `VmSwap`) | five by resident memory |
| `topCpu` | five processes by CPU used between samples | five processes by CPU used between samples |

Each `top` entry is `{pid, user, command, memBytes, ageSeconds, fleet}`. Every field is filled on both platforms: `pid`, the full `user` name (not cut to eight characters) and `ageSeconds` come from the same `ps` row as the memory, and `command` is the executable's base name even when it contains spaces (`Google Chrome Helper`). `command` is the program base name only: no arguments or paths, under the telemetry no-content rule. `fleet` is true when the process carries a run marker, is a Fleet program from `fleetProcesses`, or runs as a dedicated Fleet user (a name starting with `fleet`: `fleet`, `fleet-agent`, `fleet-ci-vm` on pds18, where the CI guest of [pds18 CI](../../deploy/infrastructure/pds18-ci/README.md) holds 16 GiB by design). On macOS the Docker Desktop VM shows as its own process with its memory.

Each `topCpu` entry adds `cpuPct` to the same fields. CPU time gained between samples divided by elapsed wall time gives the percentage of one logical CPU. Multithreaded processes can exceed 100%. Poll and heartbeat sampling keep separate baselines at their own cadence. A process needs two comparable samples to rank. Check PID, user, program and estimated start time from process age so a reused PID does not inherit CPU time.

The poll's `load` and the `host.heartbeat` span carry these readings. The heartbeat keeps them in `fleet.swap_used`, `fleet.swap_total`, `fleet.mem_compressed`, `fleet.tmp_used` and `fleet.top` (a short `command:memMB` list). The span stores `topCpu` as JSON in consecutive numbered `fleet.top_cpu.*` attributes, split at UTF-8 boundaries to fit the span attribute size. `fleet.top_cpu_workers` carries the PIDs in that list observed with a run marker. The marker value stays on the host.

Linux heartbeats also report [paging and memory stalls](fleet-telemetry.md#linux-memory-activity). Swap occupancy is the space in use at sample time. Swap-in and swap-out deltas show activity during the interval, and stall deltas show time spent waiting for memory. Both are diagnostic; no rule reads them.

### 6. `host-saturation`

The rule fires when each heartbeat in the configured consecutive window crosses at least one pressure threshold. The thresholds are one-minute load above the CPU count, free memory below `ruleMemFreeShare` (0.05) of total memory, and swap use above `ruleSwapUsedShare` (0.8) of positive swap capacity. On macOS, swap use does not count while [reported memory pressure](fleet-telemetry.md#host-health-and-pressure-attribution) is normal. The alert counts how many heartbeats crossed each threshold. One heartbeat can contribute to several counts. The exemplar points to the latest heartbeat, which supplies the swap reading when it exceeds the threshold and the latest top three CPU and top three RAM consumers with Fleet or external attribution.

Dispatch uses the [host overload admission rules](../work-allocation.md#host-overload), checks the [disk floor for new work](#disk-capacity) and subtracts memory reservations. Swap occupancy can persist on macOS after pressure clears, so dispatch includes it as context in an overload reason. See [host health](fleet-telemetry.md#host-health-and-pressure-attribution) for the independent sustained signals used to diagnose and attribute pressure.

#### Memory reservations for placement

The free-memory reading already holds what running agents use. Past peaks are not reserved: placement adds a start amount of 2 GiB (`placementStartBytes`) for the candidate and for each assigned run that the reading cannot show yet. An assigned run is an agent run or a script job; the checks and errands Fleet sends (readiness, sign-in inspection, checkout clone, publishing, artifact transfer) reserve nothing. A run with no confirmed start keeps its amount. A started run keeps it while the reading predates its start plus 5 minutes (`placementStartFor`). An assignment committed earlier in the same dispatch pass counts immediately. The existing free-memory floor applies to the remainder, so a memory shortage still refuses. A memory refusal reads `<host> has 4.8 GB free, a start needs 5.0 GB`: the free memory after the amounts kept for assigned work, the candidate’s amount plus the floor, and the kept amount when there is one. Ordinary saturation alerts use measured host readings. [Placement with stale observations](../work-allocation.md#admission-with-stale-host-observations) defines when the last reading can be used.

Reservation release uses the acquisition time of the memory sample. A poll repeating a cached sample retains its original timestamp. Record the identity of a future-dated poll sample so repeats stay uncertain after an intervening heartbeat or after coordinator time passes that timestamp. A reading without a usable acquisition time can report current pressure but cannot confirm that it reflects a run's ramp-up. A heartbeat timestamps its own sample when it reads memory. Keep recent memory readings and their timestamps together when polls and heartbeats arrive out of acquisition order. For pressure ordering alone, keep a legacy sample's original poll receipt time with its memory values. With periodic pipeline ticks disabled, a new memory sample or an execution-end wake reconsiders scripts waiting for placement. The wake is ordered with the pipeline transaction that parks a retry.

One more finding uses the same five most recent heartbeats. Each adjacent pair must be at most 90 seconds apart and the latest heartbeat must be less than three minutes old.

* `host-cpu-hog` fires when one process without an observed run marker ranks in `topCpu` and uses at least 80% of one logical CPU in every heartbeat. Match PID, user, program and estimated start time. Fleet infrastructure is eligible and retains its Fleet attribution, except the CI guest (user `fleet-ci-vm`): its load is CI jobs, so it is a worker.

`FLEET_RULE_HOST_CPU_PCT` configures its threshold. The finding uses the latest heartbeat as its exemplar and names the latest top three CPU and top three RAM consumers with attribution.

### 7. Cleanup ledger

Each pass (run end, start, hourly sweep of sessions and `/tmp`) that removed something writes one `check` span `host.cleanup` with `fleet.cleanup.trigger` (`run-end`, `start`, `sweep`), `fleet.cleanup.processes`, `fleet.cleanup.dirs` and `fleet.cleanup.bytes`, plus `fleet.cleanup.bytes.<category>` (also `transcripts`, `user-go-build` and `session`; bytes freed per bounded directory: `build`, `path`, `modules`, `xdg`, `npm`, `pnpm-store`, `playwright`) and, on a WSL host after freed bytes, `fleet.cleanup.fstrim` (`ok`, `missing`, `refused` or `failed`) with `fleet.cleanup.fstrim_reason` when it is not `ok`. A pass that removed nothing writes no span, except the hourly sweep.

### Bounded directories and the free-space reserve

One registry (`boundedDirs`, `go/executor/cache_sweep.go`) lists every folder of the per-project cache root `<data dir>/go-cache/<sha256(project)>`. Each entry names its folder, its owner tool, its eviction tier, whether it needs the project idle and how recently used units it keeps. Adding a cache means adding one entry; a test fails when a `projectCacheEnv` folder has none. Every sweep leaves the `pnpm-store` of project `fleet` alone, because a host without it takes no interface task ([`web-build`](../contracts/execution-and-dispatch.md)). It held 135 to 149 MB in December 2026.

| Tier | Entries | Evicted |
|---|---|---|
| 0 | `build` (Go build cache) | any time, except files used in the last two hours |
| 1 | `path` (GOPATH) | only while the journal shows no open command or launch of the project, checked under the cleanup lock |
| 2 | `modules` (Go modules), `xdg`, `npm`, `pnpm-store`, `playwright` | as tier 1 |

The bound is a free-space reserve, not a size: the cleanup floor (`contract.HostDiskFloor`: the larger of 30 GB and 5% of the volume) plus a margin of one floor, that is twice the floor (`contract.HostDiskReserve`, the level where the urgent sweep starts). When the work volume is below it, the sweeper evicts units oldest first within a tier, lowest tier first, across all projects, until the bytes freed cover the shortfall (a WSL volume may show only a part of the gain, so it counts freed bytes, not a second reading) or nothing more may go. A running build fails when a `build` file it already found is gone, and Go refreshes the time of a used file at most once an hour, so files used in the last two hours stay even when the reserve is not reached. The hourly sweep reaches tier 0; the 24-hour age trim of `build` stays. An unreadable volume evicts nothing. An unreadable journal reads as a live project.

The urgent sweep starts on the first host-volume pass of an episode, at tier 0. While pressure lasts it repeats one tier deeper (build, then path, then modules) an hour after the last one, or as soon as free space fell by another 30 GB (`contract.HostDiskFloorBytes`), unless a sweep is still running. A sweep removes all that may go at its tier, so a repeat on every pass finds nothing new. The tier resets when pressure ends and when the executor restarts.

On a WSL host, a sweep that freed bytes runs `fstrim` on the data directory so the Windows volume gets the space back. The program is looked up on `PATH`, then in `/usr/sbin` and `/sbin`. No call is started when the program is missing (`missing`), when the executor has no `CAP_SYS_ADMIN` (`refused`), or after a call that the kernel refused or did not support, until the executor restarts. The ledger records the state and reason; the sweep does not fail. The executor gets no privilege for this: the host's user unit has `NoNewPrivileges=true`, so on such a host the record is `refused`.

### 8. Test PostgreSQL

*   **Shared default.** Outside the Linux Fleet heavy-check path, the Go schema drift checks and `tests/harness.ts` use `~/.cache/fleet-test/pg` (`FLEET_TEST_PGDATA`), started on first use and left running. `initdb` runs only when the directory is empty ([checks per change](fleet-delivery-pipeline.md#checks-per-change)).
*   **One template per schema version.** The first Go test that needs a database migrates `fleet_tmpl_<hash of schema.sql>` once. Each Go test gets `CREATE DATABASE ... TEMPLATE` (a file copy taking milliseconds) and drops it at test end. At start a test process drops test databases older than a day, so one killed run does not leave databases behind.
*   **Later:** tests isolated by their own ids in one shared database, in a separate task.

### Linux Fleet heavy checks

Run the repository's Go checks with `scripts/check.sh go-test`, `go-build` or `smoke`, one at a time. In Linux Fleet executions these paths use [the disk scratch runner](../../scripts/check-scratch.sh). Test compiles finish before test shards start, and the runner executes each of those jobs in order. Limits and memory admission belong to the executor's work scopes and placement.

For an ad hoc heavy command, use `scripts/check-scratch.sh -- command …`. In the native Fleet shell with PostgreSQL tools on `PATH`, add `--pg` for a fresh Unix-socket-only fixture and use `PGHOST` (also wired into the Go and Node fixtures). Sandboxed Code Mode blocks Unix socket creation, so run PostgreSQL checks in the native shell. Replace literal `/tmp` in native fixture and build commands with `"$TMPDIR"` inside the runner. Sandboxed Code Mode binds its private `/tmp` from the execution's temp directory, so its backing filesystem follows the execution's. Native host `/tmp` remains outside the runner's control.

Declare a Fleet task's fixture need through [task placement](../contracts/execution-and-dispatch.md#readiness-and-placement). If it first becomes known in the run, use the documented technical continuation before bootstrap. The runner also discovers PostgreSQL programs installed under `/usr/lib/postgresql`.

For a browser check of that fixture, use the [run-local origin](../contracts/managed-browser.md#browser-runtime) through the [page-budget fixture launcher](../../scripts/README.md#inbox-baseline).

The runner requires an absolute `TMPDIR` on a recognized disk filesystem and at least 8 GiB free before starting. This is startup headroom for the observed roughly 4.9 GB fixture plus build scratch. It is neither a disk reservation nor a quota. A check that writes a separate output directory must put it on disk too. The runner makes a private directory, sets the Go and general temporary paths, and stops only its own PostgreSQL before removing scratch. Abrupt execution termination uses the existing run marker and run-directory cleanup. Keep any requested artifacts in the worktree or the output directory.

Run one heavy check in the foreground of its Fleet shell call. Cancel the owned call with its process-group control, or stop that specific Fleet execution and wait for its cleanup result. Sending TERM to the `go test` PID alone can leave compiler processes running.

Use [placement admission](../work-allocation.md#host-overload) for new starts. During an active check, follow that check's explicit stop instructions and resource guards. When stopping, record the instruction or guard that fired and the observed signal.

If you supervise the command from a shell, start it in a dedicated group with `setsid` and record the group's identity when it starts. Verify the leader and group with `ps -o pid=,pgid=,sid=,lstart=,comm= -p "$leader"` before using `kill -TERM -- "-$pgid"`. After waiting for the command, check the recorded group with `ps -eo pid=,ppid=,pgid=,stat=,comm= | awk -v group="$pgid" '$3 == group && $4 !~ /^Z/'`. Expect no live members, including reparented compilers. Check the runner's PostgreSQL stop result separately, since the postmaster starts its own session. If group ownership or cleanup is uncertain, use the specific Fleet execution's stop and cleanup result.

### Operate a heavy command admission group

Use Fleet's authenticated operations as the owner or an architect. The names below are MCP tools and the corresponding HTTP operations use `POST /api/ops/<name>` with the same JSON body. Use the isolated environment for rehearsal. T-FLT-1846 owns any real pilot change after the adapter, visibility, isolation and independent verification dependencies pass.

1. Preview creation with `heavy_command_group_preview {"groupId":"example-pilot","hosts":["example-origin","example-browser"]}`. Use every actual execution host, including the remote browser or scratch host where it allocates resources separately. Review the exact host IDs, readiness and versions. Use the returned `revision` and `planToken` in `heavy_command_group_change {"groupId":"example-pilot","action":"create","requestId":"example-create","revision":0,"planToken":"<create-preview-token>","hosts":["example-origin","example-browser"]}`. The group starts disabled.
2. Read the saved group with `heavy_command_group_preview {"groupId":"example-pilot"}`. Compare every host with the independently tested pilot plan and the installed version. To enable under T-FLT-1846, use `heavy_command_group_change {"groupId":"example-pilot","action":"enable","requestId":"example-enable","revision":1,"planToken":"<saved-group-preview-token>","verifiedVersion":"<verified-installed-version>","evidence":"<independent-proof-link>"}`. Use the current revision from preview. Each member must have a fresh Linux observation of that exact version. Enable also requires an empty `pending` list. Read the group again to verify the result.
3. For ordinary rollback, read the current revision and call `heavy_command_group_change {"groupId":"example-pilot","action":"drain","requestId":"example-drain","revision":2}`. New requests get no grant. Already granted work can complete on its original ticket. Use `emergency-stop` with a new request ID and the current revision if issued work must be fenced and cleaned up. Keep the same arguments and request ID after a lost reply. A replay returns the original committed result, so use preview for current status.
4. In both stop modes, check `pending` by request, generation, round and `unconfirmedHosts`. Before grant, wait for every attempted preparation to reconcile. After grant, an in-flight start may have reached a host. Reconnect the original host with its original journal and wait for its release report. Fleet refuses host removal, replacement and credential rotation while the group issues grants or the host still has an unresolved obligation. When `pending` is empty, record the result alongside `setting_changes {"target":"heavy-command-group:example-pilot"}`. Keep membership, the coordinator journal and the executor journal through rollback. A fresh preview and independent evidence are required for re-enable.

### 9. Retention: releases and session directories

* **Releases.** `fleet-update` keeps `current` and `previous`, with the harness versions they use, and the tools of the installed [design capture](../../deploy/design-verifier/README.md). See [self-update](fleet-self-update.md).
* **Session directories.** Release the working area when the session is settled and its work is closed. The teardown command removes the owned worktree and session directory once no other workspace needs that directory. Keep unresolved runs’ local evidence, and remove local output only when verified transfer receipts match its bytes. The hourly inventory retries missed or blocked teardown. Its local sweep also handles legacy directories that hold no worktree and have no live or unresolved journal entry.
* **Local safeguards.** Both the effective sessions root and legacy root are covered. A worktree or set-aside copy stays until teardown verifies ownership and recovery. The journal protects open commands, launches and personal script staging. A socket protects its directory. Quarantine renames an eligible directory to `.sweep-<session>` before removal so a later command prepares into a fresh directory. Legacy output receipts without byte digests leave local output in place.
* **Journal isolation.** The startup, hourly and disk-pressure sweeps read historical output receipts and repository declarations on a separate WAL reader. Session eligibility, command history for a session, and uploads for an execution use journal indexes, built once from the existing rows during upgrade. The age sweep checks retained bytes outside the command admission lock. Before quarantine it takes the lock, checks the current journal guards and latest accepted command for that session, and rechecks the directory. A command accepted during verification leaves the directory for a later pass even if the command has already finished. Cancellation or an unreadable guard or proof keeps the directory. Finishing a run reads its upload declarations and refusals by execution inside the transaction that queues its final receipt.
* **Run files.** The executor uses a private cache root per host and project, `<data dir>/go-cache/<sha256(project)>`, for writable turns of every harness (Codex, Claude, antigravity). It sets `GOCACHE`, `GOMODCACHE`, `GOPATH`, `XDG_CACHE_HOME`, `npm_config_cache`, the pnpm store (`PNPM_STORE_DIR`, `npm_config_store_dir`, `pnpm_config_store_dir`) and `PLAYWRIGHT_BROWSERS_PATH` to folders in it, passes them to MCP children and Code Mode, and makes the root writable (Codex sandbox and Code Mode sh, Claude and antigravity `--add-dir`). `HOME` stays the account home, which holds the logins. The hourly and disk-pressure sweeps also remove files older than 24 hours (`FLEET_GO_CACHE_TRIM_AGE_HOURS`) from the Go build cache of each project and from the user's default one (Go's default place, `<user cache dir>/go-build`; a configured `GOCACHE` elsewhere is left alone). A confirmed run end discards the raw `native.jsonl` and `protocol-out.jsonl` logs and retains the final 1 MB of stderr until release.
* **Retained records.** Keep results, telemetry and work history, including messages, questions, events and the transcript. Keep native transcripts outside the working area. Diagnostic artifact retention follows [artifact roles](fleet-data-foundation.md#3-artifact-store).

### 10. Worktree lifecycle for every run kind

A session is **settled** when it has no live execution, pending command, open question or pending artifact. The executor’s journal also protects unresolved processes and pending commands at removal time. Delivery and inventory use the same eligibility check. During a mixed-version rollout, inventory retries release once the executor reports support.

The task lifecycle audit revisits existing open conversations in bounded sequence pages, including conversations whose worktrees are already gone. It checks settlement and task closure under the session lock and uses the same archive and teardown operation. Each conversation has its own transaction. This reconciliation runs after coordinator startup.

Execution reconciliation moves a stranded start receipt to `unknown` when the execution is already terminal and its own start command has a retained process-close event. The closed process therefore stops blocking settlement. A later terminal receipt can still settle the command.

| Run kind | When the working area is released |
|---|---|
| Task conversation and its reviewers | On task completion, failure or cancellation. Once settled, archive the conversation using the ordinary archive operation and queue teardown in the same transaction. |
| Pipeline step or one-shot conversation, including a reviewer, probe, qualification, Lab run or document reader | When its execution ends and the session is settled. A task-linked review can release its working area before the task archives its conversation. |
| Direct chat without a task | After each settled turn. The next message creates a worktree from the session branch and resumes the conversation or receives a retained-history handoff. The conversation stays available between turns. |
| Bot conversation | When its subject closes. A subject with no observed close keeps its workspace, as does the bot’s conversation without a subject for the life of the bot. |
| Manually archived conversation | When settled. |

A cancelled task discards its unmerged session branches and `refs/fleet-kept` refs. A failed task releases its working area and keeps those refs so it can recover its work until final closure. A chat keeps its session branch across turns. Confirmed merges are recorded by workspace branch and head.

**Retained outputs.** Delivery and inventory carry the same verified output state. Before removing untracked `worktree/output`, match each local file to a retained artifact by relative path, size and SHA-256. Treat missing, changed or unreadable bytes as a keep with a reason. Retry legacy uncommitted keeps through the ordinary teardown command when retention evidence and workspace ownership are available. For a project with `data: personal` ([project access](fleet-project-access.md#personal-data)) the run's `output/` and its fetched inputs are removed at run end, after the upload is queued, whatever the upload's outcome: a failed upload is a `personal-output` problem, not a copy left on disk. A `personal` project's step worktree goes at step end even when `keepWhen` would keep it for `uncommitted`, since steps write no tracked work.

A sessionless script job uses the data class from the pipeline's project snapshot. Once the job's exit is confirmed and its outputs are queued from independent spool copies, the executor removes the job's `input/` and `output/`. An unconfirmed exit or incomplete output collection keeps staging under a journal hold that survives launch release and the sweep. An interrupted preparation with no launch can remove staged inputs. Cleanup evidence records the outcome without file contents.

When preparation of a personal agent run ends before worker handoff, the executor removes the empty output directory if this preparation created it and its identity still matches. It preserves pre-existing or populated directories and leaves the worktree in place. The workspace trace records the preparation cleanup outcome. From worker handoff onward, the existing run-end and teardown rules govern output.

Before removing a settled worktree with source changes that the close does not authorize discarding, save its working tree and staging area under `refs/fleet-kept/<session>` in the owning repository and verify the ref and its content. The ref tree contains working files and untracked source, its first parent is the original HEAD, and its second parent holds the staged tree. Later snapshots keep the earlier ref in their ancestry. Preserve the worktree if source recovery cannot be verified. When teardown removes a worktree, also remove its legacy local Go cache, staged input and run logs.

### 11. Inventory reconcile

The hourly pass of section 9 also lists every session directory that still holds a worktree and sends the list in one request, `POST /api/hosts/inventory` (`{sessions: [{id, bytes, changedAt}]}`; a few hundred rows a day per host). The coordinator answers in the same response, from its batch classification:

*   **keep:** a live execution prevents teardown.
*   **deferred:** a pending command, open question or pending artifact protects an otherwise terminal session. The inventory counts it separately from live work.
*   **teardown:** the session is settled and its work is closed under section 10. The coordinator queues the same teardown command used at close, and the host gets it on its next poll.
*   **unknown:** no session row, or a tombstoned one. The executor uses the journal and registered Git checkout to establish ownership. It keeps bot worktrees and files whose ownership or recovery evidence is missing.

An idle task workspace with no live run, pending command or pending artifact can dehydrate on a capable executor a day after its last run ended. Use the same workspace ownership and snapshot proof as settled teardown. Keep the original HEAD, staged tree and working bytes, and record the exact ref SHA before removing the worktree. Unverified workspace state, any file in `output/` outside Git and ignored files that Fleet cannot rebuild stay in place; empty `output/` folders, which every launch makes, do not count. The inventory does not repeat a refusal for an unchanged worktree: it asks again after another run, or when `changedAt` (the newest change within two levels of the session's worktrees) is later than the refusal. The next launch restores the pinned worktree and index before the harness starts. The removal first renames the folder away, so a host crash leaves a whole worktree or none, and the next launch finishes the removal or starts an unfinished restore again. A failed restore retains the snapshot and refuses the start with the name of the ref. Fleet collects an exact retained ref 60 days after its task enters a terminal state, after rechecking the host journal for active work. These operations run only in Fleet session roots. A shared base checkout is a Git object and ref owner, never a cleanup target.

The coordinator retains confirmed merges by project, session and branch beyond the delivery display window. Fleet rebuilds historical merge evidence from its paginated delivery history. Other repositories retain the merges observed by their delivery pass. Forcing deletion of a merged branch requires the original workspace branch and a local HEAD covered by the recorded merge head. The inventory routes each workspace to the host and launch settings that own it. It retries failed ref or directory removal using teardown receipts even after the worktree disappears from the host report.

Inventory and delivery read each run's ID, host and workspace key to select the latest launch per workspace. The coordinator stores each nonempty dispatch workspace key transactionally with its execution so the history query can read it without opening the execution payload. Only the selected launches are read in full.

Inventory resolves task links and workspace history from the executions of each named session. Session and execution key lookups precede filtering by execution kind so the batch and its locked rechecks can use those keys under row-level security. The pending-command check looks up commands for the named session.

When teardown reports `output-unverified`, inventory counts the workspace as kept and delivery also skips dispatch while the last launch and the output proof supplied to teardown stay the same. Teardown can retry when the effective proof changes, the host confirms there is no remaining output, or a later run supplies a new workspace launch. An older refusal without its original command can be retried to establish that evidence. Every retry applies the same workspace ownership and local byte checks before any removal.

When teardown confirms that a branched workspace has a different symbolic HEAD or is detached, it reports `worktree-branch-mismatch` and keeps the worktree. For that launch, inventory counts the workspace as kept until its host observes the expected symbolic branch in that workspace in a scan started after the refusal. Delivery uses the same keep and leaves the retry to inventory. An unavailable Git probe reports `worktree-branch-probe-failed` and remains eligible for retry. Legacy `worktree-branch-unknown` receipts are ambiguous and remain eligible for a guarded attempt to classify them. A missing observation cannot reopen a confirmed mismatch. A `worktree-ownership-unknown` refusal (for example an unreadable worktree `.git` link) gets the same keep. It records which check failed (`detail`) and a digest of the workspace's Git registration files (`evidence`). Each scan reports the same digest beside the branch, and inventory retries only when the expected branch is there with a different digest, so it does not redispatch on unchanged evidence; a scan without a digest is no evidence. A refusal without a digest, from an older executor, is retried once the host reports one. A change outside those files, such as a new executor or its project roots, does not retry: archive the session by hand. A retry rechecks current branch and ownership on the host and applies the ordinary artifact, source and unpushed-work guards before removal.

There is no per-worktree round trip. The coordinator keeps the latest inventory per host (counts and bytes per answer) for the `leftovers` rule and the System screen. Removals land in the `host.cleanup` span (`trigger: sweep`).

The inventory reads its whole batch before it enters `GLOBAL`: the retry sessions, the state of every session, the disk runs and the personal-output attribution. Each session that may be released then gets a write transaction of its own, which takes `GLOBAL` and the session's lock, reads the session again and queues its teardown. A session whose state changed, or whose lock another writer holds, is deferred. One last short transaction compares the summary with the previous inventory and saves it. Other writes run between these transactions. When a session fails, the commands queued before it stay, and the next inventory finds those sessions with a pending command.

Complete inventories retain the worktree count per closed-task session in the existing host observation. Operators can match those observed sessions to that host's teardown receipts to diagnose keeps and missing requests. A partial census leaves this evidence absent.

The executor's local sweep also releases prunable Git registrations for missing Fleet worktrees under its session roots. It applies the [working-area recovery guard](../execution-continuity.md#working-areas) and reports released and retained registrations in the same cleanup span.

#### Worktrees made outside Fleet

The hourly pass removes a registered worktree of a repository Fleet knows once its code is in the default branch (`go/executor/foreign_worktrees.go`). Its `HEAD` is an ancestor of `origin/HEAD`, or, on a branch, merging it would change nothing: `git merge-tree --write-tree` answers the tree of `origin/HEAD` (most squash merges; one whose lines changed later stays `unmerged`). A detached `HEAD` has to be an ancestor. No fetch and no forge call. Removal is `git worktree remove` without force, after a second decision; the local branch goes only when its tip is still that commit, it is not checked out elsewhere and it is not the default branch. The first reason that applies keeps the worktree:

| Reason | Kept when |
|---|---|
| `claude-session` | it is under `.claude/worktrees` |
| `locked` | Git has it locked |
| `recent` | `HEAD`, `index`, `logs/HEAD` or `gitdir` was touched in the last two days (also covers a new branch and a rebase in progress) |
| `in-use` | a process of this user has its working directory there |
| `changed` | a file is modified or untracked, or marked assume-unchanged or skip-worktree |
| `ignored-files` | an ignored entry is neither on the rebuildable list nor a plain file identical in the main checkout |
| `unmerged` | the code is not in the default branch |
| `remove-failed` | Git refused the removal |
| `unknown` | anything above could not be read |

Folders under a Fleet data or session folder belong to teardown, and a missing directory belongs to `git worktree prune`; neither is counted. The span `host.cleanup` carries `fleet.cleanup.worktrees_removed` and `fleet.cleanup.worktrees_kept.<reason>`.

Not covered: a program that holds files open there without its working directory inside, another user's process, and commits reachable only from the worktree's reflog. Accepted limits (decision on review R-FLT-46865): a commit made on a detached `HEAD` within milliseconds of the removal, and on Linux a process whose working directory cannot be read, such as one whose main thread ended.

#### Personal output attribution

The personal-output finding links to a scoped telemetry trace for each observed output workspace in its counted inventory entries. The trace ID is the workspace key, a host-local keyed pseudonym of the physical worktree. A scan span records the inventory timestamp and the state of a matching run on that host and workspace when the coordinator classifies the report. Prefer an active matching run to an ended one. Missing run state reads unknown. The existing count remains one per reported session directory even when it contains several output workspaces.

Personal agent run-end and ordinary teardown paths record observations in the same workspace trace. The outcome is `absent` when the worktree output is observed absent after the operation, `failed` for a known cleanup failure, `skipped` when cleanup is bypassed or guarded, and `unknown` when an attempted operation cannot be verified. Run and teardown observations carry their own timestamps and execution scope. A later absence establishes absence at that observation. Older inventory reports, missing keys, missing spans and cleanup paths without a matching observation leave attribution or outcome unknown. Upload and teardown receipts alone do not establish output absence. Diagnostic metadata contains no paths, names, raw errors, input or output content.

### 12. Disk readings

The same hourly pass measures what Fleet keeps on the host and writes one `check` span `host.disk`, without a second walk of the sessions root:

The file census counts allocated 512-byte blocks once per device and inode across the scan. A hard link shared between categories is charged where the scan first encounters it. File allocation on a copy-on-write filesystem can include extents shared between distinct inodes, so the census measures inode allocation. The free-space reading comes from the volume. The inventory walk runs off the executor poll loop.

| Attribute | What |
|---|---|
| `fleet.disk.sessions_worktree`, `fleet.disk.sessions_other` | bytes of session directories with and without a worktree; `_count` for each |
| `fleet.disk.sessions_go_cache`, `fleet.disk.sessions_logs`, `fleet.disk.sessions_worktree_files`, `fleet.disk.sessions_egm`, `fleet.disk.sessions_input` | session bytes by kind, counted once in the session totals |
| `fleet.disk.project_go_cache` | bytes of the shared project Go caches outside session directories |
| `fleet.disk.session_go_cache_count`, `fleet.disk.sessions_without_worktree_older_than_two_hours` | counted directories in a complete session census |
| Project-scoped `host.disk` spans | structured worktree, session, project Go cache and base checkout byte attributes. Host-shared release and harness readings remain on the host-wide span. Object storage has its own readings. |
| `fleet.disk.run_tmp`, `fleet.disk.tmp_owned` | per-run temporary directories; `/tmp` entries of the executor's own user (dedicated user only) |
| `fleet.disk.releases`, `fleet.disk.harnesses` | releases root without and with `harnesses/` |
| `fleet.disk.journal`, `fleet.disk.candidates`, `fleet.disk.spool` | journal with WAL, harness candidates, span and outbox spool |
| `fleet.disk.free`, `fleet.disk.total` | of the data directory's file system |
| `fleet.disk.other` | used bytes (`total - free`) minus every Fleet category above, so growth outside Fleet's roots shows without walking the account home or asking macOS for access; unknown when the volume is unreadable. `disk-growth` watches it with Fleet's categories |

`hosts_list` shows the latest reading as `disk`. `telemetry_disk {host?, project?, days}` returns the daily maximum per attribute from ClickHouse for trends. The artifact store keeps its own store readings.

#### Current Fleet footprint

`hosts_disk {hostId}` serves the coordinator's latest saved hourly inventory, in allocated bytes (512-byte inode blocks, deduplicated by device and inode). The legacy Disk chart adds session and host-service categories and shows project Go caches separately. The extended allocation also includes those caches and the measured Git base checkouts. Daily maxima are independent by attribute. Only the saved inventory can reconcile the current categories. The scope is the scanned Fleet roots, which can span volumes. Physical headroom and Garage/S3 usage are separate measurements. On copy-on-write filesystems, distinct inodes can still share extents.

The footprint partitions the same census:

- **Clean baseline:** releases, harnesses, configured base checkouts and reusable project Go caches. Baseline identifies roots kept between runs. It measures their current size and does not assert Git cleanliness.
- **Active leased:** worktree bytes with a live execution on this host for that workspace, plus run temporary bytes with a live execution on this host.
- **Idle/reclaimable:** worktree bytes of workspaces with queued teardown and run temporary bytes of known terminal executions on this host. A queued workspace does not make its siblings or other session files eligible. Orphan bytes without a coordinator lease or teardown decision are unclassified until the host reports removal. Actual freed space depends on cleanup guards and remaining links or extents.
- **Retained:** other identified session and host service bytes, including the journal and spools. **Unclassified:** measured bytes without enough evidence to assign a lifecycle category. Retained and unclassified bytes remain visible so neither becomes a residual estimate of the clean baseline or idle overhead.

The read follows existing host visibility. The full-system reply contains the measured host partition, host-shared components, project rows and bytes whose ownership could not be resolved. A base checkout used by several projects belongs to shared once. An inode charged to a worktree counts once across all observed workspace links. It is active while any of those workspaces has a lease and reclaimable when all have queued teardown. Cross-project workspace links are shared. An inode first charged outside worktrees keeps its original root category. Scoped callers get only authorized project rows and no host totals, shared or unassigned sums, or hidden-project counts. Legacy host-wide disk inventory, allocation counters and legacy disk spans require full-system visibility. Scoped telemetry reads, including trends, span queries and traces, use inventories that published exclusive project bytes. The free-space readings remain available through the headroom fields.

The reply distinguishes a measured zero from missing coverage. An incomplete census or truncated session attribution yields partial coverage. Partial readings carry the bytes observed so far and can omit data. Only a complete allocation and complete attribution pass expose the authoritative total. An absent or stale report, removed or offline host, or executor without the footprint extension yields unknown. `coverageReason` gives the cause for an unknown or partial reading. For an incomplete census, `coverageDetail` (full-system reply) and `fleet.disk.coverage_gap` on the `host.disk.allocation` span name the first root the host could not measure and why, never a file inside it. A declared checkout that is not a usable Git checkout, or that lies in the executor's own directory, counts with the files it holds, under its project. A folder that cannot be read, a linked worktree whose main repository Git does not name, or a folder that contains the executor's own directory makes the census incomplete. A folder that does not exist holds nothing. A path that cannot be reached makes the census incomplete only while a project of today has its checkout there or an unfinished command names it, not when only finished commands do. Project rows are for measured roots or sessions and need no ClickHouse history. A missing project row has no measurement. `budgetBytes` is the current optional registration setting, independent of the census.

The host protocol extension is additive. Install the coordinator first, then let the executors update and send their next inventory. Until that report arrives, the footprint is unknown and full-system consumers can still read the legacy fields. Older coordinators ignore the optional extension. The inventory retains the existing request bound and can omit the extension when a report has no room for it. The read uses the saved observation and performs no filesystem walk.

### Fleet disk budget

A host can set `fleetMaxBytes` to a positive byte count through `hosts_register` or `hosts_update`. Null removes the budget. Fresh complete allocated-byte readings at or above this budget delay ordinary work on Linux. On Darwin the inode allocation budget is advisory because clones may share extents across inodes. Critical physical headroom delays ordinary work on every host. The wait reason is `disk_budget`; duty bots, cleanup, publishing and recovery remain admissible.

An inventory at 80% of budget requests a guarded sweep and remeasurement. Teardown-eligible overhead requests none: each inventory already removes it, and evicting caches does not replace bytes that a guard keeps. The `disk-budget` Problem opens only when the reading after the sweep is at or above the configured budget. Overhead that a sweep could not remove opens none; the `leftovers` rule names it from 5 GB on. Unknown or stale readings never establish a budget breach. Hosts reports unknown for offline or unupgraded executors and partial for an incomplete allocation. `telemetry_disk` compares each latest project sample with its preceding hourly median over 14 days. Its advisory anomaly flag requires more than twice the median and at least 1 GB of excess. Session teardown keeps the existing current-execution and ownership fences.

### Freed and kept

`telemetry_disk` with a `host` also answers what the host page shows, for a reader with full system access (run-end spans carry a project, so a project-scoped sum would be a part shown as the total):

* `freed`: the sum of `fleet.cleanup.bytes` of the host's `host.cleanup` spans of the last 24 hours, as `builds` (the bounded directories and `user-go-build`), `conversations` (`transcripts`) and `other`. Absent without one span.
* `kept`: the `fleet.cleanup.worktrees_kept.<reason>` counts of the latest `sweep` span of the last two hours ([worktrees made outside Fleet](#worktrees-made-outside-fleet)).

Every remover records its bytes: the executor's passes, the run-close log cleanup (`trigger: confirmed-run-logs`), a session teardown (`trigger: teardown`: the worktree, its retained output even when the teardown then stops, its caches, inputs and logs), a removed outside worktree, and the updater's pruning of old releases, managed CLIs and pre-deploy dumps (`trigger: update`). Executor tree measurements are allocated file bytes for the removed paths. Actual free space reclaimed depends on remaining links and shared extents. Not counted: run config files under `runs/`, project environment databases, personal output and input removal, trial and review copies, and the updater's staged downloads and UI assets.

### Disk capacity

The host heartbeat records bytes available to the executor on its data filesystem. A Windows executor running in WSL reads the Windows volume containing its distribution's `ext4.vhdx`. The executor uses the WSL distribution name, with `FLEET_WSL_DISTRO_NAME` available for a service that needs an explicit binding. An unresolved volume or failed reading is unknown. Below twice the cleanup floor (`contract.HostDiskReserve`) the executor runs an urgent guarded sweep and reads the volume again before it reports the reading that placement uses. This is also the monitored volume for exhaustion. A separate artifact or system volume needs its own reading. The inventory describes Fleet-owned files.

The rules pass reads the past 24 hours of executor disk heartbeat observations from ClickHouse. `hosts_list.diskCapacity` serves the same snapshot, with the latest valid reading in each one-hour bucket and a gap for any empty bucket. The burn rate is the loss in available bytes per hour between the latest reading and the reading closest to one hour earlier within 45 to 75 minutes in the same uninterrupted series of identified volume readings. The executor records an opaque source identifier for the filesystem or Windows volume it measured. A change, missing identifier or unreadable observation ends the comparable series. The snapshot retains absolute free bytes and links the latest valid heartbeat and any baseline used by trace ID. Time to full divides latest available bytes by a positive burn rate. Zero available bytes means full. If the latest read fails or a previously valid reading is stale, the snapshot shows last-known bytes and no current forecast. An unavailable collection or missing comparable evidence also makes the rate and projected time unknown. Flat or rising free space has no projected exhaustion.

The cleanup and the refusal of new work have separate floors (owner decision 2026-12-23):

* **Cleanup.** `contract.HostDiskFloor`, the larger of 30 GB and 5% of the volume's total bytes, which the heartbeat carries as `fleet.disk_total`. The sweep starts below twice this floor.
* **New work.** `placementDiskFloor`: 30 GB on every host. The host that carries the Fleet database keeps what its nightly jobs take: the largest difference between `free_before_bytes` and `free_lowest_sample_bytes` in the recorded receipts of `fleet-backup`, and at least 30 GB. Only nights whose backup is still kept count (`FLEET_BACKUP_KEEP_DAYS` in [fleet-backup.sh](../../go/update/fleet-backup.sh)), so one odd night leaves the floor with its backup. The coordinator reads this every minute. At startup the coordinator uses the local updater state to identify the database host, so other hosts use the 30 GB floor immediately, while the cleanup floor applies when the database host is unknown or has no recorded difference. The refusal names the free space, the floor and the night that sets it.

The levels use both. Without a total there is no level and no projected time.

| Level | Available bytes |
|---|---|
| Warning | Below twice the floor for new work, and below twice the cleanup floor |
| Critical, "placement refused for disk" | At or below the floor for new work (placement refuses below it) |

Only the available bytes set a level. The projected time to placement refusal on the host's page divides the bytes above the floor for new work by a positive burn rate; zero means the host is already refused. It extends one hour's change, so it opens no Problem and holds no work.

A Problem opens only when self-healing failed. The executor runs its urgent sweep when free space falls below twice the cleanup floor, and its heartbeat carries `fleet.disk.urgent_sweep_at` once that sweep has finished in the current episode. A reading without it opens nothing, and a volume the sweep restored above twice the cleanup floor opens nothing. The marker is read before the heartbeat reads the volume, so a marked reading was taken after the sweep, and a sweep credits only the episode it started in. Critical applies at the floor for new work or below it.

`disk-growth` counts and names `fleet.disk.other` only when both compared readings have it. If either reading lacks it, the alert describes growth in Fleet's categories only.

One rule finding opens a bot-owned `problem:host:<id>:disk-capacity` problem. Its text and evidence reflect the observations behind the finding. The text also names, from the host's latest inventory, Fleet's three largest folders and the used bytes outside the folders that Fleet measures. Missing telemetry preserves an open problem until the rule confirms recovery. Recovery uses the normal consecutive clean passes, and inactive hosts leave the rule’s scope.

### 13. Rules

Each is a row of the [rules pass](fleet-telemetry.md#6-rules); every number is a setting with a permissive default, and each finding becomes a problem with a bot owner (HAL0 by default), shown on System, never a button for the operator.

| Rule | Fires when | Cause key |
|---|---|---|
| `disk-growth` | a host's Fleet bytes (sum of section 12) grew by more than `rules.diskGrowth.share` (0.5) and more than `rules.diskGrowth.bytes` (5 GB) over 24 hours | `problem:host:<id>:disk-growth` |
| `disk-budget` | after a guarded sweep, a fresh complete inventory is at or above the host's [disk budget](#fleet-disk-budget); value: allocated bytes | `problem:host:<id>:disk-budget` |
| `leftovers` | the same worktrees are answered `teardown` or `unknown` in two inventories in a row and hold at least `rules.diskGrowth.bytes` (5 GB); a worktree kept by `cleanup.keepWhen` is not reported; value: count | `problem:host:<id>:leftovers` |
| `personal-output` | a `personal` project's run ended with an upload that failed, or the inventory finds a `personal` project worktree with an `output/`. The script upload check uses the last day of observed failures | `problem:project:<id>:personal-output` |
| `cleanup-failing` | a teardown reports an operation failure or unverified output, source or workspace ownership, or the same directory failed removal in two passes | `problem:host:<id>:cleanup-failing` |
| `orphan` | as designed in [telemetry](fleet-telemetry.md#6-rules) | `problem:execution:<id>:orphans` |
| `run-frequency` | executions started by one pipeline, trigger or bot within an hour above `rules.runFrequency.factor` (5) times its 7-day hourly median and above `rules.runFrequency.min` (50) | `problem:frequency:<subject>` |

### Disk-growth evidence

The rule compares the earliest and latest `host.disk` rows within 25 hours and requires the earliest to be at least 20 hours old. It selects each row as a unit and orders ties by trace and span ID. The finding carries `diskGrowth.baseline` and `diskGrowth.current` with trace ID, span ID, start time, and the reported byte categories and session directory counts. Exemplar links list the current trace first and the baseline second.

The problem saves this pair when it opens or reopens, independent of span retention. Sum the Fleet byte categories, including shared project caches and counting each session total once, at each endpoint and subtract the baseline sum from the current sum to obtain the reported delta. An absent category remains absent in the evidence and contributes zero in the rule's sum. Directory counts, volume capacity and free space are outside the sum. Daily maxima describe trends. Historical per-directory sizes, eligibility and sweep outcomes require their own observations.

### Agent transcripts

The hourly inventory also removes the transcripts of Fleet's own Claude, Codex and Antigravity accounts 14 days after their last use (newest file change). The host asks about the old ids and the ids in the folders they ran in; a transcript stays when an unarchived conversation or a bot holds its id (now or in any of its runs, a native fork not yet run included) or owns its folder, when a Codex session that stays was forked or spawned from it, when it is a subagent of one that stays or of an unknown one, when its file cannot be read, or when its account reaches it through a linked `projects` folder. No answer, or an older coordinator, deletes nothing. Claude's files are removed (the `.jsonl` and its `<id>/` folder); Codex runs `codex delete`, and Fleet's instruction note for that thread goes with it. A transcript that could not be deleted stays and is tried again at the next pass; the executor's log has how many failed, the first one's id and what the command said about it. `~/.claude`, `~/.codex` and `~/.gemini` of the person the executor runs as are never touched. For Antigravity the files are `conversations/<id>.db` (with `-wal`, `-shm`) and `brain/<id>/`; the folders are read from `conversation_summaries.db`, opened read-only. A conversation goes only when every folder it ran in is a session folder of this host (one that matches no conversation is still Fleet's), or every one is a place of Fleet's account probes: that account's home or `sessions/.antigravity-probe-session-*/worktree`. Anything else, or an unreadable index, stays. A parent is not held back for a child that stays: the folders alone decide. Its row in the index is left; a linked `antigravity-cli`, `conversations` or `brain` folder is not followed. A conversation that comes back to a deleted transcript starts afresh with a hand-over ([harness contract](fleet-harness-contract.md)); an archived one is forked with a summary. Code: [transcripts.go](../../go/executor/transcripts.go).

The coordinator checks requested transcript IDs in a separate read after the inventory write releases `GLOBAL`. Direct session IDs use the session key. An indexed lookup follows native IDs recorded on sessions and executions, including historical runs. Source writes and deletions maintain those references in the same transaction. Current conversation and execution visibility and the archive and bot rules still decide which requested IDs stay.

## Alternatives Considered

*   **Kill by process group or cgroup only.** `setsid` leaves the group. Cgroups exist on Linux only. The environment marker works on both platforms and survives every fork.
*   **A separate rule for swap occupancy.** `host-saturation` owns occupancy.
*   **A rule for swap movement.** Removed: of 46 paging episodes on PDS18 from 26 to 29 December 2026, 5 had memory pressure (PSI `some avg10`) of 10% or more. The heartbeat keeps the page counts.
*   **A per-worktree check from each host.** Rejected: hundreds of requests an hour; the inventory batch asks once per host per hour.
*   **Time-based worktree expiry.** Still rejected ([system management](fleet-system-management.md#time-based-worktree-expiry)): settlement and closure establish release eligibility.
*   **Keep N releases or N days of sessions.** Rejected: a count or a horizon is an invented limit; rollback needs `previous`, and a session directory is needed while it has a worktree or a run.
*   **Kill containers started during a run.** Rejected: no reliable link from a container to a run on a shared Docker host.

## Done when

*   A run that starts `nohup sleep 1000 &` and `setsid sleep 1000` leaves no `sleep` after it ends (executor test).
*   A cleanup pass on the three hosts finds no Fleet leftovers.
*   `hosts_list` on prod shows swap and top consumers for every host.
*   After a release with section 9, each releases root holds only `current`, `previous` and `harnesses/`, and each sessions root holds only worktrees, recently changed directories and directories whose protections are reported.
*   After a release with sections 10 to 13, an inventory on each host answers no `unknown` and no `teardown` older than a day, no `dam` worktree holds an `output/`, `hosts_list` shows `disk` for every host, and the six rules are in `telemetry_findings`. Once the release is confirmed on all required hosts, observe 48 hours of normal load. Record fresh per-host counts of session-local Go caches, directories without a worktree older than two hours, settled output-only leftovers and keep verdicts whose executions are all terminal. A missing sample remains unknown.
