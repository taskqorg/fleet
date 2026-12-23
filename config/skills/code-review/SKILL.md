---
name: code-review
description: Code review for Fleet workers and read-only reviewers, using the exact branch candidate or the staged materials supplied by the caller.
---

# Code review

Use the workflow that matches the invocation's tools and authority. Apply the review levels and both axes of review in either workflow.

## Read-only workflow

1. Use the granted file-reading and search tools to inspect the supplied task, staged inputs and changes, relevant contracts, and retained check results. Use the literal input directory from Fleet launch context when reviewing staged materials.
2. For whole-branch delivery review, inspect the caller-supplied diff, exact head, base, task text (including any narrowed scope written into it), and check evidence. State which inputs or results are missing and which claims remain unverified. For a delivery review, your checkout starts at the writer's pushed head (the writer names it with `session_start` `reviewHeadSha`): confirm `git rev-parse HEAD` is that head and review `origin/<base>...HEAD` there on round 1 (on later rounds, check only the open numbered findings from earlier rounds plus the diff since the last reviewed head). A reviewer without a shell (only file-reading and search tools) cannot run `git diff`. When its launch context has a `Change under review` section, Fleet has checked the head and staged the full diff: read that file first, then the changed files in the checkout. Without that section, read the changed files the writer listed and say that the head and the diff were not confirmed. On later rounds, a reviewer without a shell also inspects the caller-supplied delta patch (`git diff <prev_head>..HEAD`) to see which lines changed since the last reviewed head. If the checkout is at another commit, say so and do not give `Pass`.
   - Check the head against the [contracts](#contracts-the-reviewer-checks): task acceptance items, repository instructions (`AGENTS.md`, `fleet.md`, cited specq pages) and current open blocking findings from the latest report.
   - **Round 1**: perform a full review of `origin/<base>...HEAD` within the stated or narrowed task scope. Report a numbered findings list using [Findings and verdict](#findings-and-verdict).
   - **Later rounds (round 2+)**: check only open numbered findings from earlier rounds plus the diff since the last reviewed head (`<prev_head>..HEAD`). Only unfixed blocking findings from earlier rounds and blocking defects introduced by that diff can fail the round. Keep unrelated parts of the branch and wider scope outside the review.
   - Start the report with a `head_sha: <40-character head SHA>` line, then a `## Verdict` section whose first line is `Pass` or `Fail: <reason>`. Fleet sets the `code-review` check only from a report in this form that names the exact head and passes. For a staged implementation review, inspect the supplied files against the task and report the scope you could verify.
3. Return findings and the verdict in the final reply, using the caller's requested format. For `review-reply`, Fleet validates and retains the JSON reply and Markdown report. If separate retention is requested and `artifact_save` is granted, pass inline `text`, `name`, and `media_type`. File changes and publication belong to the publishing worker, and so do checks that require executing the candidate, except those that `review_run` can do.
4. When the `review_run` tool is available, it runs a shell command on the head under review in a closed copy without network. Go only: `cd <module folder> && go test ./<package> -run <name>`. Check with it a claim of the author that a command can check, and cite the command and its result. You may write a test into the copy; it never reaches the checkout. The answer `not run` names a reason of the host and is never a finding, and neither is a test that fails only because a program such as Node is missing in the copy: report the claim as not verified. Nothing obliges you to run anything.

Keep the worktree and `$TMPDIR` read-only. Outside the `review_run` copy, avoid writing scratch or report files and using shell here-documents, which can create temporary files.

## Rules

- **Never** run nested `codex review` or sub-harness CLIs inside a managed Fleet sandbox (`Operation not permitted` in sandboxed executions and no Fleet artifact provenance).
- Anchor every delivery review report to the exact 40-character lowercase `HEAD` commit SHA. Any later commit invalidates prior review evidence and requires a fresh review and artifact for the new head.
- The required `code-review` check needs an independent reviewer. A publishing worker's own review is a self-check: Fleet refuses `record_code_review` with an artifact from the writer's session. The worker starts the project's `reviewer` role with `session_start` (role `reviewer`, `reviewHeadSha`, `reviewBranch`) after pushing. Never `message_send` another agent's or bot's session (`403: Session belongs to another agent`), open an unaddressed operator question via `question_ask`, or include raw commit SHAs or raw UUIDs in question text (`OR-38`; use entity codes such as `T-...`, `C-...`, `R-...`).
- Follow the project contract (`fleet.md`, `AGENTS.md`, `README.md` contracts along changed paths, and pinned shared rules in `$FLEET_INPUT_DIR/context-sources/` when present).
- For an unpublished rebase review, the writer follows [reviewRecovery bundle preparation](../../../docs/contracts/project-publishing.md): keep a transport-only bundle optional unless the task requires it, and confirm stored identity, digest, size and candidate HEAD before starting the reviewer. A pending or unverified bundle cannot be handed off.

For Fleet visual work, check normal routes and semantic changes that affect copy, visibility, ordering or actions, including server-derived behavior. Under [Design first](../../../docs/design-system/README.md#design-first), cite the owner selection, exact candidate, affected scopes and matching evidence in the report. Unmapped impact and missing runtime comparisons are open findings. The code-review status attests only to the reviewed head.

## Findings and verdict

On the first round, examine the complete candidate within the assigned scope and report all independently observed eligible defects in one report. For an observed defect, check related in-scope entry points, states and failure paths so the report identifies the defect class and known breaking inputs. For each new condition on stored or reported data, find and name in the report the file and line that writes the value it reads, also when the writer has named one. If the state the condition waits for is never written, the verdict is Fail. Cite the acceptance item the change then does not meet; the writing line is the evidence. When the value comes from outside the repository (a reply of GitHub, GitLab or another provider), name the place that reads or stores the reply. A recorded reply for that state without the awaited value is a Fail. No recorded reply is no Fail by itself: report the condition as not verified. Do not expand the task or make a speculative issue blocking. Later rounds remain limited to open findings and the delta since the prior reviewed head.

Use the task's stated scope, including any narrowed scope written into the task text. A defect is wrong behaviour, lost data, an access hole, or a crash within that scope. Check the result against the acceptance items an [agreement round](../fplan/SKILL.md) wrote into the task text: a departure from an accepted item is a blocking `code` finding that cites that item's task text line, with the item and the observed departure as evidence ([review](https://github.com/taskqorg/specq/blob/99b735d52fbd65d578859e8068a02de6775efc71/engineering/review.md#review)). Tag each finding with exactly one level:

- `code` for an implementation finding within the task scope.
- `brief-design` for a challenge to the brief, its premise, or the design, including a missing decision. Cite the clause being challenged or the clause whose scope exposes the gap. Reuse the same citation when the same clause comes up in a later round.
- `neighbouring-subsystem` for an issue owned by a subsystem outside the task scope.

In the stored report, write each numbered finding as one plain line with no Markdown list marker or code fence. Use this form:

```text
F<number> [<level>] <clause>: <text>
```

Number findings in order starting at `F1`. In later rounds keep the numbers of carried findings and number new ones after the highest number supplied from earlier rounds. Later rounds also state what became of every earlier blocking finding, one plain line each before the new findings, with exactly one of the three marks and an optional reason after a colon:

```text
F<number> closed
F<number> not fixed: <what still fails>
F<number> new case: <the place or input>
```

`not fixed` means that the scenario of the finding still fails: the fix did not work. `new case` means that the reported scenario works, but the same rule is broken at another place or by another input. Fleet records these marks with the verdict. A finding marked `not fixed` or `new case` stays open under its number.

Use one of the three literal level tags above. For the clause, use `task text L<number>` or a repository-relative design reference in `path#section-anchor` form. Use `-` when no clause applies, except that a `brief-design` finding always names its clause. The text describes the observed issue on the same line.

A blocking `code` finding also carries:

- The defect class: the rule that is broken and every input the reviewer knows that breaks it, not one example.
- Evidence: a reproducible scenario: the commands, inputs and observed output, or the line that shows the awaited state is never written. A failing test is not required. A hypothetical race or a suspicion from reading alone is one non-blocking line in the PR description.
- In rounds 2+, a list of behaviour that is present in the new head, absent in the previous reviewed head and not required by an open finding. Each item is a blocking finding "remove it", not "finish it".

For a task with visual impact the review input must include the owner's chosen design and the browser comparison captures. Without them a design-first finding does not block; list it as a question for the PM.

A round fails only for a `code` finding that meets the defect definition, cites the clause it breaks and is eligible in that round. In the verdict's `Fail: <reason>` line, cite the blocking finding numbers and their clauses. An uncited finding stays non-blocking. Brief-design findings, neighbouring subsystem findings and other non-blocking remarks each become one line in the PR description and require no push. On both Pass and Fail include a count line, for example `design findings: 2, neighbouring: 1`. Accept the writer's answer “out of scope, written into the PR text” for a `brief-design` or `neighbouring-subsystem` finding. That answer does not apply to `code` findings.

## Depth levels

- `quick`: obvious bugs, compile/type issues, diff hygiene (`git diff --check`), and the results of the checks that ran.
- `medium` (default): full diff review on both axes below, edge cases, contract adherence, error/retry paths, and the evidence for the changed paths. A missing test is not a finding; for Fleet, a new test only under [the test rule](../../../fleet.md#tests).
- `thorough`: deep cross-module audit of invariants, concurrency, security boundaries, failure/recovery paths, and documentation contracts.

## Contracts the reviewer checks

Check these three sources within the task scope. Classify findings and determine the verdict under [Findings and verdict](#findings-and-verdict); a departure alone does not override those rules. Use the same sources before handoff and in the reviewer request.

1. The task's acceptance items (numbered items in `expectedOutcome` and any agreement round linked there).
2. The repository instructions: `AGENTS.md`, `fleet.md`, and the specq pages they cite at the pinned commit.
3. Current open blocking findings from the latest review report, with their numbers and clauses.

Raising a number in `tests/limits.txt` or weakening design rule S12 without the owner's answer is a blocking `code` finding ([the test rule](../../../fleet.md#tests)).

## Publishing worker workflow

Review `origin/<base>...HEAD` inside the managed worktree as a self-check, then get an independent review of the exact head. Only the independent reviewer's stored artifact sets the `code-review` check through `project-publishing` `record_code_review`.

1. **Ensure clean branch state and inspect the diff**
   - Fetch the base branch when Git network access is available: `git fetch origin <base>` (use the repository's default branch, typically `main`).
   - Verify clean status (`git status --short`), exact head (`git rev-parse HEAD`), merge base (`git merge-base origin/<base> HEAD`), whitespace/conflict hygiene (`git diff --check origin/<base>...HEAD`), and commit list (`git log --oneline origin/<base>..HEAD`).
   - Inspect `git diff --stat origin/<base>...HEAD` and read all changed files and relevant callers/contracts in full context.

2. **Evaluate both review axes** against the [contracts](#contracts-the-reviewer-checks)
   - **Task fit and acceptance**: judge against the scope stated in the task text, including any narrowed scope written there. Apply [Findings and verdict](#findings-and-verdict).
   - **Implementation quality and rules**: correctness, shallow single-purpose functions without duplicated logic, security/secret/path boundaries preserved, error handling and retry safety, UI/design rules when UI changed, and project verification checks run and passing on the exact reviewed commit.

3. **Resolve findings before pushing**
   - Fix any confirmed blocking finding, re-run focused verification checks, and commit the fix.
   - Re-review the updated `origin/<base>...HEAD` diff and record the new exact 40-character `HEAD` SHA and total findings fixed.

4. **Keep the self-check (optional)**
   - Fix only defects (wrong behaviour, lost data, an access hole, or a crash within the task's stated scope) during self-check; do not widen scope or add unrequested behaviour.
   - Write the review report to a gitignored working-paper path inside the working area (for example `.egm/code-review-<shortsha>.md` or `output/code-review-<shortsha>.md`) so `git status --short` stays clean of tracked changes.
   - Include:
     - Exact 40-character lowercase `head_sha`
     - Base ref and merge-base SHA
     - Review level (`quick` | `medium` | `thorough`) and count of findings fixed
     - Verdict, reviewed scope, concrete findings/disposition, and exact checks run
   - Persist the file via `artifact_save` (`path`, `name`, `media_type: "text/markdown"`) and verify via `artifact_list` that its `state` is `"stored"`. It is shown with the task, but it does not set the `code-review` check.

5. **Push the draft**
   - `project-publishing` `publish_draft` (or compatibility alias `project-forge`, when granted) with `requestId`, `title`, `body`, and `expectedHeadSha` pushes the self-checked branch and opens or updates the draft PR/MR. Include any pre-push non-blocking remarks as one line each in `body` when creating the PR (note: on an existing PR, `publish_draft` does not rewrite the PR body). The reviewer works from another checkout, possibly on another host, so it can only see a pushed head.

6. **Request the independent review of the pushed head**
   - Start a reviewer with `session_start` (`role: "reviewer"`, a stable `requestId`, `reviewHeadSha`: the exact 40-character pushed head, `reviewBranch`: your branch; its checkout starts at that head) and a request that names the task (including any narrowed scope written in the task text), PR, branch and base, lists the changed files (`git diff --stat origin/<base>...HEAD`) for round 1, and asks for a report with a `head_sha: <40-character head SHA>` line, then a `## Verdict` section whose first line is `Pass` or `Fail: <reason>`.
   - **Round 1**: ask for a full review of `origin/<base>...HEAD` within the task's stated scope with the numbered, tagged lines, clause citations and counts in [Findings and verdict](#findings-and-verdict).
   - **Later rounds (round 2+)**: pass the previous reviewed head (for reviewers with Git), the open numbered findings from earlier rounds, and the delta patch since that head (`git diff <prev_head>..HEAD`, inline when small or attached via `artifact_save` + `attachments`, so shell-less reviewers can inspect the exact changed lines). Ask the reviewer to check only those earlier findings plus the delta and apply [Findings and verdict](#findings-and-verdict).
   - Wait for the reviewer's result (`Review result stored as <artifactId>`) and read it with `artifact_get`. Only `Pass` on the exact head sets the check.
   - **Non-blocking remarks (on both `Pass` and `Fail`)**: never push a commit for non-blocking remarks. Record them as one line each in the PR description via an authorized PR-update tool (or, if the PR already exists and no PR-body edit tool is granted, include them in the delivery summary / task handoff without pushing).
   - **On a cited `Fail`**: Fix only the blocking defects, and close each one as the result message states, including the sibling inputs you find. Commit, push with `publish_draft`, and request a review of the new head. For Fleet, a new test only under [the test rule](../../../fleet.md#tests). A fix that adds a button, identifier, retry or cooldown becomes a blocking finding "remove it". From the second failed review in a row the result names every report of the series: read them, and before you change code decide whether the findings are places of one mistake. If they are, name the rule and fix it where the rule is decided. State the answer in the next review request. Failed reviews never stop the series; a start is refused only while the task waits for a [replan](../../../docs/designs/fleet-delivery-pipeline.md#review-rounds-are-bounded): then end the turn. Each review attests only to the head it names.
   - **On an unsupported verdict**: if a `Fail` has no cited blocking code finding, record its remarks in the PR description and ask for a corrected verdict on the same head. If Fleet calls the verdict unreadable, ask for the same head's verdict in the required form.

7. **Record and finish via `project-publishing`**
   - `record_code_review` with `requestId`, `expectedHeadSha` (40-char lowercase SHA), `artifactId` (the independent reviewer's stored artifact ID for that head), and single-line `description` (`<= 140` bytes, e.g. `"medium, 0 findings fixed"`).
   - `mark_ready` with `requestId` and `expectedHeadSha` to mark the PR/MR ready for review.
   - `request_merge` with `requestId` and `expectedHeadSha` to enable auto-merge / merge-when-pipeline-succeeds / enter the merge queue (when `integration.autoMerge` is granted).
   - `status` to confirm `isDraft: false`, `code-review` success on `headSha`, and active auto-merge or merge queue state.
   - Use the granted provider connection for other repository facts and `ci_logs` for a failed job on the bound live head. If the managed run lacks a required operation or grant, report its scope and reason. Host CLI login, authenticated shell forge calls and shell pushes are outside this delivery path.
