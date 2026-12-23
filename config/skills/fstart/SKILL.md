---
name: fstart
description: Find where a product is in its life cycle and which f-skill or rule comes next. Use at the start of product work, when unsure what to do next, or when the user asks fstart.
---

# fstart

Name the next step. Do not do it.

1. Read the product's contract, its open tasks, its last proposal and release. Do not ask what the repository answers.
2. Place the work on the life cycle below and say why, citing what you read.
3. Reply with the stage, the next skill or rule linked below, and one line on what it will produce.

| Stage | Signal | Next |
|---|---|---|
| Idea or new evidence | "is this worth building", no proposal page | [fpropose](../fpropose/SKILL.md) |
| Market unclear | competitors, segment or value unknown | [fmarket](../fmarket/SKILL.md) |
| Agreed change with several ways or a visible change | owner wants a decision before work | [fplan](../fplan/SKILL.md) |
| Hypothesis to test | proposal has open hypotheses | experiment tasks: [rule](https://github.com/taskqorg/specq/blob/9390ee07281dfcdf61a7ca74a5c9b1b44d3be3b6/engineering/task-planning.md#experiment-tasks) |
| Build | accepted acceptance items | [Agent workflow](https://github.com/taskqorg/specq/blob/9390ee07281dfcdf61a7ca74a5c9b1b44d3be3b6/engineering/agent-workflow.md#work-cycle) and [Testing](https://github.com/taskqorg/specq/blob/9390ee07281dfcdf61a7ca74a5c9b1b44d3be3b6/engineering/testing.md); for Fleet, [the test rule](../../../fleet.md#tests) |
| First public launch | no release to real users yet | [flaunch](../flaunch/SKILL.md) |
| Later release | product already live | [release contract](https://github.com/taskqorg/specq/blob/9390ee07281dfcdf61a7ca74a5c9b1b44d3be3b6/engineering/release-contract.md) |
| Real users | usage data exists | rerun [fpropose](../fpropose/SKILL.md) with that data |
| Bug or small fix | agreed and clear | normal task, no skill |

Rules:

- A bug or an agreed small change goes straight to a task; do not route it through a proposal.
- When two stages fit, name the earlier one.
- This is the only f-skill that starts on its own. The others start by name or when another f-skill calls them.
