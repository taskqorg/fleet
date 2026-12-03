# Project publishing

Managed forge delivery and exact-head status, review, CI recovery, and provider polling. These rules extend the [Fleet contract](../../fleet.md).

GitHub PRs and GitLab MRs (including self-hosted) use `project-publishing` and `publishing_*`.

- **Stages.** Push, open or reuse draft, verify exact-SHA review, mark ready, request or cancel merge, release, observe host landing.
- **Access.** Managed runs use Git for source, granted forge reads and scoped publishing tools. Report missing grants or operations. Require host capability, repo/profile grant and an active execution branch. Host mediators hold credentials.
  Prefer verified identity and forge connections. Skip failed connections.
- **Branch status.** Report provider, host, repo, request kind, branch and status. Compare exact heads. For confirmed absence return `state: "UNPUBLISHED"`, `published: false` and, when supplied, `expectedHeadSha` with `headMatchesExpected: false`. Return provider, authorization and malformed-response errors.
  GitHub checks all PR states for repo owner and head branch. GitLab checks open MRs by source branch, then all states if empty. An empty all-state list confirms absence.
  A provider merge receipt for the same repository, request, branch and exact head preserves the installed stage and release observed by Delivery.
- **GitLab merge refusals.** Report a failed preflight read separately from a merge attempt. When the merge endpoint returns HTTP 401 or 422, retain the provider status and distinguish authorization refusal from rejection of the merge action. A missing or inconclusive merge response leaves the attempt unconfirmed.
  GitLab readiness flags a repository that permits merges without a successful pipeline or permits merging when its pipeline was skipped.
  A refusal describes the attempted call. Establish merge or auto-merge state through a provider observation of the same repository, merge request, branch and exact head. Reconcile the original outcome before retrying. The coordinator does not try another host after a merge refusal or an unconfirmed merge attempt.
- **Fleet identity.** PDS18 requires a ready private `taskqorg-fleet-publisher` App for `taskqorg/fleet` alone. The [operator procedure](../../deploy/infrastructure/README.md#fleet-publishing-identity) pins the IDs and baseline grant.
  Accept exactly baseline or baseline plus Workflows write. Check both token scopes for exact equality. Only the repo token can add Workflows write. Readiness reports verified scope and identity.
  The coordinator scopes operations. The publisher requires systemd socket activation, renews tokens and checks Linux peer UID per request. Design and CI recovery use separate grants. [Remote publishing](../designs/fleet-delivery-pipeline.md#remote-fleet-publishing).
- **Failed-job logs.** Both MCP servers expose read-only `ci_logs` by provider job ID and exact live SHA on the granted execution branch. Verify repo, branch and SHA. The job ID pins the attempt. Include its workflow attempt number when supplied.
  For GitLab MR head refs, verify the same-project MR's source branch and SHA, and pipeline membership and ref.
  Return failed step or stage metadata, error windows and tail within 16 KiB of JSON. Flag omissions and unavailable sources. Mark partial scan endpoints. Redact credentials spanning or cut by reads before selecting windows. Expose classified provider errors only.
- **PR-head CI recovery.** Owner-granted `integration.ciRerun` pins one repo, the non-deployment workflow blob, required jobs and worker profiles. Fleet pilots GitHub `ci.yml` jobs `go` and `app`.
  For transient failures use `rerun_failed` with PR, exact head, run, observed attempt and reason. Fleet journals and rechecks active task, execution, actor and policy before granting one host a claim per repo, PR and head. Keep the source execution active through claim.
  Read back ambiguous POSTs. Recheck confirmed rate limits when due. Journal attempts and failed jobs. Readback follows the immutable run after PR movement or closure and checks required jobs in the replacement attempt.
  `ci_recovery` reads the ledger locally. Send a second red or unconfirmed result to eligible worker sessions. Merge groups use [clean re-entry](../designs/fleet-delivery-pipeline.md#3-flaky-tests).
- **PR CI wake.** Wake the owning worker once per open, ready Fleet PR head on required CI failure or no CI run over ten minutes after readiness.
  Link the failed check or PR checks. Use the recovery budget.
- **CI and delivery blockers.** Use [`publishing_report_blocker`](../../contracts/ops-publishing.schema.json) from an active task-bound write worktree for persistent access, diagnostic or provider blockers. Problems duty handles one open Problem per target and cause, including unconfirmed recovery readback. Code and test failures go to the worker.
  Only the duty bot may ask the owner. Include delivery, evidence, needed authority, options, consequences and recommendation. Show the question in the task, bot conversation, Needs you and authorized private Telegram.
  Confirmed head or run changes, closure, resolution or relevant grant changes withdraw it. Admit one answer to the ordinary bot queue under current authority. Answers grant no credentials, CI run or policy bypass.
- **Merge permission.** A forge HTTP 401 or 403 permission refusal from a merge mutation returns `project-forge-permission-denied` with the HTTP status, target branch, and publishing actor and merge rule where readable. Failed reads and confirmed throttling retain their own outcomes. A confirmed refusal ends the merge request attempt without switching mediators or retrying the worker. Fleet files the first authenticated refusal as a project Problem immediately, coalescing reports for the same repository and target branch across worker heads. Problems duty addresses the Fleet owner through the existing authority decision path. A worker reports the Problem and ends its attempt. While that Problem is open, merge admission and automatic worker retry wait for Problems duty to verify the repair and resolve it. The owner decision remains about project access if the original pull request or task closes.
  Coordinator-mediated CLI merge commands wait for an executor that advertises merge admission. Repair requires a successful readiness check requested after the refusal.
- **Fencing.** Mutations carry `requestId`, retain `sourceExecutionId`, fence moved heads with `expectedHeadSha` and enforce review, CI and merge policy without admin bypass.
  The GitHub App merge preflight returns HTTP 409 when it finds no open PR on the expected head. Read PR status before retrying. Failures to read the provider or publisher remain errors.
- **Provider polling.** Three identical consecutive HTTP 400, 403 or 404 failures open one Problem per target for Delivery repository polls, shared Runners workflow lists and Telegram command menus.
  Persist cooldowns across restarts. For continued refusals, retry on the first eligible poll after 1, 5, 15 and then 60 minutes.
  A different response resets the streak. Success clears the Problem. Explicitly unavailable Telegram chats or members are skipped and clear their Problems. Required Delivery reads retain last observed data and age during cooldowns.
- **Rebased branches.** `project-forge publish_draft` pushes normally. Explicit force-with-lease requires the expected remote commit and can update only the active session's granted `fleet/*` branch. The source head is implicit. The base branch and `main` are excluded.
