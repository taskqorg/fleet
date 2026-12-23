---
name: fpropose
description: Research an idea and propose what to build, with alternatives, segment, key screens on sample data and hypotheses. Started by name or from fstart.
disable-model-invocation: true
---

# fpropose

Research the idea, then propose what to build, interface first. The owner decides; you own the evidence. Method adapted from [phuryn/product-engineering](https://github.com/phuryn/product-engineering) `propose` (MIT); the text is specq's own.

Not for an agreed change or a bug: those go to [fplan](../fplan/SKILL.md) or a task.

1. **Read first.** The owner's material, then the product contract, any earlier proposal and decision record. Extend the existing proposal; never start a second one.
2. **Research what is missing.** Up to five alternatives people actually use, **including doing nothing** and substitutes such as spreadsheets or manual work. For market, segment and value questions call [fmarket](../fmarket/SKILL.md). Every source gets its address and the date read; a claim without one is your own.
3. **Mark each claim by kind**: observed fact, owner constraint, agent inference, unsupported assumption. An owner's preference is a decision; an owner's assertion is a hypothesis. A competitor's marketing shows positioning, not capability.
4. **Check feasibility before drawing screens**: API, platform rule, data access, cost per user.
5. **Propose.** One direction when the evidence is clear, two or three when the choice is real, each with audience, scope, what it leaves out, rough size (labelled as an estimate) and what it adds to run. Recommend one, with the reason, and name the weakest assumption that would change it.
6. **Write one proposal page** in the repository's existing place. Sections in order: research with claim kinds, alternatives, segment, value proposition and curve, recommendation, jobs map, key screens, open decisions, hypotheses. Key screens use realistic sample data labelled as such, one per key job. Clickable prototypes are built through the `design-first-ui` skill, not a new process.
7. **Ask last, and only what evidence cannot decide**, as [decision questions](https://github.com/taskqorg/specq/blob/4fbf1cf61d44900824dc6caa5ca7f23949281dcb/caveman/rules/core.md#decision-questions) on the page. Write each answer into the page at once.
8. **File experiment tasks.** After the owner accepts, file one task per hypothesis to test, each with Hypothesis, Metric or decision rule and Budget, as in [experiment tasks](https://github.com/taskqorg/specq/blob/4fbf1cf61d44900824dc6caa5ca7f23949281dcb/engineering/task-planning.md#experiment-tasks). Link the page from each.

Rerun with real usage: what people did counts as evidence; what they say they would do stays a hypothesis. Update the same page, hypothesis by hypothesis.
