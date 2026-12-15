---
name: fplan
description: Agreement round (fplan, «Согласование») with the owner before work starts, and its accepted points as binding acceptance. Use when the owner asks for fplan or a round, when a task with a user-visible change or several reasonable ways reaches intake, or when a task body carries acceptance items from a round.
---

# fplan

The rule is [Agreement round (fplan)](https://github.com/taskqorg/specq/blob/99b735d52fbd65d578859e8068a02de6775efc71/engineering/task-planning.md#agreement-round-fplan) in specq at the commit pinned in `AGENTS.md`; read it from `$FLEET_INPUT_DIR/context-sources/` when staged there. Follow it; this file adds only where the round lives in Fleet.

- PM: hold the draft task through the round ([pm-tasks](../pm-tasks/SKILL.md)). After `реализуй` / `implement`, write the accepted proposals into the task's `expectedOutcome` as numbered acceptance items with a link to the round, then release it.
- Worker: the acceptance items are the task's acceptance. A needed departure from one is a blocking `question_ask`, never a silent change.
- Review: [code-review](../code-review/SKILL.md) checks the result against them.
