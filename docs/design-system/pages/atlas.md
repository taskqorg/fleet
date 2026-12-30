# Atlas

**Route.** `/atlas` opens in the operator AppShell. The rail lists Atlas after History. The phone bottom bar lists Atlas under More.

**Map.** Atlas keeps the latest 15 minutes of [scoped observations](../../designs/fleet-history.md#atlas) in one canvas. The overview groups by run and keeps unattributed observations in their source groups. The detail column opens a group or outcome. The phone exposes the same observations in a panel. Exact time and recorded reason are visible on the selected event. The rim remains in view on a run drilldown. The time strip and space zoom are independent. Back restores the previous selection, camera, focus and list position.

The phone keeps the map visible when selecting an event with the observations panel closed. The panel button opens the selected event. A reload in the same tab restores the unfiltered run layout for the same scoped observations and canvas size. The checkpoint holds geometry only and is used after those observations have been read.

On short viewports, including with browser zoom, the map keeps usable height, with its controls above the canvas. The route scrolls vertically to keep the timeline and source counts reachable. Group names remain available through their cells and the observations list when the canvas is crowded.

**Search.** One search covers all three sources. The input and its conditions share a frame with a visible outer focus indicator. Values come from observations already in the scoped response. Enter selects a suggestion or applies the entered text. Arrow keys move through suggestions, Escape returns, and Backspace removes the last condition from an empty field. Source and result counts can add a condition. A shared-task thread puts the task into focus within the surrounding map. A proven parent span link is visible in the sources perspective.

**Source counts.** History, Tools and Coordinator count their own observations. A source can answer with a partial window or fail to answer. The count describes the response and the time describes its latest observation. Pausing keeps that snapshot. Resuming reads the current window. An inactive route or hidden tab does not poll.

**Extending the map.** The coordinator normalizes each source before returning typed facts. `model.ts` maps the facts and contains the default semantic families. Register a family with a predicate, a grouping key and a shape name. Provide a shape with separate growth and drawing functions, and a rule that selects it for the desired facts and perspective. `createMap` accepts these registrations without a change to navigation, territory packing or the other renderers. An unfamiliar shape uses the branch renderer. The coordinator retains the first mature formation on the execution. Pipeline runs and steps use the branch. Other executions start with the seed and can specialize when their first complete observed cohort is mature. Outcomes own their text, glyph and animation independently of the run formation.

**Verification.** The selected reference package and all recorded projections are private Fleet artifacts. Replay enters at the operation boundary of a private build and freezes the recorded clock. Compare the same actions on the selected reference and candidate, then repeat on the installed build. Use a separate real-data walk for project scope, role, source availability and navigation.
