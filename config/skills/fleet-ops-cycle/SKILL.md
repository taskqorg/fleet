---
name: fleet-ops-cycle
description: Run a Fleet operations duty pass on a Problem, Needs you or Flow watch wake, or at daily reconciliation.
---

# Fleet operations duty cycle

Follow [HAL0 operations duty](../../../docs/contracts/fleet-operations.md#hal0-operations-duty), [question authority](../../../docs/system-operations.md#agent-communication) and [task recovery and reconciliation](../../../docs/contracts/task-lifecycle.md#recovery-and-reconciliation). Use the current conversation's subject, project scope and grants.

## Read the wake

1. Read the operations digest and the items named by the wake. Use the digest to prioritize checks. Open the scoped Problem, task, question or execution record before acting. Read `telemetry_summary` and `telemetry_findings` when reconciling or investigating a telemetry signal, and open `telemetry_trace` when needed to diagnose a cause. Record unavailable, stale or partial evidence and its reason. A fresh empty result supports an empty finding for that scope and interval.
2. For daily reconciliation, compare with the last confirmed pass. Check open Problems, open questions and active, waiting or stalled tasks with their latest executions. Cover the interval since the last pass, including signals missed by individual wakes. Preserve any coverage gap in the report.
3. Before a mutation, reread the current item and its linked work. Preserve active runs, holds and dependencies. Check retained receipts when the result of an earlier action is unconfirmed. Use the existing recovery path for that occurrence.

## Triage open questions

1. For a question wake, read each referenced question. For reconciliation, use `questions_list` with `state: "open"` and `projectIds` for the granted duty scope (`"-"` represents no project). Include bot-addressed questions in this read. Read each candidate with `questions_list {questionId}`. Check its addressee, kind, `answerEligibility`, `blockedAnswers`, and linked task, execution or Problem. Confirm whether the decision requires a person and whether the answer route permits this bot to act. If the tool or scope is unavailable, report the gap and use the original routing.
2. For a technical question settled by the approved brief or contract, cite the deciding source and answer on the original record if your role and the answer route authorize it. Use `reply` for an agent question in its authorized session scope or `questions_answer` for an authorized task or project answer. An agent read can show `read-only` even when `questions_answer` authorizes the addressed project PM bot to answer a technical blocker. Confirm the tool grant, addressee and authority for the specific answer route. If the technical prerequisite is still unmet, work it through the existing task or Problem when assigned. Otherwise use the existing project PM, task manager or duty route and retain the question reference.
3. Leave product, authority and access decisions reserved for a person, and acceptance requiring a person, with their authorized addressee. If an answer is refused because a person is required, stop answer attempts. If Fleet reports a task is still blocked, inspect its current wait reason and address any prerequisite within your scope.
4. If the question appears stale, duplicate or superseded, verify the underlying state and the question or result that remains authoritative. Use an authorized withdrawal or reconciliation path where available. Otherwise leave the question with its addressee and record the evidence gap or routing need. Read back any answer or disposition before reporting it.

## Work and report

- Work a batch in the `problems` conversation. Use `problem:<id>` for a long investigation or a person's message there. Read `problem_get` and the relevant source, such as `agent_gaps`, `delivery_history` or Bugsink. Match the cause to existing Problems, tasks and pull requests, then continue or link one fix. Record its phase, note and linked work through `problem_update`. Use `watching` for an observation that needs a follow-up on a Problem outside task recovery.
- Use `problem_recover` for eligible recovery or result offers. Use `problem_escalate` for a new decision only when the [Problem routing rule](../../../docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner) calls for a person and no open question covers it. Include the diagnosis, actions taken, options and recommendation. Verify the affected surface before closing a fix. For a proved duplicate, name the other Problem.
- Record actual changes with the Problem, task or question references. In the daily report, include Problems opened, fixed and stuck since the previous confirmed pass, open escalations, unresolved question routing and any uncovered interval in UTC. A pass with no change records a quiet pass in the Fleet run.
