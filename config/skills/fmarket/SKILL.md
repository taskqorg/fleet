---
name: fmarket
description: Market research for a product idea - competitors, segments, beachhead segment, value proposition, value curve. Started by name or from fpropose.
disable-model-invocation: true
---

# fmarket

One skill, one order. Use it alone for market questions or from [fpropose](../fpropose/SKILL.md) step 2. Method adapted from the `competitor-analysis`, `market-segments`, `beachhead-segment`, `value-proposition` and `value-curve` skills of [phuryn/product-engineering](https://github.com/phuryn/product-engineering) (MIT); the text is specq's own.

Every figure carries its source and the date read, or "no source found". Never estimate market size, share or funding.

1. **Competitors.** Up to five direct competitors and the substitutes people use, including doing nothing. Per alternative: positioning, pricing, strengths, gaps. A vendor's own page shows positioning, not what it does. End with where to differentiate.
2. **Market segments.** Split the people who have the problem by job, context and willingness to pay. Score each segment on size, pain, reachability and fit; show the evidence for each score.
3. **Beachhead segment.** Pick the first segment while the choice is open: one that feels the pain now, can be reached cheaply, and whose success spreads to the next. Name what would reopen the choice. The owner's preference is a decision; "they will pay" is a hypothesis.
4. **Value proposition** for that segment: job, pains, gains, and how the product relieves each. Plain words the segment itself uses, quoted with link and date.
5. **Value curve** against the alternatives from step 1: 5 to 8 factors the segment cares about, each alternative scored per factor, the product's chosen emphasis and what it deliberately leaves out. Draw it as one chart with a legend.

Output: one section per step, in this order, each claim marked fact, owner constraint, inference or assumption. Return it to the caller, or save it where the repository keeps research.
