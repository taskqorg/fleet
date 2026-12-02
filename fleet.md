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

Chromium can install each built workspace with its Fleet name and shared Fleet icon and launch its start URL standalone. Scope `/` keeps navigation between built workspaces in the installed window. The current workspace advertises its manifest on direct entry, in-app navigation, Back and Forward.

Manifest requests use the current Cloudflare Access credentials. Installing grants no access and caches no authenticated API data.

Use an ordinary product manager (PM) conversation as the main way to discuss and assign work. Choose an agent with role-specific instructions, tools and project access. Conversations can span related projects. They differ from permanent project channels and have no separate request object.

[Session frames](docs/design-system/pages/session.md#frames) define Library bot entry and return.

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
- Questions retain work context, show addressee and wait reason, reach authorized actors, and return answers to the relevant execution ([communication](docs/system-operations.md#agent-communication)).
  Require and record the authorized person for `humanOnly`. Refuse even delegated agents, offering the person's Fleet session or linked Telegram button. Preserve the question, audit and waiting work.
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

Project and task rules govern acceptance. Operators can inspect and intervene. Auto-accepting an agent result requires confirmed execution and report success. Eligible bot-created or bot-managed results without a PR requirement complete without a card.

Acceptance selects primary work. A director starts a primary worker from outside the task. A confirmed successful primary pipeline supplies its verified canonical artifact. Work started within the task, a pipeline invocation and a step cannot replace the parent task result.

The task director or Fleet owner starts a stored primary pipeline with `pipeline_run_create`, naming the task and project. Reruns retain the task. Admission checks task state, blocking questions, dependencies and pending work.

An exact task-linked delivery supplies a result once the [required stage](docs/designs/fleet-host-updates.md#delivery-evidence), live check and artifacts are verified, with no contradictory report or pending work. Human acceptance policy applies to both result sources.

With automatic delivery acceptance enabled, known PR results wait for delivery. `fleet:delivery` completes the eligible current result without a question or PilotQ card. Failed post-install checks go to delivery recovery.

An explicit offer of an ordinary agent result may select a confirmed successful execution without a work report. A report of incomplete work blocks the offer.

An offer names its retained artifacts. Required artifacts must be stored for the execution. Active or queued continuation supersedes a pending offer. After work ends, an operator may select an eligible earlier result. An operator may supply an external result for a task without a Fleet execution.

An open, explicitly selected earlier-result offer survives delivery reconciliation while its execution, artifacts and required delivery evidence remain eligible. It requires an explicit answer.

If a later confirmed successful agent turn has no work report, Fleet can offer exact verified delivery with an earlier confirmed successful work report and eligible artifacts. The offer names the earlier execution and requires an explicit answer.

Acceptance offers go to people, including on bot-managed tasks. Each shows the result summary and available checks, with references to its task, selected artifacts and observed pull request and release. Missing evidence stays unknown.

An operator may reject an open offer after its result loses eligibility. The rejection applies to the offered result.

Before continuing a task session, Fleet reconciles missing results against eligible deliveries, answers and pending work. [Post-release verification](docs/designs/fleet-system-management.md#post-release-verification) bounds reconciliation.

Fleet and duty share two recovery turns in 90 minutes before escalating eligible failures. The second needs independently verified progress. An owner retry renews the budget once per decision.

Missing results, failed runs, incomplete reports, spent budgets, failed dependencies and blocked continuations open one Problem per task and cause. Fleet updates it and records it when withdrawing a legacy card.

[Project duty](docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner) can retry, offer an eligible result for human acceptance or fail idle work with a reason, including on unmanaged tasks. Preserve directors, grants, active and pending work, Holds, dependencies and unknown effects.

Home, Needs you and [Telegram](docs/designs/fleet-telegram.md#private-decision-inbox) share eligibility for acceptance, [choices](docs/design-system/controls/decision-block.md#card), owner-only acts and authority. Telegram verifies instant cards.

Fleet withdraws its generated fail-only card with an audit record if a confirmed native account/session binding failure prevents a later turn from starting after verified installation of the task's exact PR. One deduplicated technical Problem tracks residual work without automatic replay.

Required live checks, eligible earlier results, pending work, delivery gates, Holds and genuine decisions retain their authority.

Task details flag the latest confirmed successful task-bound agent run if its completion report is missing. Continuation, an explicit offer or valid completion evidence clears it.

Question settlements, dependency changes, confirmed turn closures and delivery observations commit PostgreSQL wakes with the facts. The reducer uses existing queues and retains dispositions. An auditor restores missing wakes.

Task recovery wakes work and returns bot acceptances to people. Stall cards offer eligible retry, diagnosis and cancellation actions.

Reconciliation withdraws open ancillary execution offers with an audit record, even during an open handoff question. The handoff and recorded answers retain their authority.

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

GitHub PRs and GitLab MRs, including self-hosted GitLab, share `project-publishing` and `publishing_*`.

- **Stages.** Push and open or reuse a draft, verify exact-SHA review, mark ready, request or cancel merge, release and observe host landing.
- **Access.** Managed runs use local Git for source, granted connections for forge facts and scoped publishing tools for delivery. Report missing grants or operations. Publishing requires host capability, a repo/profile grant and the active execution branch. Credentials stay in host mediators.
- **Branch status.** Both adapters report provider, host, repo, request kind and branch. Confirmed absence returns `state: "UNPUBLISHED"` and `published: false`. Existing requests retain status and compare exact heads. On absence, echo supplied `expectedHeadSha` with `headMatchesExpected: false`. Provider, authorization and malformed-response failures return errors.
  GitHub includes closed and merged PRs. An empty all-state list for the repository owner and head branch confirms absence. GitLab reads open MRs by source branch, then all states if empty.
- **Fleet identity.** The repository-only `taskqorg-fleet-publisher` App on PDS18 publishes `github.com/taskqorg/fleet`. Status and readiness identify App and repo. Publishing requires readiness.
  The coordinator scopes operations. The publisher verifies its installation, renews its token, requires a systemd-owned Unix listener at startup and checks Linux peer UID on each request. Design approval and CI recovery use separate grants.
  A granted source host relays a verified Git pack to ready PDS18. The owning execution or a later turn in the same task session and workspace can resume the exact-head request. See [remote publishing](docs/designs/fleet-delivery-pipeline.md#remote-fleet-publishing).
- **Failed-job logs.** Both MCP servers offer read-only `ci_logs` by provider job ID and exact live head SHA of the granted execution branch. The failed job must match repository, branch and SHA. The job ID pins the attempt. Include the workflow attempt number when supplied.
  Return failed step or stage metadata, error windows and tail within 16 KiB of JSON. Flag omissions, unavailable sources and incomplete scans, including where the scan ends. Redact credentials spanning or cut by reads before selecting windows. Expose only classified provider errors.
- **PR-head CI recovery.** Owner-granted `integration.ciRerun` names one repo, the exact blob of a non-deployment workflow, required jobs and worker profiles. Fleet pilots this on GitHub `ci.yml` jobs `go` and `app`.
  A worker with transient-failure evidence requests `rerun_failed` with PR, exact head, run, observed attempt and reason. The coordinator journals the request and grants one eligible host a dispatch claim per repo, PR and head. It rechecks active task, execution, actor and policy. The source execution stays active through the claim.
  An ambiguous POST permits readback only. A confirmed rate limit permits recheck when due. Journal attempts and failed job IDs. Readback follows the immutable run after PR movement or closure and checks required jobs in the replacement attempt.
  `ci_recovery` reads the ledger without contacting the provider. A second red or unconfirmed result goes to the worker's session while the task allows work. Merge groups use [clean re-entry](docs/designs/fleet-delivery-pipeline.md#3-flaky-tests).
- **CI and delivery blockers.** Workers use [`publishing_report_blocker`](contracts/ops-publishing.schema.json) for persistent access, diagnostic or provider blockers from an active task-bound write worktree. One open Problem per delivery target and cause, and unconfirmed recovery readback, go to Problems duty. Known code and test failures go to the worker.
  Only the duty bot may ask the owner, with delivery, evidence, needed authority, options, consequences and recommendation. The question appears in the task, bot conversation, Needs you and authorized private Telegram.
  A confirmed head or run change, closure, resolution or relevant grant change withdraws it. One answer goes to the ordinary bot queue under current authority. An answer grants no credentials, CI run or policy bypass.
- **Fencing.** Mutations carry `requestId`, retain `sourceExecutionId`, fence moved heads with `expectedHeadSha` and enforce review, CI and merge policy without admin bypass.
- **Provider polling.** Three identical consecutive HTTP 400, 403 or 404 responses open one Problem per target for Delivery repository polls, shared Runners workflow lists and Telegram command menus.
  Persist cooldowns across coordinator restarts and skip provider calls until due. Probe on the first eligible poll after 1, 5, 15 and then 60 minutes for continued refusals.
  A different response resets the streak. Success clears the Problem. Required Delivery reads retain last observed data and age while skipped.
- **Rebased branches.** `project-forge publish_draft` pushes normally. Explicit force-with-lease requires the expected remote commit and can update only the active session's granted `fleet/*` branch. The source head is implicit. The base branch and `main` are excluded.

### Agent execution

The candidate executor reports startup health after an authenticated poll during journal and worker recovery. Commands wait for recovery. Inventory runs independently. Follow [Self-update](docs/designs/fleet-self-update.md#34-health-and-rollback).

Preserve images, history, session controls and other harness capabilities. See the [runtime boundary](docs/runtime-integration.md) and [harness contract](docs/designs/fleet-harness-contract.md).

An agent configuration defines its harness, model, settings, instructions, skills, tools and environment requirements. Fleet prepares it without inheriting personal host instructions, memory, tools, hooks or settings.

Roles give agents instructions and tools. Projects can adapt or add roles, including the standard PM, worker and [reviewer](docs/designs/fleet-conversations.md#fleet-review-placement) roles.

An execution binds a configuration version, role, inputs, environment, permissions, session and any task.

Resolve defaults from the agent and role, project, then task. Explicit task choices override defaults within mandatory project requirements. Resolve conflicts under the [configuration rules](docs/configuration.md), which define authority, observations and effective settings.

Before launch, check environment compatibility and granted permissions. Resolve instructions, skills and configuration at execution start under the [source rules](#knowledge-and-rules). Later edits affect only new executions. A run can pin one revision across all steps. By default each step resolves current versions.

A conversation holds one subject, clean agent context, native harness session and message, action and interaction history. It may exist without a task. Bots, PM views, Telegram rooms, tasks and projects only group conversations. Operations and storage call a conversation a session. See the [conversation model](docs/designs/fleet-conversations.md#conversation-model).

Executions start or continue sessions as the harness allows. Task, execution and session lifecycles are distinct. [Continuation and handoff](docs/execution-continuity.md#continuation-and-handoff) preserve work across account, agent and environment changes.

Host moves start fresh with the retained handoff. Check native identity against the start command and receipts. A rejected nonterminal receipt leaves the outcome open. Pre-turn resume rejection fails after confirmed cleanup. [Codex recovery](docs/execution-continuity.md#codex-recovery) preserves queued work.

[Manual fresh-session boundaries](docs/execution-continuity.md#fresh-session-example) retain routing decisions, handoff packets and execution lineage.

Execution states are preparing, running, waiting, succeeded, failed and cancelled. Controls depend on the harness or tool.

After a native protocol turn ends, the executor drains its output and closes its owned processes before reporting the execution outcome. If a rejected host event and a completed turn leave an execution active past the shutdown grace, Fleet requests cleanup from the owning host without cancelling queued turns. Host receipts and reconciliation determine the execution outcome.

Conversation status is the state of its latest visible agent run by execution sequence. A conversation with no visible agent run is idle. Detail, list rows, membership, status filters, group and navigation counts, entity cards and search use this rule under their existing visibility scope. Tool calls remain in conversation history and resource accounting and do not determine conversation status.

Host-agent reads of queued messages and context handoffs default to the calling session. An explicit target must be that session or one it created. A bot may also target its own bot sessions and sessions attached to tasks it created or manages. A visible session outside that scope returns `403 Session belongs to another agent`. A missing or hidden target returns `404`.

**Universal Code Mode** ([design](docs/designs/fleet-code-mode.md)): every supported harness (`codex`, `claude`, `antigravity`, `acp`) runs JavaScript tool orchestration through one `code`/`poll` MCP runtime over granted Fleet tools, connections and host functions within execution authority, keeping intermediate results out of model context.

#### Persistent bots

A saved bot has a director, allowed projects, Fleet profile, versioned instructions and SOUL, and durable project-scoped memory. Settings and memory grant no new authority. Apply the profile and current grants to placement, runtime, native tools and Code Mode. Pin settings and memory revisions and execution project per turn.

Give a fresh native thread the memory body once in its instructions. A resumed Codex run with `bot_get` gets stable instructions pointing to that operation and the current memory revision after its request. Other resumed runs keep the body in their instructions.

Set `baseRevision` to the `bot.memoryRevision` read with the edited memory. Identical saves at the current or immediately preceding revision return current memory. Otherwise a stale base or intervening save returns `409 Bot memory changed. Reload before saving`.

On conflict, call `bot_get`, reconcile edits with current `bot.memory` and save using its latest `bot.memoryRevision`.

Bots work in one conversation per subject (task, question, pull request, host or trigger), with the standard queue, sender provenance, transcript, questions and execution links. Managed tasks retain their own Fleet histories.

Resume the native thread when project, workspace, host, profile and account are compatible. Otherwise use a retained handoff scoped to the execution project. Recheck authority before launching queued work or returning historical context or usage.

[PM conversations roll over](docs/execution-continuity.md#pm-rollover) between turns at a configurable turn or input-token threshold. A fresh native session gets a compact project-scoped handoff. The conversation, queue, workspace and history carry forward.

On an account-only change, resume the account's thread for this conversation if its latest run succeeded on that thread. Include the turns since that run. Other handoffs carry at most the last 12 turns.

Run now, scheduled wakes and new Needs you entries share one flow. Retain wake cause and deduplication identity. Run one turn per conversation and parallel conversations with no per-bot limit. Persist wake and schedule state across coordinator restarts.

Pause blocks future wakes. Stop requests lifecycle cancellation and reports the observed outcome. Runs shows quiet wakes and skipped, queued, failed and unconfirmed work.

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

Web shows active, waiting and historical managed tasks, bot runs, triggers, questions and errors. Fleet analytics provides lifetime and period wall time, active time, tokens and cost by bot and recorded execution project, with execution links.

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

- Live execution shows agents, locations, progress, waits and problems.
- Retain all execution history indefinitely by default for analysis and pipeline improvement, including sessions, outputs, actions, tool calls, questions, results and verification. See [call retention](docs/designs/fleet-analytics.md#system-activity).
- Deduplicate event and command prompts and skills by ID and SHA-256. Archive completed-item payloads over 8 KiB by SHA-256 in private Garage storage. Keep searchable transcripts in PostgreSQL. Roll up quota and usage after 72 hours, preserving quota proof and token accounting.
- Operators and architects inspect skill and agent configuration revisions using version control and diff tools.
- Version compatibility checks across harnesses, models, skills, tools and environments. Show incomplete and unchecked results. Block launch only on confirmed incompatibility.
- Compare agents, methods and methodologies numerically in [experiments](docs/designs/fleet-lab.md) with iteration budgets by step, task or project.
- Measure calls, duration, cost, CPU, memory, disk, failures and recovery for agents, tools, Fleet components and infrastructure, including preparation and cleanup. Link to components, tools, work areas and runs. Show missing observations.
- Host diagnosis retains the first command-poll send and result and first decisive updater probe under existing retention and grants. Correlate host, release and attempt. Use fixed outcomes and preserve unknowns. Omit payloads and credentials.
- In Hosts, show [disk capacity](docs/designs/fleet-host-cleanup.md#disk-capacity) history, burn and time to full. Route impending exhaustion to a bot-owned problem.
- Each disk-growth problem retains its [exact baseline and current aggregates](docs/designs/fleet-host-cleanup.md#disk-growth-evidence).

Record conditions and results. Keep failed runs visible. Append assessments with criteria, comparisons, limits and suitability. Link recommendations to assessments and catalogue work kinds per project or system. Runs and assessments carry comments and tags.

Architects and assisting agents write assessments. Changing recommendations requires architect authority, which architects may delegate. Agents without it ask. Changes preserve prior runs and assessments. New work reads current recommendations when choosing a method.

Agents query recommendations by work kind and project with scope fallback and resolved usage conditions. Assessments remain accessible. People and agents use [work analysis](docs/designs/fleet-lab.md#work-analysis) to inspect the work cycle, attribute resources and improve rules, tools and configurations. [Live work indices](docs/designs/fleet-analytics.md#live-work-indices) serve HAL0, agents and Live. The cost index uses known prices and marks partial coverage.

Observation confidence is separate from execution state. Lost contact means current execution is unconfirmed, not failed or cancelled; show the last known state and the uncertainty.

## System requirements

- Reliability: preserve accepted work and results. After failure, check the original operation's state and outcome before resuming, retrying safely or seeking a decision. Uncertain outcomes never authorize repeating external actions.
- [Humans administration](docs/designs/fleet-people-access.md#humans-administration) is owner-only and synchronizes human email rules in the Cloudflare Access group. Personal Lab is independently grantable, and promotion to shared Fleet requires architect authority.
- [Machine service access](docs/designs/fleet-project-access.md#machine-service-access) binds an approved machine person to the existing Fleet Access application.
  An operator manages task work within named projects or all current and future projects, without human-only or administrative authority.
  Fleet provisions, verifies and renews managed grants. The owner takes credentials once for the machine's secret store.
  Revocation removes Fleet authority immediately and queues edge cleanup. Existing manually enrolled viewer grants retain their lifecycle.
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

Signed normal-app capture and Linux replay staging support [Live, Wall and Access](deploy/design-verifier/README.md#capture-app-originals-in-a-designer-execution).

**Proposed.** The signed PDS18 updater stages fixed renderer inputs and may run one synthetic probe per [exact protected approval](deploy/design-verifier/README.md#fleet-qualification-target). Activation uses the existing broker and golden rotation and retains the previous signed payload. The receipt reports guest checks and confirmed teardown at probe time. It grants no capture or release authority.

## PDS18 database backup

Fleet takes a private PostgreSQL custom-format dump nightly at 03:30 UTC under `/backup/fleet/daily/`. It keeps seven daily and four Sunday dumps and qualifies the first successful run by restoring its archive into an isolated PostgreSQL instance.

The coordinator opens `problem:backup:missing` when it finds no completed nightly dump or the newest is older than 26 hours. An unreadable backup directory is reported as unknown. See [system management](docs/designs/fleet-system-management.md#backups).

## Verification

PRs reach `main` through the GitHub merge queue only. Workers run `/code-review` before opening, enable auto-merge after `code-review` status, and rebase on `main` without merging or stacking. Worker cancellation permits reviewed rebase recovery. An orchestrator veto holds delivery until operator resume ([delivery pipeline](docs/designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests)).

**Target — visual delivery.** Visible Fleet UI changes follow [OR-62 and OR-69](docs/design-system/owner-rules.md#rules). The full workflow requires the owner's selection before implementation. Trusted `design-approval` covers the exact PR head and merge-queue tree. Cutover requires qualified workflow, issuer and host evidence.

At intake, Fleet tasks set `completionRequirements.visualImpact` (`visual`, `unknown`, `minor-ui` or `nonvisual`). Before the first production writer, `task_update.visualImpact` can declare or promote impact. An enrolled full-design task cannot move to the fast-track. A minor UI task can move to the full workflow before its first writer.

`task_get.visualStage` reports the current stage of declared visual work. It is independent of the task's queue, wait and acceptance state.

- `design`: prepare preview evidence. Rework or a withdrawn offer returns the task here.
- `design_review`: a sealed or unsealed offer awaits the Fleet owner's choice.
- `implement`: the owner has selected a sealed or unsealed design and the admitted writer implements it. A minor UI fix starts here.
- `deliver`: successful implementation has the required evidence and proceeds through normal delivery and task acceptance. A full-design result must come from an execution admitted under the current selection. Once a managed PR is published, acceptance waits for its current head to reach the required delivery stage and selects the execution that published it. A subsequent live-check turn supplies its own verification and leaves the publishing execution as the result. Designer output is eligible for design review only.

**Minor UI fast-track.** Use `minor-ui` for local fixes to focus, spacing, copy or labels that leave the existing interaction, meaning, navigation and shared design contract intact. Review confirms that scope. Uncertain impact follows the full workflow. The fast-track skips design and design review. Before marking a PR ready, requesting merge or offering the task result, Fleet requires the implementation execution's stored original artifacts `ui-before-<head>.png`, `ui-after-<head>.png` and `ui-regression-<head>.md`, using the full candidate commit SHA in each name. A revised head needs its own evidence. The screenshots show the affected state on the same route, using the same fixture, viewport and theme on base and candidate. Capture each affected state and retain any additional pairs with the task. The report records the revisions, screenshot references, regression tests and passing results on the candidate. The reviewer checks these claims against the candidate and evidence. Normal code review, CI, delivery and live-check rules still apply.

`design_review_get` returns `state: "absent"` and `taskId` for a visible task without a sealed offer. Read again after evidence of an offer-state change. A 404 leaves offer state unknown.

A standalone unsealed card may offer one draft with retained desktop and mobile previews. The Fleet owner accepts it or requests changes in Web or Telegram. Acceptance records its artifacts for writer admission. A successful designer run leaves the task for implementation. Cards use action labels and working evidence links.

The designer's isolated preview worktree has no delivery branch or forge grant. The protected verifier classifies PR and merge-group changes independently of task declarations.

Designer tool discovery omits queue and handoff reads. The host agent endpoint returns `403 Operation is outside the Fleet designer grant` for either call before session binding.

Every change passes `scripts/check.sh` (`pnpm run check`), the same in CI and locally ([checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change)).

The `go` part runs `go generate` (no diff), `go vet`, four builds with `CGO_ENABLED=0`, `go test ./...` (design rules, pure logic and schema drift), and `node tests/trial/run.ts` (11 coordinator binary checks over HTTP and SSE on a fresh database). The `app` part typechecks, bundles and runs unit tests.

Smoke and schema drift checks start PostgreSQL test servers from `PATH` or `/usr/lib/postgresql`.

CI requires `go` and `app` on every PR and merge group, about a minute each, with no test selection or race build. After merge, release builds archives and runs Linux selftests and the migration check.

`pnpm run build` runs `app:build` (typecheck and bundle) and `go:build` (the four Go binaries in `go/bin/`).

For behavior changes, the task names the check (`Landing: wait — live check: <what>`) and the worker runs it on `https://fleet.ufobe.com` after landing.

Workers add tests only if the task asks. Use a design rule, pure logic test or smoke step within the check's minute. Delete tests that fail and then pass on the same head in the next change. This rule overrides specq testing.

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
