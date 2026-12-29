# History

**App routes:** `/history` in the operator app (`app/src/views/history.tsx`). Board: [screens/history.bl](../board/screens/history.bl) (option A with the panel and the Lab empty pane, approved by the owner on 2026-11-26).

**Purpose.** See what happened in Fleet, newest first: runs starting and ending, tasks created and moving state, questions asked and answered, experiments, settings and access changes. Narrow it to a section or one object. Design: [history](../../designs/fleet-history.md).

**Layout.** [App shell](../patterns/app-shell.md) and one scrolling page, no control column (OR-24: no catalogue), like Live.
* **Scope:** `All › <section or object>` at the top. The last step has × and removing it widens the scope. The scope is in the address (`?section=lab`, `?taskId=…`, `?sessionId=…`, `?experimentId=…`, `?hostId=…`, `?botId=…`), so a section or an object links to its own history. An object's chip shows its name (`scopeTitle`: a task's code and title, a conversation's title, an experiment's lab group), not its id.
* **Focus:** the header's project focus narrows the list as on Live (`projectIds`, else the ignored projects as `excludeProjectIds`), also with a host chosen. The history of a task, conversation, experiment or bot is whole, whatever the focus.
* **Filters:** kind chips (All, Runs, Outside calls, Tasks, Questions, Lab, Settings, Access, Delivery, Releases, Problems, Conversations), three [pick menus](../controls/gap-row.md) and a Failed toggle, also kept in the address. With All, **Hide Problems** leaves Problems out (`?problems=0`). The pick menus are **Who** (`?actor=`: Fleet, an agent, a bot or a person; a run is found under its bot, one without a bot under its agent), **Host** (`?hostId=`) and **Period** (`?hours=`: the last hour, 24 hours or 7 days).
* **Fold repeats:** a toggle beside Failed, off by default and kept in the address (`?fold=1`). Off, every event is its own row, so a person can see the stream as it happened. On, repeats fold into one row with `×N` ([OR-58](../owner-rules.md)). A task's History tab and a project's History always show every event.
* **Days:** a heading where the day changes: Today, Yesterday, then the date.
* **Rows:** the [live row](../controls/live-row.md) of Live's Just now: state icon, the subject and what happened, then the [work facts](../controls/work-facts.md) (×N for repeats when folded, standing out against the page's rows, and who acted as the [signature](../../contracts/signature.md)), and the age last ([OR-64](../owner-rules.md)). A work question row opens its decision in Questions. A Problem row reads `Problem opened`, `returned` or `closed, <how>`, then its code and text, and opens the Problem. A conversation row opens the conversation. Other rows open their task, experiment, conversation or host. A run with no task, conversation title or experiment reads `<harness> run`. A held, paused or cancelled task reads its state and the reason given then, in full: `T-FLT-1 Title held: waits for the key`, or `no reason given`. A host's update that did not succeed reads the release, the host and the reason: `Update to 1.2 on Mac failed: no space left`. Folded, an experiment's trials are one row per experiment in a page, however their starts and ends alternate: `dam-doc-recognition: 24 trials, 22 finished, 2 failed`. At phone width the age stays last on the first line, and who acted and ×N wrap below it. The list loads older entries on scroll ([OR-65](../owner-rules.md)).

**Elsewhere.**
* [Time](time.md) opens from History and shows how long finished tasks took.
* A task's History tab is this list scoped to the task (`taskId`); a row opens its conversation.
* Live's Just now is its newest 20 entries in the focus (5 on the wall), repeats folded and without the starts of runs, which have their own rows there; the heading opens this page.
* Lab: the History view chip opens `/history?section=lab`. With nothing selected, Lab's detail pane shows the newest 8 entries, repeats folded, under Waiting for you, and the heading opens the same page.
* Phone: History is the third tab of the bottom bar, and Projects moves to More.

**Data.** `history_view`: one read. Its first page rereads on `activity` changes, and older pages load with `before`. Lab's empty pane takes its entries from `lab_view` (`history`), so Lab stays one read.
