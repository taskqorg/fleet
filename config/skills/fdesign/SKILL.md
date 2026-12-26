---
name: fdesign
description: Fleet-only method for fdesign, interactive UI alternatives, owner design selection and revisions of a selected mockup. Applies to PM intake and the authorized designer. Stop at the agreed design unless implementation is explicitly in scope.
---

# fdesign

Use this skill only for a task in the Fleet project (`fleet`). Confirm the task’s project, or the selected project at PM intake, before following either role’s instructions. If the task belongs to another project or its project is unknown, stop using this skill and follow the task project’s own workflow.

## PM

Keep one project task and its source link across channels. Record the user decision, affected route, realistic data and states, constraints, owner, and stop condition. State whether the request ends at design selection or includes delivery. Record timing from intake through the first preview, revisions and owner decision. Track delivery separately.

Read catalogue with projectId and capability "design". Verify the returned capability and method. A missing, ambiguous or unrelated recommendation never authorizes an arbitrary pipeline. For Fleet UI follow the native designer attachment and admission in pm-tasks. A generic pipeline_run has no task binding for the owner's decision. Check available tools and project focus before dispatch. Reuse the authorized session and existing question on retries.

Use the [selected-design handoff](../../../docs/design-system/README.md#reproduce-a-selected-design) for task materials. For a [restoration](../../../docs/design-system/README.md#restore-an-approved-design), record the original decision, artifact link and hash before preview work. Give the worker and reviewer those pins from the originating task, alongside the manifest and retained inputs. Scope any exception to the specific difference the owner approved.

## Designer

Follow design-first-ui and the project's owner rules. Inspect the current page and shared components. Start from the approved baseline where one exists. For an open choice present two or three substantially different solutions to the same task on matching data, viewport and theme. State which operator action or comparison each improves and what becomes harder. Treat themes, device sizes and zoom as checks of each option. For a locked direction iterate on that choice alone.

Keep an interactive preview with reproducible data, state switches and a reset. Check zoom, overflow and movement during updates, including missing data and real zeroes. Review every repeated block for common labels, readable values, accessible names, consistent resource histories and stable placement. Record unavailable checks. Retain draft frames, their sources and the recipe incrementally. Download and verify them before the card or a resumed handoff. Run the selected-design handoff checker with the anonymized fixture and report gaps explicitly.

For restorations, replay the original on the same data as the revised preview, including narrow desktop with navigation open. Carry the original evidence forward even when a revised preview is selected. Show changes in visible meaning and behavior alongside layout differences.

For Live verification, follow [browser visual QA](../design-first-ui/SKILL.md#browser-for-fleet-visual-qa).
Record the measured browser zoom, trusted touch result, new-tab return state and restricted-role result
where the scenario calls for them. Mark each unavailable operation or target in the handoff.

Use one question_ask decision card with retained draft pictures following design-first-ui. Link the interactive preview when accessible to the owner. An interim preference guides revisions. Request final selection on the exact revision and verify it with design_unsealed_get. Treat silence as pending. Never manufacture approval or start implementation from a chat preference.
