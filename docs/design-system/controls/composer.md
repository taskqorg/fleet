# Composer

**Code.** `Composer`, `DropZone`, `AttachmentChips` (the files above the text, shared with the [file picker](file-picker.md)) and `MessageFiles` in `packages/ui`.

**Purpose.** Type a message to an agent, with files: start a turn, or steer or queue one while the agent is busy.

**Anatomy.** One bordered box, as in Orca, Claude Code and Codex ([decision](../decisions.md#2026-11-17-composer-as-one-box-message-attachments)):

* Attachment chips above the text, one per file: a thumbnail for an image or a file icon, the name, the size (the upload percentage while uploading, `storing` once every byte is sent and the server still writes the file, `failed` after a failure), and × to remove it. A thin accent bar under the chip shows the upload progress.
* The text area (2 lines, grows with the text up to 6).
* The bottom row: `+` (attach files), the chips of the target (the agent profile as the harness mark with model and effort, `opus-5.5 · high`, and the permissions the profile grants as a shield with `Workspace` or the profile's mode, plus `network` when it has git network access), then on the right one primary icon button: Send (arrow up), or Stop (square) while the agent runs and the box is empty.

**Behaviour.**
* `Enter` sends and `Shift+Enter` adds a line; a composition in progress (IME) never sends.
* Files come three ways: the `+` picker (several at once), a paste (Cmd/Ctrl+V of a screenshot, an image or files; pasted text longer than 4,000 characters becomes a `pasted-<n>.txt` file instead of filling the box), and a drop anywhere over the conversation (`DropZone`): while files are dragged over it, a dashed accent overlay says "Drop files to attach"; it covers the area and moves nothing (OR-23).
* Each file uploads as soon as it is added, in parts that resume after a dropped connection. Send waits for the uploads still running (the button shows busy) and then sends the text with the files; a failed file blocks Send until it is removed ("Remove the failed file"). A message may be files alone.
* The profile chip opens the inline Switch profile, model or effort panel. Profile and model changes use `session_transition`; the panel previews when the coordinator will prepare a summary handoff. The permissions chip shows the tools and network access in its tooltip.
* Effort choices come from the target profile. Profile default clears the draft override. An explicit override is badged on the chip, travels with the exact authorized submission and applies only to the new turn, including a queued turn or the first message of a separate chat. It clears on confirmed delivery and survives a retry.
* Above the input, show the delivery and destination in plain English. A busy composer says “Will steer the current run (<About>)” or “Will queue until this run finishes”. Attachments and an effort override require a fresh turn. Start separate chat opens its own draft and says “New chat with <bot>” for a bot, leaving the original draft available on return.
* Stop calls `execution_stop` on the running execution. Typing turns the button back into Send, which steers (or queues) the text; Stop stays in reach as a quiet icon beside Send while the draft is not empty ("Stop, steer and answer are always visible"). A message with files is queued, never steered: its files are staged before a turn starts.
* The app may keep a draft per validated identity and authorized target through the injected persistence adapter (specq F3).
* Offline, the box is dimmed and the text area, the chips and the button are disabled, with the reason "offline". Nothing is queued (fleet-operator-app D3).

**In the transcript.** An operator message shows its files under the text (`MessageFiles`): an image as a fixed 72 px thumbnail (its space is reserved, so a loading image moves nothing), any other file as a chip with icon, name and size. A click opens the file in the result viewer; Cmd/Ctrl-click opens it in a new tab.

**Accessibility.** The text area is labelled by its placeholder ("Message"; while the agent runs "Steer", or "Message · waits for the next turn" when its harness cannot be steered). Every icon button has its name as tooltip and accessible name ("Attach files", "Send", "Stop", "Remove <file>"). On touch screens the text area, the chips and × are at least 44 px high.

**Used in.** Conversations: a conversation and the new-conversation page ([start picker](start-picker.md)), the same way: on the new page the start facts (project, agent, access, branch) are the chips of the bottom row, files upload into the chosen project before the session exists and go with the first message (`session_start.attachments`), and the header `+` there focuses the text.

**Do and don't.** Do keep one button for Send and Stop. Don't add a second Stop above the composer; a boundary row keeps its own Stop for that execution (CUJ 5). Don't upload when the message is sent: the files are already stored by then.

## Commands

A message that starts with a known command changes a context item of the session instead of being sent ([decision 2026-11-25](../decisions.md#2026-11-25-conversation-timers-are-visible-and-edited-in-the-composer)). Today the one command is `/trigger`, over the session's [triggers](../../designs/fleet-triggers.md) (the timers of the [context panel](context-panel.md)):

* `/trigger <name> [every 5m | daily 09:00 [zone]] [if changed | if task,question | always] [: <message>]` changes what is named and keeps the rest; `/trigger <name> pause | resume | run | delete`; `/trigger new <preset> [as <name>] …` adds one.
* **One parser, on the server.** `session_command_preview {sessionId, text}` (a read) answers what the command will do (the trigger as it is, its revision, the changes field by field) or why the text is not a command; `format` (a trigger id) instead of text answers the trigger's own command, which Edit puts in the box. `session_command {sessionId, text, triggerId, baseRevision}` runs it and answers 409 when the trigger Edit opened changed meanwhile. A trigger is named by its name in lower case with spaces as `-` (`conversation-check`), else by its id. Agents call the same operations (R7).
* **Edit fills the box.** Edit on a timer row puts its current command in the box, focused with the caret at the end (`fill`); the person's draft is replaced.
* **Preview before sending.** While the text is a command the box takes the command look (running tone, monospace) and the one button is Apply (a check). Above the text, the `CommandPreview` card lists each changed field with the old value struck through and the new one beside it; Enter applies.
* **Conflict.** A 409 turns the card to the danger tone: what the trigger is now, that nothing was changed, and Load current, which puts the current command in the box. The card is announced once (`role="alert"`).
* Text that does not start with a known command is an ordinary message; `/trigger` that does not parse shows the reason in the card and is not sent.

## Authorized persistence

The app injects a scoped persistence adapter once the identity is validated; the target may still be validating (sending waits for it). An adapter that arrives after mount attaches to the mounted box: it never remounts, and text typed meanwhile is kept and stored. Only a move to another stored target remounts the box. Without an app adapter, `draftKey` keeps the draft in the shared draft store (`drafts.ts`, the Home composer uses `home:talk`); with neither, it is memory-only. Closing the access gate quarantines authored unsent text under its original identity and target. Restore requires the same validated identity, including after changed grants. Other actors never inspect it. Legacy unscoped drafts remain quarantined without attribution or deletion.

Send completion clears only the originally submitted text if unchanged. Newer input and newer-generation records survive late success. Unknown submission outcomes retain the original request identity and body; reopening never automatically resends them. Storage failure preserves the authorized in-memory input and exposes a warning.

Submission metadata freezes the complete message/start body and SHA-256, including delivery mode and attachments. Explicit retries of unchanged authored text and files retain that exact body and request identity after fresh target authorization; the same text with other files, or files alone after other files, is a new submission (`api.ts:submissionKey`). A reload keeps the text but not the chips, so a resend there without the files is a new message. Editing another submission keeps unresolved metadata under the original scope; returning to its text reuses its original identity. A SessionView retry with a changed run, target or settings asks the coordinator for the original receipt only. If no receipt exists, the draft and original submission stay available. Editing the draft permits a new submission.

## Target picker

`TargetPicker`, passed to `Composer` as `target` ([OR-50](../owner-rules.md)). Board: [blocks.bl](../board/blocks.bl), masters `Composer` and `Target picker`. Demo: [book](../book/index.html#target-picker).

On [Home](../pages/home.md) the composer starts with a target chip that picks who to talk to.

* **Chip.** The target's avatar and name (`PM · fleet`) with a caret, first in the box, left of the text. It starts on the last session the person talked to from Home.
* **Picker.** Opens under the chip as an informational floating list ([OR-14](../owner-rules.md), [OR-16](../owner-rules.md#rules)) with a search field first. Groups in order: project PMs, bots with their [state](state-badge.md#dot-and-word), then "New session with a preset…" ([start picker](start-picker.md)). Typing filters by name and project; arrow keys move, `Enter` picks, `Escape` closes.
* **Send.** `Enter` sends and opens that session. A message to an asleep bot wakes it with its memory; a message to a project PM without an open session starts one from the project's PM preset.
* **Same as Telegram.** The picker is the one Telegram uses for `/pm` and `@bot` ([FLT-31](https://youtrack.ufobe.com/issue/FLT-31)).

## Rules kept here

This spec is the one source of these rules (moved here on 2026-11-26; ids are kept, [owner rules](../owner-rules.md#rules-kept-by-a-component-or-a-check) and [principles](../principles.md#rules-kept-elsewhere) list where every rule lives). An `OR` rule keeps the owner's words.

* **UR-59.** The composer is always reachable in an open session and sends with `Enter`; a message to a busy agent is queued or steers it, and says which. *Check:* Browser: send while the agent runs, expect "queued" or "sent" on the message.
* **UR-90.** The composer stays visible above the on-screen keyboard and a question answers in place. *Check:* Browser: focus the composer at 390 px, expect it inside the visual viewport.
