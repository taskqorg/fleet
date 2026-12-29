# Status pill

**Code.** `StatusPill` in `packages/ui` (`src/controls/status-pill.tsx`); Live places the pill beside the intake history. Demo: [book](../book/index.html#status-pill). Board: [blocks.bl](../board/blocks.bl), master `Status pill`.

**Purpose.** The fleet's state in words, the first thing read on [Live](../pages/live.md): all is well, or the first problem (principle 1).

**Anatomy.** A `radius-pill` capsule, height `size-chip`: a dot and the text in `font-size-sm`, `font-weight-medium`, in the state's tone on its `-bg` fill. A text that wraps in Live keeps corners of half `size-chip`, and a long reason gives only its first sentence; the whole text stands in the stalled list.

**States.**

| State | Tone | Text |
|---|---|---|
| Working | success | "Operational" in compact Live and "All systems working" in wall mode |
| Stalled | attention | "N tasks stalled"; shown only when no host or failure problem leads; a click opens the stalled list (In work). "All systems working" needs a confirmed zero stalled tasks; a failed stall read or one kept offline reads "N tasks stalled, not confirmed" or "Stalled tasks not confirmed" in the same tone |
| Problem | danger | the first problem in words, with no stalled-task count and no "more" ([OR-56](../owner-rules.md)); Live counts tasks and hosts on the [line under it](../pages/live.md#task-and-host-diagnostics) |
| Connecting | neutral | "Connecting…" while the first read loads |
| Unknown | neutral | "Host status unconfirmed" opens Hosts in normal Live |
| Stale | neutral | "Last update 2m ago" ([offline marker](offline-marker.md)) |

**Behaviour.**
* A click on the problem pill opens the failing host or cause; in wall mode it opens nothing.
* It changes tone in place; its width follows the text, and nothing after it moves ([OR-23](../owner-rules.md)): the status bar reserves the space.
* Recovery fades the danger tone within one update.

**Accessibility.** `role="status"` with polite announcements; the text is always visible, so colour is never the only signal.

**Do.** Name the cause in words. **Don't.** Show a count alone or an icon alone.

**Used in.** [Live](../pages/live.md) status bar.

## Status bar

The top line of [Live](../pages/live.md), master `Status bar` on [blocks.bl](../board/blocks.bl): the product mark, the status pill, then on the right the focus ([OR-34](focus-control.md#rules-kept-here)) and the clock in mono. Its variants follow the pill: `working` and `problem`. In wall mode it is the only chrome.
