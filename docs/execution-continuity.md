# Execution continuity

Requirements supporting [agent execution and environments](../fleet.md#agent-execution). Preserve completed work and make continuation practical when execution conditions change.

## Working areas

Pipeline steps declare required capabilities rather than machine identities. Architects configure suitable environments and preferences; callers may explicitly select an environment. Different steps may use different environments, while compatible steps may reuse one working area.

Execution prepares the selected environment and working area and makes required inputs accessible. A change of agent need not recreate the area; a change of environment requires access to the necessary materials. Show preparation progress, resource use and failures alongside execution.

An environment provides compute, software and access. A working area provides files for particular work: a worktree, a separate directory or an attached project directory.

Track each area's associated work, active users, origin (system-created or user-provided), retained materials and release conditions.

Prepare, use, preserve required results and history, then release. A pause or handoff may retain the area; one agent finishing does not authorize its deletion.

Automatically clean system-created temporary areas when no longer needed. A worktree directory an interrupted cleanup left without its `.git` link is renamed to `worktree.stale-<ms>` before the next start prepares a fresh one; the copy stays until the task is accepted (a detached conversation's or a Lab trial's at its own cleanup), and that teardown removes it. Preserve existing user and project files. Check unfinished changes and uncertain executor state before cleanup; show retained or abandoned areas, why they remain and available cleanup actions.

Before setting aside a native session's leftover directory, check whether Git still registers the intended workspace or session branch. If either registration blocks preparation, report whether Git marks it as locked, prunable or otherwise in use. A prunable registration can still hold the only staged copy of a change. Preserve the directory, registration and branch until the registered worktree can be restored or recovery of its files and Git state is verified. When the check cannot establish registration state, keep the leftover and report the failed inspection. Preparation reports these outcomes without local paths or raw Git output.

For a confirmed missing worktree in a settled Fleet workspace, the sweep reads back the staged tree and original HEAD from a recovery ref, keeping the registration's HEAD history and original HEAD reachable. It moves the intact registration outside Git's active worktree registry, next to the registry in the same repository. Locked registrations and registrations with Git operations or recovery state the sweep cannot verify stay in place. Branches and any files outside the missing worktree stay in place. The retained Git state cannot reconstruct working files already missing from disk.

Cleanup is an ordinary system operation using shared execution, retry and telemetry mechanisms. Trigger it from the area's release conditions after success, failure or cancellation, not solely as the pipeline's final step. Failed cleanup leaves occupied space and the failure visible; it does not invalidate a completed task result.

Measure preparation and cleanup duration, disk consumption and failures. Include their CPU and memory use in resource accounting. Worktree creation is visible work, not unaccounted setup.

Account for aggregate resource use across simultaneous preparation, execution and laboratory runs. Expose capacity, consumption and contention so concurrency respects configured resource limits.

## Session project selection

An ordinary session may explicitly select a granted project with `session_transition`. An omitted project may resolve only a single focused project; observation focus alone never changes execution authority. Multiple focused projects require explicit selection. A task-bound session cannot select a different project.

A selection during an execution is retained for the next execution, after the current execution ends. Preserve running and already queued execution snapshots. At application, recheck grants, prepare normal project checkout and rules, and carry the conversation through a handoff when project or working directory changes; incompatible native state is not resumed. Existing explicit holds remain in force.

Release old owned areas through cleanup using their original execution, project settings and directory. Retain dirty or unknown areas with a visible cleanup outcome. Workspace identity includes the project, host and workspace generation. Start and teardown carry the same immutable `workspaceKey`; absent keys preserve legacy directories. Keyed executions remain queued until the selected host reports `workspace-key-v1`, preventing older executors from ignoring workspace identity during rolling deployment. Each project change allocates an isolated directory and branch, so cleanup can run without racing the new checkout. Returning to a project uses a fresh generation and transcript handoff, while retained old work remains visible through its cleanup command and outcome. An active selection queues one internal continuation so the user request proceeds without another human message.

## Continuation and handoff

Distinguish exhausted account limits, lost connectivity, process failure and incompatibility. Show the cause, preserved state and available continuation actions.

Human and agent tools support waiting for recovery, using another authorized account, handing work to another agent and moving execution to another environment. Offer only actions supported by the target's capabilities and permissions.

Continue automatically within established rules; route substantive choices to the responsible person. Preserve the task and prior execution evidence across changes of executor.

A handoff carries the goal, accepted decisions, completed work, remaining steps, files, results and unresolved external operations. Provide sufficient working context and references to retained history; reading the entire history is not mandatory.

Before a planned pause or handoff, the worker records a checkpoint in the task's retained history. Include the last verified step and its evidence, retrievable references to saved work, the current applicable decision, the next action, and why work stopped or what must change before it resumes. Save source that would otherwise stay on the old host. If publication is pending or unconfirmed, keep the request identity, branch and exact head with the checkpoint. Automatic context handoffs give the receiving agent the IDs of stored results so it can retrieve their bytes.

The receiving worker reads the latest task, decision and checkpoint before making changes. Current authorized decisions govern work resumed from an older brief. Check the original publication receipt and the current change on its exact branch and head before retrying. If the effect remains unknown, retain that uncertainty and route it for reconciliation.

### Recovery responsibilities

- The master coordinates the agreed outcome across tasks and checks the installed effect against the agreement using independent evidence.
- The PM coordinates one writer, retains the task and its checkpoint on a temporary wait, and reads back the predecessor, current work and publication before directing any continuation.
- The worker preserves evidence, records the technical wait on the same open task, and carries the work through the project delivery rules when it can resume.
- The independent reviewer checks the candidate and its retained evidence under the project's review rules.
- Fleet records the history, decision and continuation and enforces the existing admission and authority checks.
- The owner decides product and authority changes and accepts results where human acceptance is required. The managing bot or coordinator handles technical blockers within existing grants.

For pending Fleet tool calls from earlier turns, use any retained resource reference for an [authorized status read](designs/fleet-pm-agent.md#non-functional-requirements). A receipt lookup refusal leaves the original outcome unknown.

Every handoff goes out within the automatic handoff budget (32,000 characters). Of a longer stored packet the newest part goes out, with a note on how to read the older turns, which stay in Fleet. A native session whose first turn, with its handoff, was refused as too long is not resumed: the next message starts a fresh one with a bounded handoff.

The system builds the handoff from retained data without requiring a response from the previous agent. That agent may supplement it when available. Identify missing or unconfirmed information rather than presenting an incomplete handoff as complete.

Coordinate access so handoff does not create conflicting writers to the same files. When the previous executor is unreachable, expose the uncertainty and establish safe access before continuing. Follow the [external-effect recovery rule](../fleet.md#system-requirements).

### Codex recovery

Publish a reusable Codex thread identity after Codex accepts a native turn. An explicit input-size rejection before acceptance becomes a failed execution after confirmed cleanup. A transport interruption or unclassified protocol failure leaves the outcome unconfirmed.

If the launch leaves no reusable thread, the next queued request gets a bounded, project-scoped history handoff. Carry fork-time context from the retained snapshot. Preserve outcome labels for shortened turns. Deliver the current request once and keep earlier requests as untrusted history.

### PM rollover

Fleet checks usage before dispatching the next turn of an existing native session for a PM role, the built-in `pm` profile, or a bot using its project's mapped PM profile. The coordinator setting `FLEET_PM_ROLLOVER_TURNS` defaults to 100 started turns. `FLEET_PM_ROLLOVER_INPUT_TOKENS` optionally triggers earlier from recorded input and cache-read tokens summed across started turns. The token threshold is disabled by default. Both settings accept positive integers. Missing usage still leaves the turn threshold in effect.

The first check counts prior turns in the conversation. Each rollover starts a new counting interval and retires earlier native threads from automatic resume, including threads under another account. The conversation identity, queued requests, workspace, and retained history carry forward.

The retained handoff uses the execution project's recent requests, observed outcomes and result references within the existing automatic handoff budget. It points the PM back to Fleet for older history and current work state. Bot memory follows its normal fresh-thread delivery. A launch that leaves no reusable native identity can rebuild the handoff for the next request. Earlier requests remain history.

## Fresh-session example

1. In Conversations, send `Remember demo code ORCHID-42. Reply ready.` and wait for the turn to finish.
2. In Actions, choose **Start fresh with context**. Enter `Reply with the demo code from the handoff.` and choose **Start fresh**.
3. In the child, read **Routing decision** and **Trigger**, then open **Read the handoff packet**. The packet contains retained turns from the source conversation in its current project. **Fresh execution** shows the child run's state, and **Source conversation** and **Source execution** link back to the origin. The packet reads `delivered` when the host acknowledges the child start.

The same path is available through `session_fork` with `strategy: "context"` and the next instruction in `text`. Ordinary Fork chooses a native fork when the source context and host support it and otherwise transfers context. If dispatch routes a named subscription’s fork to a different login or host, it transfers context from the source conversation. The `session_fork` trace records the strategy, reason and IDs of the source, child and packet. Inspect the child with `telemetry_trace` by execution ID.

## Evidence for improvement

Apply [system-wide observation](../fleet.md#observation-and-evaluation) to preparation, execution, cleanup and recovery, including operations that fail before an agent starts. Retain their history for later queries and comparison.

Architects and assisting agents can inspect where resources went, which tools were called most often, and where failures or repeated manual work occurred. Use this evidence to assess changes to project settings, pipelines, skills, tools and infrastructure; assessment alone does not change production recommendations.
