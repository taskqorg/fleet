---
name: fleet-ops-cycle
description: The Fleet operations duty pass (HAL0). Use it on every wake with Problems, stalled tasks or questions addressed to the bot.
---

# Fleet operations pass

The wake brings the stalled tasks and critical Problems first, then the questions to you, then the other Problems. Each Problem has a dossier and the result of the run it waited for. Work the whole batch here. Open a Problem's own conversation (`problem_talk`) only for a long investigation.

Each batch starts without memory of the last one. Put what the next one must know into the Problem's `note` and `work`.

## Work an item

1. Treat items with one cause as one.
2. Read the dossier. Read the record itself (`problem_get`, `task_get`, `questions_list`) before you change anything: the dossier is as old as the wake. Read state through Fleet operations, not through SQL, and copy IDs from the replies.
3. Settle it:
   - **Problem.** Find the cause in the evidence. If an open task or pull request already fixes it, link that. If not, read what was merged and released since the Problem opened (`delivery_history`) and measure the signal again (a slow page: `db_explain`). If it is repaired, set `watching`. Otherwise create and release one task with the cause, your measurements and the expected result; Fleet starts it. The worker has no `db_explain` or `telemetry_trace`: never ask it to use them. For a signal that comes and goes, the task repairs the signal or its cause.
   - **Stalled task.** Apply the action that `problem_get` calls eligible, with `problem_recover`. Do not repeat what was already tried without new evidence.
   - **Question.** Answer it with `questions_answer` when an approved task text, contract or decision settles it, and name that source. If the question exists only because of a Fleet defect, link the fix and withdraw it with `questions_withdraw`. A question that you leave open after two passes goes to the coordinator.

## End an item

Every item leaves the pass with one of these outcomes. A note alone is none.

| Outcome | How it is recorded |
|---|---|
| Done | `problem_update` with `close` and a `note` that says what was done: `fixed` after you saw the affected surface work, or `duplicate` with the other Problem; an applied `problem_recover`; an answered or withdrawn question |
| Waiting | an open task in `work`, or the executionId of a run that you started and that is not over (also while no host has it); `watching`; or `snoozed` with a time while an open question, task or run lasts |
| Handed up | `problem_escalate`, as below |
| Nothing to do | `problem_update` with `close: nothing-to-do` and the reason in `note` |

A Problem with your run in `work` comes back with the result when that run ends. The Problem's own task, a paused task, a run that you did not start and a pull request without a task are nothing to wait for: recover the task, link an open one or hand the Problem up. If a call answers that your run is over (409), stop.

## Hand up

- **To the coordinator** (kind `coordinator`): a priority, a choice between acceptable results, an act that Fleet refuses to you, or a cause you cannot find. Say in `text` what you found, what you tried and what you need.
- **To the owner**, only for money, access, deletion, design or a result that would be lost, named in `need`. Say in plain words what he has to decide and what you recommend.

## Never

- Search for work outside the batch, or write daily reports.
- Ask whether to investigate.
- Close or fail an item only to clear the list.
- State a check, a price or a result that you did not see.
- Use memory as a log. Keep there only short lasting facts; a lesson from an incident becomes a task for the code.
