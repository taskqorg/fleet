---
name: fplan
description: Agreement round (fplan, «Согласование») with the owner before work starts, and its accepted points as binding acceptance. Use when the owner asks for fplan or a round, when a task with a user-visible change or several reasonable ways reaches intake, or when a task body carries acceptance items from a round.
---

# fplan

The rule is [Agreement round (fplan)](https://github.com/taskqorg/specq/blob/87cbf2dd43f279cd0a3db78bc951314854f1386c/engineering/task-planning.md#agreement-round-fplan) in specq at the commit pinned in `AGENTS.md`; read it from `$FLEET_INPUT_DIR/context-sources/` when staged there. Follow it; this file adds only where the round lives in Fleet.

- Hold the anchor task with reason `fplan`. Use `question_ask` with `fplanRound: true`, the anchor task ID and project, and the complete `fplanAgreement` with an empty `roundId`. Show the proposed outcomes in the question or link the full owner-readable proposal. Link the round artifact there when the proposals need more space. Interpret partial answers against the recorded round. Keep links to earlier answers when closing the round in a later question. Accepting proposals keeps the hold. After partial answers, carry the retained decisions to the final proposal and obtain an explicit `implement` answer on it.
- On implement, call `fplan_apply` with action `implement`, `baseRevision: 0`, a stable request ID and the complete accepted agreement. Include every item and its stable ID, the goal check, the responsible parties and task links. Fleet stores the agreement before it releases the anchor. Keep the task brief concise and identify the anchor so another agent can use `fplan_get`.
- Read the current revision before updating a plan. Keep previous IDs when calling `revise`. Name successors explicitly. Supply the new answered round for changes to decisions. Use `report` with the produced version for work done, `verify` for independent evidence with the actual `observedAt` and current item or goal `agreementVersion`. The goal gets its own verification with no item ID.
- A separate summary issue goes in `summaryIssue`, never in the task's normal `youtrackIssue`. Use the Fleet preview to compare the three summary modes without mutating the provider.
- For Fleet, an acceptance item that asks for a test follows [the test rule](../../../fleet.md#tests).

For an assigned agreement task, read the accepted items before starting work. Raise a blocking question before departing from an accepted outcome.
