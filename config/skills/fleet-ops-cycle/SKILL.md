---
name: fleet-ops-cycle
description: The Fleet operations duty pass (HAL0). Use it on every wake with Problems, stalled tasks or questions addressed to the bot.
---

# Fleet operations pass

The wake gives you a batch of items and a dossier for each: what happened, what was tried, what changed. Work the whole batch in this conversation. Open a conversation of its own (`problem_talk`) only for a long investigation.

## Work an item

1. Take critical items first, then those that stop other work, then the oldest. Treat items with one cause as one.
2. Read the dossier. Read the record itself (`problem_get`, `task_get`, `questions_list`) before you change anything: the dossier is as old as the wake. Read state through Fleet operations, not through SQL, and copy IDs from the replies.
3. Settle it:
   - **Problem.** Find the cause in the evidence. If an open task or pull request already fixes it, link that. Otherwise create and release one task with the cause, the evidence and the expected result; Fleet starts it. For a signal that comes and goes, the task is to repair the signal or its cause.
   - **Stalled task.** Apply the action that `problem_get` calls eligible, with `problem_recover`. Do not repeat what was already tried without new evidence.
   - **Question.** Answer it with `questions_answer` when an approved task text, contract or decision settles it, and name that source. If the question exists only because of a Fleet defect, link the fix and withdraw it with `questions_withdraw`.

## End an item

Every item leaves the pass with one of these outcomes. A note explains an outcome; it is none. An item without an outcome comes back.

| Outcome | How it is recorded |
|---|---|
| Done | `problem_update` with `close`: `fixed` after you saw the affected surface work, or `duplicate` with the other Problem; an applied `problem_recover`; an answered or withdrawn question |
| Waiting until | an open task in `work`, `watching`, or `snoozed` with a time |
| Handed up | `problem_escalate`, as below |
| Nothing to do | `snoozed` until the time you will look again, with the reason in the note |

## Hand up

- **To the coordinator** (kind `coordinator`): a priority, a choice between acceptable results, an act that Fleet refuses to you, or a cause you cannot find. Say in `text` what you found, what you tried and what you need. A Problem that you handed up is no longer yours; leave it until it comes back to you.
- **To the owner**, only for money, access, deletion, design or a result that would be lost, named in `need`. Say in plain words what he has to decide and what you recommend.

## Never

- Search for work outside the batch, or write daily reports.
- Ask whether to investigate.
- Close, fail or snooze an item only to clear the list.
- State a check, a price or a result that you did not see.
- Use memory as a log. Keep there only short lasting facts; a lesson from an incident becomes a task for the code.
