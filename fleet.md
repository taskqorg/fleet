# Fleet

Fleet performs work through agents across projects. This contract defines Fleet's core invariants and target architecture. Linked subsystem specifications define detailed requirements. See the [specification guide](docs/README.md) for each topic's editing home.

Implementation and deployment evidence establishes what has shipped.

## Principles

- **R1 Shared rules.** [specq](https://github.com/taskqorg/specq) governs engineering, design and documentation. [Fleet document governance](docs/designs/fleet-docs-governance.md) defines the project paths and document kinds.
- **R2 Shared core.** Every system operation is a tool over one core state; a data layer serves queries. Human interfaces, pipelines and agents use the same tools and data, each within its own permissions. Interfaces add no operations of their own.
- **R3 System requirements.** [Reliability, authority and resources](#system-requirements) apply to every block.
- **R4 Design depth.** Agree on each level's parts, responsibilities and relationships before detailing any part. Revisit earlier levels when needed. Existing product implementations and contracts are evidence to assess, not a template for Fleet's structure.
- **R5 Observability.** Instrument every system component and operation, including agents, tools and infrastructure. Retain queryable history for diagnosis, resource attribution and improvement under [observation and evaluation](#observation-and-evaluation).
- **R6 Minimal mechanisms.** Agents act through supplied instructions, context and tools, invoking pipelines when useful. Fleet provides execution control, data access and observable history for improvement. Structure only what it must coordinate and recover; domain workflows and methodologies remain configurable, not mandatory system stages.
- **R7 Agentic first.** Every new capability reaches agents first through the shared core (R2). Its human interface follows. Agents carry out delegated actions within verified scope, reuse authorization for that scope, and verify the result. When a decision is missing, obtain it through Questions and continue the work under the resulting authority. See [delegated operations](docs/designs/fleet-people-access.md#delegated-operations).

## Product purpose

Fleet exists to run, evaluate and compare harnesses, models and coordination methods in Lab, and turn proven ones into controlled, observable project capabilities across four connected stages:

- **Fast Lab evaluation:** benchmark models, harnesses, prompts and pipelines on curated use cases, real work cases and code benchmarks to establish repeatable quality, latency and cost evidence.
- **Proven method catalogue:** register workflows and methods with explicit lifecycle statuses (`experimental`, `recommended`, `deprecated`), usage conditions and project or system defaults.
- **Project and task accounting:** execute and track real tasks across connected projects, retaining full execution history, costs and metrics to diagnose problems and convert recurring failures into new Lab cases.
- **Controlled agent tools:** expose configured pipelines and recommended methods as agent-callable tools over the shared core so agents and operators run proven methods under Fleet authority and accounting.

## Operator interface

Deliver web interfaces for operators and architects first, across all projects. Windows, macOS and Linux apps later reuse the UI and operations. Follow the [delivery order](docs/designs/fleet-stack.md#delivery-order-and-change-cycles).

See [workspace navigation and installation](docs/contracts/operator-interface.md#operator-interface).

Discuss and assign work primarily in ordinary product manager (PM) conversations. Choose an agent with role-specific instructions, tools and project access. These conversations can span related projects and are distinct from permanent project channels. They have no separate request object.

Operators configure projects and tasks, track work and spend, resolve decisions and inspect and accept results. The [operator interface contract](docs/contracts/operator-interface.md#operator-interface) defines bot navigation, spending and live list behavior; the [principles card](docs/design-system/owner-rules.md#principles-card) governs how screens support glance and independent operator checks.

## Architect interface

Architects configure and qualify the agents, capabilities, environments and resources available to operators. They grant scoped access, retain assessments as knowledge and change recommendations through a separate authorized action. See the [architect interface contract](docs/contracts/operator-interface.md#architect-interface).

## Shared core

### Work management

A project groups a product or area's goal, context, rules and work. Follow the [project context](docs/configuration.md#project-context) baseline for files, materials and reusable methods.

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
  The owner inbox receives only classified actions and decisions that require the owner's authority. Delivered results that need human acceptance use task state and carry acceptance evidence. See [task lifecycle](docs/contracts/task-lifecycle.md#result-selection-and-acceptance).
  Apply the [same answer authority](docs/designs/fleet-people-access.md#question-answer-authority) to every question. Use the addressee and blocker kind to route the question. Record missing prerequisites in the task's wait reason or its existing Problem. Record the actual actor and preserve waiting work and audit history.
- Results: retain accessible materials and checks linked to their task and execution. Projects choose repositories, file or object storage, or external systems as destinations; Fleet need not store every artifact itself.
- Artifact delivery preserves stored bytes, access rules and verification evidence. See [result artifact handling](docs/contracts/task-lifecycle.md#result-artifact-handling).
- Completion: distinguish creation, verification and publication; enforce the task's requirements under project rules.

The queue advances automatically when dependencies, a suitable executor and environment, granted access and resource limits permit. Human decisions or project rules may require a pause.

Creation, review and rework preserve earlier results and checks. Only task-bound `agent_run` executions count as attempts.

Tasks run independently of the PM session or window. Agent completion alone cannot establish acceptance.

Project and task rules govern acceptance. Select primary work with verified results and required delivery evidence under those rules. Operators can inspect and intervene. Follow [result selection and acceptance](docs/contracts/task-lifecycle.md#result-selection-and-acceptance) and [recovery and reconciliation](docs/contracts/task-lifecycle.md#recovery-and-reconciliation).

#### YouTrack project handoff

A verified YouTrack handoff wakes the project PM bot in the correlated task conversation under the project's connection grant. Follow [YouTrack project handoff](docs/contracts/task-lifecycle.md#youtrack-project-handoff).

#### Task states

| State | Meaning |
|---|---|
| Queued | Accepted for execution, awaiting launch. |
| In progress | An agent, tool or pipeline is doing the work. |
| Waiting | Continuation needs an answer, dependency result or external condition. |
| Paused | The operator intentionally halted progression; resumption requires permission. |
| Completed | The required result is accepted. An installed delivery can also complete with a separately recorded [delivery gap](docs/contracts/task-lifecycle.md#recovery-and-reconciliation). |
| Failed | Execution ended without the required result; automatic continuation has stopped. |
| Cancelled | A decision ended further work on the task. |

Show wait reasons, release conditions and separate review, merge and deployment stages. Pause and cancellation fence new work. External effects and unconfirmed executions require their own evidence. Follow the [task transition rules](docs/contracts/task-lifecycle.md#task-states).

#### Project publishing

Use project-scoped connections and publishing operations for GitHub and GitLab. Fence mutations on exact heads, require verified review and obey CI and merge policy. The [project publishing contract](docs/contracts/project-publishing.md) defines provider behavior, retry authority and delivery evidence.

### Agent execution

See [execution and dispatch](docs/contracts/execution-and-dispatch.md) for readiness, placement, native turn recovery and session reads.

Preserve images, history, session controls and other harness capabilities. See the [runtime boundary](docs/runtime-integration.md) and [harness contract](docs/designs/fleet-harness-contract.md).

An agent configuration defines its harness, model, settings, instructions, skills, tools and environment requirements. Fleet prepares it without inheriting personal host instructions, memory, tools, hooks or settings.

Roles give agents instructions and tools. Projects can adapt or add roles, including the standard PM, worker and [reviewer](docs/designs/fleet-conversations.md#fleet-review-placement) roles.

An execution binds a configuration version, role, inputs, environment, permissions, session and any task.

Resolve defaults from the agent and role, project, then task. Explicit task choices override defaults within mandatory project requirements. Resolve conflicts under the [configuration rules](docs/configuration.md), which define authority, observations and effective settings.

Before launch, check environment compatibility and granted permissions. Resolve instructions, skills and configuration at execution start under the [source rules](#knowledge-and-rules). Later edits affect only new executions. A run can pin one revision across all steps. By default each step resolves current versions.

A conversation holds one subject, clean agent context, native harness session and message, action and interaction history. It may exist without a task. Bots, PM views, Telegram rooms, tasks and projects only group conversations. Operations and storage call a conversation a session. See the [conversation model](docs/designs/fleet-conversations.md#conversation-model).

Executions start or continue sessions as the harness allows. Task, execution and session lifecycles are distinct. [Continuation and handoff](docs/execution-continuity.md#continuation-and-handoff) preserve work across account, agent and environment changes.

Execution states are preparing, running, waiting, succeeded, failed and cancelled. Controls depend on the harness or tool.

**Universal Code Mode** ([design](docs/designs/fleet-code-mode.md)): every supported harness (`codex`, `claude`, `antigravity`, `acp`) runs JavaScript tool orchestration through one `code`/`poll` MCP runtime over granted Fleet tools, connections and host functions within execution authority, keeping intermediate results out of model context.

#### Persistent bots

Bots run durable subject conversations under their director, profile and current project grants. Settings and memory confer no authority. The [persistent bot contract](docs/contracts/persistent-bots.md) defines memory, routing and automation.

##### HAL0 operations duty

See [HAL0 duty](docs/contracts/fleet-operations.md#hal0-operations-duty).

### Environments

An environment provides:

- Compute: machine, OS and available resources.
- Software: installed programs, dependencies and capabilities.
- Workspace: project files, checkout or worktree, inputs and results.
- Interaction: terminal, browser, APIs and desktop control through computer use (CUA).
- Access: available data, accounts and external services.
- R-PROJECT-SITE-ACCESS. Project settings declare site access by exact HTTPS origin, role and scope. Separate grants govern live and preview access. See [site access grants](docs/contracts/managed-browser.md#site-access-grants).

Manage its lifecycle: prepare, check readiness, make available for work, preserve or release. Track [working area ownership and cleanup](docs/execution-continuity.md#working-areas); preserve required results and history before release. A task completes only when its result reaches its destination.

Agents specify environment requirements; [work allocation](docs/work-allocation.md) selects eligible configurations and local or remote environments across registered hosts. Support the [distributed deployment](docs/deployment.md), including intermittently connected computers. An agent configuration need not bind to one machine.

Agents primarily work in dedicated environments. An environment may serve multiple tasks; isolate working files and concurrent actions where conflicts are possible. A separate machine per task is not required. People can connect to observe or intervene, including through a desktop when available.

A personal desktop may be explicitly connected as an environment; an agent can request access. Shared desktop work with a person is not a primary scenario.

### Tools and pipelines

Distinguish [capability, method and tool](docs/configuration.md#capabilities-methods-and-tools): the expected outcome, its implementation and its callable interface. A pipeline is a system-executed process implementing a method, not a list of instructions for its caller to execute.

- Catalogue: describe tools, methods and pipelines, their purpose, inputs, results, usage conditions and current recommendations.
- Connections: provide access to harness tools, MCP, external APIs, system services and Fleet's own operations and data. Credentials stay in connections, tools and environments, outside versioned files; agents receive capability through tools, never credentials.
- Pipelines: structured text definitions compose agents, tools, programs and pipelines through steps, dependencies, executors, inputs and outputs. Keep definitions, step instructions and run state separate; the system coordinates steps and result transfer. A pipeline may be exposed as an agent tool: the caller uses its description and results, not its steps.
- Execution and results: start operations, track state and retrieve results. Pipeline views show the definition and run state without a separate workflow definition.
- The [pipeline runtime contract](docs/contracts/pipeline-runtime.md) defines invocation, history, activation and persistence.

Architects manage the catalogue, pipelines and [connections](docs/connections.md); a connection holds service access, accounts, credentials and limits. Operators bind granted connections to project resources. Missing access is a question: binding changes address operators, new grants and connections address architects.

Lab and project runs share a runtime. Independent steps may run concurrently within resource limits. Rerun and reuse depend on confirmed outcomes, inputs and effective configuration. Follow [step execution and reruns](docs/contracts/pipeline-runtime.md#step-execution-and-reruns).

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
- [Payload retention](docs/contracts/fleet-operations.md#payload-retention) preserves searchable records and resource accounting.
- Operators and architects inspect skill and agent configuration revisions using version control and diff tools.
- Version compatibility checks across harnesses, models, skills, tools and environments. Show incomplete and unchecked results. Block launch only on confirmed incompatibility.
- Compare agents, methods and methodologies numerically in [experiments](docs/designs/fleet-lab.md) with iteration budgets by step, task or project.
- Measure calls, duration, cost, CPU, memory, disk, failures and recovery for agents, tools, Fleet components and infrastructure, including preparation and cleanup. Link to components, tools, work areas and runs. Show missing observations.
- [Fleet operations](docs/contracts/fleet-operations.md#host-diagnosis-and-capacity) defines host, release and capacity evidence.

Record conditions and results. Keep failed runs visible. Append assessments with criteria, comparisons, limits and suitability. Link recommendations to assessments and catalogue work kinds per project or system. Runs and assessments carry comments and tags.

Architects and assisting agents write assessments. Changing recommendations requires architect authority, which architects may delegate. Agents without it ask. Changes preserve prior runs and assessments. New work reads current recommendations when choosing a method.

Agents query recommendations by work kind and project with scope fallback and resolved usage conditions. Assessments remain accessible. People and agents use [work analysis](docs/designs/fleet-lab.md#work-analysis) to inspect the work cycle, attribute resources and improve rules, tools and configurations. [Live work indices](docs/designs/fleet-analytics.md#live-work-indices) serve HAL0, agents and Live. The cost index uses known prices and marks partial coverage.

Observation confidence is separate from execution state. Lost contact means current execution is unconfirmed, not failed or cancelled; show the last known state and the uncertainty.

## System requirements

- Reliability: preserve accepted work and results. After failure, check the original operation's state and outcome before resuming, retrying safely or seeking a decision. Uncertain outcomes never authorize repeating external actions.
- [Humans administration](docs/designs/fleet-people-access.md#humans-administration) is owner-only and synchronizes human email rules in the Cloudflare Access group.
- [Person groups](docs/designs/fleet-people-access.md#person-groups) give roster members project and resource access through membership managed by the owner or an authorized architect. Fleet resolves current membership at use and audits each change.
- [Machine service access](docs/designs/fleet-project-access.md#machine-service-access) binds an approved machine person to the existing Fleet Access application.
  A machine operator acts within its resource grants and each operation’s declared authority.
  Fleet provisions, verifies and renews managed grants. The owner takes credentials once for the machine's secret store.
  Revocation removes Fleet authority immediately and queues edge cleanup. Existing manually enrolled viewer grants retain their lifecycle.
- An authority refusal may depend only on the actor’s grant on the resource, a setting of the resource that its owner set, the actor being the party whose work is judged, or secret material entering a model’s context.
- People, service credentials and agent runs use the grants and settings that apply to the operation. Execution permissions are the intersection of project grants, agent configuration and explicit task choices. Instructions define behavior and grant no permissions. See the [authority audit](docs/designs/fleet-people-access.md#actor-refusal-audit).
- History access: execution history is project data. Operators read it within their project grants. Architects can read it all for evaluation.
- Resources: account for CPU, memory, disk, provider quotas and budgets in concurrent work, lab runs and preparation. [Balance work](docs/work-allocation.md) by eligible host load and retain a separate home per harness. Explain choices and waits. Operators steer placement, harness use and concurrency via interfaces or authorized agents. Refresh quota readings used during placement.

Routine work advances automatically. People resolve substantive decisions and exceptions beyond the system's authority; project acceptance rules still apply.

### State reconciliation

- **R-STATE-RECONCILIATION.** Fleet repairs a stuck state when it can observe the subject, preserve the work and apply an already decided outcome.
  It never accepts or cancels work, closes a change or deletes data as a self-repair. Otherwise it keeps one Problem for the cause.
  A recovery card offers only controls that pass the checks used to apply them. An accepted control applies the action or records its fenced dispatch in the same transaction.
  Zero eligible controls, including a recovery route with only cancellation left, is a Fleet fault owned by Problems duty.
  Owner copy describes the observed state and available actions in Fleet terms.
- A retained installation settles as delivered with any verification gap named and with the existing acceptance authority. A managed rebase of an eligible draft can proceed through the delivery ladder. Review of its new head follows the push.

Every stored reconciliation fact names its live subject, key, re-check trigger and owner. Existing owners extend this register when they retain a new fact.

| Stored fact | Live subject | Key | Re-check trigger | Owner |
|---|---|---|---|---|
| Work stall and its decision | Task and latest execution, source question or system stall | Stall episode and subject key | Task liveness audit, card read and answer | Work stall audit |
| Delivery recovery and its decision | Published change and primary worker | Task, repository, change, branch and head | Delivery observation, card read and answer | Delivery recovery pass |
| Publishing authority decision | Project grant and exact delivery target | Problem cause, policy and target | Publishing observation, reader watchdog, card read and answer | Publishing blocker reconciliation |
| CI retry receipt | Required check on the published head | Repository, change, head, workflow run and attempt | Answer, CI work kit dispatch and provider readback | Publishing CI recovery |
| Delivery proof verdict | Task and exact published head | Task and proof fingerprint | Explicit settlement after live provider readback | Task lifecycle and delivery observer |
| Installation and verification gap | Installed change and required live check | Task, published head, installation and check key | Delivery and worker result wakes | Task lifecycle reducer |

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
- One Go module (`go/`), one `go.sum`; builds use `-mod=readonly`; the default checksum database stays on; `govulncheck` runs once a day on main (`vuln.yml`). A failed run, or none for two days, is one Problem on the coordinator's list until a run succeeds (`watchVulnCheck` in `go/coordinator/delivery_history.go`).
- Contract types are generated from `contracts/*.schema.json` by `go/gen`; the Go files (`go/contract/*_gen.go`) are committed and CI fails when `go generate` changes them. A conflict in a generated file is resolved by running `go generate`, never by hand.
- Release binaries are built with `-trimpath` in one Linux CI job, each with a SHA-256 file: the coordinator, the executor and the gateway for linux/amd64 and darwin/arm64. No macOS runner.
- Checks per change: build, static checks, fast Go and app unit tests and one smoke of the real coordinator, executor and gateway (`tests/trial/run.ts`) ([checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change)).

## PDS18 renderer qualification

See [renderer qualification](docs/contracts/fleet-operations.md#pds18-renderer-qualification).

## PDS18 database backup

Fleet preserves database backups and restore evidence. See [database backup](docs/contracts/fleet-operations.md#pds18-database-backup).

## Verification

PRs reach `main` through the GitHub merge queue only. Workers run `/code-review` before opening, enable auto-merge after `code-review` status, and rebase on `main` without merging or stacking.

Managed draft rebases use the delivery ladder and receive exact-head review after publication. Worker cancellation permits reviewed rebase recovery on ready PRs. An orchestrator veto holds delivery until operator resume ([delivery pipeline](docs/designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests)).

Visible Fleet UI changes follow the [visual delivery contract](docs/contracts/operator-interface.md#visual-delivery), including owner selection and exact-candidate evidence where required.

Every change passes `scripts/check.sh` (`pnpm run check`), the same in CI and locally ([checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change)).

The `go` part runs `go generate` (no diff), `go vet`, builds with `CGO_ENABLED=0`, `go test ./...` (design rules, pure logic and schema drift), and `node tests/trial/run.ts` (the [smoke](tests/README.md): coordinator, executor and gateway on a fresh database). The `app` part typechecks, bundles and runs unit tests.

The required `go` CI job also runs one Chromium smoke of the built app, `tests/ui/app.check.ts`, on its coordinator and PostgreSQL fixture ([tests](tests/README.md)).

Smoke and schema drift checks start PostgreSQL test servers from `PATH` or `/usr/lib/postgresql`.

CI requires `go` and `app` on every PR and merge group. A merge group may reuse both successful PR checks for an identical tested Git tree. Once admitted to the PDS18 runner group, pushes to `main` run both checks on its warm pool. See [checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change).

The [release train](docs/designs/fleet-delivery-pipeline.md#4-automatic-release) releases the runtime changes on `main` together, an hour after the first merge that somebody waits for. A host protocol schema change or the label `release:now` or `security` dispatches a release at once. The web alone releases when no server change waits. A manual dispatch handles urgent releases. Documentation and other non-runtime changes alone skip publication and host updates. Native releases build archives and run Linux selftests and the migration check.

`pnpm run build` runs `app:build` (typecheck and bundle) and `go:build` (Go binaries in `go/bin/`, including the standalone [fleet-watch](go/watch/README.md) client).

For behavior changes, the task names the check (`Landing: wait — live check: <what>`) and the worker runs it on `https://fleet.ufobe.com` after landing.

### Tests

This rule binds whoever asks for a test: the task brief, the review, the master and the worker. It overrides specq testing.

- A requested test is a design rule, pure logic or a smoke step, and it is fast: running the Go tests is expected to take up to 20 s, and a slower run is a warning, not a failure ([checks per change](docs/designs/fleet-delivery-pipeline.md#checks-per-change)).
- The number of tests has a limit per kind in [tests/limits.txt](tests/limits.txt): Go tests, test files that reach the test PostgreSQL (`openTestCoordinator`, `cloneTestDB`, `ensureTestPostgres`), and UI and smoke tests. Design rule [S12](go/coordinator/DESIGN_RULES.md) fails when a count is above its number, and in a pull request also when it is below.
- A change that removes tests lowers the number in the same change. A new test replaces an old one; a number goes up only on the owner's answer to a new Fleet question, named on its line. CI compares the numbers with the base, the reviewer checks the answer.
- Proof of a fix lives in the PR, as the same check run on base and on head, not in the permanent suite.
- There is no test for a fixed bug.
- A worker adds a test only when the task or the review asks for one within this rule. A test that fails and then passes on the same head is deleted in the next change.

## Subsystem contracts

| Subsystem | Detailed rules |
|---|---|
| Work management | [Task lifecycle](docs/contracts/task-lifecycle.md) |
| Telegram decisions and results | [Telegram cards](docs/contracts/telegram-cards.md) |
| Publishing and CI recovery | [Project publishing](docs/contracts/project-publishing.md) |
| Worker placement and runtime | [Execution and dispatch](docs/contracts/execution-and-dispatch.md) |
| Bot memory and automation | [Persistent bots](docs/contracts/persistent-bots.md) |
| Browser grants and readiness | [Managed browser access](docs/contracts/managed-browser.md) |
| Pipeline execution | [Pipeline runtime](docs/contracts/pipeline-runtime.md) |
| Host operations and backups | [Fleet operations](docs/contracts/fleet-operations.md) |
| Operator and architect workflows | [Interface and visual delivery](docs/contracts/operator-interface.md) |
| Signature: who acted | [Signature](docs/contracts/signature.md) |
| External agents (Codex, Claude Code, Antigravity) | [External agents](docs/contracts/external-agents.md) |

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
