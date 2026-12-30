---
name: code-review
description: Code review for Fleet workers and read-only reviewers, using the exact branch candidate or the staged materials supplied by the caller.
---

# Code review

[Review](https://github.com/taskqorg/specq/blob/c452ba0005b3924aebe2d708cb07da9c7b04e5d0/engineering/review.md#review) in specq owns the rule: one full search, then only a closing check; only shown harm blocks; "good enough" ends it. This skill says how that runs in Fleet. A reviewer follows the read-only workflow, a writer the publishing worker workflow.

## Read-only workflow

1. Read the task text with any narrowed scope, the staged inputs, the change, the [contracts](#contracts-the-reviewer-checks) and the check results. Use the literal input directory from the launch context. Say what is missing and which claims stay unverified.
2. Confirm the head: `git rev-parse HEAD` is the pushed head the writer named. Without a shell, a `Change under review` section in the launch context confirms the head and names the staged diff: read that file first, then the changed files. Without that section, read the files the writer listed and say that head and diff were not confirmed. At another commit, say so and do not give `Pass`.
3. Review.
   - Which one it is: a closing check only if an earlier review searched this change, otherwise a first review. An earlier report about another pull request, or one that could not confirm its head, searched nothing here. Fleet lists the earlier reviews of the task in the launch context, with each report it could fetch and the difference since that head when both belong to the same pull request.
   - **First review**: search the whole of `origin/<base>...HEAD` once, within the task's scope, and report everything in one report. When a much smaller form would do the same, say so in one line and name it.
   - **Closing check**: check whether each open blocking finding is closed and whether the repair brought in new harm. Read the difference since the review that searched or last checked the change; when Fleet names none, use Git or the delta patch from the caller. Do not search the change again. Serious harm you notice by chance still counts.
4. Write the report under [Findings and verdict](#findings-and-verdict) and return it in the final reply, in the caller's requested format. Fleet stores the reply. If separate retention is requested and `artifact_save` is granted, pass inline `text`, `name` and `media_type`.
5. When the `review_run` tool is available, it runs a shell command on the head under review in a closed copy without network. Go only: `cd <module folder> && go test ./<package> -run <name>`, with no pipe after `go test`: the exit code would be that of the last program. Check with it a claim that a command can check, and cite the command and its result. You may write a test into the copy; it never reaches the checkout. The answer `not run`, or a test that fails only because a program such as Node is missing in the copy, is never a finding: report the claim as not verified. Nothing obliges you to run anything.

Keep the worktree and `$TMPDIR` read-only. Outside the `review_run` copy, write no scratch or report files and use no shell here-documents, which can create temporary files. File changes and publication belong to the writer.

## Rules

- **Never** run nested `codex review` or sub-harness CLIs inside a managed Fleet sandbox (`Operation not permitted`, and no Fleet artifact provenance).
- A report attests only to the exact 40-character lowercase head it names.
- The required `code-review` check needs an independent reviewer. Fleet refuses `record_code_review` with an artifact from the writer's session. Never `message_send` another agent's or bot's session (`403: Session belongs to another agent`), open an unaddressed operator question via `question_ask`, or include raw commit SHAs or raw UUIDs in question text (`OR-38`; use entity codes such as `T-...`, `C-...`, `R-...`).
- For an unpublished rebase review, the writer follows [reviewRecovery bundle preparation](../../../docs/contracts/project-publishing.md): keep a transport-only bundle optional unless the task requires it, and confirm stored identity, digest, size and candidate HEAD before starting the reviewer. A pending or unverified bundle cannot be handed off.

For Fleet visual work, check normal routes and semantic changes that affect copy, visibility, ordering or actions, including server-derived behavior. Under [Design first](../../../docs/design-system/README.md#design-first), cite the owner selection, exact candidate, affected scopes and matching evidence in the report. List questions about impact outside the required scope for the PM.

For selected designs, complete the [paired comparison procedure](../../../docs/design-system/README.md#run-the-handoff-check). Before a Pass, record the side-by-side result for each required changed-area pair and the consumed fixture evidence for populated states. Required gaps inside that scope block ready under the handoff contract.

## Findings and verdict

A finding blocks only when it shows harm: lost work or data, access for the wrong party, lost money, a stop of Fleet, a false call to the owner, or the main goal of the task not reached. State:

- which harm it is, and what happens today without the change;
- the ordinary step or stored record that triggers it; for access and irreversible loss a rare case is enough;
- the proof: the command, input and observed output, or the exact line;
- the broken rule and the other entry points, states and inputs you know that break it.

The main goal is what the owner asked for; an extra sentence that a coordinator or agent added to the task is no ground to block. "Main goal not reached" means that the ordinary case of it does not work on this head, and the report shows it. A rare path that is not covered or checked is a named gap under a `Pass`, unless it shows one of the other harms or something the shared rule's "What blocks" names, such as a dropped accepted item or a narrowed owner request. A rare case the owner did not ask for is answered by removing its cause or by "not checked"; otherwise only access, money and lost data justify new code for it. Everything under "What blocks" in the [shared rule](https://github.com/taskqorg/specq/blob/c452ba0005b3924aebe2d708cb07da9c7b04e5d0/engineering/review.md#what-blocks) blocks, also an unapproved change to a rule the owner decided or to its protection, such as a raised number in `tests/limits.txt` or a weaker design rule S12 ([the test rule](../../../fleet.md#tests)). For each new condition on stored or reported data, name in the report the file and line that writes the value, also when the writer has named one.

Everything else, a suspicion from reading included, is a remark: one line for the pull request, no push.

Write each finding as one plain line with no Markdown list marker or code fence, its evidence below it:

```text
F<number> [<level>] <clause>: <text>
```

The level is `code`, `brief-design` (a challenge to the brief, its premise or the design) or `neighbouring-subsystem` (owned outside the task's scope); only `code` can block. The clause is `task text L<number>` or `path#section-anchor`, or `-` when none applies; a blocking finding and a `brief-design` finding always name one. Number from `F1`; a closing check keeps the old numbers and continues after the highest. It first says what became of every earlier blocking finding, one plain line each:

```text
F<number> closed
F<number> not fixed: <what still fails>
F<number> new case: <the place or input>
```

`not fixed`: the scenario of the finding still fails. `new case`: the scenario works, but the repair itself brings the same harm at another place or by another input. Code the repair did not touch is no new case. Both stay open under their number, and Fleet records the marks. Ask to cut out what brought new harm, not to finish it.

Start the report with a `head_sha: <40-character head SHA>` line, then a `## Verdict` section whose first line is `Pass` or `Fail: <reason>`. The reason names the blocking findings and their clauses. Fleet sets the `code-review` check only from a report in this form that names the exact head and passes. Name known gaps under a `Pass`.

## Depth levels

- `quick`: obvious bugs, compile and type issues, `git diff --check`, and the results of the checks that ran.
- `medium` (default): the full diff on task fit and implementation quality, the ordinary paths and their evidence, and access, money and data loss also in rare cases. A missing test is not a finding.
- `thorough`: also cross-module invariants, concurrency, security boundaries, recovery paths and documentation contracts.

## Contracts the reviewer checks

For an enrolled fplan task, load the `fplan_get` input schema before the first call. In direct Claude, use `ToolSearch` with `query: "select:mcp__fleet__fplan_get"`. In Code Mode, read its entry from `fleet.$tools()`. With the schema loaded, call `fplan_get` with the bound task UUID from the launch brief as `taskId` before checking reports. If the schema or bound UUID is unavailable, report the missing input and leave agreement verification unverified. Apply the [shared outcome verification rule](https://github.com/taskqorg/specq/blob/c452ba0005b3924aebe2d708cb07da9c7b04e5d0/engineering/task-planning.md#verify-the-outcome). Use the accepted IDs and current criteria, including the separate goal. Record each observed verification with its applicable version and evidence link through `fplan_apply` when authorized.

1. What the owner asked for: the quoted owner text, the task's acceptance items and any agreement round linked there.
2. The repository instructions: `AGENTS.md`, `fleet.md`, the `README.md` contracts along the changed paths, and the specq pages they cite at the pinned commit (`$FLEET_INPUT_DIR/context-sources/` when present).
3. The open blocking findings of the earlier reports.

A departure from them blocks only under [Findings and verdict](#findings-and-verdict).

## Publishing worker workflow

Only the independent reviewer's stored artifact sets the `code-review` check through `project-publishing` `record_code_review`.

1. **Check your own change once, before the first push**
   - Fetch the base when Git network access is available (`git fetch origin <base>`, or `project-forge` `delivery` with action `fetch` and the branch when Git has no login). Verify clean status, exact head, merge base, `git diff --check origin/<base>...HEAD` and the commit list.
   - Read the whole diff and the relevant callers and contracts as a reviewer would, and fix what would block. Do not widen the scope.
   - Try each new condition on real stored records, and a change whose harm cannot be undone on a copy. What you cannot produce is "not proven live": say so in the pull request, with the other known gaps.
   - A saved self-check is optional. Keep the file in a gitignored path (for example `output/code-review-<shortsha>.md`) and store it with `artifact_save`; it does not set the check.

2. **Push the draft**
   - `project-publishing` `publish_draft` (or compatibility alias `project-forge`, when granted) with `requestId`, `title`, `body`, and `expectedHeadSha` pushes the branch and opens or updates the draft PR/MR. On an existing PR it does not rewrite the body. The reviewer works from another checkout, possibly on another host, so it can only see a pushed head.

3. **Request the independent review of the pushed head**
   - Start a reviewer with `session_start` (`role: "reviewer"`, a stable `requestId`, `reviewHeadSha`: the exact 40-character pushed head, `reviewBranch`: your branch). Name the task with any narrowed scope, PR, branch and base, and ask for a report under [Findings and verdict](#findings-and-verdict).
   - **First review**: list the changed files (`git diff --stat origin/<base>...HEAD`) and ask for one full search.
   - **Later reviews**: start a new reviewer for each new head; a review conversation keeps the checkout it started with. Ask for a closing check and say what you changed for each blocking finding. Name the last reviewed head. Fleet gives the reviewer the earlier reports and the differences it can confirm; after a push outside `publish_draft`, also pass the delta patch (`git diff <prev_head>..HEAD`).
   - End the turn. The result (`Review result stored as <artifactId>`) arrives as a message that starts your next run; read it there with `artifact_get`.

4. **Act on the result**
   - **Remarks (on `Pass` and `Fail`)**: one line each in the PR description via an authorized PR-update tool, else in the delivery summary. Never push a commit for them.
   - **`Fail`**: close the blocking findings as the result message states, push with `publish_draft` and request the closing check. For Fleet, a new test only under [the test rule](../../../fleet.md#tests). Failed reviews never stop the series; a start is refused only while the task waits for a [replan](../../../docs/designs/fleet-delivery-pipeline.md#review-rounds-are-bounded): then end the turn.
   - **An unsupported verdict**: when a `Fail` names no blocking finding with shown harm, rests only on a missed main goal without showing that the ordinary case fails or that something named under "What blocks" is broken, or Fleet calls the verdict unreadable, ask for a corrected verdict on the same head.

5. **Record and finish via `project-publishing`**
   - `record_code_review` with `requestId`, `expectedHeadSha` (40-char lowercase SHA), `artifactId` (the independent reviewer's stored artifact ID for that head), and single-line `description` (`<= 140` bytes, e.g. `"medium, 0 findings fixed"`).
   - `mark_ready` with `requestId` and `expectedHeadSha` to mark the PR/MR ready for review. In Fleet's own repository, add `releaseNow: "P-123"` only when the change repairs that open Problem, the Problem is older than your work, and the repair cannot wait: its merge is then released at once.
   - `request_merge` with `requestId` and `expectedHeadSha` to enable auto-merge / merge-when-pipeline-succeeds / enter the merge queue (when `integration.autoMerge` is granted). A run that works for a bot asks nobody for this and calls it once `status` shows the required checks of that head green.
   - Without that grant, wait in your turn until `status` shows the checks of that head green, because nobody asks later for you. Then call `approval_ask` (`action: "live-deploy"`, `version`: that head) instead. The owner's yes makes Fleet merge it. After "Not now", leave the change open and ask again only for a new head.
   - `status` to confirm `isDraft: false`, `code-review` success on `headSha`, and active auto-merge or merge queue state.
   - Use the granted provider connection for other repository facts and `ci_logs` for a failed job on the bound live head. If the managed run lacks a required operation or grant, report its scope and reason. Host CLI login, authenticated shell forge calls and shell pushes are outside this delivery path.
