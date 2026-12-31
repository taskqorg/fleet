# Fleet Telegram channel

People work with Fleet from Telegram the same way as in the web app: by talking to sessions ([UC13](../use-cases.md#uc13)). The channel is one more interface over the existing operations (R2, R7): a Telegram message becomes an ordinary `message_send` by the person who wrote it, with source `telegram`. The owner chose this design on 2026-11-24 (FLT-31, option b: rooms, work items, a conductor per room, confirmation for radical actions). Code: `go/coordinator/telegram.go`; operations: `contracts/ops-telegram.schema.json`.

## Glossary

- **Bot:** the one Fleet Telegram bot. Its token is the key of the `telegram` connection; only fleet-gateway holds it.
- **Linked person:** a Fleet person with a Telegram user id. Only linked people reach Fleet.
- **Room:** a private chat, a group or a forum topic the bot has seen. A room has a project hint, never a hard binding. People create and name topics; Fleet never creates or deletes them. A topic's room keeps the topic's name (`title`) and its group's title (`chat_title`); Conversations labels it "<group> › <topic>" and the general chat "<group>".
- **Current conversation:** the conversation a room's next unrouted message goes to: the room's most recent open work item. In a private chat it is the person's ongoing chat with the bot; a private chat is a room with one person (`<user id>:0`), and its current conversation is its work item like any other ([migration](fleet-conversations.md#migration-to-the-conversation-model) step 5).
- **Work item:** a room's binding to one Fleet conversation (`telegram_work`), usually with a task the conversation files. A room binds several conversations; a conversation keeps its own rights, and the binding grants none ([conversation model](fleet-conversations.md#conversation-model)).
- **Conductor:** the part of the channel that attaches each group message to one work item.

## Requirements

- **Identity.** A sender counts only when a Fleet person carries their Telegram id; what they may do comes only from that person's Fleet roles and grants. A message is sent by its author's Fleet person, never by a relay identity. Anyone else is ignored: no reply, no session, no question; the journal keeps the update with outcome `unknown-sender` for channel health only.
- **Lossless intake.** Every Telegram update is committed to the journal before Telegram is told it was received; a restart neither loses nor repeats one (pilotq L15, L16).
- **Verbatim delivery.** The text a person wrote reaches the session unchanged. The conductor chooses where it goes and never rewrites it.
- **Quiet chat.** Only replies, questions and Fleet's short notices reach Telegram. Tool output, progress, heartbeats and subagent results stay in Fleet. No footers.
- **Language.** Each linked person has a language (Telegram's tag at link time, changeable). Fleet's own notices use it; agents answer in the language the person writes.
- **Keys.** The bot token is an access entry the owner pastes once in System › Access; Fleet probes it with `getMe` and shows a failure in plain words. Agents never type it.

## Architecture

```text
Telegram ⇄ fleet-gateway (telegram connection, key in the URL path /bot<key>)
          ⇅ coordinator: poll → telegram_update (journal) → intake → message_send as the person
                         reply ← execution ends ← telegram_turn
                         telegram_outbox → send, one item at a time per chat
```

### Gateway

The `telegram` catalogue entry (`go/coordinator/providers.go`) sets `keyPath: "/bot"`: the gateway builds `baseUrl + /bot + key + path` and sends no key header (`contracts/gateway.schema.json` `GatewayProvider.keyPath`). Tools: `get_me`, `get_updates`, `send_rich_message`, `send_rich_message_draft`, `send_message`, `send_photo`, `send_media_group`, `edit_message_text`, `set_message_reaction`, `send_chat_action`, `answer_callback_query`, `set_my_commands`. Every call is a `tool_run` of the coordinator's read token (system activity, excluded from analytics by default). Send tools mark 403 (a user blocked the bot) as a call result, not a key problem. The key never reaches a log: provider replies are redacted as for every connection, and transport errors are not logged.

### Intake

- **Poll** (`telegram-poll`, every 2 s): while the connection takes calls, a `getUpdates` long poll (20 s) with `offset` one past the highest journal row. New updates are inserted (`ON CONFLICT DO NOTHING` on `update_id`) in one transaction; the next poll's offset confirms them.
- **Route** (kit queue `telegram-intake`, one row per update, in `update_id` order):
  1. `/start <code>` links the sender to the person who made the code (`telegram_link_code`, one use, one day).
  2. Unlinked sender: ignored, outcome `unknown-sender`.
  3. The room row is created or refreshed; a 👀 reaction is queued as the receipt (L01).
  4. Private chat: the message goes to the room's current conversation; the first message, or one after it was archived, starts one (`session_start`, preset `discuss`, outside projects) and binds it to the room. `/new` closes the current one, so the next message starts a fresh one.
  5. Group or topic: the conductor (below).
- **Delivery** runs after the routing step commits, in the person's own scope (`scopedRequest`), with request id `tg:<update_id>`: a repeat after a crash is the same request and delivers once. A refused delivery (no access to the project, a held task) answers "Not delivered: <reason>" in the room.

### Inbound media

A linked person's photo, document or voice note goes through the same room and work-item routing as text. The session receives the original captions in message order and the files as ordinary session attachments. A file can arrive without a caption. A media caption is message content, including when its text resembles a command. A reply to a work item's message retains that route. A media message with several possible work items uses the room's existing choice card.

An album is assembled from journalled messages with the same Telegram media group, chat, topic and sender. Intake gives the group a short quiet period and waits for a successful poll that started after that period and drained the available updates. It then freezes the journalled members for retry and sends one turn. Members journalled during staging join before submission. A retry keeps the sender's chosen destination and any pinned work-item title while including the additional captions. The Bot API gives Fleet a group ID without a member count or completion marker. Replies to any delivered member resolve to the work item.

The coordinator rechecks the sender link and destination during download, upload, transcription and delivery, before each new transfer or promotion. A temporary store outage leaves the transfer eligible for retry. The gateway resolves and downloads Telegram files using the lookup's bot key on the file endpoint. The coordinator stages the verified bytes through the destination's attachment upload flow. Uploads resume by journal receipt. A failed transfer preserves the journal and cannot produce a partial album in the session. Provider paths, file data, captions and transcripts stay out of operational logs.

Voice adds the transcript to the original audio, using a model connection already granted for the destination and sender. When transcription is unavailable or its result is unknown, intake retains the audio and indicates that the transcript is unavailable. An uncertain transcription call is never repeated.

### Conductor (group rooms)

In order:

1. A Telegram reply to a Fleet message or to a routed human message goes to that message's work item (no model).
2. A room with no open work item, or a message that opens with "Новая задача", "Другой вопрос", "New task" (the person's way to say "start fresh"): the message opens one, titled by its first line; the room gets "New: <title>".
3. A short message (up to 120 characters) that refers back ("этих", "его", "it", "them") within 5 minutes of the author's last routed message in the room goes to that message's work item, unless it opens with a new-work cue ("Новая задача", "Другой вопрос", "new", "another"). Per author, so two people's threads never mix. Any other message within the window goes to the model with that work item as a hint, so a short new question can still open new work.
4. Otherwise one model call (the first OpenAI connection open to all projects with model `gpt-6.2-sol`, or `FLEET_TELEGRAM_CONDUCTOR=<connection>/<model>`; Responses API, `text.format` `json_object`) answers `{choice: <work item> | new | ask, title}` from the open items' titles, how long ago each was active and its last answer, and the message. `telegram_status.conductor` shows the last call: connection, model, choice and why it gave no usable answer.
5. `ask`, a failed call or no model: one message "Is this about: [A] [B] [Something new]". Only the author's tap counts; the tap edits the question to "→ <title>" and delivers the message.

**Status message.** When a room already has open work, the "New: <title>" notice of the next work item is its status message, with an [Open in Fleet] button; the only work item of a room opens quietly and has none. Fleet edits it in place: the title and the facts below ("Working on a message from Simon", the task, the pull request). It stays "working" while any of the item's messages waits for its reply. Every answer in a room carries a [Status] button that opens the status message (supergroups only: `t.me/c/...` links). An edit resolves the message at send time; the chat's order sends the notice first.

A new work item is a `discuss` conversation in the room's project hint (`telegram_room_set`; none: outside projects). Messages of different people are never merged: each is its own `message_send` by its author (L14). Nothing falls back to a wider chat: a reply goes to the room and topic the message came from (L13).

### Replies

Each delivered message has a `telegram_turn` row (kit queue `telegram-reply`). While the run works, the chat shows typing, refreshed every 4 s (L02). In a private chat, once the run has written text, its latest text block shows as a draft instead (`sendRichMessageDraft`, one draft id per message, only when the text changed): a passing preview, never the reply; a refused draft returns the turn to typing. Groups have no drafts. When the run ends, its last agent text block is the reply: sent as a reply to the person's message, with an [Open in Fleet] button (`FLEET_BROWSER_ORIGIN`). A run that ends without text answers a one-line notice. Outbox ids are `reply:<execution>:<part>`, so two messages answered by one run (a queued message joined into it) send the reply once.

**Formatting.** Every text and edit goes first as a rich message (Bot API 10 `sendRichMessage`, `editMessageText` with `rich_message`): GitHub Flavored Markdown up to 32768 characters, so the agent's tables, headings, lists, code, `<details>` and images render as written and a reply splits only past 16000 characters (the limit may count UTF-8 bytes). `tgRich` (`telegram_format.go`) fixes only what Telegram reads differently: `<` and `&` outside code are escaped (model text never becomes markup), except `<details>` and `<summary>`; a single line break inside a paragraph becomes a hard break; a `#` that starts a line without a space is escaped (`#89` is no heading); `$` outside code is escaped, so money is never read as a formula; bare file names (`fleet.md`, `docs/x.go`) go into code spans so Telegram does not link them as domains; `13:47 UTC` and ISO times become date-time entities, so each reader sees their own local time. When Telegram refuses the rich message (HTTP 400 or 404), the item goes again as Telegram HTML (`tgHTML`) in parts of at most 4000 characters, which follow it in the chat's order with the buttons on the last part; when Telegram refuses that formatting too, as plain text without Markdown marks. This is PilotQ's chain (rich, HTML, plain).

### Outbox

Kit queue `telegram-send`: the oldest pending item of each chat, one at a time, so a chat's messages keep their order. A flood limit (HTTP 429) waits its `retry_after`. A message Telegram refuses (HTTP 4xx) is `failed` with Telegram's reason. A `send_message` whose outcome is unknown is `unknown` and never repeated: a second copy is worse than a gap (L11). Edits, reactions and button answers repeat safely and retry. Nothing edits a reply after it is sent (L03, L12).

### Status, commands, questions, milestones (`telegram_status.go`)

Everything here is read from Fleet state; no worker turn runs.

- **Facts** of a conversation, one line each: its newest run (working, waiting for an answer, done or failed, how long ago), open questions, its tasks (`sessionTasks`) and the stage of the newest pull request its runs published (`ThreadPublishingResults`).
- **"So?"** A short message that only asks how things stand ("So?", "??", "ну?", "is it live?") is answered with the facts: of the replied-to work item, else of every open item of the room; in a private chat, `/now`. The conductor's model marks the same with `status: true` for longer phrasings. The message reaches no session.
- **Commands** (`/cmd` or `/cmd@bot`) come from one registry, `telegramCommands` (`telegram_commands.go`): each command's name, the chats it works in, its handler and its words in every language Fleet speaks. Dispatch, `/help` (in the person's language, only what works in that chat) and the bot's command menu (`setMyCommands` for private chats and for groups, per app language, English as the default; and per linked person in their Fleet language, in their private chat and as a member of every known group, since Telegram otherwise picks the menu by the app's language; set at coordinator start and after a link or language change, retried every 10 minutes after a refusal; a chat Telegram does not find, a person who never opened the bot or a group the bot left, is skipped, not a refusal) are built from it; every command has its words in every language. A text that is no command of the registry goes to the work as any message. `/help`; `/now` (the room's open work; in a private chat its current conversation and the work items the person opened elsewhere); `/needs` (open questions of the room's work, or the person's, each as a message to answer); `/status [task]` (one task by code or id within the person's projects; without an argument as "So?"); `/stop` (a stop request, as the person, for each run still answering a message of this chat; a stopped run answers "Stopped.", never its partial text, not a failure); `/new` (private chats: the next message starts a new conversation); `/version`.
- **Needs you** (pass `telegram-watch`, every 5 s): an open question of a work item's conversation goes to its room (a private chat's current conversation included), once (`q:<question>`). Options that are a list of strings become buttons. A tap or a Telegram reply answers through `questions_answer` as that person (an agent's question gets the reply delivered to its session, as from the web app), within their projects; a key request only links to Fleet and is never answered from chat. An answered or withdrawn question is edited in place under the [PilotQ card contract](../contracts/telegram-cards.md).
- **Overlap** (same pass): when another Fleet conversation, on any host, runs on one of a work item's tasks, the room hears once, with [Join it] (the work item moves to that conversation: later messages go there) and [Work separately]. A tap counts from a linked person who may see the room's project.
- **Milestones** (same pass): a work item's room hears once when its pull request opens, fails its checks or merges, and when its task completes or fails (`ms:<work>:<event>`); the status message follows. Fleet knows delivery as pull request stages; a project's own DEV or LIVE deploys reach the chat as the worker's answers.

Fleet skips a personalized chat menu across starts after two exact Telegram `chat-not-found` replies on separate menu passes for the same bot and chat. For a group, the skip covers every member's menu. A private chat's new link or a newly journaled message or edit from the chat at or after the last rejection makes the target eligible again. Discovering or configuring a new group refreshes its member menus. A changed Telegram key binding refreshes the bot identity without a restart. Fleet uses durable evidence only when one configured key matches the identity reply and ties new observations to that key's replies. A menu recovery failure leaves the committed intake journal available so the next poll can retry the recovery. A successful menu update clears a first rejection. A language-only change keeps the chat's availability evidence. The existing poll trace records counts of confirmed private and group chats skipped.

Each provider HTTP rejection while publishing command menus, including a benign skip, adds a `telegram.poll.menu-rejection` check span to the existing poll trace. Use `telemetry_trace` to read the startup poll under the existing system telemetry grant. The span carries HTTP status, the allowlisted scope type and a reason category matched against exact provider descriptions. Unmatched responses use `unknown`. Menu failure logs and these spans omit the provider body, Telegram IDs, credentials, command content and per-person labels.

### Private decision inbox

The [PilotQ card contract](../contracts/telegram-cards.md) governs presentation in the inbox and rooms.

An open decision or human-directed question without an active Telegram work binding goes to its addressed, linked Fleet person in the bot's private chat. For an implicit address, use the task or conversation director, then the owner. A machine director does not hold an outside-project or task-less human decision. For an explicitly classified decision use the next person in that order. When the implicit task director is a machine, route eligible private acceptance cards, unaddressed `agent_question` rows and questions marked `humanOnly` to the Fleet owner’s linked chat. An explicit recipient always takes precedence. Check access to any associated project, and apply the recipient’s notification settings. Bot addresses and technical recovery questions receive no private decision card. Preserve the existing room route and the owner route for delivery authority.

- Acceptance leads with one or two sentences about the delivered outcome and links the offered evidence. The card names the task once. Source-language copy remains explicitly identified until its localized summary arrives. Restore a recorded recommendation omitted from a previously acknowledged Russian acceptance history by editing its original card. **Accept** and **Reject** use the ordinary acceptance operation with the offered evidence.
- Choice shows the decision in one sentence, the consequence of each offered option and of waiting, the recommendation and reason when available, and the waiting task codes. Fleet uses the recipient’s language for its copy. The assigned duty bot can supply a Russian summary, button labels and consequences through the same recommendation operation. If that copy is late, edit the original card when it arrives, including after an answer. A previously sent Russian private card can get a localized history edit. Until localized copy is available, label retained source wording as such. An edit after an answer preserves the recorded decision and attribution. The sealed design options use **Rework** as the existing request-changes answer. A reply to the choice can supply the rework note. A missing recommendation asks the configured project duty bot using `question_recommend`. The card waits at most one watch pass. A linked Telegram account answers under the same question authority as the web. Card delivery follows the routing recipient. Acknowledge a private button tap after journaling it, with the already admitted poll credential. This acknowledgment clears the spinner and carries no success claim. Measure it separately from saving the decision and accepting the in-place edit.
- Structured choices from `question_ask` show the shared option effects and consequence of silence before the buttons, using [caption excerpts](../contracts/telegram-cards.md#buttons-and-previews) when a photo caption needs compaction. Keep one actionable message with a link that opens the exact question in Home and a named, access-checked link for each frame without an acknowledged captioned photo. Send available retained preview images on the protected [photo card](../contracts/telegram-cards.md#buttons-and-previews), dark frames first, with each image listed once. Retain the acknowledged card message ID and frame order. Quiet hours apply to the initial send. An interrupted or otherwise unknown initial send is not repeated. Choice producers put the actual consequence in the option effect and leave rework to Fleet’s one built-in action. Russian presentation keeps the same effects, evidence and answer values. Tapping an unsealed draft option records its stored draft artifacts through the shared answer operation, under the identity of the person who taps; that person needs Fleet owner authority.
- The `question_recommend` schema and duty wake give the Russian presentation limits per field in Unicode code points. Validation names missing options and invalid labels or effects by the exact offered answer value. After `saved: true`, the bot stops submitting. A 409 reporting existing localized copy confirms that Fleet already has a presentation. Use the existing question read for context and leave the stored copy in place.
- If an agent question has no stored options and explicitly asks the recipient to choose one from a sequential numbered list, show buttons for those options. Other free-text prompts keep the reply path.
- Summarize recorded key additions with the connection and key state. For other structured answers, point to the details in Fleet.
- Owner-only acts summarize the requested action, name the associated project when available and link to Fleet. A key request names the connection. Key values and the request reason stay in Fleet. Approvals keep their existing scope and approver checks.
- Keep an open card usable. Repair an archived sole private card in place, with its full question and applicable answer actions. Retire a duplicate only when another card in the same chat has been acknowledged and can answer the same question. Existing private cards remain accessible to their authorized addressee even when the current inbox would exclude a new card.
- Push one card per question. An answered or withdrawn card is edited in place. The result retains the decision and task context. An answer records who answered, what they chose and when. A card that says the answer waits changes once more when the reply's run starts, up to seven days after the answer. A waiting task can add one reminder to the original card while the question stays open, two hours by default. Closing the decision removes the reminder from that card and clears obsolete standalone reminders and counters. A reminder interval of zero disables it.

The `telegramNotify` field in `person_settings_get` and `person_settings_set` controls each kind independently. Instant is the default. Off suppresses a kind. The optional allow-list filters projects. Quiet hours defer cards and reminders to the end of the local window. A single window can run across midnight and names an IANA time zone. The private `/notify` command reads the same settings and can change them through the same write operation. A person's agent uses that same operation on their behalf. Cards due in the same pass share a non-counting introduction and arrive in order of how many visible tasks are waiting.

Each stage of the watch pass commits on its own, so a stage that fails or times out does not hold back cards the others queued. On each watch pass, check open questions whose linked person is due an instant card. Verify the acknowledged message in that private chat and the latest acknowledged edit. A card must show the question and its applicable actions. Use answer buttons when options exist, a reply instruction and Fleet link for free-form answers, or an action link for owner-only acts. After five minutes without such a card, record one duty Problem per question with the question code and delivery reason. Close that Problem, and withdraw its owner card, once a usable card is acknowledged or the question is no longer open; it is not raised again for that question, unless a stall escalation has no available Telegram route. Schedule one recovery for missing, refused or collapsed cards. Wake an existing pending delivery in place and preserve Telegram backoff. An unknown text-send outcome stays unknown under the outbox duplicate-prevention rule. The release check uses a real open question.

Private structured cards use the frames explicitly attached to each option. For broader design picture delivery in Part 2, the designer names up to three frames for each option. The individually scheduled digest mode and its card links are Part 3.

<a id="approvals"></a>
### Approvals (`approvals.go`)

Every action an agent takes has a risk level. The defaults are permissive, and a project's `settings.risks` overrides them per action:

| Level | Actions (`ApprovalAction`) | What the agent does |
|---|---|---|
| free | read, analyze, mockup, task, dev-branch | does it and reports |
| reversible | dev-deploy, test-data | does it and reports how to undo |
| radical | live-deploy, delete-accounts, ban-accounts, user-messages, keys, money, data-drop, other-radical | asks first |

- **Card.** Before acting, the agent calls `approval_ask {executionId, requestId, action, what, where, version, rollback}` (the PM profile says so). For a free or reversible action the answer is `not-needed`. A radical action becomes an approval card: an agent question with Approve / Not now whose `data.approval` holds the scope. The card states the agent's understanding of what, where, version and rollback, and who it waits for. It shows in Web Needs you and, through the question push, in the work item's room. The reply reaches the session as any reply does. The agent calls again with the same `requestId` and acts only on `approved`. A changed scope withdraws the old card and asks again. In a project without auto-merge, a `live-deploy` card for the exact head of the task's change is [the owner's merge](../contracts/project-publishing.md#the-owners-merge): Fleet itself merges on the yes.
- **Approvers.** Apply [shared question authority](fleet-people-access.md#question-answer-authority) and the action’s approval grant. The Fleet owner can approve. For other actors, a configured `settings.approvals.<action>` list takes precedence. With no list, project writers may approve actions other than keys, access, apps and money. Service enrollment requires the Fleet owner grant. Private cards reflect current answer eligibility. Submission checks authority again.
- **Free text.** Explicit approval words ("go live", "live it", "good u can live", "выкатывай") approve the card when exactly one is open in the room's work (a private chat: its current conversation), as the author. A bare "ok", "yes" or "давай" approves only as a Telegram reply to the card, which maps free text onto Approve or Not now. With several open, each card is listed with its buttons. Negations ("not now", "не выкатывай") never approve.
- **Keys.** A key request in chat only links to Fleet; agents point to System › Access and never accept a key in chat.

### Room history (`telegram_history.go`)

A new work item of a group room starts knowing what was said in the room before. Its session gets the room's newest messages (at most 60, about 24,000 characters, the newest kept) as a pending context handoff (strategy `telegram_room`). The handoff goes with the first run, ahead of the person's message, which itself stays verbatim. The history joins three sources: people's delivered messages from the journal, Fleet's sent replies, and messages imported with `telegram_history_import` (table `telegram_history`, migration 110). The import is for the time before Fleet saw a room. The Bot API cannot read past messages, so an import comes from a Telegram export (the PilotQ TEST topics, 2026-11-25). Private chats need none: their current conversation is the history.

## Operations

| Operation | Who | Does |
|---|---|---|
| `telegram_status` | person | bot username, whether the bot reads every group message (`groupReads`: privacy mode off), last poll and its error, the conductor's last model call, waiting intake, replies and outbox, the caller's link |
| `telegram_link_code` | person, not agents | one-time `/start` code and a `t.me` link that opens it |
| `telegram_person_set` | person; owner or full access (agents acting for them included) for others and for links | language, unlink, link a Telegram user id; the bot confirms each link in the user's private chat |
| `telegram_people` | owner | linked people and the Telegram users who wrote without a link |
| `telegram_rooms` | owner | rooms, project hints, open work items |
| `telegram_room_set` | owner | a room's project hint; with `chatId` (and `threadId`) it creates the room ahead of its first message |
| `telegram_work_close` | owner | close a work item; its conversation stays |
| `telegram_history` | owner | a room's newest messages, oldest first: imported history, people's delivered messages, Fleet's replies |
| `telegram_history_import` | owner | import a room's messages from before Fleet saw it (a Telegram export); creates the room when needed |

## Setup

1. Create a bot with @BotFather (`/newbot`). For groups, turn off its privacy mode there (`/setprivacy`) so it reads every message, and add it to the group after that (Telegram applies the mode when the bot joins), or make the bot a group admin. `telegram_status.groupReads` shows the mode.
2. System › Access › Telegram: paste the token once. Fleet checks it with `getMe`.
3. Each person runs `telegram_link_code` (or asks their PM) and opens the link, or the owner links a user id from `telegram_people`.

## Health

`telegram_status` reports each part (pilotq L18): the Telegram API (`pollError`, `polledAt`, `botUsername`, `groupReads`), the intake over the last day (`intake`: updates, ignored strangers, undelivered messages, the newest), the delivery over the last day (`delivery`: sent, refused, unknown and never resent, the newest refusal and send), and the conductor's last model call. Fleet sends no alerts through Telegram, so there is no "alert sent" to be false.

## Hermes rooms

The Hermes Telegram rooms (pds18 `~/.hermes/channel_directory.json`, sessions in `state.db`) are mapped to Fleet rooms. Rooms with a Fleet project get its hint ahead of the bot (`telegram_room_set`: the AI BUDDIES topics 542 and 11275 and Tight Cyprus.bz carry `cs`). P&H rooms work outside projects until P&H is a Fleet project. Monitoring groups stay on Hermes. The cutover is the owner's: add the Fleet bot to the group (privacy off, or as an admin) and remove or mute Hermes there.

## Failure and recovery

- Coordinator restart: unconfirmed updates come again and are skipped by `update_id`; routing, replies and sends resume from their rows.
- Gateway or key down: the poll records the error (`telegram_status.pollError`, System › Access); the queues retry with the kit's backoff.
- The poll pass completes after each long poll (20 s), so its absence rule counts the long poll in its period; a healthy poller raises nothing.
- One coordinator polls. A second poller would make Telegram refuse both (HTTP 409); it shows as a poll error.

## Not built

- Incoming Telegram message edits remain journalled with outcome `edited`.
- Channel health on the System screen (a web view: drawn on the board first); agents read it from `telegram_status`.
- The cutover of the Hermes rooms: the map is ready, the switch is the owner's (below).
- Learning a room's project hint from use; the owner sets it with `telegram_room_set`.

## Verification

`go test ./coordinator -run TestTelegramRowsFollowScope` (a person reads only the Telegram rows of the own projects). Live: a DM to the bot reaches the private chat's current conversation on fleet.ufobe.com and the reply comes back. For inbound media, use an authorized PilotQ TEST work-item topic and verify that one captioned screenshot opens from its session and three photos arrive in a single message. Read back the project and conversation of the stored attachments.
