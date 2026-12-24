# Spend (architect)

**Target home.** [System](system.md) › Spend (`/system/spend`), the one screen where cost is the question ([OR-54](../owner-rules.md)). `/spend` redirects.

**App routes:** `/spend` in the operator app (`app/src/views/spend.tsx`). Every page renders [app-shell](../patterns/app-shell.md) with the [nav rail](../controls/nav-rail.md). Requirements: [spend view](../../designs/fleet-analytics.md#spend-view).

**Purpose.** Answer "where did the agents' money go, and what did it buy" for the owner; agents read the same figures through `spend_summary`.

**Layout.** Use the [application shell](../patterns/app-shell.md) and the existing System catalogue. The Spend work area fills the space beside the rail and scrolls as one page. Open it from the System catalogue and restore the originating row on return.

* **Period and headline.** Show Today (UTC), 7d, 30d, 90d, and Since restart. Default to 30d. Resolve each calendar preset against the current UTC day on every summary read. Show the selected interval in UTC and two figures, never added: billed through provider keys, and subscription value at list price, not billed. Every amount on the page shows the same pair; bars and the daily chart draw the subscription value. Compare with the immediately preceding interval of equal elapsed length. Show the previous interval in UTC and the task spend split with the **State now** label. Below the split show estimated spend on cancelled and failed runs and describe the outcome source. Keep the previous result labelled with its own period and grouping while the next read is pending.
* **Now.** Show the last-hour estimate per hour, the selected period's average per hour, and the count and known spend of runs in progress. Last hour and in-progress usage are current snapshots in the same project scope.
* **Top items.** Show up to ten tasks or conversations by known list-price USD. Each row links to its item and gives its state, agent-run count, amount and bar relative to the largest amount. Below the rows show the UTC review attribution cut-over. At desktop size the headline, Now and the first six to eight items fit in the first view.
* **Over time.** Show daily UTC spend bars above the table and in each date row beside estimated spend, delivered tasks and estimated cost per delivered task. Below each date row show the same three task spend outcomes. Show zero when no task was delivered on a covered day. Mark the coordinator restart and show the restart day's subtotal within the selected period. Show Paused days as unavailable when there is no recorded fleet-wide pause history.
* **Breakdown.** Keep one header row with sortable group, estimated spend and runs columns at every width. Bars show the share of known list-price USD for the selected period and scope when the share is valid. Explain excluded pricing gaps. Keep the group control and no horizontal scrolling.
* **What it bought.** Show the completed-task count and keep the existing observational configuration comparison.

* **Agent configurations.** Owner decision, 2026-12-09, T-FLT-773. Add one observational table in **What it bought** for a chosen project within the page's selected UTC period. The [comparison scene](../../../packages/ui/book/scenes/pages/spend/configuration-comparison/) covers the table and its adjacent controls. The table shows profile, revision, model, sample size (completed tasks), cost and runs per task, recovery/retry share, and average model and calendar time per task. Optional Harness and Host splits may be combined. Label the figures observational and link to Lab for controlled comparisons. Load the comparison only while its disclosure is open. Show data or an error for the selected project, including a validation error for No project. The display threshold is 10 completed tasks. Show the threshold note only when a displayed row falls below it. Weaken the emphasis on smaller samples while preserving contrast, label them **Too few tasks**, and keep a stable configuration order with no ranks. Explain how the result and attempt records were counted in a disclosure.

Monetary figures keep their currency and basis. Show a dash with an accessible reason for unavailable figures.

## Quota headline

Target for T-FLT-843, absorbed into T-FLT-928. The [selected scene](../../../packages/ui/book/scenes/pages/spend/quota-headline/) shows the quota headline. The headline shows current quota used for each verified subscription account from Balance, with its reset and quota line when known, alongside delivered tasks for the selected UTC period. The quota snapshot stays current as the period changes. Below the headline show the billed figure and the subscription value, each with its change from the previous comparable period.

Coverage shows unpriced runs and tokens by model, and the shares of known spend with unknown bot and category attribution. A figure that leaves usage out reads "at least". Gemini and Antigravity usage has a list-price amount like every other model (owner decision, 2026-12-24).
