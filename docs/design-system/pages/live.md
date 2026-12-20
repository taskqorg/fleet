# Live (screen 2)

**Status.** Built (`app/src/views/live.tsx`, FLT-50). [Hosts](hosts.md), [Runners](runners.md) and [Delivery](delivery.md) keep their detail; Live is the glance over them.

**App route:** `/live`. A wall mode, `/live?wall`, hides the navigation and the shell header for a TV.

**Purpose.** Answers "what runs where right now, and what is broken?" ([principles](../owner-rules.md#principles-card) 1). It is the technical picture of the whole fleet: hosts, worker slots, projects, delivery and CI. It is built to watch from across a room: it moves while work runs, and when something breaks that is the loudest thing on the screen.

## Layout

A full-width page right of the navigation ([OR-24](../owner-rules.md)); in wall mode the page fills the screen. From top to bottom:

1. **Status bar.**
   * The product mark and the fleet status pill. The first problem appears in the danger tone with a count when there are more ([OR-56](../owner-rules.md)). On normal Live, hide the healthy pill when the latest or inspected Flow is 5% or less.
   * The pill is green "All systems working" only after a confirmed read of zero stalled tasks; with stalled tasks and no host problem it is amber "N tasks stalled" and opens the stalled list (In work); an unread or failed stall read never shows green (a failed or offline one is amber "not confirmed").
   * When stalls are present beside a host problem, the count of stalled tasks in focus.
   * The focus (OR-34) and the clock.
2. **Hourly charts.** [Flow, Lead Time and Cost & Waste](#hourly-charts) lead the left column. Flow includes task-bound agent work over the latest three hours, using the same observation as the flow-idle digest. Lead Time shows how many tasks closed in the selected hour, independent of the milestone breakdown and the Releases only filter.
3. **Figures.** Six tiles, each with a sparkline of the same figure's recent trend:
   * Agents working (busy slots of all slots)
   * Agent runs today (plus host jobs and tool calls)
   * Tasks done today (with the lead-time median)
   * Tokens today (with the month)
   * Spend today (list price, with the month)
   * Failed starts in the last 6 hours (with the cause)

   Figures follow [formats](../formats.md) and OR-59: rounded value in the tile, qualifiers in the tooltip. One rule (T-FLT-1039): a confirmed zero shows 0; an unavailable figure shows a dash and a short reason in place of its sub-line ("Loading run data…", "Run data could not be read. Retrying.", "No price for N uses", "No token counts reported yet"), never 0 or "?"; an incomplete count shows "at least N" (spend with unpriced uses is "at least $X"); a value kept after a failed refresh, or restored from the stored copy before a fresh read, is shown stale. The hourly charts never vanish: after a failure, or more than 10 s of loading, the card says what happened with Retry. `tests/ui/live-parity.check.ts` compares the figures with the operations and the database (1% tolerance; a lower bound must be at least half its source; without the database source it reports INCOMPLETE, never PASS).
4. **Hosts** (main column), one band per host, in this order: hosts with a problem, then by busy slots. Each band:
   * Head: state dot, name, platform and free disk.
   * Gauges for CPU, memory and disk.
   * The day's runs and active time.
   * One tile per worker slot:
     * A busy slot shows the task title, code, project colour on the left edge and this run's elapsed time, then the [work facts](../controls/work-facts.md): the task's attempts (`×N`), the agent mark and its time in work, last ([OR-64](../owner-rules.md)).
     * A free slot is a dashed "idle" tile; past three free slots, one tile counts them (`23 idle`).
     * A host whose update waits for running work takes no new start (the `updating` host problem): its free slots are one failing tile (`10 slots take no new start`) with the reason, never "idle", and a start handed to it earlier shows `Waits for the update`.
     * A failing slot is outlined in the danger tone and says what fails, how many times (`×N`), how long ago the latest failed start was, and when it retries.
     * A failed start is a current problem only until the host starts a run that does not fail: after that it stays in the strip and the Failed starts figure, and the band is no longer red. Failed starts count runs on hosts only, never tool calls; tool calls are no Live problem either (a refused key shows on System).
   * A 24-hour strip of runs, one tick per run window, with failures in the danger tone; marks at −24 h, −18 h, −12 h, −6 h and now.
5. **Side column.**
   * Projects now: running, queued and done counts per project, with a sparkline.
   * In work: open tasks (working, then waiting, then queued, longest in work first) with their work facts: agent turns, the agent and the time in work, last; the latest attempt and the time in its state on hover. A task stuck in retries shows here between attempts. A task whose run budget is reached shows "run budget reached (N runs)" on its own work-status line under the title, beside any stall reason ([run budget](../../contracts/task-lifecycle.md#run-budget)). An idle task awaiting its result stays in Tasks and leaves In work unless delivery is in flight.
   * Preparing stalls appear between Balancing and the hourly charts on Live and Wall. Each row shows its reason and age. Other stalled tasks lead In work in onset order. Each shows its reason and elapsed stall time. Normal Live opens the task and restores focus and scroll on return. If the task leaves the preview, focus the In work link when available and preserve scroll as far as the link stays visible. An operator's new interaction cancels pending restoration. Wall mode keeps the facts visible and passive. The [book scene](../../../packages/ui/book/scenes/pages/live/stalled-work/scene.json) covers both variants and the clear state. Normal Live uses the same [task recovery pattern](../patterns/stall-recovery.md) as Home for decisions actionable by the addressed owner. The [bulk recovery scene](../../../packages/ui/book/scenes/pages/live/bulk-recovery/scene.json) shows mixed outcomes and a passive stall.
   * Delivery: pull requests moving through checks, merge, release and install, each with its time since opened (time in the stage on hover) and its stage chip.
   * Routes ([route health](../../designs/fleet-route-health.md)): one line per route that is not healthy, `host · kind · account · project`, then `state · last cause · next check 4m` (down in danger, suspect and recovering in attention, recovering with its share), and one count line "N routes healthy". Shown once Fleet has observed a route; a failed read says so with Retry.
   * CI runners: jobs running and minutes today; self-hosted runner state.
   * Just now: the newest work entries of [History](history.md) in the focus (`history_view` section work, 5 rows; a host's upkeep jobs, settings and Lab stay on their own pages), each with its state, what happened, the actor and the age; repeats come folded with `×N` (OR-58). The heading opens History.
   * Each side list shows its latest five; its heading, with the count, opens the full list (Projects, Tasks, Delivery), and in wall mode it is plain text (OR-30, OR-65).

Every element opens its detail in the app: a host in System, a slot or event in its session, a pull request in its project's delivery facet, a project in Projects. In wall mode nothing opens; the screen only shows.

## Balance

**Target.** The shared line on Live and [Home](home.md#layout) shows the computed next placement and the reason the preferred agent kind cannot start, current runs by agent kind and account, and visible hosts and accounts that are out with their reason and return or reset time where known. An amber chip appears only for quota projected to run out before reset, unfinished sign-in, or work waiting because every eligible account is out. Known empty and unknown observations are distinct.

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
  * The hourly charts, then figures in two columns and one host band per screen width with slots stacked.
  * The side column moves below the hosts.

## Inventory

| Inventory item | Shown by |
|---|---|
| Load and capacity by host and account | Host bands: gauges, worker slots, busy of all |
| Everything that executes work, per host, with time and resources | Slot tiles and the 24-hour run strip |
| Spend today and this month | Spend figure tile |
| Delivery stages in flight | Delivery list in the side column |
| Route health | Routes list in the side column |
| CI jobs and runners | CI runners list in the side column |
| Problems that need a look | Status pill, host danger tone, failing slot, failed-starts figure |
| Balance now, take out and put back, preferences, unused quota (target) | Balance block |

## Data

| Part | Read |
|---|---|
| Hourly charts | `analytics_live_indices`: the last seven days of complete hourly fleet observations under the viewer’s access |
| Host bands | `hosts_list`: `slotLimit`, `running`, `runningByHarness`, `queued`, `problems`, `pollError`, `lastSeenAt` |
| Gauges | `hosts_list` `load`: CPU (`100 * load1 / cpus`), memory (`memFree` of `memTotal`) and free disk (`diskFree`), while the host polls and the reading is under 2 minutes old |
| Slot tiles | `hosts_list` `runs` in slot order: tile *i* shows `runs[i]` (title and harness from `executions_runners`; code, project, `executions` and `startedAt` from `task_page`); a band covers `max(slotLimit, running)` slots |
| In work | `task_page` open tasks: `executions` (agent turns), `lastStartedAt` (latest attempt), `startedAt` (first attempt), `state` and `stateAt`, `agent` else `lastAgent`; outliers against the same rows (`peerFence`) |
| Failures | `failure` on `executions_list` rows and `bot_runs` records: `text` in plain words, `code` under Details, `cause` to group by |
| Strips | `executions_runners` (the newest runs, per host, with time strips) |
| Figures | `execution_totals` (via `executions_runners`: runs, tokens and list-price spend today and this month), `task_page` (tasks done today and their lead time) |
| Projects now | `task_page` grouped by project with state counts; done today from the completed tasks |
| Stalled tasks | `work_stalls_view`: confirmed count from the scoped list, reason, onset and typed recovery choices for current addressed decisions |
| Delivery | `delivery_status`: `stage`, `since` (time in the stage), `opened` |
| Routes | `route_health_list` (stored state, last cause, next check); account names from `account_list`, read only while a route is not healthy |
| CI | `executions_ci` |
| Events | the runs of `executions_runners` (started, finished, failed), grouped by task, else session, and state; named by `taskTitle`, else `sessionTitle` |
| Live updates | `changes_since` and timers: `hosts_list` every 5 s, `executions_runners` every 15 s |

## Open

* **Failing slot retry:** no read names when a failed start retries, so the failing tile shows the cause without a countdown.
* **Disk gauge fill:** hosts report free disk only; a fill needs the disk's size in the heartbeat (a host-protocol change).
* **Delivery attempts:** `delivery_status` has no rerun or queue-removal count per pull request (`delivery_history` has `queueRuns` and `queueRemovals`), so a Delivery row shows no `×N` yet.
* **Canvas:** the work facts and the side-column rows are a group of their own on [screens/live.bl](../board/screens/live.bl) (owner pick B, 25 Nov); the 1440 and 390 frames above it still show the earlier side column.

Settled on 25 Nov ([FLT-47](https://youtrack.ufobe.com/issue/FLT-47)): CPU load and slot identity come from `hosts_list`, and wall mode uses a viewer grant ([people access, Wall viewer](../../designs/fleet-people-access.md#wall-viewer)). Slot identity is the start order, not a stored slot number: executors run a host's work as one pool with a count limit and number no slots, so a stored number would be a second fact that could disagree with the pool.

## Blocks

* [Status bar](../controls/status-pill.md#status-bar) with the [status pill](../controls/status-pill.md): the top line.
* [Navigation rail](../controls/nav-rail.md#board) and [shell header](../patterns/app-shell.md#board): the frame outside wall mode.
* [Figure tile](../controls/figure-tile.md): the six figures with sparklines.
* [Host band](../controls/host-band.md): one band per host.
* [Gauge](../controls/fill-bar.md#gauge): CPU, memory and disk in a band head.
* [Worker slot](../controls/worker-slot.md): one tile per slot in a band.
* [Run strip](../controls/time-strip.md#run-strip): the 24-hour strip of a band.
* [Live row](../controls/live-row.md): projects, tasks in work, delivery, routes, CI runners and events in the side column.
* [Work facts](../controls/work-facts.md): attempts, latest attempt, time in work and in state, agent, in slots and work rows.
* [State dot and word](../controls/state-badge.md#dot-and-word): states in slots and rows.

## Design board

The rendered states are on the [design board](../README.md#design-board), canvas [screens/live.bl](../board/screens/live.bl): normal and "something breaks" in wall mode at 1920 px, then Live inside the app shell at 1440 px. Every part is an instance of a block on [blocks.bl](../board/blocks.bl) (see Blocks above). Totals were taken from the live Runners screen on 24 Nov; slot contents are illustrative. An approved state is rebuilt from `packages/ui` and the book (OR-13).

## Hourly charts

Flow, Lead Time and Cost & Waste share one cursor and axis. Normal Live starts at 24 h and can switch to 7 d while keeping an hour that is still visible. Hover previews, leaving restores the kept hour, and click or touch keeps an hour. Arrow keys move by an hour, Page Up and Page Down by a day, Home to the first visible hour, and End, Escape or Latest to the latest complete hour. Back and reload restore the window, kept hour, Human wait and Releases only settings, scroll and focus when available.

- Flow keeps its share line, open-task stack, quiet wait tones and danger marks for hours without movement.
- Lead Time stacks Queued, Agent work, Human wait and Delivery for the task at p50, with a thin total p90 line. The headline shows total p50 and the selected hour’s milestone counts. When duration coverage differs, it also shows how many tasks contributed to p50. Delivery shows a dash when unavailable for the median task. The Human wait row switches to Cycle Time, removing each task's human wait before calculating percentiles. Releases only appears beside Human wait when the visible window has on-site tasks and applies to Lead or Cycle Time and first-pass rate. First-pass rate uses tasks with a known classification. Hours without duration samples have gaps.
- Cost & Waste stacks hourly spend by delivery attribution. Positive known spend with confirmed zero releases shows an amber marker and its side row. Unknown coverage names its reason. When only a lower bound is known, show the confirmed count with ≥. Unused quota stays in Balance.
- Lead Time uses a logarithmic scale with ticks at 15m, 1h, 4h and 1d. It caps the plot at 1d. Cost & Waste caps its axis at p95. Both mark clipped values. Side lists show true values and stack below their plots in a narrow column.

Wall mode hides the app chrome, includes Human wait and keeps the charts static at the latest complete hour of a 24 h window. If the common read fails or is offline, keep any last confirmed hours and show their status. Retry on normal Live refreshes the common read.

[Metric definitions](../../designs/fleet-analytics.md#live-work-indices).

The [hourly charts scene](../../../packages/ui/book/scenes/pages/live/indices/scene.json) exercises the normal and wall chart variants with the Option A replay.
