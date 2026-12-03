# Product map

What exists in the Fleet web app today, where it goes in the seven-section rail, and whether it works on prod. It joins three sources: the [inventory](inventory.md) (what people must see and do), the app routes (`app/src/main.tsx` and `workspaces` in `packages/ui/src/registry.ts`), and the [route consolidation map](../designs/fleet-ia-and-journeys.md#route-consolidation-map). The rebuild on the block library starts from this map. Rules for each screen are in [principles](principles.md) and [owner rules](owner-rules.md).

## Columns

* **Section:** the target rail section (Home, Live, Conversations, Projects, Lab, Library, System) from the [information architecture](../designs/fleet-ia-and-journeys.md#1-closed-information-architecture).
* **Route and screen:** the current route and what it renders; `<id>` is an opened item.
* **Built:**
  * *built*: the capability works as the inventory asks, on the current screen.
  * *partly*: part of it exists, or it exists without the target behaviour (the owner rule it misses is named).
  * *not built*: nothing in the app does it.
* **Prod:**
  * *checked*: opened on https://fleet.ufobe.com as `site-agents`, rendered its content, with no console error and no failed coordinator request.
  * *broken*: with the one-line cause.
  * *not checked*: with the reason. Actions with side effects (send, answer, stop, save, delete) were not clicked; only their presence was seen.
* **Read or action:** coordinator operation names (`op(...)` in `go/coordinator`), as the screen calls them.

Checked on 2026-11-25 against release `1.261125.7`, after the earlier routes were retired (#873). Prod moved to `1.261125.10` during the run, and later rows were checked on those releases. Playwright opened every route at 1440 × 900 and 390 × 844, in dark. Failed requests aborted by navigation (`/api/stream` and reads in flight) are not counted. The journeys come from `node tests/journeys/walk.ts [origin] [WIDTHxHEIGHT]`.

[FLT-63](https://youtrack.ufobe.com/issue/FLT-63) implements code links for Conversations, Session, Lab and Runners. Legacy conversation and experiment links open the same records at their current codes. Expanded Session tool calls hide UUIDs. The production observations below describe the recorded release and need a fresh walk for this change.

## Totals

| | Routes | Capabilities | All |
|---|---|---|---|
| Rows | 45 | 87 | 132 |
| Built | 41 | 64 | 105 |
| Partly | 3 | 17 | 20 |
| Not built | 0 | 6 | 6 |
| Retired | 1 | 0 | 1 |
| Prod checked | 38 | 58 | 96 |
| Prod broken | 2 | 3 | 5 |
| Prod not checked | 4 | 26 | 30 |

Worst broken items:

1. **Transcripts and Results are full of sidecar files** ([FLT-64](https://youtrack.ufobe.com/issue/FLT-64)). Every agent turn ends with 2 to 5 `mcp-lifecycle.jsonl` rows. Nearly all of the 17,943 results in the last 24 h are such files. Open tool lines show raw UUIDs as arguments (OR-38).
2. **Conversation links carry UUIDs** ([FLT-63](https://youtrack.ufobe.com/issue/FLT-63)). A row in the Conversations list opens `/conversations/<uuid>`, and that URL does not move to `/conversations/C-…`. 36 of 48 links on the list carry a UUID, and 49 of 61 on an open session.
3. **Result detail shows internals** ([FLT-39](https://youtrack.ufobe.com/issue/FLT-39)). The URL is now the result's code, but the name holds a hash and a UUID, and the content is raw JSON (OR-38, UR-61).
4. **Reads fail under load** ([FLT-41](https://youtrack.ufobe.com/issue/FLT-41)). No failure reached the browser. System's service list for the last hour shows `definition_list` failing 31 of 224 calls, `executions_runners` 16 of 235 and `lab_leaderboard` 13 of 70 (p95 6 s). The Library tree takes more than 4 s to fill.

Fixed since release `1.261124.39`: `/library/changes` loads (FLT-38). Bot run causes read as plain sentences (FLT-40). Every route now highlights its own rail item, including results, delivery and Lab › Mine (OR-57). Task, result and bot URLs now use codes.

Also seen: System's Needs a look shows a provider's raw JSON message. On Runners, 393 of 410 links carry a UUID. Experiment URLs are UUIDs. A use-case card's head says "0 use cases · 0 runs". `site-agents` cannot open People.

## Journeys

The journeys come from the [information architecture](../designs/fleet-ia-and-journeys.md#3-core-user-journeys-j1j5). The walk never writes: it stops before Launch, Promote and task creation. Walked on `1.261125.7`, then again on `1.261125.10`. Both releases and both widths gave the same result, with no console error and no failed request.

| Journey | Result | Gaps |
|---|---|---|
| J1 Best model at a glance | reached in 4 s | — |
| J2 Fast A/B run | reached up to Launch: use case in 1 click, Run in Lab in 1 more, 9 `EntityPicker`s | Launch not pressed |
| J3 Promote winner | reached: Promote best on the leaderboard with its scope; methods show recommended | Promote not pressed |
| J4 Project execution with attribution | partly: task `T-FLT-62` shows executions, host, delivery stage, tokens, cost and time; Spend breaks it down | no New task on Tasks (tasks start from a conversation, by design) |
| J5 Environment compatibility | partly: hosts open with CLIs and readings | capabilities per harness, not models probed per bound account; `route_decisions` exists for agents, with no screen |

Session view states (the [session page](pages/session.md#states)), on prod:

* **Working:** HAL0 `C-FLT-592` at 1440 and 390 px. The head shows Working, the newest tool line shows its running form, the composer says Steer and Stop sits beside it.
* **Failed:** `C-FLT-570` shows a danger card with the cause and Retry above the transcript. The cause starts with the code word `abandoned:`.
* **Done with a plan:** swarm coordinator `C-FLT-528` shows Plan 2 of 2, Swarm 2 of 2 and Tasks in the context panel.
* **Waiting for you:** not checked. No session on prod waited for an answer during the run.

### Redesign wave proposal

**Status.** Proposed order for human review of the exact repository result. Fleet PM coordinates the review. Propose the next wave only after human acceptance of the plan.

#### Product intent

Use one Solid 2 Fleet shell and shared `packages/ui` representations for operator and administrator work. The same entity opens by a stable deep link and returns to the source that opened it, including the selection, focus and scroll position when that source still exists. Preserve Live. Keep deployed Home and its entry points available until every replacement is verified in production. Each visible UI change has an exact Fleet owner visual selection before implementation and a normal-route check of the released Fleet version.

#### Settled decisions

- Use one shell and shared components. Give an empty pane a useful summary and keep details on demand. Review dark first, then light, at 1440×900 and 390×844.
- Put service and rehearsal scenarios outside product frames.
- Give each object compact, card and full representations with shared controls. Define data, rights, freshness and errors before designing the representations.
- Use one fullscreen image viewer for images from a question, task or conversation. Zoom in the fullscreen viewer and return to the exact thumbnail.
- Design Balancing as its own screen with typed cards. T-FLT-231 owns that lane.
- Keep the approved Quick Start project-choice direction.

#### Rejected directions

- Static Brilliant screen copies drifted from the shared components.
- A mandatory catalogue column took the operator’s source context away.
- Zoom inside a bounded box conflicted with the shared fullscreen viewer.
- The v66 directions for overloaded Conversations counters and filters, flat Results with metadata at the edge, empty fields, and simulation buttons in place of product actions were rejected.
- Removing Home before every replacement is verified live was rejected. Live remains part of the product.

#### Design material, selection and verification

Fleet retains accepted design material for Questions and Quick Start (T-FLT-224), project and bot settings, Delivery and Swarm (T-FLT-235), and Library, Lab and System (T-FLT-236). The v67 book shows the operations bot summary, a shorter Conversations list with Needs me and Running, compact Questions answers with openable attachments, Results detail beside its list, Work controls below messages, the Home dark overview, and service elements in book tools. T-FLT-224 and T-FLT-230 have prototype acceptances recorded under a site-agent identity. Both owner design selections were absent at the handoff. The [scenario register](inventory.md#scenario-register) records where v67 covers each state and where evidence is open.

Each proposed implementation task retains its exact preview, pictures, scope, recipe and verification notes for the Fleet owner to inspect. The [sealed selection procedure](README.md#design-first) remains preferred. While sealing is unavailable, use a [picture-backed unsealed selection recorded by the signed-in Fleet owner](README.md#unsealed-owner-selection) against the exact stored task artifacts. The implementation PR names the decision code and unsealed status. Prototype acceptance leaves owner selection pending. A later answered sealed offer takes precedence.

The protected renderer qualification chain stays on hold (T-FLT-219, T-FLT-204, T-FLT-199 and T-FLT-202). The monitored pilot (T-FLT-186) and renderer-dependent live verification (T-FLT-197) wait on that hold. The waves may use the unsealed path while protected parity remains unverified. The [protected check](../designs/fleet-delivery-pipeline.md#design-approval) attests sealed selections on exact pull request and combined queue candidates. Keep the pilot gaps for ordinary Questions and global Talk/New with return visible in the qualification matrix.

**Wave 1 prerequisite.** Establish the exact v67 source as a repository reference branch before starting implementation. The verified reference material remains private and unpublished while a safe repository route is decided. The plan can proceed through review while the reference branch is pending.

#### Proposed order and exit checks

| Order and scope | Exit check | Owner selection and admission |
|---|---|---|
| **1. Shell, conversation entry, ordinary Questions and global Talk/New.** Shell, Home, Live, History, Questions entry and Conversations own their respective surfaces. T-FLT-224 covers Quick Start direction and T-FLT-228 covers shared button material. | On the released Fleet build, enter ordinary Questions from the shell and open a named record inside and outside the visible Conversations window. Verify direct entry, accessible parent and Back or Close to the same filter, focus and pane position. Open global Talk/New from ordinary Home and a non-Home workspace, preserve project, bot or preset context and return to the exact opener, focus, pane and draft. Check denied and unavailable states without losing the source. Name any unverified target or route, keep the two T-FLT-186 pilot gaps explicit and retain Home and Live. | **Owner-recorded unsealed selection** of each task’s stored preview and pictures when sealing is unavailable. Prefer sealed selection when available. Keep protected parity pending as a separate check. |
| **2. Follow and decide work.** Projects owns task state and delivery scope. Bot Tasks owns its relationship and list state. Conversation owns messages, Questions owns the decision receipt, and Results owns viewers and copy provenance. Reuse T-FLT-226, T-FLT-227 and the T-FLT-189/T-FLT-201 stored-image case. | Open the same task from catalogue, project and bot views. Verify actual scope, grants and unknown facts. Exercise existing message and question direct links and missing or denied recovery. Open a stored image from ordinary Question, Task and Conversation, test fullscreen zoom, and restore the exact thumbnail, focus and scroll on Close and Back. Check recipient, eligible, read-only, already answered and retry states, and verify exact owner links and result viewer states without inheriting an image pass for other formats. | **Sealed owner selection** preferred per task. Use **owner-recorded unsealed selection** with retained pictures when sealing is unavailable. Run protected checks on sealed candidates when qualified. |
| **3. Configure Projects and Bots.** Project Setup owns readiness, source, grants, intake, retention and resources. Library owns Bot Settings, Memory, Automations and Runs. Link T-FLT-235 material to its exact scope. | On the release, show actual owning and inherited values for a named project and bot. Verify the source link, scope and return. Distinguish read-only, denied, stale, unavailable, conflict, pending apply and confirmed readback. Use fixture rehearsals for writes until the appropriate live actor and action are authorized. Verify config data and actual policy separately. | **Sealed owner selection** preferred for per-task scope and state pictures. **Owner-recorded unsealed selection** remains available where sealing is unavailable. |
| **4. Architect definition and evaluation workflow.** Library owns definitions, revisions and effective values. Projects owns scoped pipelines. Lab owns experiments, trials, confounders and assessment. Reuse T-FLT-236 material. | Verify a named definition’s Configuration, Effective, Diff, Compatibility, Usage and History, then the scoped pipeline and a real experiment and trial with exact return. Verify retained execution provenance, missing or partial measures, confounders, personal draft scope and separation of assessment from promotion authority. Repeat desktop and phone, dark and light, on the released routes. | **Sealed owner selection** preferred for each linked task. When sealing is unavailable the **owner-recorded unsealed selection** is the admission path. Record protected parity on sealed candidates only when the verifier qualifies. |
| **5. System, access and Balancing.** System owns People, access, resources, versions, spend and environment findings. T-FLT-231 owns Balancing, with links from Live and Setup. | As the named authorized actor, verify real host, account, intake, resources, access and problem ownership. Retain unknown and stale values with cause and timestamp. Validate typed host, account and project cards, eligibility, preview and scope for any future authorized change. Confirm Live and Wall still provide their established behavior. Never use a reachable host, empty queue or visible control as proof of intake or write permission. | **Sealed owner selection** preferred for role and authority surfaces. **Owner-recorded unsealed selection** remains available with retained scope pictures when sealing is unavailable. Role and write verification are independent. |

In every wave, pin scope, the normal route and its neighbours, the actor, evidence and affected controls before the owner choice. Verify the selected scope on the candidate and on the actual released Fleet build. Record direct entry, Back, Close, refresh, pane scroll, opener focus and missing-origin fallback separately. Mark incomplete width or theme cells and identify code, data or missing-field differences. Keep fixture interaction, live observation and protected parity separate.

#### Home retention and Live

Use the Home retention matrix in Fleet as the cutover checklist. The 29 November read found open questions with no matching session in the Home window. Some had a session outside the window and others had no session ID. A queue sourced only from the visible Conversations sample would have lost both kinds of question. Verify the replacements under the same live actor and project scope before removing Home.

- `DB-HOME-QUESTIONS` needs the ordinary Questions queue, the same typed answer in Task and Conversation, eligibility and settled receipts, and the original source return. Include records without a listed Conversation.
- `DB-HOME-COMPOSER` needs global Talk/New with existing PM, first PM, bot wake, busy bot queue, preset, denied and return cases.
- `DB-HOME-CONVERSATION` needs working bookmarks, pins, cross-project visibility and direct `/home/<code>` recovery to the appropriate canonical Conversation with source context.
- `DB-HOME-OVERVIEW` needs scoped running versus preparing counts, failure grouping and problem ownership through Live, Conversations and System. Preserve Live hosts, slots, activity, Balancing scope and Wall.
- `DB-HOME-ASLEEP-BOT` needs the authorized Wake destination, busy feedback, denial and receipt. Keep idle and unavailable distinct.
- `DB-HOME-EMPTY-GROUPS` needs a useful empty state, accurate loading, stale and offline states, recovery, and quiet refresh preserving scroll.

The Home cutover remains pending until every row has its required production evidence. Preserve Live throughout.

## Pages and rules

Which rules apply to each [page spec](pages/README.md) and whether the built page meets it today. This is a view for people and agents, never a check that fails. The evidence is the prod run above. A rule a row does not name was not checked.

Every page follows the common set: UR-1 to UR-50, UR-62 to UR-93, and the owner rules that are not *Target* ([owner rules](owner-rules.md)). Every page below meets UR-38 (no console error or failed read) and UR-50 (no sideways scroll at 390 px), and highlights its own rail item (OR-57, UR-66). The third column adds the rules for that page in particular.

| Page | Route today | Applies beyond the common set | Meets | Breaks | Not checked |
|---|---|---|---|---|---|
| [Home](pages/home.md) | `/home`, `/home/<code>` | OR-50, OR-53, OR-54, OR-55, OR-58, UR-51 to UR-61 | UR-71, UR-4 (causes in plain words), UR-69 (no UUID link on the idle page) | — | UR-51 (glance time not measured) |
| [Live](pages/live.md) | `/live`, `/live?wall` | OR-56, OR-58, OR-59, UR-51 to UR-55 | UR-69 (no UUID link), UR-4 (the cause line in plain words) | — | the viewer path (no viewer token) |
| [Session](pages/session.md) | `/conversations/<code>`, `/home/<code>` | OR-51, OR-52, OR-53, OR-54, OR-60, UR-56 to UR-61 | OR-52 (tool lines folded), OR-54 (no metrics in the head), OR-60 (context sheet on the phone), UR-59 | OR-38, UR-61: tool lines show raw UUIDs; repeated attachment rows (FLT-64); UR-69: links carry UUIDs (FLT-63) | Waiting for you; timer actions |
| [Overview](pages/overview.md) | retired: `/overview` lands on `/home` | — | — | — | — |
| [Conversations](pages/conversations.md) | `/conversations`, `/conversations/<code>`, `/conversations/new` | OR-51, OR-52, OR-53, OR-54, UR-56 to UR-61 | UR-71 | UR-69, OR-38: list rows open `/conversations/<uuid>`, which does not move to the code (FLT-63) | UR-57, UR-81 |
| [Projects](pages/projects.md) | `/projects`, `/projects/<code>`, `/projects/<code>/<facet>` | OR-45, OR-46 (facets) | UR-69 (no UUID link), OR-45 (inherited defaults folded), OR-46 | OR-59 (Target): `≈` and "partial" fill the task rows | UR-63 |
| [Tasks](pages/tasks.md) | `/projects/tasks`, `/projects/<code>/tasks/<code>` | OR-22, OR-37, OR-39 | UR-69: code URL, 1 of 17 links on a task carries a UUID | — | UR-63, UR-77 |
| [Results](pages/results.md) | `/projects/results`, `/projects/<code>/results/<code>` | OR-22, OR-38 | UR-69: code URL | OR-38, UR-61: the name holds a hash and a UUID, the content is raw JSON (FLT-39); the list is sidecar files (FLT-64) | UR-64 |
| [Delivery](pages/delivery.md) | `/projects/delivery`, `/projects/<code>/delivery/<id>` | OR-22 (stage chip) | UR-69 (no UUID link; `/publishing` lands here), UR-82 (one name) | — | UR-72 (merge actions not clicked) |
| [Library](pages/library.md) | `/library`, `/library/<root>` | OR-30, OR-45, OR-48 | UR-69 | UR-36: the tree takes more than 4 s to fill its roots, with no progress shown (FLT-41) | UR-68 (a root path shows the idle page) |
| [Agents](pages/agents.md) | `/library/agents`, `/library/agents/<id>` | OR-45, OR-48 | UR-69, UR-71, OR-45 (only differences shown) | — | UR-68 (a root path shows the Library idle page) |
| [Pipelines](pages/pipelines.md) | `/library/pipelines`, `/library/pipelines/<id>` | OR-45 | UR-69, OR-45 | — | UR-64 |
| [Catalogue](pages/catalogue.md) | `/library/methods`, `/library/methods/<id>` | OR-45 | UR-69, J3 (recommended status shown) | — | UR-60 |
| [Changes](pages/changes.md) | `/library/changes` | OR-30 | UR-69, UR-36 (loads) | — | UR-72 (take and export not clicked) |
| [Laboratory](pages/laboratory.md) | `/lab`, `/lab/new`, `/lab/<id>`, `/lab/mine` | J1, J2 ([journeys](../designs/fleet-ia-and-journeys.md#3-core-user-journeys-j1j5)), OR-45 | UR-71, UR-52 (decisions waiting lead the idle page), J1 in 4 s, J2 in 2 clicks to the launcher | UR-69, OR-38: experiment URLs are UUIDs | Launch |
| [System](pages/system.md) | `/system`, `/system/<root>/<id>` | OR-29, OR-56, UR-32 | UR-69 on the idle page, UR-52 (Needs a look leads) | UR-4: a provider's raw JSON message in Needs a look | UR-33 (no setting changed) |
| [Hosts](pages/hosts.md) | `/system/hosts/<id>`, `/system/accounts`, `/system/connections/<name>` | OR-56, UR-32 | UR-69, UR-71 | — | UR-33 |
| [Runners](pages/runners.md) | `/system/runners` | OR-29 | UR-52 (today's CI total leads) | UR-69, OR-38: 393 of 410 links carry a UUID | UR-37 |
| [Spend](pages/spend.md) | `/system/spend` | OR-54 (cost is the question here), OR-59 | UR-69, UR-8 (unpriced usage is named) | OR-59 (Target): `≈` marks in the main totals | UR-63 |

## Routes

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Start screen | Home | `/`, redirects to `/home` | built | checked: lands on `/home` | — |
| Home: sessions, their questions, composer, pulse | Home | `/home`, Home | built (FLT-48) | checked at 1440 and 390 px: session cards, cause chips with `×N`, composer, pulse | `sessions_list`, `questions_list`, `executions_list`, `bot_list`, `bot_run`, `project_list`, `session_presets`, `session_start`, `message_send`, `questions_answer`, `person_visit`, `publishing_status` ([home](pages/home.md#data)) |
| Live: hosts, slots, delivery, CI, events | Live | `/live`, Live | built | checked at 1440 and 390 px: 3 hosts with CPU, memory and 24 h strips; cause line on top | `hosts_list`, `executions_runners`, `executions_list`, `task_page`, `delivery_status`, `executions_ci`, `project_list` ([live](pages/live.md#data)) |
| Overview: Needs you, hosts, delivery in flight | Home and Live | `/overview`, redirects to `/home` | retired: Home replaces it (FLT-48) | — | — |
| Session from Home | Home | `/home/<code>`, the session view in the Home frame | built (FLT-49) | checked: `C-FLT-592` working and done, rail keeps Home; 16 of 28 links carry a UUID ([FLT-63](https://youtrack.ufobe.com/issue/FLT-63)) | as one conversation |
| Conversation list with summary | Conversations | `/conversations`, list and summary by project | built: list and latest-finished links use conversation codes | checked: 540 sessions; 36 of 48 links and the opened row carry a UUID ([FLT-63](https://youtrack.ufobe.com/issue/FLT-63)) | `sessions_list`, `project_list`, `nav_counts` |
| New conversation from a preset | Conversations | `/conversations/new`, preset picker in the work area | built | checked: presets listed, not started | `session_presets`, `project_list`, `session_start` |
| One conversation | Conversations | `/conversations/<code>`, session head, transcript, composer, context panel | built: links and legacy redirects use conversation codes ([FLT-63](https://youtrack.ufobe.com/issue/FLT-63)) | broken: every turn repeats `mcp-lifecycle.jsonl` rows; open tool lines show raw UUIDs ([FLT-64](https://youtrack.ufobe.com/issue/FLT-64)) | `session_get`, `session_context`, `thread_entries`, `thread_blocks`, `thread_composer`, `thread_search`, `thread_export`, `work_board_get`, `entity_resolve`, `questions_list`, `message_send`, `questions_answer`, `trigger_list`, `trigger_save`, `trigger_delete`, `session_command_preview`, `session_command`, `session_rename`, `session_archive`, `session_unarchive`, `session_transition`, `session_fork`, `session_handoffs`, `execution_stop`, `account_list`, `profiles_list` |
| Talk to a Library bot | Library | `/conversations/<code>/from/<bot-code>`, full-width session with a labelled return link | Built ([Session frames](pages/session.md#frames)) | Pending live verification | `bot_get`, `session_view`, `thread_entries` |
| Project list and resource analytics | Projects | `/projects`, list and cross-project resources | built | checked: Summary with 4 open questions | `project_list`, `analytics_query`, `list_spend`, `project_resources`, `project_resource_items` |
| One project | Projects | `/projects/<code>`, Sessions facet with the PM card; the other facets on their own paths | built | checked: `FLT` with HAL0 as PM | `project_detail`, `project_context`, `project_readiness`, `project_update`, `project_create`, `project_initial_access_revoke`, `task_page`, `executions_list`, `publishing_status`, `artifact_list`, `catalogue`, `recommendation_set`, `execution_status` |
| Task list | Projects (facet) | `/projects/tasks`, `/projects/<code>/tasks` | built: a facet of Projects (`/projects/<code>/tasks` for one project) | checked: 94 tasks; 52 in `FLT` | `task_page`, `list_membership` |
| One task | Projects (facet) | `/projects/<code>/tasks/<code>`, statement, answers, result | built: code URL | checked: `T-FLT-62` | `task_get`, `task_page`, `task_update`, `questions_answer`, `entity_resolve`, `work_board_get`, `list_spend`, `project_resources` |
| Result list | Projects (facet) | `/projects/results`, `/projects/<code>/results`, last 24 h | built | checked: 17,943 results, nearly all `mcp-lifecycle.jsonl` ([FLT-64](https://youtrack.ufobe.com/issue/FLT-64)) | `artifact_list`, `project_list` |
| One result | Projects (facet) | `/projects/<code>/results/<code>`, file viewer | partly: code URL; no viewer for the content | broken: the name holds a hash and a UUID, the content is raw JSON ([FLT-39](https://youtrack.ufobe.com/issue/FLT-39)) | `artifact_get`, `entity_resolve` |
| Delivery list | Projects (facet) | `/projects/delivery`, `/projects/<code>/delivery`, pull requests by stage | built | checked: 37 pull requests | `publishing_status`, `delivery_history`, `delivery_baseline`, `delivery_regressions` |
| One pull request | Projects (facet) | `/projects/<code>/delivery/<owner~repo~n>`, stage, head, merge actions | built | checked: `#878`; actions not clicked | `publishing_status`, `publishing_mark_ready`, `publishing_request_merge`, `publishing_cancel_merge_request`, `delivery_history` |
| Old delivery route | Projects | `/publishing`, redirects to `/projects/delivery` | built | checked: lands on `/projects/delivery` | — |
| Bot list | Home and Library › Bots | `/library/bots`, bots with state | built | checked: HAL0 listed | `bot_list`, `project_list` |
| One bot | Home and Library › Bots | `/library/bots/<code>`, status, runs, automations, tasks, settings | built: code URL | checked: `B-FLT-1`, 100 runs, causes in plain words (FLT-40) | `bot_get`, `bot_runs`, `bot_tasks`, `bot_run`, `bot_pause`, `bot_stop`, `bot_settings_save`, `bot_memory_save`, `trigger_list`, `trigger_save`, `questions_list`, `questions_answer`, `executions_list`, `analytics_query`, `session_presets` |
| New bot | Library › Bots | `/library/bots/new`, create form | built | checked: form shown, not submitted | `bot_settings_save`, `project_list`, `session_presets` |
| Lab: use cases, runs, decisions waiting | Lab | `/lab`, catalogue and leaderboard | built | checked: 75 use cases, 49 runs wait for a decision | `lab_registry`, `lab_experiments_list`, `lab_leaderboard`, `lab_examples_list`, `lab_ratings_list` |
| New experiment | Lab | `/lab/new`, draft form | built | checked: form shown, not submitted | `lab_experiment_create`, `lab_registry`, `lab_examples_list`, `definition_list`, `project_list`, `project_detail`, `project_context` |
| One experiment | Lab | `/lab/<code>`, record, matrix, trials | built: code URLs and legacy redirects (OR-38) | checked: finished `code-mode-research`, waiting for a decision | `lab_experiment_get`, `lab_experiment_action`, `lab_experiment_decide`, `lab_experiment_note`, `lab_cell_action`, `lab_rating_create`, `lab_promote`, `pipeline_get`, `pipeline_run`, `questions_answer` |
| One use case or suite | Lab | `/lab/use-case:<id>`, `/lab/suite:<key>` | built | checked: `bench:laravel-code-quality` with Run in Lab; the card head says "0 use cases · 0 runs"; `suite:fleet-projects` matrix | `lab_registry`, `lab_leaderboard`, `lab_examples_list` |
| Personal Lab | Lab | `/lab/mine`, drafts and submissions | built | checked: empty for `site-agents`; Lab highlighted | `lab_personal_list`, `lab_personal_save`, `lab_personal_promote`, `lab_personal_withdraw`, `me` |
| Library summary | Library | `/library`, idle page with drift, methods, pipelines, agents, skills; `/library/<root>` opens one root | built | checked: drift banner, store-only count, active agents, pipelines that ran, bots awake; a root path shows the same idle page | `definition_list`, `skills_list`, `system_changes`, `definition_take_repository`, `definition_add_skill`, `catalogue` |
| One agent | Library | `/library/agents/<id>`, definition editor | built | checked: `antigravity-researcher`, differences and folded defaults | `definition_get`, `definition_draft_get`, `definition_draft_put`, `definition_draft_discard`, `definition_save`, `definition_diff`, `definition_history`, `definition_usage`, `agent_effective`, `agent_compatibility` |
| One pipeline | Library | `/library/pipelines/<id>`, identity, differences, steps | built | checked: `worker-agent` | as one agent, plus `pipeline_run_create` |
| One catalogue entry | Library | `/library/methods/<id>`, methods and Lab comparison | built | checked: `catalogue`, methods with recommended status | as one agent, plus `lab_compare_methods`, `lab_registry`, `recommendation_set` |
| Changes and drift | Library | `/library/changes`, repository and host drift | built | checked: 2 repository changes, 30 store-only definitions, release versions and harness pins | `system_changes`, `definition_take_repository`, `definition_export` |
| System summary and service health | System | `/system`, findings and services in the last hour | built | checked: Needs a look shows a provider's raw JSON message; 18 services with errors in the last hour ([FLT-41](https://youtrack.ufobe.com/issue/FLT-41)) | `hosts_list`, `telemetry_summary`, `telemetry_findings`, `connections_list`, `me` |
| One host | System | `/system/hosts/<id>`, state, daemon health, executions, CLIs | built | checked: `pds18-native` | `hosts_list`, `telemetry_summary`, `hosts_remove`, `system_purge` |
| Accounts and limits | System | `/system/accounts`, subscription windows and burn | built | checked | `subscription_limits`, `subscription_limits_refresh` |
| CI runners | System and Live | `/system/runners`, CI jobs and self-hosted runners | built | checked: 393 of 410 links carry a UUID | `executions_runners`, `executions_ci` |
| Connections and keys | System | `/system/connections`, connections with keys and limits | built | checked | `connections_list` |
| One connection | System | `/system/connections/<name>`, keys, access, intake, balancing, limits | built | checked: `tavily` | `connections_key_add`, `connections_key_state`, `connections_set_access`, `connections_set_intake`, `connections_set_key_policy`, `connections_set_limits` |
| Spend | System | `/system/spend`, totals and breakdown by purpose | built | checked | `spend_summary` |
| People and access | System › People | `/system/people`, `/system/people/<id>`, `/system/people/new` | built | not checked: opens for the owner and full access (`me.managesPeople`); a person card has Telegram | `people_list`, `people_update`, `people_access_sync`, `project_list`, `me`, `telegram_people`, `telegram_person_set` |
| Unknown route | — | any other path | built: the server serves the app shell, which shows "This page does not exist" (UR-70) | checked: "This page does not exist." with no rail item | — |
| Phone width | all | every route above at 390 × 844 | built: the bottom bar of five (OR-60) | checked: no route scrolls sideways; More holds Lab, Library, System | — |
| Palette | all | ⌘K over any route | built | not checked in this run | `search` |
| Entity card | all | any `EntityCode` | built | not checked in this run | `entity_card` |
| Navigation counters | all | the rail | built | checked: Conversations and Tasks counters shown | `nav_counts` |
| Saved views, focus, widths | all | the shell | built | not checked in this run | `person_settings_get`, `person_settings_set` |
| Live updates | all | the shell | built | checked: the stream opens on every route | `changes_since` |

## Retired routes

The earlier screens have no route of their own: each is a facet, a root or a saved view of its section, and its earlier address redirects there, keeping the item and the query (`app/src/routes.ts`, UR-69). Inside the app the views still speak the earlier paths, which the coordinator's view links share (`contracts/vocabulary.json` views).

| Earlier route | Redirects to | Screen now |
|---|---|---|
| `/`, `/overview`, `/overview/<id>` | `/home`, `/home/<id>` | Home |
| `/tasks`, `/tasks/<id>` | `/projects/tasks`, `/projects/tasks/<id>` (`/projects/<code>/tasks/<id>` when the query names one project) | Projects › Tasks facet |
| `/results`, `/results/<id>` | `/projects/results`, `/projects/results/<id>` (`/projects/<code>/results/<id>` when the query names one project) | Projects › Results facet |
| `/delivery`, `/delivery/<id>`, `/publishing` | `/projects/delivery`, `/projects/delivery/<id>` (`/projects/<code>/delivery/<id>` when the query names one project) | Projects › Delivery facet |
| `/personal-lab`, `/personal-lab/<id>` | `/lab/mine`, `/lab/mine/<id>` | Lab › Mine |
| `/catalogue`, `/catalogue/<id>` | `/library/methods`, `/library/methods/<id>` | Library › Methods |
| `/agents`, `/agents/<id>`, `/agents/skill:<id>` | `/library/agents`, `/library/agents/<id>`, `/library/skills/<id>` | Library › Agents, Skills |
| `/pipelines`, `/pipelines/<id>` | `/library/pipelines`, `/library/pipelines/<id>` | Library › Pipelines |
| `/bots`, `/bots/<id>`, `/bots/new` | `/library/bots`, `/library/bots/<id>`, `/library/bots/new` | Library › Bots |
| `/changes` | `/library/changes` | Library › Changes |
| `/hosts`, `/hosts/<id>` | `/system`, `/system/hosts/<id>` | System, System › Hosts |
| `/hosts/limits`, `/hosts/limits/<id>` | `/system/accounts`, `/system/accounts/<id>` | System › Accounts & limits |
| `/keys`, `/keys/<id>` | `/system/connections`, `/system/connections/<id>` | System › Connections & keys |
| `/runners` | `/system/runners` | System › Runners |
| `/spend` | `/system/spend` | System › Spend |
| `/humans`, `/humans/<id>`, `/humans/new` | `/system/people`, `/system/people/<id>`, `/system/people/new` | System › People |

## Capabilities

### Cross-cutting

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Long lists that scroll without jumps | all | every list | built | checked: lists render on every route | `task_page`, `sessions_list`, `artifact_list` |
| Filters, grouping, saved views in the URL and per person | all | list headers | built | not checked in this run | `person_settings_get`, `person_settings_set` |
| Live state with observation state | all | rows and details | built | checked: hosts "now", runs live | `changes_since` |
| One state vocabulary | all | every state badge | partly: Done, Completed and Succeeded still all appear (OR-55) | checked | — |
| Measurement basis per number | all | totals and resources | built; *Target* OR-59 moves marks to Details | checked: `≈` and `≥` shown in lists and headers | `analytics_query`, `spend_summary` |
| Drill-down from a total or problem to its cause | all | totals, Needs you | partly: often two or more clicks (UR-63) | not checked: not walked | `executions_list`, `analytics_query` |
| Decisions inline, in the work and in one place | Home | Home cards, task, conversation | built | checked: fixtures, answered in place | `questions_list`, `questions_answer` |
| Result viewers (text, diff, image, video) | Projects | `/projects/results/<id>` | partly: raw JSON and text only seen | broken: raw JSON ([FLT-39](https://youtrack.ufobe.com/issue/FLT-39)) | `artifact_get` |
| Light and dark, desktop and phone | all | the shell | built: bottom bar on the phone (OR-60) | checked at 1440 and 390 px in dark | — |

### Home and Overview

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Tasks across projects by state, priority and progress | Home (pulse), Projects | `/projects/tasks` | built | checked | `task_page` |
| Everything waiting for a person | Home | `/home` Waiting for you | built | checked: fixtures | `questions_list`, `sessions_list` |
| Change priority; pause or continue work | Projects | `/projects/tasks/<id>` | built | not checked: action | `task_update` |
| Problems aggregated by cause with count and newest time | Home, Live | `/home` blocker chips | built: Home chips with `×N`; the cause line on Live | checked | `executions_list`, `questions_list` |
| Sessions with what each does now | Home | `/home` session cards | built | checked: fixtures | `sessions_list` `now` ([home](pages/home.md#data)) |
| Composer that picks who to talk to | Home | `/home` composer | built | checked: fixtures, picker | `session_presets`, `session_start`, `message_send`, `bot_run` |

### Live

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Load and capacity by host and account, placement reasons | Live, System | `/system`, `/system/hosts/<id>`, `/home` | partly: no placement reasons | checked | `hosts_list`, `telemetry_summary` |
| Account and quota state per subscription | System | `/system/accounts` | built | checked | `subscription_limits` |
| Worker slots per host with 24 h of runs | Live | `/live` host bands | built | checked | `hosts_list`, `executions_runners` |
| Wall mode for a TV | Live | `/live?wall`; a viewer sees only Live | built | checked at 1440 and 390 px; the viewer path not checked: the viewer token is the owner's to issue | `hosts_list` and the reads above |

### Projects

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Purpose, context materials, rules | Projects | `/projects/<id>` | built | checked | `project_detail`, `project_context` |
| Connections bound to repositories, boards, CI and services | Projects | `/projects/<id>` settings | built | checked: repositories and environments shown | `project_detail`, `project_update` |
| Selected agents, environments, tools and recommendations | Projects | `/projects/<id>` methods | built | checked | `catalogue`, `recommendation_set` |
| Artifact placement for lab and production | Projects | `/projects/<id>` settings | partly: in inherited defaults only | not checked: folded | `project_update` |
| Retention rules with preview and confirm | Projects | none | not built | not checked: not built | — |
| Acceptance rules | Projects | `/projects/<id>` settings | partly | not checked: folded | `project_update` |
| Repository publishing status and actions | Projects | `/projects/delivery`, `/projects/delivery/<id>` | built | checked: actions not clicked | `publishing_status`, `publishing_mark_ready`, `publishing_request_merge`, `publishing_cancel_merge_request` |
| Readiness checks | Projects | `/projects/<id>` | built | checked: button shown, not run | `project_readiness` |
| Project facets: Sessions · Tasks · Delivery · Results · Rules | Projects | `/projects/<id>`, `/projects/<id>/<facet>` | built: one view for the catalogue and its facets (FLT-52) | checked | — |

### Bots

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Automations by bot with trigger, status, next time, last outcome | Library › Bots | `/library/bots/<id>` Automations | built | checked: tab shown | `trigger_list`, `trigger_save`, `bot_run` |
| Bot name, instructions, schedule under its grants | Library › Bots | `/library/bots/<id>` Settings | built | not checked: action | `trigger_save`, `bot_settings_save` |
| Create, edit, enable, pause, run now | Home, Library › Bots | `/library/bots/<id>`, `/library/bots/new` | built | not checked: actions | `bot_run`, `bot_pause`, `bot_stop`, `trigger_save` |
| Run history with causes and links | Library › Bots | `/library/bots/<id>` Runs | built | checked: causes in plain words (FLT-40) | `bot_runs` |
| Active and asleep bots; wake one | Home | `/home` Asleep row, `/library/bots` | built | checked: fixtures | `bot_list`, `bot_run`, `message_send` |

### Conversations

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Messages, tool activity, results and questions with options | Conversations | `/conversations/<id>` | built: tool lines folded (OR-52), metrics in Details (OR-54) | broken: repeated `mcp-lifecycle.jsonl` rows and raw UUIDs ([FLT-64](https://youtrack.ufobe.com/issue/FLT-64)) | `thread_entries`, `thread_blocks`, `questions_answer` |
| Attach materials; assign work; create tasks for several projects | Conversations | composer | partly | not checked: action | `artifact_upload_begin`, `message_send` |
| Continue with another agent or account: handoff and fork | Conversations | conversation header | built | not checked: action | `session_transition`, `session_fork`, `session_handoffs` |
| Steer or queue a message to a running agent | Conversations | composer | built | not checked: action | `message_send` |
| Start a conversation with a PM or a bot in one move | Conversations, Home | `/conversations/new`, project "Open PM conversation" | built | checked: presets and button shown | `session_presets`, `session_start`, `message_send` |
| Session context panel: plan, timers, automations | Conversations, Home, Library | [All session frames](pages/session.md#frames) use a context column and a sheet on the phone | built (FLT-49) | checked: timer with pause, edit, cancel, automations and tasks on `C-FLT-592`; plan 2 of 2 and swarm 2 of 2 on `C-FLT-528`; timer actions not clicked; Library frame pending live verification | `session_context`, `trigger_list`, `trigger_save`, `trigger_delete`, `session_command_preview`, `session_command` |

### Tasks and results

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Expected outcome, inputs, requirements, dependencies | Projects | `/projects/tasks/<id>` | built | checked | `task_get` |
| State with reason and release condition | Projects | `/projects/tasks/<id>` | built | checked | `task_get` |
| Executions and steps as a tree with time and cost | Projects | `/projects/tasks/<id>` | partly | checked | `task_get`, `executions_list` |
| Live transcript with paging and search | Conversations | `/conversations/<id>` | built | checked | `thread_entries`, `thread_search` |
| Results and their checks | Projects | `/projects/tasks/<id>` | built | checked: report shown | `artifact_list`, `artifact_get` |
| Accept, rework, pause, continue, cancel, retry, change account, hand off | Projects, Conversations | `/projects/tasks/<id>`, conversation | built | not checked: actions | `task_update`, `questions_answer`, `execution_stop`, `session_transition` |
| Share a task or result by email with expiry | Projects | none | not built | not checked: not built | — |
| Find results by project, task, type and time | Projects | `/projects/results` | built | checked: sidecar files fill the list ([FLT-64](https://youtrack.ufobe.com/issue/FLT-64)) | `artifact_list` |
| Open in the right viewer, compare versions, annotate | Projects | `/projects/results/<id>` | partly: no compare or annotate | broken: see one result | `artifact_get` |
| Copy state per location | Projects | `/projects/results` | partly: stored and failed only | checked | `artifact_list` |

### Library

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Agent configurations | Library | `/library/agents/<id>` | built | checked: `antigravity-researcher` | `definition_get`, `agent_effective` |
| Diff between revisions; where a configuration is used | Library | `/library/agents/<id>`, `/library/pipelines/<id>` Diff, Usage | built | checked: pipeline tabs shown | `definition_diff`, `definition_history`, `definition_usage` |
| Harness facts and limitations per version | Library, System | `/system/hosts/<id>` capabilities | partly | checked | `agent_compatibility`, `hosts_list` |
| Purpose, category, tags and mark of each agent | Library | `/library/agents` | built | checked: by harness and category | `definition_list` |
| Active or unused; what each agent is chosen for | Library | `/library/agents` | built | checked: 30-day runs shown | `definition_list`, `definition_usage` |
| Lab variants folded under their agent | Library | `/library/agents` | partly | not checked: not opened | `definition_list` |
| Agents waiting for a repository version; take many at once | Library | `/library/agents` drift banner | built | checked: "Take repo (2)" shown, not clicked | `definition_take_repository` |
| Definitions made in Fleet; save them to the repository | Library | `/library/changes` | built | checked: 30 store-only definitions, Save shown, not clicked | `definition_export` |
| Skills with files and carrying agents | Library | `/library/agents` Skills | built | checked: 7 skills | `skills_list` |
| How far a skill change has reached | Library | `/library/agents` | partly | not checked: not opened | `definition_list` |
| Add a skill to agents | Library | `/library/agents` | built | not checked: action | `definition_add_skill` |
| Catalogue entries with purpose, inputs, results, recommendations | Library | `/library/methods/<id>` | built | checked | `catalogue`, `recommendation_set` |
| Pipelines with steps, where each lives, 30-day runs and price | Library | `/library/pipelines/<id>` | built | checked | `definition_get`, `definition_list` |
| Bot definitions as a Library root | Library › Bots | `/library/bots` | built: a Library root | checked | `bot_list` |

### Lab

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Create an experiment draft with variants, evaluators, task set | Lab | `/lab/new` | built | checked: J2, 9 pickers, not launched | `lab_experiment_create` |
| Trials per variant with scores, tokens, time and cost | Lab | `/lab/<id>` matrix | built | checked: finished experiment | `lab_experiment_get` |
| Comparison of variants with drill-down | Lab | `/lab` leaderboard | built | checked: J1 at 1440 and 390 px | `lab_leaderboard`, `analytics_query` |
| Assessments and recommendations per kind of work | Lab | `/lab/<id>`, ratings | built | not checked: action | `lab_rating_create`, `lab_ratings_list`, `lab_promote` |
| Experiments as questions by series, with decision | Lab | `/lab` | built | checked: 49 wait for a decision | `lab_experiments_list`, `lab_experiment_decide` |
| Confounders between compared variants | Lab | `/lab/<id>` | partly | not checked: no finished experiment opened | `lab_experiment_get` |
| Use case card with examples, history and Run in Lab | Lab | `/lab/use-case:<id>` | built | checked: `bench:laravel-code-quality` | `lab_registry`, `lab_examples_list` |

### System

| Capability | Section | Route and screen | Built | Prod | Read or action |
|---|---|---|---|---|---|
| Hosts: platform, last contact, observation, versions, readiness | System | `/system`, `/system/hosts/<id>` | built | checked | `hosts_list` |
| Environments and account users per host | System | `/system/hosts/<id>` | built | checked | `hosts_list` |
| Stores: capacity, used, free, tunnel, fill per project | System | `/system/hosts/<id>` | partly: free disk only seen | checked | `hosts_list`, `telemetry_summary` |
| Store capacity, service bounds, free-space warning settings | System | none | not built: no coordinator operation sets a host setting | not checked: not built | `setting_changes` (read) |
| Low space: raise capacity, move locations, add retention | System | none | not built | not checked: not built | — |
| Where each change has reached | Library, System | `/library/changes` | built | checked | `system_changes` |
| Connections with accounts, limits, projects, cost per call | System | `/system/connections`, `/system/connections/<id>` | built | checked | `connections_list`, `connections_set_limits` |
| People, roles and project grants | System › People | `/system/people` | built | not checked: owner only | `people_list` |
| Shares: email, object, expiry; revoke | System | none | not built | not checked: not built | — |
| Humans roster, admission, Cloudflare rule, revocation | System › People | `/system/people/<id>`, `/system/people/new` | built | not checked: owner only | `people_update`, `people_access_sync` |
| Access status between Cloudflare and Fleet | System › People | `/system/people` | partly | not checked: owner only | `people_access_sync` |
| Time, cost, tokens, CPU, waits by any dimension | System, Projects | `/projects` resources | built | checked | `analytics_query` |
| Spend by purpose and what it bought | System | `/system/spend` | built | checked | `spend_summary` |
| Drill-down from a total to runs and transcripts | System, Projects | `/projects`, `/system/spend` | partly | not checked: not walked | `analytics_query`, `thread_entries` |
| Discuss findings with an agent; start an experiment from selected work | Conversations, Lab | none | not built | not checked: not built | — |
| Service health: errors and latency per operation | System | `/system` summary | built | checked: `definition_list` 31 of 224, `executions_runners` 16 of 235, `lab_leaderboard` 13 of 70 failed in the last hour ([FLT-41](https://youtrack.ufobe.com/issue/FLT-41)) | `telemetry_findings`, `telemetry_summary` |
