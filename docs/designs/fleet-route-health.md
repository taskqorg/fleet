# Fleet route health

*   **Status:** Proposed, awaiting owner approval of this design and of the [contract change](#contract-change)
*   **Input:** owner decision 2026-12-14 (fplan round 2, "self-healing instead of marks", all eight proposals accepted, then "implement"); task T-FLT-1029

--------------------------------------------------------------------------------

## Overview

One mechanism replaces Fleet's separate host-trouble marks. A **route** is `(host, agent kind, account, project)`, the combination run outcomes are already classified by ([execution and dispatch](../contracts/execution-and-dispatch.md)). Each route has one health state, derived from run outcomes, readiness checks and probes. Placement reads the state. A person is asked only for what Fleet must not do itself.

Today one fluctuation can stop work on a host until a person acts: the T-FLT-994 preparation mark (per task and host, cleared only by a later start) and the lost-run mark of draft PR taskqorg/fleet#2137. Both become inputs of the model; neither stays a rule of its own.

## States

| State | Share of work | Meaning |
|---|---|---|
| `healthy` | 100% | No unresolved failure. |
| `suspect` | 50% | One failure since the last success. One failure is not a verdict. |
| `down` | 0% | Two failures with the same cause in a row, no success or other-cause outcome between. Fleet probes it. |
| `recovering` | 25%, then 50%, then 100% | A probe passed. The share returns in steps. |

Transitions (the only ones):

| From | Event | To |
|---|---|---|
| `healthy` | one failure (a [failure input](#inputs)) | `suspect` |
| `suspect` | failure with the same cause as the stored last cause | `down` |
| `suspect` | failure with a different cause | `suspect` (last cause replaced; the streak restarts at one) |
| `suspect` | a success, or an outcome that is not a failure input | `healthy` |
| `down` | probe passes | `recovering` at step 1 |
| `down` | probe fails | `down` (cause and diagnosis updated) |
| `recovering` | a real run or probe succeeds at the step | next step; after the last step `healthy` |
| `recovering` | any failure input | `down` (the cause is already confirmed, so no second chance) |

A route with no observation is `healthy`. Unknown inputs (a collection error, a stale or replayed receipt) change nothing and read `unknown` in the cause; they never count as a success ([evidence](https://github.com/taskqorg/specq/blob/4fbf1cf61d44900824dc6caa5ca7f23949281dcb/engineering/verification.md#unknown-is-never-healthy)).

## Inputs

All inputs reach one function, `routeObserve(route, outcome)`, which runs in the same transaction as the receipt that carries the outcome and is idempotent per execution ID, so a replayed receipt changes nothing. A host event batch that holds only teardowns or lost outbox entries is no input: a late one of an ended attempt is not a new outcome.

| Input | Outcome | Replaces |
|---|---|---|
| Run succeeded | success | the T-FLT-994 clear rule ("a run started later, or a host job succeeded") |
| Run failed before the agent started, host cause (`host-checkout`, `host-remote`, `host-not-ready`, `host-files`, `preparation`) | failure with that cause | the per-task `host_preparation` skip. The attempt rule of T-FLT-994 stays: the start is an attempt and the run returns to the queue |
| Run lost: the executor stopped reporting while the run was active | failure with cause `run-lost` | the lost-run mark of #2137 (first slice; its tests stay) |
| Readiness observation (10-minute executor check, account expiry) | failure with cause `host-not-ready` / `host-login` while it reports a denial; a clear is not a success | the placement refusals for readiness, which stay as the per-cause detail |
| Probe run | success or failure with the cause it hit | none; new |
| `provider-limit`, `agent-crashed`, `other`, cancelled, stopped | not a failure input; resets a `suspect` streak only when it is a real run that ended after the agent started | unchanged handling |

`Run lost` is observed only from a poll whose `activeExecutions` is an array. A poll with `activeExecutions: null` (the executor could not read its journal in time) is unknown: it never marks a run lost, never counts as "run absent" or as a silent host job, and drops no retained browser-site evidence.

`run-lost` is added to `contracts/vocabulary.json` with a plain-language text. The cause of a failure is always the registered cause; an unclassified failure is `other` and never counts.

## Placement and share

Placement keeps its rank steps. The route state adds one step: a route with share `s` takes a placement decision when a fixed hash of the work and the route (0 to 99) is below `s`, otherwise it is skipped with registered refusal `route_share`, cause `route:<id>`. Rules:

*   A `suspect` route is never at zero.
*   When every eligible route is skipped by share alone, the best route runs anyway; share reduces load, it never blocks work.
*   `down` routes are skipped with refusal `route_down`. When no route is eligible the run waits ([work does not stop](#work-does-not-stop)).
*   Explicit pins keep their route and report its state instead of overriding the host choice.

A run without a checkout ([rule](../contracts/execution-and-dispatch.md)) meets no `host-checkout` or `host-remote` fault: placement does not skip it for a route with that last cause, it does not claim that route's check, and its outcome other than a host failure leaves a `suspect` or `recovering` route with that cause as it is.

## Probe

Fleet checks a `down` route itself. The probe is one small run on the route: clone, write a file, commit, push and delete on a scratch branch (`fleet-probe/<route>/<id>`; the Antigravity ACP proof of the [contract](../contracts/execution-and-dispatch.md) is part of it for that kind). It counts apart from real work and carries no task.

*   First probe at once when a route goes `down`; then about every 10 minutes (`next check` is shown). While the host is offline no probe can run; the first poll after the host returns triggers one at once.
*   A pass moves the route to `recovering`. A fail keeps it `down`, stores the cause and starts [diagnosis](#diagnosis-and-safe-fixes).
*   Probes are single flight per route and stop when the route leaves `down`.

## Work does not stop

*   A lost run is requeued with its retained handoff and continues on a healthy route; the task does not fail and nobody fails it by hand. The attempt that was lost is not counted, as with the host-fault attempt today.
*   If every route is down, the run waits with cause `route:<id>:down` (several routes: the one that recovers first is named). A Problem opens only after 30 minutes without any route recovering, naming the causes and the next checks. It closes by itself when a route recovers.
*   A task never gets a route Problem sooner than that. The ordinary dispatch stall Problem for the cause is suppressed while route health owns the wait.

## Diagnosis and safe fixes

When a route goes `down`, Fleet runs the existing host diagnosis (`host_diagnose`-style read, no new access) and attaches the result to the route and, if a Problem opens, to that Problem.

Fleet fixes by itself only this closed list, each once per 10-minute probe cycle, each recorded as an activity entry with the cause:

| Known cause | Fix |
|---|---|
| Stopped executor | The host's own update timer (`fleet-update`, every 5 minutes on executors) restarts the service. No new access: it already runs there. |
| Failed or stale readiness check | Request a fresh readiness check. |
| Stale branch or checkout (`host-remote`, `host-checkout`) | Fetch the base branch and prune the retained worktree reference. |

Keys, money and new access are never touched: no login, token, subscription, billing or permission change. For those causes one Problem per route says exactly what the owner must do and by when the route will be re-checked; it closes when a probe passes.

## Visibility

The Fleet home shows one line per route that is not `healthy`, and a count line for the healthy routes: `windows · claude · <account> · <project> — down · host-remote: git fetch failed · next check 4 min`. A `healthy` route is listed on the route page only. Read through `route_health_list` (shared operation, R2), available to agents, the web app and `POST /api/ops/route_health_list`. State reads come from the stored row, not from a client calculation.

## Storage

One row per route in `route_health`: route key, state, step, last cause, failures in the streak, last success, state since, next check, diagnosis reference. The row is the derived value, rewritten by `routeObserve`; the run outcomes stay the truth and the row can be rebuilt from the last outcome per route. Every state change writes an activity entry (route, from, to, cause).

## Thresholds from the last 7 days

Run data for 2026-12-07 to 2026-12-14 (`agent_run` executions):

| Fact | Value |
|---|---|
| Runs, succeeded / failed | about 7,300 / 230 |
| Pre-agent failures (`preparation failed`, all execution kinds) | 21 `git fetch` failures on windows in the last 20 hours; 43 `forge-merge` readiness denials on 3 hosts, last on 2026-12-13 |
| Windows `claude`: failures that follow a failure of the same cause with no success between | 11 of 20 (the [down rule](#states) would have opened the route 11 times; the other 9 were isolated and stay `suspect`) |
| Every other route: pairs of same-cause failures in a row | 0 (each failure was isolated, so `suspect` at half share only) |
| Median short run (antigravity, windows) | about 90 seconds; Claude about 4 minutes; Codex 3 to 8 minutes |

The starting values follow from this:

| Value | Start | Reason |
|---|---|---|
| Suspect share | 50% | Isolated failures were 77% of the 47 failure inputs (36 of 47): halving costs little and keeps probing the route with real work. |
| Probe interval | 10 minutes | Matches the executor readiness timer; at least 6 times a probe's own length (about 90 to 240 seconds). |
| All-down Problem | 30 minutes | Three probe cycles. |
| Return steps | 25% → 50% → 100%, one success each; with no work the step advances on a passing probe | A step takes one run (3 to 8 minutes), so full share returns in about 15 minutes of work or 30 of idle probing. |

These are starting values, shown to the owner here; each is a constant in one place and changes from telemetry ([observe, do not gate](https://github.com/taskqorg/specq/blob/4fbf1cf61d44900824dc6caa5ca7f23949281dcb/engineering/performance.md#observe-do-not-gate)).

## Slices

Each slice is its own PR, in this order.

1.  Lost-run signal: PR #2137 rebased onto the model's `run-lost` input; its tests kept. No separate rule is approved.
2.  Model (built): `route_health` table, `routeObserve`, transitions, T-FLT-994 preparation failure as an input, `route_health_list`. Run outcomes feed it from `ingestRunOutcome`; nothing reads the state yet, so placement is unchanged until slice 3.
3.  Placement share and `down` skips (built); the per-task `host_preparation` skip removed. The share is a stateless hash of the work and the route against the share percent. A `down` route whose check is due takes the one run placement chooses for it: the choice claims the check (next check ten minutes on, the run named), and only that run's outcome settles the route until slice 4: a success leaves `down`, any other outcome keeps it down. The share fallback lifts the first-ranked share skip across all candidate groups when nothing else can run; a continuation is exempt on its home only. The lost-run skip `host_lost` stays until the `run-lost` input is wired.
4.  Probe run and `recovering` steps (not built; T-FLT-1320 replaces it).
5.  Work does not stop: requeue with handoff, all-down wait, 30-minute Problem (the Problem: T-FLT-1320).
6.  Diagnosis and the safe-fix list; owner Problem for keys, money and access (not built; T-FLT-1320).
7.  Fleet home line per route ([design first](../design-system/README.md#design-first) for the line; T-FLT-1039).
8.  Drill as an experiment task (not built; no task carries it).

## Drill (acceptance 8)

An experiment task with a verdict. Stop the executor on `windows` for 15 minutes while real work is queued. Success rule, fixed in advance:

1.  No task fails.
2.  Work moves to other routes.
3.  `windows` is `recovering` within 20 minutes after its executor starts again.
4.  Nobody presses anything.

"Returns" means `recovering` with a share above zero; full share follows by [steps](#placement-and-share). The verdict records the route's states with timestamps.

## Contract change

In [execution and dispatch](../contracts/execution-and-dispatch.md): the host-fault paragraph keeps the failed-start attempt and the requeue; its host mark is replaced by the route state; the "Planned (not yet wired)" paragraph is replaced by a pointer to this design. Both are in this pull request and take effect when the owner approves.
