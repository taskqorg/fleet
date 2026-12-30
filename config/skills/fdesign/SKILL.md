---
name: fdesign
description: Start, continue or compare a design in one authorized project and verify its usefulness before showing it.
revision: FD-entry-7
---

# fdesign

Say `fdesign revision` for a capability-only check. Report this entry's revision and stop. Skip project reads, workspace access and launches. If the Fleet entry is unavailable, report that gap.

For design work, say `Use fdesign for <task and project>`. Confirm the single project from the bound task or an explicit authorized selection. If it is unknown or ambiguous, ask which project and task to use before reading project data or starting work. Use that project's current owning specification and explicit decisions. In a Fleet Hub chat, retrieve this bundle from the authenticated Fleet Hub using `project_context {projectId, fdesign: true}` and verify its project, release and SHA-256 over the exact UTF-8 text. Report an unavailable delivery route or a mismatch before using the bundle.

In a managed PM conversation with Fleet selected for intake and no Fleet checkout binding, use the existing [project transition](../../../docs/execution-continuity.md#session-project-selection) with `session_transition {projectId: "fleet"}`. If queued, end the turn and continue intake on the Fleet-bound turn once it loads the internal workflow. Report any refusal or missing capability.

Use this entry for design work across projects. Follow the internal [project](references/PROJECT.md) and [workspace](references/workspace.md) references for scope, continuation and replay. Before showing a design, [check the scenario yourself and assess the comparison](references/workspace.md#before-showing-a-comparison). For project `fleet`, the internal [Fleet workflow](references/fleet.md) leads to Design First and its decision channel. Stay within the directing person's task, approvals and existing grants. Report the exact revision and evidence used.

Choose the transfer method within the approved scope. Follow the workspace reference to preserve the verified original, correct deviations and recheck. Escalate only unresolved material decisions through the project's existing decision channel.
