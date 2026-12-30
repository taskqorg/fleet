# Specification guide

[Fleet](../fleet.md) defines the core invariants, architecture boundaries and subsystem map. For a feature or bugfix, read and edit the target that owns the affected rule. The domain contracts under `docs/contracts/` are binding subsystem specifications. Files in the last column hold older or partial text that the [docs rework](designs/fleet-docs-governance.md#rework-plan) folds into the target. Verify shipped behavior against the implementation. See [docs governance](designs/fleet-docs-governance.md) for document kinds and what an agent may add.

## Topics

| Topic | Target file | Summary | Merges into the target |
|---|---|---|---|
| Waves of refactoring | [waves.md](waves.md) | Which decisions are being moved onto one owner, with the number of copies at the start and now. | none |
| Task lifecycle | [contracts/task-lifecycle.md](contracts/task-lifecycle.md) | Result artifacts, acceptance, recovery, durable wakes, YouTrack handoff and task transitions. | none |
| Project publishing | [contracts/project-publishing.md](contracts/project-publishing.md) | Managed GitHub and GitLab publishing, exact-head review, diagnostics and CI recovery. | none |
| Execution and dispatch | [contracts/execution-and-dispatch.md](contracts/execution-and-dispatch.md) | Executor readiness, worker model preference, native turn recovery, and conversation status and reads. | none |
| Persistent bots | [contracts/persistent-bots.md](contracts/persistent-bots.md) | Bot memory, session and wake admission, automation scheduling and attribution. | none |
| Managed browser access | [contracts/managed-browser.md](contracts/managed-browser.md) | Browser grants, runtime readiness, private scenes and production verification restrictions. | none |
| Pipeline runtime | [contracts/pipeline-runtime.md](contracts/pipeline-runtime.md) | Invocation lineage, history, activation, persistence and step reruns. | none |
| Fleet operations | [contracts/fleet-operations.md](contracts/fleet-operations.md) | HAL0 duty, payload retention, host evidence, PDS18 renderer qualification and backups. | none |
| Shared interface behavior and visual delivery | [contracts/operator-interface.md](contracts/operator-interface.md) | Workspace installation, operator and architect roles, list behavior and visual admission. | none |
| Fleet glossary | [Shared vocabulary](../contracts/README.md#fleet-glossary) | Canonical labels, meanings, aliases and their owning specifications. | none |
| Signature: who acted | [contracts/signature.md](contracts/signature.md) | The one short form that names an agent, its work and for whom, and where it stands. | none |
| External agents | [contracts/external-agents.md](contracts/external-agents.md) | Unified External Agents standard for all projects: client/role matrix, Tight H14 update continuity, Hub and local routes, authority, diagnostics, full lifecycle and adding clients. | none |
| IA & user journeys | [designs/fleet-ia-and-journeys.md](designs/fleet-ia-and-journeys.md) | Closed navigation map, Lab-first evaluation model, Core Journeys `J1`–`J5`, and agentic method. | none |
| Benchmarks & real-work cases | [benchmarks/llm-code-benchmarks.md](benchmarks/llm-code-benchmarks.md) | Coding benchmark tracks (`llm-code-benchmarks.json`) and Hermes real-work use cases ([real-work-use-cases.md](benchmarks/real-work-use-cases.md)); DAM use cases ([dam-use-cases.md](benchmarks/dam-use-cases.md)). | none |
| Lab | [designs/fleet-lab.md](designs/fleet-lab.md) | Experiments over examples, variants, evaluators and budgets, Promote, the `/lab` screen, work analysis. | |
| Analytics | [designs/fleet-analytics.md](designs/fleet-analytics.md) | Work queries, live series and the price table for estimated money. | none |
| Asset pipelines | [designs/fleet-asset-pipelines.md](designs/fleet-asset-pipelines.md) | Provider keys into connections, deleting AssetQ, registry statuses, Meshy and image pipelines with Blender, character. | |
| Operator app | [designs/fleet-operator-app.md](designs/fleet-operator-app.md) | Operator and architect workflows, app sections, live change feed and retirement coverage. | none |
| View URLs and list path | [designs/fleet-view-urls-and-list-path.md](designs/fleet-view-urls-and-list-path.md) | How a view URL is built and parsed; the filtered list path and its check. | none |
| Conversations | [designs/fleet-conversations.md](designs/fleet-conversations.md) | Conversation model (one conversation per line of work; bots, PM, rooms and tasks group them), task history, paging, typed transcript blocks, question and result cards, the Results page. | |
| People and access | [designs/fleet-people-access.md](designs/fleet-people-access.md) | People, identity, per-host secrets, holders, subscriptions and logins, isolation layers, take, dispatch, intake, readings, budgets, provider terms. | none |
| Data foundation | [designs/fleet-data-foundation.md](designs/fleet-data-foundation.md) | Postgres store, typed tasks and executions, artifact store, ingest, isolation; to split into store, ingest and isolation. | [state-ownership.md](state-ownership.md), [designs/fleet-data-foundation-review/phase3/live-findings.md](designs/fleet-data-foundation-review/phase3/live-findings.md) |
| Data layer | [designs/fleet-data-layer.md](designs/fleet-data-layer.md) | Instant screens: the read mirror, one view operation per screen, the change stream as the only reread, server queries indexes serve under RLS. | [design-system/pages/home.md](design-system/pages/home.md) |
| History | [designs/fleet-history.md](designs/fleet-history.md) | One history for every scope: activity entries written by one trigger function, `history_view` with scope filters, folding and cursors, the History screens and the Atlas projection. | [Atlas](design-system/pages/atlas.md), [History](design-system/pages/history.md), [Time](design-system/pages/time.md) |
| Connections | [designs/fleet-connections.md](designs/fleet-connections.md) | API key connections, the Fleet gateway, per-run tokens, call methods, file transfer. | [connections.md](connections.md) is a compatibility link; the target holds all rules. |
| Project resource access | [designs/fleet-project-access.md](designs/fleet-project-access.md) | Access servers, grants of a project's database and files, the owner's one approval, the provisioner and its recipes, probes, revoke. | none |
| Agent access and infrastructure changes | [designs/fleet-agent-changes.md](designs/fleet-agent-changes.md) | Proposal for agent-made access and infrastructure changes with owner approval; built: `host_read`, counts from the coordinator's journal and its PostgreSQL activity. | none |
| Project apps | [designs/fleet-project-apps.md](designs/fleet-project-apps.md) | A project's own application calls its pipelines: app identity and key, the app route, inputs by reference, callback, limits, attribution by app, API-step pricing. | none |
| Triggers | [designs/fleet-triggers.md](designs/fleet-triggers.md) | Timed and change wakes of a conversation or a bot: one trigger table, the pass, presets, monitoring, one message per work item. | [System › Triggers](design-system/pages/system.md#layout) |
| Telegram channel | [designs/fleet-telegram.md](designs/fleet-telegram.md) | People talk to Fleet sessions from Telegram: the telegram connection, lossless intake, linked people, rooms, work items and the conductor, replies and the outbox. | none |
| PilotQ Telegram cards | [contracts/telegram-cards.md](contracts/telegram-cards.md) | Card layout, numbering, actions, previews and answer history. | none |
| Stack | [designs/fleet-stack.md](designs/fleet-stack.md) | Go for every service and the migration order, delivery order, rule delivery, toolchain (D1-D4), MCP subcommands; split parts: [contracts](designs/fleet-contracts.md), [Go code](designs/fleet-go-code.md), [trial](designs/fleet-stack-trial.md). | none |
| Architecture standard | [designs/fleet-standard.md](designs/fleet-standard.md) | One way per layer (S1-S10: schema, queries, transactions, operations, state machines, background work, host protocol, MCP, app, enforcement) and the stages that move the code onto it; enforced by coordinator design tests. | none |
| Executor delivery | [designs/fleet-executor-delivery.md](designs/fleet-executor-delivery.md) | Executor release files built in CI, trust, and how a host fetches them. | none |
| Self-update | [designs/fleet-self-update.md](designs/fleet-self-update.md) | Release by tag with provenance, the `fleet-update` timer on every host, PDS18 order, rollback, `autoUpdate`, versions in `hosts_list`. | none |
| Host updates | [designs/fleet-host-updates.md](designs/fleet-host-updates.md) | One procedure for everything a host runs: component pins per kind, proposal, offline and host qualification, release, watch and revert, the per-host update history. | none |
| Delivery pipeline | [designs/fleet-delivery-pipeline.md](designs/fleet-delivery-pipeline.md) | Merge queue and ruleset, stacked and flaky rules, automatic release per green `main` batch, faster host pickup, poll smoke on PDS18. | none |
| Host updates | [designs/fleet-host-updates.md](designs/fleet-host-updates.md) | One procedure for everything a host runs (Fleet release, agent CLIs, host tools), and release pacing: parts by content digest, urgency classes, the daily window. | none |
| Definition editors | [designs/fleet-definition-editors.md](designs/fleet-definition-editors.md) | Agents, pipelines and the catalogue as store revisions with drafts, conflicts, a one-way mirror to a private config repository, and the editor operations. | [design-system/patterns/definition-editor.md](design-system/patterns/definition-editor.md) |
| Host cleanup | [designs/fleet-host-cleanup.md](designs/fleet-host-cleanup.md) | Run marker and run temporary directory, the hourly sweep of session directories and `/tmp`, release retention, `mcp connection` lifetime, swap and top consumers in `host-saturation`, one test PostgreSQL per machine. | none |
| Telemetry | [designs/fleet-telemetry.md](designs/fleet-telemetry.md) | One span per operation across all services, trace context, process CPU and memory, the rules pass and telemetry operations. | |
| Error tracking | [designs/fleet-error-tracking.md](designs/fleet-error-tracking.md) | Bugsink for browser and server errors: the `/api/errors` tunnel, `sentry-go`, the `bugsink` connection, alerts as problems, source maps, project onboarding. | |
| System management | [designs/fleet-system-management.md](designs/fleet-system-management.md) | Host remove, archive, delete and purge, worktree removal on delivery, problems with a bot owner, backups, the audit journal and the System screen. | |
| PM agent | [designs/fleet-pm-agent.md](designs/fleet-pm-agent.md) | Director-scoped agent tools, task tools, Held tasks, focus, watch mode. | [system-operations.md](system-operations.md), [execution-contract.md](execution-contract.md) |
| Swarm | [designs/fleet-swarm.md](designs/fleet-swarm.md) | [External-agent quickstart](designs/fleet-swarm.md#external-agent-quickstart), coordination strategies, shared board, Swarm views and Lab evaluation. | none |
| Code mode | [designs/fleet-code-mode.md](designs/fleet-code-mode.md) | The `code` and `poll` executor MCP tools: JavaScript with Fleet tools and connections as functions, for every harness; profile `codeMode`. | none |
| Orchestration | [orchestration.md](orchestration.md) | Coordination semantics over executions. | none |
| Allocation and balancing | [work-allocation.md](work-allocation.md) | Where and on what new work runs: hosts, subscriptions, model classes; intake, project pins, preferences, `balance_*` operations, the System Balancing screen. | none |
| Agent programmes compared | [agent-programmes.md](agent-programmes.md) | How to compare Claude, Codex and Antigravity on one real task, and a card for each. | none |
| Balancing screen | [design-system/pages/balancing.md](design-system/pages/balancing.md) | Ordinary coding order and allocation controls. | none |
| Configuration | [configuration.md](configuration.md) | Where settings live and resolve: project settings and defaults, project setup and readiness, capabilities and pipelines, host settings. | none |
| Deployment | [deployment.md](deployment.md) | Physical responsibility boundaries and hosts. | none |
| Runtime integration | [runtime-integration.md](runtime-integration.md) | Responsibility boundaries for agent execution. | [runtime-boundary-review.md](runtime-boundary-review.md), [harness-session-comparison.md](harness-session-comparison.md), [agentq-reuse-boundary.md](agentq-reuse-boundary.md), [agent-tools-inventory.md](agent-tools-inventory.md), [component-reuse-review.md](component-reuse-review.md) |
| Production harnesses | [designs/fleet-harness-contract.md](designs/fleet-harness-contract.md) | Minimum production adapter contract and source coverage for Claude Code, Codex and Antigravity. | none |
| Execution continuity | [execution-continuity.md](execution-continuity.md) | Preserving work and continuing after an execution stops. | none |
| Coordinator build | [coordinator-build.md](coordinator-build.md) | Local build, test and run of the coordinator. | none |
| Executor build | [executor-build.md](executor-build.md) | Executor build and checks. | none |
| Infrastructure | [infrastructure-build.md](infrastructure-build.md) | PDS-18 installation and release path. | none |
| PDS Codex environment | [pds-codex-environment.md](pds-codex-environment.md) | Second native environment on PDS-18. | none |
| Prototype plan | [prototype-implementation-plan.md](prototype-implementation-plan.md) | T1–T16, cited by executor and coordinator code; deleted when code stops citing it. | [architecture-breadth-plan.md](architecture-breadth-plan.md), [project-pipeline-prototype.md](project-pipeline-prototype.md), [spec-coverage-review.md](spec-coverage-review.md); to `evidence/` if still cited: [test-results-T1-T16.md](test-results-T1-T16.md), [multiharness-native-evidence.md](multiharness-native-evidence.md), [multiharness-resume-repair.md](multiharness-resume-repair.md), [multiharness-repaired-native-evidence.md](multiharness-repaired-native-evidence.md) |
| Use cases | [use-cases.md](use-cases.md) | Accepted scenarios for the system. | none |
| Docs governance | [designs/fleet-docs-governance.md](designs/fleet-docs-governance.md) | Document kinds, what an agent may add, the docs report, the rework plan. | none |
| Design system | [design-system/README.md](design-system/README.md) | How design work is done; start here for any UI work. | none |
| Owner rules | [design-system/owner-rules.md](design-system/owner-rules.md) | The owner's design rules; read first in every design or UI session. | [design-system/owner-rules-table.md](design-system/owner-rules-table.md) |
| Design principles | [design-system/principles.md](design-system/principles.md) | Usability rules every screen follows. | none |
| Tokens | [design-system/tokens.md](design-system/tokens.md) | Colour, type, spacing, radius, elevation, motion. | none |
| Interface inventory | [design-system/inventory.md](design-system/inventory.md) | What people must see, configure, choose and decide. | none |
| Product map | [design-system/product-map.md](design-system/product-map.md) | Each capability and route: rail section, screen, built state, prod state, operations. | none |
| Design decisions | [design-system/decisions.md](design-system/decisions.md) | Owner design decisions with options and reasons. | none |
| Controls | [design-system/controls/README.md](design-system/controls/README.md) | One file per control, for example [button](design-system/controls/button.md). | none |
| Patterns | [design-system/patterns/README.md](design-system/patterns/README.md) | Compositions of controls for recurring jobs. | none |
| Pages | [design-system/pages/README.md](design-system/pages/README.md) | One file per page: purpose, layout, controls and patterns used. | none |

Briefs, review reports, handoffs, screenshots and prototypes still in `docs/` are working papers: the docs report lists them as `docs.paper`, and step 2 of the rework folds their surviving findings into the targets and deletes them. [designs/README.md](designs/README.md) lists the design folder.

## Citations from code

Code and configuration cite these files by path. A citation is one of two kinds:

- **Loaded path:** a program reads the path. The only ones are `source.path` and `source.anchor` in `config/lab/use-cases/*.json`, read and hashed by `scripts/lab-drift.ts`: today 11 entries in `fleet.json` load [use-cases.md](use-cases.md). A loaded path moves only together with its data and a new hash. An entry whose `source.repo` is not `fleet` names a file in that repository.
- **Comment:** every other citation (code comments, `ci.yml`, `schema.sql`, READMEs, book text). It is fixed in the same pull request that moves the file.

The docs report checks both (`docs.cite`) and, run with `--base`, lists those a change touches (`docs.touched`).

## Implementation references

Use [AgentQ, Orca and T3 Code](harness-session-comparison.md) as recurring implementation references. Fleet owns its architecture; assess reusable mechanisms and policy coupling before importing code or dependencies. AgentQ remains a prototype, not an adopted runtime dependency.

Local source checkouts: `~/Projects/agentq`, `~/Projects/orca`, `~/Projects/t3code`. Record the inspected revision in each assessment. Check upstream changes deliberately; do not overwrite local work.
