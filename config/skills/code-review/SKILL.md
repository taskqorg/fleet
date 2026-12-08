---
name: code-review
description: Code review for Fleet workers and read-only reviewers, using the exact branch candidate or the staged materials supplied by the caller.
---

# Code review

Use the workflow that matches the invocation's tools and authority. Apply the review levels and both axes of review in either workflow.

## Read-only workflow

1. Use the granted file-reading and search tools to inspect the supplied task, staged inputs and changes, relevant contracts, and retained check results. Use the literal input directory from Fleet launch context when reviewing staged materials.
2. For whole-branch delivery review, inspect the caller-supplied `origin/<base>...HEAD` diff and exact head, base and check evidence. State which inputs or results are missing and which claims remain unverified. For a staged implementation review, inspect the supplied files against the task and report the scope you could verify.
3. Return findings and the verdict in the final reply, using the caller's requested format. For `review-reply`, Fleet validates and retains the JSON reply and Markdown report. If separate retention is requested and `artifact_save` is granted, pass inline `text`, `name`, and `media_type`. Checks that require executing the candidate, file changes and publication belong to the publishing worker.

Keep the worktree and `$TMPDIR` read-only. Avoid writing scratch or report files and using shell here-documents, which can create temporary files.

## Rules

- **Never** run nested `codex review` or sub-harness CLIs inside a managed Fleet sandbox (`Operation not permitted` in sandboxed executions and no Fleet artifact provenance).
- For whole-branch delivery review, review the **entire branch diff** (`origin/<base>...HEAD`) and anchor the report to the exact 40-character lowercase `HEAD` commit SHA. Any later commit invalidates prior review evidence and requires a fresh review and artifact.
- Where independent review is required, the worker routes it through the project's configured review pipeline or the project's `reviewer` role (`session_start` with the configured reviewer profile). Never `message_send` another agent's or bot's session (`403: Session belongs to another agent`), open an unaddressed operator question via `question_ask`, or include raw commit SHAs or raw UUIDs in question text (`OR-38`; use entity codes such as `T-...`, `C-...`, `R-...`).
- Follow the project contract (`fleet.md`, `AGENTS.md`, `README.md` contracts along changed paths, and pinned shared rules in `$FLEET_INPUT_DIR/context-sources/` when present).

For Fleet visual work, check normal routes and semantic changes that affect copy, visibility, ordering or actions, including server-derived behavior. Under [Design first](../../../docs/design-system/README.md#design-first), cite the owner selection, exact candidate, affected scopes and matching evidence in the report. Unmapped impact and missing runtime comparisons are open findings. The code-review status attests only to the reviewed head.

## Depth levels

- `quick`: obvious bugs, compile/type issues, diff hygiene (`git diff --check`), and test results.
- `medium` (default): full diff review on both axes below, edge cases, contract adherence, error/retry paths, and targeted test coverage.
- `thorough`: deep cross-module audit of invariants, concurrency, security boundaries, failure/recovery paths, and documentation contracts.

## Publishing worker workflow

Review `origin/<base>...HEAD` inside the managed worktree and produce exact-SHA evidence for `project-publishing` `record_code_review`.

1. **Ensure clean branch state and inspect the diff**
   - Fetch the base branch when Git network access is available: `git fetch origin <base>` (use the repository's default branch, typically `main`).
   - Verify clean status (`git status --short`), exact head (`git rev-parse HEAD`), merge base (`git merge-base origin/<base> HEAD`), whitespace/conflict hygiene (`git diff --check origin/<base>...HEAD`), and commit list (`git log --oneline origin/<base>..HEAD`).
   - Inspect `git diff --stat origin/<base>...HEAD` and read all changed files and relevant callers/contracts in full context.

2. **Evaluate both review axes**
   - **Task fit and acceptance**: all requested behavior and edge cases implemented; no unrequested scope or narrowed owner intent; required tests/docs/contracts updated.
   - **Implementation quality and rules**: correctness, shallow single-purpose functions without duplicated logic, security/secret/path boundaries preserved, error handling and retry safety, UI/design rules when UI changed, and project verification checks run and passing on the exact reviewed commit.

3. **Resolve findings before pushing**
   - Fix any confirmed blocking finding, re-run focused verification checks, and commit the fix.
   - Re-review the updated `origin/<base>...HEAD` diff and record the new exact 40-character `HEAD` SHA and total findings fixed.

4. **Persist exact-SHA review evidence**
   - Write the review report to a gitignored working-paper path inside the working area (for example `.egm/code-review-<shortsha>.md` or `output/code-review-<shortsha>.md`) so `git status --short` stays clean of tracked changes.
   - Include:
     - Exact 40-character lowercase `head_sha`
     - Base ref and merge-base SHA
     - Review level (`quick` | `medium` | `thorough`) and count of findings fixed
     - Verdict, reviewed scope, concrete findings/disposition, and exact checks run
   - Persist the file via `artifact_save` (`path`, `name`, `media_type: "text/markdown"`) and verify via `artifact_list` that its `state` is `"stored"`. Record its `artifactId`.

5. **Publish via `project-publishing` (or compatibility alias `project-forge`, when granted)**
   - `publish_draft` with `requestId`, `title`, `body`, and `expectedHeadSha` to push the reviewed branch and open or update the draft PR/MR.
   - `record_code_review` with `requestId`, `expectedHeadSha` (40-char lowercase SHA), `artifactId` (stored review artifact ID), and single-line `description` (`<= 140` bytes, e.g. `"medium, 0 findings fixed"`).
   - `mark_ready` with `requestId` and `expectedHeadSha` to mark the PR/MR ready for review.
   - `request_merge` with `requestId` and `expectedHeadSha` to enable auto-merge / merge-when-pipeline-succeeds / enter the merge queue (when `integration.autoMerge` is granted).
   - `status` to confirm `isDraft: false`, `code-review` success on `headSha`, and active auto-merge or merge queue state.
   - Use the granted provider connection for other repository facts and `ci_logs` for a failed job on the bound live head. If the managed run lacks a required operation or grant, report its scope and reason. Host CLI login, authenticated shell forge calls and shell pushes are outside this delivery path.
