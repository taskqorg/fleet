# Interface inventory

What the operator and architect interfaces must let people see, configure, choose and decide. It is derived from `fleet.md`, `docs/designs/fleet-operator-app.md#interface-workflows`, `docs/use-cases.md` and `docs/designs/fleet-data-foundation.md`. It names information and actions, not screens. The design work decides how they are grouped into pages and which controls carry them.

Item kinds used below:

* **View**: information people read.
* **Setting**: a value people configure and that stays until changed.
* **Choice**: a pick among options at one moment, such as which agent should continue a task.
* **Decision**: an answer that work is waiting for: questions, acceptance, approvals.
* **Action**: an operation people start, such as pause, retry or share.
* **Signal**: something that needs attention: a problem, a warning or a waiting reason.

Every item is also available to agents through the same operations (R2). The interface adds no operations of its own.

## Cross-cutting needs

These apply to every workspace and are the main input for the controls:

* **Long lists that scroll well.** Tasks, executions, events, transcripts and artifacts grow without limit. The lists need smooth scrolling that does not jump while new rows arrive, a stable position when content above changes, and fast filtering and search.
* **Filters and grouping.** By project, task, experiment, host, account, agent or harness, state, kind, time range and cost. Filters are shareable in a link and remembered per person.
* **Live state.** Running work updates in place. Each item shows its observation state: confirmed, unconfirmed or last seen at a given time.
* **States everywhere.**
  * Task states: queued, in progress, waiting, paused, completed, failed, cancelled.
  * Execution states: preparing, running, waiting, succeeded, failed, cancelled.
  * Copy states: stored, placed, pending, unavailable.
  * Setting states: applied or apply error.
  * Every state shows its reason and, where one exists, its release condition.
* **Measurement basis.** Every number can be measured, estimated or unavailable, and the three must look different. An unknown value is never shown as 0.
* **Drill-down.** From any total, open its source records. From any problem, open its cause, its evidence and the actions available.
* **Decisions inline.** Questions, acceptance and approvals appear where the work is and in one overview of everything waiting. The addressee and the waiting reason are visible. Answers can be typed or picked from options.
* **Result viewers.** Text and reports, code diffs, images with zoom, video with a poster frame, 3D models later, and links to a running preview.
* **Light and dark, desktop and phone.** The web comes first; desktop apps reuse the web interface later.

## Operator workspace

### Overview

| Item | Kind | Source |
|---|---|---|
| Tasks across projects by state, priority and progress | View | `tasks.list` |
| Everything waiting for a person: questions, acceptance, approvals, problems | Signal, Decision | questions table, problems |
| Load and capacity by host and account, with placement reasons | View | `hosts.list`, executions, rate-limit measurements |
| Account and quota state per subscription: measured window use, estimate, reset time | View | `rate_limit` measurements |
| Change priority; pause or continue work | Action | `tasks.update` |
| Problems aggregated by cause, with a count and the newest time | Signal | `executions_list` failures, `hosts_list` problems |
| Worker slots per host: what runs in each, and the last 24 hours of runs | View | `hosts_list`, `executions_runners` |

### Projects

| Item | Kind | Source |
|---|---|---|
| Purpose, context materials, rules | View, Setting | project config |
| Connections bound to repositories, boards, CI and services | Setting | project config, connections |
| Selected agents, environments, tools and recommendations | Setting | project config, catalogue |
| Artifact placement: `artifact_locations`, separately for lab and production | Setting | project config |
| Retention rules, with a preview of what a rule will affect and a confirm step | Setting, Decision | `artifact_rules` |
| Acceptance rules: which results need a person | Setting | project rules |
| Repository publishing status, capabilities and actions (ready, request merge, cancel merge) | View, Action | `publishing_status`, `publishing_capabilities`, `publishing_mark_ready`, `publishing_request_merge`, `publishing_cancel_merge_request` |
| Readiness checks and their results | View, Signal | `project_readiness` |

### Bots

| Item | Kind | Source |
|---|---|---|
| Automations by bot with trigger, project, status, next scheduled time and last outcome | View | `trigger_list`, `trigger_save` |
| Name, instructions, daily time and zone or Needs you filter under the bot's current grants | Setting | `trigger_save` |
| Create, edit, enable, pause and run now | Action | `trigger_save`, `bot_run` |
| Automation run history with causes, revisions and execution links | View | `bot_runs` |
| Which bots are active and which sleep; wake one | View, Action | `bot_list`, `bot_run`, `message_send` |

### Conversations (sessions, including with the PM)

| Item | Kind | Source |
|---|---|---|
| Messages, tool activity, results and questions with answer options | View, Decision | session events |
| Attach materials; assign work; create tasks for several projects | Action | session and task operations |
| Continue with another agent or account: handoff and fork | Choice, Action | `session_transition`, `session_fork` |
| Steer or queue a message to a running agent | Action | `message_send` |
| Start a conversation with a project PM or a bot in one move | Action | `session_presets`, `session_start`, `message_send` |

### Tasks

| Item | Kind | Source |
|---|---|---|
| Expected outcome, inputs, requirements, dependencies | View, Setting | task |
| State with reason and release condition | View, Signal | task |
| Executions and steps as a tree, with per-step state, agent, host, account, time and cost (each with its basis) | View | executions, totals |
| Live transcript of a running execution, with paging and search | View | `transcript.read` |
| Results and their checks | View | artifacts, checks |
| Accept, request rework, pause, continue, cancel, retry, change account, hand off | Decision, Action | task and execution operations |
| Share the task or a result with an email, with an optional expiry | Action | `shares.create` |

### Results

| Item | Kind | Source |
|---|---|---|
| Find results by project, task, type and time | View | `artifacts.list` |
| Open in the right viewer, compare versions, annotate | View, Action | artifacts, previews |
| Copy state per location (stored, placed, pending, unavailable) | View, Signal | `artifact_copy` |
| Share with an email | Action | `shares.create` |

## Architect workspace

### Agents

| Item | Kind | Source |
|---|---|---|
| Agent configurations: harness, model, instructions, skills, tools, environment requirements | View, Setting | `config/agents/*` |
| Diff between revisions; where a configuration is used | View | git, executions |
| Harness facts and limitations per version, recorded rather than blocking | View | compatibility facts |
| Purpose, category, tags and mark (icon and monogram) of each agent | View, Setting | definition content ([library](../designs/fleet-definition-editors.md#library)) |
| Active or unused; what each agent is chosen for: project roles, presets, pipeline steps, methods | View | `definition_list`, `definition_usage` |
| Lab variants folded under the agent they vary | View | `variantOf`, experiments |
| Agents waiting for a repository version, with the change that caused it; take it for many at once | Signal, Action | `definition_take_repository` (proposed) |
| Definitions made in Fleet and not in the repository; save them there | Signal, Action | `definition_export` |

### Skills

| Item | Kind | Source |
|---|---|---|
| Skills with description, files and the agents that carry each (active and repository apart) | View | `config/skills/*`, agent content |
| How far a skill change has reached: merged, k of n agents active | View, Signal | definition states |
| Add a skill to agents by name or category; agents that cannot run it, with the reason | Action | `definition_add_skill` (proposed) |

### Capabilities, methods, tools and pipelines

| Item | Kind | Source |
|---|---|---|
| Catalogue entries with purpose, inputs, results and recommendations | View, Setting | catalogue |
| Pipeline definitions with steps and transitions, combined with run state | View | pipelines, runs |
| Pipelines by category, steps as a chain, where each lives, 30-day runs and list price | View | `definition_list` |

### Laboratory

| Item | Kind | Source |
|---|---|---|
| Create an experiment draft; variants, configuration differences, evaluators, task set | Setting, Action | `lab_experiment_create`, experiments |
| Trials per variant with scores (objective and judge), tokens, time and cost, each with its basis | View | executions linked to the experiment |
| Comparison of variants, with drill-down to individual runs | View | `analytics_query`, scores |
| Assessments (comments, limitations, suitability) and recommendations per kind of work | Decision, Action | assessments, recommendations |
| Experiments as questions by series, with their answer: decision, reason, who and when | View, Decision | `lab_experiments_list`, `lab_experiment_decide` |
| Confounders between compared variants: host, harness version, model | Signal | trials |

### Hosts, environments and stores

| Item | Kind | Source |
|---|---|---|
| Hosts: platform, last contact, observation state, harness versions, readiness | View | `hosts.list` |
| Environments and account users per host | View | `hosts.list` |
| Stores: capacity, used and free bytes, tunnel state, fill per project | View, Signal | `hosts.list`, `host_metric` |
| Store capacity, service memory and CPU bounds, free-space warning | Setting | `hosts.set_setting` (applied_at or apply_error) |
| Low space: raise capacity, change a project's locations, or add a retention rule | Signal, Action | problems |
| Where each change has reached: definition changes, release and harness pins per host | View, Signal | [changes](../designs/fleet-system-management.md#changes-screen) |

### Balancing

Where and on what new work runs ([work allocation and balancing](../work-allocation.md)). Shown in System › Balancing, with entries from Live and Project Setup.

| Item | Kind | Source |
|---|---|---|
| Balance now: each host, subscription, model class and pinned project with its effective state, why, until and who set it | View | `balance_view` |
| Take a host or subscription out of new work, with an optional return time; put it back | Action | `balance_set` intake, `balance_undo` |
| Pin a project to hosts and subscriptions | Setting | `balance_set` only (project `placement`) |
| Prefer, keep default or avoid a harness, model or subscription, with an optional until (a time or the next reset) | Setting | `balance_set` preference |
| Model classes: ordered harness and model candidates that profiles name | View, Setting | `definition_*` kind `model-class` |
| What a change would move before it applies: queued runs that move or wait, running work left as is | View | `balance_set` with `dryRun` |
| Quota that will go unused before its reset, with the work it could take; the offered preference | Signal, Decision | `balance_view` suggestions |
| Who may use a personal subscription | View | `balance_view` |
| Accounts as real provider identities, each with its logins per host and their state | View | `balance_view` |
| Placement order in plain words; latest picks and moves with their reasons | View | `balance_view`, `route_decisions` |

### Connections and access

| Item | Kind | Source |
|---|---|---|
| Connections: service, accounts, limits, consuming projects; API cost per call | View, Setting | connections, `connection_cost` |
| People and their roles and project grants (read-only; edited in `people.json`) | View | `person`, `person_grant` |
| Shares: email, object, expiry; revoke | View, Action | `share` |
| Humans roster, Fleet admission, Cloudflare rule status and retry, roles, project access, personal Lab, and revocation | Owner workspace | `people_list`, `people_update`, `people_access_sync` |
| Access status: differences between Cloudflare and Fleet, and hand edits still needed | Signal | `access.status` |

### History and analysis

| Item | Kind | Source |
|---|---|---|
| Time, cost, tokens, CPU and waits by project, task, kind, agent, account, host and configuration | View | `analytics_query` |
| Spend by purpose; what it bought (tasks done, cost per completed task against the median); by model and host | View | [spend view](../designs/fleet-analytics.md#spend-view), `spend_summary` (proposed) |
| Drill-down from a total to executions, spans and transcripts | View | `executions.get`, `transcript.read` |
| Discuss findings with an agent; start an experiment from selected work | Action | sessions, experiments |

## Scenario register

The register covers 248 stable scenario IDs reconciled across the November ledger, audited additions and v66 baseline, including the 97 legacy scenarios. The owning surface defines the behavior and data source. The coverage task (T-FLT-229) holds gaps without another named owner. See the [proposed sequence](product-map.md#redesign-wave-proposal).

- **Book evidence.** Each `#/` locator identifies a state in the private v67 reference. Angle-bracket parameters stand for private values. Fleet retains the exact locator by scenario ID. A fixture locator identifies a simulated state. A related fixture leaves the exact state or action open. “Rendered in v67” applies to the sampled state. “Uncovered” means the register has no qualifying v67 binding.
- **Live evidence.** The read-only 1 December walk used managed Linux Chromium with a site-agent grant. The page badge and `/ui-release.json` identified dispatch release `1.261201.13` and later release `1.261201.14`. New observations name the release and what was seen. Fleet retains the exact dated and scoped historical evidence by scenario ID. The current state remains unknown where the row has no later observation. Redacted live routes show the path shape, with the observed instance retained in Fleet.
- **Remaining proof.** Fixture frames, deployed route reads, actual interaction and authorization, mutation outcomes, and protected parity each require their own evidence.

### Shell, conversation entry and ordinary Questions

| Scenario | Owning surface | v67 locator or uncovered scope | Deployed route and evidence | Gap or remaining proof |
|---|---|---|---|---|
| `DB-HOME-OVERVIEW` | Home | v67 fixture locator · `#/home` | 1 Dec · 1.261201.14 · Home heading, work groups and Live link rendered. | Keep Home until all six Home replacement rows pass in production. |
| `DB-HOME-CONVERSATION` | Home | v67 fixture locator · `#/home/<conversation-context-example>` | `/home/<conversation-message-example>` · retained baseline: observed. Current state not replayed. | Compare the same thread across frames and check return to Home, focus and nested scroll. T-FLT-227. |
| `DB-LIVE-OVERVIEW` | Live | v67 fixture locator · `#/live` | 1 Dec · 1.261201.14 · host bands, working slots, project activity, in-work, delivery and CI rendered. Some hourly data was still loading. | Preserve Live and its Wall. Per-panel data and Wall grants retain independent evidence. |
| `DB-LIVE-WALL` | Live | v67 fixture locator · `#/live?wall` | `/live?wall` · retained baseline: observed. Current state not replayed. | Separate authenticated wall layout from viewer-only grant. Record navigation and action visibility for each. T-FLT-229. |
| `DB-HOME-QUESTIONS` | Home | v67 fixture locator · `#/home?pilot=questions` | `/home` · retained baseline: observed. Current state not replayed. | Waiting cards with ordinary, acceptance and withdrawn/settled question cases across Home, task and transcript. T-FLT-229. |
| `DB-HOME-COMPOSER` | Home | v67 fixture locator · `#/home?pilot=questions` | `/home` · retained baseline: not replayed. Current state not replayed. | T-FLT-186 pilot gap. Verify global Talk/New from Home and an ordinary non-Home workspace with actual project, bot or preset, cancellation, and exact route, focus, pane and draft return. |
| `DB-HOME-ASLEEP-BOT` | Home | Uncovered exact state or action. Related fixture · `#/home` | `/home` · retained baseline: not replayed. Current state not replayed. | Asleep bot, wake affordance and named owner; observe only, wake in fixture. T-FLT-229. |
| `DB-HOME-EMPTY-GROUPS` | Home | v67 fixture locator · `#/home?fixture=empty` | `/home` · retained baseline: not replayed. Current state not replayed. | No empty groups and useful summary; find actual empty group and stale data. T-FLT-229. |
| `DB-LIVE-VIEWER-GRANT` | Live | Uncovered. No exact v67 state binding established. | `/live?wall` · retained baseline: not replayed. Current state not replayed. | The v67 index links the viewer-grant query, but isolated hosted entry selected `#/live`. Exact viewer-grant state is uncovered. Obtain a narrow viewer witness separately. |
| `DB-HISTORY-ALL` | History | v67 fixture locator · `#/history` | `/history` · retained baseline: observed. Current state not replayed. | Validate event scope, entity targets and groups on the current revision. Branch scene from legacy needs reconfirmation. T-FLT-229. |
| `DB-HISTORY-TASKS` | History | v67 fixture locator · `#/history?kind=task` | `/history?kind=task` · retained baseline: observed. Current state not replayed. | Verify selected filter and retained query on refresh. Do not substitute entity search. T-FLT-229. |
| `DB-SHELL-MOBILE-MORE` | App shell | Uncovered exact state or action. Related fixture · `#/tasks/connected` | `/system` · retained baseline: observed. Current state not replayed. | Use existing pins only. Check sheet open, close and Escape with original focus, and mobile section order. T-FLT-229. |
| `DB-HISTORY-FAILED` | History | v67 fixture locator · `#/history?outcome=failed` | `/history?outcome=failed` · retained baseline: observed. Current state not replayed. | Verify selected Failed and scoped kinds survive direct link/refresh. T-FLT-229. |
| `DB-HISTORY-QUESTION` | History | v67 fixture locator · `#/history?kind=question&outcome=failed&event=question-event&question=<acceptance-question>` | `/history?kind=question` · retained baseline: observed. Current state not replayed. | Verify history read -> owning decision, including withdrawn. T-FLT-229. |
| `DB-SHELL-PALETTE` | App shell | Uncovered exact state or action. Related fixture · `#/tasks/connected` | `/home (Search / palette)` · retained baseline: not replayed. Current state not replayed. | Find task/conversation/result and preserve underlying pane after Escape. T-FLT-229. |
| `DB-SHELL-UNKNOWN-ROUTE` | App shell | v67 fixture locator · `#/design-book-coverage-unknown-route` | `/design-book-coverage-unknown-route` · retained baseline: fallback. Current state not replayed. | Record current app fallback and neutral rail. Compare unavailable authorized entity separately. T-FLT-229. |
| `DB-SHELL-LOADING-ERROR` | App shell | v67 fixture locator · `#/projects/FLT/tasks/T-FLT-990920?fixture=shell-states&read=loading`, `#/projects/FLT/tasks/T-FLT-990920?fixture=shell-states&read=unavailable` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Find real pending, error, stale and retry states. Never manufacture faults on live. T-FLT-229. |
| `DB-SHELL-ACCESS-REVOKED` | App shell | v67 fixture locator · `#/projects/FLT/tasks/T-FLT-990920?fixture=shell-states&read=revoked` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Identity/grant changes and private data clearance only in fixture. Current access unchanged. T-FLT-229. |
| `DB-SHELL-DEEP-LINK-RETURN` | App shell | v67 fixture locator · `#/history?kind=question&outcome=failed` | `Project, Library and Conversations links` · retained baseline: not replayed. Current state not replayed. | Measure direct, Back, Close, refresh, same-tab lost origin, and physical touch separately. T-FLT-227. |
| `DB-SHELL-THEME-RESPONSIVE` | App shell | Uncovered exact state or action. Related fixture · `#/tasks/connected` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Track four observed DOM/render cells per route. Include overflow and stable section attribution. T-FLT-229. |
| `DB-SHELL-PWA-MANIFEST` | App shell | Uncovered. No exact v67 state binding established. | 30 Nov · 1.261130.3 · eight workspace manifest selections and explicit HTTP responses, with same-document Back and Forward. Current release not replayed. | Automatic Chromium fetch, installability, standalone start and sibling navigation remain unknown in the managed browser. |
| `DB-SHELL-SHARED-BUTTON` | App shell | v67 fixture locator · `#/laboratory/button-states` | `/home` · retained baseline: retained. Current state not replayed. | Shared button states, contrast, disclosure, disabled, focus, loading in draft. Layout proof remains separate from live behavior. T-FLT-228. |
| `DB-SHELL-ENTITY-CARD` | App shell | v67 fixture locator · `#/projects/FLT/tasks/<task-with-details>?pilot=context` | `Task, result, conversation and question references` · retained baseline: not replayed. Current state not replayed. | Shared Result compact and detail presentation verified in ordinary path. Known Task and Question targets need shared destination resolution. Actual role and touch authority remain unverified. |
| `DB-SHELL-LIST-QUERY` | App shell | v67 fixture locator · `#/projects/FLT/results?q=questions-24-mobile-dark` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Verify shareable query, grouping, sort, saved view and read-only scoped list behavior. Defaults only read here. T-FLT-229. |
| `DB-SHELL-LIST-PAGING` | App shell | v67 fixture locator · `#/projects/FLT/tasks?demo=paging&group=none&sort=-changed` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Current render evidence has no long-scroll or membership guarantee. Find dense stable data and exercise read-only paging. T-FLT-229. |
| `DB-SHELL-LIVE-OBSERVATION` | App shell | v67 fixture locator · `#/history?kind=task&observation=stale` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Current status cues need stale, unconfirmed, stream loss/reconnect and retention evidence. No production fault injection. T-FLT-229. |
| `DB-CONV-LIST` | Conversations | v67 fixture locator · `#/conversations` | 1 Dec · 1.261201.14 · ordinary list showed Needs me, Running and the origin facets. | Verify counts, sort and grouping, selected row and filter restoration on normal routes. |
| `DB-CONV-QUICKSTART` | Conversations | v67 fixture locator · `#/conversations/new?case=4` | `/conversations/new` · retained baseline: observed. Current state not replayed. | Compare live project chips with the picker draft. Verify preset eligibility and launcher return. T-FLT-224. |
| `DB-CONV-OPEN` | Conversations | v67 fixture locator · `#/conversations/<conversation-message-example>?pilot=context` | `/conversations/<conversation-message-example>` · retained baseline: observed. Current state not replayed. | Verify shown conversation versus composer destination, context and persistence. T-FLT-227. |
| `DB-CONV-QUICKSTART-PICKER` | Conversations | v67 fixture locator · `#/conversations/new?case=4&picker=open` | `/conversations/new` · retained baseline: observed. Current state not replayed. | The retained live observation shows project chips. Draft picker exact URL, keyboard/touch and focus separately. T-FLT-224. |
| `DB-CONV-QUICKSTART-EMPTY` | Conversations | v67 fixture locator · `#/conversations/new?case=4&recents=empty&focus=none&picker=open` | `/conversations/new` · retained baseline: not replayed. Current state not replayed. | No project, no eligible matches, empty recents and inherited focus. Distinguish unavailable catalogue. T-FLT-224. |
| `DB-CONV-QUICKSTART-SCALE` | Conversations | v67 fixture locator · `#/conversations/new?case=4&projects=120&picker=open&q=P110` | `/conversations/new` · retained baseline: not replayed. Current state not replayed. | 120 and duplicate-project fixtures. Need live scoped population availability and input return. T-FLT-224. |
| `DB-CONV-QUICKSTART-INHERITED` | Conversations | v67 fixture locator · `#/conversations/new?case=4&in=<project>&picker=open` | `/conversations/new?in=<project>` · retained baseline: observed. Current state not replayed. | Verify explicit project precedence and eligible preset without sending. T-FLT-224. |
| `DB-CONV-QUICKSTART-RETURN` | Conversations | v67 fixture locator · `#/conversations/new?case=4&picker=open` | `/conversations/new` · retained baseline: not replayed. Current state not replayed. | Verify global Talk/New return and the exact source route, focused opener, nested scroll and draft from ordinary Home and a non-Home workspace. The Quick Start direction has earlier draft evidence. |
| `DB-QUESTION-STANDALONE` | Questions | v67 fixture locator · `#/questions?case=24` | 1 Dec · 1.261201.14 · `/questions/<ordinary-question>` returned “This page does not exist.” | T-FLT-186 pilot gap. Verify ordinary Questions from the shell, deep link to a real record, and exact parent, filter, focus and scroll on Back or Close. |

### Follow and decide work

| Scenario | Owning surface | Exact v67 scene or uncovered scope | Deployed route and evidence | Gap or remaining proof |
|---|---|---|---|---|
| `DB-CONV-WORKING` | Conversations | Rendered in v67 · `#/conversations/C-FLT-99239` | Exact live route unknown · retained baseline: a working conversation on the recorded Fleet .13 release showed steer and stop at desktop and phone. Current state not replayed. | Observe current coach/steer/queue without sending. Selected conversation can differ from composer target. T-FLT-227. |
| `DB-CONV-WAITING` | Conversations | Uncovered exact state or action. Related fixture · `#/home?answers=authority&pilot=context` | `/conversations` · retained baseline: observed. Current state not replayed. | Waiting summary, named addressee, choices/answer provenance and in-conversation placement. T-FLT-224. |
| `DB-CONV-FAILED` | Conversations | v67 fixture locator · `#/conversations/<conversation-context-example>?state=failed` | `/conversations/<failed-conversation>` · retained baseline: not replayed. Current state not replayed. | Need live failure, reason, retry controls and correct target. T-FLT-229. |
| `DB-CONV-ARCHIVED` | Conversations | v67 fixture locator · `#/conversations/<archived-conversation>?archived=1` | 30 Nov · 1.261130.3 · an archived conversation exposed an editable textarea and an enabled-looking empty Send control. Current parity unknown. | Verify intended target, actual send authority and draft persistence separately. Earlier read-only evidence exercised neither. |
| `DB-CONV-COMPOSER-TARGET` | Conversations | v67 fixture locator · `#/conversations/<conversation-message-example>?pilot=context` | `/conversations/<conversation-message-example>` · retained baseline: retained. Current state not replayed. | Retained relative target can drift between observations. Server-side submission target authority remains untested. T-FLT-227. |
| `DB-CONV-COMPOSER-ATTACHMENTS` | Conversations | Uncovered exact state or action. Related fixture · `#/conversations/<conversation-message-example>?pilot=context` | `/conversations/<conversation-message-example>` · retained baseline: not replayed. Current state not replayed. | Observe attached message result and task owner. Add/remove/send stays simulated. T-FLT-227. |
| `DB-CONV-HANDOFF-FORK` | Conversations | v67 fixture locator · `#/conversations/<conversation-context-example>?panel=handoff`, `#/conversations/<conversation-context-example>?panel=fork`, `#/conversations/<conversation-context-example>?panel=fresh` | 30 Nov · 1.261130.3 · the Details pane showed delivered handoff and Open source led to the originating conversation. Current parity unknown. | Revalidate control topology and recorded lineage on the release. Effective mutation scope and new delivery remain unknown. |
| `DB-CONV-CONTEXT` | Conversations | v67 fixture locator · `#/conversations/<conversation-context-example>?panel=context` | `/conversations/<conversation-message-example>` · retained baseline: observed. Current state not replayed. | Plans, tasks, timers, swarm and automations, desktop aside / phone sheet. Scoped instance needed per field. T-FLT-229. |
| `DB-CONV-TRANSCRIPT` | Conversations | v67 fixture locator · `#/conversations/<conversation-message-example>?pilot=context` | `/conversations/<conversation-message-example>` · retained baseline: observed. Current state not replayed. | Stale/empty/paging, search, message boundaries, tools folded and duplicate technical outputs. T-FLT-229. |
| `DB-CONV-MESSAGE-DIRECT` | Conversations | v67 fixture locator · `#/conversations/<conversation-message-example>?message=<message>&pilot=context` | 30 Nov · 1.261130.3 · a genuine locator retained the URL parameter in the handoff conversation without selecting the message. Current parity unknown. | Verify real message selection and source return on the released route. |
| `DB-CONV-MESSAGE-UNAVAILABLE` | Conversations | Rendered in v67 · `#/conversations/<conversation-message-example>?message=<missing-message>&pilot=context` | 30 Nov · 1.261130.3 · well-formed missing locator retained the readable parent without an unavailable indication. Current parity unknown. | v67 renders the missing indication on the named fixture. Verify equivalent feedback and Back to the exact parent on deployed Fleet. |
| `DB-CONV-RESULT-LAUNCH` | Conversations | Uncovered exact state or action. Related fixture · `#/conversations/<conversation-message-example>?message=<message>&pilot=context` | `/conversations/<conversation>` · retained baseline: observed. Current state not replayed. | Ordinary filtered discussion and exact message result return verified on the current private book. Outer Close preserves originating query and row focus; live exact context after actual application viewer remains open. |
| `DB-CONV-UNAVAILABLE` | Conversations | v67 fixture locator · `#/conversations/C-FLT-999999999` | `/conversations/C-FLT-999999999` · retained baseline: fallback. Current state not replayed. | Record current missing-entity response. Dedicated grant-denied fixture remains separate. T-FLT-227. |
| `DB-CONV-ACCESS-DENIED` | Conversations | v67 fixture locator · `#/conversations/C-FLT-990000?pilot=denied` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Known missing code fallback tested separately. Real role-denied conversation remains unprobed. Simulate authority and no target send. T-FLT-227. |
| `DB-QUESTION-RECIPIENT` | Questions | v67 fixture locator · `#/home?answers=authority&pilot=context` | `/home` · retained baseline: retained. Current state not replayed. | The ordinary question named the owner and the acceptance question linked to a task. Expose recipient, state and answerer independently. T-FLT-227. |
| `DB-QUESTION-PRECISE-LINK` | Questions | v67 fixture locator · `#/projects/FLT/tasks/<task-with-question>?question=<acceptance-question>&pilot=context` | `/projects/FLT/tasks/<task-with-question>?question=<acceptance-question>` · retained baseline: shell only. Current state not replayed. | Legacy card points to task alias. Current exact focus anchor needs proof; proposed prototype locator is explicit. T-FLT-227. |
| `DB-QUESTION-ELIGIBLE-OPTION` | Questions | v67 fixture locator · `#/questions/<acceptance-question>?case=24` | `/home` · retained baseline: retained. Current state not replayed. | The open acceptance question showed acceptance options in Home per 29 Nov read. Human authority and eligible evidence are conditional; no answer submitted. T-FLT-227. |
| `DB-QUESTION-ELIGIBLE-TEXT` | Questions | v67 fixture locator · `#/questions/<ordinary-question>?case=24` | `/conversations/<question-conversation>` · retained baseline: not replayed. Current state not replayed. | Authorized free-text addressee and required validation. Exact live instance unknown; submission simulation only. T-FLT-224. |
| `DB-QUESTION-NONRECIPIENT` | Questions | v67 fixture locator · `#/history?kind=question&fixture=denied` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | Reader can see named recipient but each answer affordance must honor role. Scoped authorization unknown live. T-FLT-227. |
| `DB-QUESTION-ANSWERED` | Questions | Rendered in v67 · `#/questions/<ordinary-question>?state=answered` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | Need current answer/answerer/time and disabled editor, with direct/return preserved. T-FLT-227. |
| `DB-QUESTION-WITHDRAWN` | Questions | v67 fixture locator · `#/questions/Q-FLT-990295?case=24` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | The retained observation recorded a withdrawn question on an older release. Current exact visibility unknown. T-FLT-227. |
| `DB-QUESTION-UNAVAILABLE` | Questions | v67 fixture locator · `#/questions/<acceptance-question>?project=FLT&offer=unavailable` | `/projects/FLT/tasks/<task>?question=<missing>` · retained baseline: not replayed. Current state not replayed. | Missing/unreadable decision, already-settled race and no accidental answer. T-FLT-227. |
| `DB-QUESTION-LONG-ATTACHMENT` | Questions | v67 fixture locator · `#/projects/FLT/tasks/<task-with-question>?question=<acceptance-question>&fixture=long-attachment&pilot=context` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | Current private long fixture has normal Task and Questions entrances. Eligible and reader cases reopened and restored original question, focus and nonzero pane offsets in all four managed cells. Real authority, physical touch and deployed viewer remain separate. |
| `DB-QUESTION-WRITE-RETRY` | Questions | v67 fixture locator · `#/questions/<ordinary-question>?case=24&state=retry`, `#/questions/<ordinary-question>?case=24&state=recovery` | `Home, task, thread and bot` · retained baseline: not replayed. Current state not replayed. | Offline, unauthorized, timeout, retry and duplicate response in fixtures only. Show recorded answer only on confirmation. T-FLT-224. |
| `DB-QUESTION-KEY-REQUEST` | Questions | Uncovered exact state or action. Related fixture · `#/home?answers=authority&pilot=context` | `Home, task and thread` · retained baseline: not replayed. Current state not replayed. | Masked input and permission; no value or enrollment. Distinct from ordinary text decision. T-FLT-229. |
| `DB-QUESTION-SHARED-BUTTON` | Questions | v67 fixture locator · `#/laboratory/button-question` | `Question control across task, Home and transcript` · retained baseline: not replayed. Current state not replayed. | Managed simulated answer and pending focus passed in T-FLT-228. Native touch, normal routes and action admission remain open. T-FLT-228. |
| `DB-QUESTION-READONLY-AGENT` | Questions | v67 fixture locator · `#/projects/FLT/tasks/<task-with-question>?question=Q-FLT-990191&pilot=context` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | Use Simulate answer access → Agent in the retained authority fixture. Readable offer with human-only acceptance and answer tool unavailable in that fixture. Live attributed agent acceptance eligibility unprobed. T-FLT-227. |
| `DB-QUESTION-READONLY-VIEWER` | Questions | v67 fixture locator · `#/history?kind=question&fixture=readonly` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | Use Simulate answer access → Viewer in the retained authority fixture. Readable answer context without task action grant. Real denied-viewer scope unprobed. T-FLT-227. |
| `DB-QUESTION-STALE-OFFER` | Questions | Uncovered exact state or action. Related fixture · `#/home?answers=authority&pilot=context` | `Task Details and transcript` · retained baseline: not replayed. Current state not replayed. | Previously eligible retained result superseded or loses eligibility. Test stale affordance, permitted rejection where applicable, current readback and provenance in fixture. T-FLT-227. |
| `DB-TASKS-CATALOGUE` | Projects Tasks | v67 fixture locator · `#/projects/tasks` | `/projects/tasks` · retained baseline: observed. Current state not replayed. | Transfer the shared row into the real Projects frame. Live restoration and action outcomes open. T-FLT-226. |
| `DB-TASKS-PROJECT` | Projects Tasks | v67 fixture locator · `#/projects/FLT/tasks` | `/projects/FLT/tasks` · retained baseline: observed. Current state not replayed. | Preserve fixed project scope on clear, return and refresh. T-FLT-226. |
| `DB-TASK-DETAIL` | Task detail | v67 fixture locator · `#/projects/FLT/tasks/<task-with-details>?pilot=context` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Verify History, controls, linked session, dependency and result owner on the exact state. T-FLT-227. |
| `DB-TASK-DETAIL-DETAILS` | Task detail | Uncovered exact state or action. Related fixture · `#/projects/FLT/tasks/<task-with-details>?pilot=context` | `/projects/FLT/tasks/<task-with-question>` · retained baseline: observed. Current state not replayed. | Select Details and compare question/results and separately restore tab, scroll and focus. T-FLT-227. |
| `DB-TASK-DETAIL-CATALOGUE` | Task detail | Uncovered exact state or action. Related fixture · `#/projects/tasks` | `/projects/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Verify whether global entry stays global or canonicalizes to project, and what Back restores. T-FLT-226. |
| `DB-SWARM-OVERVIEW` | Task Swarm | v67 fixture locator · `#/projects/TST/tasks/T-TST-1?tab=swarm` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Find a currently visible board, task versus Lab source, and membership. T-FLT-229. |
| `DB-SWARM-BOARD` | Task Swarm | v67 fixture locator · `#/projects/TST/tasks/T-TST-1?tab=swarm` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Verify grouped board state and owner link; do not post an update. T-FLT-229. |
| `DB-SWARM-ROSTER` | Task Swarm | Uncovered exact state or action. Related fixture · `#/projects/TST/tasks/T-TST-1?tab=swarm` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Verify role, missing agent and linked conversation. T-FLT-229. |
| `DB-SWARM-TIMELINE` | Task Swarm | Uncovered exact state or action. Related fixture · `#/projects/TST/tasks/T-TST-1?tab=swarm` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Locate a transcript and original image with a scoped preview. T-FLT-229. |
| `DB-TASK-QUEUED` | Task detail | Uncovered. No exact v67 state binding established. | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Read a real queued row and effective prerequisite; collect exact task URL. T-FLT-229. |
| `DB-TASK-WORKING` | Task detail | v67 fixture locator · `#/tasks/active` | `/projects/FLT/tasks/<coverage-task>` · retained baseline: observed. Current state not replayed. | Current connected mockup separately shows current Running, Preparing, latest Failed, stale and unavailable while task lifecycle and queries stay intact. Open tasks preset groups the existing five lifecycle states. Deployed row, runtime and roles remain unqualified. |
| `DB-TASK-WAITING` | Task detail | Uncovered. No exact v67 state binding established. | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Find a current decision/dependency wait with release condition; Held fixture is separate from Waiting. T-FLT-226. |
| `DB-TASK-HELD` | Task detail | v67 fixture locator · `#/tasks/held` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Live task has lifecycle controls; execution or release is simulation only. T-FLT-226. |
| `DB-TASK-PAUSED` | Task detail | Uncovered. No exact v67 state binding established. | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Need current paused task with action permissions exposed. T-FLT-229. |
| `DB-TASK-COMPLETED` | Task detail | v67 fixture locator · `#/tasks/completed` | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Verify selected result/chosen checks, explicit completion, and duration basis. T-FLT-226. |
| `DB-TASK-FAILED` | Task detail | Uncovered. No exact v67 state binding established. | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Verify terminal failure cause, continuing eligibility and explicit last execution. T-FLT-229. |
| `DB-TASK-CANCELLED` | Task detail | Uncovered. No exact v67 state binding established. | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Separate cancellation requested from confirmed termination and retained history. T-FLT-229. |
| `DB-TASK-UNCONFIRMED` | Task detail | v67 fixture locator · `#/tasks/unconfirmed` | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Check retained observation/stale field, unavailable cost and no guessed zero. T-FLT-226. |
| `DB-TASK-ACTION-GRANT` | Task detail | v67 fixture locator · `#/projects/TST/tasks/T-TST-1?case=denied` | `/projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | Reader vs authorized operator controls. Live eligibility, denial and mutations unprobed. T-FLT-226. |
| `DB-TASK-ACTION-BULK` | Task detail | Uncovered exact state or action. Related fixture · `#/projects/FLT/tasks` | `/projects/tasks` · retained baseline: not replayed. Current state not replayed. | Verify available selection controls independent of prototype-only cancel confirm, Keep and mixed grants. T-FLT-226. |
| `DB-TASK-LIST-LOADING` | Task detail | v67 fixture locator · `#/projects/FLT/tasks/T-FLT-990920?fixture=shell-states&read=loading` | `/projects/tasks` · retained baseline: not replayed. Current state not replayed. | Distinguish pending, failed, retry, stale and live update without losing scope. T-FLT-226. |
| `DB-TASK-LIST-EMPTY` | Task detail | Uncovered. No exact v67 state binding established. | `/projects/tasks` · retained baseline: not replayed. Current state not replayed. | Empty match, inaccessible record and empty scope are different cases. T-FLT-226. |
| `DB-TASK-LIST-REMOVED-RETURN` | Task detail | Uncovered exact state or action. Related fixture · `#/projects/FLT/tasks` | `/projects/tasks` · retained baseline: not replayed. Current state not replayed. | Removed origin retains query and focus on Search in fixture. No live removal induced. T-FLT-226. |
| `DB-TASK-LIST-RETURN` | Task detail | Uncovered exact state or action. Related fixture · `#/projects/FLT/tasks` | `/projects/tasks and /projects/FLT/tasks` · retained baseline: not replayed. Current state not replayed. | In deployed 1.261129.13 both Close and Back kept the filter but reset 64/96 px and focus to BODY. Private phone retained 375 px with its opener. Live context parity remains open. |
| `DB-TASK-EXECUTIONS` | Task detail | v67 fixture locator · `#/projects/FLT/tasks/T-FLT-99239?tab=history` | `/projects/FLT/tasks/<task-with-question>` · retained baseline: not replayed. Current state not replayed. | Exact fixture execution ID and inline details are verified. Dedicated read-only execution owner routing and deployed parity remain open. |
| `DB-TASK-RESULT-CHECKS` | Task detail | Uncovered exact state or action. Related fixture · `#/projects/FLT/tasks/<task-with-details>?pilot=context` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: observed. Current state not replayed. | Result shown on task; readback of selected artifact and exact verification may vary by offer. T-FLT-227. |
| `DB-TASK-RESULT-ELIGIBILITY` | Task detail | v67 fixture locator · `#/questions/<acceptance-question>?case=24` | `/projects/FLT/tasks/<task-with-question>` · retained baseline: not replayed. Current state not replayed. | Current versus superseded offer, earlier eligible result, withdrawal, retry, failure and reopen under retained authority. T-FLT-227. |
| `DB-TASK-SHARE-TARGET` | Task detail | Uncovered. No exact v67 state binding established. | `Task and result detail` · retained baseline: not replayed. Current state not replayed. | Product target for email/expiry. Source and live path absence need confirmation. T-FLT-229. |
| `DB-TASK-PRIORITY` | Task detail | v67 fixture locator · `#/projects/FLT/tasks?group=priority` | `/projects/FLT/tasks/<task-with-details>` · retained baseline: not replayed. Current state not replayed. | Verify access indicators for priority update and whether recorded state reflects applied change, in fixture. T-FLT-229. |
| `DB-RESULTS-CATALOGUE` | Results catalogue | v67 fixture locator · `#/projects/results` | `/projects/results` · retained baseline: observed. Current state not replayed. | Need embedded catalogue, scoped filters and stored-versus-technical artifact policy. T-FLT-229. |
| `DB-RESULTS-PROJECT` | Results catalogue | v67 fixture locator · `#/projects/FLT/results` | 1 Dec · 1.261201.14 · the Fleet Results catalogue showed Created and the date range at both widths and themes. | Verify actual scoped contents, exact opener, focus and list position through all result formats. |
| `DB-RESULT-DETAIL-IMAGE` | Result viewer | Rendered in v67 · `#/projects/FLT/results/<image-result>` | 1 Dec · 1.261201.14 · `/projects/FLT/results/<image-result>` showed PNG and selected-result metadata in three settled cells. Desktop dark detail settled state remains unknown. | Verify pixel content, open from the ordinary catalogue and return focus and pane. Metadata and layout do not qualify the viewer interaction. |
| `DB-RESULT-DETAIL-CATALOGUE` | Result viewer | v67 fixture locator · `#/results/<image-result>` → `#/projects/FLT/results/<image-result>` | `/results/<image-result>` · retained baseline: observed. Current state not replayed. | Check alias and Close from cold link versus retained launcher; thumbnail is separate evidence. T-FLT-227. |
| `DB-RESULT-TEXT` | Result viewer | v67 fixture locator · `#/results/formats-log` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Need a current text/plain sample and Range paging. T-FLT-229. |
| `DB-RESULT-JSON` | Result viewer | v67 fixture locator · `#/results/formats-json` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Need a current JSON sample and Preview/Source and malformed fallback checks. T-FLT-229. |
| `DB-RESULT-ARCHIVE` | Result viewer | v67 fixture locator · `#/results/formats-archive` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Check no inline view, link target and download entitlement separately. T-FLT-229. |
| `DB-RESULT-VIDEO` | Result viewer | v67 fixture locator · `#/results/formats-video` | `/projects/FLT/results/<result>` · retained baseline: retained. Current state not replayed. | Need source, metadata, permitted playback and poster evidence. T-FLT-229. |
| `DB-RESULT-MARKDOWN` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990266` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Source/Preview, large report paging and direct/Back. Download access confirmed for exact seed bytes. T-FLT-229. |
| `DB-RESULT-HTML` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990265`, `#/results/formats-html` | 30 Nov · 1.261130.3 · Preview/Source worked on a retained HTML result. Deployed Close lost the opener and reset the pane. Current release not replayed. | Readable hosted iframe pixels and the benign interior control remain unverified. Recheck live Close and the exact opener. |
| `DB-RESULT-SVG` | Result viewer | v67 fixture locator · `#/results/formats-svg` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Separate image render from source and prevent active SVG; real sample needed. T-FLT-229. |
| `DB-RESULT-JSONL` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990268` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Find an eligible visible JSONL result. Do not equate hidden technical transcript sidecar with a user result. T-FLT-229. |
| `DB-RESULT-CSV` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990267` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Verify actual table, mobile wrapping and Source on existing CSV. T-FLT-229. |
| `DB-RESULT-DIFF` | Result viewer | v67 fixture locator · `#/results/formats-diff` | `/results/<result>` · retained baseline: observed. Current state not replayed. | Unified/Source and malformed fallback, including a task result and revisions in Library. T-FLT-229. |
| `DB-RESULT-OTHER-TEXT` | Result viewer | v67 fixture locator · `#/projects/FLT/results?q=source-sample` | `/projects/FLT/results/<text-result>` · retained baseline: not replayed. Current state not replayed. | YAML, TOML, SQL, shell, XML and other textual types share source-only viewer. Keep dialect-specific privacy and line wrapping. T-FLT-229. |
| `DB-RESULT-IMAGE-FORMATS` | Result viewer | v67 fixture locator · `#/results/formats-png`, `#/results/formats-jpeg` | `/projects/FLT/results/<image-result>` · retained baseline: not replayed. Current state not replayed. | PNG scoped evidence. JPEG, GIF, WebP, AVIF, BMP are source-classified subtypes needing separate records. T-FLT-189. |
| `DB-RESULT-IMAGE-VIEWER` | Result viewer | v67 fixture locator · `#/results/formats-question-image`, `#/results/formats-task-image`, `#/results/formats-message-image` | `/projects/FLT/results/<image-result>` · retained baseline: retained. Current state not replayed. | T-FLT-189 edge-to-edge Fit/Actual/Zoom/Escape design ref. Equivalent live open/close and gesture behavior unknown. T-FLT-189. |
| `DB-RESULT-PDF-DOWNLOAD` | Result viewer | v67 fixture locator · `#/results/formats-pdf` | Exact live route unknown · retained baseline: observed on 1.261129.13. Current state not replayed. | Verify completed native download, exact mobile result-row return and keyboard focus restored to the origin on live. Fleet retains the scoped evidence under this scenario ID. |
| `DB-RESULT-OTHER-DOWNLOAD` | Result viewer | v67 fixture locator · `#/results/formats-unsupported` | `/projects/FLT/results/<binary-result>` · retained baseline: not replayed. Current state not replayed. | Unsupported binary/audio/3D MIME download branch per source. Inline handler gaps separate from unobserved file visibility. T-FLT-229. |
| `DB-RESULT-PENDING` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990232` | `/projects/FLT/results/<pending-result>` · retained baseline: not replayed. Current state not replayed. | Artifact state vs per-store copy pending; no fabricated live artifact. T-FLT-229. |
| `DB-RESULT-UNAVAILABLE` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990299` | `/results/R-FLT-999999999` · retained baseline: fallback. Current state not replayed. | Distinguish missing-readable route, failed verification, unavailable payload and unauthorized access. Check action gating under fixture. T-FLT-229. |
| `DB-RESULT-COPY-UNAVAILABLE` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990233` | Exact live route unknown · retained baseline: observed on 1.261129.13. Current state not replayed. | Show issued copy, retry/state and no live delete or placement. T-FLT-229. |
| `DB-RESULT-MALFORMED` | Result viewer | v67 fixture locator · `#/results/formats-malformed-json` | `/projects/FLT/results/<damaged-result>` · retained baseline: not replayed. Current state not replayed. | Fallback for JSON/JSONL/diff parser error, Range error and video/image fetch error. Simulate only. T-FLT-229. |
| `DB-RESULT-OWNER-LINK` | Result viewer | v67 fixture locator · `#/projects/FLT/results/<image-result>?inspect=owner` | `/results/<image-result>` · retained baseline: observed. Current state not replayed. | Project/task/execution owner versus launcher. Test cold and warm Close, Back, refresh and return. T-FLT-227. |
| `DB-RESULT-COMPARE-ANNOTATE` | Result viewer | v67 fixture locator · `#/projects/FLT/results/<image-result>?compare=different&pilot=context` | `/projects/FLT/results/<image-result>` · retained baseline: source-confirmed gap. Current state not replayed. | Comparison full-viewport Image only verified for the equal-size fixture and scoped context. Annotation, mixed aspect ratios, physical pinch and live implementation/authority remain open. |
| `DB-RESULT-PREVIEW-LINK` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990234` | Exact live route unknown · retained baseline: observed on 1.261129.13. Current state not replayed. | Stored interactive preview exists. Compare result view and link to a running preview under grant separately. T-FLT-229. |
| `DB-RESULT-COPY-STORED` | Result viewer | v67 fixture locator · `#/projects/FLT/results/<image-result>?inspect=stored` | `/results/<image-result>` · retained baseline: observed. Current state not replayed. | Keep visible stored metadata, bytes and per-store verification status separate. T-FLT-227. |
| `DB-RESULT-COPY-PLACED` | Result viewer | v67 fixture locator · `#/projects/FLT/results/<image-result>?inspect=placed` | `/projects/FLT/results/<placed-result>` · retained baseline: not replayed. Current state not replayed. | Observe named store and location, copy status and available payload. No placement mutation. T-FLT-229. |
| `DB-RESULT-ACCESS-DENIED` | Result viewer | v67 fixture locator · `#/projects/FLT/results/R-FLT-990298` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Role-denied case remains unprobed. Simulate masked metadata and no download under a denied grant. T-FLT-229. |
| `DB-RESULT-MEDIA-ERROR` | Result viewer | v67 fixture locator · `#/results/formats-image-error` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Image decode, video metadata/network failure and rendering retry. Simulate and distinguish from real missing-result fallback. T-FLT-229. |
| `DB-RESULT-TOO-LARGE` | Result viewer | v67 fixture locator · `#/results/formats-large` | `/results/<result>` · retained baseline: not replayed. Current state not replayed. | Large paged JSON is observable. A separate too-large-to-preview state is a contract target requiring a matching policy/data instance. T-FLT-229. |
| `DB-RESULT-3D-TARGET` | Result viewer | Uncovered. No exact v67 state binding established. | Exact live route unknown · retained baseline: target. Current state not replayed. | 3D remains a target. An exact v67 interactive viewer scene and deployed proof are both absent from the reconciled evidence. |
| `DB-RESULT-TEXT-MARKDOWN-AUTO` | Result viewer | v67 fixture locator · `#/results/formats-plain-markdown` | `/projects/FLT/results/<result-with-owner>` · retained baseline: retained. Current state not replayed. | Stored text/plain document classified as Markdown based on file name. Verify this path separately from plain source text and media-type-only dispatch. T-FLT-229. |
| `DB-RESULT-LOADING` | Result viewer | v67 fixture locator · `#/results/formats-loading` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Viewer specification defines immediate header/body skeleton. Render using deterministic delayed response. Exact current loading frame unverified. T-FLT-229. |
| `DB-DELIVERY-CATALOGUE` | Projects Delivery | v67 fixture locator · `#/projects/delivery` | `/projects/delivery` · retained baseline: observed. Current state not replayed. | Need deployed Projects frame and explicit action-grant states for queue and releases. T-FLT-229. |
| `DB-DELIVERY-PROJECT` | Projects Delivery | v67 fixture locator · `#/projects/TST/delivery` | `/projects/FLT/delivery` · retained baseline: observed. Current state not replayed. | Verify fixed project scope and return from a selected delivery. T-FLT-229. |
| `DB-DELIVERY-DETAIL-PROJECT` | Projects Delivery | v67 fixture locator · `#/projects/TST/delivery/example~harbor~41` | `/projects/FLT/delivery/<delivery-record>` · retained baseline: observed. Current state not replayed. | Find an exact currently readable PR, verify queue/release and ready/merge authority without writes. T-FLT-229. |
| `DB-DELIVERY-DETAIL-CATALOGUE` | Projects Delivery | v67 fixture locator · `#/projects/delivery/example~quay~82` | `/projects/delivery/<delivery-record>` · retained baseline: observed. Current state not replayed. | Verify cross-project launcher and canonical project owner route. T-FLT-229. |
| `DB-DELIVERY-PERMISSIONS` | Projects Delivery | v67 fixture locator · `#/projects/TST/delivery/example~harbor~41?case=denied` | `/projects/FLT/delivery` · retained baseline: not replayed. Current state not replayed. | Inspect ready, queued, merge and installed release records, then synthesize denied, stale and cancel-merge. T-FLT-229. |
| `DB-BOT-TASKS` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=tasks` | Exact live route unknown · retained baseline: the live task list for a Fleet bot on 1.261129.13 crossed two page boundaries, showed a final total labelled complete, and displayed a historical subset across the two reviewed viewports. Current state not replayed. | Require settled live task rows and managed relationship. Preserve prototype limits. T-FLT-226. |
| `DB-BOT-TASKS-WAITING` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=tasks&bucket=waiting` | `/library/bots/<bot>?tab=tasks (Waiting)` · retained baseline: not replayed. Current state not replayed. | Need current bot waiting filter and project task owner link. T-FLT-226. |
| `DB-BOT-TASKS-HISTORICAL` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=tasks&bucket=history` | Exact live route unknown · retained baseline: live sampled hal0 browser back returned to the tasks route at the first window and lost the historical filter, nonzero offset and opener focus. Current state not replayed. | Mounted third window, terminal count and canonical task return are verified in the private fixture. Real end-to-end parity, counted memberships and live reload remain separately scoped. |
| `DB-BOT-TASKS-ACTIVE` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=tasks&bucket=active` | `/library/bots/<bot>?tab=tasks` · retained baseline: not replayed. Current state not replayed. | Confirm settled Active rows and counts plus canonical project task owner. T-FLT-226. |
| `DB-BOT-TALK-RETURN` | Library Bots | Uncovered exact state or action. Related fixture · `#/library/bots/<bot>` | Exact live route unknown · retained baseline: a cross-project PM Talk entry opened its canonical conversation and browser Back landed at the bot tasks route. Current state not replayed. | Both contextual Bot owners select a known canonical conversation and return in the current fixture. Retain live route and observed return independently. Actual role permissions and write outcomes are unverified. |

### Projects and Bots configuration

| Scenario | Owning surface | Exact v67 scene or uncovered scope | Deployed route and evidence | Gap or remaining proof |
|---|---|---|---|---|
| `DB-PROJECT-HISTORY` | Projects | v67 fixture locator · `#/projects/FLT/history` | Exact live route unknown · retained baseline: observed in four layouts at `/projects/<project>/history`. Current state not replayed. | Lab and valid kind restoration after shared Close, Back and Spotlight return verified in the connected book. The compact fixture has zero scroll range. Deployed route currently shows All for the same direct kind query. Live parity and permissions remain open. |
| `DB-PROJECT-CATALOGUE` | Projects | v67 fixture locator · `#/projects` | `/projects` · retained baseline: observed. Current state not replayed. | Acceptance scene covers a block. Need project tree, scope and resource summary. T-FLT-229. |
| `DB-PROJECT-OVERVIEW` | Projects | v67 fixture locator · `#/projects/<project>` | `/projects/FLT` · retained baseline: observed. Current state not replayed. | Verify PM launcher and task, pipeline, result and conversation ownership. Reuse the shared task row only in its settled scope. T-FLT-229. |
| `DB-PROJECT-SETUP` | Projects | v67 fixture locator · `#/projects/FLT/setup` | 1 Dec · 1.261201.14 · selected Setup route rendered its shell. Scoped field data remained unobserved in this walk. | Verify settled project values, permissions and provenance on each selected section. |
| `DB-PROJECT-NEW` | Projects | v67 fixture locator · `#/projects?new=1` | `/projects` · retained baseline: observed. Current state not replayed. | Locate inline create form under the current grant. Cover validation and cancel in simulation only. T-FLT-229. |
| `DB-PROJECT-SETUP-READINESS` | Projects | v67 fixture locator · `#/projects/TST/setup?readiness=error` | `/projects/FLT/setup` · retained baseline: not replayed. Current state not replayed. | Read observed source, readiness and error; do not run on live. T-FLT-227. |
| `DB-PROJECT-SETUP-PROVENANCE` | Projects | v67 fixture locator · `#/projects/TST/setup?provenance=repository-changed` | `/projects/FLT/setup` · retained baseline: not replayed. Current state not replayed. | Inherited/default, local vs repo, archived or unsaved, same source vs conflict, applied and unknown. Confirm fields before any transfer. T-FLT-227. |
| `DB-PROJECT-SETUP-RESOURCES` | Projects | v67 fixture locator · `#/projects/TST/setup?resources=tools` | `/projects/FLT/setup` · retained baseline: not replayed. Current state not replayed. | Execution, access, repositories, providers, artifact locations, acceptance policy, resources and saved defaults. Save/cancel/retry/conflict synthetic only. T-FLT-229. |
| `DB-PROJECT-GRANTS` | Projects | v67 fixture locator · `#/projects/FLT/setup?journey=intake&setupAccess=missing-grant` | `/projects/FLT/access` · retained baseline: shell only. Current state not replayed. | Confirm alias and direct grant presentation. Keep requester/reader/editor distinct. Approval simulation only. T-FLT-229. |
| `DB-PROJECT-RETENTION-TARGET` | Projects | Rendered in v67 · `#/projects/FLT/setup?journey=retention` | `/projects/FLT/setup` · retained baseline: target. Current state not replayed. | Contract target only. No page or live operation grant established here. T-FLT-229. |
| `DB-PROJECT-INTAKE` | Projects | v67 fixture locator · `#/projects/FLT/setup?journey=intake` | `/projects/FLT/setup` · retained baseline: not replayed. Current state not replayed. | Observe granted connection binding and readiness; YouTrack operation, pause and retire require separate fixture. T-FLT-229. |
| `DB-PROJECT-RESOURCE-DRILLDOWN` | Projects | v67 fixture locator · `#/projects/<project>/setup?resources=costs` | `/projects and /projects/FLT` · retained baseline: not replayed. Current state not replayed. | Totals by measured, subscription-equivalent or unknown, dimensions and source execution return. T-FLT-229. |
| `DB-BOT-CATALOGUE` | Library Bots | v67 fixture locator · `#/library/bots` | `/library/bots` · retained baseline: shell only. Current state not replayed. | The exact shared CatalogueTree and visible scoped Close/Back are verified for a Fleet bot and a cross-project bot. The two-row fixture has zero scroll range. Full population and nonzero return, real write permissions, and production parity require separate evidence. |
| `DB-BOT-NEW` | Library Bots | v67 fixture locator · `#/library/bots/new` | `/library/bots/new` · retained baseline: observed. Current state not replayed. | Verify new Settings picker visibility and navigation without creating a bot. T-FLT-224. |
| `DB-BOT-OVERVIEW` | Library Bots | v67 fixture locator · `#/library/bots/<bot>` | `/library/bots/<bot>` · retained baseline: observed. Current state not replayed. | Verify status, last activity and named talk destination distinct from bot identity. T-FLT-227. |
| `DB-BOT-AUTOMATIONS` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=automations` | `/library/bots/<bot>?tab=automations` · retained baseline: shell only. Current state not replayed. | Verify schedules, triggered state, filtered runs and scoped edit affordance. T-FLT-229. |
| `DB-BOT-RUNS` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=runs` | `/library/bots/<bot>?tab=runs` · retained baseline: shell only. Current state not replayed. | Verify reasons, revision and linked execution. T-FLT-229. |
| `DB-BOT-SETTINGS` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=settings` | `/library/bots/<bot>?tab=settings` · retained baseline: observed. Current state not replayed. | Confirm bot-owning parent, effective grants, inputs and return on independent live walk. T-FLT-227. |
| `DB-BOT-SETTINGS-GRANTS` | Library Bots | v67 fixture locator · `#/library/bots/B-TST-1?tab=settings&case=denied` | `/library/bots/<bot>?tab=settings` · retained baseline: not replayed. Current state not replayed. | Editable versus inherited bot and project config, scoped project memory, and rejection/uncertain readback using fixture. T-FLT-227. |
| `DB-BOT-AUTOMATION-DISABLED` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=automations&state=disabled` | `/library/bots/<bot>?tab=automations` · retained baseline: not replayed. Current state not replayed. | Need disabled/enabled and no next run if paused. No scheduling mutation. T-FLT-229. |
| `DB-BOT-RUN-UNCONFIRMED` | Library Bots | v67 fixture locator · `#/library/bots/<bot>?tab=runs&filter=unconfirmed` | `/library/bots/<bot>?tab=runs` · retained baseline: not replayed. Current state not replayed. | Need separate quiet, skipped, queued, failed and unconfirmed examples under same bot. T-FLT-229. |

### Architect definitions and evaluation

| Scenario | Owning surface | Exact v67 scene or uncovered scope | Deployed route and evidence | Gap or remaining proof |
|---|---|---|---|---|
| `DB-PROJECT-PIPELINES` | Projects | v67 fixture locator · `#/projects/FLT/pipelines` | `/projects/<project>/pipelines` · retained baseline: observed. Current state not replayed. | Verify project pipeline list and linked definition, scope and resource facts. T-FLT-229. |
| `DB-PROJECT-PIPELINE-OVERVIEW` | Projects | v67 fixture locator · `#/projects/<project>/pipelines/<pipeline>` | `/projects/<project>/pipelines/<pipeline>` · retained baseline: observed. Current state not replayed. | Need actual execution/resource data in scoped project pipeline. T-FLT-229. |
| `DB-PROJECT-PIPELINE-EXPERIMENTS` | Projects | v67 fixture locator · `#/projects/<project>/pipelines/<pipeline>?tab=experiments` | `/projects/<project>/pipelines/<pipeline>?tab=experiments` · retained baseline: observed. Current state not replayed. | Verify lab links, sample comparison and unavailable state. T-FLT-229. |
| `DB-PROJECT-PIPELINE-DEFINITION` | Projects | v67 fixture locator · `#/projects/<project>/pipelines/<pipeline>?tab=definition` | `/projects/<project>/pipelines/<pipeline>?tab=definition` · retained baseline: observed. Current state not replayed. | Verify sourced revision, inherited settings and Library return. T-FLT-229. |
| `DB-PROJECT-PIPELINE-HISTORY` | Projects | v67 fixture locator · `#/projects/<project>/pipelines/<pipeline>?tab=history` | `/projects/<project>/pipelines/<pipeline>?tab=history` · retained baseline: observed. Current state not replayed. | Check version/time/events and parent return. T-FLT-229. |
| `DB-LIBRARY-ROOT` | Library | v67 fixture locator · `#/library` | `/library` · retained baseline: observed. Current state not replayed. | Need real tree with summary, selected root and readable loading/empty cases. T-FLT-229. |
| `DB-LIBRARY-METHODS` | Library | v67 fixture locator · `#/library/methods` | `/library/methods` · retained baseline: observed. Current state not replayed. | Verify method root, taxonomy and recommendations owned by Library. T-FLT-229. |
| `DB-LIBRARY-AGENTS` | Library | v67 fixture locator · `#/library/agents` | `/library/agents` · retained baseline: observed. Current state not replayed. | Verify harness/category list, drift, details, saved scope and long names. T-FLT-229. |
| `DB-LIBRARY-PIPELINES` | Library | v67 fixture locator · `#/library/pipelines` | `/library/pipelines` · retained baseline: observed. Current state not replayed. | Verify steps, usage, recommended defaults and owner links. T-FLT-229. |
| `DB-LIBRARY-SKILLS` | Library | v67 fixture locator · `#/library/skills` | `/library/skills` · retained baseline: shell only. Current state not replayed. | Verify actual skill group and visibility of files/members. T-FLT-229. |
| `DB-LIBRARY-CHANGES` | Library | v67 fixture locator · `#/library/changes` | `/library/changes` · retained baseline: observed. Current state not replayed. | Verify repository and host drift, stage and corresponding definition/host links. T-FLT-229. |
| `DB-AGENT-DEFINITION` | Library Agents | v67 fixture locator · `#/library/agents/antigravity-researcher?tab=configuration` | `/library/agents/antigravity-researcher` · retained baseline: observed. Current state not replayed. | Need real detail inside Library tree with editor permissions. T-FLT-229. |
| `DB-PIPELINE-DEFINITION` | Library and Projects Pipelines | v67 fixture locator · `#/library/pipelines/coding-task` | `/library/pipelines/worker-agent` · retained baseline: observed. Current state not replayed. | Need actual step hierarchy, definition vs runs, and grants. T-FLT-229. |
| `DB-SKILL-DETAIL` | Library Skills | v67 fixture locator · `#/library/skills/design-first-ui` | `/library/skills/design-first-ui` · retained baseline: observed. Current state not replayed. | Verify file, active/repository and agent ownership links. T-FLT-229. |
| `DB-METHOD-DETAIL` | Library Methods | v67 fixture locator · `#/library/methods/catalogue` | `/library/methods/catalogue` · retained baseline: observed. Current state not replayed. | Need scoped recommendation state and exact method identifier. T-FLT-229. |
| `DB-AGENT-EFFECTIVE` | Library Agents | Rendered in v67 · `#/library/agents/antigravity-researcher?tab=effective` | 1 Dec · 1.261201.14 · named antigravity-researcher and Effective rendered at both widths and themes. | Verify effective source layers and returns from actual linked pipelines and missing or stale revisions. |
| `DB-AGENT-DIFF` | Library Agents | v67 fixture locator · `#/library/agents/antigravity-researcher?tab=diff` | `/library/agents/antigravity-researcher` · retained baseline: observed. Current state not replayed. | Verify both revisions and no-difference case. T-FLT-229. |
| `DB-AGENT-COMPATIBILITY` | Library Agents | v67 fixture locator · `#/library/agents/antigravity-researcher?tab=compatibility` | `/library/agents/antigravity-researcher` · retained baseline: observed. Current state not replayed. | Verify missing host/account facts and field attribution. T-FLT-229. |
| `DB-AGENT-USAGE` | Library Agents | v67 fixture locator · `#/library/agents/antigravity-researcher?tab=usage` | `/library/agents/antigravity-researcher` · retained baseline: observed. Current state not replayed. | Verify consumers, activity and project/experiment links. T-FLT-229. |
| `DB-AGENT-HISTORY` | Library Agents | v67 fixture locator · `#/library/agents/antigravity-researcher?tab=history` | `/library/agents/antigravity-researcher` · retained baseline: observed. Current state not replayed. | Verify history and choice of two revision references. T-FLT-229. |
| `DB-PIPELINE-USAGE` | Library and Projects Pipelines | v67 fixture locator · `#/library/pipelines/coding-task?tab=usage` | `/library/pipelines/worker-agent` · retained baseline: observed. Current state not replayed. | Verify consumers and pipeline run scope. T-FLT-229. |
| `DB-PIPELINE-DIFF` | Library and Projects Pipelines | v67 fixture locator · `#/library/pipelines/coding-task?tab=diff` | `/library/pipelines/worker-agent` · retained baseline: observed. Current state not replayed. | Verify both revisions placed in the right sides. T-FLT-229. |
| `DB-PIPELINE-HISTORY` | Library and Projects Pipelines | v67 fixture locator · `#/projects/FLT/pipelines/coding-task?tab=history&run=run-1042` | `/library/pipelines/worker-agent` · retained baseline: observed. Current state not replayed. | Verify version timeline and source ownership. T-FLT-229. |
| `DB-METHOD-CONFIG` | Library Methods | v67 fixture locator · `#/library/methods/catalogue?tab=configuration` | `/library/methods/catalogue` · retained baseline: shell only. Current state not replayed. | Verify current and inherited method configuration, edit eligibility and inline error. T-FLT-229. |
| `DB-METHOD-DIFF` | Library Methods | v67 fixture locator · `#/library/methods/catalogue?tab=diff` | `/library/methods/catalogue` · retained baseline: observed. Current state not replayed. | Verify baseline and candidate with scope retained. T-FLT-229. |
| `DB-METHOD-HISTORY` | Library Methods | v67 fixture locator · `#/library/methods/catalogue?tab=history` | `/library/methods/catalogue` · retained baseline: observed. Current state not replayed. | Verify provenance, lifecycle, actor and time. T-FLT-229. |
| `DB-LIBRARY-DEFINITION-DRIFT` | Library | v67 fixture locator · `#/library/changes?case=architect` | `/library/changes` · retained baseline: not replayed. Current state not replayed. | Take repository/export vs readonly diffs, stale or applied revision and impacted host. T-FLT-229. |
| `DB-LIBRARY-AGENT-VARIANT` | Library | v67 fixture locator · `#/library/agents/sample-researcher-variant?coverage=variant` | `/library/agents` · retained baseline: not replayed. Current state not replayed. | Confirm variants and compatibility limits underneath actual agent IDs. T-FLT-229. |
| `DB-LIBRARY-SKILL-ASSIGN` | Library | v67 fixture locator · `#/library/skills/design-first-ui?tab=rollout&coverage=assignment` | `/library/skills` · retained baseline: not replayed. Current state not replayed. | Observe assignment affordance and unavailable agent class; changes stay simulated. T-FLT-229. |
| `DB-LIBRARY-METHOD-RECOMMEND` | Library | v67 fixture locator · `#/library/methods/catalogue?tab=configuration&coverage=recommendation` | `/library/methods` · retained baseline: not replayed. Current state not replayed. | Read exact scope and recommendation source. Promotion separate from assessment. T-FLT-229. |
| `DB-LAB-ROOT` | Lab | v67 fixture locator · `#/lab` | `/lab` · retained baseline: observed. Current state not replayed. | Verify tree/leaderboard, waiting review and source run links. T-FLT-229. |
| `DB-LAB-NEW` | Lab | v67 fixture locator · `#/lab/new?useCase=<cross-project-use-case>&fixture=editor` | `/lab/new` · retained baseline: observed. Current state not replayed. | Check variant, evaluator, task set and role-gated launch preview; no submit. T-FLT-229. |
| `DB-LAB-USE-CASE` | Lab | v67 fixture locator · `#/lab/use-case:<cross-project-use-case>` | `/lab/use-case:<benchmark-use-case>` · retained baseline: observed. Current state not replayed. | Verify real examples, history and exact eligible Run in Lab destination. T-FLT-229. |
| `DB-LAB-COLLECTION` | Lab | v67 fixture locator · `#/lab/suite:fleet-projects` | `/lab/suite:fleet-projects` · retained baseline: observed. Current state not replayed. | Verify project collection and comparison scope. T-FLT-229. |
| `DB-LAB-EXPERIMENT` | Lab | v67 fixture locator · `#/lab/<experiment>` | 1 Dec · 1.261201.14 · a named cross-project comparison, Matrix and Variants rendered in three settled cells. Desktop dark detail was not settled. | Verify trial output, comparison provenance, exact return and administrative authority as separate paths. |
| `DB-LAB-MINE` | Lab | v67 fixture locator · `#/lab/mine` | `/lab/mine` · retained baseline: observed. Current state not replayed. | Distinguish empty for this grant from unavailable or unbuilt drafts. T-FLT-229. |
| `DB-LAB-MINE-NEW` | Lab | v67 fixture locator · `#/lab/mine/new` | `/lab/mine/new` · retained baseline: fallback. Current state not replayed. | Verify whether a creation affordance is exposed to this identity. Use no real draft. T-FLT-229. |
| `DB-LAB-TRIAL-DETAIL` | Lab | Rendered in v67 · `#/lab/<experiment>?tab=trials&filter=pass&trial=<passing-trial>&pane=plan` | 29 Nov · 1.261129.13 · audit measured a named cross-project trial plan and Close to BODY. Current trial-panel return unknown. | v67 plan rendered in four profiles, without a new return action check. Verify original matrix-cell focus and exact source execution on released Fleet. |
| `DB-LAB-DECISION` | Lab | v67 fixture locator · `#/lab/<experiment>?tab=decision` | `/lab/<experiment>` · retained baseline: observed. Current state not replayed. | Find current experiment with decision state and answerer. No promotion. T-FLT-229. |
| `DB-LAB-CONFOUNDERS` | Lab | v67 fixture locator · `#/lab/<experiment>?tab=variants` | `/lab/<experiment>` · retained baseline: shell only. Current state not replayed. | Harness/model/version availability, confounders and uncertainty. T-FLT-229. |
| `DB-LAB-PERSONAL-EXISTING` | Lab | v67 fixture locator · `#/lab/mine/draft-document-check` | `/lab/mine/<draft>` · retained baseline: not replayed. Current state not replayed. | No legacy readable existing draft under the site-agent read grant. Current case unproven without changing grant. T-FLT-229. |
| `DB-LAB-FAIL-RETRY` | Lab | v67 fixture locator · `#/lab/<experiment>?fixture=editor&tab=trials&filter=issues&trial=<issue-trial>` | `/lab/<experiment>` · retained baseline: not replayed. Current state not replayed. | Stale/exhausted, authorization and rerun are prototype cases pending evidence. T-FLT-229. |
| `DB-LAB-ASSESSMENT` | Lab | v67 fixture locator · `#/lab/<experiment>?tab=assessment` | `/lab/<experiment>` · retained baseline: shell only. Current state not replayed. | Keep assessment provenance and recommendation separate. Find read-only existing examples. T-FLT-229. |
| `DB-LAB-ANALYSIS-TO-EXPERIMENT` | Lab | v67 fixture locator · `#/projects/<project>/setup?resources=costs&analysis=<analysis>` | `System spend, Conversations and Lab` · retained baseline: not replayed. Current state not replayed. | Contract journey from evidence to new experiment. No current direct product path established. T-FLT-229. |
| `DB-LAB-TRIAL-MATRIX` | Lab | v67 fixture locator · `#/lab/<experiment>?tab=trials` | `/lab/<experiment>` · retained baseline: observed. Current state not replayed. | Selected cells, scores, resource basis and source run required. Matrix body observation is separate from individual trial-detail checks. T-FLT-229. |

### System and Balancing

| Scenario | Owning surface | Exact v67 scene or uncovered scope | Deployed route and evidence | Gap or remaining proof |
|---|---|---|---|---|
| `DB-LIVE-BALANCE` | System Balancing (T-FLT-231) | v67 fixture locator · `#/system/balancing-live` | `/live` · retained baseline: source-confirmed gap. Current state not replayed. | Exact linked context return verified in the connected fixture. Effective placement order, actual intake, role admission and reason ownership remain open. |
| `DB-LIVE-BALANCE-PREVIEW` | System Balancing (T-FLT-231) | v67 fixture locator · `#/system/balancing-draft` | `/live` · retained baseline: target. Current state not replayed. | Fixture-only preview for pin, prefer/avoid, undo and queued/running consequences. Live availability unknown until control sampled. T-FLT-231. |
| `DB-LIVE-BALANCE-HOST-CONTACT` | System Balancing (T-FLT-231) | Uncovered exact state or action. Related fixture · `#/system/hosts?pilot=balancing-reuse` | `/system/hosts` · retained baseline: retained. Current state not replayed. | Host contact, active slots and queue read independently of effective intake. T-FLT-231. |
| `DB-LIVE-BALANCE-HOST-INTAKE` | System Balancing (T-FLT-231) | Uncovered exact state or action. Related fixture · `#/system/balancing-paused` | `/system/hosts` · retained baseline: not replayed. Current state not replayed. | Host intake field absent from the read response. Require a current scoped input field for allowed, paused, reason and until. Retain unknown until observed. T-FLT-231. |
| `DB-LIVE-BALANCE-ACCOUNT-INTAKE` | System Balancing (T-FLT-231) | Uncovered exact state or action. Related fixture · `#/system/accounts?pilot=balancing-reuse` | `/system/accounts` · retained baseline: retained. Current state not replayed. | Account record intake, distinct logins/hosts, project allowances and quota bases. Same reset time alone does not identify the same provider account. T-FLT-231. |
| `DB-LIVE-BALANCE-SELECTED-PLACEMENT` | System Balancing (T-FLT-231) | Uncovered exact state or action. Related fixture · `#/system/balancing-scoped` | `/live` · retained baseline: retained. Current state not replayed. | Scoped choices from one recorded execution. Separate alternatives and chosen host/account from general placement order. T-FLT-231. |
| `DB-LIVE-BALANCE-AGGREGATE-UNKNOWN` | System Balancing (T-FLT-231) | Uncovered exact state or action. Related fixture · `#/system/balancing-stale` | `/live` · retained baseline: not replayed. Current state not replayed. | Current aggregate did not respond in the retained snapshot. Preserve each observed source and keep aggregate, skip reasons and previews unconfirmed. T-FLT-231. |
| `DB-LIBRARY-MODEL-CLASS` | System Balancing (T-FLT-231) | v67 planned state · `#/library/agents/antigravity-researcher?tab=configuration&coverage=model-class` | Exact live route unknown · retained baseline: target. Current state not replayed. | Model-class ordered candidate definitions and effective model/harness choice. Current exposed route unknown. T-FLT-231. |
| `DB-SYSTEM-ROOT` | System | v67 fixture locator · `#/system?view=catalogue` | 1 Dec · 1.261201.14 · System, Hosts and Spend entry rendered at both widths and themes. | Verify named children and state or role semantics independently. |
| `DB-SYSTEM-HOST-DETAIL` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=readiness` | 1 Dec · 1.261201.14 · the detail heading at `/system/hosts/<host>` rendered at both widths and themes. | Verify current contact, intake and access fields per actor. Host reachability alone does not establish either. |
| `DB-SYSTEM-ACCOUNTS` | System | v67 fixture locator · `#/system/accounts` | `/system/accounts` · retained baseline: observed. Current state not replayed. | Verify quota basis, refresh affordance, account scope and detail. T-FLT-229. |
| `DB-SYSTEM-RUNNERS` | System | Uncovered exact state or action. Related fixture · `#/system/runners` | `/system/runners` · retained baseline: observed. Current state not replayed. | Cover provider/job drilldown, grouped runners and unconfirmed status. T-FLT-229. |
| `DB-SYSTEM-AGENTS` | System | v67 fixture locator · `#/system/agents` | `/system/agents` · retained baseline: observed. Current state not replayed. | Verify environment agent gaps, diagnostic link and role-specific remediation. T-FLT-229. |
| `DB-SYSTEM-PROBLEMS` | System | v67 fixture locator · `#/system/problems?filter=open` | `/system/problems` · retained baseline: observed. Current state not replayed. | Cover problem list severity/ownership, empty and unavailable cases. T-FLT-229. |
| `DB-SYSTEM-ACCESS` | System | v67 fixture locator · `#/system/access` | 1 Dec · 1.261201.14 · route rendered Accounts & keys. | Access subgroups and write policy were unprobed. |
| `DB-SYSTEM-CONNECTIONS` | System | Uncovered exact state or action. Related fixture · `#/system/connections` | `/system/connections` · retained baseline: observed. Current state not replayed. | Verify catalogue, state and caller scope with keys masked. T-FLT-229. |
| `DB-SYSTEM-SPEND` | System | v67 fixture locator · `#/system/spend` | `/system/spend` · retained baseline: observed. Current state not replayed. | Verify cost purpose/period/basis, unknown/unpriced and source drilldown. T-FLT-229. |
| `DB-SYSTEM-PEOPLE` | System | Rendered in v67 · `#/system/people` | 1 Dec · 1.261201.14 · the roster and machine identities rendered under the site-agent read grant. | Owner capability, invite and revocation behavior are unknown. |
| `DB-SYSTEM-CONNECTION-DETAIL` | System | v67 fixture locator · `#/system/connections/sample-service?fixture=unknown` | `/system/connections/<connection>` · retained baseline: observed. Current state not replayed. | Check metadata/access/limits and masked credentials. Do not inspect or edit key material. T-FLT-229. |
| `DB-SYSTEM-PERSON-NEW` | System | v67 fixture locator · `#/system/people/new` | `/system/people/new` · retained baseline: observed. Current state not replayed. | Read-only role check. No person, invitation or Cloudflare mutation. T-FLT-229. |
| `DB-SYSTEM-ACCOUNT-DETAIL` | System | v67 fixture locator · `#/system/accounts/sample-account` | `/system/accounts/<account>` · retained baseline: observed. Current state not replayed. | Need exact account and verified observed quota/estimate/staleness. T-FLT-229. |
| `DB-SYSTEM-ENV-FINDING` | System | v67 fixture locator · `#/system/agents/sample-runtime-finding` | `/system/agents/<runtime-finding>` · retained baseline: observed. Current state not replayed. | Locate exact diagnostic item and role control. Avoid remediation actions. T-FLT-229. |
| `DB-SYSTEM-PROBLEM-DETAIL` | System | v67 fixture locator · `#/system/problems/P-9001` | `/system/problems/<problem>` · retained baseline: observed. Current state not replayed. | Locate live details/owner and safe return. Model equality and duplicates. T-FLT-229. |
| `DB-SYSTEM-PERSON-DETAIL` | System | v67 fixture locator · `#/system/people/sample-operator` | `/system/people/<person>` · retained baseline: not replayed. Current state not replayed. | Separate roster permission from editor permission. Use no undisclosed person identifier. T-FLT-229. |
| `DB-SYSTEM-HOSTS` | System | v67 fixture locator · `#/system?view=hosts` | `/system/hosts` · retained baseline: observed. Current state not replayed. | Verify actual host list and canonical alias, then preserve the parent on close. T-FLT-229. |
| `DB-SYSTEM-HOST-NEW` | System | v67 fixture locator · `#/system/hosts/new` | `/system/hosts/new` · retained baseline: observed. Current state not replayed. | Confirm setup route and authorization. Never issue an enrollment command. T-FLT-229. |
| `DB-SYSTEM-CONNECTION-NEW` | System | v67 fixture locator · `#/system/connections/new` | `/system/connections/new` · retained baseline: observed. Current state not replayed. | Confirm form vs unknown or denied. Keep save and key addition simulated. T-FLT-229. |
| `DB-SYSTEM-VERSIONS` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=versions` | `/system/hosts/<host>` · retained baseline: observed. Current state not replayed. | Read exact tab, bundle, coordinator, gateway freshness and daemon observation independently. T-FLT-229. |
| `DB-SYSTEM-STORE-CAPACITY` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=store` | `/system/hosts/<host>` · retained baseline: observed. Current state not replayed. | Free disk separate from store retention, tunnel/quota and change source. T-FLT-229. |
| `DB-SYSTEM-STORE-SETTINGS` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=store` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Inventory target for host capacity, CPU/memory/low space. Check contract/source absence before claiming product absence. T-FLT-229. |
| `DB-SYSTEM-SUBSCRIPTION-INTAKE` | System | v67 fixture locator · `#/system/accounts/sample-account` | `/system/accounts` · retained baseline: not replayed. Current state not replayed. | Authorized balancing and scope read; avoid manual refresh or saved controls. T-FLT-231. |
| `DB-SYSTEM-READINESS` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=readiness` | `/system/hosts/<host>` · retained baseline: not replayed. Current state not replayed. | Host/harness/account readiness, process/contact facts, diagnostic authority and unknown/last seen. T-FLT-229. |
| `DB-SYSTEM-LOCAL-AGENTS` | System | v67 fixture locator · `#/system/access?tab=local-agents` | `/system/access` · retained baseline: observed. Current state not replayed. | Verify subsection availability and scope through rendered safe metadata. Never enroll or reveal credentials. T-FLT-229. |
| `DB-SYSTEM-PERSON-AUTHORITY` | System | Uncovered exact state or action. Related fixture · `#/system/people/sample-operator` | `/system/people` · retained baseline: observed. Current state not replayed. | Observe roster separately from invite, Cloudflare sync, access divergence and denial for current grant. T-FLT-229. |
| `DB-SYSTEM-PERSON-SHARES` | System | v67 fixture locator · `#/system/people/sample-operator?tab=shares&fixture=revoked` | Exact live route unknown · retained baseline: not replayed. Current state not replayed. | Share, expiry and revocation inventory targets. No person/grant change. T-FLT-229. |
| `DB-SYSTEM-AUDIT-DELIVERY` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=store` | `/system/hosts/<host>` · retained baseline: observed. Current state not replayed. | Release stage versus actually running component and observed agent updates. T-FLT-229. |
| `DB-SYSTEM-CONNECTION-UNHEALTHY` | System | v67 fixture locator · `#/system/connections/sample-service?fixture=unknown` | `/system/connections` · retained baseline: not replayed. Current state not replayed. | Scope, error vs no keys and exact owner link. Never display provider credential material. T-FLT-229. |
| `DB-SYSTEM-PROBLEM-ACTIONS` | System | Uncovered exact state or action. Related fixture · `#/system/problems/P-9001` | `/system/problems` · retained baseline: not replayed. Current state not replayed. | Scope-specific fix/question, find resolved/unassigned records, observe without resolving. T-FLT-229. |
| `DB-SYSTEM-SPEND-UNKNOWN` | System | v67 fixture locator · `#/system/spend?fixture=unknown` | `/system/spend` · retained baseline: not replayed. Current state not replayed. | Cost bases, unknown coverage and unpriced rows, inspect period and source owner. T-FLT-229. |
| `DB-SYSTEM-HOST-ENVIRONMENTS` | System | v67 fixture locator · `#/system/hosts/sample-linux?tab=environments` | `/system/hosts/<host>` · retained baseline: not replayed. Current state not replayed. | Host and account users/readiness while keeping identities and credentials private. Verify later role-specific environment detail. T-FLT-229. |
| `DB-SYSTEM-PEOPLE-DENIED` | System | v67 fixture locator · `#/system/people?fixture=denied` | `/system/people` · retained baseline: not replayed. Current state not replayed. | Pinned view defines a denied message for a non-managing identity. This run exercised only the roster visible to the site agent and invite affordance. T-FLT-229. |
| `DB-SYSTEM-ACCESS-SERVICES` | System | v67 fixture locator · `#/system/access?tab=services` | `/system/access` · retained baseline: observed. Current state not replayed. | Granted services versus request access, existing and unavailable scopes. Key handling stays within the current operation boundary. T-FLT-229. |
| `DB-SYSTEM-ACCESS-SERVERS` | System | v67 fixture locator · `#/system/access?tab=servers` | `/system/access` · retained baseline: observed. Current state not replayed. | Current book reaches one shared synthetic grant via ordinary System Servers and cross-project Setup. Close restores each exact opener. Current access, actual deployed grant connection and permission effects remain unverified. |
| `DB-SYSTEM-ACCESS-SUBSCRIPTIONS` | System | v67 fixture locator · `#/system/access?tab=subscriptions` | `/system/access` · retained baseline: observed. Current state not replayed. | Logins per host, scoped grants, API credits and browser-only links. Read metadata only. T-FLT-229. |
| `DB-SYSTEM-PEOPLE-MACHINE` | System | v67 fixture locator · `#/system/people` | 1 Dec · 1.261201.14 · machine identities were separately displayed in the roster. | Verify identity-specific read restrictions and administrative authority separately. |
