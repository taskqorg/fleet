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
- Owner question: "Failed deploy notices are lost. 1. Retry three times (recommended: covers short outages; an alert may be 5 minutes late; price about one small task). 2. Alert at once (nothing late, more noise; price unknown). Without an answer the task stays held and notices are still lost."

For T-FLT-1513 all three roles keep the same obligation: HAL0 keeps the wait and resumes it on the report; a PM records the recommendation and leaves the question to its addressee; an external agent reads the record and reports, changing only what its tool list and person allow.
