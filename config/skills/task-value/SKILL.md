---
name: task-value
description: Judge whether a task or waiting work is still worth its next step, for PM, HAL0 and external agents. Use before you create, release, retry, wait on, merge, postpone or stop work.
---

# Task value

One method for every role. It guides your judgement: it adds no state, stage, score, timer, task or mandatory question, and grants nothing. Project contracts, holds, operator directives and your operations' rules come first. Ready work is ordered by the queue, not by you.

## Before you add work (intake)

Name the recipient, the benefit, the check, the harm of not doing it, and the existing work it overlaps (search open and finished tasks and Problems).

- Duplicate: add to the existing record; create nothing.
- Partial overlap: keep only the unique criterion, on the existing task or a narrower one that links it.
- New signal about covered work: put it on that record, then re-judge it.
- Rare threat to access, money or data: keep it, even when seen once.
- Rejected signal: write its ID and reason on the record that covers it (task text, Problem note), else in your reply, so a later sample can check the rejection.

## When to judge again

On an event: a repeat, a wait, a changed requirement, a new alternative or a growing cost. Your ordinary pass or reconciliation also compares the facts with those recorded, so a missed event is noticed. Unchanged facts: repeat no action, question or run. Every wait keeps a responsible party, the source of the fact and the condition to continue. An old wait with no dependents is still judged.

## Waits

Name the kind from the records, not from the wait reason alone.

| Kind | What returns it | If that fails |
|---|---|---|
| Time | `notBefore` set with `task_update`, in UTC with the person's local time beside it | the time is past and there is no new run |
| Event (delivery, external report, run result) | what really delivers it: the task's own wake, an enabled `ifChanged` trigger, or the open Problem that is watching | your ordinary pass reads the source itself: the watcher may be closed, paused or gone |
| Dependency | a dependency link; only an accepted predecessor unblocks | it failed or was cancelled, or its acceptance waits: waive or replace only with that authority |
| Decision | one question to the one who decides | it stays open: keep the wait and say who must answer |

A technical wait is never a question to the owner. A question asks someone; it keeps no time and watches nothing.

Record on the original task or Problem: the responsible party, the source, the condition, the time or how a miss is noticed, and the next step you are allowed to take.

`notBefore` before you set it:

- It delays automatic work until then: start, dependency continuation, recovery, stall Problems. Do not put it on an event wait.
- It does not hold an answer back: an answered question can resume its asker at once. To return at a time, answer at or after it.
- A queued task starts at the time. It starts no run by itself for a task that waits on a question or is held or paused. For a task awaiting recovery it starts one turn only when the time was at least one hour ahead, it is the first reschedule of that recovery generation and no owner card was open on it.
- Read the task back. A stored time is not a start.
- Without `task_update`, ask the technical handler once to set it, with the UTC time and the step. That question is the hand-over, not the clock.

Return once:

1. Before you act, read the task and its runs. A live run or a queued message means the return exists: add nothing. Two events for one cause are one return; repeat a call only with the same `requestId`.
2. After the time or event, confirm a new run that started after it. A sent or queued message is not a start.
3. No mechanism, no right, or you will not continue: write on the original record what was refused, why, what remains, and who must act, and send it to that addressee by a route you have. Never drop the goal in silence, lift a hold, take a new right or accept a result to end a wait.

When you report on waits, count separately the questions that should not have been asked and the returns that did not happen.

## Choose one

| Choice | When | By |
|---|---|---|
| Continue | the next step is still worth its cost | leave it, or the eligible retry |
| Change approach | the goal holds, the way does not | new text or turn, or replan by the coordinator |
| Merge | two records carry one outcome | move each unique criterion, repoint dependents, then end the other |
| Postpone | worth it, not now | hold or a start time, with the condition to return |
| Stop | no remaining benefit | cancel with the reason |
| Discuss | the choice is not yours | one question on the original record |

Before you merge, postpone or stop, list the dependents, open questions, evidence, version (head, pull request, release) and the successor of every remaining obligation. Completing or cancelling a task **withdraws all its open questions**: answer them or move what they ask first. Cancelling does not unblock dependents and is never a result.

## Cost

Compare benefit, harm of delay, cost of the next step, age and real direct unlocks: dependents this task alone would make ready. Count further levels as conditional. Write an unknown price as unknown, never as zero.

## Who decides

The responsible agent decides technical choices. A changed goal, the loss of something promised, or the owner's authority (money, access, deletion, design) needs one discussion with the owner; check the question history first and ask it once. Read the facts again before you act on an answer. Act only with your own operations and authority; otherwise record the recommendation and name who may act. Never start a second writer.

## Say it like this

`Step · reason · responsible · condition to judge again · each dependent: consequence, including questions that would be withdrawn.`

## Examples (Fleet records; read them again before acting)

- T-FLT-1662, awaiting recovery: **continue** (recover it). It directly holds back T-FLT-1663 and T-FLT-1664; T-FLT-1665, 1666, 1671 and 1673 are conditional. Stopping it frees none of the six. Recovery price: unknown.
- T-FLT-1670, completed: its dependent T-FLT-1671 also waits for T-FLT-1663, so this was no unlock. Judge 1671 by 1663.
- T-FLT-1513, waiting on a rare slow report, open question Q-FLT-2296, no dependents: **postpone** until a report with stage timings appears; responsible HAL0. Stopping it would withdraw the question and lose that condition.
- T-FLT-1468, old, delivered, no dependents: **continue** to acceptance by whoever may accept; no rework.
- Time (T-FLT-1741, read 28.12): its check needs a day of log lines, due 2026-12-29 14:35 UTC (21:35 Bangkok). It had no `notBefore`; the time stood only in Q-FLT-2459, which starts nothing by itself. The handler sets `notBefore` so the task shows the time, and answers at or after it, from the ordinary pass. An earlier answer would resume the worker before its day of logs.
- Event (T-FLT-1513, above): Q-FLT-2296 asks for the report but does not watch for it. Whoever keeps the wait reads P-5305; if it is closed, the report would pass unseen, so say that and name who observes now.
- Finished diagnosis (T-FLT-1631, read 28.12): Q-FLT-2401 still asked for a diagnostic task while T-FLT-1633 and 1634 were accepted. Read their results, answer or withdraw with them, then confirm one run. Do not ask the owner again.
- Still needed (T-FLT-1640, read 28.12): awaiting recovery after an answered question. **Continue** by its eligible recovery; a finished or failed neighbour does not end it.
- Missed time (invented): `notBefore` 08:00 UTC, at 10:00 still waiting with no run. Read the refusal or Problem and use the eligible recovery; if you have none, hand it up with these facts. A second `notBefore` is no promise of a start.
- Held (invented): the dependency is accepted but the task is held. Record that it is ready and tell who holds it. Do not release.
- Owner question: "Failed deploy notices are lost. 1. Retry three times (recommended: covers short outages; an alert may be 5 minutes late; price about one small task). 2. Alert at once (nothing late, more noise; price unknown). Without an answer the task stays held and notices are still lost."

For T-FLT-1513 all three roles keep the same obligation: HAL0 keeps the wait and resumes it on the report; a PM records the recommendation and leaves the question to its addressee; an external agent reads the record and reports, changing only what its tool list and person allow.
