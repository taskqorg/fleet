---
name: fplan
description: Agreement round (fplan, «Согласование») with the owner before work starts, and its accepted points as binding acceptance. Use when the owner asks for fplan or a round, when a task with a user-visible change or several reasonable ways reaches intake, or when a task body carries acceptance items from a round.
---

# fplan

The rule is [Agreement round (fplan)](https://github.com/taskqorg/specq/blob/4fbf1cf61d44900824dc6caa5ca7f23949281dcb/engineering/task-planning.md#agreement-round-fplan) in specq at the commit pinned in `AGENTS.md`; read it from `$FLEET_INPUT_DIR/context-sources/` when staged there. Follow it; this file adds only where the round lives in Fleet.

- PM: hold the draft task through the round ([pm-tasks](../pm-tasks/SKILL.md)) with the hold reason `fplan`: `task_create {held: true, holdReason: "fplan"}`, or `task_hold {reason: "fplan"}`. It is released like any other hold, by anyone who can control the task; never use this reason for another wait (an agency's consent is an ordinary hold or a `Depends on` task).
- Store the round on the task: save its points, options and the owner's answers as an artifact (`artifact_save`) or as a task `question_ask` (`artifact_save` needs a task-bound execution; in a conversation without a task use `question_ask` with the task's `taskId`), and put its id in `expectedOutcome`. A round that lives only in chat is not a round to link.
- After `реализуй` / `implement`, write the accepted proposals into `expectedOutcome` as numbered acceptance items with the link to that stored round, then release the task.
- For Fleet, an acceptance item that asks for a test follows [the test rule](../../../fleet.md#tests).
- Worker: the acceptance items are the task's acceptance. A needed departure from one is a blocking `question_ask`, never a silent change.
- Review: [code-review](../code-review/SKILL.md) checks the result against them.
