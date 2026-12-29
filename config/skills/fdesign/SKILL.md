---
name: fdesign
description: Fleet-only method for fdesign, interactive UI alternatives, owner design selection and revisions of a selected mockup. Applies to PM intake and the authorized designer. Stop at the agreed design unless implementation is explicitly in scope.
---

# fdesign

Use this skill only for a task in the Fleet project (`fleet`). Confirm the task’s project, or the selected project at PM intake, before following either role’s instructions. If the task belongs to another project or its project is unknown, stop using this skill and follow the task project’s own workflow.

## Interaction review

Apply [row and form behaviour](../../../docs/design-system/patterns/app-shell.md#row-and-form-behaviour) before proposing variants and again before handoff. PM identifies the existing user journeys. The designer records the current and proposed route for each intent, the shared component reused, and any reason for divergence. The writer checks the same journeys against the selected revision.

Walk from a populated list through a child record, filtered subset, reset and return. For forms, compare create and edit side by side, then try quick edit, agent proposal, invalid input, save draft, reopen and cancel where available. Check keyboard focus, scroll, retained inputs, access and narrow layout. Name regressions, extra steps and untested cases. A still image cannot prove a transition. Use the page contract for labels and available views.

## PM

Keep one project task and its source link across channels. Record the user decision, affected route, realistic data and states, constraints, owner, and stop condition. State whether the request ends at design selection or includes delivery. Record timing from intake through the first preview, revisions and owner decision. Track delivery separately. Name the mandatory page context command (`node scripts/ui-context.ts live` for Live) and ask for the shared-component evidence in [consistency and zoom review](../design-first-ui/SKILL.md#consistency-and-zoom-review).

Read catalogue with projectId and capability "design". Verify the returned capability and method. A missing, ambiguous or unrelated recommendation never authorizes an arbitrary pipeline. For Fleet UI follow the native designer attachment and admission in pm-tasks. A generic pipeline_run has no task binding for the owner's decision. Check available tools and project focus before dispatch. Reuse the authorized session and existing question on retries.

Use the [selected-design handoff](../../../docs/design-system/README.md#reproduce-a-selected-design) for task materials. Name every affected block, its required states and actions, and the observations that must show text, populated data or a nonzero number. Name explicitly expected empty states. Give the designer the approved task and decisions as sources for the [required states file](../../../docs/design-system/README.md#run-the-handoff-check). For a [restoration](../../../docs/design-system/README.md#restore-an-approved-design), record the original decision, artifact link and hash before preview work. Give the worker and reviewer those pins from the originating task, alongside the manifest and retained inputs. Scope any exception to the specific difference the owner approved.

## Designer

Follow [Design-first UI intake](../design-first-ui/SKILL.md#intake) and run the page context command. Apply [OR-49 and the owner principles](../../../docs/design-system/owner-rules.md#principles-card) before drawing any repeated block. Use the [person preference contract](../../../docs/design-system/patterns/app-shell.md#person-preferences) for durable controls. For Live, read the linked layout and state contracts from the page context. Start from the approved baseline where one exists. For an open choice present two or three substantially different solutions to the same task on matching data, viewport and theme. State which operator action or comparison each improves and what becomes harder. Treat themes, device sizes and zoom as checks of each option. For a locked direction iterate on that choice alone.

Keep an interactive preview with reproducible data, state switches and a reset. Check zoom, overflow and movement during updates, including missing data and real zeroes. Retain the matched-data comparison and field and action mapping for the reviewer under [consistency and zoom review](../design-first-ui/SKILL.md#consistency-and-zoom-review). Pin the required states file from the approved scope before candidate capture. Record unavailable checks. Retain draft frames, their sources and the recipe incrementally. Download and verify them before the card or a resumed handoff. Run the selected-design handoff checker with the anonymized fixture and report gaps explicitly.

For restorations, replay the original on the same data as the revised preview, including narrow desktop with navigation open. Carry the original evidence forward even when a revised preview is selected. Show changes in visible meaning and behavior alongside layout differences.

For Live verification, follow [browser visual QA](../design-first-ui/SKILL.md#browser-for-fleet-visual-qa) and [choosing a `screenshot` mode](../design-first-ui/SKILL.md#choosing-a-screenshot-mode).
Use `{selector, full: true}` for blocks under sticky chrome or inner scrollports such as `.work-route`, compare originals on matching target, fixture, theme, width and state, and record any `partial` reason explicitly.
Record the measured browser zoom, trusted touch result, new-tab return state and restricted-role result
where the scenario calls for them. Mark each unavailable operation or target in the handoff.

Use one question_ask decision card with retained draft pictures following design-first-ui. Link the interactive preview when accessible to the owner. An interim preference guides revisions. Request final selection on the exact revision and verify it with design_unsealed_get. Treat silence as pending. Never manufacture approval or start implementation from a chat preference.

## Writer

Before collecting the candidate, verify the pinned [required states file](../../../docs/design-system/README.md#run-the-handoff-check) against the approved task. Retain it with the exact-head comparison. After republishing a corrected Fleet design draft, follow [Fleet draft design evidence](../../../docs/contracts/project-publishing.md#fleet-draft-design-evidence). Use the published head from the receipt, including after a managed rebase. Give the reviewer the exact-head comparison evidence and link any retained discrepancy diff for the authorized PR editor.
