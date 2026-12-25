---
name: check-bots
description: Check the three general bots against the table of bot functions. Only when a person asks to "check the bots"; never by itself.
---

# Check the bots

Run only when a person asks. Work on the three general bots (project `fleet-canary`, profiles `bot-claude`, `bot-codex`, `bot-antigravity`; `bot_list`) side by side.

1. Cases: the rows marked "Quick check" in [What a bot does](../../../docs/contracts/persistent-bots.md#what-a-bot-does). "How to cause it" says what to do, "Fleet record that proves it" says what to read.
2. Start a new conversation with each bot: `trigger_save` a `manual` trigger for it, then `bot_run` {botId, automationId, text}. Delete your triggers at the end.
3. Put a fresh random word into every case. Judge only by Fleet's records (`bot_runs`, `execution_events`, `bot_get`, `task_get`, `session_get`), never by what the bot says.
4. The bot did not try: repeat the case once. Then it is `not checked`.
5. An operation refuses you or cannot carry the case (a file, a message during a run): `cannot`, with the operation and its answer. Do not work around it.
6. HAL0 and Fleet PM: send them nothing. Only read whether their last run had its tools (`bot_runs`, `execution_events`).
7. At the end stop your runs (`bot_stop`), resume a bot you paused and cancel your tasks.

Answer with one table: a row per case, a column per bot, each cell `works`, `broken`, `cannot` or `not checked`. Under it: time and cost per bot, the slowest and the dearest case named, unknown cost said as unknown.

A broken case goes into one Problem, or, without that right, into the answer. Save the table with `artifact_save` on the task or conversation; compare with the previous one when there is one.
