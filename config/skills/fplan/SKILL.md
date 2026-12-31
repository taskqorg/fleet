---
name: fplan
description: Agreement round (fplan, «Согласование») with the owner before work starts, and its accepted points as binding acceptance. Use when the owner asks for fplan or a round, when a task with a user-visible change or several reasonable ways reaches intake, or when a task body carries acceptance items from a round.
---

# fplan

The rule is [Agreement round (fplan)](https://github.com/taskqorg/specq/blob/c452ba0005b3924aebe2d708cb07da9c7b04e5d0/engineering/task-planning.md#agreement-round-fplan) in specq at the commit pinned in `AGENTS.md`; read it from `$FLEET_INPUT_DIR/context-sources/` when staged there. Follow it; this file adds only where the round lives in Fleet.

- Hold the anchor task with reason `fplan`. Use `question_ask` with `fplanRound: true`, the anchor task ID and project, and the complete `fplanAgreement` with an empty `roundId`. Show the proposed outcomes in the question or link the full owner-readable proposal. Link the round artifact there when the proposals need more space. Keep links to earlier answers in the final question. Use the [shared reply and approval rules](https://github.com/taskqorg/specq/blob/c452ba0005b3924aebe2d708cb07da9c7b04e5d0/engineering/task-planning.md#approved-revision).
- Interpret the stored owner answer using the shared reply rules. When it approves starting work, call `fplan_apply` with action `implement`, `baseRevision: 0`, a stable request ID and the complete accepted agreement. Include every item and its stable ID, the goal check, the responsible parties, named verifier or verifier role for each item, and task links. Fleet stores the agreement before it releases the anchor. Put the applicable item IDs and the Fleet anchor link in each held work task before releasing it.
- Open the revision with `fplan_get {taskId}` using the exact anchor or linked task UUID. For a visible code such as `T-FLT-42`, call granted `entity_resolve {code}` and copy the `id` from the type `T` result. A granted `task_page` row or `search` task hit can also supply the UUID. If lookup is unavailable, use the bound task UUID when that is the task you need to read, or report which lookup is missing.
- Read the current revision before updating a plan. Keep previous IDs when calling `revise`. Name successors explicitly. Supply the new answered round for changes to decisions. Use `report` with the produced version for work done, `verify` for independent evidence with the actual `observedAt` and current item or goal `agreementVersion`. The goal gets its own verification with no item ID.
- A separate summary issue goes in `summaryIssue`, never in the task's normal `youtrackIssue`. Use the Fleet preview to compare the three summary modes without mutating the provider.
- For Fleet, an acceptance item that asks for a test follows [the test rule](../../../fleet.md#tests).

For an assigned agreement task, read the accepted items before starting work. Raise a blocking question before departing from an accepted outcome.
