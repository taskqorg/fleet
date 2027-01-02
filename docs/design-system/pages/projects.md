# Projects

## Target

**Status.** Target, rail section Projects ([information architecture](../../designs/fleet-ia-and-journeys.md#1-closed-information-architecture)). Tasks, Results and Delivery lose their own rail items and become facets of a project ([route consolidation map](../../designs/fleet-ia-and-journeys.md#route-consolidation-map)). The sections after **Current build** describe the page as it runs today.

**Purpose.** What are our products, who works on each, what they produce and by which rules ([principles](../owner-rules.md#principles-card) 2: work is reached through who does it).

**Routes** (section, kind and human code, [OR-57](../owner-rules.md), UR-69):

| Route | Opens |
|---|---|
| `/projects` | Idle: cross-project summary |
| `/projects/FLT` | Project FLT, facet Overview (an earlier `?facet=sessions` opens Overview) |
| `/projects/FLT/tasks`, `/projects/FLT/tasks/T-FLT-42` | Tasks facet; one task |
| `/projects/FLT/delivery`, `/projects/FLT/delivery/1234` | Delivery facet; one pull request |
| `/projects/FLT/results`, `/projects/FLT/results/<id>` | Results facet; one result |
| `/projects/DAM/pipelines`, `/projects/DAM/pipelines/<pipeline id>?tab=<tab>` | Pipelines facet; one pipeline's page on a tab (Overview without `tab`) |
| `/projects/FLT/setup`, `/projects/FLT/setup?grant=<id>` | Setup facet; one access grant open |
| `/projects/FLT/rules`, `/projects/FLT/access` (and `?facet=rules`, `?facet=access`) | Setup, which replaced Rules & methods and Access; `grant=` is kept |
| `/projects/FLT/my-access` | My access facet |
| `/projects/FLT/schedule` | Schedule facet: the project's entries of the [Schedule](schedule.md), without the project choice |
| `/projects/FLT/history` | History facet |
| `/tasks/<uuid>`, `/results/<uuid>`, `/delivery/<id>`, `/publishing` | Redirect to the facet route of the item's project |
| `/tasks`, `/results`, `/delivery` with no item | Redirect to `/projects` with the facet's cross-project view (see **Across projects**) |

### Layout

Three columns ([OR-24](../owner-rules.md)). Shell header: title, New project (`plus`), focus chip, search.

* **Control column** (`ListPagePanel`): list header with count, search icon and saved views; one row per project: the [project tile](../controls/project-tile.md) (its code in its identity colour, [OR-72](../controls/project-tile.md#rules-kept-here)), the bold name and under it the muted `description · domain`, and on the right the [fact counts](../controls/fact-count.md) needs setup, open questions, sessions working and tasks in flight as glyphs ([OR-73](../controls/fact-count.md#rules-kept-here), zeros hidden). Pinned projects first ([OR-12](../owner-rules.md)).
* **Work area, idle:** the cross-project summary: projects whose PM waits for the person, as question cards ([OR-53](../owner-rules.md)); then per project working, queued, done today and blocked as one counter line; then delivery in flight ([UR-52](../principles.md)).
* **Work area, a project open:**
  1. Project head: the 40 px project tile, name, then muted `description · domain` (settings `description`, `domain`; nothing when both are empty), readiness, and "Talk to PM" (opens the PM session, [OR-51](../owner-rules.md)).
  2. Facet tab bar ([OR-46](../owner-rules.md), [OR-49](../owner-rules.md)): **Overview · Setup · My access · Tasks · Pipelines · Results · Delivery · Schedule · History**. A tab never rebuilds the control column ([OR-47](../owner-rules.md)).
  3. The facet:
     * **Overview** (default, [owner decision](#owner-decision-target), board Approved P-A1): each block is the head of a facet, its title and count open the facet ([OR-30](../owner-rules.md)), and an empty block is left out ([OR-29](../owner-rules.md)). Waiting for you: open questions as question cards and each Lab decision as a card whose choices (variant, score, succeeded of trials, median time, cost, failures) open the experiment in [Lab](laboratory.md), where it is adopted. In work: the tasks in flight, each with its state icon, title, code, the state word with its agent (a held task: who held it, `held · <holder>`; the agent when the holder is unknown), and the age. Pipelines: one row per job, with the method in use or "not chosen · N candidates". Latest results. Conversations: state icon, title, state word and age (the title opens Conversations filtered to the project). Delivery: pull requests in flight, else the merged count as a fact count (`check-check`) and the last merge day after it; no block when nothing was ever merged.
     * **Pipelines** (board Approved P-A11): one group per job: its name, use case, Compare (the Lab comparison) and Run in Lab; "Not chosen yet: <goal> waits for your decision" while no method is in use and a decision is open; then one row per pipeline: state icon, id, in use or its catalogue status, the best score, succeeded of trials, median time, failures and the latest run's age. A row opens the pipeline page: back to Pipelines, the id with "in use for <project>" or "candidate", Run in Lab and Run (it scrolls to Run on files), the description and In · Out, then who used it over the last 30 days outside Lab (approved 2026-11-26, board drafts/project-apps PA3, PA4: one line per app, "Used by <app> · N runs · N failed · $X", then "Agents and people" with the same facts, "30 d" last; two lines on a phone; left out when nobody ran it), then the tabs Overview (Run on files, below; How it works as a [pipeline outline](../controls/pipeline-outline.md), the ranking on the project's sample as a table with this pipeline marked, the latest three experiments), Experiments, Definition (the outline and a link to the definition in [Library](library.md)) and History (the project's Lab history).
     * **Run on files** (approved 2026-11-26, board drafts/pipeline-run-files, 1440, 390 and the agent path): on a pipeline page whose method can run, a [file picker](../controls/file-picker.md) ("Drop the files to read, or Pick files"): each file uploads into the project's store as it is added (`artifact_upload_begin`), with its progress on its chip; a quiet line says how many files and that they stay in the project; **Start run** calls `pipeline_run` with the files as `inputs` and `wait: false`. The run started here follows under it, read live with `pipeline_get`: "This run · <state> in <time>" with its start age, its steps as a [step list](../controls/step-list.md), then **Result**: the summary its `output.json` carries (the result's title, as in [Results](results.md)), the records it lists (one per file) as a table that stacks at narrow widths ([OR-66](../owner-rules.md)), and Open output.json. An agent runs the same pipeline with `files_get`, `artifact_save` and `pipeline_run` with `inputs` ([project access](../../designs/fleet-project-access.md)).
     * **Tasks:** the task list with saved views (Running is every non-terminal state), rows as [Tasks](tasks.md) specifies; an opened task replaces the list inside the facet with the task detail ([OR-39](../owner-rules.md)) and a link to the session that does it; Close returns to the list ([OR-15](../owner-rules.md)).
     * **Delivery:** the stage list and pace of [Delivery](delivery.md), filtered to the project.
     * **Results:** the result list and viewer of [Results](results.md), filtered to the project.
     * **Setup** opens with project membership and resource grants, followed by readiness, including repository, environment and task intake. The owner opens the membership editor to assign or remove person groups. Result retention shows the project's saved rules and the independent policy confirmation for each rule. A saved rule can await confirmation. Missing or stale policy observations remain explicit. Configuration source opens in the work area and names its project, revision and repository. Access lists the project's grants and observed probes. Resources shows current project-scoped usage and labels stale or unavailable usage. About, Apps, Open questions and the remaining settings follow. Visible results, after Code, shows who accepts a visible result (another agent or a person), the conditions the agent reads, and one sentence that says when a person decides anyway; its pencil opens the project editor, which edits both ([visual acceptance](../../contracts/task-lifecycle.md)). Project settings identify project-owned values and inherited defaults ([OR-45](../owner-rules.md)). The editor checks the revision and verifies the save before returning to the same opener and scroll position.
     * **History** (board Approved P-A4): the project's [history](history.md), newest first, with the kind chips All, Runs, External agents, Tasks, Questions, Lab, Settings, Access, Delivery, Releases, Problems and Conversations, and the Hide Problems toggle; older entries load on scroll.
     * **Code** shows the saved change mode. For projects that use pull or merge requests, its repository editor opens with Auto-merge and shows the request type and merge method above the repository fields. The switch edits only `integration.autoMerge` in the draft. Save project uses the existing revision-checked project update and readback. The same project edit permissions apply.
     * **Access** inside Setup shows each [resource grant](../../designs/fleet-project-access.md#grant-audiences) with state, read or write level, and audience. A narrow row places state beside the resource and access and audience on the next line. The expanded row shows direct people, assigned groups and their effective sources. The owner can edit the audience inline. The scope disclosure retains the detailed grant scope, reason, recipe, probe, credential fingerprint, approval, Check and Revoke. A deep link focuses the row and scrolls only as far as needed to reveal it.
     * **My access** shows the caller’s own project membership, resource grants and connector access with their direct, group or project sources.
     * **Apps** inside Setup, after Access (approved 2026-11-26, board drafts/project-apps PA1, PA4; [project apps](../../designs/fleet-project-apps.md#screens)): one row per app: its name, state, "<pipelines> · N runs · $X · 30 d · limits in words", and its last use last. A row opens its detail under it: Pipelines, Callbacks to, Limits, Key (created, taken, last use), Approved (by whom, the day its first key was minted, the reason) or Asked while the card waits, with **Rotate key** (`project_app_rotate`) and **Revoke** (`project_app_revoke`; Withdraw for an asked app) for the owner and full-access people, each confirming inline. Under the list one quiet line says how an app is asked for ("An agent or a person asks for an app with project_app_ask; you approve it in Needs you."); "No apps yet." when there is none. The approval is the Needs-you question card the server writes, its fields on their own lines. On a phone each app is two lines, as Access.

### Across projects

Tasks, results and delivery of all projects in focus are one facet away: on `/projects` with nothing open, the same facet tab bar shows **Summary · Tasks · Delivery · Results** over every project in the focus ([OR-34](../owner-rules.md)). Spotlight finds a task, result or pull request by code and opens it in its project ([OR-32](../owner-rules.md)).

### Data

One read for the catalogue and the Summary: `projects_view` (a view operation, [data layer](../../designs/fleet-data-layer.md)) with the focus. The server counts each project's open questions, sessions working (preparing or running) and tasks in flight (the Tasks Running view's states); the catalogue gets every project's counts, the Summary the focus's, its first three open questions with their total, and the pull requests in flight. An opened project reads `project_view {projectId}` once for its Overview, its Pipelines facet and the head's Talk to PM; a pipeline page reads `project_pipeline_view {projectId, pipelineId}` (description, In · Out, outline, whether it is in use, the ranking on the project's sample, its experiments, and `use`: its callers over 30 days outside Lab); History reads `history_view {projectIds}`. The project list is the shell's `project_list`; the facets keep their list reads (Tasks: `task_page` and `list_membership` with row spend). The change stream rereads `projects_view` on session, execution, task, question and delivery changes, at most once in 5 s. An open project refreshes `project_view` on relevant change-feed events with the same five-second quiet window. Changes during an active read queue one follow-up. Hidden tabs defer those refreshes until visible.

### States

* **Not ready:** the project head shows the state and the first missing item of [project readiness](../../contracts/execution-and-dispatch.md#project-readiness) in the attention tone, pointing at Setup, which names each next step; the project still opens.
* **Phone (390 px):** project list; an opened project shows its facets as a scrollable tab bar inside the work area; a task opens full screen.

### Owner decision (target)

A project opens on Overview (owner, 2026-11-26, board Approved P-A1; it replaces Sessions, decided 2026-11-25). A pipeline's steps read as plain numbered text, not a step diagram, the same at every width (owner, 2026-11-26).

### Review of the current build

Checked against the [product map](../product-map.md) rows for Projects, Tasks, Results and Delivery.
* **Keep:** New project and the project editor (context, repository, environments, roles, initial access, readiness with Talk to PM) with one Save and the revision check, opened from Setup; settings from defaults ([OR-45](../owner-rules.md)); methods with Lab evidence; the Tasks, Delivery and Results lists and details with their filter bars, saved views, grouping, sorting, pins, selection and row menus, as [Tasks](tasks.md), [Delivery](delivery.md) and [Results](results.md) specify.
* **Change:** the four tabs Work & Rules, Methods, Delivery, Results become the five facets; Tasks, Results and Delivery lose their rail items.
* **Drop:** the resource analytics block on `/projects` and on a project (area chart, dimension picker, breakdown): cost is the question only on System › Spend ([OR-54](../owner-rules.md)), which filters by project; the project head keeps one Resources line in Details. The `override` badge and `default → value` pairs (replaced by the diff row, [OR-45](../owner-rules.md), [OR-7](../owner-rules.md)). The links out to `/catalogue`, `/lab` and `/tasks?project=` (the facets and the method links replace them).

### Open (target)

* A pull request route keeps its `owner~repo~number` id: pull requests have no D17 code.

### Blocks

* [Navigation rail](../controls/nav-rail.md) and [shell header](../patterns/app-shell.md).
* [Filter bar](../controls/filter-bar.md#board), [catalogue row and list group](../controls/data-list.md#board), [detail head](../patterns/list-detail.md#board), [tab bar](../controls/tab-bar.md) for the facets (words only, no icons).
* [Question card](../controls/decision-block.md#card), [state dot and word](../controls/state-badge.md#dot-and-word).
* [Live row](../controls/live-row.md) for tasks, conversations, pull requests and history; [pipeline outline](../controls/pipeline-outline.md) on a pipeline page; [diff row](../patterns/definition-editor.md#diff-row) for Setup.

### Design board

Canvas [screens/projects.bl](../board/screens/projects.bl): idle, a task open in Tasks, phone; approved 2026-11-26: Approved P-A1..P-A11 (Overview, Setup, one result, Pipelines, a pipeline page, History); approved 2026-11-27: P-B (the list with project tiles and fact glyphs, the Summary, phone 390, the identity palette, the Colour picker, the project reference; bots and pinned projects marked Target).

## Current build

**App routes:** the Target routes above, served by one view (`app/src/views/projects.tsx`) for the four internal screens `projects`, `tasks`, `results` and `delivery` (`app/src/routes.ts` maps `/projects/FLT/tasks/T-FLT-42` to the Tasks view filtered to the project, `/tasks/T-FLT-42?project=<id>`). Check: a live check on the deployed site.

* **Control column:** one row per project, every project including those with no work: the tile (settings `color`, `pattern`), the bold name and `description · domain`, then the fact counts (needs setup unless [project readiness](../../contracts/execution-and-dispatch.md#project-readiness) is ready, with its state and first missing item as the tooltip; open questions, sessions working, tasks in flight); a project with nothing shows no facts. Search by name, id or code. Ignored projects are left out (OR-34). New project is the shell action.
* **Idle:** the tab bar Summary · Tasks · Delivery · Results over the projects in focus. Summary: open questions as question cards, each project's tile, name and its sessions working and tasks in flight as fact counts, delivery in flight.
* **A project open:** detail head (close, the project tile, name with its muted `description · domain` from `project_list`, questions and sessions working from `projects_view` as fact counts, readiness reason; Talk to PM opens the project's PM conversation from `project_view`, else `/conversations/new?in=<project>&role=pm`), then the facets:
  * **Overview, Pipelines, a pipeline page, History:** as the Target describes (`app/src/views/project-overview.tsx`); a Lab decision's choices link to the experiment and write nothing here.
  * **Tasks, Results, Delivery:** the list views of [Tasks](tasks.md), [Results](results.md) and [Delivery](delivery.md), scoped to the project; an opened item replaces the list. A task opens by its code, a result by its code; an earlier link by id, or one outside its project, is replaced by the facet route of the item's project.
  * **Setup:** `project_context {projectId}` supplies the saved settings, source, readiness and retention confirmations. Access reads `access_grants {projectId}`, Apps reads `project_apps {projectId}`, and task intake and open questions use `project_view`. The [Setup scene](../../../packages/ui/book/scenes/pages/projects/wave-3-setup) illustrates the layout and state distinction.

### Service releases

Setup shows declared service releases after Access grants, before general Readiness. Use the coordinator's scoped status from `project_context`. Show missing or unverified endpoints without a release action. For a verified service show the environment, installed release, health and observation time, with secondary release details disclosed on demand. The inline PM request keeps the service, candidate and rollback visible and returns to its originating control. A failed rollback leads with recovery guidance, groups unavailable facts as Unknown, and links to History. Follow the [system service release contract](../../designs/fleet-project-access.md#onboard-a-verified-system-service-release).

## Independent configuration and confirmed resources

When advertised by the server, `project_detail` loads the editor independently of `project_resources` by default, including a fresh ordinary project URL. Explicit per-tab opt-out retains the legacy path. Summary preparation, failure and refresh never block editing, saving or configuration readback. Summary updates never replace dirty fields. A changed definition while dirty shows an explicit conflict; optimistic revision checking remains authoritative. Save readback verifies revision and content hash through configuration only.

Prepared figures retain their basis, measured zero and unknown coverage. Published version, validation time, processing progress and underlying observation age are separate; publication time is not observation time. Unchanged figures may still have pending or failed processing. Figures retain their last confirmed value during refresh failure with a visible status in reserved space. Breakdowns use continuous virtual windows with count, search and start/end jumps; no per-page scroller. See [data list](../controls/data-list.md).

Capability-off or unavailable old servers retain the established composite path. Client activation and rollback are specified in [prepared project resources](../../designs/fleet-analytics.md#prepared-project-resources). Rendered-value qualification remains separate from delivery.

Authored configuration edits survive a focus/access generation fence under the original identity and editor target. Restore existing-project edits only after a fresh authorized configuration read, retaining their optimistic base revision/content hash and showing conflict when the source changed. New-project input has a separate actor-scoped creation target. Neither reopening nor an uncertain prior save automatically resends content.

Project draft fields use controlled `TextField` values; typing changes only the authored local bundle. The header Save project action remains the single complete configuration write, so intermediate field input also survives authorized restoration.

An unverified save retains its original operation body and request identity separately from newer edits. After revalidation, Retry original save is explicit and sends only that frozen body. Verified readback advances the base; it clears the submitted draft only when no newer input exists.

If a newer saved revision supersedes an acknowledged save, the editor keeps the receipt and offers an explicit rebase. Fleet reapplies fields and context file text changed after that submission to the freshly read project. A conflict without an acknowledgement uses the original edit base. When both versions change an ordered list and its rows cannot be matched in order, the editor shows the saved list and asks which list to keep. The operator reviews the resulting draft before saving again.

Creation fields become editable only after the validated actor scope and any authored draft have been restored. A late initialization cannot overwrite input typed into an already usable form; an authored project ID is never used as an authorization lookup.

The [acceptance scene](../../../packages/ui/book/scenes/pages/projects/acceptance/scene.json) shows the project overview question card and the task detail decision.

Who works lists the project's own role assignments first, each against the system default it replaces, then folds the inherited defaults. Its pencil opens the roles editor alone (Save roles): per role, Use default, Set profile or Block role. The mode is explicit state set only by that choice; clearing the profile or typing `none` keeps the field, and Save waits for a profile. Block role says that Fleet refuses new tasks that require the role. The [role defaults scene](../../../packages/ui/book/scenes/pages/projects/role-defaults/scene.json) shows the summary, the editor and a blocked role (owner selection Q-FLT-1842).
