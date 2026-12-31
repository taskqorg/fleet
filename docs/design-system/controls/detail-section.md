# Detail section and key rows

**Code.** `DetailSection`, `KvRow`.

**Purpose.** Stacks the areas of an object's detail without tabs, so everything is visible at once (C3, [D11](../decisions.md)).

**Anatomy.**
* Section: a small muted heading over rows, separated by a hairline; an optional `action` (an icon button such as Edit) at the right end of the heading line.
* Key row: icon, bold name, muted meta, and an optional right-aligned value (a number, an age chip, a state).

For a [status line](status-states.md#status-line), the value stays at the end of the same key row. Its alignment is scoped to that row.

**Used in.** Host detail (environments, account users, harnesses, store and tunnel); a project's Setup (with Edit).

## Board

Masters `Detail section` and `Key row` on [blocks.bl](../board/blocks.bl), board *Sections*. Key row text names: `name`, `meta`, `value`; the icon is a registry icon ([OR-1](../owner-rules.md)).
