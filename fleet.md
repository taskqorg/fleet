# Fleet

A system for performing work through agents across projects. This specification defines the target architecture, not implementation status.

## Principles

- **R1 Shared rules.** [specq](https://github.com/taskqorg/specq) governs engineering, design and documentation. [Fleet document governance](docs/designs/fleet-docs-governance.md) defines the project paths and document kinds.
- **R2 Shared core.** Every system operation is a tool over one core state; a data layer serves queries. Human interfaces, pipelines and agents use the same tools and data, each within its own permissions. Interfaces add no operations of their own.
- **R3 System requirements.** [Reliability, authority and resources](#system-requirements) apply to every block.
- **R4 Design depth.** Agree on each level's parts, responsibilities and relationships before detailing any part. Revisit earlier levels when needed. Existing product implementations and contracts are evidence to assess, not a template for Fleet's structure.
- **R5 Observability.** Instrument every system component and operation, including agents, tools and infrastructure. Retain queryable history for diagnosis, resource attribution and improvement under [observation and evaluation](#observation-and-evaluation).
- **R6 Minimal mechanisms.** Agents act through supplied instructions, context and tools, invoking pipelines when useful. Fleet provides execution control, data access and observable history for improvement. Structure only what it must coordinate and recover; domain workflows and methodologies remain configurable, not mandatory system stages.
- **R7 Agentic first.** Every new capability reaches agents first, as tools, data and queries over the shared core (R2). Its human interface follows, designed for convenience. When an agent path and a UI path compete, build the agent path first.

## Product purpose

Fleet exists to run, evaluate and compare harnesses, models and coordination methods in Lab, and turn proven ones into controlled, observable project capabilities across four connected stages:

- **Fast Lab evaluation:** benchmark models, harnesses, prompts and pipelines on curated use cases, real work cases and code benchmarks to establish repeatable quality, latency and cost evidence.
- **Proven method catalogue:** register workflows and methods with explicit lifecycle statuses (`experimental`, `recommended`, `deprecated`), usage conditions and project or system defaults.
- **Project and task accounting:** execute and track real tasks across connected projects, retaining full execution history, costs and metrics to diagnose problems and convert recurring failures into new Lab cases.
- **Controlled agent tools:** expose configured pipelines and recommended methods as agent-callable tools over the shared core so agents and operators run proven methods under Fleet authority and accounting.

## Operator interface

Deliver the operator and architect interfaces on the web first, across all projects. Later desktop applications for Windows, macOS and Linux reuse the web UI and shared operations. Follow the [delivery order](docs/designs/fleet-stack.md#delivery-order-and-change-cycles).

The navigation has seven sections (Home, Live, Conversations, Projects, Lab, Library, System); Bots are in Library for every signed-in person, and the owner also sees System › People. See [information architecture](docs/designs/fleet-ia-and-journeys.md#1-closed-information-architecture) for the full section map.

Chromium must be able to install each built workspace with its Fleet name and shared Fleet icon, launch its start URL standalone, and keep navigation between built workspaces in the installed window (manifest scope `/`). The page advertises the current workspace's manifest on direct entry and after in-app navigation, including browser Back and Forward.

Manifest requests include the existing sign-in credentials through Cloudflare Access; installation does not grant access or cache authenticated API data.

Conversation with a product manager (PM) is the primary way to discuss and assign work. A PM is an ordinary conversation in a chosen agent with role-specific instructions, tools and project access. Conversations may span related projects; they are not permanent project channels. Conversation has no separate request object.

- Projects and tasks: create and configure projects, describe work and set priorities.
- Execution: balance work and track progress.
- Spend: show cumulative spend on each Tasks and Projects list row, linking to its detail breakdown; a conversation shows its spend under Details only (OR-54).
- Decisions: answer questions that only a person can answer. Anomalies show passively with the bot that owns each; the person reacts by talking to that bot.
- Results: inspect what was done, where to find it, what was checked and what remains; accept work under project rules.

List spend reads one batch per page from current stored execution valuations, preserving visible attribution, separate currencies and bases, and unknown or partial coverage, and updates quietly in place while retaining the operator's list and last confirmed values.

Server-backed lists show progress when first opened or when an operator changes or retries the query. Live updates keep the current list interactive and apply confirmed changes in place. If the server cannot confirm the current list, show its freshness or failure and a recovery path. [List view behaviour](docs/design-system/patterns/list-view.md#loading-and-live-updates) and [read policy](docs/designs/fleet-data-foundation.md#live-read-policy) define the presentation and data paths.

## Architect interface

A web interface for a separate architect role. Configure and qualify the agents and facilities available to operators.

- Agents: manage configurations, harnesses and models.
- Skills and tools: manage available capabilities and their assignment to agents.
- Environments: prepare execution conditions.
- Resources: manage capacity, provider quotas and spending limits.
- Evaluation: test compatibility, benchmark configurations, rerun checks after changes and analyze retained history to improve projects, pipelines, skills, tools and infrastructure.
- Access: grant projects shared capabilities and connections, with quotas.

The [architect workflow](docs/designs/fleet-operator-app.md#architect-workflow) connects configuration, experiments, assessment and scoped recommendations.

Retain assessments as knowledge. Changing a recommendation is a separate architect action; comments and conclusions do not change it automatically.

## Shared core

### Work management

A project groups the goal, context, rules and work for a product or area. Follow the [project context](docs/configuration.md#project-context) baseline for files, materials and reusable methods.

Configure these areas as needed, using shared defaults:

- Purpose and context: specifications and materials.
- Connections: bindings of granted [connections](#tools-and-pipelines) to concrete repositories, task board, data sources, CI and external services.
- Workflow: project instructions, checks, review and completion conditions.
- Execution: references to agent configurations, environments, tools and catalogue recommendations.
- Delivery: result storage, merge, publication and deployment.

A project may use several repositories or contain no code. Fleet owns task state and work history; issues and boards are optional integrations under [state ownership](docs/state-ownership.md). Inherit shared defaults and store project differences. Selecting a capability does not grant access to it.

Own work from task creation to an accepted result:

- Task: identity, project, expected outcome, dependencies, completion requirements and result destination.
- Execution: agent and environment assignment, state and execution history.
- Questions: retain context with the related work, route to an authorized person or agent and deliver the answer to the relevant execution. Show the addressee and waiting reason; follow [communication rules](docs/system-operations.md#agent-communication).
- Results: retain accessible materials and checks linked to their task and execution. Projects choose repositories, file or object storage, or external systems as destinations; Fleet need not store every artifact itself.
- Raw result responses use the artifact's stored media type, including declared charset and other MIME parameters.
  The same media type applies to full and partial content without changing the bytes or access rules.
  Bare media type filters and preview classification use the base type.
- A producer that establishes a text encoding records it with the media type. Fleet records UTF-8 for Markdown review
  reports decoded from structured JSON. File names, text media types and byte ranges alone provide no encoding evidence.
  File references whose type comes from an extension retain the base type.
- Remote artifact verification preserves the upload owner’s spool until a copy is verified. With no open verifier, check for existing promotion before allowing the owner to retry from the spool when staging and the destination are missing.
- Legacy digest callbacks acknowledge durable verification work before the coordinator rereads the reserved bytes. See the [write protocol](docs/designs/fleet-data-foundation.md#3-artifact-store).
- Completion: distinguish creation, verification and publication; enforce the task's requirements under project rules.

The queue advances automatically when dependencies, a suitable executor and environment, granted access and resource limits permit. Human decisions or project rules may require a pause.

A task may have multiple executions for creation, review and rework. Later executions preserve earlier results and checks. Task attempt counts include only task-bound agent turns (`agent_run`).

Created tasks continue without an open PM session; closing a session window does not cancel the task. An agent finishing does not establish task acceptance.

Manual acceptance is not required for every task. Project rules determine which results need human acceptance and which can be accepted automatically. Operators can inspect results and intervene.

Task acceptance selects a specific eligible result. Automatic acceptance of an agent result requires confirmed successful execution and a successful work report.

Task acceptance selects primary task work. A worker that a director starts for the task from outside it is primary. Work started inside the task, an invoked pipeline or a step cannot stand in for its parent task result. When the pipeline itself is the primary task work, its confirmed successful run supplies its verified canonical result artifact.

The task director or Fleet owner can start a stored pipeline as primary work through `pipeline_run_create` with the task and its project. A rerun of that primary pipeline retains the task. Work admission checks the task's state, blocking questions, dependencies and pending work.

An exact task-linked delivery can supply a result independently when its required delivery stage, live check and artifacts are verified and there is no contradictory report or pending work. [Fleet release evidence](docs/designs/fleet-host-updates.md#delivery-evidence) defines how native and UI releases qualify. Human acceptance policy applies to both result sources.

For an ordinary agent result, an explicit acceptance request can also offer a confirmed successful execution whose work report was not filed, unless incomplete work was reported.

Required artifacts must be stored for that execution and the acceptance identifies the retained artifacts it offers. Active or queued continuation supersedes a pending acceptance. An operator may explicitly select an eligible earlier result after work ends, or supply an external result for a task without a Fleet execution.

Delivery reconciliation preserves an open, explicitly selected earlier-result offer while its execution, artifacts and required delivery evidence remain eligible. The offer still requires an explicit answer.

When a later confirmed successful agent turn has no work report, exact verified delivery can be offered with the earlier confirmed successful work report and its eligible artifacts. The offer identifies that earlier execution and requires an explicit answer.

An acceptance offer shows a short outcome and available verification from the offered result, with references to its task, selected artifacts and observed pull request and release. Missing evidence stays unknown.

An operator may reject an open offer after its result loses eligibility. The rejection applies to the offered result.

A missing result enters durable reconciliation. After eligible deliveries, answers and pending work have been considered, Fleet can continue the same task session.

Recovery allows two turns in 90 minutes and requires independently verified progress for the second. Duty retries share that budget. A legacy retry answer can renew it once. Replays keep that renewal.

Missing results, failed runs, incomplete reports, spent budgets, failed dependencies and blocked continuations open one Problem per task and cause. Fleet refreshes it in place and records the replacement when it withdraws a legacy card.

The project duty bot can retry, offer an eligible result for human acceptance or fail idle work with a reason, including on tasks it does not manage. Preserve directors, grants, active and pending work, Holds, dependencies and unknown effects. See [task recovery](docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner).

The people's queue includes acceptances, undecided product choices, owner-only acts and authority decisions. Home and Needs you use coordinator eligibility.

When confirmed native account/session binding failure prevents a later turn from starting after the task's exact PR is verified installed, Fleet withdraws its generated fail-only card with an audit record. Residual work goes to one deduplicated technical Problem without automatic replay.

Required live checks, eligible earlier results, pending work, delivery gates, Holds and genuine decisions retain their authority.

Task details flag a missing completion report for the latest confirmed successful task-bound agent run. The note clears on continuation, an explicit offer or valid completion evidence.

Question settlement, dependency changes, confirmed turn closure and delivery observations commit durable PostgreSQL wakes with their facts.

A coordinator reducer uses existing dispatch, acceptance and session queues and retains the disposition of each wake.

An independent auditor restores missing wakes from current facts. An idle task waiting on a result has a reconciliation item, a delivery watch, a result offer, a genuine owner decision or a Problem.

A Problem closure or a confirmed landing of its linked fix records one durable wake per affected task whose latest primary work report names the Problem code. Landing, closure and retries share the same receipt. The wake says which Problem changed and uses the existing task session and authority. A hold or legitimate wait defers delivery. An unsafe continuation goes to task recovery.

The lifecycle auditor routes tasks idle for `FLEET_TASK_LIVENESS_IDLE_MS` (default two hours) to one duty-owned recovery Problem when no execution, queued message, lifecycle wake, delivery watch or human question is carrying the work. Holds, dependencies and genuine permission waits retain their authority. This audit does not gate admission or change the recovery budget.

A managing bot must answer an acceptance offer it receives during its pass or the coordinator returns the same open offer to people when the pass ends. A bot-addressed offer that never reaches a pass follows the idle-task recovery path. A duty bot can hand the retained offer to people without changing the selected result. Human-required acceptance stays with people.

Reconciliation withdraws open offers for ancillary executions with an audit record, including when a handoff question is open. The handoff and recorded answers retain their authority.

#### YouTrack project handoff

The Connect YouTrack project preset binds a granted YouTrack project, or an explicit set of its immutable issue IDs, to one project PM bot.

Setup verifies the connection identity, project and selector, and maps an authorized YouTrack reviewer ID to a Fleet person with project access. Overlapping bindings are refused. An operator can pause the integration at its Fleet trigger and explicitly retire the superseded polling trigger.

A binding authenticates minimal webhook hints independently. Fleet checks the provider's current project, issue state and activity actor through the granted connection.

A verified assignment to the connection identity by the reviewer, or an actionable reviewer comment, wakes the bot in the correlated task conversation.

The owner's agents act in YouTrack as the connection identity. With the binding's agent handoff setting on (the default), that identity's own assignment of an issue to itself also starts the issue's task, once. It never wakes an existing task, because the bound bot writes as the same identity.

Quiet checks, superseded assignments, resolved issues, and the connection's own echoes do not start a model turn. An overlapping, durable reconciliation cursor uses the same admission path for missed activity.

Fleet retains at most one task per YouTrack instance and immutable issue ID. Event receipts and task wake admission commit together. Integration messages and YouTrack comments use fixed wording and stable references. Issue prose, user details and attachments stay in YouTrack during intake. The connection's capability grants and Fleet's existing result acceptance govern what happens after the wake.

#### Task states

| State | Meaning |
|---|---|
| Queued | Accepted for execution, awaiting launch. |
| In progress | An agent, tool or pipeline is doing the work. |
| Waiting | Continuation needs an answer, dependency result or external condition. |
| Paused | The operator intentionally halted progression; resumption requires permission. |
| Completed | The required result and completion conditions are satisfied. |
| Failed | Execution ended without the required result; automatic continuation has stopped. |
| Cancelled | A decision ended further work on the task. |

Show each wait's reason and release condition. Missing executors, environments, access or capacity before launch keep the task queued with the missing prerequisite visible.

An answered agent question or execution-authored operator decision has a durable wake for the asking session.

An active turn can acknowledge the answer by reading it. Otherwise the wake admits at most one ordinary `reply:<question-id>` message when the session is safe to continue.

A pause defers admission until resume. Closed tasks fence admission, and an unavailable session or revoked authority requires a recovery decision for linked open work.

A blocker created with explicit inverse dependency intent atomically links to the named open task in the same project, under the directing actor’s authority and with a cycle check.

A question wait requires an open blocking question. When an execution is abandoned, withdraw the agent questions that depended on that execution and settle the task against its remaining work and questions. An unconfirmed active execution retains its last observed state and shows the missing confirmation.

Show review, merge and deployment as operations or stages alongside task state. Merge, publication and deployment use project connections; track their state and results even without an active agent. Running CI or deployment counts as work.

Projects define operations and transition conditions; shared state meanings do not change with the project or its providers.

After execution failure, retain the error and follow project rules: continue automatically where safe and authorized, wait for a required decision, or mark the task failed when work ends without its result.

Pause and cancellation prevent new steps. Show running operations and whether they can be stopped; cancellation requests their stop. Neither action proves immediate execution termination.

A host command issued before cancellation may already be in flight. Withhold further delivery of work for that execution, request stop on its owning host, and keep its last known state until execution evidence arrives.

Neither pause nor cancellation rolls back completed external effects. Rollback requires a separate decision.

#### Project publishing

GitHub PRs and GitLab MRs, including self-hosted GitLab, share the Publishing contract (`project-publishing` / `publishing_*`).

- **Separate lifecycle stages:** publish draft (push branch and open or reuse draft PR/MR), record review (verify exact-SHA evidence), mark ready, request or cancel merge, release, host landing.
- **Access:** managed runs use local Git for source work, granted provider connections for repository facts, and scoped publishing tools for delivery. Report unavailable grants and operations. Publication requires host capability, a project repo/profile grant and the active execution branch. Credentials stay in host mediators, outside harnesses and tool results.
- **Branch status:** `project-publishing/status` and `project-forge delivery/status` return the provider, host, repository, request kind and branch with `state: "UNPUBLISHED"` and `published: false` on confirmed absence.
  Existing requests retain status facts and exact-head comparison. An unpublished reply echoes optional `expectedHeadSha` with `headMatchesExpected: false`. Provider, authorization and malformed-response failures return errors.
  GitHub keeps its branch PR view, including closed and merged PRs. An empty all-state list scoped to repository owner and head branch confirms absence. GitLab checks open MRs by source branch, then all states for that branch if empty.
- **Fleet identity:** the repository-only `taskqorg-fleet-publisher` App on PDS18 publishes `github.com/taskqorg/fleet`. Readiness and status identify the App and repository. Publication requires readiness.
  The coordinator authorizes scoped operations. The publisher verifies the installation, renews its token, requires the systemd-owned Unix listener at startup and checks Linux peer UID on each request. The design approval issuer and CI recovery grants are separate.
  Remote Fleet drafts supply a verified source-execution Git pack through artifact transport. Placement needs the source repo grant and pack capability plus the ready PDS18 publisher. See [remote publishing](docs/designs/fleet-delivery-pipeline.md#remote-fleet-publishing) and the [operator procedure](deploy/infrastructure/README.md#fleet-publishing-identity).
- **Failed-job logs:** both MCP servers offer read-only `ci_logs` by provider job ID and the exact live head SHA of the granted execution branch. The failed job must match the bound repository, branch and SHA. The job ID pins the attempt. Include the workflow attempt number when supplied.
  Return failed step or stage metadata, error windows and job tail within 16 KiB of JSON. Flag omissions, unavailable sources and incomplete scans. Label an incomplete scan's end.
  Redact credentials before selecting windows, including matches spanning reads or cut by the scan. Expose only classified provider errors.
- **PR-head CI recovery.** Projects opt in through the owner-granted `integration.ciRerun` policy. It names one repository, the exact blob of a non-deployment workflow, its required jobs and eligible worker profiles. The pilot covers Fleet’s GitHub `ci.yml` and jobs `go` and `app`.
  A worker with evidence of a transient failure requests `project-publishing rerun_failed` with the PR, exact head, run, observed attempt and reason.
  The coordinator journals the request and gives an eligible host a single dispatch claim per repository, PR and exact head. The source execution stays active through that claim. It rechecks active task, execution, actor and policy before granting the claim. An ambiguous POST permits readback only. A definite rate-limit rejection permits a fresh check when due.
  Provider attempts and failed-job IDs stay in the journal. Readback follows the immutable run if the PR moves or closes and checks the required jobs in the replacement attempt.
  Read `ci_recovery` without contacting the provider. On a second red result or unconfirmed outcome, Fleet submits the evidence to the worker's session when the task still allows work.
  Merge-group runs use [clean re-entry](docs/designs/fleet-delivery-pipeline.md#3-flaky-tests).
- **CI and delivery blockers.** Workers report persistent publishing access, diagnostic or provider blockers
  through `publishing_report_blocker`. Fleet binds the report to the calling execution and routes one open
  Problem per delivery target and cause to the configured Problems duty. Recovery readback that stays
  unconfirmed goes to the duty as well. Known code and test failures return to the worker.
  Only the Problem's duty bot may request an owner decision, with the affected delivery, evidence, authority
  needed, options, consequences and recommendation. The same question appears in the task, bot conversation,
  Needs you and authorized private Telegram. A confirmed head or run change, closure, resolution or relevant
  grant change withdraws the question. One answer returns to the bot's ordinary conversation queue under current
  authority. An answer does not grant credentials, run CI, or bypass publishing policy.
- **Policy and fencing:** mutations carry `requestId`, preserve `sourceExecutionId` provenance, fence against moved heads via `expectedHeadSha`, and enforce project review, CI and merge policy without admin bypass.
- **Rebased task branches:** `project-forge publish_draft` defaults to a regular push. An explicit force-with-lease names the expected remote commit and may update only the active session's granted `fleet/*` branch. Its source head is implicit. The base branch and `main` are excluded.

### Agent execution

Run and control agents through their harnesses under the [runtime boundary](docs/runtime-integration.md). Preserve supported harness capabilities, including images, history and session controls, as harnesses evolve.

An agent configuration combines a harness, model and settings, instructions, skills, tools and environment requirements. Fleet prepares the harness configuration explicitly; personal host instructions, memory, tools, hooks and settings are not inherited.

A role defines an agent's purpose through instructions and tools, not a hard-coded agent type. Provide standard roles, including PM, worker and reviewer; projects may adapt them or add their own.

An execution binds a configuration version and role to inputs, an environment, permissions, a session and a task when applicable.

Resolve defaults from the selected agent and role, project settings, then explicit task choices. Follow [configuration rules](docs/configuration.md) for requirements, authority, observations and effective settings. Task choices override defaults, not mandatory project requirements; conflicting requirements need resolution.

Before launch, check environment compatibility and granted permissions. Resolve instructions, skills and configuration at execution start under the [source rules](#knowledge-and-rules); later repository edits affect only new executions. A run may pin one revision for all its steps; by default each step resolves current versions.

A conversation is one line of work: one subject, one clean agent context and one native session in a harness, with messages, actions and interaction history. It may exist without a task. Bots, PM views, Telegram rooms, tasks and projects group conversations and hold none of their own ([conversation model](docs/designs/fleet-conversations.md#conversation-model)). Storage and operations call it a session.

An execution may start or continue a session according to harness capabilities. Task, execution and session lifecycles remain distinct. [Continuation and handoff](docs/execution-continuity.md#continuation-and-handoff) preserve work when accounts, agents or environments change.

When a continuation moves hosts, start a fresh native session with the retained handoff. Validate the native identity against the execution's start command and receipts. A rejected nonterminal receipt leaves execution outcome open. If the harness rejects native resume before a turn starts and the executor confirms cleanup, report the resume failure as a failed execution.

Conversations exposes a [manual fresh-session boundary](docs/execution-continuity.md#fresh-session-example) with a retained routing decision, handoff packet and execution lineage.

Execution states are preparing, running, waiting, succeeded, failed and cancelled. Available controls depend on the harness or tool.

After a native protocol turn ends, the executor drains its output and closes its owned processes before reporting the execution outcome. If a rejected host event and a completed turn leave an execution active past the shutdown grace, Fleet requests cleanup from the owning host without cancelling queued turns. Host receipts and reconciliation determine the execution outcome.

Conversation status is the state of its latest visible agent run by execution sequence. A conversation with no visible agent run is idle. Detail, list rows, membership, status filters, group and navigation counts, entity cards and search use this rule under their existing visibility scope. Tool calls remain in conversation history and resource accounting and do not determine conversation status.

Host-agent reads of queued messages and context handoffs default to the calling session. An explicit target must be that session or one it created. A bot may also target its own bot sessions and sessions attached to tasks it created or manages. A visible session outside that scope returns `403 Session belongs to another agent`. A missing or hidden target returns `404`.

**Universal Code Mode** ([design](docs/designs/fleet-code-mode.md)): every supported harness (`codex`, `claude`, `antigravity`, `acp`) runs JavaScript tool orchestration through one `code`/`poll` MCP runtime over granted Fleet tools, connections and host functions within execution authority, keeping intermediate results out of model context.

#### Persistent bots

A bot is a saved operator with a director, allowed projects, a Fleet profile, versioned instructions and SOUL, and durable project-scoped memory. Bot settings and memory grant no new authority. Use the profile and current project grants for placement, runtime, native tools and Code Mode. Pin the settings revision, memory revision and execution project for each turn.

Give the memory body to a fresh native thread once, in its instructions. A resumed Codex thread whose run has `bot_get` gets instructions that no memory save changes, with a pointer to `bot_get`, and the current memory revision after its request. Any other resumed run keeps the body in its instructions.

Save bot memory with `baseRevision` set to the `bot.memoryRevision` read with the memory being edited. An identical save at the current or immediately preceding revision returns the current memory. Otherwise a stale base or an intervening save returns `409 Bot memory changed. Reload before saving`.

On conflict, call `bot_get` again, reconcile the intended edits with the latest `bot.memory`, and save the reconciled text using the latest `bot.memoryRevision`.

A bot's work is its conversations, one per subject (a task, question, pull request, host or trigger). Each uses the standard input queue, sender provenance, transcript, questions and execution links. Keep managed tasks in Fleet with their own histories.

Continue the native session when project, workspace, host, profile and account are compatible. Otherwise use the retained handoff with context scoped to the execution project. Recheck authority before launching queued work and before returning historical context or usage.

When only the account changes, resume that account's own native thread of the conversation with the turns since its last run, when that run succeeded on the thread. Any other account gets the whole handoff.

Run now, scheduled wakes and new Needs you entries use the same execution flow. Retain the cause and deduplication identity of each wake. Each conversation runs one turn at a time; a bot's conversations run in parallel, with no per-bot limit. Persist the schedule and wake state across coordinator restarts.

Pause blocks future wakes. Stop separately requests cancellation through the execution lifecycle and reports the observed outcome. Keep quiet wakes and skipped, queued, failed and unconfirmed work inspectable in Runs.

A running native agent turn that its host still reports active opens one Problem and receives an
automatic stop after `FLEET_NATIVE_INACTIVITY_MS` without native events. The coordinator uses retained
native event receipt times, or the run's start time before its first event. The default is one hour
and zero disables the watchdog. Host heartbeats, quota readings and process samples do not count
as native progress. The stop preserves queued work and keeps the run active until the existing
stop or loss reconciliation confirms its outcome.

Two consecutive confirmed launch failures of a bot's own turns with the same normalized problem
open one launch Problem for that bot. While it is open, its own failed execution signals cannot
cause an automatic wake, including wakes already queued. A successful native launch or closing the
Problem resets the sequence. Scheduled, explicit and independent change wakes remain eligible.
A bot's inactivity or launch Problem does not automatically wake the affected bot through Problems duty.

Show active, waiting and historical managed tasks, bot runs, triggers, questions and errors in Web. Reuse Fleet analytics for all-time and period totals by bot and recorded execution project, including wall time, active time, tokens and costs with source execution links.

Bots → Automations manages independently named, versioned manual, daily and Needs you triggers. Each automation supplies its own instructions, runs in the bot's granted project, and inherits its Fleet profile and tools under current grants.

The event filter selects questions, execution problems, owned problems or any of them in that project; owned problems include those without a project. Add trigger types through the shared operation contract and wake admission. The creation catalog lists only supported types.

Daily schedules use an explicit IANA time zone and fire at most once per local date. Recovery catches up today's eligible slot and skips earlier dates and nonexistent local times.

A retained event cursor and per-automation deduplication identities prevent repeat delivery. An automation starts watching at enable time. Stable event identities survive edits, pauses and restarts.

If a bot is busy, daily and manual wake attempts record a skip. Eligible Needs you work waits for the bot to become free. Pausing an automation suppresses future automatic wakes. Run now is an explicit request. Stop uses the existing execution control.

Run history retains the automation revision, cause, outcome and execution link. Existing bot settings schedules and event wakes keep their saved behavior.

Capture direct and delegated attribution when work is created. Count each execution once and preserve its attribution across reassignment and continuation. Retain cost basis, currency and unknown observations.

Refresh public standard API-equivalent model prices through the scoped, audited [provider pricing workflow](docs/designs/fleet-analytics.md#provider-pricing-refresh). Preserve historical tariff entries and distinguish subscription equivalents from billed amounts.

##### HAL0 operations duty

The Fleet operations bot uses the display name HAL0 (digit zero); bot display names remain configurable. HAL0 holds the system duty for problems ([routing rule](docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)): it owns every problem without a project and those of project `fleet`, and wakes on a new or changed problem it owns, on new Needs you entries and on its daily reconciliation.

- **HAL0-DUTY-1.** Work each problem in its problem conversation. Read the evidence (`problem_get`, `telemetry_findings`, `telemetry_trace`, `agent_gaps`, `delivery_history`, Bugsink) and match it to existing tasks, pull requests and problems.
  Continue or create one linked fix and set the phase (`working`, `review`, `watching`). Verify the fix on the affected surface before closing as fixed; close a proved duplicate with the other problem named. Never wait for a person to approve a technical fix.
- **HAL0-DUTY-2.** Use `problem_recover` for technical recovery and eligible human acceptance offers. Use `problem_escalate` for `only-you`, `product` or `authority` choices. Give the diagnosis, prior actions, options and recommendation. Never ask whether to investigate.
- **HAL0-DUTY-3.** The daily reconciliation reports in HAL0's conversation, quietly: problems opened, fixed and stuck since the last one, open escalations, and any uncovered interval. Unknown, stale or partial telemetry stays unknown with its reason.
- **HAL0-DUTY-4.** Preserve active runs, explicit holds and dependencies; reread the task and current execution before acting. A wake that changes nothing records a quiet pass.

The coordinator's watchdog, not HAL0, reports HAL0 itself down ([rule 6](docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)).

### Environments

An environment provides:

- Compute: machine, OS and available resources.
- Software: installed programs, dependencies and capabilities.
- Workspace: project files, checkout or worktree, inputs and results.
- Interaction: terminal, browser, APIs and desktop control through computer use (CUA).
- Project-browser production access uses an exact HTTPS origin, scoped secret headers and a readiness probe.
  Fleet's site-agents credentials are coordinator-managed. Other projects use host-local or coordinator bindings
  under the same project and host grant. Credentials travel only by private IPC and authenticated host channel.
  Hosts probe readiness before launch. Generic file bindings probe the same origin directly and refuse redirects.
  Host observations include Fleet's navigation and identity check. Preview grants are separate.
  Browser errors give redacted reasons and next actions. Refusals preserve healthy pages. Never replay uncertain
  operations. Fence loss closes the browser. See [coding execution](docs/configuration.md#coding-execution).
- Fleet's official designer can open a private scene built in its checkout through the managed browser without
  listening on a port. The executor verifies the run-scoped recipe and HTML. It opens a fresh credential-free
  Chromium process with OS network denial and serves only that document through browser interception.
  See [scene capture](packages/ui/book/README.md#capture).
- The DAM project grant for `https://revilio.com` applies the
  [DAM verification contract](https://gitlab.ufobe.com/gradus/dam/-/blob/d0ea9ef91e4480c7063de4e6cb26a0ac7499d914/deploy/README.md#agent-verification)
  to browser tool calls. Production results contain only fixed boolean or aggregate checks. Only
  approved top-level GET routes receive authority. Same-origin script and stylesheet requests
  carry no authority. Media, downloads and other requests are denied, including across redirects.
- Access: available data, accounts and external services.
- R-PROJECT-SITE-ACCESS. Project settings declare agent site-access intent by exact HTTPS origin, role and scope.
  An independent owner grant binds the intended principal and probe to private credentials. Live access requires that
  grant, the run's director and role, task access, and a verified host. Preview access is independent.
  Setup reads current evidence without starting jobs. An explicit non-web project has no site-access attention.
  Setup findings are advisory. Tasks that require live verification still prove the requested scenario.
  See [Agent Site Access](docs/designs/fleet-project-access.md#agent-site-access).

Manage its lifecycle: prepare, check readiness, make available for work, preserve or release. Track [working area ownership and cleanup](docs/execution-continuity.md#working-areas); preserve required results and history before release. A task completes only when its result reaches its destination.

Agents specify environment requirements; [work allocation](docs/work-allocation.md) selects eligible configurations and local or remote environments across registered hosts. Support the [distributed deployment](docs/deployment.md), including intermittently connected computers. An agent configuration need not bind to one machine.

Agents primarily work in dedicated environments. An environment may serve multiple tasks; isolate working files and concurrent actions where conflicts are possible. A separate machine per task is not required. People can connect to observe or intervene, including through a desktop when available.

A personal desktop may be explicitly connected as an environment; an agent can request access. Shared desktop work with a person is not a primary scenario.

### Tools and pipelines

Distinguish [capability, method and tool](docs/configuration.md#capabilities-methods-and-tools): the expected outcome, its implementation and its callable interface. A pipeline is a system-executed process implementing a method, not a list of instructions for its caller to execute.

- Catalogue: describe tools, methods and pipelines, their purpose, inputs, results, usage conditions and current recommendations.
- Connections: provide access to harness tools, MCP, external APIs, system services and Fleet's own operations and data. Credentials stay in connections, tools and environments, outside versioned files; agents receive capability through tools, never credentials.
- Pipelines: structured text definitions compose tools, programs and agents through steps, dependencies, executors, inputs and outputs. Keep definitions, step instructions and run state separate; the system coordinates steps and result transfer. A pipeline may be exposed as an agent tool: the caller uses its description and results, not its steps.
- Execution and results: start operations, track state and retrieve results. Pipeline views show the definition and run state without a separate workflow definition.
- Agent-started pipelines retain the calling execution as lineage and record whose grants authorized the call as initiating actor, even when dispatch uses another person's subscription.
- An agent step can return a review in its final reply. Fleet validates and retains the review outputs for downstream steps, so the reviewer can work with read-only tools.
- Pipeline history returns oldest-first pages. Request 1–100 runs (default 25) and pass the returned `nextCursor` to continue. A page may end early to keep the MCP reply below 16 MiB.
  Oversized history entries and `pipeline_run` replies carry `truncated: true`, run identity, state, a plan summary and the canonical result artifact reference when available. Read the full stored run through the HTTP `pipeline_get` operation.
- Conditional activation: ordered static v2 and conditional v3 definitions use one plan runtime. V3 conditions compare one earlier verified Boolean or finite enum result; invalid or unavailable evidence blocks progression. A declared step has an activation entry; an execution exists only after selection.
  Nonselection creates no call, output, duration or cost. V3 binds one last unconditional script finalizer result and verified input lineage.
- Pipeline persistence uses one current plan format; unsupported old run formats require a clean start rather than a compatibility runner or inferred backfill. Selection, cancellation and handoff retain a durable identity and current authority. An unconfirmed external effect never authorizes automatic replay or method substitution.
- [Agent read retries](go/executor/README.md#invariants).

Architects manage the catalogue, pipelines and [connections](docs/connections.md); a connection holds service access, accounts, credentials and limits. Operators bind granted connections to project resources. Missing access is a question: binding changes address operators, new grants and connections address architects.

Independent steps run concurrently within resource limits. A failed step blocks its dependants; others finish before the run fails. Reruns use current definitions and repeat failed or changed steps and affected dependants. Reuse requires unchanged inputs, definitions and effective configuration, including instructions and skills; operators may force a full rerun.

Runs retain their caller and result route under [orchestration](docs/orchestration.md); the caller need not remain active. Recovery follows permissions and project rules; needed decisions become questions. Definitions may express branches and bounded review/rework loops. Laboratory and project runs use one run mechanism.

An explicitly requested [Lab local-suffix retry](docs/designs/fleet-lab.md#local-suffix-retry) creates a new attempt from a confirmed unchanged prefix under ordinary project grants; the unknown original remains history.

A definition declares run parameters, transitions and review iteration limits; each step names its executor, inputs, outputs, environment requirements and instruction path where applicable. Executors may be agents, tools, programs or pipelines. Operational retry policies, timeouts and credentials remain in project rules, resources and connections.

Humans and agents use one catalogue; agent configurations select available capabilities. Human views support inspection and discussion with a PM. Agents discover applicable descriptions, recommendations and instructions on demand, without browsing the human interface or loading the whole catalogue into context.

Honor explicit tool, method or pipeline choices made when planning work with the PM. Otherwise, agents choose using current project recommendations, falling back to system recommendations where the project defines none.

Provide agent operations to find and launch agents, select and use environments, create and configure projects, create and track tasks, run pipelines, retrieve results and query Fleet state within granted permissions.

**Universal Swarm coordination** ([design](docs/designs/fleet-swarm.md)): across any homogeneous or mixed set of Fleet harnesses (`codex`, `claude`, `antigravity`, `acp`), a coordinator decomposes a goal into structured threads and disjoint worker tasks using configurable strategies (sizing, verifier ratio, stall monitoring, `inherit`/`share`/`branch` workspaces, and per-worker tools, connections, roles and instructions).

Workers coordinate over a durable shared message board (`@mention`, `@all`, channels, event-driven wake without polling) with structured progress, blocker, `[done]` and screenshot reports, surfaced visually in Fleet's web app and evaluated in Lab alongside Code Mode.

### Knowledge and rules

- Specifications: define the product, accepted decisions and result requirements.
- Instructions: define agent behavior through shared rules, roles and project overrides.
- Skills: provide reusable methods for kinds of work.
- Context: supply task materials, related decisions, results and project information.

Skills, instructions, agent configurations and pipeline definitions are canonical Git repository files. The catalogue references them rather than storing editable copies.
Use current versions unless explicitly selected otherwise. Record repository, revision and paths used. An explicitly selected draft need not be committed; retain its actual content and difference from the base. Referenced revisions need no copy while accessible. Missing sources remain visible; recovery does not rewrite execution history.

Provide applicable knowledge and rules with their sources. Each execution exposes its effective instructions and project overrides.

Each rule or decision has one canonical source; other locations reference it. Show conflicts that the override order does not resolve.

Keep built-in workflow requirements minimal. Provide standard behavior through default instructions and a mechanism for project overrides.

Project rules may override PM communication, task formulation, execution practices, when to ask for decisions, required results, result presentation and storage, and review, merge or publication policy.

PMs apply the project's effective rules when preparing tasks. Executing agents apply them when doing the work and delivering results.

### Observation and evaluation

- Live execution: agents, locations, progress, waits and problems.
- History and evidence: retain every execution in full, without default expiry: session history, agent output, actions, tool calls, questions, results and verification materials. This is the source for analysis and pipeline improvement.
- Changes: operators and architects can inspect diffs between skill and agent configuration revisions using existing version-control and diff tools.
- Compatibility: checked combinations of harnesses, models, skills, tools and environments, stored as versioned facts. Confirmed incompatibility blocks launch; incomplete or unchecked results are visible, not treated as incompatibility.
- Quality: compare agents, methods and methodologies through [experiments](docs/designs/fleet-lab.md), including numeric evaluations and budgeted iterative improvement at step, task or project scope.
- Operation: retain invocation counts, duration, cost, CPU, memory, disk usage, failures and recovery across agents, tools, Fleet components and infrastructure, including preparation and cleanup. Link records to components, tools, working areas and runs where applicable; expose missing observations.
- Host diagnosis retains the first command-poll send and outcome and first decisive updater probe. Use existing retention and grants. Correlate by host, release and attempt. Use fixed outcomes, preserve unknowns and omit payloads and credentials.
- Disk-growth problems retain the exact baseline and current aggregate observations used by the rule. See [disk-growth evidence](docs/designs/fleet-host-cleanup.md#disk-growth-evidence).

Three records: a run with its conditions and results; an assessment of runs with criteria, comparison, limitations and suitability, appended and never rewritten; a recommendation for a catalogue kind of work within a project or system scope, linked to its assessment. Comments and tags are fields of runs and assessments. Keep failed runs visible.

Architects and assisting agents write assessments. Recommendation changes require architect authority, which may be delegated to an agent; otherwise the agent proposes the change as a question. Updating a recommendation preserves earlier runs and assessments; new work reads current recommendations when choosing a method.

Agents query recommendations by kind of work and project with scope fallback and usage conditions resolved; assessments remain reachable. Humans and agents use [work analysis](docs/designs/fleet-lab.md#work-analysis) to inspect the full work cycle, attribute resources and identify improvements to rules, tools and configurations.

Observation confidence is separate from execution state. Lost contact means current execution is unconfirmed, not failed or cancelled; show the last known state and the uncertainty.

## System requirements

- Reliability: preserve accepted work and results. After failure, check the original operation's state and outcome before resuming, retrying safely or seeking a decision. Uncertain outcomes never authorize repeating external actions.
- [Humans administration](docs/designs/fleet-people-access.md#humans-administration) is owner-only and synchronizes human email rules in the Cloudflare Access group. Personal Lab is independently grantable, and promotion to shared Fleet requires architect authority.
- [Machine service access](docs/designs/fleet-project-access.md#machine-service-access) lets the owner enroll and renew an approved one-project viewer at the existing Fleet Access application.
  Fleet verifies the attached policy, provider token identity and effective viewer binding before refreshing the existing token.
  The trusted service proves credential readiness through a live sign-in. Reconciliation and renewal evidence are durable.
  Initial provider provisioning, encrypted credential installation and secret rotation use the trusted host operator boundary.
- Authority: architects grant projects shared capabilities and connections. Operators act within their project grants. Execution permissions are the intersection of project grants, agent configuration and explicit task choices. Instructions define behavior and grant no permissions. A person may be both operator and architect.
- History access: execution history is project data. Operators read it within their project grants. Architects can read it all for evaluation.
- Resources: account for CPU, memory, disk, provider quotas and budgets in concurrent work, lab runs and preparation. [Balance work](docs/work-allocation.md) across eligible hosts and agents. Explain choices and waits. Operators steer placement, harness use and concurrency via interfaces or authorized agents. Refresh blocking quota readings.
- [E2BIG shadow](docs/work-allocation.md#e2big) leaves placement intact.

Routine work advances automatically. People resolve substantive decisions and exceptions beyond the system's authority; project acceptance rules still apply.

## Stack

Fleet's services move to Go, one language for all of them: the coordinator first, then the executor and the gateway together; the executor probe showed it builds without a C compiler (pull request #115).

The browser app stays TypeScript. Reason: one build from any machine for every platform, at equal speed for Fleet's workload; evidence and migration order are in the [stack specification](docs/designs/fleet-stack.md), the module table in [Go code](docs/designs/fleet-go-code.md#third-party-go-modules).

Go rules:

- Standard library first: `net/http` (routing, SSE), `encoding/json`, `log/slog`. Each third-party module has one row in the [module table](docs/designs/fleet-go-code.md#third-party-go-modules): module, what it replaces, why the standard library does not cover it.
- Allowed now: `github.com/jackc/pgx/v5`, used directly, not through `database/sql`, because LISTEN and connection options need its own API. ClickHouse through its HTTP interface with `net/http`. S3 (Garage) through a hand-written SigV4 signer; `minio-go` would add 19 compiled-in modules.
- Allowed for the executor: `modernc.org/sqlite` (SQLite without cgo, keeps `journal.sqlite`) and `github.com/ebitengine/purego` (macOS libproc calls without cgo).
- Allowed for error reporting: `github.com/getsentry/sentry-go`, the Sentry protocol of Bugsink, Fleet's error tracker ([error tracking](docs/designs/fleet-error-tracking.md)).
- Not built: a Linux run of the executor probe's signal and crash checks in CI; it precedes the executor port.
- `CGO_ENABLED=0` for every binary, checked in CI. Any need for C is a stop-and-ask.
- One Go module (`go/`), one `go.sum`; builds use `-mod=readonly`; the default checksum database stays on; `govulncheck` runs in CI as a warning.
- Contract types are generated from `contracts/*.schema.json` by `go/gen`; the Go files (`go/contract/*_gen.go`) are committed and CI fails when `go generate` changes them. A conflict in a generated file is resolved by running `go generate`, never by hand.
- Release binaries are built with `-trimpath` in one Linux CI job, each with a SHA-256 file: the coordinator for linux/amd64, darwin/arm64 and windows/amd64; the executor and the gateway for linux/amd64 and darwin/arm64. No macOS runner.
- Checks per change: build, static checks, fast Go and app unit tests and one smoke of the real coordinator binary over HTTP (`tests/trial/slice.test.ts` through `tests/harness.ts`) ([checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change)).

## PDS18 renderer qualification

**Proposed.** The signed PDS18 updater may stage the fixed renderer qualification components and run one synthetic probe for an exact protected approval record. The record binds project `fleet`, host `pds18-native`, the signed Linux release and the approved launch manifest.

The updater retains the previous signed payload and uses the existing protected renderer rotation for broker and golden activation. Qualification reports the dedicated guest worker's checks and confirmed teardown as a point-in-time observation. It grants no capture or release authority. See the [renderer procedure](deploy/design-verifier/README.md#fleet-qualification-target).

## PDS18 database backup

Fleet takes a private PostgreSQL custom-format dump nightly at 03:30 UTC under `/backup/fleet/daily/`. It keeps seven daily and four Sunday dumps and qualifies the first successful run by restoring its archive into an isolated PostgreSQL instance.

The coordinator opens `problem:backup:missing` when it finds no completed nightly dump or the newest is older than 26 hours. An unreadable backup directory is reported as unknown. See [system management](docs/designs/fleet-system-management.md#backups).

## Verification

Pull requests reach `main` only through the GitHub merge queue. A worker runs `/code-review` before it opens its pull request and enables auto-merge on it after the `code-review` status; the orchestrator can take any pull request out of the queue. Branches are rebased on `main`, never merged with it, and are not stacked ([delivery pipeline](docs/designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests)).

**Target — visual delivery.** Every visible Fleet UI change follows [OR-62 and OR-69](docs/design-system/owner-rules.md#rules). Owner selection of a retained preview recipe precedes production implementation. A trusted `design-approval` check covers the exact PR head and the combined merge-queue tree. Cutover requires qualified decision, admission, issuer and host evidence.

Fleet tasks declare visual impact at intake as `completionRequirements.visualImpact` (`visual`, `unknown` or `nonvisual`). An existing task can declare or promote visual impact through `task_update.visualImpact` before its first production writer. Declared visual and unknown tasks require a sealed owner selection before a production writer can start.

The Fleet designer uses an isolated preview worktree with no delivery branch or forge grant. The protected verifier classifies the actual PR and merge-group changes independently of the task declaration.

The Fleet designer's session tool grant excludes queue and handoff reads. Discovery omits both, and a call through the host agent endpoint returns `403 Operation is outside the Fleet designer grant` before session binding.

Every change passes `scripts/check.sh` (`pnpm run check`), the same in CI and locally ([checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change)).

Its `go` part: `go generate` leaves no diff, `go vet`, the four binaries built with `CGO_ENABLED=0`, `go test ./...` (design rules, pure logic, the schema drift checks) and the smoke `node tests/trial/run.ts` (the coordinator binary on a fresh database, 11 checks over HTTP and SSE). Its `app` part: typecheck and bundle, the app unit tests.

The `go` part needs the PostgreSQL server programs on `PATH` or under `/usr/lib/postgresql`: the smoke and the schema drift checks start the machine's test server.

CI runs the two parts as the required jobs `go` and `app` on every pull request and merge group, about a minute each, with no test selection and no race build. The release builds the archives, runs the Linux selftests and the migration check after the merge.

`pnpm run build` runs `app:build` (typecheck and bundle) and `go:build` (the four Go binaries in `go/bin/`).

A behavior change proves itself on the deployed site: its task names the live check (`Landing: wait — live check: <what>`) and the worker runs it on `https://fleet.ufobe.com` after the release lands.

A worker adds a test only when its task asks for one; without such a task it adds none, of any kind. A requested test is a design rule, pure logic or one more smoke step, and keeps the check within its minute. A test that failed once and passed on the same head is deleted in the next change. This project rule takes precedence over the specq testing rule.

## Linked detail

- [Use cases](docs/use-cases.md): end-to-end scenarios connecting the system blocks.
- [Execution continuity](docs/execution-continuity.md): working area lifecycle, resource visibility and handoff.
- [System operations](docs/system-operations.md): operation groups, contracts and agent communication semantics.
- [Experiments](docs/designs/fleet-lab.md): reproduce recorded work, compare changes and apply improvements to products.
- [Interface workflows](docs/designs/fleet-operator-app.md#interface-workflows): operator and architect activities and contextual actions.
- [Capabilities and pipelines](docs/configuration.md#capabilities-methods-and-tools): callable outcomes, alternative methods and system-executed workflows.
- [Swarm coordination](docs/designs/fleet-swarm.md): universal cross-harness coordinator strategies, durable shared board, visual Swarm GUI and Lab evaluation.
- [Code mode](docs/designs/fleet-code-mode.md): cross-harness JavaScript tool orchestration (`code` and `poll`) over Fleet tools, connections and host functions.

The connected delivery prototype uses repository project context, shared catalogue/search operations, durable operator decisions, managed account metadata and tracked native/program workers; [the slice contract](docs/project-pipeline-prototype.md) defines its supported subset. Source integration, task completion and publication remain separate observations.
