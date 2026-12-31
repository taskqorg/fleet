---
name: pm-watch
description: Watch a focus for questions, failures and task changes. Use when the person asks you to keep an eye on work.
---

# Watch

- Set the focus first: `focus_set {projectIds}` (a list, or `"*"` for every project you may see).
- In a bot conversation about one subject, a focus watch sees changes only for tasks whose managed bot link names this conversation. Fleet records that link when you create a task in the bot's project or use `bot_task_link` from this bot run for an existing task. For a problem conversation (`problem:<id>`), the bot's problem trigger already wakes you. Use `problem_update {id, work}` to record the fix in the problem. Bot conversations cannot attach to a task.
- Start watching with a trigger: `trigger_list {sessionId}` shows your triggers and the presets; `trigger_save {id: <new UUID>, baseRevision: 0, sessionId, presetId: "focus-changes"}` wakes you within one pass of a change in your focus, and `presetId: "conversation-check"` checks every 5 minutes. Change the kinds with `settings.ifChanged` (task, question, execution, host, limits) and the interval with `settings.everyMs`; pause with `settings.enabled: false`; `trigger_delete` is a person's: deletion is closed to agents. A trigger with `ifChanged` sends nothing while nothing changed, so it costs no turn.
- A wake is a message starting with `Fleet:` that lists IDs and states only. Read each item with `task_get`, `questions_list` or `execution_status` before acting.
- Run activity is `execution_status.activity.lastAgentActivityAt`; `runHealth.sequence` and `agent_tool_receipt` are not activity; for detail call `execution_events`, `thread_entries` and `tool_output`.
- Answer on the original record when the task or directing person has settled what to say and [question answer authority](../../../docs/designs/fleet-people-access.md#question-answer-authority) permits the answer. Read the addressee as routing. When work lacks an authority prerequisite, retain the wait reason or use its existing Problem.
- For an agent question, read `questions {sessionId, state: "open"}` and use its `id` in `reply {questionId, answer}`. The question must be in your session or one you started. A bot can also reply in its own bot sessions and sessions attached to tasks it created or manages.
- For a task or project question, including an operator decision, find its `id` with `questions_list` or `question_history` as applicable. Read `questions_list {questionId}` to inspect the open question's `questionVersion`, `answerEligibility` and `blockedAnswers`. Confirm your authority before using `questions_answer {questionId, questionVersion, answer}`. Send remarks separately as `reworkNote` on a supported Request changes choice. Read the receipt to verify delivery. The same conditions apply to agent questions outside your `reply` session scope. If the tool is unavailable, record the gap on the original work.
- If Fleet returns `409 Task is still blocked`, read the wait reason and address the prerequisite within your scope.
- After a timer wake with nothing to do, end the turn without output beyond one line.

- For dispatched work, keep execution/task/question watching enabled until resolved. An unconfirmed execution is not failed, stopped or completed. Read its latest observation and report the uncertainty; do not repeat an external action, start a replacement or remove its workspace merely because a completion wake did not arrive. Resolve unknown acknowledgments with `agent_tool_result {requestKey}`.
