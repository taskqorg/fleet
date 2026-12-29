# Fleet route health

A **route** is `(host, agent kind, account, project)`, the combination run outcomes are classified by ([execution and dispatch](../contracts/execution-and-dispatch.md)). Fleet keeps one state per route, tests every route that is not healthy by itself, repairs once, and then wakes the duty bot. Code: `go/coordinator/routehealth.go` (states, run inputs, placement skip, read), `go/coordinator/routetest.go` (tests and Problem), `go/executor/route_check.go` (the test on the host).

## States

| State | Placement | Meaning |
|---|---|---|
| `healthy` | takes work | Proven by a run or by a test, or nothing has failed yet. |
| `suspect` | takes work | One run failed; a test is queued. |
| `down` | skipped, refusal `route_down` | Skipped until a test or a run proves it. |

A route with no row is `healthy`. An observation that proves nothing changes nothing.

## Inputs

| Input | Effect |
|---|---|
| A run succeeded (its confirmed end) | The route is `healthy`, proven by `run`. A run that began before the route fell says nothing. |
| A run only started, was cancelled, or failed after its agent started (for example `nothing_delivered`) | Nothing. A started run can still be lost, and an agent that answered without a result says nothing about the host. |
| A run failed before its agent started with a host cause (`host-checkout`, `host-setting`, `host-remote`, `host-forge-login`, `host-not-ready`, `host-files`, `preparation`) | `healthy` → `suspect`; the same cause again → `down`. A different cause replaces the stored one. |
| A run its host lost (`abandoned`) | A failure like the one above. The lost run keeps its unknown outcome; recovery of the task does not change. |
| A route test passed | `healthy`, proven by `test`. |
| A route test failed | `down`. |
| A route test gave no verdict | The state stays; the next test waits longer (the readiness pause, never under 10 minutes). |

Every state change writes an audit entry.

## No start without origin

A run that is to begin from origin and cannot fetch does not start (FLT-118: no answer from the forge means no start). The executor tries a failed fetch once more after 5 s, then ends the start before the agent with `readiness-check-failed: remote fetch-failed: <git's reason>`, cause `host-remote`: the task waits, another host is tried and the route is tested. Two failures have their own code in front instead: `git-read-refused`, a refusal by Fleet or GitHub, which every host gets, so the run fails with its reason and the route keeps its state; and `checkout-layout`, a checkout that borrows the objects of another clone, keeps its refs as a reftable, has a link in place of a folder of its objects or refs, or names another repository as its origin, cause `host-setting`. A Git read that something before Fleet answered, such as the sign-in of its public address, is `git-read-blocked`, cause `host-remote`: another host may still reach Fleet. A fetch that no longer finds the default branch on origin is a failed fetch. This holds for the default branch, an `origin/<branch>` base, a review head that is not in the checkout, the base a review is compared with and Fleet `main` of a recovery review. Code: `go/executor/worktree.go`.

*   A conversation with read access takes the local copy of a new worktree's base instead when the fetch failed; a refused read or an unusable checkout stops it. Its instructions and its conversation page name the commit and its age. A review's freshness and comparison base have no local substitute.
*   A worktree the conversation already has, and the branch it already has, are used as they are.
*   A review head that the checkout already holds starts: it is the exact code that was asked for.
*   A checkout with no `origin` remote, in a project that names no repository remote, starts from `HEAD`.
*   The Git process that fetches works in a temporary Git folder that shares only the objects and the refs of the checkout: no setting of the checkout takes part.
*   The checkout must be a full clone, as Fleet makes it: a fetch asks for no missing object, so it fails in a partial clone.

## The test

The coordinator pass `route-test` (a named pass, so its absence is reported like any other) tests each route that is not healthy: at once, then about every 10 minutes. The test is the project's readiness host job on the route's host, for the route's agent kind, with two more checks on the executor:

*   `route-fetch`: a bounded check of the checkout's origin against the declared repository, followed by the same default-branch fetch and isolated fallback as a run. A failure records the origin mismatch or a redacted Git diagnostic.
*   `route-worktree`: in each checkout a detached worktree of what was fetched is added and removed again.

There is no AI call and no push. A test passes only when both checks ran and nothing failed; a host whose executor does not run them yet gives no verdict. Account checks are left out: **a test cannot prove the AI account or the sandbox**. The state says so (`provenBy: test`) until a run proves the route.

Each route has its own test, so each gets its own repair; one test runs per host at a time. An offline host is tested as soon as it answers again. A test job is not a run: the run lists leave it out, and merge readiness does not read it.

**A healthy route is not tested.** A new fault on an idle healthy route is noticed at the next run on it (owner decision 2026-12-25: each line that is not green gets its own check).

A route that no test can answer for (no project or no project settings, a host that is not registered or does not allow the project, no checkout of the project on the host) never stays `down`: it is `suspect`, and only a run proves it. The rows of removed hosts are deleted.

## Repair, Problem, duty bot

1.  The first failed test is followed at once by one safe repair and a second test: the job reads readiness afresh, runs `git worktree prune`, and fetches. Fleet touches no key, login, money or access.
2.  A second failure opens one Problem (source `route-health`) that names the host, agent kind, account, project, the cause and the last test. Routes of one host with the same failed check on the same repository share it, and so do all routes that cannot write the host's folder for worktrees. The duty bot's Problem trigger is made due at once, so it wakes also when no work waits.
3.  When the duty bot's own run waits on a route that is `down`, the Problem goes to the coordinator's list.
4.  A watch on the Problem ends when the route fails for another reason, or when a test after the start of the watch fails and no open task is linked ([Watching](fleet-system-management.md#problems-anomalies-with-a-bot-owner)).
5.  The Problem closes only when no route names it, so only on a passing test or a run that succeeded (or when its host is removed). A bot or a person may close it earlier: the failure from before that close does not open it again. A failed test or a new fall after the close, another cause or another affected route does, and so does a route that is still down 30 minutes after the close.

A route that fails again within 30 minutes of a passing test goes `down` and gets its Problem at once, with both facts. Tests still run, but a passing one opens it only after those 30 minutes: it does not flip.

## Placement

Placement skips a `down` route and nothing else; there are no shares. A run without a checkout ([rule](../contracts/execution-and-dispatch.md)) meets no `host-checkout`, `host-setting`, `host-remote` or `host-forge-login` fault: such a route does not skip it, and its success does not prove the route. A run that only reads may start on the local copy ([above](#no-start-without-origin)) and needs no forge login, so its success does not prove such a route either. A run that does not publish (a review, a Lab trial, a step without publishing) meets no `host-forge-login` fault: it runs on such a route, and its success does not prove the login. When no route is eligible the run waits with cause `route:<host>:down`. The ordinary dispatch stall Problem is not opened for that cause: the route's Problem owns it.

## The page

Live shows "Where agents can work": one line per route that is `down`, `suspect` or proven only by a test, with the cause, the last and the next test and what happens now; then the count of routes a run proved, and of routes nothing has proven yet. A host with a route that is not healthy is not shown as good on its tile. `route_health_list` returns the same rows with the same words.

The list reads the hosts only when a route is not healthy. For a route that is down with an open Problem it does not ask again whether a test is possible: the test pass asks that at each due test, so this note can be up to ten minutes old. The list reuses identical project reads within the caller's [read transaction](fleet-data-layer.md). Its `db.pool.checkout` span measures connection acquisition separately from the operation's statement timings.

## Storage

One row per route in `route_health`: state, cause and detail, failures, what proved it (`proven_by`), the last test and pass, the next check, the test job, the hold after a quick fall and the Problem's cause. `route_health_seen` makes each run count once.

## Acceptance drill

On a canary project break one route (for example make its fetch fail) and start one run on it, which fails and closes the route; leave no work waiting. Record the times at which Fleet marks it, repairs, wakes the duty bot, and opens it again after the fault is removed; compare the page with `route_health_list` at each step.
