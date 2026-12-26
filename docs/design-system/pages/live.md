# Live

**Status.** The app implements the Live composition in `app/src/views/live.tsx`. [Hosts](hosts.md), [Runners](runners.md) and [Delivery](delivery.md) keep their detail; Live is the glance over them.

**App route:** `/live`, the default Fleet dashboard. See [entry and legacy links](home.md). A wall mode, `/live?wall`, hides the navigation and the shell header for a TV.

**Purpose.** Answers "what runs where right now, and what is broken?" ([principles](../owner-rules.md#principles-card) 1). It is the technical picture of the whole fleet: hosts, worker slots, projects, delivery and CI. It is built to watch from across a room: it moves while work runs, and when something breaks that is the loudest thing on the screen.

## Layout

The normal route uses a full-width composition beside the app rail. Wall mode fills the screen and keeps the information passive.

1. **Intake and time.** The fleet status opens existing diagnostics. The red pill names the leading cause (`Starts refused`) and a [line under it](#task-and-host-diagnostics) gives the counts; the danger tone is only for trouble (OR-56). A host that refuses every start reads `Refuses starts` instead of `Available`. A healthy pill requires a current zero-stall read and no host trouble. Normal Live hides the healthy pill at Flow of 5% or less. A failed, stale or unavailable observation stays unconfirmed. Show the three fleet machines with current intake, occupied and effective slots, and launches in twelve five-minute buckets. Present configured restrictions, offline and unknown explicitly. Details and the inspected hour share the top strip with the chart period at the far right, after the date. Keep Balancing and preparing stalls reachable with their existing destinations and reasons.
2. **Figures.** Agents, runs, done, tokens, spend and failed starts each keep their own visible history at narrow widths. The labels name their different time windows. A readiness check that finished and reported a gap is not a failed start: it raises no figure, failing slot, strip tick or pill; the Problem `Host is not ready` owns the gap. A check that could not run counts. Keep established totals, freshness, partial-coverage and unavailable reasons. Diagnostics include the same baselines and qualifiers as the full figures.
3. **Charts.** Flow, Lead Time and Cost & Waste follow the figures and share the period and cursor. At viewport widths up to 1000 CSS px, the Problems summary sits before the charts. Compact Live shows the inspected hour once in the shared top strip. Show the three compositions side by side from 880 CSS px of panel width and stack below it. Details reveals the full breakdown and controls. Keep gaps, scales, clipped values and missing evidence explicit.
4. **In work.** The left column lists every scoped task in work, with stalled tasks leading under one heading per cause, the oldest cause first, and their age visible, then the tasks that are not stalled. A task's dot says what holds it now, in the same words on hover: "Waiting for you" with the attention dot only while a question that [Home](home.md) counts as waiting for a person is open, with or without a named addressee and whatever the state of the delivery, else what it waits for with the neutral dot, for example "Delivered · unproven, waiting for live proof" or "Waiting for another task". A delivery whose proof cannot be had says "Delivered · cannot be proven". A question to a bot or the coordinator reads "Waiting for an answer". Only a start that no host takes ("Waiting for a host", "Waiting for permission", "Start stalled") keeps the attention dot without a question. Keep budget and recovery actions, task navigation and return focus. The right column stacks Hosts, Projects, Delivery with checks, and recent events. It is at least 30rem wide, so Projects keeps its shared header beside open navigation (1176 CSS px) and In work narrows instead. On narrow screens it follows In work.
5. **Projects and Hosts.** Projects links to its catalogue from the count and arrow in the first cell of the shared header. Hosts shows its count in the first cell of its shared header. Projects aligns Running, Open, Queue, Done today and 24 h under shared headings. Count each open task once. Queue shows one total with the queued and held counts in its description. In `live_tasks`, a held task has `state: paused` and `pauseReason: held`, regardless of execution activity. Running includes other tasks with an active preparing or running execution, including paused tasks. A task whose [outcome](../../contracts/task-lifecycle.md#delivery-and-proof-states) is Waiting, because no host takes its run, counts as one without an active execution. Open includes the remaining tasks, including paused tasks without an active execution. Open the project from its name and reveal its completed tasks separately. Hosts aligns CPU (load per CPU), RAM and free disk histories on five-minute intervals over one hour. Expanded hosts show starts and their authorized outside-Focus counterpart for the latest 15 minutes when the hourly read confirms it. Show units and gaps. Swap stands before the free disk space, in the attention tone and without a row of its own, only while it is trouble: above 80% of its capacity (the threshold of `host-saturation`), or up by a tenth of the capacity or more since the hour began ("Swap 4.6 GB / 8.6 GB, growing"). Swap in use alone is not trouble, because a host keeps there what it once moved out; on macOS it never counts under normal memory pressure. A host still opens System and reveals slot tiles, failure details and the two-hour activity timeline inline.
6. **Diagnostics.** Same-kind rows share the same controls. Keep Delivery stages and age, route causes and retry, Hosted and Self-hosted CI, and event destinations. Fold a repeated status into a heading only when every row has that exact status and the heading remains in context.

## Visual hierarchy

Use the [shared typography tokens](../tokens.md#type) and OR-19. The Live target at a 16 px root is 12 px for supporting text, 14 px for body text and 18 px for key figures. Express these roles through relative shared tokens. [Figure tiles](../controls/figure-tile.md) own the summary layout. OR-68 governs shared context in the top strip and legends, with precise values and timestamps in standalone details. The [Live row contract](../controls/live-row.md#work-and-event-rows) owns In work and Just now. Follow OR-49 for each repeated block.

Not built: the full Live type scale and summary hierarchy.

## Disclosure defaults

Open PRs and Stale start expanded. Hosts starts collapsed. Save the two Delivery choices as independent panel keys and the explicitly opened host as `liveHost` using [person preferences](../patterns/app-shell.md#person-preferences). A missing host stays collapsed. Wall follows its passive composition.

## Live charts and history details

Billed shows one amount, the metered charge. Its description starts with the day in UTC, for example `Billed $0.05 · Subscription ≈$401.53 · UTC`. The monthly amounts follow. Both use Fleet’s money format. For incomplete coverage, show the lower bounds and name the unpriced uses for today. If today’s amount is unavailable, give the reason. Hover, focus or activate the amount to read the description, including on touch. A tap keeps the description open through live updates. Tap the amount again, tap outside or press Escape to close it. The three hourly charts keep their narrow legends beside their plots where space permits and mark estimated or wait series with diagonal hatching. Figures and chart legends reserve space as measurements change.

Hosts places the capacity total (Σ) in the first row below the header and aligns occupied and effective slots, harnesses, starts, CPU, RAM and disk. The Delivery heading gives a concise observed CI or Routes cause with counts. Its disclosure remains available without history and gives each group a summary, named untried routes, failures, stale reads, retry and links to the underlying diagnostics. CI and the PR list always describe current activity. On narrow screens the host name button fills the left cell, keeping the resource and launch controls independent. Hosts starts collapsed on a clean visit. Live remembers the explicitly opened host by ID, including an all-closed choice, per signed-in person. Returning and reloading restore that choice. Refresh and activity never select a host, and an ID absent from the current host list is ignored. Wall keeps its passive host trouble details and does not use the saved choice. An expanded host brings current work and its recent timeline together. Each current task has one card per phase per host. The host summary counts Running, Preparing and Finishing separately and marks unavailable phases. Jobs use three-minute start buckets with failures distinguished in the histogram. The failure total and job buckets open the underlying runs from the pinned detail. A pinned job bucket retains its time bounds as the live window moves. Every run, including a child run, retains its own timeline mark and Run link. Between runs, the timeline gives the interval summary. The pinned card opens existing, authorized Task, Session and Run routes.

Normal Live shows every current scoped change. Open PRs and Stale have their own disclosures. Stale holds failures whose recorded current stage began more than seven days ago. Wall previews five rows. Within each group, failures lead and older stages come first. Each row names the stage and age. A failed or canceled GitLab pipeline reads CI stopped and explains both possibilities in its details. Open one row inline for the UTC stage time (YYYY-MM-DD HH:mm UTC), recorded branches and authorized Delivery and forge destinations.

The Delivery history chart shows PR checks, Queue, Release, Install and the retained go-test job on one UTC axis. The chart shares the upper charts’ start and end over 24 or 168 complete UTC hours. The chart reads version 1 of the [Live Delivery series](../../designs/fleet-delivery-pipeline.md#live-delivery-series). The server aggregates the retained PR and run events directly. Each hour shows its maximum duration, sample count and the median of the last twelve observations before the hour starts. The exact UTC hour and its sample count remain readable in the details at narrow widths. Callers that omit the hourly window retain the six-hour aggregates. Intervals without observations have no point. When twelve prior observations are available, use the server’s recorded baseline and spike flag. Missing observations leave gaps. Markers follow explicit PR relationships across intervals. The hover preview shows the recorded PR, its authorized task when linked, and the queue attempt’s longest successful non-reused job and runner wait when known. Pinning offers links to the PR, task and exact CI attempt where evidence exists. Access follows Delivery history, and pinning fetches additional release details on demand.

Pointer hover previews the point beside the pointer. Leaving or scrolling dismisses the preview. Click, tap or Enter pins the details card, which docks at the bottom on narrow screens. Arrow keys move among available measurements. Close, Escape and outside clicks dismiss the card. Links open in a new tab, and closing from the keyboard restores focus. A refresh keeps a pinned object and interval or shows that its evidence is unavailable. At rest the chart ends with its legend.

The chart names only the repository with recorded history in the selected scope. A scope without supported history will hide the chart and retain the scoped Delivery PR list. An empty time window within supported coverage remains a history result.

## Task and host diagnostics

### Problems

Normal Live shows one compact impact summary in the main column before In work, with the narrow placement above. Problems, work tables and Delivery are separate. The server applies focus or project exclusions to the open Problems before sending the summary. Include records without a matching task. Count each Problem once. Needs you requires a current eligible decision on the same Problem. Stuck / Failing includes stalled Problems and new recorded regressions, retaining their impact groups. Tracking holds the other open Problems in its collapsed disclosure. Outside counts cover the authorized nonignored complement and require a confirmed read. One row per foreground impact shows its meaning, affected object or object count, a short recorded symptom and the number of Problems. Each row opens its Problems with phase, age, owner and links, including a readable task that tracks the Problem. The original text and latest note open on explicit request.

Regression requires a recorded Bugsink regression event. No progress requires the server's consecutive finished task runs without recorded changes. Its row is per confirmed task. Include foreground proof records for the same authorized task ID in that task's disclosure once, with each record's own symptom and phase. Leave all other proof records in Unverified. The relationship identifies the affected task and carries no causal claim. No access requires an explicit publishing authority verdict. Unverified requires an installed delivery with a recorded missing check or original, or a task recovery observation that explicitly awaits proof. Conflict requires incompatible observations tied to the same requirement, object, version and comparable conditions. The current Problem sources do not retain those observations together. When impact is unknown, show the recorded phase and a link. Impact never implies a request for the operator to act.

An empty confirmed result can say there are no open Problems in scope. A missing result stays unknown. Kept or partial data identifies its coverage and keeps the loaded records accessible. In work holds the complete scoped list of stalled tasks in a disclosure. The status indicator opens it and moves focus to its heading, including when a host problem also appears. If the read failed and there are no kept rows, the indicator goes to the retry in In work. Wall keeps its passive stall list and status.

Stalls are grouped by cause and lead In work (owner, 2026-12-21: option B, not a full-width band). Each cause appears once in words with `×N` (OR-58) as a [cause heading](../controls/live-row.md#cause-heading), the oldest cause first, in the cause's tone. The server's main reason (for example a quota reset time) stays beside the cause as passive text, in wall mode too; the per-host refusals of a start sit behind a disclosure, and wall mode shows them as passive text. Each task is a short row with its attempts and age.

*Starts refused* (danger) means placement ran for the run and every candidate host refused it, or that no host at all can take the run (a placement defect: every route refused for a defect, or no route exists); a defect reads with its cause even when it names no host. A start gated before host candidates exist (a permission decision, the director's access such as a subscription or a login, another prerequisite) is no refusal: it is its own cause, named for what it waits on (`Starts wait for permission`, `Starts wait for access`, `Starts wait for a prerequisite`), never `Starts refused` and never with host refusals. It takes the attention tone when it waits on a person or a prerequisite, the danger tone when access is missing. A start that no host refused for a fault waits on a fleet at its limit, which is healthy (hosts full or busy with their own runs, quota or budget spent, a share, a pause, an update drain): `Starts wait for capacity`, in the attention tone, never `Starts refused`. When the wait names a browser grant that the project lacks on a host, and not every route is refused for a defect, it waits on a person: `Starts wait for permission`, never capacity. A completed task is never a stall, in a fresh read and in a stall snapshot kept while a refresh fails once `live_tasks` reports the task completed. Section counts (start stalls, stalled, not stalled) add up to In work. A task past its run mark reads "needs a look (N runs so far)" on its status line. Idle tasks awaiting a result stay in Tasks unless delivery is in flight. Normal Live restores focus and scroll after a task opens. When the row is gone, focus the In work link and preserve as much scroll as keeps it visible. New interaction cancels pending restoration. Addressed owners use the same [recovery pattern](../patterns/stall-recovery.md) in Live. The [stall groups](../../../packages/ui/book/scenes/pages/live/stall-groups/scene.json) scene shows the approved grouping (`lead`, `clear` and `unconfirmed` states). The [stalled work](../../../packages/ui/book/scenes/pages/live/stalled-work/scene.json) and [bulk recovery](../../../packages/ui/book/scenes/pages/live/bulk-recovery/scene.json) scenes include wall and passive states.

Under a red status pill one line reads `3 stalled tasks · 2 hosts with trouble`. The task count opens the stall disclosure in normal Live. Wall shows the line as passive text. The pill then carries no stalled-task count and no "more". The first number is every confirmed stalled task, the sum of the `×N` of the cause headings. The second is every host with trouble of its own, counted once, also the one the pill names; a host that only refuses starts is not counted again while a confirmed *Starts refused* stall names that cause. A zero part is left out. A stall read that is not confirmed reads `Stalled tasks not confirmed` in place of the first part. A failure that belongs to no host is in neither number. An amber pill keeps its cause with `×N` and "· N more", with the stalled-task count beside it.

Host problems lead Hosts, followed by occupied slots. A host that refuses starts glows in the danger tone and its line says what fails and what still works, only as observed: its runs continue, else the host still polls; with failing polls it says no run is on it, and it never claims CI or polls work without an observation. A host that refuses starts has the problem whether or not it has another heartbeat problem; limited viewers get the state without the raw refusal text, which can name host-local paths. An update drain takes no new starts. Preparing work held by the drain shows the reason. After a successful start, earlier failed starts stay in history without keeping the band in danger. Host details, slot destinations and release diagnostics remain available from their existing routes.

## Balance

**Target.** The Balance line on Live shows the computed next placement and the reason the preferred agent kind cannot start, current runs by agent kind and account, and visible hosts and accounts that are out with their reason and return or reset time where known. An amber chip appears only for quota projected to run out before reset, unfinished sign-in, or work waiting because every eligible account is out. Known empty and unknown observations are distinct.

The line opens [System › Balancing](system.md#balancing). Wall mode shows the same facts in passive form. Read `balance_summary` with the same visibility as `balance_view` and coalesce change-feed refreshes within two seconds. Use the same computed “now” sentence as Balancing. The owner approved the line on 2026-12-09. See the [decision](../decisions.md#2026-12-09-balance-at-a-glance-on-home-and-live) and the [Live balance scene](../../../packages/ui/book/scenes/pages/live/balance/scene.json).

## Behaviour

* **Updates in place.** Values update in place with fixed-width figures (OR-6). A running slot's dot pulses, and its elapsed time ticks every second.
* **Colour.** Nothing moves except what changed (OR-23). Colour carries meaning only: the running tone for work, the success tone for done, the danger tone only for trouble (OR-56), and attention for "waiting for you".
* **When something breaks.**
  * The status pill turns to the danger tone with the cause in words.
  * The host band glows in the danger tone, and a line under its head says what fails, since when, and what still works.
  * The failing slot names the error and the next retry.
  * Ticks in the danger tone appear on that host's strip, and the failed-starts figure rises.
  * Repeats aggregate into one problem with `×N` (OR-58).
  * A red host band and the status pill open System (`/system`), whose problem row names the cause and the fix and opens the host (J5). A healthy band opens its host; a failing slot opens its host.
* **Recovery.** When the cause clears, the danger tone fades within one update. Live and Wall keep one in-flight `work_stalls_view` read per scoped request in the tab. Changes and deadline refreshes that arrive during that read request one follow-up when it settles. The follow-up uses the same scope and visibility rules with no throttle interval. Recovery answers still use the individual answer operation, which checks current eligibility and authority.

## States

* **Loading:** band and tile skeletons; the status pill says "Connecting…".
* **Stale or offline:** the last known picture stays, dimmed, with "Last update 2m ago" in the status bar; nothing pulses ([offline marker](../controls/offline-marker.md)).
* **No hosts:** one tile that explains how to register a host, linking to System › Hosts.
* **Phone (390 px):**
  * Intake, figures with visible histories, then stacked charts.
  * The right column follows In work. Nested work remains readable without sideways scroll.

## Inventory

| Inventory item | Shown by |
|---|---|
| Load and capacity by host and account | Host bands: gauges, worker slots, busy of all |
| Everything that executes work, per host, with time and resources | Slot tiles and the two-hour activity timeline |
| Spend today and this month | Spend figure tile: the billed figure, with the estimated subscription value identified in the description |
| Delivery stages in flight | Delivery list in the side column |
| Route health | "Where agents can work" list in the side column; a host with a route that is not healthy is not shown as good |
| CI jobs and runners | CI runners list in the side column |
| Problems that need a look | Status pill, host danger tone, failing slot, failed-starts figure |
| Balance now, take out and put back, preferences, unused quota (target) | Balance block |

## Data

| Part | Read |
|---|---|
| Hourly charts | `analytics_live_indices`: the last seven days of complete hourly fleet observations under the viewer’s access |
| Host bands | `hosts_list`: `slotLimit`, `running`, `runningByHarness`, `queued`, `problems`, `pollError`, `lastSeenAt` |
| Host readings | `hosts_list` `load`: CPU (`100 * load1 / cpus`), memory (`memFree` of `memTotal`) and free disk (`diskFree`), while the host polls and the reading is under 2 minutes old. Live reads hourly history via `live_host_history`, which also judges swap (`swapPressure`). Retained system resource measurements require full access. Limited viewers keep the current host readings and their scoped launch counts. Missing CPU, RAM and disk samples stay missing. Disk free bytes remain readable when the matching volume capacity is unavailable. |
| Slot tiles | `hosts_list` `runs` in slot order: tile *i* shows `runs[i]` (title and harness from `executions_runners`; code, project, `executions` and `startedAt` from `live_tasks`); a band covers `max(slotLimit, running)` slots |
| Intake | `hosts_list` dispatch policy and capacity, plus scoped execution starts from `live_host_history`; the problem `refuses_starts` marks a host that every waiting start lists among its host refusals; only host faults count as refusals (low disk, offline, a missing tool or capability), never a browser grant that one project lacks (its waiting task names it), a full host, a reached limit, CPU load or memory reserved for its own runs, spent quota or budget, a share, a pause or an update drain, so a full host reads `Full`; dispatch records each waiting start's refusals per host, also when the wait's summary alone names every refusal; while any waiting start is gated before placement, no host is marked |
| In work | `live_tasks` returns open tasks and recent completions from one scoped database snapshot: `executions` (agent turns), `lastStartedAt` (latest attempt), `startedAt` (first attempt), `state` and `stateAt`, `agent` else `lastAgent`; outliers against the same rows (`peerFence`) |
| Failures | `failure` on `executions_list` rows and `bot_runs` records: `text` in plain words, `code` under Details, `cause` to group by |
| Strips | `executions_runners` (the newest runs, per host, with time strips). For Focus, match each execution's recorded `projectId`; null matches No project (`-`). Apply ignored-project exclusions even with All projects, per [OR-34](../controls/focus-control.md#rules-kept-here). Grouped tool calls have no single project. Physical host CPU, RAM and disk are global. |
| Figures | `execution_totals` (via `executions_runners`: runs, tokens and both spend figures today and this month), `live_tasks` (tasks done today and their lead time) |
| Projects now | `live_tasks` project groups and completed tasks from the same snapshot |
| Stalled tasks | `work_stalls_view`: confirmed count from the scoped list of tasks not finished, with the typed `cause` to group by, the server's `reason`, onset and typed recovery choices for current addressed decisions |
| Delivery | `delivery_status`: `stage`, `since` (time in the stage), `opened` |
| Where agents can work | `route_health_list` (stored state, cause, last and next test, note, what proved it); account names from `account_list`, read only while a route has its own line |
| CI | `executions_ci` |
| Events | the runs of `executions_runners` (started, finished, failed), grouped by task, else session, and state; named by `taskTitle`, else `sessionTitle` |
| Live updates | `changes_since` and timers: `hosts_list` every 5 s, `executions_runners` every 15 s |

## Open

* **Failing slot retry:** no read names when a failed start retries, so the failing tile shows the cause without a countdown.
* **Delivery attempts:** `delivery_status` has no rerun or queue-removal count per pull request (`delivery_history` has `queueRuns` and `queueRemovals`), so a Delivery row shows no `×N` yet.
* **Canvas:** the work facts and the side-column rows are a group of their own on [screens/live.bl](../board/screens/live.bl) (owner pick B, 25 Nov); the 1440 and 390 frames above it still show the earlier side column.

Settled on 25 Nov ([FLT-47](https://youtrack.ufobe.com/issue/FLT-47)): CPU load and slot identity come from `hosts_list`, and wall mode uses a viewer grant ([people access, Wall viewer](../../designs/fleet-people-access.md#wall-viewer)). Slot identity is the start order, not a stored slot number: executors run a host's work as one pool with a count limit and number no slots, so a stored number would be a second fact that could disagree with the pool.

## Blocks

* [Person preferences](../patterns/app-shell.md#person-preferences): durable choices on normal Live.
* [Status bar](../controls/status-pill.md#status-bar) with the [status pill](../controls/status-pill.md): the top line.
* [Navigation rail](../controls/nav-rail.md#board) and [shell header](../patterns/app-shell.md#board): the frame outside wall mode.
* [Figure tile](../controls/figure-tile.md): the six figures with sparklines.
* [Host band](../controls/host-band.md): one band per host.
* [Gauge](../controls/fill-bar.md#gauge): CPU, memory and disk in a band head.
* [Worker slot](../controls/worker-slot.md): one tile per slot in a band.
* Host activity timeline: two hours of work and jobs, with current slots and details on demand.
* [Live row](../controls/live-row.md): projects, tasks in work, delivery, routes, CI runners and events in the side column.
* [Work facts](../controls/work-facts.md): attempts, latest attempt, time in work and in state, agent, in slots and work rows.
* [State dot and word](../controls/state-badge.md#dot-and-word): states in slots and rows.

## Design board

The rendered states are on the [design board](../README.md#design-board), canvas [screens/live.bl](../board/screens/live.bl): normal and "something breaks" in wall mode at 1920 px, then Live inside the app shell at 1440 px. Every part is an instance of a block on [blocks.bl](../board/blocks.bl) (see Blocks above). Totals were taken from the live Runners screen on 24 Nov; slot contents are illustrative. An approved state is rebuilt from `packages/ui` and the book (OR-13).

## Hourly charts

**Plot target.** Charts of the same role and period use equal plot widths and aligned plot edges within a group, independent of the length of values, badges or legends. Comparable series share a scale by unit and domain. Keep 24 or 168 fixed complete UTC hourly buckets, the same cursor position for the same hour, and stable geometry during live updates (OR-6, OR-23). Key series and their legend entries by stable series identity so reordering or missing data preserves the mapping.

**Data states.** Draw missing intervals with a 45° diagonal hatch, with .375rem pitch measured perpendicular to the lines and 1 CSS px strokes in the rendered chart, independent of SVG scaling. Keep semantic status hatching distinct. Use a quiet baseline for a measured zero and a dash for an unavailable series, with accessible names for the states. Tighten gaps before giving up temporal detail (OR-66).

**Verification.** On matched data, measure plot width and edge alignment, bucket and cursor placement, hatch angle, pitch and stroke, and time alignment of rows. Check mobile and desktop, zoom, both themes, long values and titles, badges, and empty, partial and realtime states. Include zeros and unavailable values. Follow the [selected-design handoff](../README.md#reproduce-a-selected-design).

Not built: the complete plot alignment, hatch and reflow target above.

Flow, Lead Time and Cost & Waste share one cursor and axis. Normal Live starts at 24 h and can switch to 7 d while keeping an hour that is still visible. Hover previews, leaving restores the kept hour, and click or touch keeps an hour. Arrow keys move by an hour, Page Up and Page Down by a day, Home to the first visible hour, and End, Escape or Latest to the latest complete hour. Back and reload restore the window, kept hour, Human wait and Releases only settings, scroll and focus when available.

- Flow keeps its share line, open-task stack, quiet wait tones and danger marks for hours without movement.
- Lead Time stacks Queued, Agent work, Human wait and Delivery for the task at p50, with a thin total p90 line. The headline shows total p50 and the selected hour’s milestone counts. When duration coverage differs, it also shows how many tasks contributed to p50. Delivery shows a dash when unavailable for the median task. The Human wait row switches to Cycle Time, removing each task's human wait before calculating percentiles. Releases only appears beside Human wait when the visible window has on-site tasks and applies to Lead or Cycle Time and first-pass rate. First-pass rate uses tasks with a known classification. Hours without duration samples have gaps.
- Cost & Waste stacks the hourly subscription list value, not billed, by delivery attribution and names what was billed by key as its own figure. Positive known spend with confirmed zero releases shows an amber marker and its side row. Unknown coverage names its reason. When only a lower bound is known, show the confirmed count with ≥. Unused quota stays in Balance.
- Lead Time uses a logarithmic scale with ticks at 15m, 1h, 4h and 1d. It caps the plot at 1d. Cost & Waste caps its axis at p95. Both mark clipped values. Side lists show true values and stack below their plots in a narrow column.

Wall mode hides the app chrome, includes Human wait and keeps the charts static at the latest complete hour of a 24 h window. If the common read fails or is offline, keep any last confirmed hours and show their status. Retry on normal Live refreshes the common read.

[Metric definitions](../../designs/fleet-analytics.md#live-work-indices).

The [hourly charts scene](../../../packages/ui/book/scenes/pages/live/indices/scene.json) exercises compact composition and passive wall charts with retained synthetic hourly data.
