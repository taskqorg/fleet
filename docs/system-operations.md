# System operations

Human interfaces, pipelines and agents use the [shared core](../fleet.md#principles) within their permissions. This contract defines operation groups and interaction semantics, not API names or transport.

Agents choose operations according to their assignment and instructions. The groups below are capabilities, not a prescribed sequence. Expose relevant tools through supported harness integrations, including MCP, without requiring every tool call to become a task or pipeline.

## Operation groups

| Group | Operations |
|---|---|
| Projects and tasks | Create, read and update projects and tasks; set dependencies and priorities. |
| Execution | Launch agents or pipelines, observe state, request stop or continuation. |
| Handoff | Prepare context, select a successor and transfer work and working area access. |
| Communication | Send messages, ask questions, answer and deliver results. |
| Project publishing | Inspect publishing capabilities and status; publish draft PRs/MRs, record exact-SHA code reviews, mark ready, and request or cancel provider merge. |
| Environments and resources | Register execution hosts and environments, inspect capacity, allocate working areas, steer placement and harness use, adjust concurrency and release resources. |
| Catalogue and history | Discover methods and recommendations; retrieve results, history and telemetry. |
| Configuration and access | Manage agent configurations, skills, pipeline definitions, connections and grants within role permissions. |
| Experiments and improvement | Create experiments from recorded work, compare variants, write assessments, set recommendations and apply selected improvements under project rules. |

## Method contracts

### Data access

Provide scoped search, summaries and detail retrieval for project context, configuration, methods, current work, results, history, resources and measurements. Return relevant facts with source references and explicit missing data; allow drill-down without loading whole histories or navigating human pages. Read-only queries do not initiate work or change configuration.

Keep queries and action tools connected through the same object identities. An agent can find a method, invoke it, inspect the run and compare its results without separate copies of system state. No particular MCP server layout is required.

### Action outcomes

Define each method's authorized callers, inputs, outputs, state changes and how its outcome can be checked after lost contact.

The [shared execution contract](execution-contract.md) defines start, observation, input delivery, interruption and outcome collection across interactive work, autonomous assignments and experiments.

[Orchestration](orchestration.md) coordinates delegation, dependencies and continuation without requiring an active caller session.

Commands report acceptance separately from work starting and results becoming available. A lost response does not authorize duplicate work; callers must be able to determine the original operation's outcome.

### Project publishing

The unified publishing contract replaces `session_deliver` with `publishing_*` coordinator operations (`publishing_capabilities`, `publishing_status`, `publishing_publish_draft`, `publishing_record_code_review`, `publishing_mark_ready`, `publishing_request_merge`, `publishing_cancel_merge_request`) and the `project-publishing` host MCP tools (`capabilities`, `publish_draft`, `status`, `record_code_review`, `mark_ready`, `request_merge`, `cancel_merge_request`), while retaining `project-forge.*` as additive compatibility aliases.

All publishing operations preserve repository, branch, host and profile authority across GitHub pull requests and GitLab merge requests (including self-hosted GitLab). Mutating operations accept `requestId` for idempotency, `sourceExecutionId` for provenance, and `expectedHeadSha` to fence against concurrent head movement. Unknown outcomes require inspecting `publishing_status` or `status` before retrying. Git access, read-only provider facts, publication actions, release and host landing remain distinct.

## Agent communication

An independently delegated assignment is tracked as a task or step. Ordinary conversation and actions within an existing assignment do not require separate tasks; retain them in session and execution history.

A question requires an answer and may block continuation. A notification reports an event without requiring an answer. The [addressee](../fleet.md#work-management) determines who sees a question first. A missing prerequisite goes into the task's wait reason or its existing Problem.

Agents use available requirements and decide within their assignment and authority. Route unresolved questions to a configured agent or person; technical versus product subject alone does not determine authority. Agent assistance may retrieve context, propose options or answer within delegated authority.

A question for a secret (an API key) collects the value in a field the answer path never sees; the asking agent receives only a reference to the stored secret ([key requests](designs/fleet-connections.md#2-keys)).

Keep one question and answer across session, task and attention views. Wait only on affected work. Routing and continuation do not require an open conversation window or a continuously running PM.

Retain messages, questions, answers and results with their associated work where applicable. Make them available after reconnection under the same access rules as the underlying data.

Provide the context needed to act and access to further detail. Communication supports the [handoff contract](execution-continuity.md#continuation-and-handoff); delivery alone does not establish that work started or completed.

### Asking questions

- Native `question_ask` uses the asking execution and its current project grants. A structured decision in a task-bound execution uses that task. Omit `taskId` or supply the matching ID. For a decision on another task, use its authorized task handoff. Set `addressedTo` to the email of an authorized Fleet person with project access. Omit `addressedTo` or leave it empty to use default routing. For a bot or machine task director, Fleet routes to the bot's human director with project write access when it can resolve one. All other default decisions go to the Fleet owner. An unsealed design choice routes directly to the Fleet owner. Selecting a draft follows the [Fleet design approval policy](design-system/README.md#unsealed-owner-selection).
- A received HTTP 400 validation refusal ends that submission. Apply the reported correction before sending a new request with a new `requestId`. If the prerequisite is unavailable, stop submitting and report it through the authorized task or project handoff. If delivery is unconfirmed, follow the tool's receipt lookup or replay guidance using the original identity.
- Use an explicit `options` array of distinct, nonblank answer values for a multiple-choice `ask` or a plain `question_ask`. Fleet preserves the order and values for quick selection when the question reaches PilotQ or Web. Use `choice.options` for a structured product decision through `question_ask`.
- Without a cause reference, a task-bound `question_ask` or ordinary `problem_escalate` references the oldest open agent question or operator decision for that task with the same [launch scope](contracts/task-lifecycle.md#recovery-and-reconciliation) before creating another decision. A reply with `reused: true` identifies the existing question. Read it through `questions_list` and use the original question for any answer. Reuse adds no new request or escalation and leaves the question's text, options and answer authority intact.
- For a follow-up on the same cause, start the question text with `For Q-…,` using the existing question's display code. For a task-bound `ask`, `question_ask` or ordinary `problem_escalate`, that prefix identifies the cause when the referenced agent question or operator decision belongs to the same task and launch scope. A missing, withdrawn or out-of-scope reference fails without opening a question. An answered reference still returns the original question's identity and its recorded answer remains available on that question. Mentioning a question code elsewhere in the text leaves it as context.
- Without a reference, `ask` joins an open question on the same task and in the same launch scope when the text and ordered options match exactly. Fleet preserves the first question's kind, addressee and answer authority in every case. A reused `ask` returns the existing ID, code and addressee. Read a question from another session through the task's question list under the existing access rules.

### Owner actions

An owner-only operation requested through a question carries a typed `ownerAction`. The card states the target and effect and offers explicit buttons. The [question answer rule](designs/fleet-people-access.md#question-answer-authority) and the operation’s resource grant apply. Approval applies the stored parameters under the authenticated actor’s authority in the answer transaction. Fleet records the action, actor and related blocker in the audit journal. A refusal returns the operation's reason immediately and leaves both records open for retry. Replaying a committed approval returns the recorded answer.

`question_ask` supports `ownerAction: {kind: "promote_visual_impact", visualImpact: "visual", blockerQuestionId?: string}` for the asking execution's Fleet task. To link an originating technical blocker, it must be open on the same task and the requester needs the blocker’s recipient grant or Fleet owner authority. Fleet derives the action text from the target task and declaration. Use answer `Promote to full design` to apply the operation or `Decline` to decline it. Approving uses the existing post-writer promotion checks, retires earlier writers and closes the linked blocker with an audit reason. Declining records the answer and leaves the technical blocker available for another resolution. A separate question can request promotion without an originating blocker. A typed action is distinct from ordinary decisions and reuses only the same target and parameters.

Sealed and unsealed design selection, task-stall decisions, delivery authority, resource access, project apps, machine-grant enrollment, Lab ratings and budget approvals bind their effects to their resource. These have dedicated operations or cards that already bind their inputs. Secret collection, subscription authorization, people and connection administration, bot duty, subscription ownership and removal, Telegram links for other people, project access revocation, CI grants, spending-limit changes and privileged Lab overrides keep their own input and authority boundaries. Each additional question action needs a specific typed contract and an operation that can apply its durable effect in the answer transaction.

### Answering questions

- `reply {questionId, answer}` takes the `id` of an `agent_question`. Read it with `questions {sessionId, state: "open"}` in the asking session. For a host agent, omitting `sessionId` lists its current session. A task-linked `agent_question` uses the same rule. Use the question record ID, distinct from its display code, the task ID, the execution ID and the session ID.
- A host agent can reply in its own session or one it started. A bot can also reply in sessions owned by that bot or sessions attached to tasks it created or manages. The coordinator checks the session recorded on the question. An unknown, hidden or other-kind question ID returns `404`. If the question and its session are visible but the session is outside this scope, Fleet returns `403 Session belongs to another agent`. Answering still requires the question kind’s authority checks.
- For a visible task or project question, including an `operator_decision`, read `questions_list {questionId}` for a known question or `questions_list {projectIds: ["<project-id>"]}` for a project's questions. Use [`question_history` with project selection](designs/fleet-pm-agent.md#2-scope-and-focus) for project decision and key-request history. An agent can use `questions_answer {questionId, answer}` if the tool is available and its existing grant and delegation authorize the answer. The same conditions apply to agent questions outside the `reply` session scope. The configured addressee controls routing. The [question answer rule](designs/fleet-people-access.md#question-answer-authority) controls who can decide. An agent reads an answer to its own `ask` with `ask {resume: questionId}`.
- Answer eligibility reflects the read at that moment. If `questions_answer` returns `409 Question already answered differently`, Fleet has kept the first recorded answer. Stop submitting answers for that question. Read `questions_list {questionId}` without an open-state filter and use the stored answer as the outcome. If the record or answer is unavailable to the caller, report that the winning answer could not be verified.

## Event-initiated work

Configured events may invoke the same operations as people and agents, within granted authority. Retain the source event with the work. An alert may initiate investigation; it does not establish a defect or authorize remediation. Use project rules to continue automatically or request a decision.
