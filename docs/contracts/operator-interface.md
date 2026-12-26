# Operator and architect interfaces

Workspace navigation and installation, the operator and architect workflows, shared list behavior, and visual delivery. These rules extend the [Fleet contract](../../fleet.md).

## Operator interface

The [navigation sections](../designs/fleet-ia-and-journeys.md#1-closed-information-architecture) start with Live, the Fleet dashboard. History, Conversations, Questions, Projects, Lab, Library and System follow.

The root, logo and default installed app open Live. The browser replaces old Home, Overview and Index addresses with Live, preserving query and fragment. An old Home or Overview conversation address opens that conversation. On the old list address, `question` opens that question and takes precedence over `all`, which otherwise opens Questions outside focus. The outside-focus view leaves the saved focus alone and excludes ignored projects. Explicit links take precedence over saved views. Passive wall and viewer access retain their existing restrictions. The bot's home conversation remains a Library route. Every signed-in person sees Library › Bots. The owner also sees System › People.

Chromium can install each built workspace with its Fleet name and shared icon and open its start URL standalone. Scope `/` keeps built workspace navigation in the installed window. Advertise the current workspace's manifest on direct entry, in-app navigation, Back and Forward.

Manifest requests use the current Cloudflare Access credentials. Installing grants no access and caches no authenticated API data.

[Session frames](../design-system/pages/session.md#frames) define Library bot entry and return.

- Projects and tasks: create and configure projects, describe work and set priorities.
- Execution: balance work and track progress.
- Spend: show cumulative spend on each Tasks and Projects list row, linking to its detail breakdown; a conversation shows its spend under Details only (OR-54).
- Decisions: answer questions only a person can answer. Anomalies appear passively with their owning bot. Talk to that bot to act.
- Results: inspect what was done, where to find it, what was checked and what remains; accept work under project rules.

List spend reads one batch per page from current stored execution valuations. Keep attribution, separate currencies and bases, and unknown or partial coverage visible. Update quietly in place, retaining the list and last confirmed values.

Server-backed lists show progress on first open, query changes and retries. Keep the list interactive while applying confirmed updates in place. When confirmation fails, show freshness or failure and a recovery path. See [list view behaviour](../design-system/patterns/list-view.md#loading-and-live-updates) and [read policy](../designs/fleet-data-foundation.md#live-read-policy).

## Architect interface

A web interface for a separate architect role. Configure and qualify the agents and facilities available to operators.

- Agents: manage configurations, harnesses and models.
- Skills and tools: manage available capabilities and their assignment to agents.
- Environments: prepare execution conditions.
- Resources: manage capacity, provider quotas and spending limits.
- Evaluation: test compatibility, benchmark configurations, rerun checks after changes and analyze retained history to improve projects, pipelines, skills, tools and infrastructure.
- Access: grant projects shared capabilities and connections, with quotas.

The [architect workflow](../designs/fleet-operator-app.md#architect-workflow) connects configuration, experiments, assessment and scoped recommendations.

Retain assessments as knowledge. Recommendations change only through a separate architect action.

## Visual delivery

Visible Fleet UI changes follow [OR-62 and OR-69](../design-system/owner-rules.md#rules). The full workflow has one path: the designer posts its draft pictures as a decision card, the Fleet owner chooses, and Fleet admits the writer. No GitHub check attests the choice ([design approval](../designs/fleet-delivery-pipeline.md#design-approval)).

Fleet tasks declare visual impact before the first production writer. See [visual task stages and fast-track evidence](../design-system/README.md#task-stages).

`design_review_get` reads a sealed offer of the retired sealed path. It returns `state: "absent"` and `taskId` for a visible task without one, which is the normal case. Read the owner's selection with `design_unsealed_get`. A 404 leaves the state unknown.

The designer's card offers one to five drafts and reads `Pictures taken by the designer`. A card with one draft carries its retained previews and is accepted or returned for changes. The Fleet owner answers in Web or Telegram. The chosen option's artifacts are recorded for writer admission. A waiting writer says who acts: `Waiting for design pictures from the designer`, then `Waiting for the owner to choose a design`. A successful designer run leaves the task for implementation. Cards use action labels and working evidence links.

Fleet routes the official designer to an eligible Linux executor with the Fleet checkout, Node, pnpm and managed Chromium. Those tools belong to the design role even when the project's writer tool list differs. The designer can read the bound task's design decisions, post its draft pictures as the owner's decision card, or ask about a task blocker. `design_offer` and `design_capture` stay callable, but the sealed path they serve is retired and the design procedure does not use them. The isolated preview worktree has no delivery branch or forge grant.

Designer tool discovery omits queue and handoff reads. The host agent endpoint returns `403 Operation is outside the Fleet designer grant` for either call before session binding.
