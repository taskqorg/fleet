# Fleet design system

This folder is the single knowledge base for Fleet's interface design. It plays the same role for design that `fleet.md` and `docs/designs/` play for architecture. Every design change starts here, and every page is built from what is recorded here.

## Start here

1. [owner-rules.md](owner-rules.md): the owner's rules. Read its [principles card](owner-rules.md#principles-card) first in every design or UI session.
2. `packages/ui`: the shared parts (tokens, icons, formatter, virtual list, controls). Use them; do not write local variants.
3. [book/index.html](book/index.html): the live demo of `packages/ui`. [pages/mockups.html](pages/mockups.html): page mockups built from it. Both are built by `pnpm run book` and not committed (parallel UI changes never conflict on them); `pnpm run check:design` prints the warning report; its checks are listed in `packages/ui/scripts/check-design.mjs`.
4. [Fleet glossary](../../contracts/README.md#fleet-glossary) for the shared labels, meanings and search aliases used in interface designs.

## Design first

Use Fleet's [minor UI fast-track](#minor-ui-fast-track) for qualifying local fixes. The full design workflow follows below.

A visual task follows one path (owner decision of 2026-12-09): the designer posts its draft pictures as a decision card, the Fleet owner or an authorized design operator chooses one, and Fleet admits the writer. Sealed offers are retired. No new task waits for one. The sealed offers already stored stay readable, and a sealed offer still open is answered as before. The renderer on PDS18 ([host capture](../../deploy/design-verifier/README.md)) takes pictures of the normal app; it does not bring the sealed path back. [OR-62 and OR-69](owner-rules.md#rules) keep the design stage, the owner's choice before any writer and the live comparison.

1. **Walk.** Run `node scripts/ui-context.ts <page>`. Use the managed browser to walk the live page and its neighbours in both widths and themes. Record the release, routes, observed data, and each code, data or missing-field difference. Label a synthetic baseline as recreated and cite the live observations.
2. **Design.** Build one to three comparable options in task-private scratch from the exported controls, tokens and patterns. Use the same shell and synthetic fixture states across options. Include the states, entry paths and neighbours affected by the change. Keep production changes outside the design execution.
3. **Capture and critique.** For standalone scenes, run `pnpm run preview:scene -- <scene-key> --out <private-dir>` and follow the managed [capture instructions](../../packages/ui/book/README.md#capture). Inspect each original PNG. Record hierarchy, alignment, spacing, state visibility, truncation and touch or keyboard access by frame. Fix findings and recapture. Run `pnpm run check:design`. Retain original images, recipe and critique with the task.
4. **Decide.** Post the draft pictures as one decision card: `question_ask` with `choice.options`, `choice.optionDetails` and `choice.unsealedArtifacts`, which names each option's stored draft artifacts. Do not end a design run without that card. Production implementation requires an explicit choice of one option under the [unsealed selection authority](#unsealed-owner-selection). A request for changes returns the task to the designer for a new card. Link the decision in the PR. The [owner selection](#unsealed-owner-selection) records the choice.
5. **Implement and verify.** Transfer the selected scene to its canonical path and update its spec. Compare normal app entry points with the approved references at both sizes and themes. Send new visible differences through design. Verify the actual PR and queue trees, then repeat the live walk after deployment and attach the comparisons.

Scene discovery uses `packages/ui/book/scenes/<area>/<surface>/<scenario>/scene.json`. The owning specification links the scene or its directory. Each scene owns its fixture, composition and states. Catalogs, draft options and PNGs stay in run-private output or Fleet retained storage. Shared controls, styles and tokens still require coordinated ownership when multiple scenes use them.

The designer takes the pictures in its own run with the managed browser: the [book capture](../../packages/ui/book/README.md#capture) for a standalone scene, or the application shell on the normal route with synthetic fixtures. Label a demo shell as one in its option. The card says the pictures were taken by the designer. Fleet checks only that each is a stored artifact of the task; it renders no second copy and compares no pixels before the owner chooses.

### Reproduce a selected design

An open design choice compares meaningful alternatives. Once the owner selects a revision, reproduce that revision. Use the same retained handoff for the designer, writer and reviewer. Keep exploratory drafts and screenshots as task artifacts as soon as they can be resumed. Download and hash-check retained files before presenting the card, at handoff and after recovery. A missing artifact or an unrecoverable fixture is a gap.

- Pin the source revision, component and dependency versions, executable launch and probe instructions, and normalized fixture bytes in a handoff manifest. Re-create realistic distributions, density, identities and relationships, including absent values and actual zeroes. Record coverage and gaps. Keep only anonymized data. Review the package for secrets, personal data and raw provider replies before uploading.
- Select card pictures by the operator's action. Start with a readable overview in context. Follow with a large before and after detail of the same object, and at phone width show the bottleneck and the result of a tap. Match the fixture, viewport, theme, zoom and crop across alternatives. Check access denied, empty, partial, longest labels, both themes and zoom in the verification set. Keep additional diagnostic frames outside the option pictures. Inspect each selected frame for clipping, duplicates and whether its caption describes the observed action and object. Test external links against the destination identity, including run attempt and job where relevant.
- Before opening the draft comparison, replay the selected reference. Before ready, replay the same actions against the exact candidate, retain the comparison and give the reviewer the same manifest and artifacts. Repeat on a changed candidate or queue tree and at delivery where the existing live procedure applies. Missing required evidence or a required difference blocks ready through the writer and independent review procedure. Resolve it with a repair or an explicit owner decision for the affected case and revision. Cite that decision with the diff. The checker still reports the difference.
- For an existing selection, use the stored decision and artifacts. Add the comparison as supplemental evidence on that task, with the original decision code and artifact hashes. Keep the stored choice and admission. If an original observation cannot be restored, say which case is unproved. A reconstructed fixture can exercise the scenario and state the limits of the comparison.

Run the [handoff checker and pilot](#run-the-handoff-check) from the repository checkout.

#### Restore an approved design

Pin the original Fleet owner decision, source artifact link and SHA-256 from the originating task before building a revised preview. Keep them in the restoration task and pass them independently of the revised handoff to the writer and reviewer. Use the original artifact as the source for replay. A selection of restoration pictures keeps that reference. Replacing it requires an explicit Fleet owner decision naming the replacement and its scope. Retain the prior decision and source in the task history.

Run the same anonymized fixture and ordered actions on the original and the exact candidate. Require a case at 1176 × 506 with navigation open, alongside the affected desktop and mobile states. Probe geometry, visible text and grouping, and behavior such as navigation and return. Capture stage labels as visible text as well as accessible names. Check categories and their counts independently of totals. Record the original observation even for a field the owner allows to change. Missing required evidence, denied screenshots and undeclared differences leave the affected claims unproved. DOM and action evidence can still prove their own observations.

Use the handoff format below with `original: {decision, artifact}` for the originating decision and artifact link, and put the original artifact bytes under the `source` role. Each case records `navOpen` as a boolean in the manifest and in both observations. Both observations record `fixtureSha256` from the fixture used. The original observation also records `sourceSha256` from the replayed source. The retained manifest hash covers the cases and inputs. Obtain the original decision, artifact link and source hash independently from the originating task and decision record.

```sh
node scripts/fdesign-check.mjs restore handoff.json original.json candidate.json RETAINED_MANIFEST_SHA256 "$(git rev-parse HEAD)" ORIGINAL_DECISION ORIGINAL_ARTIFACT ORIGINAL_SOURCE_SHA256
```

For an approved difference, append `approvals.json RETAINED_APPROVALS_SHA256`. The retained file has `head`, `handoffSha256` and `deltas`, an array of `{decision, case, step, field, from, to}` entries. `step` is the one-based index in that case. Each decision links to the Fleet owner's approval of that exact change. The reviewer verifies the approval against the recorded answer and scope, and reads back all hashes and the candidate head independently. A delta applies only to the named observed value and reports its before and after. Missing observations, mismatched reference values and adjacent changes still fail the check. The checker verifies declared evidence. The owner decides visual acceptance.

Before ready, attach the direct original-to-candidate report and its browser evidence. After landing, independently identify the installed SHA and repeat the applicable actions with live data. Record identity, release, observed states and any unavailable capture or action. Report fixture-dependent differences and live findings with their evidence. An installed live check never replaces the paired replay, and neither a replay nor matching PNGs proves what is installed.

#### Replay the application in managed Chromium

1. Check the current run's browser tool list, `FLEET_SCENE_DIR` and declared preview origins before starting anything. Use `project-browser.open_scene` when it is exposed, the run has a scene directory, and the recipe can render offline. Build under that directory without listening. Use [scene capture](../../packages/ui/book/README.md#capture) for its build and hash arguments. The browser opens a single credential-free document with the recipe path in its URL fragment. A successful open authenticates the document bytes.
2. For a whole-app scene, bundle the pinned application entry point, app shell, selected CSS in cascade order, fonts and assets into that document. Map the recipe path to the app's normal logical route before routing starts. The Fleet app uses pathname and query. A fragment alone does not set its route. Supply deterministic fixture replies for the bootstrap, change feed and page operations at the existing transport boundary before the app starts. See the [typed app fixture](../../scripts/app-originals-fixture.ts) for examples of exact request/reply pairs. Freeze the recorded clock and seed theme, navigation and person settings from the replay inputs. Use fresh isolated state and keep any settings writes inside the fixture. Review the bundle and fixture for private data and credentials before executing or retaining them. Install diagnostics before app startup for unmatched operations and attempted network loads, including blocked loads. A resource timing list alone misses blocked requests. A scene has zero network traffic and cannot exercise production access, true multi-page navigation or server persistence.
3. Use loopback only when the run has both an environment that can serve the build and a browser grant for that exact origin. Serve only the reviewed fixture and pinned app at the granted origin. Assert zero requests outside that fixture server, and reject unhandled local requests. A standalone operator recipe with a listening port assumes an operator environment that can bind it. The browser origin grant does not make a port bindable in a native sandbox. On a bind denial, keep the command, host, port and error, and choose an already granted path that fits the recipe. Preserve the reason for choosing a fallback and which actions it can verify. When neither path qualifies, record the affected cases as unavailable and retain the source, inputs and safe diagnostics. Close the browser and stop any preview server you started.
4. Before recording each step, use `evaluate` to confirm the app's logical route and the visible, loaded body for that step. Wait for an app-specific landmark and fixture-derived values inside it, then for fonts and layout to settle. A shell, a heading alone, an empty placeholder or a hash match cannot qualify a frame. Measure rendered settings, data and geometry against the retained reference, including effective viewport and zoom. For Live, use loaded sections such as Hosts and Delivery, visible group counts and disclosure state, and the geometry of the affected regions. Pin the browser time zone as well as the clock. Live's **Done · local** counts from local midnight, so identical fixture bytes and timestamps can yield different totals across zones. Record `Intl.DateTimeFormat().resolvedOptions().timeZone` and check the local day boundary used in the browser. If the granted browser cannot reproduce the reference time zone, report the comparison gap. Use the application's existing local-time behavior. Retain the evaluated values, fixture digest, recipe and served build identity, transport diagnostics and original PNG. Missing measurements or unsupported viewport, zoom or actions stay unverified. A local approximation gets its own evidence with the differences recorded.

#### Run the handoff check

1. Put a JSON manifest beside the anonymized inputs. Use `version: 2` for new selected-design comparisons, including restorations. Retained version 1 handoffs can still be replayed. Record `referenceHead` (full source commit), `components` (version or dependency lock reference) and `coverage` (fixture distributions, density, relations, states and reconstruction limits). List `files` with unique `role` entries for `source`, `fixture`, `recipe` and any extra input. Each entry has `path` and `sha256`. The recipe identifies the commands, normal routes and browser probes. Review the source and recipes before executing them.

   Before collecting the candidate, retain a JSON file under the `requirements` role. Derive it from the approved task, applicable specifications and any scoped owner decisions. Give it a `source` link to that record and a `states` array. Each entry names a required case ID in `case`, its one-based `step`, the step's `action` and `object`, and a `fields` map of mandatory observations. Pin the file with the selection or as supplemental evidence for an existing selection. The reviewer checks its coverage against the approved task independently of the capture plan. A captured frame can cover multiple states only when each required observation is actually exercised and recorded.
2. List `cases` in the manifest. Each has a unique `id`, a `route`, a `viewport` with `width` and `height`, a `theme`, a `zoom` percentage, and ordered `steps`. A step has an `action`, the stable `object` it addresses and an `expect` object projecting visible values, states, link targets and any required measurements. Use JSON null for a measured missing value. Use `required: false` on an optional case. For a retained card frame, also set `frame` on the step to its caption. Include an overview and the before/after pair in the comparable cases.

   For new managed app replays, set `managedReplay: true` in the manifest. Measure the reference browser's `timeZone` and record it for each case. Put the comparable reference clock, settings, fixture-derived values and geometry in the steps' `expect` objects.

   For a selected change, list the affected blocks by name in `changedAreas`, using the agreed scope and the owning block specifications. Map every changed block to required steps using `area` with that name. Pair an original frame for each mapped step on the same route, viewport, theme, zoom and navigation state (`navOpen`). Cover each affected state and viewport, including expanded content and the result of each affected interaction. Use the same action and object in both observations. Put visible headings, categories and representative detail in `expect` where they establish the difference. An overview alone covers only what it shows. Keep unrelated cases at their existing requirement level.

   Include a populated case for every affected data-driven state. In each mapped step, `dataSources` maps populated fields in `expect` to `{fixture, reference, candidate}`. Each entry names the shared retained fixture record or field and the operation and response field or record used on each side. Use an empty map for a step with no populated data to compare. Use separate steps to verify actual zeroes, unavailable fields or empty states where applicable. The recipe records the request variant and how each reply becomes the rendered value. When a contract changes, trace both variants to the same retained data and keep the consumed replies or field-level readbacks. An adapter can translate equivalent fields. A legacy aggregate, omitted series or unrelated response leaves the affected populated case unproved.

   In the requirements file use `observed` for a required nonempty observation such as visible warning text or a measured zero. Use `empty` for an explicitly expected empty value such as an empty list or a measured null. Use `populated` for expected data and `nonzero` when a number must be nonzero. Both require a fixture and reply binding in `dataSources`. A missing required case, step, field or binding fails the handoff. An empty expectation fails unless the requirements file calls for it. An unavailable measurement remains a gap even when both sides are unavailable. A visible unavailable state can be verified through its rendered text or measured null. An approved restoration delta still follows the exact-delta procedure.

   For a calculated value, pin inputs that exercise the calculation and state the expected result independently of the probe. Collect the value from the running application and trace its consumed inputs on each side. When the calculation is in scope, exercise a change of input with a different expected result. Substituting the expected answer in a reply or probe only demonstrates display and leaves the calculation unverified.

   Complete the comparison scope before hashing. Existing manifests retain their format. Add scoped comparisons as supplemental evidence for existing selections and preserve the original pins.

3. Run `node scripts/fdesign-check.mjs handoff handoff.json`. Retain the manifest hash and associate the manifest and inputs with the same selection as its pictures. Record each bundle path, artifact ID and hash in the task handoff. For existing selections, cite the selected artifact hashes and the supplemental manifest hash separately. Transfer these exact artifacts as reviewer attachments. Fleet prefixes staged filenames. Copy the staged files into private scratch at the recorded bundle paths and verify the reconstructed directory before replaying it.
4. Replay the recipe against the reference, then against the clean, exact candidate checkout. Save each observation JSON with the served `head`, the `handoffSha256` returned by step 3, and ordered `cases` with the same IDs and environment fields. Steps record `action`, `object` and observed `values`. A frame step records `frame: {caption, path, sha256}` for the original PNG alongside the observation file. A measurement that cannot be taken uses `unavailable` with the reason on its case. Capture observed values from the rendered state or the destination, including a returned object's identity. Record normal app-shell routes, focus, scroll and state after return. Independently inspect image content, cropping, readability and touch interaction.
   Before retaining a section crop, capture it with `project-browser.screenshot` (`{selector, full: true}` for blocks under sticky chrome or inner scrollports such as `.work-route`, or `{selector}` for simple elements that already fit) and check `status` (`complete` vs `partial` and `reason`). Open every returned original PNG at actual size and verify that the section title and intended content are visible within the crop on matching fixture, theme, width and state.

   For managed app replay observations, record the observed `timeZone` in each case, `fixtureSha256` from the fixture used and each step's `readiness: {bodyReady, unexpectedRequests}` from the checks above. A required step needs a visible, loaded body and zero unexpected requests. Record unavailable checks on the case instead of inferring either value. Collect the observed clock, settings, fixture-derived values and geometry in `values`. The reviewer uses the retained browser output to verify these claims.

   For a scoped comparison, both observations record the digest of the fixture used and the observed `navOpen` in each mapped case. For each populated field, the observed `dataSources` entry records `{fixture, response}` from the replay inputs and their use in the probe. A copied locator alone cannot establish that the application consumed the data. A restoration with an exact approved delta to an empty value still records the observed empty value. A comparison frame may serve multiple mapped steps when it shows each of their required observations. Selected card pictures retain their duplicate check.

5. Run the comparison with the observation files and the retained manifest hash. Before handoff, use the same reference file in both positions and supply its recorded commit. For a scoped comparison, this produces a `referenceOnly` report and checks only the reference reply locators. Before ready, use a separate candidate observation in the second position and use Git to obtain its exact head.

   ```sh
   node scripts/fdesign-check.mjs compare handoff.json reference.json candidate.json RETAINED_MANIFEST_SHA256 "$(git rev-parse HEAD)"
   ```

   Save the JSON output with the observations, original images and commands. Findings distinguish missing evidence, candidate mismatches and disagreements between the baseline and the pinned expectations. A required baseline disagreement still prevents a passing comparison, even when the candidate meets the expectation. Optional gaps remain visible.

   Before ready, the writer and independent reviewer open the original reference and candidate frames side by side for every mapped step. Record the exact head, case and step, image pair, visible differences and action result. Check the retained requirements file and comparison map against the task and applicable specifications. Trace the populated values to the replies actually used on both sides. A nonzero result, an omitted required pair, unproved populated data or a required visual difference prevents ready until resolved through the existing procedure. The reviewer verifies the retained hash, reruns the checker with its own `HEAD` or inspects the exact-head output and source observations, and checks any cited owner decision. The CLI verifies declarations and hashes. Browser observations and owner authority come from the recorded browser runs and Fleet selection.

Run the anonymized Queue and Hosts replay from a committed checkout:

```sh
node scripts/fdesign-pilot.mjs
```

The replay demonstrates the evidence format, rejects lost job/attempt fields with identical image bytes, and exercises the restoration check with a substituted source and a scoped approval. It uses synthetic equivalents of the December 18 UTC window and reports genuine browser and historical-data gaps separately.

### Task stages

At intake, the ops API and MCP require `completionRequirements.visualImpact` for new Fleet tasks (`visual`, `unknown`, `minor-ui` or `nonvisual`). The creator supplies the classification with the scope. Omission returns a validation error before a task is created. Existing callers add the field to their next create and use `unknown` for scope that still needs design triage. A legacy Fleet task without a declaration needs `task_update.visualImpact` before its first writer. Writers that already started on legacy tasks retain their history and continuation rules. Fleet’s internal definition publishing declares `nonvisual`. Held YouTrack intake and retries of older tasks without an impact declaration require classification before a writer can start.

Before the first production writer, `task_update.visualImpact` can declare or promote impact. On a legacy task it converts an empty requirements array to an object and retains a nonempty array under `completionRequirements.legacyRequirements`. Earlier array entries stay available for policy correction before acceptance. A `visual` task can also move to `minor-ui` or `nonvisual` until an owner design selection has been recorded. Fleet withdraws its open design cards, records the previous and new impact and the actor in task history, and lets the first implementation writer start under the new classification once pending work has settled and the usual queue prerequisites are met. An `unknown` task cannot move directly to a lighter workflow, and a `minor-ui` task cannot move to `nonvisual`. The Fleet owner can also promote an unpublished task to the full workflow after an earlier writer when all linked work has conclusively stopped and no publishing mutation is retained. Promotion preserves the earlier history and requires a fresh implementation conversation under the new selection.

A writer who finds visual scope after admission routes it to the managing PM. The PM narrows the existing task to its independent scope and creates a linked task with `visualImpact: "visual"`. If the existing task requires that work before completion, the PM makes the visual task a prerequisite through `task_create.blocksTaskId`. The visual task follows ordinary design admission. A scope that cannot be split can use the [typed owner promotion](../system-operations.md#owner-actions).

Fleet starts the designer for eligible full-design tasks and starts the implementation worker after the current owner selection. An attached idle designer retains its reservation for the attach-then-send flow. Rework sends the owner's answer and optional note through the reply wake to the proposing conversation. An existing unplaced writer can wait for the selection while the designer runs; its wait text names who acts: `Waiting for design pictures from the designer`, then `Waiting for the owner to choose a design` once a card is open. When the designer's last run succeeded and the task has no card and no selection, Fleet asks that conversation once to post its draft pictures. If the latest design card was answered with Request changes, Fleet skips the automatic pictures request regardless of which wake runs first. A paused task can receive the automatic pictures request on resume if it is still eligible. If no card arrives within 30 minutes, the task lifecycle audit opens one owner-visible problem `problem:design:<task>:no-pictures`. The 30 minutes count from the latest of the designer run's end, the task's last state change (a resume included, so paused time does not count), a card withdrawal and a request turn that has not started. The problem blocks and cancels nothing. It closes when the card arrives, a selection exists or the task closes; a new designer run that ends without a card leaves it open. A withdrawn card starts a fresh designer instead. Held tasks, dependencies, open blocking questions and project-managed starts keep their normal queue rules.

Autostart checks for unsettled work linked by the execution's task or the session's task or delivery task. It looks up those task keys before applying the blocking rules.

`task_get.visualStage` reports the current stage of declared visual work. It is independent of the task's queue, wait and acceptance state.

- `design`: prepare preview evidence. Rework or a withdrawn offer returns the task here.
- `design_review`: the designer's decision card awaits the Fleet owner's choice.
- `implement`: the owner has chosen a design and the admitted writer implements it. A minor UI fix starts here.
- `deliver`: successful implementation has the required evidence and proceeds through normal delivery and task acceptance.

A full-design result must come from an execution admitted under the current selection. Once a managed PR is published, acceptance waits for its current head to reach the required delivery stage and selects the execution that published it. A subsequent live-check turn supplies its own verification and leaves the publishing execution as the result. Designer output is eligible for design review only. The delivery-gap policy also requires the exact publisher and its evidence.

#### Owner answers and rework

1. Fleet gives owner input priority. A conversation with an undelivered owner answer or queued owner message cannot admit a Fleet-generated turn. A generated turn no host has claimed yields to owner input that arrives later: its message returns to the queue and starts after that input. A recovery turn or delivery check is not queued again; its task record decides the next admission.
2. The asking agent receives the stored answer and any note verbatim, in the order the owner sent them. Web and Telegram use the same delivery path. An empty rework field sends immediately.
3. Each Fleet-generated turn names the event that started it and follows the owner's latest answer. A newer question from the asking conversation does not hold back an older reply.
4. The answered card, conversation marker and Previous answers show the stored option, quoted note or “no note”, and delivery time and recipient or the reason delivery is waiting. A waiting conversation run shows the reason on its run line.
5. A new design card after Request changes shows new pictures or explains why the pictures were kept. Fleet flags identical pictures as “Same pictures as Q-… (changes requested)” and asks the agent for one line of explanation while keeping the card available.

#### Repair a selected reference

A writer that cannot replay the selected reference can open a technical blocker with
`question_ask.designRepair.artifactIds` naming the retained package that needs a repair. Fleet
resolves the existing designer from the current selection and sends one ordinary message with the
blocker, decision and previous package. Both conversations must belong to the same task and project
and pass the current conversation and project grants. Holds, dependencies and unrelated blocking
questions apply. If the route is unavailable the ordinary blocker records why and goes to its usual handler.
If the repair turn ends without a package, the ordinary handler can reply with the next step.

The designer retains a new supplemental package from that repair turn and returns it with
`question_ask.designRepair`, using the blocker ID as `questionId` and the new stored originals
as `artifactIds`. Fleet checks their producing execution, project, task and hashes against the
previous package and the selection. The reply on the original blocker wakes the same writer with
the new artifact references. The original selection remains in force and the writer still proves
the comparison. A material difference follows the ordinary owner decision route.

### Minor UI fast-track

Use `minor-ui` for local fixes to focus, spacing, copy or labels that leave the existing interaction, meaning, navigation and shared design contract intact. Review confirms that scope. Uncertain impact follows the full workflow. The fast-track skips design and design review.

Before marking a PR ready, requesting merge or offering the task result, Fleet requires the implementation execution's stored original artifacts `ui-before-<head>.png`, `ui-after-<head>.png` and `ui-regression-<head>.md`, using the full candidate commit SHA in each name. A revised head needs its own evidence. The report counts whether `artifact_save` stored it (`text/markdown`) or Fleet collected it from `output/` (`text/plain`). For the task result, when the turn that published the head has no complete set, one successful turn of the same conversation that did not report failure supplies all three.

The screenshots show the affected state on the same route, using the same fixture, viewport and theme on base and candidate. Capture each affected state and retain any additional pairs with the task. The report records the revisions, screenshot references, the checks run and their passing results on the candidate; a new test only under [the test rule](../../fleet.md#tests). The reviewer checks these claims against the candidate and evidence. Normal code review, CI, delivery and live-check rules still apply.

### Unsealed owner selection

The authorized choice of the designer's pictures is the one design selection of a visual task. Operations and stored data keep the name `unsealed` from the time a sealed path existed beside it.

* **Authority.** The Fleet owner or a holder of a full-access grant may select a draft directly or on its card. A roster operator with the [scoped design grant](../designs/fleet-people-access.md#delegated-unsealed-design-choices) may select an offered option on the card, including through Fleet Hub. The card is routed to the owner. The same authority check applies to existing and new cards. Direct `design_unsealed_select` remains a person operation under Fleet owner authority.
* **Independent choice.** The asking or producing run and runs of the same task cannot select its draft. A delegated selection also checks the principal behind the card and each selected artifact's producing execution. Requesting changes needs project write access. A typed Telegram reply requests changes.
* **Explicit and recorded.** The card binds the selected option to its stored artifact IDs. The direct operation takes a task, stored artifact IDs and an optional note. Fleet retains an answered decision with artifact content hashes, the chooser and any delegation used. Admission and verification refuse a revoked delegation or changed, deleted or foreign evidence.
* **Labelled by how the pictures were taken.** The decision card reads `Pictures taken by the designer`, and the recorded decision and the writer's turn text say the designer took the pictures in its own run. The writer receives the named artifacts under the `design-review` input directory. Both name who chose by the [signature](../contracts/signature.md), and the pull request does the same, with the decision code. Stored data and operation replies keep `unsealed: true`.
* **The newest choice wins.** A new selection replaces an earlier one, including an answered sealed offer stored before 2026-12-09. One implementation writer holds the admission, and a running writer must stop before the owner replaces the selection. A sealed offer answered after the record still takes precedence while the retired `design_offer` operation exists. Agents read the selection with `design_unsealed_get`.
* **Read while waiting.** For a visible task with no selection, `design_unsealed_get` succeeds with `state: "absent"` and the task ID. Read again only when there is evidence that selection state may have changed. A missing or hidden task still returns the same opaque 404. An absent selection gives no writer admission.

## Counts are views

Owner decision 2026-12-15: one server-side definition per list view; a counter is a count of the same query. Experiment on Tasks only (T-FLT-1107); Home, Live, the entity card, Conversations counters and the other lists follow as proposed tasks after the verdict.

* **Term.** A counter is the per-state count of the rows `task_page` returns for the same filter: view or states, search (a `state:` term included), projects, triage and the person's pins. A sum alone is never the check.
* **Every number counts a named server view and opens it.** The view is a Tasks system view of [vocabulary.json](../../contracts/vocabulary.json) (`systemViews`) or a saved view. A chip of one state is a drill-down link: it sets the filter to that state and opens its rows. A control of several states (a preset such as Running or Needs me) carries no number of its own and opens its view; Σ shows the sum of the shown chips and is no control. The rail counter is not a link of its own: its section opens as the person left it ([navigation rail](controls/nav-rail.md)), and the counted view is one preset away. Equality holds by construction, not by two queries kept alike.
* **One definition per Tasks view.** The state set of a view lives once, in `vocabulary.json`; the coordinator resolves a view name through one lookup (`navSystemView`) for `task_page` (`filter.view`, which the app sends for an unchanged preset; its counts follow), `nav_counts` (saved-view triage included), the project rows' tasks-in-flight counter (`projects_view`) and the MCP `tasks_list` (`view`, `states`). The app names the view whenever the state set equals a preset's, so one list key sends one request. A new reader calls the lookup; it never copies a state set.
* **The strip counts the rows on screen.** `task_page` counts every state inside the filter it applies (view or states, a `state:` search term, projects, triage), so a state outside the filter counts 0 and the counts add up to the rows, groups included. The Tasks strip and Σ cover the states of the shown filter, held included. Counts and rows always belong to the same view while a new one loads; without data the strip shows nothing, never a measured zero.
* **Label.** The conversations fact says Conversations (text only; what it counts is unchanged).
* **Pins.** The person's pinned tasks (`rowPins.tasks`) join the view inside its project scope (projects, focus, ignored projects) whatever its states, search and triage: `task_page` with `filter.pins` returns them among its rows and counts each under its own state, and the app reads the Pinned group (OR-12) with the same scope. So `nav_counts` and the project counters count them too, and a chip of a state outside the filter shows while a pinned row holds it. The MCP `tasks_list` sends no pins: an agent reads the view alone.
* **Scope.** With a focus, the in-focus number is the view's rows inside the focus; the project catalogue counts every project by design.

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

The design and docs reports are advisory and run on request; CI does not run them. Local `check:design` fails on invalid scene sources, invalid raw controls or a failed build.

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

