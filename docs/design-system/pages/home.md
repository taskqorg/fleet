# Home (screen 1)

**Status.** Built ([OR-50](../owner-rules.md), [FLT-48](https://youtrack.ufobe.com/issue/FLT-48)): `app/src/views/home.tsx`. It replaces the [Overview](overview.md). A card opens the session at `/home/<code>` in the one [session view](session.md) ([FLT-49](https://youtrack.ufobe.com/issue/FLT-49)), full width with Home highlighted.

**App route:** `/home`, and `/` opens it. Every page renders [app-shell](../patterns/app-shell.md) with the [nav rail](../controls/nav-rail.md).

**Purpose.** Answers "who works for me, and what do they need from me?" ([principles](../owner-rules.md#principles-card) 2, then 1). Work is done by talking to sessions; Home is where every session starts and where its questions are answered.

## Layout

A full-width page right of the navigation ([OR-24](../owner-rules.md)). The shell header holds only the section title, the focus chip and the search icon ([OR-43](../owner-rules.md)). From top to bottom:

1. **Pulse line.**
   * One pulse line, read left to right: working, queued, done today, the count of every open problem, the problem blockers and the stuck and down pills, then the failed-run blockers; the phases (count and oldest age) open under `Problem phases`. Counts follow OR-29 ([pulse line](../controls/pulse-line.md); board `drafts/anomaly-routing` frames A, C, D).
   * Each blocker is one chip in the danger tone, with its cause and `×N` ([OR-56](../owner-rules.md), [OR-58](../owner-rules.md)); a click opens [Live](live.md) at that host or cause.
   * The line links to `Live ›` or to `Problems ›` when there are open problems. The full link stays visible when the line wraps.
   * The shared [Balance line](live.md#balance) sits directly under the pulse and opens System › Balancing. The line may show agent kinds and account names. The 2026-12-09 owner decision permits this display on Home. Cost belongs on Spend.
2. **Composer.** Picks who to talk to and sends the first message; see **Composer** below.
3. **Session groups.** At a work-area width of 54rem or more, Waiting for you is on the left and failures and activity are on the right when both sides have content. Otherwise use the available width in reading order. Cards appear in this order, each group with its count. Hide empty groups. A session's group is the word of its state (registry `life`, [OR-55](../controls/state-badge.md#dot-and-word)), the same word its view shows:
   1. **Waiting for you:** sessions with an open question to this person, oldest question first.
   2. **Failed conversations:** operator-initiated sessions whose latest run failed with a product failure. Bot/HAL0-owned sessions and raw host/infrastructure failures (`preparation`, `unreported`, `host-not-ready`, `abandoned`, etc.) stay in Conversations and System › Problems; aggregated failures of one product cause (`×N`) also show on the pulse line.
   3. **Working:** sessions whose agent run has started (running, or preparing on its host), or waiting on other work (a task, a worker, a review) and not on this person, most recent activity first. The cards appear under Working, and the opened session reads Working. The pulse line's working count is this group's card count, the same number as the group's header; its link opens Conversations preparing, running or waiting. Hosts' running count differs: it counts runs on every host and project, tool runs included.
   4. **Queued:** preparing sessions whose run has not started yet (`runStartedAt` absent): they wait for a host, for example during an update drain, so they are not counted as working. The pulse line's queued count is this group's card count.
4. **Asleep.** Bots with no active run, as one row of dashed tiles: name, what the bot is for, when it was last used, and a Wake button.
5. **Delivered.** Links to delivered results follow the bot tiles when present.

Failed conversations, Working and Queued preview up to three cards each, and longer groups show `All N in Conversations ›`, which opens [Conversations](conversations.md) with the same filter (OR-30, OR-65). Waiting for you shows every card: a question no session asks is answered only on Home. Failed sessions whose newest run failed for the same plain cause (`failure.cause`) are one card with `×N`, the cause in words and their hosts; it opens Conversations with the Failed filter (OR-58). A failed session with a cause of its own, or none known, keeps its own card. A finished session leaves Home and stays in Conversations.

The focus (OR-34) narrows every group. Ignored projects never show.

## Failed tasks

After Waiting for you, show the scoped total of untriaged failed tasks and the newest three. Each passive row opens the task and shows its title, code, plain failure reason and age. The heading opens Tasks filtered to untriaged failures in the same scope. Returning restores focus and scroll. Hide the section when its confirmed count is zero. Failed reads use Home’s existing stale and error treatments.
The [Home book scene](../../../packages/ui/book/scenes/pages/home/failed-task-triage/scene.json) shows populated and empty states.

## Task recovery

Waiting for you uses the [task recovery pattern](../patterns/stall-recovery.md). The [Home book scene](../../../packages/ui/book/scenes/pages/home/bulk-recovery/scene.json) shows mixed eligibility beside an unrelated pending decision.

## Session card

One card per session; the board shows its anatomy ([design board](#design-board)). Content, top to bottom:

* **Head:** avatar (the bot's mark, or `P` for a project PM in the project's colour), name and project chip, with the project in the name for PMs.
* **State:** the word and dot from the [state vocabulary](../owner-rules.md) (OR-55). The group heading carries the repeated Waiting for you, Working and Queued state. The card keeps its accessible state name and shows failures and task delivery states. A PM card names its project in its title.
  A task-linked card shows the [task delivery outcome and proof mark](../../contracts/task-lifecycle.md#delivery-and-proof-states) in the state line of its existing card. The card facts show a confirmed merge awaiting installation or the recorded proof reason. The group and border still follow the session. Addressed decisions and Problems keep their existing paths on Home. The [Home book scene](../../../packages/ui/book/scenes/pages/home/delivery-proof/scene.json) shows the four outcomes.
* **Now:** one line saying what the session does now.
* **Progress:** a thin bar, only when the session has a plan with steps.
* **Meta line:** step, host, and the next timer when one is set; at its right end the [work facts](../controls/work-facts.md) with the time last ([OR-64](../owner-rules.md)): how long the card waits for you, else its run's time in work, else a failing start's `×N` and latest start, else the last activity. No agent mark: the avatar and the name say who. Long times stand out against the cards of the same group (`peerFence`).
* **Question:** at most one, the oldest open one, with its choices as buttons and a free-text answer (OR-53). Answering edits the card in place; the next question, if any, takes its place.

Behaviour:

* The whole card opens the session in the [one session view](../owner-rules.md) (OR-26, OR-51); buttons act in place.
* A card never shows model, tokens, cost or ids (OR-54).
* Cards update in place without moving the card being read (OR-6, OR-23). A session that changes group moves after a short highlight.

## Composer

* **Picker.** Lists, in this order:
  1. Project PMs (from session presets).
  2. Bots, with their state.
  3. "New session with a preset…".
* **Search.** Typing in the picker filters it by name and project.
* **Default.** The picker starts with the last session the person talked to from Home.
* **Send.** Enter sends the message and opens that session. Sending to an asleep bot wakes it with its memory; sending to a project PM that has no open session starts one from the project's PM preset.
* **Same as Telegram.** The picker is the one Telegram uses for `/pm` and `@bot` ([FLT-31](https://youtrack.ufobe.com/issue/FLT-31)).

## States

* **Loading:** card skeletons in the group places, with the composer usable at once.
* **Empty Waiting for you** ([OR-19](../owner-rules.md), [OR-29](../controls/state-counters.md#rules-kept-here)): the first nonempty group follows the composer directly.
* **Offline or failed read:** the last known cards stay, marked stale with their age and a retry ([offline marker](../controls/offline-marker.md)).
* **Phone (390 px):**
  * The rail is the bottom bar of five (OR-60).
  * The pulse line wraps. Daily summary keeps Only you visible and puts the other populated sections under Summary details.
  * Cards are full width, and questions answer in place.

## Inventory

| Inventory item | Shown by |
|---|---|
| Everything waiting for a person: questions, acceptance, approvals | Waiting for you cards with the question in place |
| Sessions, including with the PM: what each does now | Session cards; the card opens the session |
| Bots: which are active, which sleep, run now | Working cards and the Asleep row with Wake |
| How many problems are open, and how old | The pulse line's count of every open problem, then each phase with its count and the age of its oldest open problem |
| Problems that need a look | The pulse line's blockers with the owner bot; loud only when stuck or without a working owner |
| Tasks across projects by state | Pulse line counts; drill-down through Live and Projects |

## Data

Home sessions use `home_view` (a view operation, [data layer](../../designs/fleet-data-layer.md)) with the focus and the person's local midnight. The server counts; only the cards' rows travel.

| Part | Read or action |
|---|---|
| Groups and cards | `home_view.sessions`: the open session states and `failed` (`openStates('session')`), at most 200 by latest activity, grouped by `life('session', state)` in attention order; rows carry `activityAt` and `now` |
| Now line | `now` on each session row: the first sentence of the latest agent message as plain text, else the attached task's title, at most 160 characters |
| Questions on cards | `home_view.questions` (open, in the focus, oldest first), matched to the asking session; a question no listed session asks (a task's acceptance) is a card of its own. A problem is never a question here: only an escalation (`problem_escalate`) arrives, on its bot's card when a bot asked. Answered in place with `OpenQuestion` ([decision block](../controls/decision-block.md#open-question)); a key request takes the key on the card |
| Failed tasks | `home_view.failedTasks` carries the total and the three newest untriaged terminal failures in scope. |
| Task recovery | `home_view.recovery`: typed choices and their answer values for the addressed stall decision, within the current scope. Each selected answer uses `questions_answer` and settles independently. |
| Asleep bots | `home_view.bots` with no `activeRunId`; Wake is `bot_run`; a message to a bot is `bot_run` with the text: it starts a turn in the bot's conversation without a subject, or queues there when it is busy |
| Composer | Project PMs from `project_list` (the shell's read) and their open `pm` sessions (`message_send`); a PM with none starts from the project's PM preset (`session_presets` when sent, `session_start`); bots from `home_view.bots`. The last target picked stays in this browser |
| Failed cards by cause | `home_view.failures`: the plain cause of each failed session's newest failed run |
| Pulse line | Working and queued sessions (by `life`) from the cards' rows; done today: `home_view.counts.doneToday`; blockers: `home_view.blockers`, failed runs that need a look grouped by plain cause and host, and `home_view.problems`: `total`, every open problem in the projects the caller may read; `phases`, per phase its count and `oldestOpenedAt`; `open`, the blockers that need a look, with their count by owner, the stuck ones and those without an owner (a down duty bot's problem has none). Agents read the same numbers from the operation |
| Balance line | The shared view reads `balance_summary` with the same visibility as `balance_view` and coalesces matching change-feed updates within two seconds. |
| Live updates | The change stream rereads `home_view` when sessions, executions, questions, tasks, problems, bots, bot runs or delivery change, at most once in 2 s |

## Open

* **Progress and meta facts:** cards show the latest activity only. The plan bar (`session_context` `plan`), step, host and next timer need one read per card; a batched read for the cards in view is not built.
* **Wake failed reason:** shown from the `bot_run` reply; a run that fails after it was admitted shows on the bot's card once it runs.

## Decisions

* **Now line source** ([FLT-46](https://youtrack.ufobe.com/issue/FLT-46)): the first sentence of the latest agent message, else the attached task's title. Every session has agent messages, bots and PMs often have no task, and the agent's words move with the work while a task title is set once.
* **Last visit:** kept per person and page on the server (`person_visit`), not in the browser, so a phone and a desktop share it. An agent reads its director's last visit without moving it.


## Blocks

* [Pulse line and blocker chip](../controls/pulse-line.md): the glance line under the greeting.
* [Composer with target picker](../controls/composer.md#target-picker): picks who to talk to and sends the first message.
* [Group head](../controls/data-list.md): the name and count of each session group.
* [Session card](../controls/session-card.md): one card per active session.
* [Question card](../controls/decision-block.md#card): the open question on a card, answered in place.
* [State dot and word](../controls/state-badge.md#dot-and-word): the state on cards and picker rows.
* [Bot tile](../controls/bot-tile.md): the Asleep row.
* [Navigation rail and phone bottom bar](../controls/nav-rail.md#board) and [shell header](../patterns/app-shell.md#board): the frame.

## Design board

The rendered states are on the [design board](../README.md#design-board), canvas [screens/home.bl](../board/screens/home.bl): normal, picker, session open with context panel, no open questions, and phone. Every part is an instance of a block on [blocks.bl](../board/blocks.bl) (see Blocks above), so a block change reaches these states; the card anatomy and its states are on that canvas. Names are real; content is illustrative. An approved state is rebuilt from `packages/ui` and the book (OR-13).

The [acceptance scene](../../../packages/ui/book/scenes/pages/home/acceptance/scene.json) shows Home question cards with evidence before the answer controls.

The [Balance line scene](../../../packages/ui/book/scenes/pages/home/balance/scene.json) shows the shared line under the pulse, including attention, quiet and unknown states.

## Daily summary

Show the owner’s Daily summary first in Home’s work area (2026-12-09 owner decision; visual choice Q-FLT-1397). The [daily summary scene](../../../packages/ui/book/scenes/pages/home/daily-summary/scene.json) shows populated, no-owner-actions and clear states. Home and Telegram share the summary read and ordering. Home reads the current [proof state](../../contracts/task-lifecycle.md#delivery-and-proof-states) for delivery marks. The block uses the private Telegram summary’s scope across the owner’s visible projects, with ignored projects excluded. The Home focus continues to scope the session groups.

- **Only you** shows up to three open owner-only actions, oldest first. Each row is one action and opens its question. The count of additional actions links to Questions filtered to the same owner-only class and scope (`/questions?class=only-you&sort=asked`).
- **Degraded** shows each computer or account, the work it currently cannot take and when the current restriction began (or “Start time unknown” when onset is absent).
- **Delivered since the last summary** shows the count and the three largest deliveries (ranked by recorded active execution time). Mark each delivery whose live check is unproven.
- **Lost or stopped** names tasks closed without delivered change, paused tasks and work waiting on a stopped addressee. Show the reason beside the task. It also tells, once and without asking, a review replan and a task that [closed without agreed parts](../../contracts/task-lifecycle.md#recovery-and-reconciliation), with the task that carries them.

Omit confirmed empty sections. When the owner-action read confirms an empty list, show “Nothing needs you.” Keep any other populated sections. Home shows only that sentence in the block body when all four sections are empty. Failed reads use Home’s stale or unavailable treatment. Follow [Telegram delivery and shared content](../../contracts/telegram-cards.md#daily-summary).
