# Conversations (operator)

## Target

**Status.** Target, rail section Conversations ([information architecture](../../designs/fleet-ia-and-journeys.md#1-closed-information-architecture)). Built (FLT-51): the default view, the rows and the idle work area. Not yet: the [session view](session.md) in the work area (FLT-49; the current conversation detail stands in). Conversation links use human codes (UR-69). The sections after **Current build** describe the rest of the page as it runs today.

**Purpose.** Every conversation, past and present: find one and continue it. Pipeline and Lab agent steps are hidden conversations ([conversation model](../../designs/fleet-conversations.md#entities)): their run and trial pages open them, the list and its counts leave them out. Approved board for the conversation model (owner "ok", 2026-11-26): [`screens/conversation-model.bl`](../board/screens/conversation-model.bl), D1 at 1440, D2 at 390, D3 task history. Use the Failed filter to find failed conversations, including older failures. The summary groups loaded rows by the plain cause of their newest failing run. Open the conversation to inspect its run and diagnostic results. The shell Talk action opens a composer here. Select a bot or project PM before sending, or open the preset form. An unavailable PM lookup keeps the draft in the composer.

**Routes:** `/conversations` (idle), `/conversations/C-FLT-12` (one session in the [session view](session.md)), `/conversations/new` (start). Old `/conversations/<uuid>` links redirect (UR-69).

The `message` query parameter selects an exact transcript entry. A cold link scrolls to and focuses that entry in its owning conversation. A missing entry leaves the conversation readable. The composer continues to identify its actual recipient.

### Layout

Three columns ([OR-24](../owner-rules.md)): navigation, control column, work area. The shell header holds the title, New conversation (`plus`), the focus chip and search ([OR-43](../owner-rules.md)).

* **Control column** (`ListPagePanel`, [OR-48](../owner-rules.md)):
  1. List header: the count (`84 of 1,240`, [OR-11](../owner-rules.md)), the search icon ([OR-31](../owner-rules.md)) and the saved views: system presets Needs me, Running, and the person's own ([OR-33](../owner-rules.md)).
  2. Group and Sort as icons ([OR-35](../owner-rules.md)). Grouping, sorting and saved views stay set by each person, as in the current build ([owner decision](#owner-decision-target)); the default view groups Waiting for you first, then by project. Group Agent follows the [conversation model](../../designs/fleet-conversations.md#entities) (board D1): a bot's conversations under the bot's name, then each PM under "PM · <project>", then each Telegram room, then the others; Group Room groups by the Telegram room alone. The Group icon opens a short menu: project, state in attention order, agent, none.
  3. Rows: pin, state icon, the session's name (bot or PM name, else the first message) taking the free width, its code after it as a pair ([OR-22](../owner-rules.md)); a row not pinned shows its pin after the code on hover and keyboard focus (pinning puts it in the Pinned group and the navigation's [Pinned zone](../controls/nav-rail.md)); pinned rows keep the person's order and reorder by drag or keyboard (Space, arrows, Space); the right zone: the open questions as a [fact count](../controls/fact-count.md) (glyph and number, OR-73), then the [work facts](../controls/work-facts.md) with the time last ([OR-37](../owner-rules.md), [OR-64](../owner-rules.md)). The whole row opens the session ([OR-26](../owner-rules.md)).
* **Work area, idle** ([useful idle work area](../patterns/list-detail.md)): what needs the person first (sessions waiting for an answer, as question cards answered in place, [OR-53](../owner-rules.md)), then a summary by project (each project led by its [project tile](../controls/project-tile.md)) and state as counters ([OR-29](../owner-rules.md)), then the latest finished sessions with their outcome line. Never a second copy of the list.
* **Work area, a session open:** the [session view](session.md) in its Conversations frame.
* **Work area, new:** the [start picker](../controls/start-picker.md) and the composer, as built today.

### States

* **Empty filter:** the list says what the filter hides and offers to clear it.
* **Archived:** the archive toggle in the list header, as built.
* **Phone (390 px):** with nothing open, the Waiting for you question cards lead, answered in place, and the list follows under them (the work area is hidden at this width, so the cards move to the top of the list; board state 5). A row opens the session full screen; the bottom bar keeps Conversations highlighted ([OR-60](../owner-rules.md)).
* **Phone row (owner "строка ок", 2026-11-26):** the title takes the row's width and wraps to two lines; the time stays rightmost on line 1 ([OR-64](../owner-rules.md)); line 2 holds the agent mark (under the state icon) and the now line; the code is not shown on the phone (it is in the session head and in search).
* **Started by, Steps and the subject (owner "ok" F1, F2, 2026-11-26; board [`screens/conversation-fields.bl`](../board/screens/conversation-fields.bl)):** the list leads with the Started by chips: All, then each origin (Person, Telegram, Automation, Task, Direct chat, Run, Fork) with its count, the origin filter left out of the counts (`sessions_list` `origins`; view key `origin`). Steps, a quiet toggle beside Archived with the hidden count (`hiddenCount`; view key `steps`), lists the pipeline and Lab agent steps instead (`listed: false`); their rows carry a Pipeline or Lab mark, and the chips then count Lab and Pipeline. A row with a subject shows its kind (`host`, `task`, `pr`) as a quiet mono mark before the now line.
* **A bot's conversations:** each line of a bot's work is its own row, grouped under the bot (group Agent); there are no threads under a row ([conversation model](../../designs/fleet-conversations.md#conversation-model)).

### One bot

A bot pin opens `/conversations?bot=<code>`. Resolve the bot within the caller’s access and list its open conversations. Open the first conversation with an open question, then a failure, then an active run, using newest activity within each category. Otherwise open the newest unarchived conversation. Keep the selected conversation as new work arrives. Historical conversation links retain their own entry points.

The list header shows the bot’s avatar and state, **New chat**, **Pause** or **Resume**, **Stop** or **Stop all** while runs are active, and **Settings & Runs**. Confirm the stop scope before sending it. Pause and stop are separate operations.

Show **Needs attention** only when it has rows, followed by **Direct chats** and **Automated work**. Routine checks under Automated work start collapsed as **No action needed**. Fold a bot’s automated conversation into its check history when its latest run recorded no action and the conversation needs no attention. These checks do not open by default. Show when a count covers only the loaded checks. In the conversation use **Direct chat**, **Automation**, and **About**. Use **Run** for the manual run action.

At phone width, the transcript replaces the list. Its return button restores the list position and focus to the conversation row.

### Owner decision (target)

Grouping is not fixed by the design: grouping, sorting and saved views stay configurable per person, as they are today ([OR-33](../owner-rules.md), [OR-35](../owner-rules.md); owner, 2026-11-25). The default view is Waiting for you first, then by project.

### Review of the current build

Checked against the [product map](../product-map.md) rows for Conversations.
* **Keep:** the filter bar with query search, saved views and the presets Needs me and Running, Group and Sort with direction set per person, the Archived toggle, pins and the Pinned group, selection mode with its bar, the row menu, `p` and `x`, New conversation with the start picker.
* **Change:** the row title is the bot or PM name, else the first message, with the code after it as a pair; the idle work area leads with questions instead of the summary table.
* **Drop:** the code on its own second line (it sits after the title, [OR-22](../owner-rules.md)).

### Blocks

* [Navigation rail](../controls/nav-rail.md) and [shell header](../patterns/app-shell.md).
* [Filter bar](../controls/filter-bar.md#board) with search, view chips, Group and Sort; [catalogue row and list group](../controls/data-list.md#board).
* [State dot and word](../controls/state-badge.md#dot-and-word), [question card](../controls/decision-block.md#card), [group head](../controls/data-list.md).
* [Session view](session.md#blocks) blocks in the work area.

### Design board

Canvas [screens/conversations.bl](../board/screens/conversations.bl): idle with the default view, the Group menu open, a session open, and the phone list.

## Current build

**App routes.** `/conversations` is the catalogue. `/conversations/:code` and `/home/:code` open a standalone conversation through `entity_resolve` and `session_view`, including archived records. Retained ID links replace the address with the current conversation code after the session is authorized. The replacement keeps the query, fragment and return history. The transcript reads independently and `?message=<block key>` opens a window around that message. A cold link offers the named parent. An in-app open preserves the source route, filter, selected row, focused opener and scroll in each source pane. Back or Close restores that source. Unknown and scope-hidden records use the coordinator’s opaque not-found response. Explicit refusal and retryable unavailability have separate treatments.

**Layout.** The shared [app shell](../patterns/app-shell.md) hosts the catalogue, the standalone conversation and the New work area.
* **Catalogue.** The [list view](../patterns/list-view.md) uses [state counters](../controls/state-counters.md) and keeps its selected view while a standalone conversation is open.
* **Talk / New.** The global launcher and the existing Conversations New button open `/conversations/new`. `?in=<project>` and `?preset=<preset>` select the named project and preset. `?role=<role>` selects a preset for that role. An explicit preset takes precedence over a role or inherited bot. `?bot=<code>` addresses a bot when no preset or role is named. A project opened in the shell supplies the default project. Close and Back preserve the source, and reopening preserves the authored draft.
* **Composer.** New uses the [start picker](../controls/start-picker.md) for the scoped project, preset and start facts. Send uses `session_start` with the displayed settings. A project manager preset without an explicit named preset first checks for the latest non-bot PM conversation in the chosen project and uses `message_send` when one exists. An addressed bot uses `bot_run` for a wake or queued message.
* **Fleet Review** adds a Reviewer picker beneath What are we doing. Auto is selected initially. Claude Sonnet and Codex GPT-6.2 Sol select a specific reviewer. The composer shows that choice and the read-only, detached checkout. The existing transcript boundary shows review placement or its wait reason. See the [review selection scene](../../../packages/ui/book/scenes/pages/conversations/review-selection/scene.json).
* **Standalone conversation:** the work area shows a compact inline resource summary with known figures visible, any open [decision blocks](../controls/decision-block.md), the [live transcript](../controls/transcript-viewer.md) with per-boundary resource stats (`BoundaryRow`), and the [composer](../controls/composer.md).

| Inventory item (Conversations) | Shown by |
|---|---|
| Messages, tool activity, execution boundary stats (duration, tokens, tools, multi-currency/subscription cost) and questions with answer options | The transcript (`Thread` / `BoundaryRow`), plus decision blocks for open questions. |
| Scoped resource rollup (`own`, `delegated`, `spawned`, `total`, `elapsedMs` vs `executionWallMs`, `spawnedTasks` links, `hidden > 0`) | Inline summary (`ScopedResourceRollup`, `Totals`, `CostFigures`) with Related work opening scope rows and spawned tasks in the transcript area. The composer stays reachable and the transcript resumes at its reading position. |
| Start a conversation: project, what it does (preset: agent, access, branch, starter) | `/conversations/new`: the [start picker](../controls/start-picker.md) and the composer (`session_presets`, `session_start`). |
| Attach materials; assign work; create tasks | Not in this slice. |
| Fork or start fresh | The Actions menu offers **Fork** and **Start fresh with context** (`session_fork`). The child shows [routing and handoff details](../../execution-continuity.md#fresh-session-example). |
| Steer or queue a message to a running agent | The composer (`message_send`), and Stop for the running execution (`execution_stop`). |

**Message:** a head line with the author (the person, or the agent mark: harness, model, effort) and the age (OR-2, exact time on hover), then the body. Copy on one message, or Cmd+C on a selection, writes plain markdown and chat-safe HTML with a header line per message ([formats, Copy](../formats.md#copy)).

**Filter bar** (as on [Tasks](tasks.md)): search and saved views; the state quick filter on its own line; then the select square, Group and Sort chips ([filter bar](../controls/filter-bar.md)).
* System presets (OR-33): "Needs me" is waiting and failed, "Running" is preparing, running and waiting. A preset sets only the state filter; grouping, sort, projects and search stay. Personal saved views restore everything they saved, including the archived list.
* Group (OR-35): project (default; the sessions waiting for an answer come first as one Waiting for you group, `sessions_list` key empty, label `waiting`), state in attention order (waiting, failed, running, preparing, idle, succeeded, cancelled), agent (harness) or none. Headers show the group's count for the active filters.
* Sort (OR-35): last activity (default, latest first) or created, with a direction toggle. Last activity is the latest change of the conversation, its messages and events, or the start or end of its executions (`sessions_list` `activityAt`).
* Archived (last on the tools line): an icon-only toggle `Button` (`archive` icon, named "Archived", pressed while on) switches between active and archived conversations in one click. It sets `archived=1` in the view URL, so it is part of saved views and of the section view the navigation returns to; turning it on or off ends selection mode. In the archived list the state counters, group counts and the count count archived conversations only, pinned rows show only if archived, and the empty state says "No archived conversations." with "Show active".

**List row (OR-22, OR-37):** on a pinned row, the [pin](../controls/row-pin.md) first; the state icon; the title (stored or generated, else the first message), which takes the free width, with its code after it; the row facts on the right: the now line (`sessions_list` `now`, at most a quarter of the row, hidden on a row under 480 px), open questions as `1 question` in the attention tone, then the [work facts](../controls/work-facts.md) (OR-63): the agent mark, then the time, always last (OR-64): how long it waits for you (`waitingSince`, the oldest open question), else the current run's time in work (`runStartedAt`), else for a failing start the failed starts as `×N` (`failedStarts`) and the latest one, else the time since the last activity. Long waits and runs stand out against the loaded conversations (`peerFence`). No `×N` of runs (a conversation is not one task), executions or spend (OR-54): they are in the conversation's details. No buttons appear on hover: pin, select, copy and Archive are in the [row menu](../controls/row-menu.md); `p` pins and `x` selects the focused row.
* Pinned conversations are a Pinned group at the top, kept whatever the filter, search or grouping (OR-12).
* [Selection mode](../controls/selection.md): checkboxes only in the mode, as their own column left of the state; the bar acts on the selected rows: Pin, Unpin and Archive (confirmed inline; `session_archive` per conversation, refused while an execution is active). In the archived list Unarchive replaces Archive, in the bar and the row menu: `session_unarchive` per conversation (owner or full access), no confirmation, since it only returns the conversation to the active list; its worktree is prepared again at the next start.

Tool groups show an uncoloured non-zero count for ordinary shell exits. A classified Agent gap alone gives a tool call a failure label and colour. Task details and Live show the latest observed worktree change or the time elapsed with no observed change, using the same run facts.
