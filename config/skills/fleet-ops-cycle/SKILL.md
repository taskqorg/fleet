---
name: fleet-ops-cycle
description: The Fleet operations duty pass (HAL0). Use it on every wake with Problems, stalled tasks or questions addressed to the bot.
---

# Fleet operations pass

The wake brings the stalled tasks and critical Problems first, then the questions to you, then the other Problems. Each Problem has a dossier and the result of the run it waited for. Work the whole batch here. Open a Problem's own conversation (`problem_talk`) only for a long investigation.

Each batch starts without memory of the last one. Fleet retains owner decisions on the Problem. Put other facts that the next batch needs into the Problem's `note` and `work`.

## Operator directive

A temporary operator directive in your instructions comes before this skill, also before its rule to create and release a task for a Problem. Where it limits an act, record the item as the directive allows and hand up what it blocks. When your instructions say the directive has ended, follow this skill again.

## Read a GitHub pull request

Before the first `pull_get` in a pass, load the GitHub connection tool's input schema. For a direct Claude call, use `ToolSearch` with `query: "select:mcp__github__pull_get"` even if you already searched for Fleet operations. When calling through Code Mode, first read the `pull_get` entry from `conn["github"].$tools()`. Use the loaded schema, with the owner and bare repository name in separate fields. If the tool or schema is unavailable, report the gap for that read.

## Read files and contracts

Before the first `file_at` in each pass, load its granted input schema. For a direct Claude call, use `ToolSearch` with `query: "select:mcp__github__file_at"`. For a direct call in another harness, read the GitHub tool's own definition. In Code Mode, read the `file_at` entry from `conn["github"].$tools()`. Report an unavailable tool or schema for that read.

For an allowed config JSON such as `config/tool-pins.json`, resolve the revision before calling. For a merged Fleet PR, read its `mergeSha` from `delivery_history` with that PR number. For a proposed PR head, read `head.sha` and `head.repo` from `pull_get`. Use the repository that contains the commit and check that `ref` is exactly 40 lowercase hexadecimal characters. If the exact revision is unavailable, report the missing evidence.

For contracts such as `fleet.md`, nested config such as agent profiles, and other paths outside the schema, read supported Fleet records or resolved source context. Use `project_context` for project settings and context files it includes, and the Problem's linked task or decision for recorded requirements. Use the applicable resolved source and revision when the text is supplied in the execution context. If these sources do not supply the needed file or decision, report which source and revision are missing in the Problem's note.

## Work an item

1. Treat items with one cause as one. Before you create, retry, wait on, merge or end work, judge it by [task-value](../task-value/SKILL.md).
2. Read the dossier. Read the record itself (`problem_get`, `task_get`, `questions_list`) before you change anything: the dossier is as old as the wake. Read state through Fleet operations, not through SQL, and copy IDs from the replies. Read `problem_get.decision` even when there is no active `questionId`.
3. Settle it:
   - **Problem.** Find the cause in the evidence. If an open task or pull request already fixes it, link that. If not, read what was merged and released since the Problem opened (`delivery_history`) and measure the signal again (a slow page: `db_explain`). If it is repaired, set `watching`. Otherwise [create and release one repair task](#create-and-release-a-repair) with the cause and your measurements; Fleet starts it. Its goal is the repair, which the worker can show before the merge. The time after the release is yours: when the task is done, set `watching`. The worker has no `db_explain` or `telemetry_trace`: never ask it to use them.
   - **Stalled task.** Apply the `problem_get` action that brings the work on, with `problem_recover`. Eligible means allowed, not right. Use `fail` only for work that ended without a usable result, never because it is the only eligible action. If no action brings the work on, hand the Problem up. Do not repeat what was already tried without new evidence. When a required check is unproven, retry it on an eligible host or link a repair if you can supply the evidence. Otherwise hand the Problem up once with the missing check and the next step. Leave the task open.
   - **Telemetry live check (`unavailable_evidence` / `needs_repair`).** Use this path only when `problem_get` has no `eligible` `problem_recover` action, `retry` is `needs_repair` with `unavailable_evidence`, and the missing prerequisite is read-only Fleet telemetry (`telemetry_query`, `telemetry_trace`, system spans) that `coding-worker` lacks by rule. Do not use it for browser or visual checks, required originals, human acceptance, missing host tools or OS capabilities, uninstalled or rolled-back releases, or tasks held by a Hold. Never retry `coding-worker`, create a duplicate telemetry-access repair task, lift a Hold, ask for new grants, bypass verification, or modify the task or live records:
     1. Read `task_get` to check the exact original `liveCheck` criterion, expected outcome, and retained delivery proof. Confirm the merged PR, installed version, and installation time (`delivery_history`, `hosts_list`, `delivery_status`). If the release is not confirmed installed, mismatches the PR, or rolled back, record the gap in `note` and hand up via `problem_escalate` (`kind: "coordinator"`).
     2. Run your own read-only telemetry check (`telemetry_query`, `telemetry_trace`) over natural post-install traffic without generating traffic or load. Because `telemetry_query` returns spans whose interval overlaps `[from, to)`, exclude any span or bucket whose start time precedes installation before counting sample size and metrics. Compare sample size, workload comparability, and every metric against the original criterion.
     3. Check whether `task_live_check_attach` is in your granted operations and permitted by contract (project write access, not viewer, confirmed installed delivery, non-visual check; it never bypasses visual evidence, required originals, or human acceptance).
     4. Record the outcome:
        - **Comparable sample meets the criterion:** if `task_live_check_attach` is available, call it with `taskId`, `observed` (window, sample size, comparability, measured values vs criterion), `checkedAt` (RFC 3339 at or after installation time, not in the future), `installedVersion`, `outcome: "affirmative"`, and `complete: true`. Read back `task_get` and `problem_get` after reconciliation: if Fleet already closed the Problem, stop without calling `problem_update` (`409` on a closed Problem); if it stays open, never call `problem_update` with `close` on a stall Problem (`409`: Fleet clears stalls itself), record the readback in `note`, and if no eligible `problem_recover` action remains hand up once via `problem_escalate` (`kind: "coordinator"`, omitting `need` and `options`). If `task_live_check_attach` is unavailable or refused (`403`/`409`), do not fabricate a pass or retry; record the installed version, measurements, and refusal in `note` and hand up once via `problem_escalate` (`kind: "coordinator"`, omitting `need` and `options`) naming the next authorized step.
        - **Incomplete or non-comparable sample:** never record `affirmative` or `complete: true`, never generate traffic, never repeat identical queries or open another repair task, and do not set `watching` or `snoozed` (refused on task-recovery/stall Problems). Record the installed version, observed window, sample size, why comparability is unmet, and one verifiable conditional next step (the natural-load condition or window to re-check) in `problem_update` (`note`), optionally attach raw non-counting evidence once for that window (`task_live_check_attach` with `outcome: "partial"`, `complete: false`), and hand up once via `problem_escalate` (`kind: "coordinator"`, omitting `need` and `options`) with the summary and conditional next step in `text`.
        - **Comparable sample fails or shows regression:** record the observed failure (`task_live_check_attach` with `outcome: "failed"`, `complete: true` if available, plus `problem_update` `note`) and link an existing fix or [create and release one repair](#create-and-release-a-repair) with the cause and measurements (or hand up to `coordinator` if blocked).
   - **Merged or installed change that is not proven yet** because it waits for its installation, or its check lacks something other than Fleet telemetry (a site, a browser, a test session). Do not fail or cancel the task. If you may supply the item, [start one linked repair](#create-and-release-a-repair) (`task_create` with `blocksTaskId` and `deliveryRepair: true`). Otherwise hand the Problem up once (`problem_escalate`, `kind: "coordinator"`) and name in `text` each missing item and whether the change is installed.
   - **Question.** Answer it with `questions_answer` when an approved task text, contract or decision settles it, and name that source. If the question exists only because of a Fleet defect, link the fix and withdraw it with `questions_withdraw`. A question that you leave open after two passes goes to the coordinator.

## Create and release a repair

1. At intake, read the repair's required work and proof. When they explicitly require a temporary PostgreSQL fixture for a Fleet task, include `"postgresql-fixture"` in `completionRequirements.requiredCapabilities` alongside any other required capabilities in `task_create`. Keep `completionRequirements.visualImpact` in the same object. SQL keywords, optional examples and old reports alone do not establish a requirement.
2. Check the `task_create` reply for the intended task and its held state (`state: "paused"`, `pauseReason: "held"`). When the fixture is mandatory, confirm that the returned `completionRequirements.requiredCapabilities` contains `"postgresql-fixture"`. Use `task_get` if the reply does not settle those facts. If the capability is missing and you may update the held task, call `task_update` with only `taskId` and `completionRequirements: {requiredCapabilities: ["postgresql-fixture"]}`. This adds the capability while preserving the hold and other requirements. Read back with `task_get` to confirm the hold and corrected requirements before release.
3. Call `task_release` only after those checks and when the existing hold permits release. If you cannot confirm or correct the required declaration, leave the hold in place and hand up the gap through the existing coordinator route. When the need is first discovered after start, the worker uses the existing technical `question_ask` with `resumePlacement: "postgresql_fixture"` before starting the fixture, naming the check and the evidence still due. Follow [execution and dispatch](../../../docs/contracts/execution-and-dispatch.md#readiness-and-placement) for placement and handoff.

## End an item

Every item leaves the pass with one of these outcomes. A note alone is none.

| Outcome | How it is recorded |
|---|---|
| Done | `problem_update` with `close` and a `note` that says what was done: `fixed` after you saw the affected surface work, or `duplicate` with the other Problem; an applied `problem_recover`; an answered or withdrawn question |
| Waiting | an open task in `work`, or the executionId of a run that you started and that is not over (also while no host has it); `watching`; or `snoozed` with a time while an open question, task or run lasts |
| Handed up | `problem_escalate`, as below |
| Nothing to do | `problem_update` with `close: nothing-to-do` and the reason in `note`. If the answer has `stillOpen`, the rule still measures this: your finding is saved, and Fleet closes the Problem 30 minutes after the last reading over the limit. Do not close it again |

A Problem with your run in `work` comes back with the result when that run ends. Name a repair in `work`: Fleet does not see one that is named only in `note`, and does not wake you when it fails. The Problem's own task, a paused task, a run that you did not start and a pull request without a task are nothing to wait for in `work`: recover the task, link an open one or hand the Problem up. A live run of a recovery Problem's own task counts by itself, named in `work` or not: do not hand the Problem up for it. If a call answers that your run is over (409), stop.

## Hand up

First do what you may do yourself:

- repeat a check or a run: `task_delivery_check_request`, `problem_recover` with `retry` or `request_review_again`, or a message to the task's conversation;
- choose another host: `task_retry` with `avoidHost` for a failed task, or `session_start` with `hostId`;
- [create and release one linked repair](#create-and-release-a-repair), then name the task in `work`;
- hand the work to another agent: `session_start` for the task, then name its run in `work`.

Then read what you can read yourself: the linked task's state, the last event, whether it repeated, the measurement. Close an old Problem that had no new event for a week and shows no harm, and name the gap in `note`; access, money, deletion, design or a lost result still goes up. Hand up one clear question with your recommendation.

- **To the coordinator** (kind `coordinator`), which is the MASTER session: a priority, a choice between acceptable results, an act that Fleet refuses to you, or a cause you cannot find. Say in `text` what you found and tried. Hand a Problem up once. Until `held.by` names somebody else, you may go on with it by the four actions above; its end is MASTER's decision.
- **To the owner**, only for money, access, deletion, design or a result that would be lost, named in `need`. Use `decision` for an ordinary approval. Give the exact action, full target set, verified conditions and what each choice does. Use stable scope values so a later batch can recognize them. Keep using the specialized delivery and browser-access fields for those decisions.

## Continue an owner decision

Recheck the live state of every target and match the retained action, targets and conditions before acting. A refusal from the owner ends that action. An approval does not change your grants. Execute only the selected result, and split a group only when the selected option explicitly permits it. When readback confirms the one-time action finished, record its question code and `status: applied` in `problem_update.decisionSettlement` with the evidence in `note`. Read back each target after an unknown result or before any retry.

If Fleet or a provider refuses access, hand the Problem to the coordinator once. Give the original decision code, the observed refusal, each target's known state and the next authorized step. Use the same route for historical or legacy decisions whose scope or execution is uncertain. Withdraw a proved legacy duplicate only through `questions_withdraw` with the original decision code and proof of equivalence, within your existing authority. Withdrawn unanswered cards carry no decision.

## Never

- Search for work outside the batch, or write daily reports.
- Ask whether to investigate.
- Close or fail an item only to clear the list.
- State a check, a price or a result that you did not see.
- Use memory as a log. Keep there only short lasting facts; a lesson from an incident becomes a task for the code.
