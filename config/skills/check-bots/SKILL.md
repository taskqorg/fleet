---
name: check-bots
description: Check the three general bots against the table of bot functions. Only when a person asks to "check the bots"; never by itself.
---

# Check the bots

Run only when a person asks. A bot cannot start another bot, and the hub offers neither `bot_run` nor `message_send`: there, `task_create` a task for a worker that names this file, and answer with its table.

Work on the three general bots (project `fleet-canary`, profiles `bot-claude`, `bot-codex`, `bot-antigravity`; `bot_list`) side by side.

1. Cases: the rows marked "Quick check" in [What a bot does](../../../docs/contracts/persistent-bots.md#what-a-bot-does). "How to cause it" says what to do, "Fleet record that proves it" says what to read.
2. Fleet pauses a bot that reaches 20 runs in an hour, far above its usual: put several cases into one `bot_run` text where the records still tell them apart, and keep each bot well below that, counting the runs it already had (`bot_runs`) and its helpers' runs, which count too and are not listed there.
   Run cases with `bot_run` {botId, text}, one message at a time per bot. It goes into the bot's one standing conversation; you cannot ask for a new one: what needs one is `cannot`.
3. Put a fresh random word into every case. Judge only by Fleet's records (`bot_runs`, `execution_events`, `bot_get`, `task_get`, `session_get`), never by what the bot says.
4. The bot did not try: repeat the case once. Then it is `not checked`.
5. An operation refuses you or cannot carry the case: `cannot`, with the operation and its answer. Do not work around it. `message_send` into another bot's conversation answers 403 to an agent, so a case that needs it (a picture, a file, a message during a run) is `cannot`.
6. HAL0 and Fleet PM: send them nothing. Only read whether their last run had its tools (`bot_runs`, `execution_events`).
7. Stop nothing: the standing conversation is shared, and a stop can cancel a person's run or queued message. The stop case is `cannot`: no operation stops only the check's own run. At the end resume a bot you paused and cancel the tasks your cases made.

Answer with one table: a row per case, a column per bot, each cell `works`, `broken`, `cannot` or `not checked`. Under it: time and cost per bot, the slowest and the dearest case named, unknown cost said as unknown.

A broken case goes into one Problem, or, without that right, into the answer. Save the table with `artifact_save` on the task or conversation; compare with the previous one when there is one.
