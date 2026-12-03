# Share bar

**Code.** `ShareBar` in `packages/ui` (`src/charts.tsx`). Demo: the Delivery mockup variants.

**Purpose.** Shows one whole split into parts with the size of each part: where the time of a pull request goes (PR checks, Queue, Release, Install) over the chosen range or the picked day.

**Anatomy.** An optional title; a bar `size-badge` tall with segments in `data-1..4` separated by a 2 px gap; the value of a segment inside it in `data-N-ink` when the segment holds at least 9 % of the whole; under the bar a legend with every part, its value and its share, and an optional note saying what the figures are ("mean per pull request, 76 of 389 measured").

**Figures.** Parts must add up to the whole they split. For durations use the mean per pull request over the pull requests with every part measured, so the parts add up to their mean open-to-installed. Never stack medians.

**Behaviour.** Hover a segment for its value, share and any detail the caller adds (for example the stage's P50). Interactive segments and their legend entries can also open their source or highlight related rows.

**Accessibility.** `role="img"` with a name that reads every part, value and share; the legend is always visible, so colour is never the only key. Interactive bars group named buttons. The legend provides touch targets.

**Do.** Keep the part order and tones fixed (pipeline order). **Don't.** Use it for a fill against capacity; that is the [fill bar](fill-bar.md).

**Used in.** [Delivery](../pages/delivery.md) Pace and [Balancing](../pages/system.md#balancing) host slot allocation.

## Board

Master `Share bar` on [blocks.bl](../board/blocks.bl), board *Data*: `normal`, and `partial` (built: `ShareBar` `partial`), where the segments are hollow outlines because not every part was measured; the note says how many were, and the qualifier detail is in the tooltip ([OR-59](../owner-rules.md)). Text names: `legend`, `note`.
