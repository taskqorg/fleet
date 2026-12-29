# Fleet entry and former Home actions

[Live](live.md) is the dashboard and the first of the sections in the navigation. The first screen shows fleet status, load, work and hosts. The shell provides Talk and the focus control. Questions is a primary tab on phones.

## Legacy links

| Incoming address | Destination |
|---|---|
| `/`, `/index`, `/home`, `/overview`, including trailing slash | `/live` |
| `/home/<code-or-id>`, `/overview/<code-or-id>` | `/conversations/<same-code-or-id>` |
| `/home?question=<id>`, `/overview?question=<id>` | `/questions/<same-id>` |
| `/home?all`, `/overview?all` | `/questions?scope=outside` |

A conversation path takes precedence over query flags. On the old list entry, `question` takes precedence over `all`. The browser replaces the address, keeps the fragment and carries other query parameters to the destination. The root server redirect keeps the query. Explicit deep links keep their normal access checks. The logo and the unknown-page recovery action open Live. A bot's home conversation remains accessible in Library › Bots.

Current and historical installed-app manifest IDs stay stable. Both entry manifests start at `/live`. The shell worker precaches `/live` and uses the cached shell offline when available.

## Layout

| Former Home surface | Where to act |
|---|---|
| Waiting for you and standalone answers | Questions. The same decision card handles answers, rework and evidence. An open decision linked to a Problem lights the Live header indicator when no critical paused-owner problem needs it, including outside focus. The indicator opens the Problem or the decision if the Problem is absent from the current list. Ignored projects stay excluded. |
| Only you | Questions › Only you, scoped by the existing owner-action authority. |
| Outside focus | Focus indicator → Questions outside focus. The Questions rail badge counts in focus. Both use the ordinary people inbox. A separate outside-focus view in Problems leaves the saved focus alone. |
| Pulse and Balance | Live shows workload, placement and outages. Conversations shows sessions by status, History shows executions, and Tasks shows work items. Counts describe those distinct records. |
| Failed conversations | Conversations › Failed. Open a conversation for its execution and diagnostic results. |
| Failed tasks | Tasks › Untriaged failures. The task detail shows reason, partial work and the actions allowed for its current state. |
| Paused problem owner | Problems detail, with separately authorized Retry and Resume. Critical paused-owner problems without an existing task-stall or question cue open Problems through a fixed-size icon in the Live shell header. |
| Talk to anyone | The shell opens Talk in Conversations. The composer accepts text before recipient selection. Send uses a current PM conversation or an available PM preset, or wakes or queues the selected bot. Failure keeps the text. |
| Asleep | Library › Bots, where available bots can be woken. |
| Daily summary › Degraded | Live and System › Hosts / Accounts show availability and reasons. |
| Daily summary › Delivered | Results and Delivery. Open a linked task from the result for its delivery and proof facts. |
| Daily summary › Lost or stopped | Tasks › Lost or stopped preserves owner-visible reasons and links to the affected or continuation task. Open the conversation or continue from the task when permitted. An unconfirmed running outcome keeps its separate task warning. |
| Since the prior visit | Tasks and Results can filter by the previous entry time. Tasks uses recorded state changes. Results uses artifact creation time. |

## Data

Live task status uses the existing people-question predicate for “Waiting for you.” Questions owns the inbox and answer controls.

A current, interactive Live read records the entry visit in the existing `person_visit` cursor `home`. The browser retains the server's preceding timestamp for this tab. Wall, viewer and offline reads do not record the visit. The coordinator still serves `person_visit` and `home_view` to existing clients. Navigation does not depend on their availability.

## Daily summary

The private [Telegram summary](../../contracts/telegram-cards.md#daily-summary) keeps its existing recipients, time window and delivery rules. Existing clients can still call `daily_summary_view`.

The [former Home scenes](../../../packages/ui/book/scenes/pages/home) are retained as design references.
