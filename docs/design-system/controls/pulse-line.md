# Pulse line

**Code.** `PulseLine` and `BlockerChip` in `packages/ui`. Demo: [book](../book/index.html#pulse-line). Board: [blocks.bl](../board/blocks.bl), masters `Pulse line` and `Blocker chip`.

**Purpose.** One line at the top of [Home](../pages/home.md) that answers "how much is in flight and what is stuck?" at a glance (principle 1, [OR-50](../owner-rules.md)).

**Anatomy.** One line in `font-size-sm`, read left to right:

1. **Counts.** Working, queued, done today: a dot in the state's tone, the count in mono and `font-weight-medium`, the word in `fg-muted`. A zero count is hidden ([OR-29](state-counters.md#rules-kept-here)).
2. **Problems.** One quiet count of every open problem (`214 problems`; `0 problems` in an empty scope), a `fg-muted` dot ([routing rule](../../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)). A reply kept from before the count existed shows no count. Then the blockers, the open problems that need a look (escalated, without an owner, or with a paused owner), under their own word with who owns them (`5 blockers · HAL0 on them`); the blockers are never shown as the count of open problems. Then loud only what no bot is fixing: one `attention-bg` pill for stuck blockers, which differs from the stuck phase that counts every stuck problem (`1 stuck blocker: Provider out of quota`, the first one named) and one `danger-bg` pill for problems without an owner, among them a duty bot's down problem (`1 problem without an owner`).
3. **Blocker chips.** Failed runs that need a look, one per cause: a `danger-bg` pill with a danger dot, the cause in words and `×N` ([OR-56](../owner-rules.md), [OR-58](../owner-rules.md)).
4. **`Problems ›`** when there are problems, else **`Live ›`**.
5. **By phase.** Last, on its own row under the label `By phase · oldest opened`, each phase that has any, in the order new, watching, working, stuck, snoozed, in review, escalated: its count, its word and the age of its oldest open problem (`150 watching · 5d`); a phase with none is hidden (OR-29). The stuck phase counts every stuck problem; the pill counts stuck blockers.

**States.**
* *Normal:* counts, no chips.
* *Blocked:* one chip per cause, newest cause first; chips that do not fit the line fold into `+K` ([OR-30](../patterns/infinite-list.md#rules-kept-here)).
* *Stale:* the counts keep their last value with the [offline marker](offline-marker.md) age.

**Behaviour.**
* A count opens [Conversations](../pages/conversations.md) with that state as the filter.
* A blocker chip opens [Live](../pages/live.md) at that host or cause; the problems count, its phases, its blockers and its pills open System › Problems ([system](../pages/system.md)), a pill at its first problem.
* Values update in place with fixed-width figures ([OR-6](../owner-rules.md)); a new chip never moves the counts ([OR-23](../owner-rules.md)).
* The line wraps as space runs out. The final link stays on one line at its full width. At phone width, chips keep the cause and fold `×N` into the tooltip.
* The line never runs past its column: a cause longer than the line ends in an ellipsis inside its chip, and the chip's tooltip holds the full cause ([OR-20](../owner-rules.md)).

**Keyboard.** Each count and chip is a link in reading order. On touch devices every problems link (the count, the blockers, the pills, the phases and `Problems ›`) is at least 44 × 44 px (any touch input or phone width).

**Accessibility.** `role="group"` named "Pulse"; each count is named "4 working"; the problems count "214 open problems", a phase "150 watching · 5 days ago" (the age is the live age primitive: it ticks without a reload and its tooltip holds the exact opening time), the blockers "5 blockers, HAL0 on them"; a chip is named "Blocker: Codex cannot start on pds18-native, 22 times".

**Do.** Keep the line on one row when it fits. **Don't.** Add arrows to show trends ([OR-7](../owner-rules.md)) or a chip per repeat.

**Used in.** [Home](../pages/home.md).
