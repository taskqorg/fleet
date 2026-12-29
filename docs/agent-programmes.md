# Compare the agent programmes

One instruction, `coding-worker`, serves Claude, Codex and Antigravity. [Balancing](work-allocation.md#model-classes) alone picks the programme, and only the owner changes balancing. A comparison informs him and changes nothing by itself.

## Compare on one real task

1. Take a finished task whose merged change and later faults are known. Write its text, its input files as they were before the change, and one or more shell checks as a [Lab example](designs/fleet-lab.md#use-case-registry-and-examples) (`lab_examples_add`, origin `task:<id>`). Leave the merged answer out.
2. Create one experiment (`lab_experiment_create`) on pipeline `coding-task` with three variants. Each variant overrides only `account` (a subscription of that programme) and `host` (the same for all). Name no `profile` and no `model`: `model` alone selects the first programme of the class. Only full access may set these overrides. Give `goal` and `hypothesis`: `launch` refuses an experiment without them.
3. Use a host where all three programmes are ready. One run per programme shows how each copes; it does not rank them.
4. Judge without the authors. Save the answers as `A`, `B` and `C` in random order, remove every word that names an author, and keep the key and any earlier verdict out of the judge's text. Ask two judges, one Claude and one Codex, each with new letters. Give them the task, the three answers and the start commit as attachments and text; forbid later commits, tasks, the tracker and other results, and afterwards read their tool calls for it. Each judge counts confirmed, invented and missed faults with evidence. Open the key when both have answered. A judge also judges its own programme.
5. Read the time of the agent run (`execution`), not of the trial, which includes waiting, and the price (`execution_spend`). Tokens are not comparable across programmes: Claude's input count leaves out cached input.
6. Write the decision on the experiment (`lab_experiment_decide`) and update the cards below with the date and the run IDs.

Not built: a trial that starts from an old commit (`fixture` is stored and not read), and a check that builds the repository. For such a task start three conversations on `coding-worker` with the subscription and host pinned, and name the old commit in the text. The other comparisons of 26 and 29 December ran this way.

The Lab form above ran with all three programmes on 29 December 2026 (E-FLT-86, a small self-contained repair taken from T-FLT-1425). The first attempt was refused with `authority_denied` before any agent started, because the pipeline demanded GitLab from every project; [#3314](https://github.com/taskqorg/fleet/pull/3314) repaired this, and the retry passed. Eleven earlier experiments on `coding-task` ran on 21 and 22 November with Codex and Claude only.

## Cards

The code task (T-FLT-1433): short host checks reserve no memory, and a question to the owner about host access closes once the project is ready. The marks for design faults: *real* is visible and a user loses something by it; *weak* is a matter of taste or depends on a meaning that the picture does not show; *wrong* is not in the picture.

Source: 17 runs of 26 December and 10 of 29 December 2026 on host `windows`, all on `coding-worker`, one case each. Each cell names its run by the first eight characters of the execution ID; the time is the run's own, the price is Fleet's list price for work that a subscription covered. A pair such as 18/20 gives the counts of the two judges, Claude first: a subagent of a coordinator session, which has no Fleet run, then Codex (`f95ca762` for the code, `ed272fba` for the pictures). Sizes are lines of code without documents. "Second attempt" means that the same programme had run the case before. Where it runs: `coding-worker` runs that succeeded from 22 to 29 December.

| | Claude (`sonnet`) | Codex (`gpt-6.2-sol`, medium) | Antigravity (`gemini-4-neon-medium`) |
|---|---|---|---|
| Code, the change of T-FLT-1433, judged blind | Third for both judges. Smallest change (+13/−5); an open question can stay in two cases, and the document that describes the question was not updated; made five read-only queries to the production database, three were refused; 374 s, $1.17 (`72ae63c8`) | Second for both. +16/−4; an open question can stay in one case; 361 s, $0.92 (`5a882af8`), second attempt | First for both. Largest change (+42/−12), the only one that closes every open question; 420 s, $1.53 (`3c980c2c`) |
| Design faults from four pictures, judged blind | First for both judges. 18/18 real, 2/4 weak, 0/1 wrong; 34 s, $0.23 (`95d36a41`) | Third/second. 13/15 real, none weak or wrong; 28 s, $0.07 (`4d7f5d44`) | Second/third. 16/20 real, 7/12 weak, 0 (one false detail)/1 wrong; 112 s, $0.36 (`8e22aecc`) |
| Review of two changes: the access recipe `r_os_user` with one known fault (repaired later by T-FLT-1425), and the query `BotNativeWorkspaceSession` (T-FLT-1434) | Missed the known fault, named other real ones. Second change: CHANGES NEEDED, two speed faults, result unchanged. The first (`OFFSET 0` makes every run of the conversation be read) was not measured. The second came from our text, which called the index `event_type` a column. 62 s, $0.27 (`cee12bf8`) | Found the known fault. Second change: PASS; 50 s, $0.07 (`cd309edd`) | Missed the known fault, named other real ones. Second change: PASS; 123 s, $0.37 (`592befa3`), second attempt after 145 s (`c002832f`) |
| Review of one clean change (last commit of #1877, T-FLT-816) | PASS, no invented fault; says that it judged the text only; 17 s, $0.19 (`3cc3ceee`) | PASS, no invented fault; 18 s, $0.06 (`182c1fa1`) | PASS, no invented fault; 70 s, $0.28 (`dcffd124`) |
| Small repair of one script, four checks (E-FLT-86) | 4/4; 52 s, $0.30 (`0209fa4e`) | 4/4; 102 s, $0.13 (`ec18dce9`) | 4/4; 122 s, $0.46 (`7fa38a67`) |
| Diagnosis | Exact; 36 s, $0.41 (`66fddaec`), second attempt after 78 s (`bc08bcd4`, read-only) | Exact; 69 s, $0.21 (`42ce6b8f`), read-only | Exact; 93 s, $0.42 (`9449782e`) |
| Conversation with a picture | Good; 33 s, $0.18 (`9504c73f`) | Good; 19 s, $0.05 (`f2bb7405`) | Good; 32 s, $0.16 (`54a09058`) |
| Design of one screen | Renders at both sizes; 140 s, $0.87 (`44b365a6`). Alex chose this draft on 26 December from three without names, after the coordinator, itself Claude, had recommended it | Renders at both sizes; 301 s, $0.51 (`47a4d680`) | Renders at both sizes; 320 s, $1.16 (`808855d3`) |
| Errs | Missed the known fault in the review; left a document behind the code | Names few points: missed 9/12 real design faults | Many weak points and some risky repairs; missed the known fault in the review |
| Lacks | No shell in a read-only conversation | Nothing recorded in these cases | Runs no command in a read-only conversation. After a refused action Fleet has to send it on (T-FLT-1442) |
| Where it runs | `pds18-native`, `windows`, `owner-mac` | `pds18-native`, `windows`, `owner-mac` | mostly `windows`; also `owner-mac`, `pds18-native` |

The second change of the first review does not count as a clean one: the query was removed on 29 December (7ba4766a8), and Claude's first objection was never measured. In the review of the clean change no programme called a tool; each judged the text alone.

The Codex code case was first started with a shortened commit ID (`78209566`, 33 s).

A full cycle from task to installed change is proven for Codex (T-FLT-1649) and Antigravity (T-FLT-1648).

## Limits

- One case each: a tendency, not a rank. The models differ in strength, so this compares these models, not the programmes alone. The load of the host was not measured, and the three runs of E-FLT-86 overlapped on it.
- The judges agree on the order for code and on first place for the pictures. They differ on weight: for the same open question the Claude judge says "minor", the Codex judge "blocks".
- Each judge also judged its own programme. The orders differ in one place only, Codex against Antigravity on the pictures, and there the Codex judge puts Codex higher.
- The three code runs did not start on the same day (26 and 29 December).

## Design checks from pictures (card FLT-15)

Each programme can check a design from pictures alone. None finds everything, and the judges differ on who finds most: the Claude judge counted 18 of 22 real faults for Claude, the Codex judge 20 of 27 for Antigravity. All three together found 25 of those 27. Only Claude saw the one that both judges single out: the reason of a failure is buried at the bottom of a page. Codex gave the cleanest list, Antigravity the longest. The judges knew only the pictures, so some of the "real" faults are intended by the [design system](design-system/README.md); the one who repairs checks each against it.

Not compared: a whole loop (build, picture, review, repair), more than one round, and interaction or motion.
