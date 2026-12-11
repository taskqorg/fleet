# Task lifecycle

Result artifacts and acceptance, recovery and durable wakes, YouTrack intake, and task transitions. These rules extend the [Fleet contract](../../fleet.md).

## Failed-task triage

A direct operator failure records one triage decision in the same transaction as the state change. A failure through `problem_recover` records a triage decision only if the current retry control was eligible before the transition. If retry depends on a Problem's existing `authority` or `only-you` escalation, the caller supplies its ID or Q-code in `authorityQuestionId` and explains the dependency in the failure reason. Fleet checks that the decision and its Problem are open and linked to the task or named in the current work report. A matching decision suppresses triage and stays open. Fleet refuses the fail operation while the decision or its Problem is changing. The recovery Problem and audit retain the failure reason, and the audit records the decision's current Q-code. The triage decision uses a plain failure reason when known. Execution and infrastructure anomalies continue through task recovery and Problems. Existing failed tasks remain in history.

Opening the task leaves it untriaged. An actor with project write access other than the execution that produced the failure may acknowledge it or create one fresh follow-up with the same project and brief. Retry records the original task in the follow-up’s `retry_of` audit entry and clears triage in the same transaction. The original PilotQ card links to the follow-up. The brief carries the title, expected outcome, completion requirements, priority and result destination. A stored blank title reads as “Untitled task” in triage and on its follow-up. The original stays failed. Repeated or competing answers cannot create another follow-up. A follow-up can independently enter triage.

## Result artifact handling

- `artifact_save` accepts either a file path or inline `text` with a nonblank `name` and `media_type`. Inline text is stored as UTF-8 bytes through the ordinary execution artifact transfer, including from a read-only session. The `required` flag and storage state have the same meaning for both input modes.
- Raw result responses use the artifact's stored media type, including declared charset and other MIME parameters.
  The same media type applies to full and partial content without changing the bytes or access rules.
  Bare media type filters and preview classification use the base type.
- A producer that establishes a text encoding records it with the media type. Fleet records UTF-8 for Markdown review
  reports decoded from structured JSON. File names, text media types and byte ranges alone provide no encoding evidence.
  File references whose type comes from an extension retain the base type.
- Remote artifact verification preserves the upload owner’s spool until a copy is verified. With no open verifier, check for existing promotion before allowing the owner to retry from the spool when staging and the destination are missing.
- If the store returns `404 NoSuchKey` for staging, the verifier checks the target copy's durable state. A verified copy completes the job, an unavailable state lookup is retried, and an unverified copy keeps the original store error.
- Legacy digest callbacks acknowledge durable verification work before the coordinator rereads the reserved bytes. See the [write protocol](../designs/fleet-data-foundation.md#3-artifact-store).

## Result selection and acceptance

Project and task rules govern acceptance. Operators can inspect and intervene. With project auto-acceptance enabled, a confirmed successful primary agent run on a bot-created or bot-managed nonvisual task completes without an acceptance card when it reports success and retains a result artifact. A destination that requires a PR only if code changes permits a diagnosis-only result without a PR. Observed PRs, required delivery and live checks, explicit human acceptance, task opt-outs and visual work keep their acceptance gates.

Acceptance selects primary work. Directors start primary workers outside the task. Confirmed successful primary pipelines supply their verified canonical artifact. Work started within a task, pipeline invocations and steps cannot replace the parent task result.

An operator with project write access starts a stored primary pipeline through `pipeline_run_create` with the task and project. A project app's pipeline grant does not grant control of a task. Reruns retain the task. Check task state, blocking questions, dependencies and pending work at admission.

Exact task-linked delivery supplies a result after verification of the [required stage](../designs/fleet-host-updates.md#delivery-evidence), live check and artifacts, subject to pending work and contradictory reports at or after merge. A merged and installed PR/MR settles without a separate work report when `result_destination` is empty, the exact PR/MR URL, an explicit `owner/repo#N` reference, a plain GitLab MR phrase (`mr`, `merge request`, `reviewed merge request`), or a plain GitHub PR phrase (`PR`, `pull request`, `merged`/`reviewed pull request [in <repo>]` matching the delivered repository); free-text destinations asking for extra evidence still require a work report. Both result sources follow human acceptance policy.

For nonvisual work with known completion requirements, verified installation can settle an abandoned publisher that did not report failure. Link the result to that execution only when managed review evidence identifies it as the publisher of the exact installed head. Prior rejection of the execution or delivery still blocks acceptance.

When a human acceptance destination describes a reviewed PR in prose, an offer can use the confirmed publisher of the verified head if the latest turn lacks a work report or only confirms delivery without replacing the publisher's required originals. The offer retains the publisher's required originals. Named live checks and contradictory reports still gate the offer.

A `visualImpact: nonvisual` declaration classifies the work. It adds no result evidence requirement.

With automatic delivery acceptance on, known PR results wait for delivery. `fleet:delivery` completes eligible current results without a question or PilotQ card. Failed post-install checks go to delivery recovery.

An explicit ordinary agent result offer can select a confirmed successful run with no work report. A report of incomplete work blocks it.

An expired recovery lease uses the ordinary automatic settlement rules. A confirmed agent exit with a retained recovery original still needs a successful work report for an automatic offer based on that run. A legacy recovery offer with a matching explicit offer receipt or attached delivery evidence keeps its ordinary eligibility checks. The lifecycle audit withdraws the remaining open fallback offers in any task state. Question cards show those offers as unavailable, and either answer is refused while awaiting withdrawal. The task's next action follows the remaining eligible work. Preserve task state, prior decisions and retained originals. An authorized explicit request can issue a fresh offer for an eligible result when historical reuse left no authority record.

When a project explicitly sets `integration.autoAccept: true`, an eligible nonvisual result offered through `task_request_acceptance` or an authorized `problem_recover` completes the task and returns an answered acceptance record. Fleet records the requesting actor, selected execution and accepted artifacts in the same transaction. Known PRs and required live checks still need verified delivery. An outstanding earlier-result offer and a prior rejection of the selected result retain their authority. The explicit owner setting for human acceptance is `completionRequirements.acceptance: "human"`. A malformed completion policy waits for correction by an authorized task operator.

The operation keeps an explicit offer when project auto-acceptance is disabled or unset, for visual work, for tasks that require human acceptance, or when the task sets `autoAccept: false`. A direct operator request still opens an offer once the required evidence is available.

Offers name retained artifacts and require all mandatory artifacts stored. Active or queued continuation supersedes pending offers. Operators can select eligible earlier results after work ends or supply external results for tasks without a Fleet execution.

An ordinary agent result without required originals waits for reconciliation when an earlier confirmed successful primary agent run on the same task retains a required original. Fleet records the reason in a result recovery Problem and refuses new offers and acceptance without that evidence. The exception is a task that awaits no delivery (no PR, branch, landing or publication) whose later primary runs are all wake or child-result turns of the same conversation that stored no original. Then the run in that conversation that reported success and stored a result original stays the offered result, unless that result was rejected. Helper conversations a task run started are pending work: no offer is made while one is preparing, running or waiting, however long a passing placement wait (offline host, concurrency, load, subscription limit, budget) lasts. Only a helper run held by a defect-class placement cause, which needs a fix rather than time, no longer holds back the offer. Existing cards stay open for review under their current authority. A completion report can refer to prior evidence while the original keeps its producing execution.

Offers for explicitly selected earlier results survive reconciliation while execution, artifacts and required delivery evidence stay eligible. They need an explicit answer.

If a later confirmed successful agent turn lacks a work report, Fleet can offer exact verified delivery with an earlier confirmed successful work report and eligible artifacts. Name the earlier execution and require an explicit answer.

For a Fleet visual result with destination `Fleet task and merged PR on <repository>, with exact installed-release live check retained on the task`, the exact publishing execution can supply the implementation even if it has no work report. Require its confirmed success and current design admission. A later admitted verification in the same writer session must confirm the current installed delivery key and name the required result originals by their Fleet result codes. The offer keeps the publishing execution, its required originals and the required originals from the referenced post-install evidence. Require a human answer. Failed or unconfirmed work, a changed head or check, and evidence outside the verified delivery interval cannot supply this offer.

Offer acceptance to people, including for bot-managed tasks. Show the task, result summary, available checks, selected artifacts and observed PR and release. Missing evidence stays unknown.

Operators may reject an open offer after its result loses eligibility. Reject only that result.

## Recovery and reconciliation

For an open host execution with a recorded process close or a poll reporting its queued close, elapsed time since close alone cannot settle the run. Measure host silence for offline reconciliation only while the current coordinator can accept host polls. Use the existing host-offline interval. A reported undelivered outbox entry for the execution keeps it open through stale polls, coordinator restart and incomplete outbox observations. A newer complete poll reporting neither active work nor queued work can establish absence. An older host may omit the outbox report. In that case a live poll without the execution is insufficient to settle a closed run. Independent evidence such as host removal, teardown, a settled work command or a rejected terminal receipt retains its existing effect.

Retain the loss cause and last available evidence. A zero exit with a completed turn and a missing terminal receipt has its own cause. Record exit code, turn completion, host liveness, time since the last poll, and the reported host and execution outbox depth and oldest row age. Missing observations stay unknown.

Commit a lost run and the task's next lifecycle action in the same transaction. For `process_closed_host_missing` and `process_closed_host_offline`, when that run still owns an eligible task, the coordinator admits one ordinary continuation in the same conversation from retained work. Ordinary dispatch applies the current grants, worktree and placement rules, including another host when eligible. Admission requires neither a bot turn nor a person's message. It consumes the existing shared recovery budget and lease, including the verified-progress requirement for a second turn. A Hold, pause, dependency, open decision or existing work retains custody. Keep task questions the lost run asked open and let existing reply reconciliation carry the answers.

Use the existing reply receipt, delivery proof, forge reference and publishing handout records before continuing. A pending or unreconciled effect goes to the existing duty Problem with the specific reason. An outbox snapshot covers the close when it contains that run's bundled receipt or follows the retained post-journal close marker in the same executor process's observation order. Unavailable or older samples, additional queued requests and unconfirmed owned-process cleanup require reconciliation. Use the frozen execution profile and project to determine whether the lost run could publish outside the Fleet App without a durable handout. Existing eligible delivery or result evidence keeps its reconciliation path. The continuation resumes from recorded work and reads back effects before any repeat. A known process exit does not establish the outcome of its external actions.

`process_closed_no_receipt` stays on evidence reconciliation and duty because a completed turn may already have produced its result. `outbox_failed_receipt` keeps that path because a rejected delivery requires reading back the refusal and outcome. Neither authorizes an automatic host-loss continuation. On older executors, a standalone `process.closed` event could leave the host before the finish receipt was journaled. Current executors journal close and receipt in one row. Delivery to an older coordinator can send the close from that row before delivering the receipt. Legacy retries retain the original event shape.

Receipt-free settlement is a follow-up. A stored completed turn and zero exit can establish native completion. Any unresolved publishing or other external effect still needs its own readback through evidence reconciliation and duty before a retry or acceptance that depends on it. Required result and artifact checks still apply.

A terminal start receipt from the owning host replaces a provisional abandoned agent run's outcome with confirmed evidence. Keep the work report on that execution, including a first report submitted by that same execution after a newer turn starts. Apply the ordinary artifact requirements and close its abandonment Problem and obsolete decision with the reason. Keep the original abandonment and a distinct late-receipt audit record, even when the receipt confirms failure or cancellation.

If the run still owns an open task, use the ordinary result or recovery path. Supersede a coordinator host-loss continuation for that run if its start command has not reached a host. Once the start reaches a host, let the continuation finish and keep the late result as earlier evidence. Other newer work keeps custody. Completed, duty-failed and cancelled tasks retain their state and recorded decisions. The restored run and report stay readable in their history. Required artifact uploads for a historical run do not take custody of a newer turn or its handoff. Existing eligible earlier-result routes can use the report, subject to the same delivery, rejection and acceptance rules.

Measure elapsed time from lost-run settlement to the next task turn's observed start. Use the retained message provenance to identify coordinator continuations without a person's intervention. Report unmatched losses and missing observations alongside the measured starts.

A task's terminal transition withdraws open Fleet-generated recovery decisions for that task. Closing a Problem withdraws its generated work-stall decision. Both record the withdrawal reason in question history and audit. The lifecycle audit reconciles older open cards against the same terminal state. Cancelling a task also withdraws open Fleet-generated delivery recovery decisions for that task, closes their open delivery-recovery Problem, and prevents re-creation for cancelled tasks; the lifecycle audit applies the same cleanup to older open cards while preserving genuine owner choices, bot escalations, holds, retained results and forge state. Terminal failure triage and genuine product, authority and acceptance decisions retain their existing authority.

A question whose sole pending action is launching work on one task uses `taskLaunch: true` in `question_ask` or `ask`. Fleet requires the target task to be open for a fresh launch question. The question retains that target when the asking conversation attaches to another task. Decision reuse stays within the same launch scope. Cancelling the task withdraws its open launch questions and records the reason in question history and audit. The lifecycle audit applies the same rule after cancellation. Shared questions and questions without an explicit launch purpose keep their existing lifecycle.

Before continuing a task session, [reconcile](../designs/fleet-system-management.md#post-release-verification) missing results against eligible deliveries, answers and pending work.

Delivery polling follows the task's exact linked pull request after the worker exits. For Fleet pull requests outside the recent forge window, reconcile retained merge and release history with verified commit ancestry and current installation evidence. Store the proof and schedule result reconciliation together. On startup, replay the last durable delivery snapshot and requeue idle waiting tasks with retained verified delivery, including when an earlier wake already finished.

Startup task settlement runs in the background so it cannot hold up coordinator health. It scans in-progress and waiting tasks and tasks with open recovery questions. Each candidate settles in its own transaction, and cancellation stops the scan before the next candidate. A failed candidate-list read retries the pass. Delivery snapshot replay and individual task failures are logged, and the pass continues when it has a candidate list. The `pass.startup-task-settlement` trace and coordinator logs record per-task elapsed times for idle settlement, retained delivery wake and blocked continuation wake. The full task timing includes transaction admission, lock waiting, settlement and any Store retries. Stage timings sum the attempts that reached each stage.

For projects that declare [GitLab CI deployment](../designs/fleet-host-updates.md#gitlab-ci-installation-evidence), a merged request waits in delivery until Fleet verifies installation through the project's connection. The retained GitLab proof drives delivery reconciliation and duty eligibility. Merge-only evidence from an earlier observer cannot satisfy a configured deployment. Keep any explicit task live check and acceptance requirements in force.

Startup also requeues idle waiting tasks with an open continuation Problem. If recovery requires a new turn, it uses the latest primary run's existing session after the run releases turn ownership. The session must be unarchived, within the task and project, and its director must retain project access. Explicit recovery of an abandoned run uses the retry rules below. Continuation, reply delivery and recovery preserve the directing actors for routing and audit. When a prerequisite fails, automatic result recovery records it in the existing continuation Problem. Existing acceptance requirements apply.

When delivery and any required live check are verified, settle an eligible automatic result or offer it according to the task's acceptance policy. Missing delivery proof waits for the project delivery observer. Missing required live-check proof waits for the authorized verification execution. Record the missing proof and who can supply it in the task's wait reason. Missing evidence creates no acceptance question. Reuse a valid open offer and preserve rejection of the selected result. The installed-delivery live-check window starts with the first admitted check for that proof. The reducer preserves existing attempt limits and checks the task's current authority before admitting work.

Verified installation supersedes pre-install recovery Problems, generated decisions and stalls for the linked delivery. Where delivery supplies the required result, a pre-install execution failure or unknown outcome does not require old-session ownership for acceptance. A first check of the installed delivery after an abandoned run can use a fresh task-bound verification conversation under the current director. Reports at or after merge, mandatory artifacts, design evidence, rejection and human acceptance retain their gates.

For an otherwise eligible minor UI task with an exhausted [missing-fixture check](../designs/fleet-system-management.md#post-release-verification), exact native installation can supply the result of a publisher abandoned before merge with no work report. Require the managed publication, review of that head and all required originals from the publisher. A confirmed reportless turn in the same session that observed that exact merge before installation and supplied only copies of stored originals does not supersede the publisher. Retain the publisher's originals and leave the live check unverified.

For the first check of an installed delivery, clear an older reply-ownership Problem when the same task conversation has a confirmed successful ordinary turn after the technical answer and before installation. Retain the original answer and wake disposition. The check uses its own admission deadline even if the earlier recovery lease expired. Conflicting reply receipts, owner decisions and pending work retain their existing guards.

The hosted `worker_done` tool exposes the worker report contract's `liveCheckGap` enum. An evidence gap requires a failed outcome, a summary of the missing evidence and the exact `liveCheck` key issued to the reporting execution. An ordinary continuation without a verification admission cannot submit a gap.

For an installed Fleet delivery under the full visual workflow, `task_reconcile_live_check` lets an actor with project write access register a live criterion omitted from structured policy for a delivery the actor’s execution did not produce. The operator quotes the complete criterion line from the current brief, identifies a retained task message from an authorized director with that line before merge, and pins the PR URL, head, merge, release and release target, managed publishing execution and current owner selection. Fleet requires an exact verified installation and reviewed publisher admitted under that selection. A prior live requirement or verification admission, a rejected result, an unresolved decision or reply receipt, a Hold, a dependency, pending work or stale delivery or design evidence blocks registration.

Fleet records the registration and admits one keyed verification in the publisher's task conversation in the same transaction. It uses the existing session authority, design and placement checks, regular installed-check deadline and worker report contract. It preserves the brief, install observation, publisher and prior records. Repeating an identical registration returns the original receipt. The registered check stays bound to that installation and selection. Ordinary edits, delivery observations and recovery retries confer no replacement admission. Registration confers no publishing, fixture, design approval or acceptance authority.

#### Registered fixture recheck

`task_recheck_live_check` gives an assigned Problem duty bot or authorized task operator one separate admission after the original registered execution has ended with a confirmed, keyed `missing_fixture` report. The caller supplies the original key, the owner-addressed `Allow one fixture recheck` decision linked to the recovery Problem, and the stored original fixture binding and verification report. The decision records the actual owner or owner-equivalent answerer and identifies the fixture source task. Both originals come from that task's same confirmed successful execution, which cites them in its report and ends before the decision is asked. The verification original cites the binding and records signature verification with the exact archive digest and release target together. The caller confirms that the fixture can be used under current grants. This evidence qualifies admission only.

Fleet rechecks the registered criterion, installed delivery, reviewed publisher, selected design and current session authority under the admission locks. The publishing and original reporting executions cannot admit their own recheck. Current rollout observations fence a confirmed downgrade at admission, handout and reconciliation. A newer covering rollout preserves the original installation binding. A Hold, dependency, pending work or reply receipt, unresolved decision, acceptance offer, rejected result, stale provenance or prior recheck blocks admission. The recheck receives a new key and its own regular installed-check deadline in the publisher's task conversation. Fleet retains the original admission, report and receipt and records the new receipt and evidence in the same transaction. Only the newly admitted execution's confirmed, affirmative `worker_done` with its exact key can satisfy the recheck. The usual visual evidence and human acceptance gates still apply.

In the fixture report, cite the full release tag and target in the same paragraph as the signature observation. Use “SHA256SUMS verified with the pinned Fleet Ed25519 release key, and the archive matched the signed digest” followed by the full digest.

An idle task waiting for a result with no open question, pending work or delivery in flight needs a task-recovery Problem owned by project duty when the reducer cannot accept or offer a result. Keep the Problem current and clear it when its prerequisite is resolved.

Automatic recovery can admit and run turns for 90 minutes. Automatic recovery and assigned duty share up to two recovery turns per episode. The second needs independently verified progress since the first admission. Retry on an owner stall card renews the budget once per decision. An expired lease with no execution, queued work or active delivery runs the ordinary settlement checks before escalation. If settlement cannot advance and no existing question carries the work, Fleet routes the expired lease through the bounded bot work-stall ladder. Verified installed delivery is settled through delivery reconciliation, including any required human acceptance or bot-owned delivery Problem. For legacy tasks without a recorded lease, the same fuse applies after 90 minutes in an idle result or recovery wait. Pause, Holds, dependencies and genuine questions still fence progression.

An open or draft pull request without active checks, merge queue, release or installation work can surface an expired recovery lease through duty. The recovery action guard fences retry and failure while current linked forge observations or scoped retained evidence shows an idle open or draft request or delivery in flight. A current failed check, failed merge queue or GitLab rebase requirement instead makes corrective retry available to an authorized task operator. The worker inspects and repairs the existing request under the project’s publishing rules. Result offers follow their own eligibility rules. The expired-lease next action identifies the idle pull request when it owns the wait. Genuine review and owner decisions retain custody, and if delivery work resumes, the audit clears the expired-lease stall.

Lease expiry preserves recorded authority decisions and their audit history. The responsible bot uses those decisions when reconciling the unresolved prerequisite and retained result. Explicit new scope, authority and cancellation decisions retain their existing paths.

Assigned duty or a task operator with project write access may explicitly retry through `problem_recover`, including from an expired-lease Problem. Every retry uses the existing session and records the caller’s reason. For a task awaiting recovery, its director with current project write access, a project operator or the Fleet owner can admit one ordinary worker turn per request on any current recovery cause, including after an automatic turn produced no verified progress or exhausted the episode. The explicit turn follows ordinary dispatch and execution bounds and does not renew automatic recovery. Duty retries still consume a remaining turn in the same episode. The automatic deadline applies neither to admission nor to dispatch or execution of an explicit retry. An explicit turn can work from retained delivery evidence current at admission. A new delivery supersedes that turn. An eligible result with a successful report or a stored required deliverable takes priority over retrying or failing idle work awaiting a result. A rejected result, a design run awaiting selection, or delivery evidence requiring reconciliation blocks the retry.

For the current installed delivery with an unverified required live check, ordinary retry preview and admission are blocked when the verification budget is exhausted or a newer worker turn displaced the only admitted check. This includes companion idle Problems. From the current delivery Problem, an explicit task operator retry in awaiting recovery can inspect the installed delivery and perform an unregistered check against its exact key. Registered checks still require their existing admission.

The delivery poll owns continuation for managed open GitHub pull requests and GitLab merge requests on their configured target branches. Checks or exact-head review in progress and an active merge queue can carry the wait. An idle draft, a failed required check or pipeline, a rebase requirement, missing exact-head review, or a ready change with no merge in flight needs another task turn. The turn receives the observed failure and exact change identity. Worker completion refuses success while its published change is a draft, has a failed required check or pipeline, or lacks a review request or review for its current head.

Delivery recovery records its own progress independently of the placement recovery budget. A changed failure fingerprint starts again with the original task conversation. The same fingerprint after a turn advances from that conversation through another eligible host, a stronger configured model class, another eligible agent kind, and a person. Check fingerprints use the check name and first failing line. Merge states use their stable state. A new commit alone leaves the fingerprint unchanged. Admission preserves the task, branch, authority and work history. A refusal records its named cause and who can act. A delivery Problem with no authorized recovery control goes directly to a person. Holds, pauses, explicit vetoes and pending decisions keep their authority.

When a published change is closed without merge, delivery recovery raises one `delivery-closed-without-merge` Problem with typed operator choices: “Start fresh from `<baseBranch>`” (records the closed change as abandoned and starts a new writer conversation on the current expected outcome in the answer transaction), “Reopen the closed change” when the remote source branch is verified present and the forge supports conditional head-fenced reopening (GitHub and GitLab reopen endpoints lack a conditional head check, so Fleet omits this choice on those forges pending a conditional operation; where available, Fleet validates the session, records pending reopen intent, closes the question and Problem in the answer transaction, and executes the reopen outside the transaction before admitting the continuation turn), and “Cancel the task” (cancels the task and closes the question and Problem in the answer transaction). Once answered, no closed-without-merge question is raised again for that closed change, and an abandoned or superseded closed change is ignored on subsequent passes. `problem_recover` `retry` on the closed-change Problem targets the task's latest execution rather than refusing it as an earlier execution.

For worker-reported stalls, Fleet admits at most one automatic retry and one owner retry for the same task, blocker signature and verified progress. The signature uses the failure class, recorded runtime problem and reported connection and tool. It stays stable across execution IDs, timestamps and report rewrites. Fleet records each retry in the same transaction as admission. A worker that finishes and reports incomplete work without a connection to recheck goes to diagnosis without a blind retry. A duty bot can still continue the task after confirming that the prerequisite was resolved, subject to the usual recovery fences.

A legacy Fleet “retry result” card requires task project write access and any answer grant on the card. The answer checks the execution named by the decision and its original session before renewing the budget. Commit the answer and one eligible same-session admission together. Record a prerequisite refusal and its authorized next action in one task recovery Problem. Automatic result recovery respects the refusal for the current execution until the Problem is resolved or later work supersedes it. If submission refuses after those checks, roll back the answer and return the reason and next action. Replaying a committed answer does not renew the budget or admit another turn. Keep the task, director, preview and worktree in place.

Before ending on a blocker that needs an answer, the worker records one blocking question with `question_ask`. Pass `blocker`, question `text` and a stable `requestId`. Fleet uses the task bound to the asking execution when `taskId` is omitted. A supplied `taskId` must match that task. A blocker requires a task-bound execution. Omit `choice` and `addressedTo` so Fleet selects the authorized recipient. For a structured decision between options, pass `choice` and omit `blocker`.

Use `blocker: "technical"` for technical and routing questions. Fleet selects an eligible bot in order of authority. First use the assigned bot on a matching publishing Problem, then a bot that created or manages the task, then the bot from the task's active YouTrack binding, then the sole project PM without Problems duty. A tie at the highest eligible rank leaves PM selection unresolved. A technical ask can still use its existing publishing Problem as described under [task states](#task-states). See [task states](#task-states) for wake admission. For a product, authority or access blocker, use the task director as the first recipient when the director has current project access. Without a recipient, the question remains available to project operators. If Fleet cannot identify an eligible technical route, record the prerequisite through the existing task recovery path.

An open blocker question fences automatic recovery. Blockers use [question answer authority](../designs/fleet-people-access.md#question-answer-authority). Fleet records the answering actor and keeps the addressee for routing. An addressed bot receives the existing question-answer signal.

An authorized answer uses the existing durable reply wake to continue the asking session once when eligible. Transient failures remain eligible for bounded recovery.

Fleet administration access allows withdrawal of eligible open questions with a reason. An execution acts within its grant on the question. For agent questions and operator decisions, the recorded asker may withdraw, as may an execution continuing the asking session when the task and project still match. Technical blockers also allow the assigned bot, the re-addressed recipient acting on that grant, or the PM execution admitted for that blocker's delivery wake. The caller also needs project access where applicable.

After a `403 Question withdrawal is outside the caller’s authority` response, stop retrying unless the caller's authority for that question changes. Fleet audits each withdrawal and settles the task through its durable wake. Other decision authorities still apply.

When a bot finishes a confirmed turn prompted by a technical blocker without answering, Fleet records the unanswered pass and the bot's stated reason if available on the task question. The blocker stays with its PM addressee and keeps the task waiting for evidence until an authorized answer or withdrawal. Use the existing decision routes when a genuine owner decision is needed. A director re-addressed under earlier routing can still withdraw the question.

A confirmed merge, closure or passing required pipeline for linked delivery wakes the PM in the task conversation once per request head and milestone. The wake states the observed change and asks the PM to withdraw an obsolete blocker with a reason. A PM admitted for this wake may settle the obsolete blocker even if earlier routing handed it to the director. Fleet retains the fact on the question. A delivery observation confers no publishing permission.

Artifact progress requires stored, required original deliverables linked to the task. Workers mark actual deliverables as required and keep diagnostic material, including blocker reports, optional. Verified review, delivery, answers and completed dependencies can also establish progress.

Before retry, check external `worker_done.blockedConnection` reports against current grants and the session profile. An executor-provided server such as `fleet` follows normal bounded recovery and keeps its own operation-level access checks. Tell the owner the project and missing connection or tool for confirmed external gaps. Cross-project diagnosis needs its own read grant.

Open one Problem per task and cause for missing results, failed runs, incomplete reports, spent budgets, failed dependencies and blocked continuations. Keep it current and record it when withdrawing a legacy card. A dependency waiver or replacement requires project write access. When an authorized waiver or replacement removes the last failed dependency, Fleet clears the obsolete dependency recovery Problem and its generated decision. Preserve remaining dependencies and genuine questions.

[Project duty](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner) can retry, offer eligible results under the project and task acceptance rules, fail idle work with a reason or supersede verified duplicates, including on unmanaged tasks. Preserve directors, grants, active and pending work, Holds, dependencies and unknown effects.

An operator with current write access on the Problem’s project can retry, offer, record an eligible installed delivery gap or fail through `problem_recover`, using the same current evidence and eligibility as duty. Supersession remains a duty action. Verified delivery continues through automatic reconciliation. When a task has an installed delivery with neither a typed nor a registered live check and the latest turn ended failed after the execution that published the exact delivered head, an authorized operator (not a duty bot) can use `problem_recover` `offer` to offer the publisher execution's result for human acceptance, bound to that failed turn and including its summary as `not checked: <summary>`. Automatic settlement, the wake path and `complete_with_gap` remain unchanged.

Every open recovery Problem keeps at least one eligible control, with escalation to a person as the fallback when every action is blocked. The retained-result reconciliation refusal (`needs_evidence` for `offer` and `retry`) allows `fail` to pass on awaiting-result recovery; waiving an earlier required file stays restricted to people with operator or project-edit authority. When a single action read fails during eligibility evaluation, Fleet reports `unknown` for that action rather than failing the whole eligibility read. Recovery Problem text includes retained delivery evidence (PR or MR, merge time and deploy time when present) and eligible controls by name. Telemetry records `problem.recovery.dead_end` when an eligibility read finds zero eligible controls (on eligibility reads, Problem raises and `problem_recover` refusals) and `problem.recovery.wake_skipped_unchanged` when an unchanged recovery Problem update skips the owner wake.

An exact installed delivery can complete with an open `delivery-verification-gap` Problem when the required live check could not be performed and all other result requirements are met. The Problem names the required check and why it remains unverified. The accepted result comes from the eligible work report or, when the installation itself supplies the result, the exact reviewed publisher and its required originals. An ordinary confirmed, reportless follow-up with no new work does not replace that result. A terminal check with an unconfirmed process outcome can supply its gap through an already accepted, matching `worker_done` receipt. Fleet preserves the process observation and the receipt.

The duty bot and authorized task operators can apply `problem_recover` with `action: "complete_with_gap"` on current task recovery. When no check was admitted, this action requires the caller's evidence-based reason why admission or observation was unavailable. Fleet records “no check was admitted” without claiming a worker report. Fleet never infers this outcome automatically from missing admission. A regression report, unresolved work or deliverables, a rejected result, pending work or decisions, a Hold, or an explicit human acceptance requirement prevents this disposition. Registered fixture rechecks keep their existing policy.

An authorized `problem_recover` caller can explicitly retry a failed agent run marked `unknown:abandoned` through its current `abandoned` Problem. The caller records its verification of zero external side effects in the audited retry reason. Fleet checks for unreconciled replay receipts, retained delivery proof and forge references, and refuses retry if any exist. The retry uses the existing session, authority and recovery budget. The abandoned run retains its original observation until its terminal receipt confirms the outcome. Automatic recovery and owner stall retries still require a confirmed outcome.

An open linked Problem's owner, project duty bot or project PM bot can use `execution_status` and ordinary `message_send` on task sessions within the director's project grant. Match session, task and scoped Problem projects. Apply global Problem work codes in the bot's project. System fallback alone grants no session access.

Home, Needs you and [Telegram](telegram-cards.md) share [answer authority](../designs/fleet-people-access.md#question-answer-authority), acceptance eligibility and [choices](../design-system/controls/decision-block.md#card). Telegram verifies instant cards.

A late failure after delivery withdraws the execution’s obsolete fail-only card. Pending delivery and proof still use the task’s existing delivery and verification policy.

Required live checks, eligible earlier results, pending work, delivery gates, Holds and genuine decisions retain their authority.

Task details flag missing completion reports for the latest confirmed successful task-bound agent run. Continuation, an explicit offer or valid completion evidence clears the flag.

Commit PostgreSQL wakes with question settlements, dependency changes, confirmed turn closures and delivery observations. The reducer uses existing queues and records dispositions. An auditor restores missing wakes.

Worker failure signals use the latest eligible primary agent run, following the primary attempt selection rules used for acceptance. A detached read-only review identified by its recorded review role, preset or reviewer choice is ineligible for worker failure signals, including older reviews without a parent execution. When review metadata is absent, use primary attempt lineage. A confirmed primary start failure still enters worker recovery. Review placement, missing results and requester notices follow [Fleet review placement](../designs/fleet-conversations.md#fleet-review-placement).

When a task awaiting a result or recovery has no active run, pending task wake or open human question, its open recovery Problem counts as evidence for the work-stall ladder. The liveness audit routes overdue waits through the [work-stall ladder](../designs/fleet-system-management.md#work-stalls), from the managing bot to system duty (HAL0 in Fleet) and focused diagnosis in the Problem conversation. Owner escalation requires a confirmed owner-only blocker or an explicit escalation from the duty bot. Reconciliation clears legacy recovery deadline Problems and withdraws their generated owner cards. Task recovery Problems cannot enter `watching`. The audit advances unresolved recovery when the duty pass ends or reaches its deadline. An automatic retry refusal fences replay and still allows the stall to be recorded and diagnosed. Stall evidence names the open tasks in the same project directly blocked by a Depends on relationship.

Only active PR CI, merge queue waiting or CI, release and installation count as delivery in flight for the liveness audit. Active delivery on any linked request takes precedence over idle or failed receipts. An idle open request with green checks and no auto-merge enters the existing work-stall ladder when due.

Task recovery wakes work and returns existing bot-addressed acceptance offers to people. Stall cards offer eligible retry, diagnosis and cancellation. On Home and normal Live, a project writer can apply one eligible action to selected current stall decisions under question answer authority. Bulk recovery uses individual answer authority and reports each task’s outcome. Confirmation names exact cancellation targets.

Reconciliation audits and withdraws open ancillary execution offers even during an open handoff question. The handoff and recorded answers retain authority.

## YouTrack project handoff

The Connect YouTrack project preset binds a granted YouTrack project, or an explicit set of its immutable issue IDs, to one project PM bot.

Setup verifies connection identity, project and selector, maps an authorized YouTrack reviewer ID to a Fleet person with project access, and refuses overlapping bindings. Operators can pause the Fleet trigger and explicitly retire the superseded polling trigger.

A binding authenticates minimal webhook hints independently. Fleet checks the provider's current project, issue state and activity actor through the granted connection.

A verified assignment to the connection identity by the reviewer, or an actionable reviewer comment, wakes the bot in the correlated task conversation.

The owner's agents act in YouTrack as the connection identity. With agent handoff on (the default), that identity's self-assignment starts the issue's task once. It never wakes an existing task because the bound bot writes as the same identity.

Quiet checks, superseded assignments, resolved issues, and the connection's own echoes do not start a model turn. An overlapping, durable reconciliation cursor uses the same admission path for missed activity.

Reconciliation also refreshes resolution for existing links, including completed and cancelled tasks. A whole-project scan checks its linked issue IDs, and an explicit issue-ID scan checks its allowlist. These reads cover quiet issues and provider changes older than the activity cursor. Only a verified issue snapshot within the current binding and no newer than the scan boundary can update stored resolution. An absent or failed read supplies no new evidence. In a whole-project scan, failed resolution-only reads are reported and retried while verified snapshots and completed activity scans can still commit. A failed activity scan retains its cursor for retry and can still commit verified resolution-only observations. Resolution-only observations leave Fleet task state, wake admission and acceptance notices untouched.

Fleet retains at most one task per YouTrack instance and immutable issue ID. Event receipts and task wake admission commit together. Integration messages and YouTrack comments use fixed wording and stable references. Issue prose, user details and attachments stay in YouTrack during intake. Tasks created in projects with automatic acceptance enabled follow project acceptance policy and any explicit task requirements. Other projects default to human acceptance.

`task_create` accepts optional `youtrackIssue` as a readable key or immutable issue ID. Fleet verifies the issue within an active binding for the task's project before opening the write transaction. Task creation, correlation and the link notice commit together. Existing correlations follow the [task creation rules](#task-creation). Task titles are free text.

Fleet owns closure for linked issues. Task acceptance and the final YouTrack notice are recorded in one transaction when the binding is connected. The coordinator posts the accepted task link with a durable marker and records the comment receipt before attempting closure. It checks the current binding and issue state, applies `State Done` if the issue is still open and confirms closure by reading back its resolved timestamp. A retry reuses the stored comment receipt and checks current issue state before applying the command again. Closure uses the binding's project grant for YouTrack commands.

## Task creation

Pass a `requestId` of up to 200 characters once per intended task. The same directing identity can retry the same body after a timeout, cut reply or 5xx. A replay reads the original task in the caller's current scope and returns `created: false`. Reusing the ID with a different body returns 409 with “Request identity conflict” and the original task code. A new task returns `created: true`. Omit the ID to create without retry protection.

A `youtrackIssue` already linked to an open task the caller can see returns that task with `created: false`. If its task is closed or outside the caller's scope, the 409 names the task code.

Every create reply includes up to three other visible open tasks in the same project created in the last 24 hours with the same title after trimming, collapsing whitespace and ignoring case. Each match includes its code, state, creator and creation time. Similarity never prevents or delays dispatch. A Problem keyed to the group's oldest task lists the codes, creators and whether agent runs started, and asks the operator to cancel the newer one if it is not needed. Further matches update that Problem and increase its count. The Problem clears when at most one member is open and stays closed after a person closes it.

## Task states

The [Fleet contract](../../fleet.md#task-states) defines the shared state meanings.

### Delivery and proof

A task is delivered when its change merges or its result is accepted. The
[owner decisions](../design-system/decisions.md#2026-12-09-task-delivery-and-proof)
record the scope and subsequent amendments.

- Delivery records the observed change stage as not delivered, merged or
  installed. Acceptance can establish delivery without a forge change.
- Proof records proven, not yet proven or cannot be proven. A named evidence
  gap explains why proof is missing. A later successful check clears the
  mark when it proves the same delivery under the task's verification policy.
- Lists and Home show Moving, Waiting for you, Delivered or Lost. Delivered
  carries an unproven mark when proof is missing. An undelivered task is
  Lost when its lifecycle ends in failure or cancellation. Human decisions
  and pauses need attention. Other open work is Moving.
- Historical reconciliation uses `complete_with_gap` after confirming merge
  in the forge and installation in the release record. Keep the named gap
  and report unconfirmed deliveries in the audit. The delivery observer can
  retain newly matched evidence for a failed task without reopening it.
  The task-code path covers tasks still failed from the historical audit snapshot.
  An exact Fleet PR URL can identify an older or competing match. Fleet checks
  the project and task link, confirms the merge in the forge, and verifies that
  the installed release contains that merge.
  A project operator confirms the named gap and Fleet keeps a check key
  bound to the installed change for later observations. Newer failures use
  current task recovery.
- The [daily summary](telegram-cards.md#daily-summary) includes lost failures
  without triage, pauses with actor and reason, and waits addressed to a
  stopped bot in its Lost or stopped section.

A failure after the merge or acceptance reads “delivered, late error:
<cause>”. The run retains its failed state and cause. Fleet links the
execution to its confirmed Bugsink issue. It looks up the retained event
when an alert is missed and retries missing events with the same identity. Late errors count in execution history and are excluded from failure counts,
run-health failure rates, the burst breaker and task-failure triage. They
start no recovery.

### Lifecycle transitions

Show wait reasons and release conditions. Missing executors, environments, access or capacity keep unstarted tasks queued and show the prerequisite.

An idle conversation does not prevent automatic worker start on an otherwise eligible queued task. Preserve existing or queued work and the linked Fleet designer reservation used by the attach-then-send flow.

An eligible technical blocker is recorded on its task together with a durable wake in the authorized, unpaused bot's task conversation. The bot must use the mapped PM profile with Fleet operations and its director must have current project access. Fleet checks that grant separately from the worker's row scope. Candidate selection and wake admission remain scoped to the task's project. Fleet queues the wake behind active or older queued work and preserves pending transitions. Before starting a queued wake, Fleet rechecks the question's state and addressee, the PM profile and the conversation's project. Fleet cancels a stale wake and records a failed wake when a transition makes the route ineligible.

For a worker that reported a still-open publishing blocker with an exact head, prefer the eligible bot already assigned to that Problem when its project, task, session and execution match the question. The original Problem and its evidence continue to govern delivery recovery. Otherwise use the task's existing PM routing.

If PM selection is unresolved and exactly one open publishing Problem, owned or unowned, with an exact head matches the ask's project, task, session and execution, retain the technical blocker text and routing reason on that Problem. Return `state: "routed"` with its `problemCode` and ID. Replaying the same request returns that route without another question or Problem. The existing owner bot and the delivery evidence govern the next action. An unowned Problem, such as one raised while its duty bot was paused, waits for the owner or for the duty bot that adopts it. The attachment preserves task holds, the Problem's phase and the duty bot's pause. A missing or ambiguous Problem route uses the existing task recovery path. Wake admission refusals also use task recovery. Use an owner authority or access blocker only for a genuine decision requiring that grant.

Answered agent questions and operator decisions durably wake the asker. Without an asking session, a task question wakes the latest eligible worker or PM when the task is idle. A worker is eligible for this fallback once any required design selection exists. Recovery and delivery decisions use their own paths. An accepted design offered by the Fleet designer advances to [implementation](../design-system/README.md#task-stages). Rework wakes the proposing conversation.

An active asker can acknowledge the answer by reading it. Otherwise admit at most one ordinary `reply:<question-id>` message when safe. Other open task questions defer replies to the task's own worker. A bot or side conversation can receive its reply while those questions remain open. A bot watching the task also receives a question-answer signal when it has an open question addressed to it on that task.

Pause defers admission until resume. Closed tasks fence admission. An unavailable session or revoked authority requires a recovery decision for linked open work.

A blocker created with explicit inverse dependency intent atomically links to the named open task in the same project under the caller’s current project grant and with a cycle check.

A question wait requires an open blocking question. When an execution is abandoned, withdraw the agent questions that depended on that execution and settle the task against its remaining work and questions. An unconfirmed active execution retains its last observed state and shows the missing confirmation.

When the last execution ends and no continuation is queued, the task waits for any blocking question or dependency, or for its result, implementation, or recovery under the existing task policy. The lifecycle audit repairs missed transitions from retained execution records, including tasks that already have a recovery Problem. Repair uses the same transition and recovery guards as live execution receipts.

Show review, merge and deployment as operations or stages alongside task state. Merge, publication and deployment use project connections; track their state and results even without an active agent. Running CI or deployment counts as work.

Projects define operations and transition conditions; shared state meanings do not change with the project or its providers.

After execution failure, retain the error and follow project rules: continue automatically where safe and authorized, wait for a required decision, or mark the task failed when work ends without its result.

Pause and cancellation prevent new steps. A paused task with live work shows
“Paused; 1 run still working” or the corresponding count and offers Stop,
which cancels the task. Cancellation requests the stop and the run remains
visible until execution evidence confirms it. The Stop confirmation submits the
observed active count and requires a refresh if the task or count changed.

A host command issued before cancellation may already be in flight. Withhold further delivery of work for that execution, request stop on its owning host, and keep its last known state until execution evidence arrives.

Neither pause nor cancellation rolls back completed external effects. Rollback requires a separate decision.
