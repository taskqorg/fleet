# Empty, loading, error and stale states

**Code.** `Skeleton`, `Empty`, `ErrorBanner`, `Stale` in `packages/ui`. Demo: [book](../book/index.html).

**Purpose.** One look for the moments when a list or area has nothing, is loading, failed or is out of date ([principles §8](../principles.md#8-empty-loading-and-error)).

**Loading.** First load: skeleton rows at the real row height, `neutral-bg` bars, no shimmer when reduced motion is set. Later loads: keep data, dim to 60 % opacity only if the wait exceeds 300 ms.

**Empty.** Centred in the area, `fg-muted`: one sentence for why, one action. Kinds: *filtered empty* ("No tasks match these filters." + Clear filters); *first use* ("No results yet. Results appear when an execution stores one."); *all clear* ("Nothing is waiting for you.").

**Error.** Inline banner at the top of the affected area: `danger-fg` icon and text "Host list did not update: timeout after 10 s", "Retry" button only when the caller supplies a retry callback; a read-only error has no action. Existing data stays below. Whole-page errors only when nothing can be shown.

**Stale.** When data is older than the expected refresh, a `fg-muted` note "Updated 6 min ago" with "Refresh" appears in the area header; values from unconfirmed sources use the observation overlay of the [state badge](state-badge.md).

**Accessibility.** Errors use `role="alert"` once; loading areas set `aria-busy="true"`.

**Do.** Keep the layout during loading. **Don't.** Show spinners over empty pages or blank tables without explanation.

**Used in.** Every list and panel.

## Status line

**Code.** `StatusMarker` and `MarkedStatus` in `packages/ui` (`src/controls/status-line.tsx`).

A status line is an icon plus the words that say a fault or a status reason, in a row, banner or card. It has one marker: one icon that never shrinks, centred on the first text line; wrapped text continues under the text, never under the icon. A second sign of the same outcome (a dot, a stage chip, a coloured side bar) is not drawn beside it. The accessible name still says the state.

**Error glyph.** An error status line (banner, list, card and field errors, a failed event, a failed delivery row, a failure problem row) uses `triangle-alert`. A warning problem row uses `circle-alert`, so the two severities differ without colour. A Live Just now operation keeps its `triangle-alert` in the axis slot, and the neutral axis breaks around it; the chosen row is marked by its background and keyboard focus by a ring.

**Used by.** `ErrorBanner`, `ListEnd`, entity card error, code editor problems, command preview, `ProblemRow`, `LiveRow` (failed events and delivery), In work stall reason and Queued/Paused chip, alert `KvRow` icons and `KvRow status` (the Definitions compatibility checked / failed / not checked rows), host pressure, daily summary, public limits freshness, external agent tool state.

**Not a status line.** Buttons and navigation, independent signals (the task lifecycle dot beside a stall reason, the time warning), state vocabulary badges (`StateBadge`, `StageChip`, [state badge](state-badge.md)), counters and counts, one-line chips (offline marker, run stalled), type icons, charts. These keep their own rules.

**Guard.** `packages/ui/scripts/design-sources.mjs` (CI `app` job) fails a bare `<Icon>` as the first child of the error banner, list error, card error, problem line or problem row, and a failure glyph passed as a `KvRow` type icon.

## Rules kept here

This spec is the one source of these rules (moved here on 2026-11-26; ids are kept, [owner rules](../owner-rules.md#rules-kept-by-a-component-or-a-check) and [principles](../principles.md#rules-kept-elsewhere) list where every rule lives). An `OR` rule keeps the owner's words.

* **UR-34.** The first load keeps the layout and shows skeletons in the real row or card size; later loads keep the old data visible. *Check:* Browser: with a slowed network, layout shift on load is below 0.1.
* **UR-36.** An error says what failed, keeps the data already shown, offers retry, and marks only the affected area. *Check:* Browser: block one read with a route rule, expect a retry in that area and the rest intact.
