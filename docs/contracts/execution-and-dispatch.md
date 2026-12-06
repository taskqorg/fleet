# Execution and dispatch

Executor readiness, worker model preference, native handoff and closure, and session reads and status. These rules extend the [Fleet contract](../../fleet.md).

## Readiness and placement

The candidate executor reports startup health after an authenticated poll during journal and worker recovery. Commands wait for recovery. Inventory runs independently. Follow [Self-update](../designs/fleet-self-update.md#34-health-and-rollback).

New task-bound coding workers prefer lower-cost models for [declared routine work](../work-allocation.md#model-classes).

An ordinary queued continuation may leave a paused home when another host passes normal placement checks. Keep explicit host pins, native forks, named workspaces and explicit working directories on their existing routes. A detached read-only continuation can use a fresh checkout. For a writable continuation, keep the paused home when its checkout may contain local work or when the prior project workspace is unknown. A writable non-bot continuation with a retained native thread also keeps its paused home. Bots can carry their retained conversation context into a fresh native session under the usual authority and handoff rules. Record the pause as the move cause, or keep the paused-home wait when no eligible alternate can start. Omit `holdsHome` for a paused home in either case. Active turns keep their existing lifecycle.

Under [B12](../work-allocation.md#placement-and-selection), a healthy home at its concurrency limit keeps the continuation pending with the host and capacity reason visible. Dispatch opens one Problem for the turn when the same home has held it at capacity for the shared two-hour stall interval. The Problem directs duty to check occupied slots and clears when that capacity wait ends. The turn retains its home affinity and resumes through ordinary dispatch when a slot frees.

For managed publishing, `project_readiness` checks repository visibility and merge authority for each configured repository's default branch with the same authenticated API identity as publishing. Fleet requests a host readiness check before dispatching the first automatic merge worker on a publishing route with no observation. The host reports the actor, branch rule and any unreadable evidence. Unknown observations include their reason. The latest known readiness denial for a publishing host, repository and target branch excludes the host from automatic merge work until a fresh check confirms access. Unknown and missing observations preserve the prior denial. The executor also checks before harness start when it hosts the publishing credential. Remote GitHub App writers use the mediator’s observation. An open [merge permission Problem](project-publishing.md#project-publishing) holds new automatic merge dispatch for its target while leaving diagnostics available.

## Handoff and turn recovery

Host moves start fresh with the retained handoff. Check native identity against the start command and receipts. A rejected nonterminal receipt leaves the outcome open. Pre-turn resume rejection fails after confirmed cleanup. [Codex recovery](../execution-continuity.md#codex-recovery) preserves queued work.

[Manual fresh-session boundaries](../execution-continuity.md#fresh-session-example) retain routing decisions, handoff packets and execution lineage.

The executor drains native turn output and closes owned processes before reporting the outcome. If a rejected host event leaves an ended turn active past shutdown grace, Fleet asks the owning host to clean up without cancelling queued turns. Host receipts and reconciliation determine the outcome.

Workspace teardown reuses a run's execution ID. Its receipt settles the cleanup command only. Lost-run reconciliation uses a teardown event only when it confirms workspace removal. A rejected teardown receipt provides no evidence that the run ended.

When a process exits between ownership verification and a cleanup signal, a fresh process snapshot can confirm it is a zombie even if the OS still reserves its PID. An unreadable live process remains unconfirmed.

Native updates [fence new work and drain active turns and callbacks](../designs/fleet-self-update.md#33-restarts) within a bounded grace.

## Conversation status and scoped reads

Conversation status is the state of its latest visible agent run by execution sequence. A conversation with no visible agent run is idle. Detail, list rows, membership, status filters, group and navigation counts, entity cards and search use this rule under their existing visibility scope. Tool calls remain in conversation history and resource accounting and do not determine conversation status.

A task-bound `session_start` with nonblank text or attachments retains its first turn for ordinary dispatch. An empty start creates an idle session and returns `nextAction` with guidance for sending the brief. Replaying a start request returns the same session without admitting another first turn.

A Fleet writer subject to [design admission](../design-system/README.md#design-first) retains its turn as waiting, with the current design prerequisite visible before placement. The turn has no assigned host, start command or reserved slot. A current valid selection and eligible placement admit the same turn and atomically move it to preparing on the selected host. Designer, read-only and nonvisual turns use ordinary dispatch.

Host-agent reads of queued messages and context handoffs default to the calling session. An explicit target must be that session or one it created. A bot may also target its own bot sessions and sessions attached to tasks it created or manages. A visible session outside that scope returns `403 Session belongs to another agent`. A missing or hidden target returns `404`.

## Placement diagnostics

- [E2BIG shadow](../work-allocation.md#e2big) leaves placement intact.
