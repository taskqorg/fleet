# Execution and dispatch

Executor readiness, worker model preference, native handoff and closure, and session reads and status. These rules extend the [Fleet contract](../../fleet.md).

## Readiness and placement

Fleet writes that require the repository GitHub App wait and retry while its publishing host is offline or updating. The refusal names the publishing host and its temporary condition. A missing route while the publisher is online and available reports the App or executor capability that needs attention.

The Antigravity sandbox write probe checks native usage and the coordinator’s active quota rejection for the host binding before sending its prompt. The coordinator check is the admission point for quota reports from other hosts. The executor journals a run’s quota stop with the worker checkpoint and serializes local quota updates with the prompt write. The stop defers the probe through its reset, including across executor restarts and hosts sharing the subscription. Failed proofs from before quota checking are unverified and can no longer open a write Problem.

Owner decision (2026-12-09): every run outcome is classified by `(host, agent kind, account, project)` and a registered cause from `vocabulary.json` (`host-checkout`, `host-remote`, `host-not-ready`, `host-files`, `host-login`, `preparation`, `agent-crashed`, `provider-limit`, `other`), and tracked per combination.

Host faults (owner intake 2026-12-13, uses the placement and recovery loops of decision D1; code `go/coordinator/hostfault.go`). A start that fails before the agent starts, for a host or environment cause (`host-checkout`, `host-remote`, `host-not-ready`, `host-files`, an executor error before the harness started, a workspace error, a missing working directory), does not fail the run or count against the task. The failed start becomes an attempt: a failed copy of the execution that keeps the start command and its events and is marked `hostFaultOf`; counts and the task's primary-attempt reads skip it. The execution returns to the dispatch queue with no host. Invalid input, a busy session, a forge permission, a subscription login mismatch and any failure after the agent started keep their handling.

Route health (owner decision 2026-12-14; [design](../designs/fleet-route-health.md)). Each route `(host, agent kind, account, project)` has one state: `healthy`, `suspect` (half share), `down` (no share) or `recovering` (share returns in steps). One failure makes a route `suspect`; two failures with the same registered cause in a row, with no success or other outcome between, make it `down`. A pre-agent host fault, a lost run and a readiness denial are failure inputs of that model, and a success clears it; no input is a separate mark. Placement reads the state as registered refusals `route_share` and `route_down`. Fleet probes a `down` route about every 10 minutes (clone, write, commit, push, delete on a scratch branch); a pass makes it `recovering`. A lost run continues on a healthy route with its retained handoff; with every route `down` the run waits with the cause and a Problem opens after 30 minutes without recovery. Fleet diagnoses a `down` route and applies only known safe fixes; keys, money and new access are left to one owner Problem.

| Situation | Result |
|---|---|
| First host fails before the agent starts for a host cause; another host is eligible | The failed start is an attempt (not counted); the run is placed on the other host. |
| First host fails; no other host is eligible | The run waits with the cause; the task stays open. |
| Two hosts fail | Each route is `suspect`; the run waits only when no route is eligible. |
| A run later succeeds on the route, or its probe passes | The route recovers; the waiting run is placed. |
| The agent had started when the run failed, the cause is not a host cause, or the run is a pipeline step (its dispatch entry is single-use; follow-up) | Existing handling: the run fails, the attempt counts. |

Lost-run signal ([route health](../designs/fleet-route-health.md#inputs) slice 1). A run its host lost (`unknown:abandoned`: the host stopped reporting it, lost track of it or went away) records its place in the loss sequence (`hostLostSeq`). Until the route-health model takes this signal as its `run-lost` input, placement skips that host for the same work with registered refusal `host_lost` (passing class) and cause `host:<id>:lost`. Abandonment itself and task recovery do not change: the lost run stays failed and its outcome unknown. A continuation whose home lost its last run moves to another host under the forced-move rule below. The agent may have started on the lost host, so a start there proves nothing: the skip ends only when a run whose start command was created after the loss succeeds there; a host job does not end it. With no other eligible host the run waits with the cause. Runs abandoned before this signal shipped carry no loss sequence.

For sandboxed Antigravity in accept-edits mode, the executor advertises `antigravity-sandbox-write-v1` after a local ACP turn has written a file, run Git status and committed the file in an isolated linked worktree. Fleet checks the result on disk. The executor uses the normal launch flags, a ready local binding and the CLI's default model. The capability stays absent while evidence is missing or invalidated.

For the probe and Fleet-managed writable Antigravity turns in sandboxed accept-edits mode, the executor provisions a linked worktree backed by a Git repository private to that workspace. The executor verifies the repository and its registration for the exact worktree before adding only that private Git directory to the Antigravity workspace. Git writes its index, objects and refs there. Read-only turns receive no extra writable directory. The private layout preserves base, branch reservations, commit identity, publishing, continuation and guarded teardown. Host operations check the private Git configuration before using it. Publication stages the selected head and its Git objects in a host-owned repository with its own configuration. Teardown retains the private worktree when additional local refs hold work the source repository cannot verify. Existing shared worktrees with local changes or unpushed commits are preserved unless Fleet verifies their state has been transferred. To migrate a clean shared worktree on a session branch, the executor verifies the exact branch head against the bound project repository using a temporary Git directory with its own configuration. It fetches the branch to check ancestry when its published head differs from the worktree commit. A failed verification retains the shared worktree and identifies the compared refs.

The executor caches the result for the observed CLI executable, version, account and effective sandbox launch configuration, including the binding arguments and environment. It stores only the configuration fingerprint and restores only a matching proof within the 10-minute refresh interval. Until a measurement completes for a new or invalidated identity, the probe reports `not-measured` with its first start time (`since`), which `hosts_list`, host rows and placement skips show as `sandbox write: measuring since HH:MM` without raising a Problem. An early tool failure on the provisioned Git link or output directory invalidates the proof, removes the persisted proof, and requests a fresh probe. A failed probe opens the [host Problem](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner). A passed probe clears it. Both placement and command handout use the same capability.

The executor also evaluates readiness per `(host, project, agent kind, account)` when dependencies change and on a 10-minute timer, reporting observations on the capability poll: worktree-root write access for Codex and Claude, configured forge logins, and WSL Claude credentials. The coordinator pairs these observations with account login expiry (unfinished sign-ins past the 15-minute window) and account quota history (enabled quota-bearing accounts with no prior quota reading) to maintain deduplicated readiness Problems and placement refusals with a scoped remedy and authorized actor. Offline hosts hold open readiness Problems until a fresh observation clears them.

An unavailable ACP turn, an unconfirmed tool result, unreadable Git evidence, or a turn that leaves the scratch branch at its base provides no write assessment. Record the reason and retry under the existing measurement schedule. A timeout retains a matching in-memory proof and records the refresh timeout in the executor log. Other inconclusive results retire it and withhold the capability until a probe passes. An explicit probe command denial or a commit with confirmed missing or incorrect evidence still fails the probe.

When no matching proof exists, it reports `not-measured` with `since` (transitioning to `unknown` after 30 minutes without a result). A continuation leaves its home at once only when the home's last poll carries a failed probe. Absence or `not-measured`/`unknown` holds the home for `continuationHostWait` from the first waiting pass, then the continuation moves if another route can take it ([work allocation B12](../work-allocation.md#placement-and-selection)). The kept earlier probe and its open Problem do not force a move. No Problem reports a host that never completes a probe.

A forced move to another host does not wait for the home worktree and deletes nothing there. Work left on the old host is not carried over and stays there. Dispatch cannot observe whether that worktree is clean and pushed, so the `host_move` handoff always says that uncommitted or unpushed work may remain on the old host in the session worktree. The move in `route_decision` carries the same note unless the run is read-only without a branch. Holding instead would keep the session on a host that cannot write.

A Fleet writer that cannot start while a required design selection is absent can wait while a design offer is open or a designer is active. If both are absent, cancel the unplaced writer and wake the task for design and recovery. An unplaced execution waiting on permission past the task idle interval does not count as progress in the liveness audit.

The candidate executor reports startup health after an authenticated poll during journal and worker recovery. Commands wait for recovery. Inventory runs independently. Follow [Self-update](../designs/fleet-self-update.md#34-health-and-rollback).

New task-bound coding workers prefer lower-cost models for [declared routine work](../work-allocation.md#model-classes).

Every background pass must isolate independent items. An item failure rolls back that item's transactional work, records its identity and reason, and leaves other items' attempts and outcomes independent. Bounded scans advance across failed items and revisit them on the next sweep. See [coordinator passes and implementation coverage](../designs/fleet-telemetry.md#coordinator-passes).

A taskless, unassigned agent run is orphaned when its pipeline owner is missing or terminal, or its conversation is missing or closed and it has no live pipeline owner. Placement rechecks that evidence and fails the unstarted run under its existing locks. An active pipeline or conversation can own queued work without a task.

For placement, a permanent invariant failure rolls back the placement, fails the still-unassigned execution with the exact diagnostic and raises one Problem per execution. Retryable or unclassified errors leave the affected execution queued.

Dispatch preserves the task, session and execution directors. The serving subscription's holder is recorded on the execution. See [director and take](../designs/fleet-people-access.md#5-director-and-take).

Reviewer start and dispatch use the same Codex quota binding proof lookup. A partial index lets PostgreSQL find a host's proof commands without scanning unrelated commands. The lookup checks matching commands from newest to oldest and reads the latest eligible event for each command it visits. It stops at the newest command sequence with an eligible event and uses event sequence to break ties. An eligible probe without a usable native identity can still be the latest observation.

An ordinary queued continuation may leave a paused home when another host passes normal placement checks. Keep explicit host pins, native forks, named workspaces and explicit working directories on their existing routes. A detached read-only continuation can use a fresh checkout. For a writable continuation, keep the paused home when its checkout may contain local work or when the prior project workspace is unknown. A writable non-bot continuation with a retained native thread also keeps its paused home. Bots can carry their retained conversation context into a fresh native session under the usual authority and handoff rules. Record the pause as the move cause, or keep the paused-home wait when no eligible alternate can start. Omit `holdsHome` for a paused home in either case. Active turns keep their existing lifecycle.

For managed publishing, `project_readiness` checks repository visibility and merge authority for each configured repository's default branch with the same authenticated API identity as publishing. Fleet requests a host readiness check before dispatching the first automatic merge worker on a publishing route with no observation. The host reports the actor, branch rule and any unreadable evidence. Unknown observations include their reason. The latest known readiness denial for a publishing host, repository and target branch excludes the host from automatic merge work until a fresh check confirms access. Unknown and missing observations preserve the prior denial. The executor also checks before harness start when it hosts the publishing credential. Remote GitHub App writers use the mediator’s observation. An open [merge permission Problem](project-publishing.md#project-publishing) holds new automatic merge dispatch for its target while leaving diagnostics available.

## Handoff and turn recovery

First start hand-out checks the selected account's live grant under a shared row lock. If a writer holds the row, the coordinator records the account ID and the lock wait on the execution. A host's long poll retries promptly in a fresh transaction, so a blocked account does not hold up other commands or a stop. Execution status shows when an unhanded start is waiting or stalled, including taskless runs and detached reviewers. The preparing task row, the owner card and the review replan timeout carry the recorded blocker when available. If no blocker was observed, they distinguish a pending start from a start already handed out.

Stop and first hand-out use the same execution lock. Stop settles a preparing execution locally when its start is confirmed never handed out, including a start the coordinator refused. When a poll has committed a hand-out, stop uses the host receipt path even if the response may have been lost.

A review replan uses the stopped writer as its evidence source and the inputs retained at replan admission. It has no delegated inputs to bind. The first hand-out rechecks the replan deadline when the poll is ready to commit.

Host moves start fresh with the retained handoff. Check native identity against the start command and receipts. A rejected nonterminal receipt leaves the outcome open. When Codex rejects a task’s native resume before the turn starts, confirmed process cleanup lets Fleet queue the same request in a fresh native thread through ordinary placement. It needs no stdout end-of-file, since the executor stops reading at the refusal and no turn was sent. The failed run keeps Codex's error message, redacted and capped, after the error code. Fleet retains the conversation, bounded history handoff, workspace identity and delivery check. The rejected launch remains diagnostic history and consumes no task attempt or recovery turn. Task holds, cancellation and current grants still apply. Transport failures with uncertain outcomes follow normal reconciliation. [Codex recovery](../execution-continuity.md#codex-recovery) preserves queued work.

[Manual fresh-session boundaries](../execution-continuity.md#fresh-session-example) retain routing decisions, handoff packets and execution lineage.

The executor drains native turn output and closes owned processes before reporting the outcome. A final native result on a plain-stdout harness (Claude) states the harness outcome and starts the shutdown grace. A leader that exits by itself keeps its own exit status. A leader still alive when the grace ends is ended by the executor with its owned processes, and the run then reports the outcome its result stated: completed after a success result, failed after an error result. The outcome is unknown only when that teardown or the stream drain is unconfirmed.

| Leader after the final result | Teardown | Reported outcome |
|---|---|---|
| Exits by itself | none | its own exit status |
| Alive at grace end, worker kills it (SIGKILL) | owned cleanup succeeds | success result: completed; error result: failed |
| Alive at grace end | owned cleanup fails, or stream drain unconfirmed | unknown |

If a rejected host event leaves an ended turn active past shutdown grace, Fleet asks the owning host to clean up without cancelling queued turns. Host receipts and reconciliation determine the outcome.

A terminal host receipt for an agent run outside a pipeline or experiment locks the execution, its session and the session that created it when present. The receipt rechecks eligibility and the lock set inside the write transaction. A changed scope asks the host to retry before the receipt can settle. The bundled process close, execution transition, creator wake and workspace release settle in the same transaction. Dispatch skips busy sessions and can advance other work while the receipt settles.

Terminal receipts for standalone artifact verification and account status inspections lock the execution and recheck the execution scope and stored command under row locks. Artifact verification results and account observations still use their respective report routes. Account limit probes retain their shared lock path, including the dispatch lock that serializes probe settlement with admission.

A start command retired during abandonment can settle from its authenticated terminal receipt if it was handed out. A confirmed terminal execution remains final. Duplicate receipts are idempotent, including a replay of a terminal status recorded by an older coordinator while the run stayed unconfirmed. A requester receives one correction to the provisional outcome. A detached review uses its existing result queue for the correction and stores its final reply when available. Apply the [task custody and audit rules](task-lifecycle.md#recovery-and-reconciliation) when a receipt corrects an abandoned run.

An explicit empty host active-execution list is evidence that the executor owns no commands. The existing missing-run reconciliation uses this evidence with its current grace period and queued-receipt protections. Missing or unreadable lists remain unknown.

A worker completion and its host tool acknowledgement commit together, serialized on the reporting execution and its task. Completion checks and writes run outside the coordinator's global write lock. The host retains a timed-out completion report for idempotent retry.

A missed process snapshot while observing a running turn does not invalidate later cleanup and settlement evidence. If the terminal output or process cleanup remains unconfirmed, the executor retains the uncertainty and its observed cause. A replacement executor uses the same detached worker exit record and journal to deliver the receipt.

Workspace teardown reuses a run's execution ID. Its receipt settles the cleanup command only. Lost-run reconciliation uses a teardown event only when it confirms workspace removal. A rejected teardown receipt provides no evidence that the run ended.

When a process exits between ownership verification and a cleanup signal, a fresh process snapshot can confirm it is a zombie even if the OS still reserves its PID. An unreadable live process remains unconfirmed.

Native updates [fence new work and drain active turns and callbacks](../designs/fleet-self-update.md#33-restarts) within a bounded grace.

## Conversation status and scoped reads

Conversation status is the state of its latest visible agent run by execution sequence. A conversation with no visible agent run is idle. Detail, list rows, membership, status filters, group and navigation counts, entity cards and search use this rule under their existing visibility scope. Tool calls remain in conversation history and resource accounting and do not determine conversation status.

A task-bound `session_start` with nonblank text or attachments retains its first turn for ordinary dispatch. An empty start creates an idle session and returns `nextAction` with guidance for sending the brief. Replaying a start request returns the same session without admitting another first turn.

Host-agent reads of queued messages and context handoffs default to the calling session. An explicit target must be that session or one it created. A bot may also target its own bot sessions and sessions attached to tasks it created or manages. A visible session outside that scope returns `403 Session belongs to another agent`. A missing or hidden target returns `404`.

Fleet omits `session_handoffs` from direct MCP and Code Mode discovery when the effective agent-tools identity has a machine grant that denies it. The execution's original requester supplies that identity after a subscription take. The coordinator still checks the current grant on every call. Fleet designer previews exclude this tool under their existing grant.

Fleet includes the applicable handoff packet in the receiving turn. Where offered, `session_get` for the worker's own session shows handoff metadata and delivery state. For a publishing run, use `project-publishing.status` with the candidate head to read pull request, review, CI and merge evidence. See [continuation and handoff](../execution-continuity.md#continuation-and-handoff) and [project publishing](project-publishing.md).

`execution_status` reports harness-agnostic run activity in `activity` (`lastAgentActivityAt`, `lastDeltaAt`, `quietMs`, `lastAction`, `toolsCompletedThisRun` from event rows, `processAlive` from host observations, and static per-harness `coverage`) using the shared `fleet_run_activity` predicate over `event_execution` without hydrating archived payloads. Every signal uses `{value, at, source}` or `{missing: reason}`. Running executions return a real `next` operation (`execution_status`, or `problem_get` with `stalledProblem` when an open agent-inactivity or stuck Problem exists) and an absolute `recheckAfter`. Both `SilentNativeTurns` (1-hour stop) and the 30-minute stuck telemetry rule share `fleet_run_activity`; an open action does not delay the 1-hour stop.

## Placement diagnostics

- [E2BIG shadow](../work-allocation.md#e2big) leaves placement intact.
