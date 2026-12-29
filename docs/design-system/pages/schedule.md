# Schedule

**App routes:** `/schedule` in the operator app (`app/src/views/schedule.tsx`). Board: none yet; the agreed sketch is the source until the installed page is compared with it.

**Purpose.** See everything that is set to happen at a time or repeatedly, for all projects or for one: what, when, who set it and how the last run ended. Design: [triggers, Schedule](../../designs/fleet-triggers.md#schedule). Owner decision: [2026-12-29](../decisions.md#2026-12-29-schedule-is-a-section).

**Layout.** [App shell](../patterns/app-shell.md) and one scrolling page, no control column (OR-24: no catalogue), like History.
* **Scope:** one [pick menu](../controls/gap-row.md), All projects or one project, kept in the address (`?project=…`).
* **Groups:** [group headers](../controls/data-list.md) in a fixed order: Needs a look (every late or failed entry, whatever its group), Next (dates on tasks, Problems, connection keys and balancing settings), Repeating, On change, Notifications to you, Outside Fleet. An empty group is not shown, except Outside Fleet.
* **Rows:** the [live row](../controls/live-row.md) in its work layout, with its present properties: the state dot (its tone from the one state vocabulary, OR-55; its word is the schedule's own: On time, Late, Failed, Paused, Unknown), the name, then the short facts, which never wrap: the state in words and the project; below them one sentence that wraps: the last run in words ("Last run 3 hours ago"; older than two days, its date), the next time, who set it, what happens and when. A row opens what it is about: its Problem, task, conversation or bot; a late entry with an open Problem opens that Problem. A trigger the reader may change opens its acts in the row: Open (the conversation or bot, where its time is changed), Pause or Resume, Run now, and Delete, which asks once more for 6 s ("Keep" where Delete stood, then "Delete for good"). Agents cannot delete. Such a row carries a chevron after its facts. After Pause the Paused group opens, so the row stays in view. Run now says so when nothing was sent. Two groups stand closed at the end: the operating system's own timers (by a list of known names; an unknown name counts as ours) and entries that are switched off. So on a phone the name keeps its place.
* **Outside Fleet:** scheduled GitHub workflows and server timers come from `schedule_outside`, read after the rest is on the page. While it loads the group shows a skeleton; a source that cannot be read is one row that says so; a reader who may not see server timers reads one line why.
* **Internal passes:** one line with their count; they are not listed.

**Data.** `schedule_view` (the rows Fleet holds) and `schedule_outside` (the rows read where they run). Neither is polled by the page.

**Not built yet.** Pause, resume and run now on a row; the Schedule tab of a project; the removal of System › Triggers.
