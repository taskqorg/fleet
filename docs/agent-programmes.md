# Compare the agent programmes

One instruction, `coding-worker`, serves Claude, Codex and Antigravity. [Balancing](work-allocation.md#model-classes) alone picks the programme, and only the owner changes balancing. A comparison informs him and changes nothing by itself.

## Compare on one real task

1. Take a finished task whose merged change and later faults are known. Write its text, its input files as they were before the change, and one or more shell checks as a [Lab example](designs/fleet-lab.md#use-case-registry-and-examples) (`lab_examples_add`, origin `task:<id>`). Leave the merged answer out.
2. Create one experiment (`lab_experiment_create`) on pipeline `coding-task` with three variants. Each variant overrides only `account` (a subscription of that programme) and `host` (the same for all). Name no `profile` and no `model`: `model` alone selects the first programme of the class. Only full access may set these overrides.
3. Use a host where all three programmes are ready. One run per programme shows how each copes; it does not rank them.
4. Read the answers without their authors. Count confirmed faults, invented faults and missed known faults. Read the time of the agent run, not of the trial, which includes waiting. Tokens are not comparable across programmes: Claude's input count leaves out cached input.
5. Write the decision on the experiment (`lab_experiment_decide`) and update the cards below with the date and the run IDs.

Not built: a trial that starts from an old commit (`fixture` is stored and not read), and a check that builds the repository. For such a task start three conversations on `coding-worker` with the subscription and host pinned, and name the old commit in the text. The comparison of 26 December ran this way. The Lab form above follows from the code and has not run yet.

## Cards

Source: 14 runs of 26 December 2026 on host `windows`, all on `coding-worker`, one case each. The times are agent run times from the execution records. Where it runs: `coding-worker` runs that succeeded from 22 to 29 December.

| | Claude (`sonnet`) | Codex (`gpt-6.2-sol`, medium) | Antigravity (`gemini-4-neon-medium`) |
|---|---|---|---|
| Code, one merged change | Same solution as the merged one, after a small repair; about 6 min | Same solution; 6 min | Same solution, tests passed; 7 min |
| Review with one known fault | Missed it, named other real ones; 62 s | Found it; 50 s | Missed it, named other real ones; 123 s |
| Diagnosis | Exact; 36 s | Exact; 69 s | Exact; 93 s |
| Conversation with a picture | Good; 33 s | Good; 19 s | Good; 32 s |
| Design of one screen | Renders at both sizes; 140 s | Renders at both sizes; 301 s | Renders at both sizes; 320 s |
| Lacks | No shell in a read-only conversation | Nothing recorded in these cases | Runs no command in a read-only conversation. After a refused action Fleet has to send it on (T-FLT-1442) |
| Where it runs | `pds18-native`, `windows`, `owner-mac` | `pds18-native`, `windows`, `owner-mac` | mostly `windows`; also `owner-mac`, `pds18-native` |

A full cycle from task to installed change is proven for Codex (T-FLT-1649) and Antigravity (T-FLT-1648).

## Open cases

- **Design checks from pictures** (card FLT-15), not done: which programme finds the most real design faults from screenshots alone. Give all three the same screenshots with known faults, hide the author and any target score, and count found, missed and invented faults.
