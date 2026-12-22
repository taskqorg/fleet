# Fleet design system

This folder is the single knowledge base for Fleet's interface design. It plays the same role for design that `fleet.md` and `docs/designs/` play for architecture. Every design change starts here, and every page is built from what is recorded here.

## Start here

1. [owner-rules.md](owner-rules.md): the owner's rules. Read its [principles card](owner-rules.md#principles-card) first in every design or UI session.
2. `packages/ui`: the shared parts (tokens, icons, formatter, virtual list, controls). Use them; do not write local variants.
3. [book/index.html](book/index.html): the live demo of `packages/ui`. [pages/mockups.html](pages/mockups.html): page mockups built from it. Both are built by `pnpm run book` and not committed (parallel UI changes never conflict on them); CI uploads them in the `design-report` artifact; `pnpm run check:design` prints the warning report; its checks are listed in `packages/ui/scripts/check-design.mjs`. CI posts the report summary on every pull request.

## Design first

Use Fleet's [minor UI fast-track](#minor-ui-fast-track) for qualifying local fixes. The full design workflow follows below.

A visual task follows one path (owner decision of 2026-12-09): the designer posts its draft pictures as a decision card, the Fleet owner chooses one, and Fleet admits the writer. Sealed offers are retired. No new task waits for one. The sealed offers already stored stay readable, and a sealed offer still open is answered as before. The protected renderer runs again since 2026-12-22 ([host capture](../../deploy/design-verifier/README.md)); that does not bring the sealed path back. [OR-62 and OR-69](owner-rules.md#rules) keep the design stage, the owner's choice before any writer and the live comparison.

1. **Walk.** Run `node scripts/ui-context.ts <page>`. Use the managed browser to walk the live page and its neighbours in both widths and themes. Record the release, routes, observed data, and each code, data or missing-field difference. Label a synthetic baseline as recreated and cite the live observations.
2. **Design.** Build one to three comparable options in task-private scratch from the exported controls, tokens and patterns. Use the same shell and synthetic fixture states across options. Include the states, entry paths and neighbours affected by the change. Keep production changes outside the design execution.
3. **Capture and critique.** For standalone scenes, run `pnpm run preview:scene -- <scene-key> --out <private-dir>` and follow the managed [capture instructions](../../packages/ui/book/README.md#capture). Inspect each original PNG. Record hierarchy, alignment, spacing, state visibility, truncation and touch or keyboard access by frame. Fix findings and recapture. Run `pnpm run check:design`. Retain original images, recipe and critique with the task.
4. **Decide.** Post the draft pictures as one decision card: `question_ask` with `choice.options`, `choice.optionDetails` and `choice.unsealedArtifacts`, which names each option's stored draft artifacts. Do not end a design run without that card. Only an explicit choice of one option, made with Fleet owner authority (the owner or a holder of a full-access grant), permits production implementation. A request for changes returns the task to the designer for a new card. Link the decision in the PR. The [owner selection](#unsealed-owner-selection) records the choice.
5. **Implement and verify.** Transfer the selected scene to its canonical path and update its spec. Compare normal app entry points with the approved references at both sizes and themes. Send new visible differences through design. Verify the actual PR and queue trees, then repeat the live walk after deployment and attach the comparisons.

Scene discovery uses `packages/ui/book/scenes/<area>/<surface>/<scenario>/scene.json`. The owning specification links the scene or its directory. Each scene owns its fixture, composition and states. Catalogs, draft options and PNGs stay in run-private output or Fleet retained storage. Shared controls, styles and tokens still require coordinated ownership when multiple scenes use them.

The designer takes the pictures in its own run with the managed browser: the [book capture](../../packages/ui/book/README.md#capture) for a standalone scene, or the application shell on the normal route with synthetic fixtures. Label a demo shell as one in its option. The card says the pictures were taken by the designer. Fleet checks only that each is a stored artifact of the task; it renders no second copy and compares no pixels before the owner chooses.

### Task stages

At intake, the ops API and MCP require `completionRequirements.visualImpact` for new Fleet tasks (`visual`, `unknown`, `minor-ui` or `nonvisual`). The creator supplies the classification with the scope. Omission returns a validation error before a task is created. Existing callers add the field to their next create and use `unknown` for scope that still needs design triage. A legacy Fleet task without a declaration needs `task_update.visualImpact` before its first writer. Writers that already started on legacy tasks retain their history and continuation rules. Fleet’s internal definition publishing declares `nonvisual`. Held YouTrack intake and retries of older tasks without an impact declaration require classification before a writer can start.

Before the first production writer, `task_update.visualImpact` can declare or promote impact. On a legacy task it converts an empty requirements array to an object and retains a nonempty array under `completionRequirements.legacyRequirements`. Earlier array entries stay available for policy correction before acceptance. A `visual` task can also move to `minor-ui` or `nonvisual` until an owner design selection has been recorded. Fleet withdraws its open design cards, records the previous and new impact and the actor in task history, and lets the first implementation writer start under the new classification once pending work has settled and the usual queue prerequisites are met. An `unknown` task cannot move directly to a lighter workflow, and a `minor-ui` task cannot move to `nonvisual`. The Fleet owner can also promote an unpublished task to the full workflow after an earlier writer when all linked work has conclusively stopped and no publishing mutation is retained. Promotion preserves the earlier history and requires a fresh implementation conversation under the new selection.

A writer who finds visual scope after admission routes it to the managing PM. The PM narrows the existing task to its independent scope and creates a linked task with `visualImpact: "visual"`. If the existing task requires that work before completion, the PM makes the visual task a prerequisite through `task_create.blocksTaskId`. The visual task follows ordinary design admission. A scope that cannot be split can use the [typed owner promotion](../system-operations.md#owner-actions).

Fleet starts the designer for eligible full-design tasks and starts the implementation worker after the current owner selection. An attached idle designer retains its reservation for the attach-then-send flow. Rework sends the owner's answer and optional note through the reply wake to the proposing conversation. An existing unplaced writer can wait for the selection while the designer runs; its wait text names who acts: `Waiting for design pictures from the designer`, then `Waiting for the owner to choose a design` once a card is open. When the designer's last run succeeded and the task has no card and no selection, Fleet asks that conversation once to post its draft pictures. If the latest design card was answered with Request changes, Fleet skips the automatic pictures request regardless of which wake runs first. A paused task can receive the automatic pictures request on resume if it is still eligible. If no card arrives within 30 minutes, the task lifecycle audit opens one owner-visible problem `problem:design:<task>:no-pictures`. The 30 minutes count from the latest of the designer run's end, the task's last state change (a resume included, so paused time does not count), a card withdrawal and a request turn that has not started. The problem blocks and cancels nothing. It closes when the card arrives, a selection exists or the task closes; a new designer run that ends without a card leaves it open. A withdrawn card starts a fresh designer instead. Held tasks, dependencies, open blocking questions and project-managed starts keep their normal queue rules.

`task_get.visualStage` reports the current stage of declared visual work. It is independent of the task's queue, wait and acceptance state.

- `design`: prepare preview evidence. Rework or a withdrawn offer returns the task here.
- `design_review`: the designer's decision card awaits the Fleet owner's choice.
- `implement`: the owner has chosen a design and the admitted writer implements it. A minor UI fix starts here.
- `deliver`: successful implementation has the required evidence and proceeds through normal delivery and task acceptance.

A full-design result must come from an execution admitted under the current selection. Once a managed PR is published, acceptance waits for its current head to reach the required delivery stage and selects the execution that published it. A subsequent live-check turn supplies its own verification and leaves the publishing execution as the result. Designer output is eligible for design review only. The delivery-gap policy also requires the exact publisher and its evidence.

#### Owner answers and rework

1. Fleet gives owner input priority. A conversation with an undelivered owner answer or queued owner message cannot admit a Fleet-generated turn.
2. The asking agent receives the stored answer and any note verbatim, in the order the owner sent them. Web and Telegram use the same delivery path. An empty rework field sends immediately.
3. Each Fleet-generated turn names the event that started it and follows the owner's latest answer. A newer question from the asking conversation does not hold back an older reply.
4. The answered card, conversation marker and Previous answers show the stored option, quoted note or “no note”, and delivery time and recipient or the reason delivery is waiting. A waiting conversation run shows the reason on its run line.
5. A new design card after Request changes shows new pictures or explains why the pictures were kept. Fleet flags identical pictures as “Same pictures as Q-… (changes requested)” and asks the agent for one line of explanation while keeping the card available.

### Minor UI fast-track

Use `minor-ui` for local fixes to focus, spacing, copy or labels that leave the existing interaction, meaning, navigation and shared design contract intact. Review confirms that scope. Uncertain impact follows the full workflow. The fast-track skips design and design review.

Before marking a PR ready, requesting merge or offering the task result, Fleet requires the implementation execution's stored original artifacts `ui-before-<head>.png`, `ui-after-<head>.png` and `ui-regression-<head>.md`, using the full candidate commit SHA in each name. A revised head needs its own evidence.

The screenshots show the affected state on the same route, using the same fixture, viewport and theme on base and candidate. Capture each affected state and retain any additional pairs with the task. The report records the revisions, screenshot references, the checks run and their passing results on the candidate; a new test only under [the test rule](../../fleet.md#tests). The reviewer checks these claims against the candidate and evidence. Normal code review, CI, delivery and live-check rules still apply.

### Unsealed owner selection

Owner decisions of 2026-11-30 ([decisions](decisions.md)) and 2026-12-09. The choice of the designer's pictures, made with Fleet owner authority, is the one design selection of a visual task. Operations and stored data keep the name `unsealed` from the time a sealed path existed beside it:

* **Fleet owner authority.** The Fleet owner or a holder of a full-access grant (`{kind: "*"}`, such as `site-agents`) chooses a design. Where these documents say that the owner chooses, they mean this authority. The card goes to the owner; the addressee is routing, not permission. The choice is a direct `design_unsealed_select` call, or an answer to the decision card in the web app, in Telegram or through the shared answer operation, which records the selected option's artifacts under the identity of the person who answers or for whom the run or outside agent answers.
* **Refused.** A person or machine identity without that grant gets 403 when it selects a draft on either path. Requesting changes on the card needs only write access to the project. `design_unsealed_select` is not available to any agent run, bot run or outside agent. On the card, an agent run or outside agent has the authority of the person it acts for; the run that asked cannot answer its own card, and no run of the same task can select a draft. A typed Telegram reply to the card requests changes and never selects a draft. The protected verifier is stricter: it counts only a selection that the Fleet owner made ([design approval](../designs/fleet-delivery-pipeline.md#design-approval)).
* **Explicit and recorded.** The call names the task, at least one stored artifact of that task that the chooser looked at, and an optional note. Fleet keeps it as an answered owner decision on the task and an audit record, with each artifact's content hash. A changed, deleted or foreign artifact stops the admission.
* **Labelled by how the pictures were taken.** The decision card reads `Pictures taken by the designer`, and the recorded decision and the writer's turn text say the designer took the pictures in its own run. The writer receives the named artifacts under the `design-review` input directory. The pull request names the selection the owner's selection of the designer's pictures, with its decision code. Stored data and operation replies keep `unsealed: true`.
* **The newest choice wins.** A new selection replaces an earlier one, including an answered sealed offer stored before 2026-12-09. One implementation writer holds the admission, and a running writer must stop before the owner replaces the selection. A sealed offer answered after the record still takes precedence while the retired `design_offer` operation exists. Agents read the selection with `design_unsealed_get`.
* **Read while waiting.** For a visible task with no selection, `design_unsealed_get` succeeds with `state: "absent"` and the task ID. Read again only when there is evidence that selection state may have changed. A missing or hidden task still returns the same opaque 404. An absent selection gives no writer admission.

The protected `design-approval` verifier attests sealed decisions only. It has no evidence for an owner selection of the designer's pictures, so its check never succeeds for a pull request it classifies as visual ([design approval](../designs/fleet-delivery-pipeline.md#design-approval)).

## Counts are views

Owner decision 2026-12-15: one server-side definition per list view; a counter is a count of the same query. Experiment on Tasks only (T-FLT-1107); Home, Live, the entity card, Conversations counters and the other lists follow as proposed tasks after the verdict.

* **Term.** A counter is the per-state count of the rows `task_page` returns for the same filter: view or states, search (a `state:` term included), projects, triage and the person's pins. A sum alone is never the check.
* **Every number counts a named server view and opens it.** The view is a Tasks system view of [vocabulary.json](../../contracts/vocabulary.json) (`systemViews`) or a saved view. A chip of one state is a drill-down link: it sets the filter to that state and opens its rows. A control of several states (a preset such as Running or Needs me) carries no number of its own and opens its view; Σ shows the sum of the shown chips and is no control. The rail counter is not a link of its own: its section opens as the person left it ([navigation rail](controls/nav-rail.md)), and the counted view is one preset away. Equality holds by construction, not by two queries kept alike.
* **One definition per Tasks view.** The state set of a view lives once, in `vocabulary.json`; the coordinator resolves a view name through one lookup (`navSystemView`) for `task_page` (`filter.view`, which the app sends for an unchanged preset; its counts follow), `nav_counts` (saved-view triage included), the project rows' tasks-in-flight counter (`projects_view`) and the MCP `tasks_list` (`view`, `states`). The app names the view whenever the state set equals a preset's, so one list key sends one request. A new reader calls the lookup; it never copies a state set.
* **The strip counts the rows on screen.** `task_page` counts every state inside the filter it applies (view or states, a `state:` search term, projects, triage), so a state outside the filter counts 0 and the counts add up to the rows, groups included. The Tasks strip and Σ cover the states of the shown filter, held included. Counts and rows always belong to the same view while a new one loads; without data the strip shows nothing, never a measured zero.
* **Label.** The conversations fact says Conversations (text only; what it counts is unchanged).
* **Pins.** The person's pinned tasks (`rowPins.tasks`) join the view inside its project scope (projects, focus, ignored projects) whatever its states, search and triage: `task_page` with `filter.pins` returns them among its rows and counts each under its own state, and the app reads the Pinned group (OR-12) with the same scope. So `nav_counts` and the project counters count them too, and a chip of a state outside the filter shows while a pinned row holds it. The MCP `tasks_list` sends no pins: an agent reads the view alone.
* **Scope.** With a focus, the in-focus number is the view's rows inside the focus; the project catalogue counts every project by design.
* **Test.** `TestCountersCountTheirView` (`go/coordinator/counter_views_test.go`) compares each Tasks counter per state and per project with the rows of the view it opens, on a fixture with every state, two projects, a focus and pins outside every view. `TestHubTasksListViewAndStates` checks that `tasks_list` refuses what `task_page` refuses (an unknown view, a view with a state).

## Design board

[Legacy canvases](board/) and their [frame index](board/index.json) preserve the Brilliant design history. Existing links still identify their original frames. The board freezes at cutover. New approval references then point to the immutable Fleet packet and corresponding scene sources.

### Board layout

The archived geometry checks and frame conventions remain in the [prior board layout rules](https://github.com/taskqorg/fleet/blob/912acb1992aa93324943e866a9f5a37216efa49d/docs/design-system/README.md#board-layout). They describe the Brilliant canvases and their existing lint script.

## Files

| File | Holds | Changes when |
|---|---|---|
| [inventory.md](inventory.md) | What the interface must let people see, configure, choose and decide. Grouped by workspace, with the data each item comes from. | The architecture adds, removes or changes something a person sees or controls. |
| [owner-rules.md](owner-rules.md) | The owner's principles card, the owner rules that need judgment, and where every other owner rule lives now (a control or pattern spec, or a check), by id. | The owner changes a rule. |
| [formats.md](formats.md) | One look per kind of value, the copy format, and what each screen answers. | A value kind or a screen's purpose is added or changed. |
| [principles.md](principles.md) | Usability rules that need judgment, each with its check: density, scrolling, filtering, keyboard, states, errors, motion, accessibility, glance, conversation, details on demand, wayfinding, feedback, recovery, consistency, phone; and where every other one lives now. | The owner approves a new rule. |
| [product-map.md](product-map.md) | Every capability and app route: its rail section, screen, built state, whether it works on prod, and the operations it uses. | A route or capability is added, moved or fixed, or a prod check is run. |
| `tokens.md` + `packages/ui/tokens.json` | Colour, type, spacing, radius, elevation, motion, in light and dark. | The owner approves a visual change. |
| `controls/<control>.md` | One file per control: purpose, anatomy, states, behaviour, keyboard, accessibility, do and don't, where it is used, and under "Rules kept here" the owner and usability rules it carries in full. | A control is added or changed. |
| `patterns/<pattern>.md` | Compositions of controls for recurring jobs, including [navigation and columns](patterns/navigation-and-columns.md), the decision block, the result viewer or the problem row. | A pattern is added or changed. |
| `pages/<page>.md` | Each page: purpose, the inventory items it covers, the layout, and which controls and patterns it uses. | A page is added or changed. |
| `decisions.md` | Dated design decisions with the options considered and the reason. Append only; `.gitattributes` merges it with `union`, so two pull requests that each append an entry rebase without a conflict (the blank line between the two new entries can drop; the page still renders, and the next edit adds it back). | Every owner decision. |

## Context for a UI task

The design and docs reports remain advisory in CI. The Design-First delivery gate uses its own trusted check. Local `check:design` fails on invalid scene sources, invalid raw controls or a failed build.

* **One command per page.** `node scripts/ui-context.ts <page>` prints what to read before designing or building that page: first the owner's [principles card](owner-rules.md#principles-card), then its spec, its scenes and historical board references, the blocks, controls and patterns it links, the text of every judgment rule they cite by ID, and one line per spec or check that keeps the other rules they cite. A task brief for a page names this command instead of the whole rule list. Without an argument it lists the pages.
* **A page spec cites, never restates.** It links its blocks in a `## Blocks` section (a link with an anchor, such as `decision-block.md#card`, names one section of a control spec) and its controls and patterns where it uses them, and names rules by ID: `OR-<n>` in [owner-rules.md](owner-rules.md), `UR-<n>` in `principles.md`. What the spec does not link or cite, the agent is not told.
* **Rules review.** Each week the orchestrating session lists, for the owner, the rules that are still *Target*, rules with no check, rules that conflict, and rules no page cites; the owner keeps, rewrites or removes each one.

## Process (spec-driven design)

1. **Change the spec first.** Before a page or control changes, update the inventory, the principle, the control or the pattern it depends on, and add a `decisions.md` entry. Pages never hold rules of their own.
2. **Choices go to the owner.** When a design question has more than one reasonable answer, follow [Design first](#design-first) and let the owner choose a sealed preview. Record the choice in `decisions.md`.
3. **Build from the book.** Pages use only recorded tokens, controls and patterns. A need the book does not cover is a change to the book first (step 1).
4. **One source per rule.** A rule lives in one file; other files link to it. A rule that one control or pattern carries lives in that spec's "Rules kept here"; a rule a script enforces is named with its check; only rules that need judgment stay in [owner-rules.md](owner-rules.md) and [principles.md](principles.md), whose tables say where every moved id lives.
5. **Check against the book.** A page review checks it against the principles and the control specs it uses, not against taste.
6. **A rule comes with its check.** A new owner rule names how it is checked ([owner rules](owner-rules.md#how-each-rule-is-checked)): a check on the rendered page where one is possible, otherwise the reviewer. Layout rules are checked on the rendered page, never by searching source text.
7. **A target looks at what exists.** Before drawing a Target page, read the current page on the app and its rows in the [product map](product-map.md). Decide for each capability: keep it, change it, or drop it; much of today's build is clutter and should go, while working tools people rely on (grouping, sorting and saved views chosen by each person) are not lost by accident. The pull request lists what it drops and why, so the owner sees it.

## Inputs

* Architecture: [fleet.md](../../fleet.md), [interface workflows](../designs/fleet-operator-app.md#interface-workflows), [use cases](../use-cases.md), [data foundation design](../designs/fleet-data-foundation.md).
* Removed prototype screens, which are evidence of what was tried, not approved design: the legacy pages listed in [retirement coverage](../designs/fleet-operator-app.md#8-coexistence-and-retirement) (in git history before Lab Stage 0), and screenshots in `evidence/*-desktop.png` and `*-mobile.png`. The CSGO storyboard (in git history) was an unapproved navigation study.

[Projects management](pages/projects.md) uses the shared project definition operations.

