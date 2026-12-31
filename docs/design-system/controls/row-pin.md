# Row pin

**Code.** `RowPin` in `packages/ui`, with the row class `pin-row`. Demo: [book](../book/index.html#data-list).

**Purpose.** Show that a row is pinned (OR-12) and unpin it in one click.

**Anatomy.** A pin icon button before the state icon, only on pinned rows. The row class `pin-row` adds that one leading column, so other rows do not move. The two always go together.

**Behaviour.** The pin is always visible on a pinned row and never appears on hover; an unpinned row has no pin button: Pin is in the row menu and on `p` (OR-37, owner 2026-11-26: no exceptions). A click unpins; the row leaves the Pinned group and focus follows it. In selection mode the pin toggles the row's checkbox like the rest of the row. On touch devices the column is 44 px wide.

**Accessibility.** Named "Unpin <title>" with the tooltip Unpin.

**Used in.** Tasks and the Projects catalogue.

## Rules kept here

This spec is the one source of these rules (moved here on 2026-11-26; ids are kept, [owner rules](../owner-rules.md#rules-kept-by-a-component-or-a-check) and [principles](../principles.md#rules-kept-elsewhere) list where every rule lives). An `OR` rule keeps the owner's words.

* **OR-12 Pin anywhere.** Every catalogue, list and menu lets the person pin items. Pinned items show first in that same place. The pin is an icon. A project, bot or conversation also uses its row pin to join the personal menu. The menu and each list keep their own order. Resetting the menu preserves the lists’ pins. All sections uses a pin toggle for each eligible destination and keeps its catalogue order.
