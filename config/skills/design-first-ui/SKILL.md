---
name: design-first-ui
description: Design visible Fleet UI changes in isolated scene previews before production implementation.
---

# Design-first UI

## Intake

Begin design work through [fdesign](../fdesign/SKILL.md). This module supplies the project procedure for Fleet visual work.

Run `node scripts/ui-context.ts <page>` and read the principles card and linked specifications before design or production work. For Live the command is `node scripts/ui-context.ts live`. Read the [person preference contract](../../../docs/design-system/patterns/app-shell.md#person-preferences) when controls keep personal choices. The handoff gives the reviewer this page context and the comparison evidence below.

Use the [Fleet glossary](../../../contracts/README.md#fleet-glossary) for labels, suggestions and filters. Check the owning specification before introducing a new concept.

## Browser for Fleet visual QA

In Fleet, use managed Linux Chromium through `project-browser` for visual QA. Never launch or fall back to user-installed macOS Chrome, including Playwright `channel: "chrome"`. If the required Linux browser is unavailable, record the affected check as unverified. This rule also applies outside native design admission.

Use `evaluate` for a specific label, element state or layout measurement. Pass `includeText: true` when an action's rendered body text is needed to verify its outcome. Use `read` when you need the current rendered text without another action.

For sizes beyond desktop and mobile, call `emulate` with `viewport` `nav-open` (1176x506) or `2k` (2560x1440).
Use `zoom` to check browser support. An `unsupported` result leaves the zoom check unverified
([contract](../../../docs/contracts/managed-browser.md)).

### Choosing a `screenshot` mode

Use `project-browser.screenshot` under the [managed browser contract](../../../docs/contracts/managed-browser.md#browser-runtime):

- **Whole screen (above the fold):** `{}` — overview in context at the active viewport (`1440×900`, `390×844`, `1176×506`, `2k`).
- **Simple element:** `{selector}` — a compact control, chip, header, or card that already fits without internal scroll or sticky overlap.
- **Full block (below the fold or under sticky chrome):** `{selector, full: true}` — positions the unique block from its heading to its bottom clear of sticky bars and captures one original PNG clipped to the block, or an ordered overlapping sequence if taller than one window.
- **Full inner scrollport or document:** `{selector: ".work-route", full: true}` for inner-scrolling routes like Live, or `{full: true}` for ordinary scrolling documents.
- **Whole app page in one picture:** `{singlePage: true, scrollport: ".work-route:not([inert])"}` — one native PNG with one header and side menu, from a temporarily taller window. It does not show reflow at the usual size; on `impossible` or `partial` use `full: true` and do not present its frames as one picture.
- **Honesty and fdesign comparison:** inspect every returned original PNG at actual size and check `status` (`complete` vs `partial` and `reason`). Never treat a `partial` result as full coverage; record its `reason` as a gap. In `fdesign`, compare original PNGs of the same unique target (or sequence), pinned fixture, theme, viewport width, navigation state, and expanded/collapsed state across mockup and candidate — no CSS tweaks, no scaling, and no stitched images.

For touch, call `tap` and record trusted touch pointer down and up and the rendered action result. For a new-tab
link, sample the focused control, scroll containers and card state with `evaluate`, then use `open_tab` and
`return_tab`. Record both routes, tab focus and the original page's state after return. For restricted-role
verification, check the separately authorized target in `project_context.siteAccess` before opening it.
Confirm its caller binding, identity and role in the selected run.
Record missing tools or target as unavailable. Use the [managed browser contract](../../../docs/contracts/managed-browser.md)
for the evidence and close each browser after the check.

### Consistency and zoom review

Check [row and form behaviour](../../../docs/design-system/patterns/app-shell.md#row-and-form-behaviour) across every affected entry point. Include the [interaction review](../fdesign/references/fleet.md#interaction-review) in Fleet preview and implementation comparisons.

Apply [Owner Rules](../../../docs/design-system/owner-rules.md) to previews and implementation reviews, including small changes.

1. Designer and reviewer apply [OR-49](../../../docs/design-system/owner-rules.md#rules) to each repeated block. The reviewer checks the closest screen and component, field and action mapping, matched-data measurements, exceptions and unchanged consumers against the retained evidence. For host resources verify CPU, RAM and disk all retain history, units, time alignment, severity and gaps.
2. Scan repeated words in every group (OR-68). Try omission, then a shared heading, redundant colour, a named registry icon with hover, focus and touch labels, then concise text. Check without colour and after reflow.
   - Enumerate the rendered regions in reading order. For each, inspect sibling rows, nested lists, collapsed and expanded disclosures, and warning states. Record repeated labels, the treatment applied and why each retained repeat is necessary. Mark unexercised regions explicitly. A count of rows does not verify their labels.
   - Compare words and equivalent meanings, including a heading repeated in each row. Preserve identifiers, content, units and independently meaningful states. For shared columns verify zeros, missing values, alignment and accessible names after wrapping.
   - Where a fixture exists, show on base and on the candidate that the previous duplication is gone; for Fleet, a new check only under [the test rule](../../../fleet.md#tests). Review new groups and unexpected repeats before presenting a preview. A text scan alone cannot verify visual hierarchy.
3. Check the full shell at 100%, two MacBook zoom steps (Cmd+ twice, normally 125%) and 200%. Include the 1176 × 506 CSS viewport with navigation open. Record browser zoom and effective content width separately. A resized viewport tests layout only. A scaled screenshot or fitted preview cannot verify zoom.
4. Compare normal, loading, missing, warning and longest-value states. Record clipping, overlap, movement on refresh and how much primary work remains visible. Ensure histories remain visible, chart peers stay alongside each other where they fit and controls remain reachable. Reflow groups before shrinking text. Attach results and any unverified cases to the critique.

### Application replay

Before running a retained preview recipe, follow [managed application replay](../../../docs/design-system/README.md#replay-the-application-in-managed-chromium) to choose an available transport and qualify the rendered body. Apply it to both the selected reference and the candidate. Retain the failed probe and the reason when a fallback is needed.

### Lab capture matrix

For an authorized Lab trial on a pinned loopback preview, use `capture_matrix` for the matrix arm when the tool is offered. Pass the candidate Git SHA, fixture data SHA-256, and ordered frames. Each frame supplies a URL, viewport, color scheme, an expression that confirms the expected candidate, fixture and rendered state, and the screenshot request. For an adapter restart in the same execution, confirm the served inputs and repeat the identical arguments to resume from the first unchecked frame.

Open every required original PNG at actual size and record its critique in both arms. In each arm, exercise the affected actions and verify the return route, restored focus and scroll separately through the browser. Record these outcomes for every affected surface. Use the same accepted frame set and interaction coverage for each paired run, and retain the source executions for usage and elapsed-time comparison.

## Selected-design handoff

On Fleet, use the [selected-design handoff](../../../docs/design-system/README.md#reproduce-a-selected-design) on the already chosen revision. Designers retain draft inputs as they go and verify the reference replay. Writers and independent reviewers follow the [paired comparison procedure](../../../docs/design-system/README.md#run-the-handoff-check) before ready. The writer sends the affected-area map, exact-head comparison, original frame pairs and data evidence with the review request. For an existing selection, attach supplemental evidence without replacing the stored decision.

For a [restoration](../../../docs/design-system/README.md#restore-an-approved-design), run `fdesign-check.mjs restore` with the original pins from the originating decision. Review the original-to-candidate report and verify each approved delta against its owner answer. Verify the installed SHA and live behavior in the separate after-landing check.

## Native design workflow

Follow these steps only for Fleet visual work in the [Design-First workflow](../../../docs/design-system/README.md#design-first). The project contract records the rollout state. The designer and implementer follow [intake](#intake). The designer follows steps 1–4; the admitted implementer uses the owner's selection that Fleet names in the turn text and follows step 5 without requesting a second choice. A reviewer reads the supplied page context, checks the evidence required by the relevant stage and reports gaps, without designing or deciding.

1. In managed Chromium, walk the live section and navigation neighbours with real data in dark and light at 1440×900 and 390×844. Record deployed version, routes, observed cases, and code, data and missing-field differences. Call out unobserved cells. Map the operator job, its entry points and returns, affected surfaces and states, and the owner of each reusable composition or control.
2. In a private copy of the pinned source, build one to three meaningfully different options from Fleet’s UI package at canonical scene paths. Keep production changes outside the design stage. Before rendering, pin the comparison scope, normal route and state, viewport and theme, and deterministic synthetic responses at the coordinator operation boundary for all options. For whole-viewport approval, render the actual application shell on the normal route before showing the options to the owner. Demo wrappers with substitute navigation cannot qualify production chrome. Bring any proposed change to the agreed comparison contract to the owner. A restoration still needs an explicit rendered option and selection. Use the same shared component in scene and product, with fixture or live data and actions supplied by the caller. Identify its owner and any part still separate. For control changes, consult official SDK and Solid guides matching the installed versions in the lock and record the versions, relevant guidance and unavailable sources.
3. Use the [book capture procedure](../../../packages/ui/book/README.md#capture) for standalone scenes. For whole-viewport pictures, capture the application shell on the normal route with the managed browser. Store every picture as a task artifact. Never leave the choice pending for a capture Fleet cannot make: offer the pictures you have and label a demo shell as one. Open every original PNG at actual size and critique the first scan target, reading order, grouping, spacing, alignment, truncation, action and state visibility, focus and touch. Compare against the baseline and neighbours, fix findings and recapture. Retain a critique for each frame with its rule or trade-off. Before offering a choice, exercise the affected actions on every affected surface. Record runtime checks separately from frame comparisons, including navigation, return route, restored focus and scroll position. Label simulations and gaps. The reviewer independently checks return, focus and scroll against the pinned scope.
4. Apply the [fdesign comparison procedure](../fdesign/references/workspace.md#before-showing-a-comparison) before presenting drafts. Post the draft pictures as one decision card: `question_ask` with `choice.decision`, `choice.onSilence`, `choice.options`, `choice.optionDetails` (label, effect and `imageArtifactIds` for each option) and `choice.unsealedArtifacts`, naming each option's stored draft artifacts. Put the live observations and critique in the question text and limit the stated evidence to the comparisons and actions you verified. Never end a design run without that card; Fleet asks once for it when a run succeeded without one. A choice made with Fleet owner authority selects one option or requests changes; the card's addressee is routing, and the asking or producing run never answers its own card. A task acceptance or chat answer is insufficient. Fleet records the choice as the [owner selection](../../../docs/design-system/README.md#unsealed-owner-selection). Do not call `design_offer` or `design_capture`: the sealed offer path they serve is retired (owner decision of 2026-12-09), although the protected renderer runs.
5. After Fleet admits the production stage, transfer the selected scene, implement the approved behavior, and verify the normal app routes and states against the selected draft inputs. Material visual differences return to design. Wherever the pull request cites the design selection, name it the owner's selection of the designer's pictures, with its decision code. Check the exact PR and queue candidates and repeat the real-data walk after deployment, exercising the same actions and returns on every affected surface and checking restored focus and scroll position. A shared-component change needs a new capture and, for a material difference, a new owner decision.
