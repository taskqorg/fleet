# Live row

**Code.** `LiveRow` in `packages/ui` (`src/controls/live-row.tsx`), a list item; the caller gives the `<ul>`. Demo: [book](../book/index.html#live-row). Board: [blocks.bl](../board/blocks.bl), master `Live row`.

**Purpose.** One compact row of the side column on [Live](../pages/live.md): a project now, a task in work, a pull request in delivery, a CI runner, a route's health, or a recent event.

**Anatomy.** A row on `surface` with a `line-soft` separator, height `size-row`, state first ([OR-22](data-list.md#rules-kept-here)). One variant per kind:

| Kind | Left | Right |
|---|---|---|
| Project | Project name and a separate disclosure of completed tasks | Running, Open, Queue, Done today and 24 h history under shared headings. Restore labels when the row needs to wrap. |
| Task | the shared [state dot](state-badge.md#dot-and-word) of the task's state (OR-55), or of what it waits for ([Live](../pages/live.md#layout)), task [entity code](entity-card.md) and title | [work facts](work-facts.md): `×N`, agent, time in work last; latest attempt and time in state on hover |
| Delivery | disclosure, state dot, pull request [entity code](entity-card.md) and title | visible stage and its age |
| Runner | state dot, runner name | jobs running and minutes today, in mono |
| Route | dot in the route state's tone (danger down, attention suspect or recovering, success healthy), `host · kind · account · project` | state, last cause and next check, in mono; it opens nothing |
| Event | the shared [state dot](state-badge.md#dot-and-word) of the event's state (OR-55; the word for screen readers only), the event in words: the task's code and title, else the conversation's title | [work facts](work-facts.md): `×N` repeats and who acted, then the age in mono, last ([OR-2](number.md#rules-kept-here), [OR-64](work-facts.md#rules-kept-here)) |

### Work and event rows

The target for In work and Just now shares `LiveRow`, [`StateDot`](state-badge.md#dot-and-word), [`WorkFacts`](work-facts.md) and [`AgeChip`](number.md#rules-kept-here). Place state first (OR-22), followed by the quiet entity code when available and the subject title. Keep attempts or repeats and the harness mark before the trailing tabular time. Align the trailing time to the right across rows (OR-64). In History and Just now, reserve at least four tabular characters for the age. The task time is elapsed work or waiting time, while the event time is age since the event. Keep their distinct accessible names and the state, count and harness labels.

Use the same left edge as the title for detail and action beneath it. Who acted is a work fact and stays on one line; a long title wraps beside it. Create the second line only when it has content. Keep the action or event verb out of the title. A failed event reads `Failed` and, when its stored code is known, the reason in a few words (`Failed · query refused: unknown column`, `Failed · nothing delivered`); an unknown code reads only `Failed`. A failed call of an external agent also names the Fleet code it asked for, when the reader may see what that code names (`Failed · P-5742 · not found`); History adds the same words to its sentence. A held, paused or cancelled task keeps the reason given then: History writes it after the state and wraps the row to show all of it; Just now shows only `Held`, `Paused` or `Cancelled`. Wrap long titles within their own space so facts stay aligned. When the row as a whole reflows at narrow widths, keep the order and time alignment within its facts line (OR-66).

Not built: consistent title, detail and fact alignment in both Live lists.

A task row may move `×N` beside its code (`repeats`) and put one link of its own on the first line, outside the row's button (`action`), over space its facts keep free; [Live's Waiting rows](../pages/live.md#waiting-rows) use both.

A failed event shows one [status marker](status-states.md#status-line) in place of the state dot, and a failed delivery row one marker in place of its dot and stage chip; the marker carries the stage name. A stall reason uses the same marker on the first line of the reason.

### Cause heading

A task row's variant for grouped stalls: the existing list subheading (`live-h`) in the cause's tone, not a new component. It holds the cause once in words, `×N` when more than one task shares it (OR-58) and the newest age, with the server's main reason beside it as passive text and the per-host refusals of a start in a disclosure (passive text in wall mode); the task rows follow with attempts and age only. [Live](../pages/live.md#task-and-host-diagnostics) uses it.

**States.** *Normal*; *trouble* (the dot and the right-hand fact in `danger-fg`, [OR-56](../owner-rules.md)); *stale* (dimmed with the [offline marker](offline-marker.md)).

**Behaviour.**
* The whole row opens its item ([OR-26](../patterns/app-shell.md#rules-kept-here)): a project in Projects, a runner in System, an event in its session. A Delivery row opens inline, with a link to its project's delivery facet and any recorded forge link. In wall mode nothing opens.
* Delivery shows five rows, with failures first and oldest stage first within each group. Recent events show their latest five. The other Live lists follow the [page specification](../pages/live.md#layout). A list heading with a destination and count opens its full list ([OR-30](../patterns/infinite-list.md#rules-kept-here), [OR-65](../patterns/infinite-list.md#rules-kept-here)); in wall mode the heading is plain text. A new event enters at the top without moving a row being hovered ([OR-6](../owner-rules.md)).
* Repeats aggregate ([OR-58](../owner-rules.md)): runs of one subject (a task, else a conversation) in one state are one event with `×N` and the newest time; failed and started runs also by host.
* With work facts the title keeps at least 60% of the row; facts that do not fit wrap under it ([OR-60](../patterns/app-shell.md#rules-kept-here)). A task’s worktree status follows the [detail placement](#work-and-event-rows).

**Board.** The task row and work facts are drawn in [screens/live.bl](../board/screens/live.bl), frame `Work facts · Live rows`; the master `Live row` in blocks.bl keeps its four earlier kinds.

**Accessibility.** Rows are list items named by their full text; a sparkline is `role="img"` named by its range.

**Do.** Keep a single line for a short title and its facts when the row carries no detail or action. **Don't.** Add row buttons ([OR-37](../patterns/list-view.md#rules-kept-here)).

**Used in.** [Live](../pages/live.md) side column.

The Just now row discloses the same event card as History. On Live the card uses **Filter in History** and **History ±5m**, and the related object link remains in the card. The row keeps its viewport position through incoming entries while the card is open, even in a short list, and remains available until closed if it leaves the recent window.
