# Schedule

**App routes:** `/schedule` in the operator app (`app/src/views/schedule.tsx`). Board: none yet; the agreed sketch is the source until the installed page is compared with it.

**Purpose.** See everything that is set to happen at a time or repeatedly, for all projects or for one: what, when, who set it and how the last run ended. Design: [triggers, Schedule](../../designs/fleet-triggers.md#schedule). Owner decision: [2026-12-29](../decisions.md#2026-12-29-schedule-is-a-section).

**Layout.** [App shell](../patterns/app-shell.md) and one scrolling page, no control column (OR-24: no catalogue), like History.
* **Scope:** one [pick menu](../controls/gap-row.md), All projects or one project, kept in the address (`?project=…`).
* **Groups:** [group headers](../controls/data-list.md) in a fixed order: Needs a look (every late or failed entry, whatever its group), Next (dates on tasks, Problems, connection keys and balancing settings), Repeating, On change, Notifications to you, Outside Fleet. An empty group is not shown, except Outside Fleet.
* **Rows:** the [live row](../controls/live-row.md) in its work layout, with its present properties: the state dot (its tone from the one state vocabulary, OR-55; its word is the schedule's own: On time, Late, Failed, Paused, Unknown), the name, then the short facts, which never wrap: the state in words, the project and the age of the last run last ([OR-64](../owner-rules.md)); below them one sentence that wraps: the next time, who set it, what happens and when. So on a phone the name keeps its place.
* **Outside Fleet:** scheduled GitHub workflows and server timers come from `schedule_outside`, read after the rest is on the page. While it loads the group shows a skeleton; a source that cannot be read is one row that says so; a reader who may not see server timers reads one line why.
* **Internal passes:** one line with their count; they are not listed.

**Data.** `schedule_view` (the rows Fleet holds) and `schedule_outside` (the rows read where they run). Neither is polled by the page.

**Not built yet.** Pause, resume and run now on a row; the Schedule tab of a project; the removal of System › Triggers.
