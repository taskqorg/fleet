# Fleet system management: hosts, cleanup, backups, problems and the audit journal

*   **Author:** Alex Kirs
*   **Status:** Proposed
*   **Date:** 2026-11-11
*   **Linked design:** [telemetry](fleet-telemetry.md). This document owns the audit journal, problems and their routing, and the System screen layout and actions. Telemetry owns spans, the rules pass and the screen's read panels.

--------------------------------------------------------------------------------

## Overview

The owner runs Fleet from the app without a shell: add, pause and remove hosts; free disk; archive and delete test data; see backups and releases; see problems and the bot working on each. Every action is an operation over the shared core ([fleet.md R2](../../fleet.md#principles)), so the PM agent can do what its director can. Every system change is written to one audit journal. Nothing is blocked by built-in rules: destructive actions show a preview, limits are settings with permissive defaults.

### Terms

*   **Archive:** hide an object from default lists; keep all data; reversible with `*_unarchive`.
*   **Delete:** mark an object `deleted` (tombstone): it leaves every view and operation, its references stay valid, its secrets are dropped at once. Owner only.
*   **Purge:** remove tombstoned rows that no other row references, and their stored files. On demand, with a preview.
*   **Reference map:** for each object kind, the tables and columns that point at it. Purge and the delete preview read it.
*   **Problem:** an anomaly with a `cause` key, opened by Fleet from a rule or a direct signal, owned by a bot, closed by Fleet when the cause clears. Not a question.
*   **Audit journal:** the durable record of system changes: who, what, previous and new value, trace link.
*   **Delivered:** a session's result reached its destination: its task was accepted, or its pull request was merged.

## The Problem

*   Hosts cannot be removed. `pds18-program` and `owner-mac-program` sit paused forever.
*   Working-area release follows [the session lifecycle](fleet-host-cleanup.md#10-worktree-lifecycle-for-every-run-kind).
*   Tasks, executions, projects, Lab experiments and connections have no archive or delete. Acceptance runs leave data nobody can clean from the app.
*   System anomalies use the Problems rules below. The nightly PostgreSQL freshness check is specified under Backups.
*   Pre-deploy dumps are managed by self-update. The Fleet PostgreSQL nightly job and restore check are specified under Backups.
*   Changes are recorded in `setting-change` documents for some settings and `transport-audit` for transport; there is no single journal of who did what.
*   There is no System screen.

## Goals

1.  `hosts_remove` with a preview; a removed executor gets 410 and stops.
2.  Archive for every object kind; owner hard delete with preview; `system_purge` with preview.
3.  A worktree is removed as soon as its session is delivered and no `keepWhen` condition holds.
4.  Problems from the [stage 1 telemetry rules](fleet-telemetry.md#6-rules) and direct signals as self-closing rows with a bot owner; Needs you only for what a person alone can give.
5.  Scheduled Postgres dumps with rotation, a restore drill, both shown on screen.
6.  One audit journal for every system operation, by person, agent or Fleet.
7.  One System screen where the owner answers "is the system healthy" and acts.

## Non-Goals

*   Revocation of running work on a grant change ([people access §4](fleet-people-access.md), separate work).
*   Web push, Telegram, email alerts. Web push is later.
*   Time-based worktree expiry.
*   Built-in bans, quotas or confirmation walls. Delete confirmation is an opt-in setting.
*   ClickHouse and Garage backup in this design: spans are telemetry (loss accepted), artifacts already replicate under data foundation §3. Postgres is the state that cannot be rebuilt.

## Critical User Journeys (CUJs)

### CUJ 1: Remove a stuck host

*   **Given:** `pds18-program` is paused with no running work.
*   **When:** the owner opens System, Hosts, Remove; the preview shows 0 executions and 0 sessions; the owner confirms.
*   **Then:** the host is `removed`, its secret and settings are gone, it leaves the host list; its history still names it. A journal entry records the change. An executor still running with that id gets 410 and exits.

### CUJ 2: Clean acceptance data

*   **Given:** project `acc-test` with 40 tasks and 300 executions.
*   **When:** the owner deletes the project; the preview lists counts per kind and stored bytes.
*   **Then:** the project and its tasks and executions are tombstoned. `system_purge {preview: true}` lists them as unreferenced; `system_purge {preview: false}` removes rows and files. Journal entries record both.

### CUJ 3: Delivered worktree goes

*   **Given:** a session's PR is merged and the worktree is clean and pushed.
*   **When:** the coordinator's PR poll sees the merge.
*   **Then:** it sends `teardown`; the executor checks `keepWhen`, removes the worktree and the local branch. The branch stays on the remote until GitHub deletes it; transcript and artifacts stay in the store.

*   **Branch deletion (owner decision 2026-12-21):** the remote branch is deleted after merge by the GitHub "Automatically delete head branches" setting, which is already on for `taskqorg/fleet`. Fleet does not delete it. A cancelled task's branch stays.

### CUJ 4: Backup missing

*   **Given:** the nightly PostgreSQL job failed or its archive is missing.
*   **When:** the backup check sees no completed nightly PostgreSQL dump or its newest dump is older than 26 hours.
*   **Then:** Fleet opens one HAL0 problem `problem:backup:missing`. It clears after two checks see a fresh dump.

### CUJ 5: The PM cleans up for its director

*   **Given:** the owner's PM with `fleetOperations`.
*   **When:** the owner asks it to archive finished Lab experiments older than a month.
*   **Then:** the PM calls `experiment_archive` per experiment; each call writes a journal entry with `actor.kind = agent` and `actor.directedBy = owner`.

## Technical Plan (Architecture)

### Audit journal

**Copy what exists.** The coordinator already writes `setting-change` documents (`target`, `field`, `previous`, `value`, `actor`, `at`; budgets have no `previous` and add `askedBy`; some add `holder` or `projectId`) for hosts, accounts, budgets, people, connections and task director changes, and reads them with `setting_changes`. The journal generalises this: one table, one writer, every system operation.

*   **Table** `journal` in Postgres: `seq bigserial`, `id uuid`, `at timestamptz`, `actor jsonb` (the `Actor` of [definition editors](fleet-definition-editors.md#contract-defs): kind `person|agent|system`, person, `executionId`, `directedBy`), `operation text` (operation name, `hosts_remove`), `target text` (`host:<id>`, `project:<id>`), `project_id text NULL`, `field text NULL`, `previous jsonb NULL`, `value jsonb NULL`, `trace_id text NULL`, `note text NULL`. Index on `(target, seq)` and `(project_id, seq)`.
*   **Writer:** `journal(q, entry)` inside the operation's transaction. If the insert fails, the operation fails (never lost, unlike spans). One entry per changed field for settings; one entry per object for archive, delete, remove, purge (purge: one entry per kind with the count, plus the id list in `value`).
*   **What writes:** every operation whose handler changes state outside task work: hosts, stores, connections, budgets, people, settings, archive, delete, purge, backup, restore drill, worktree teardown by Fleet. Task and execution state changes stay in their own history (data foundation §2), not the journal.
*   **Migration:** existing `setting-change` documents are copied into `journal` once at start (operation `setting-change`; missing `previous` stays NULL; extra keys go into `note` as JSON), the writers switch to `journal`, `setting_changes` becomes `journal_list`. `transport-audit` stays: it is transport evidence, not a change by an actor.
*   **Read:** `journal_list {target?, projectId?, actor?, before?, limit}`, newest first. Owner sees all; others see entries of their granted projects; the `people` target is owner-only (as today).
*   **Spans vs journal:** see [telemetry §7](fleet-telemetry.md#7-spans-and-the-audit-journal). The entry stores `trace_id`.

### Problems: anomalies with a bot owner

An **anomaly** is any signal of a fault or a deviation: a telemetry rule finding, a dispatch stall, a Bugsink issue, a delivery regression, an agent gap class, an active or refused key problem, a failed update. Every anomaly is a **problem**: one row per cause, repeats counted as `×N`, closed by itself when the cause goes. A problem is not a question. A person sees every problem passively; a bot owns it and reacts; Needs you receives only what the owner alone can give, and critical outages. What no bot can act on waits on the coordinator's list.

**Routing rule.**

1. Every problem is visible passively: the Home pulse line counts them, System › Problems lists them. No automation hides one. The [task delivery outcome](../contracts/task-lifecycle.md#delivery-and-proof-states) preserves this visibility when a failure follows delivery.
2. A matching duty bot owns the Problem. The system duty bot (HAL0) is the fallback. The Problem stays unowned when neither is available. No path makes a paused bot the new owner of a Problem: not when one is raised, refreshed, staged or adopted. An unpaused bot of the same duty takes it, or it stays unowned on the coordinator's list; a paused project duty never hands it to the system duty. A work stall leaving the manager stage keeps an unpaused manager when no system duty bot is free. A legacy stall Problem keeps its owner only while that bot is live and holds a Problem duty. The exception is diagnose and recheck, which a person starts: they may still give a paused duty bot an unowned Problem, as T-FLT-771 allows a person to direct a paused bot. Owner decision 2026-12-13 (A): every open Problem has an owner except the exempt sources (watchdog, breaker, reader-watch). A watchdog pass and a duty save or resume give an ownerless Problem to the duty the rules above permit, HAL0 where a system duty is allowed; A does not override the ban on HAL0 taking a paused project's duty, so that Problem stays ownerless on the coordinator's list. A stage or replan state that waits for a person keeps its bot owner and wakes none: the only-you card, critical escalation, duty health and wake batch read the stage and open-question state, not a missing owner. The paused bot keeps its duty for recovery checks, status and diagnostics, and keeps the Problems it already owns. On resume, by a person or by the run-rate breaker, it takes the open unowned Problems its duty names, as when its duty is saved.
3. Needs you receives a problem as an addressed escalation (owner decision 2026-12-23). Somebody who knows it (a person, an agent or a Fleet rule) names what only the owner can give: `money`, `access`, `deletion`, `design`, or `lost_result` (a result would be lost). `problem_escalate` takes it as `need` and refuses an escalation without it; site access, delivery authority and login coverage name it themselves. The text says in plain words what he has to decide. `kind` stays the route of the answer: `only-you`, `product` or `authority`. Kind `coordinator` asks him nothing: it hands the Problem up to the coordinator's list. A run may escalate only a Problem of its own bot. A person or an outside agent may escalate a Problem that they may already update, except a delivery authority decision: its answer works in the owner bot's conversation, so only that bot's run asks it.
4. Nothing else is a question for him. That nobody could act for 30 minutes is no reason: such a Problem waits on the coordinator's list (**The coordinator's list** below). "Should I look?" never qualifies.
5. Signal sources record Problems. A requested review replan opens one Problem after the writer stops and dispatches one independent replan. The watchdog, critical SLA and work-stall escalation rules define when the coordinator creates an addressed question.
6. **Watchdog.** When a duty bot stops working (three runs in a row that were given Problems failed before they could work on them, its trigger fails, or a problem it owns stays `new` for 30 minutes with no run of the bot since it opened), the coordinator raises one critical problem `duty:<bot>:down` with no owner recording the bot, reason and waiting count, which waits on the coordinator's list (a PM can fix the bot or take the duty); an open question about it keeps its text current, without volatile counts or durations. It closes when the bot runs again. After three failed runs it does not close by itself: the coordinator holds it with the last failure, the bot is woken for no Problem, and all its Problems stand on the coordinator's list with that reason. Closing it wakes the bot once; one more failed run brings it back. One item, never one per waiting problem.
7. **Reader availability and one cause, one question (owner decisions, 2026-12-09 and 2026-12-10, D4).** Every open Problem and every open question has an addressee able to act now. On each watchdog pass, if the addressee is a bot that is paused, stopped (tombstoned or missing), or has taken no D2 counting action (phase change other than `stuck`, linked `work`, or open escalation; a note alone does not count) on the item within its escalation time (`duty.newMinutes`, 30 min; critical SLA 15 min), the item moves to another unpaused bot with the duty if one is running. When no fallback bot is running, a miss where a counting action was eligible stays with the duty bot; a Problem with no eligible action becomes one held task in project `fleet` against its rule and links it as `work`. `reader-watch` records grouped unowned `normal` Problems (`problem:reader-unavailable:paused`, `stopped`, `silent`, `recovery-blocked`) updated in place without routing them to HAL0 and without ever creating an owner question; the watch appears as a line in the operations digest / daily reconciliation. An individual `critical` Problem on a person-paused bot that is past its SLA deadline may still ask the owner directly. Every Problem-backed owner question enforces at most one open question per cause via `question.cause`: a count, list, or text change updates the open question in place, keeps the same code, and sends no new notification; question text holds no volatile numbers (the count lives on the Problem). A new notification fires only on a new cause, a reopen after the cause cleared, a rise to critical, or when the earlier card was withdrawn by the coverage reset, by the release that ended the 30-minute cards, or because an agent's or a person's question took its place. An answer sent to a withdrawn or replaced question for the same cause redirects to the current open question for that cause and is recorded. Dropped wakes (including wakes without a trigger) are recorded in `trigger_log`. When every action on a current task-recovery Problem is blocked or needs evidence, the Problem retains the blockers and missing evidence in its note and data.
   A running reader defers a first silence escalation. For an already open silence cause, the watchdog keeps still-overdue items in that occurrence while their reader runs. Starting or ending a turn alone does not clear the cause. Item progress, closure or reassignment can clear it and withdraw its card.
8. **Paused-owner visibility (owner batch, 2026-12-10).** Home's Problem summary and list (`HomeProblemsSummary`, `HomeProblemsList`) also count open Problems whose owner bot is paused or tombstoned without reassigning ownership, so ownership returns on resume. They show `"waiting on you: owner <bot> is paused"` with inline eligible actions (`problem_recover` retry, `bot_resume`). The host row shows readiness probe values from `host_observation.payload.readiness` (`worktree-write`, `forge-login`, harness sign-in) next to `sandboxWriteProof`, using the same `"waiting on you"` predicate when a probe failed and its Problem's owner is paused.

For an `only-you` work-stall escalation with a free-text answer, direct the signed-in owner to the question's **Answer** field in [Questions](../design-system/pages/questions.md). The answer can include exact evidence or identify the specific retained Fleet post containing it. A conversation post leaves the question open, even when it names the question. Recording the answer returns the Problem to duty for reconciliation under the existing recovery and task acceptance rules.

Before escalating, confirm the Problem's `ownerBotId`, inspect open questions on the linked task even when the Problem has no `questionId`, and check for existing authority decisions covering the same delivery. An authorized actor answers an information question through its existing route. Pending owner decisions keep their original answer route and choices. For an answered decision, verify the recorded choice and its scope, then track or verify the remaining work under that choice. If an escalation conflicts with an existing question, Fleet names its question code only when the caller can already read that question. Read back an unconfirmed submission and stop while its outcome remains unknown.

**Table** `problem`: `id`, `seq` (the code `P-<seq>`), `cause`, `source`, `rule`, `project_id NULL`, `text`, `data jsonb` (cause, source, rule, exemplars, hostId, storeId, executionId as today), `state` (`open`, `closed`), `severity` (`info`, `normal` by default, `critical`), `phase` (`new`, `working`, `review`, `watching`, `stuck`, `escalated`, `snoozed`), `snoozed_until timestamptz NULL`, `owner_bot_id NULL`, `note` (the owner's latest one-line note), `work` (`T-…` task code or pull request URL), `question_id NULL` (the open escalation), `count`, `misses`, `opened_at`, `seen_at`, `phase_at`, `closed_at`, `close_reason` (`cleared`, `fixed`, `duplicate`, `tracked`, `nothing-to-do`, `quiet-watch`), `given_to` (the run that has it now), `empty_run_by` (the bot whose run left it without an outcome), `watch_noisy_at timestamptz NULL` (the last watch term ended with events), `seen_read_at timestamptz NULL` (when a Bugsink pass last read the issue), `reopened`. One open row per cause (unique index on `cause` where `state = 'open'`). A cause that returns within 24 h of closing (7 days after a `quiet-watch` close) reopens its row (`reopened + 1`) and keeps its owner, work and conversation; when `work` is set, reopen keeps `work` and `snoozed_until` and wakes the bot only if severity gets worse, the linked task closed, or a non-task fix closed as `fixed` regresses; later it opens a new row.

*   **Writers** keep their names and callers: `problemsSync(source, causes)` for sources that compute a full set each run (`rules`, `delivery`, `grants`): open new causes, refresh present ones, close one absent for `problems.cleanRuns` runs (default 2, avoids flapping). `problemsSet(source, pattern, causes)` for a pass that sees all of one pattern at once (dispatch, pins): absent causes close at once. One-off senders use `problemRaise(cause, ...)` and `problemClose(cause)` and never close each other's causes. A raise of an open cause counts `+1` and refreshes `seen_at`, except a source with its own tally (agent gaps), whose count and last occurrence the problem takes as they are; a Bugsink regression or unmute reopens its row whatever happened before.
*   **Owner bot actions** (`problem_update {id, phase?, snoozedUntil?, note?, work?, close?, giveBack?}`): set the phase, write the note, link the task or pull request, close as `fixed` with evidence, as `duplicate` of another problem, as `tracked` (allowed only when `work` is set), or as `nothing-to-do`. A bot's close needs a `note` (`400` otherwise): what was done, or why there is nothing to do. A run that has ended in Fleet changes nothing any more (`409`). Changes to `phase`, `work`, the holder and snooze deadline write audit rows on `problem:P-<seq>` with the calling run as actor; a note alone does not. The owner may do the same. `problem_escalate {id, kind, need, text, options?}` asks the owner one `operator_decision` question (kind `coordinator` hands the Problem up instead), linked to the problem (`question_id`), phase `escalated`; one open escalation per problem; its answer goes to the bot's problem conversation. Reads: `problems_list {state?, phase?, ownerBotId?, projectId?, minSeverity?, includeSnoozed?, waiting?, before?, limit?}` (newest first, open by default, includes snoozed unless excluded). For the next page, set `before` to the last returned Problem's `code` or `id`. The integer `limit` is 1 to 200 inclusive and defaults to 50. Minimum severity is inclusive. `problem_get {id | cause}` returns the occurrences and linked work.
*   **History (owner decision 2026-12-23).** Every opening, return and close of a Problem, by a run, a person or Fleet itself, writes one audit row on `problem:P-<seq>` in the same transaction; `setting_changes {target}` reads them. `open` has the value `new` or `back`, the Problem text as its reason and, for a return, the previous close reason as `previous`. `close` has the close reason as its value and, as its reason, the close note or, without one, the Problem's note at that moment (the evidence, or which Problem it repeats); for `cleared`, a short sentence why Fleet closed it where the code knows it. Repeats of an open Problem and missed observations write none. The rows outlive the Problem's overwritten fields and the 24-hour change log; Earlier closes are recorded only when a run or a person made them, and a few by Fleet itself under `problem:<id>` instead of `problem:P-<seq>`. A Problem of a deleted project is not opened.
*   **Outcome (owner decision 2026-12-23).** A run remembers the Problems that its wake gave it (`wakeProblems` in the execution's data). When the run ends, each of them needs an outcome, read from the state of the Problem: it is closed, held by the coordinator (**One holder** below), `watching`, `snoozed` (a bot's snooze has a time and something to wait for, below), or it waits for something. One SQL function, `problem_waits_for`, says for what: its linked question, an open task or question that `work` names, a run that `work` names (below), or the live run or open question of the task it recovers. The task that the Problem is about is no such wait, because it waits for the Problem, and neither is a paused task, unless somebody took it over outside Fleet. Each open row shows it as `waitsFor` next to `snoozedUntil`. A note alone is no outcome.
    A Problem without one is pending again and the audit gets a `returned` row on `problem:P-<seq>` with the reason. After a run that ended well (or one whose model refused the content) its wake is `returned`, and the Problem keeps that this bot had one empty run (`empty_run_by`) until an outcome, a give-back or a return from closing. The second empty run turns it `stuck` and hands it up: the coordinator holds it. A failed run or a new wake between the two neither counts nor starts the count again. A failure that says nothing about the Problem (lost host, used-up limit, refused sign-in, restart, stop) does not count: the first gives `interrupted`, tried again at once, a further one or a stop gives `interrupted-wait`, tried again 30 minutes after the last wake. Three such failures in a row raise the Problem about the bot (rule 6).
    **No rest without an end.** Each minute the watchdog returns to its bot (`idle`) every Problem that has a bot, has no wake, holder or live run, and waits for nothing: its task, question or run ended, or a recovery came to nothing. A bot's snooze ends the same way, before its time; a person's snooze keeps its time. The snooze belongs to whoever set its phase or its date last. A Problem that rests at a paused task (named in `work`, or the task that it is about) is not returned: no bot continues that task, so the Problem is on the coordinator's list with the task's code. A stall keeps its own ladder.
*   **Progress signal, not a limit.** A Problem that two runs of its bot left without an outcome, or that stays `working` for 48 h, turns `stuck` and shows loud. [Stuck-cluster summaries](../contracts/fleet-operations.md#hal0-operations-duty) are exempt from the stuck phase. No attempt cap, budget or cooldown stops the bot; [failed reviews](fleet-delivery-pipeline.md#review-rounds-are-bounded) stop nothing either. The daily summary records a replan's task, theme, level and change.
*   **Nobody able to act.** An open Problem in `new`, `working` or `stuck`, or `escalated` with an ended question, with no owner bot, no open linked question that holds work (the `holds_work` flag below, on a live task and problem), no stall ladder and no live run named in its evidence goes to the Problems duty bot after 30 minutes in its phase. PM bots do not work on Problems (owner decision 2026-12-23). Fleet assigns the bot after admitting its Problem turn with reason `owner-deadline`. Without a bot the attempt is recorded as rung `coordinator`, the Problem keeps its phase and waits on the coordinator's list, and the owner gets no card. A refused attempt is skipped for one more limit and never fails the pass. The clock starts no earlier than the coordinator's start, and one pass hands off at most 10 rows, so a deploy brings no burst. Watchdog, breaker, reader-watch, connection-health, stuck-cluster and review replan Problems keep their own route. The hand-off is audited on `problem:<id>` as `owner-deadline`.
    **External takeover.** While a verified [external takeover](../contracts/task-lifecycle.md) covers the run that a task recovery Problem names, the rung is `takeover`, the Problem gets no bot turn, waits for nobody and is not on the list. The rule looks again after one more limit. The Problem's recorded code or state decides, never its wording. Covered: the open pull request taken over (idle, draft or conflict without progress or without a route left, failed or cancelled checks, failed merge queue, ambiguous delivery, blocked or unconfirmed newer head, stale observation, a forge read that failed for a passing reason, a pending decision or prerequisite) or a run that ended without a result, failed or was lost. Not covered: a refusal that needs a person, or one recorded for that change (`delivery-route-unavailable`: access; only the refusals "no other host, no stronger class, no other harness" and "waiting for its review replan" are technical), a cause without a recorded state, an unknown code or refusal, a route Problem with no recorded refusal, another change, a change that is no longer open, and every Problem of another source.
    **The coordinator's list.** `problems_list {waiting: true}` lists the open Problems on which no bot can act: without an owner bot, with an owner bot that is paused, deleted, without a trigger for Problems, or whose runs keep failing (rule 6), about their own owner bot, at rest at a paused task, or held by the coordinator (**One holder** below). A Problem whose named run is lost, or has not started for 30 minutes, is on the list too and stays its bot's. The first page also has `questions`: every open question that holds work, is not the owner's and is not with a bot that runs, whose runs do not keep failing and that an enabled trigger wakes for questions, and every question that two runs of its bot left unanswered (SQL function `question_waiting_since`; [who answers](../contracts/task-lifecycle.md)), with `question_answer` as its action. Left out are Problems with an open question or a live run (not when the run itself is the fault: rules `stuck`, `missing-capability` and `native_inactivity`, and work stalls `handoff` and `silent`), Problems that a live run was given (a note does not take one away from that run), watching Problems, snoozed ones until their time, a covered takeover, a review replan while its reducer works on it (one that offers a restart or a branch to adopt, or whose question ended, is on the list) and the summaries `reader-watch` and `stuck-cluster`. A held Problem is always on the list, whatever its kind; only its own open question, such a live run, watch or snooze with an end keeps it off meanwhile, and for a work stall a takeover of its task, unless somebody handed the stall up for a named need. The stall is back on the list when the takeover ends. One SQL function, `problem_waiting_since`, decides. Each row has `waiting`: the reason, the time it waits from (the latest of its phase, its bot's pause, the hand-up and the end of its last question; turning `stuck` and the steps of a coordinator who holds it are nothing new, so then its opening counts) and the actions that work now for the caller, such as `problem_recover retry` or `bot_pause paused=false`, from the check of `problem_get`. The coordinator reads the list in every pass.
    **One holder.** A Problem has one holder at a time (owner decision 2026-12-23): its bot or the coordinator. The coordinator holds it (`held_by`, `held_at`, `held_need`) after a bot handed it up with `problem_escalate {id, kind: "coordinator", text}`, where `text` says what is needed, or after a person or an outside agent updated a Problem that waits on the list. While it is held, no wake, duty change, resume, 30-minute rule or work-stall stage gives it to a bot, and its bot's own update, escalation and recovery answer 409. So a duty bot that resumes gets back only what nobody has taken; a question that nobody answered stays addressed to it. `problem_update {id, giveBack: true}` returns the Problem to its bot and wakes it; a run inside Fleet cannot give back. Closing ends the hold. The PM bot step of the work-stall diagnosis and the manager stage are not part of this rule yet.
    **Nobody is watching.** The end of a full read (`hasMore` false, no filter but `projectId`) by a person or an outside agent that may recover tasks is recorded in `person_visit`, page `problems-waiting`, or `problems-waiting:<project>` for one project's part. A read in pages counts from its first page. A run inside Fleet does not count. When a Problem or a question on the list has waited for 30 minutes and nobody has read the list since it came there, the owner gets one question: nobody is watching Fleet, and how many items wait. It stays the only one while unread Problems wait, and ends when they were read or ended. His answer (the pause is intended) counts as a read, so only a later Problem brings a new one. A coordinator that reads everything and then stops is noticed when the next Problem has waited 30 minutes, not earlier.
    **Critical outages.** A critical Problem that names something only the owner can do still gets one card after the ladder, linked to the Problem by its cause, also when a paused bot holds it: a full disk, a failed or missing database backup, the telemetry database, and a missing sign-in, key or access right (a placement defect that only a person fixes). The card says what happened and what he has to decide. Every other critical Problem waits on the list, for example a pause that somebody chose or idle work. The card is informational: it never holds work, stops the ladder, blocks recovery or sets a wait reason. A stopped PostgreSQL or coordinator is no Problem row; the monitors outside Fleet report it, and this rule does not touch them.
    `problem_recover` applies task recovery actions to `task-recovery` Problems only; for another source it refuses with a 409 that names the control and actor that apply.
    **Questions beside the card.** The data of a critical card marks it as Fleet's own (`ownerDeadline`); its asker and text do not decide. A question that an agent or a person asks about the Problem ends the card and is a question of its own, with its true asker and its own announcement. The rule never changes, reuses or withdraws such a question. When a Problem without a linked question (a new occurrence, for example) reaches the 30-minute limit while another question about it is open, Fleet links that question, records rung `question` and asks nothing beside it: before the ladder if the question holds work, otherwise in place of the card. When a linked question ends while the Problem stays open, the 30-minute rule applies again from that moment, and the Problem is on the list. Only an answer to a card that Fleet asked holds the rule until new evidence. A question that an older version stored over Fleet's card (asker `fleet`, `holds_work` set) has no mark and counts as the agent's question.
    **Closed Problem.** However a Problem closes, Fleet's own informational owner card about it is withdrawn in the same transaction, with the reason recorded. A question that an agent or a person asked, and a card that holds work, keep their own rules. The stale decision audit applies the same rule to a card whose Problem closed earlier. A reopened Problem starts a new occurrence, so its card is asked and announced again.
    **Answered card.** While the Problem's owner card is answered and its link stands, the deadline does not ask again. Only these end the hold, each compared with the card's `answered_at`: the phase or the note changed after it (`phase_at`, `note_at`), or the Problems duty bot was unpaused (by a person or the breaker, `unpaused_at`) or created after it, or its Problems duty changed in a revision saved after it. A save that leaves its duty alone, or a resume of a bot that was not paused, does not end the hold. A card answered before this rule holds the same way; losing a bot never asks again.
    Observation refreshes and missed observations preserve the last owner-deadline attempt and rung within the same open occurrence. A reopen starts with a fresh clock. A rise to critical clears the previous attempt and rung so they cannot delay the critical route. The existing phase and coordinator-start clocks still apply.
*   **Watching.** Use `watching` when a follow-up observation is needed. Every watching Problem has a term: seven days from entry by default (`problemWatchTTL`, `FLEET_PROBLEMS_WATCH_TTL_MS`). The term starts on entry; the install that added it restarted the term of every existing watch, so none ends at install. Notes, evidence refreshes and repeated updates to the same phase leave the term in place. An event is a change of `seen_at`: a raise of the cause, or for a Bugsink Problem the issue's last event (`last_seen`, written by the `bugsink-resolved` pass). A Bugsink watch ends, quiet or noisy, only on an observation made after its term ended (`seen_read_at`); an unread, failed, stale or `last_seen`-less read proves nothing, so the watch stays until a pass reads the issue, whichever of the two passes runs first. The watchdog decides at the end of the term:

    | Case | Clock | Action | Operator wording |
    |---|---|---|---|
    | Quiet at term end | no event since the watch began (and none in the last term) | closes with `close_reason` `quiet-watch`, note line with term and last event | "Closed as quiet-watch: no event in the watch term of 168h0m0s. Last event <UTC time>." |
    | Event inside the term | term not yet ended, or an event in the last term | nothing: stays `watching`; an event inside the term never closes it | none |
    | Noisy at term end | an event after the watch began, whenever the watchdog first checks | moves to `working`, sets `watch_noisy_at`, one durable wake for the owner bot; `problem_update` refuses `watching` (409) until `work` names an open task; `problem_escalate` clears the mark | wake: "problem watch expired with new events"; 409: "The last watch ended with new events. Link an open fix task in work, or use problem_escalate." |
    | Event after quiet-watch close, within 7 days | 7 days from the close | the same row reopens (`reopened + 1`), keeping owner, work and conversation; Bugsink: the `bugsink-reopen` pass reopens it for a `last_seen` after the close | reopen text names the quiet-watch close |
    | Event later than 7 days | after 7 days from the close | a new occurrence: a new row | normal new Problem |

    The Problem keeps its linked work and evidence. Task recovery Problems cannot enter `watching`.
*   **Snoozed.** An authorized `problem_update` can set `phase: "snoozed"` with an RFC 3339 `snoozedUntil`. A person may omit the deadline to mute indefinitely; a bot may not (`400`), and its Problem must wait for something: `work` names an open task that is not paused and not the one the Problem is about, or an open question, or its own question is open (`400` otherwise). Snoozing a `digest-rules` Problem from a bot requires a non-empty `note` explaining the reason (`400` otherwise). The audit records changes to the phase and deadline. Snoozed Problems stay open and refresh in place without waking duty. A cleared cause still closes them. An authorized update to `phase: "new"` unsnoozes an open Problem and clears the deadline. The phase write is also accepted as a no-op when already new. At the deadline, or when a producer observation raises a snoozed Problem from `info` or `normal` to `critical`, it returns to `new`, clears the deadline and requests a duty wake.
*   **Critical SLA.** An open critical Problem outside snooze with an open owner question that was asked at a lower severity announces it once more. A critical Problem without a question goes the way of **Critical outages** above, after the ladder; a subscription stall Problem waits on the list. Clearing the cause withdraws the open card.
*   **Producer severity.** Critical disk-capacity findings, missing backups, unavailable ClickHouse, down duty bots and the `flow-idle` and `subscription-stall` findings are `critical`. Leftovers, stale YouTrack issues and daily disk-growth findings are `info`. Other Problems default to `normal`.
*   **Antigravity sandbox write.** The capability poll supplies each completed [linked-worktree probe](../contracts/execution-and-dispatch.md#readiness-and-placement). A failure opens or refreshes `host:<id>:antigravity-sandbox-write` with the failing check and assigns it to system Problems duty. A passed probe clears that cause. A missing or in-flight probe leaves the Problem open.
*   **Conversation.** Each problem has one conversation of its owner bot (subject `problem:<id>`), created on the bot's first wake for it or on the person's first message; System › Problems shows it beside the row. The person acts by writing there ("look at the github grants", "not this class"). There is no Investigate or Dismiss button.
*   **Grouping (Alertmanager-style inhibition)** stays: before sync, findings whose subject depends on a firing absence cause fold into it (`problem:host:<id>:silent` absorbs every finding whose rule row carries that `host_id`; `problem:store:<id>:offline` absorbs store errors; `problem:telemetry:clickhouse` absorbs every rule). Folded findings stay in `telemetry_findings` with `groupCause`.
*   **Migration.** Every open or answered question that holds a cause becomes an open problem with the same cause, text, data, project and age; open ones are withdrawn. The cause column of `question` and its indexes are dropped once no writer uses them. Agent gap findings keep their table and link `problem_id` instead of `question_id`; their Investigate step goes (the owner bot investigates).

**Task liveness.** An idle task awaiting a result has a reconciliation item, delivery watch, result offer, genuine owner decision or Problem.

- A Problem closure or confirmed landing of its linked fix records one durable wake per affected task whose latest primary work report names the Problem code. Landing, closure and retries share one receipt per task and Problem occurrence. Closure checks for reports added since landing. The wake names the Problem and uses the existing session and authority. Holds and legitimate waits defer delivery. An unsafe continuation goes to task recovery.
- When a bot pass ends without answering an acceptance offer it received, the coordinator returns the same question and selected result to people. An offer that never reaches a pass follows idle-task recovery. Duty can return the retained offer to people. A fixed-Problem wake deferred by the offer leaves the bot routing audit eligible. Human-required acceptance stays with people.

#### Work stalls

An open task records one current stall with its reason and onset. Fleet observes a worker reporting a blocker, inactivity past `FLEET_TASK_LIVENESS_IDLE_MS` (two hours by default), or a human question waiting 30 minutes. Idle work excludes named scheduled waits and work carried by an execution, queued message, lifecycle wake, delivery watch or human question. Holds, dependencies and admission budgets retain their authority.

Work-stall view requests queue before database checkout and use one shared read slot per coordinator. A cancelled request leaves the queue. After its own authorization, a request can reuse the last successful result for the same caller, authority, and filters if it joined the queue before that read settled. A later poll reads live stalls and recovery controls in the same scoped snapshot.

`balance_view` and `executions_runners` run many sequential queries on one connection, so each waits in its own line before checkout, on the operation route and on host-bound MCP, and holds at most one shared read slot per coordinator. A cancelled request leaves the line; replies and access scoping are unchanged.

**State limits.** Every limit in this section is one constant in `go/coordinator/state_limits.go`, and the minute loop that enforces it reads that constant.

**Execution age.** A live run no longer hides its task. The task's latest primary agent run is a stall when it was placed on a host (a start command names the host) and sent no event for 15 minutes (`handoff`), or when it is `running` with no event for an hour (`silent`). Events reach Fleet through the host outbox, so a handed-out start with no event may be running behind a stuck outbox: it is reported to the ladder and never stopped. Only a start the host never took is cancelled at the handoff limit. Once that cancellation is confirmed, Fleet retries the task once per session through the normal task retry (audit `stall-retry-handoff`); a refused or second expiry follows the stall ladder. This is the only automatic cancel: a silent run is reported to the ladder and never stopped by Fleet. Both clocks start no earlier than the coordinator's start, and one pass opens at most 10 new execution-age stalls. The stalls view also lists, without a Problem, a task whose latest primary run has been preparing for more than 10 minutes or waiting for an hour. Preparing rows show the assigned host or the placement wait. When eligible routes are blocked by quota, the stall and shared balance line name the harness and next observed reset in UTC. Account eligibility and switch points remain owner settings.

A [retained retry refusal](../contracts/task-lifecycle.md#recovery-and-reconciliation) fences automatic retry for its execution. The stall still follows the escalation ladder, and the audit clears it when the condition resolves.

The lost-run pass admits an eligible host-loss continuation in its settlement transaction. The normal task conversation and dispatch carry the work. A loss with uncertain external effects enters the existing duty path with its evidence and reason. See [recovery and reconciliation](../contracts/task-lifecycle.md#recovery-and-reconciliation).

1. For a confirmed failed or incomplete worker turn, the audit applies the [task retry rules](../contracts/task-lifecycle.md#recovery-and-reconciliation). An eligible continuation retains the task session, director and worktree. If continuation is ineligible or the stall persists, wake the task manager. System duty (HAL0) starts with unmanaged tasks. The responsible bot acts in one pass by resolving the blocker, waking the worker, failing the task with a reason, or using `problem_escalate` when only the owner can act.
2. If a stall persists when the manager's pass ends or reaches its 25-minute deadline, wake HAL0. If the HAL0 pass ends or reaches its deadline with a technical stall still present, queue one diagnosis turn for that occurrence in the assigned duty bot’s Problem conversation. A HAL0 pass that leaves the Problem watching keeps its existing deadline. A pass "ends" here only when its run succeeded: a failed, stopped or lost run looked at nothing, so the same stage gets one more pass inside its window, and only the window then moves the stall on. Diagnosis has a 25-minute window to read retained evidence and apply an eligible recovery action, including failing idle work with a reason when recovery is no longer possible. If the pass ends or the window expires with the stall unresolved, the audit records the Problem as stuck and ends automatic diagnosis for that occurrence. The unresolved stall remains visible in Problems and Live. Stuck is not an end: one more 25-minute window later (counted from no earlier than the coordinator's start, at most 10 stalls a pass) the stall moves to the last stage (`owner` in the record), where the coordinator decides. A diagnosis stage with no bot to admit goes there at once. No PM bot diagnoses a stall (owner decision 2026-12-23). When the automatic retry is refused with a 409, the stall's reason carries the refusal to the next actor. If no retry or diagnosis is available, there is no question: the coordinator holds the Problem on [his list](#problems-anomalies-with-a-bot-owner). The duty bot uses `problem_escalate` when it identifies a product choice, owner-only act or authority decision. A confirmed owner-only blocker carries a typed reason for direct owner routing: product, billing, access, connection grant, security or explicit duty escalation. An acceptance is not one: a stall that waits only for an acceptance is the coordinator's. An [expired recovery lease](../contracts/task-lifecycle.md#recovery-and-reconciliation) takes the bot ladder if settlement cannot advance. Reconciliation closes legacy recovery deadline Problems and withdraws their generated owner cards.
3. After an hour with eligible work and no task movement, record one system stall, starting at HAL0. Keep one incident while the condition lasts.

For a stall caused by an open human question, keep the stall visible in Problems and Live and let the existing inbox question carry the decision.

The generated question of the last stage offers eligible retry, diagnosis and cancellation actions. It stands on the coordinator's list and does not stop automatic recovery. Only with a typed owner-only reason is it the owner's question in Needs you and Telegram. Retry admits a continuation with a renewed recovery budget. Diagnosis queues the assigned Problems duty bot in the Problem's own conversation. Cancellation applies the task's normal cancellation control. Fleet rechecks the current stall when an owner answers and records the action with the answer. The audit replaces open Fleet cards that offered passive waiting.

For diagnosis and recheck, a read-only card looks up the visible duty bot's director, project and current profile in the same snapshot and applies the bot authority checks. The answer reloads the full bot and checks its authority before queueing a turn.

**Questions that hold work.** `question.holds_work` is set once, when the question is created (trigger `assign_question_class`, function `question_holds_work_at_creation`). Acceptance, secret, agent question, product, design, review, triage, authority and closed-change decisions and work-stall Retry/Cancel cards set it. Informational cards do not: the 30-minute "nobody able to act" card, a stall card without actions, and watchdog or Problem rule cards. An agent's decision that reuses another open informational card of Fleet sets it and becomes its asker of record; the 30-minute card is never reused, it ends. One rule, `question_blocks_work`, decides whether an open question blocks: its flag is set and its subject is live (task not completed, cancelled or failed, problem open). Three places read it: task recovery control, the owner-deadline ladder stop and the task wait reason `question`. While a Retry/Cancel card is open, only its own answer recovers the task. An open acceptance offer keeps the task's acceptance wait instead of the reason `question`.

Before creating a generic recovery card, Fleet checks the current task and its blocking prerequisites. A paused or held task, or a task with a paused blocking prerequisite, stays quiet. For the same task, failed execution and blocker class, a prior escalation still counts after withdrawal or a change to the task state or wait reason. A new failure follows normal recovery. The duty bot can still submit a genuine owner decision through `problem_escalate` under its existing authority and duplicate checks.

A named schedule that directs observation of the task and its installed change, or a recorded external-authority decision on the exact current delivery, keeps that prerequisite in the recovery Problem. Fleet reads the leading observation directive and first named PR or MR in retained timer instructions. A review refusal on the current published head stays with the typed review replan for that head. If the typed binding is missing, Problems duty receives the exact technical prerequisite. The audit withdraws open generic stall cards for these waits with a reason. Existing decisions, schedules, delivery observations and active runs retain their authority. A prerequisite recorded for routing grants no permission to replay work or act on a forge.

When reading a generic work-stall card, first check scheduled observation. The read can skip looking up a published change if the task is not awaiting review replan and the same permission-scoped snapshot contains neither an applicable authority card nor a recorded review refusal for the task. A failed lookup of those prerequisites uses the normal publishing read. Applying an answer checks the current stall and delivery evidence independently.

Automatic and duty-bot owner escalations include the stalled worker turn's report summary and the Problem's latest note when available. Telegram excerpts each source independently within its card details budget.

A delivery failure opens a system Problem for HAL0. Confirmed send failures retry through the outbox. The task stall clears when the source condition clears. [Live](../design-system/pages/live.md) reads the current count, reasons and times. The audit retains who received each pass.

**Task recovery.** The coordinator routes a missing result, failed run, incomplete worker report, spent recovery budget, failed dependency and blocked continuation to Problems keyed by task and cause. It refreshes the evidence in place and withdraws legacy Fleet-generated recovery cards with the replacement Problem recorded in the audit trail. Existing answers and genuine human questions retain their authority. People-only reads exclude generated recovery cards even while reconciliation is pending.

The assigned duty bot uses `problem_recover {id, action, reason}` against a current open recovery Problem. It can retry an eligible continuation in the existing recovery episode, offer an eligible retained result under the [project and task acceptance rules](../contracts/task-lifecycle.md#result-selection-and-acceptance), complete an eligible installed result with a live-check gap, or fail idle work with the recorded reason. An expired-lease Problem still offers explicit retry when a turn remains and the work is eligible. The retry spends that turn without restarting the automatic window. The coordinator rechecks ownership, project access, task state, current evidence and pending work. Retry preserves the original director and uses the existing session and current grants. The operation preserves Holds and dependencies and never authorizes replay of uncertain external effects. For other decisions the bot uses `problem_escalate` only for a product choice, an owner-only act or an authority decision. See [task recovery](../contracts/task-lifecycle.md#recovery-and-reconciliation) and [HAL0 duty](../contracts/fleet-operations.md#hal0-operations-duty).

A project task operator may use `retry`, `offer`, `complete_with_gap` and `fail` on the project's task recovery Problems. The operator needs a current grant on the Problem's project. A full-access operator can act across projects. The coordinator applies the same eligibility checks as for duty and audits the actual caller. Project duty retains `supersede` and ownership of the Problem until it is resolved. Pending installation and verified delivery follow the ordinary task reducer.

When failing a task whose retry depends on a Problem's open `authority` or `only-you` escalation, include `authorityQuestionId` and describe the prerequisite in `reason`. Follow [failed-task triage](../contracts/task-lifecycle.md#failed-task-triage).

Before calling `problem_recover`, the assigned duty bot or authorized task operator reads `problem_get`. Its read-only `recovery` guidance distinguishes a closed or stale Problem from a current one and shows each action's eligibility or specific blocker from retained evidence. The duty bot can check supersession by passing the candidate `sourceTaskId` and `prUrl`. Eligibility applies to the observed snapshot, and the mutation rechecks current state under its locks.

The preview checks active work linked to the task directly or through a task session. It also checks delegated executions and pipeline jobs linked through that work.

For a visual task, the retained publication lookup scopes source executions to the task before checking the managed publishing audit. An execution's explicit task takes precedence over its session's task.

For an installed task, the non-visual publisher lookup scopes task agent runs before checking the managed publishing audit, recovery progress splits direct and execution-linked required originals and scopes code-review audit rows to forge targets, and the read-only eligibility preview shares task-level readiness checks across actions in the same snapshot without changing authorization, provenance or completion checks.

Read the current task and its latest execution with `task_get`. Read `publishing_status` with the task's `projectId` and `taskId`. Use `focus_set` to include the task's project when session focus excludes it, within existing grants. A failed or unobserved publishing read leaves the status unknown.

For an idle duplicate with no scoped delivery, use `action: "supersede"` with `sourceTaskId` (a completed sibling in the same project, by ID or code), the exact `prUrl` and a reason explaining how the change fixed the duplicate. Fleet requires retained merge and installation proof for a project repository, a current installed rollout and any required live check on the sibling.

Supersession cancels the duplicate and closes its recovery Problem. The Problem note and task audit retain the source task and exact PR. Task acceptance and blocking dependency requirements keep their usual rules.

Skip retry and fail while linked delivery is in `pr_open` (including drafts), `pr_ci`, `mq_wait`, `mq_ci`, `releasing` or `installing`. An offer follows the retained-result eligibility and human acceptance rules. Retry also requires remaining recovery budget and no blocking unreconciled receipt. Wait for the blocking condition to change before repeating a deterministically refused action. Repeating retry cannot restore an exhausted budget.

The read-only preview of Retry on a generic work-stall card checks the worker and diagnosis prerequisites first. It may skip comparing recovery progress when the same snapshot and authority scope contain no prior owner retry receipt for that task. A receipt read error leaves eligibility unknown. Submitting an answer and admitting automatic work each check and record retry evidence through their existing transaction.

<a id="post-release-verification"></a>

**Post-release verification.** For an exact Fleet delivery verified installed on all target hosts, the coordinator allows at most one automatic live-check retry. The first admitted check gets up to 45 minutes. The retry gets up to 45 minutes and ends no later than 45 minutes after the first check's recorded deadline. Already admitted checks retain their deadlines and count toward the two attempts. A reported failure without an eligible evidence gap goes directly to delivery recovery.

If missing evidence such as an unavailable fixture or an expired observation window prevents verification, Fleet completes an otherwise eligible auto-accept task as delivered with a gap. The task retains a link to one Problem. The live check stays unverified.

Later proof clears the mark and closes that Problem under the [task delivery and proof contract](../contracts/task-lifecycle.md#delivery-and-proof-states).

After the verification budget ends, Fleet can settle a retained evidence gap for the exact installed delivery. Duty can also use `complete_with_gap` from current recovery after reviewing the installation, completed work and missing evidence. An accepted check report survives a later unconfirmed process outcome. For an unadmitted check, duty records the observed admission or evidence blocker in the action reason. Fleet carries that reason and the original check into the open Problem. Settlement preserves the execution history, closes superseded recovery through the task transition and starts no verification turn or rollout.

Coding workers never ask the owner to provide, select or authorize a disposable live-check fixture. Use an already authorized fixture or verify what existing tests or read-only observations can establish. If the required live check still needs the fixture, report a `missing_fixture` gap with the exact verification key and the evidence still missing.

An installed visual delivery with an explicitly registered check can receive one [fixture recheck](../contracts/task-lifecycle.md#registered-fixture-recheck) after its original execution confirms `missing_fixture`. The recheck requires a recorded operator decision and retained evidence of an already authorized isolated fixture for the exact signed release. It has its own key and installed-check deadline. The original gap remains in the task history. Independent fixture evidence supports admission. Verification requires the recheck execution's own affirmative report.

Regressions, unclassified failures, manual acceptance and other completion requirements retain their normal controls. An installed delivery stays under delivery reconciliation after the recovery lease expires.

**Duty.** A bot's settings carry `duty.problems`: `system` (true: owns every problem without a project and those of projects no other bot claims) and `projects` (ids it owns). HAL0 holds `system: true` and `projects: ["fleet"]` ([HAL0](../contracts/fleet-operations.md#hal0-operations-duty)). A bot trigger with `ifChanged: ["problem"]` wakes on a new problem it owns or a change of one (a raise of an open cause wakes nobody; the bot's own updates wake nobody); the `needs-you` preset includes `problem`.

Reconciliation preserves the current stall occurrence and its admitted passes while the blocker persists. A repeat observation or a temporary task wake does not restart duty. For configured GitLab CI deployments, let the delivery observer and task reducer settle verified installations. Pending installation is a delivery wait and grants no authority to retry or fail the task.

*   **One batch, one fresh conversation (owner decision 2026-12-23).** The problem changes for one bot go as one message to its problems conversation (subject `problems`). Whatever Fleet itself sends there starts a fresh native session: no earlier turns and no summary of them, only the bot's own memory. A person's message, an answer to one and the result of a run that a person asked for keep the history: they continue the last native session or, after a batch, start one that gets the earlier turns as a handoff. The bot works the batch there and opens a problem's own conversation (subject `problem:<id>`) only for a long investigation; `problem_talk` (a person's words) always goes to the problem's own conversation.
*   **Size.** A batch takes the items that fit into 6,000 characters, about ten Problems with their dossiers and always at least one: work stalls and critical Problems first, then questions, the oldest before the others, then normal and info Problems, each in order of code. The item that waits longest since its bot last had it always has a place, so a stream of more urgent items pushes nothing away for ever. An item that does not fit keeps its wake and comes in the next conversation, right after this one.
*   **Dossier.** Each Problem of a batch says in a few lines why it is in the wake and what it is; since when, when last seen, how often it came back, how it closed and the last close reason; links to its evidence (address, run, trace, task); which runs and people worked on it, the last note, why the last run left it, and the run that it waited for with its report; what is open for it (`waitsFor`, `work`). It holds names and links, no copies: `problem_get`, `execution_status` and `task_get` read the records. Texts that Fleet did not write itself (Problem texts, notes, questions, reports) stand in quotation marks on one line, and the batch says that they are data.
*   **Questions ride in the batch.** An open question addressed to a bot that takes Problems is an item of the same batch, also one about a technical blocker of a task; it wakes the bot by itself, without a Problem. An unanswered question is treated as a Problem without an outcome: after a run that worked it comes back at once, and after the second one it is on the coordinator's list. After a run that failed or was stopped it comes back 30 minutes later, after a lost one at the next pass.
*   **Results ride in the batch.** A Problem waits for a run only when its `work` names the run's id; the other Problems of the batch need an outcome of their own. It may name only an agent run that its bot started and that is not over: `problem_update` refuses every other id and says what to do. Such a wait is an outcome from the start, also while no host has the run. The end of the run, in any way, makes the Problem due (`run-ended`, at the latest `idle` at the next pass), and the batch has the run and its report. When the run is lost, or has not started for 30 minutes, the Problem is also on the coordinator's list until the run goes on or `work` changes; it stays its bot's. The end changes only the Problem: the conversation that started the run gets its message as always, except the bot's own `problems` conversation, where the batch is that message. The result of a run that no Problem names wakes the bot by itself, in a fresh conversation too. When a person asked for the run, also through runs of a bot, the result goes to his conversation with its history, and a Problem that names the run comes with the next batch besides.
*   **Who has an item.** `problem_holder` and `question_holder` answer it for every reader: a live run that was given it, the coordinator (his list), the bot (a wake is pending; for a question, a bot that runs and has a trigger for questions), something that it waits for, or nobody. `run_alive` is the one definition of a live run: it runs, waits for its artifacts, or is preparing with a start command or a dated quota wait. A run whose host was lost is not alive.
*   **Idempotent wakes.** A wake starts nothing unless the batch has something the bot has not seen: a problem's line enters a wake only when it opened, reopened or changed since the bot's last wake about it (`problem.woken_at`), or when the bot never saw it. A wake that would repeat what the bot has (same problems, same phases) records a quiet pass and sends nothing; a batch the bot's conversation is still working on waits for that turn to end and joins the next one.
*   **Quiet wakes.** Each wake of a problem counts one quiet wake; a change of phase or work resets the count, a note does not. The count is shown only: the outcome rule above decides what comes back.

**Run-rate breaker.** No bot has a concurrency cap. When a bot starts more than `breaker.factor` (10) times its usual runs in `breaker.window` (1 h) and at least `breaker.floor` (20) runs, the usual being the median of its runs per hour over its last 168 hours with runs, however long ago, without this window and the windows that ended in an earlier trip; a bot without such a history counts as one run per hour, the coordinator pauses the bot (`bot_pause`, reason `burst`) and raises one problem `burst:<bot>` without an owner: its words name the bot, the rate against the usual and the subjects with the most runs. It is never a Needs you item per run, and it asks no question. Running turns finish. The pause lifts by the owner's word (a person's `bot_resume`, or telling a PM) or by itself after `breaker.coolMinutes` (30): the bot resumes on probation, and if it trips again within the window it pauses again with twice the cool time. The problem closes when the bot has run a full window under the threshold.

**A bot's failed sessions.** A session of a bot whose latest run failed (no question to a person in it) is a problem of that bot, cause `run-failed:<bot>:<plain cause>`, repeats `×N`: Home's Failed group lists only people's own sessions, and an aggregated failure (`…check the host ×N`) shows only as the pulse line's blocker chip.

| Cause | Source | Fires | Built |
|---|---|---|---|
| `host:<id>:{offline,trust,paused,holder}`, `subscription:<id>:not-taken`, `placement:<host>:<harness>`, `budget:<id>:reached` | dispatch | queued work has no candidate | built |
| `placement-defect:<resource>:<code>` | placement defect producer | defect-class refusal persists 5 min on a resource while work is queued/refused. Coordinator startup restores open causes from Problems. A successful start or readiness pass closes the affected Problems as `cleared` and appends the observation to the note. Fleet's GitHub App forge defects require publishing route readiness. A returning `host_forge` refusal reopens only a Problem belonging to the same project. `only_person` defects are `critical` (owner decision, 2026-12-09). `subscription_not_ready` does not open for a login that worked and failed one check without a verdict while its retry (5 minutes later) is due; refusals in that time count towards the 5 minutes. It also closes once the login passes its check on every host that is not removed and no run was refused for 5 minutes. After failed checks without a verdict it is `normal`, stays with the duty bot or the coordinator and does not climb to the owner; a rejected or missing login raises it to `critical`. While the subscription is paused it does not open, and an open one closes at the next login pass | built |
| `problem:subscription:<id>:{limit,paused,not-ready,refused}` | [digest rule `subscription-stall`](fleet-telemetry.md#6-rules) | a subscription cause blocks queued work without a candidate | built |
| `update:<host>:<version>` | direct: refused or failed update in a poll | at once | built |
| `key:<fingerprint>:problem` | direct: an active key records a provider problem | at once. Clears on a newer healthy call, re-enable, disable or retirement | built |
| `problem:connection:<name>:service` | confirmed service failure | closes on the next success. The holder reads it, with the operator taking over while the holder bot is paused. | built |
| `problem:coverage:<host>:<harness>` | [login coverage](../work-allocation.md#requirements) | opens after ten minutes, clears after two clean checks. Duty offers sign-in or leaving the coverage empty until reset. | built |
| `key:<fingerprint>:disabled` | direct: a provider refused a pooled key | at once | built |
| `pins:<kind>:<pull request number>`, `pins:cli:revert:<harness>@<version>` | pins pass | a pin proposal waits (failed, not checked, or its trials cannot start), or is reverted | built |
| `problem:host:<id>:silent` | rule `absence-host` | no heartbeat 3 min (dispatch's `host:<id>:offline` is about placement, this is about the heartbeat) | stage 1 |
| `problem:host:<id>:saturated` | rule `host-saturation` | see telemetry | stage 1 |
| `problem:store:<id>:fill` | rule `store-fill` | free below `free_space_warning` | stage 1 |
| `problem:execution:<id>:stuck` | rule `stuck` | no activity 30 min | stage 1 |
| `problem:execution:<id>:orphans` | rule `orphan` | processes alive after end | stage 1 |
| `problem:resource:failing` | rule `resource-failing` | a resource processor item paused at its maximum retry pause | built |
| `problem:work:stalled` | rule `work-stalled` | a work kit queue whose selection or failure writes keep failing, at the maximum pause | built |
| `problem:backup:missing` | direct: backup check | no completed nightly PostgreSQL dump, newest older than 26 h, or freshness unknown | implemented for pds18 |
| `problem:prices:<provider>` | direct: daily price refresh ([provider pricing](fleet-analytics.md#provider-pricing-refresh)) | an official pricing page cannot be read, lacks a rate for a model that ran and has no price, or shows a changed price or a zero; or a model ran in the last 14 days without a price; closes at the first run without a reason | implemented for pds18 |
| `problem:design-verifier:pin-drift` | direct: pin check every 10 min | the host capture pin is neither the deployed release nor the one before it | implemented |
| `problem:backup:drill-failed` | direct: drill | last drill failed | stage 1 (M6) |
| `problem:telemetry:clickhouse` | direct: span writer | 3 failed flushes | built |
| `problem:bugsink:<issue>` | direct: the Bugsink alert webhook ([error tracking](fleet-error-tracking.md#5-alerts-become-problems)) | a new Bugsink issue, or one that regressed or passed its mute; closes when Bugsink reports it resolved | built |
| `problem:delivery:<key>:<metric>` | delivery | a stage or job got slower than its baseline | built |
| `problem:design:<task>:no-pictures` | direct: task lifecycle audit ([design first](../design-system/README.md#design-first)) | a visual Fleet task's designer run succeeded and no decision card or selection followed within 30 minutes (counted from the latest of the run's end, the task's last state change, a card withdrawal and an unstarted request turn), Fleet's one request for pictures included; closes when the card arrives, a selection exists or the task closes, not on a new designer run | built |
| `gap:<class>` | agent gaps | a class above the finding threshold | built |
| `grants:<connection>` | grants | a connection lacks catalogue tools its users call | built |
| `duty:<bot>:down` | watchdog | a duty bot stopped working (rule 6) | built |
| `problem:reader-unavailable:<cause>` | watchdog (`reader-watch`) | open Problems or bot-addressed questions have a paused, stopped, silent or recovery-blocked bot reader with no running fallback duty (rule 7, owner decision 2026-12-09) | built |
| `burst:<bot>` | run-rate breaker | a bot started about 10× its usual runs in an hour; the bot is paused | not built |
| `run-failed:<bot>:<cause>` | sessions | a bot's session failed for this plain cause | not built |
| `problem:<rule>:<subject>` | other rules | see telemetry | stage 1 and 2 |

Not built: the batch conversation, `woken_at`, the run-rate breaker and bot failures as problems (today one conversation per problem and Home lists a bot's failed sessions); System › Problems reads at most 200 open problems.

All numbers are settings with these defaults: `breaker.factor` 10, `breaker.window` 1 h, `breaker.floor` 20, `breaker.coolMinutes` 30, `problems.cleanRuns` 2, `problems.reopenHours` 24, `problems.stuckHours` 48, `duty.downWakes` 3, `duty.newMinutes` 30, `forge.prPollMinutes` 5, `system.confirmDelete` false.

### Hosts

*   **`hosts_remove {id, preview}`** (owner, or the holder for their own host). Preview reply: running executions, open sessions, stores on the host with their bytes and whether another replica exists. Confirm: running executions get `execution_stop` with reason `host-removed` (state `cancelled`, not refused); sessions are marked `host-removed`; the host document gets fields `state: removed` and `removedAt` (hosts are `document` rows of kind `host`); host secret, settings and harness placement are deleted; one journal entry. `hosts_list` hides removed hosts unless `includeRemoved`.
*   **Executor:** a poll with a removed host id gets HTTP 410 `host-removed`; the executor logs it, stops polling and exits 0; the unit uses `Restart=on-failure`, so systemd does not restart it.
*   **`host_diagnose {host, wait?}`** (agent tool and System › Hosts, owner or the host's holder; read). What a person used to read on the host itself, so nobody needs SSH or the host's files: the host's last poll, version and update state; its executor log tail (the last 200 lines of the log file below, each with its UTC time, credentials redacted); its outbox (queued rows per route) and its `outbox_failed` rows of the last day (at most 20: route, status, reason, time); failed transfers of the last day; commands of work still open that the host has not confirmed (a command of an execution the coordinator settled meanwhile is history and stays out); and every queued turn or step with this host among its candidates, with the reason dispatch skipped this host. The coordinator asks the host on its next poll (`PollReply.diagnose`); the executor answers in its following poll (`PollRequest.diagnosis`); the reply waits up to `wait` seconds (default 30) for it. An offline host answers with the coordinator's facts and its latest report with its age. `host_diagnosis {host}` (read) answers the latest report without asking; the host detail reads it, asks with `host_diagnose` wait 0 when it opens, and rereads when a report lands (`host_diagnosis` rows feed the change stream as kind `host`); the coordinator asks every online host every 5 minutes (`FLEET_HOST_DIAGNOSIS_TICK_MS`). There is no Diagnose button (owner, 2026-11-26).
*   **Executor log.** The executor writes every line with its UTC time, a start line (version, host, pid) and one status line an hour (polls, outbox rows, failures), so a quiet log means a stopped executor, never a healthy one. It writes the lines to `<FLEET_DATA_DIR>/logs/executor.log` on every platform (rotated at 10 MB, one previous file kept), the file `host_diagnose` reads, and to stderr as before (the unit's log: `~/Library/Logs/fleet-executor.log` from `deploy/hosts/macos/fleet-executor.plist`, the journal of `deploy/hosts/linux/fleet-executor.service`), so nobody opens either by hand.
*   **Host report never waits on run work or the journal writer.** The poll path is everything done before a poll leaves: the activity list, outbox snapshot, requested diagnosis, update-drain blocker, Antigravity binding probe, capture-stage discovery and the low-disk reading. (a) It reads the journal only through a separate `query_only` WAL handle (`pollDB`), each read bounded by 3 s; it never uses the writer handle. Without that handle, or on a timeout, the field is omitted (the diagnosis is asked again on the next poll), never a wait. Work that needs the writer (the low-disk sweep) runs on its own goroutine, one at a time. (b) `PollRequest.activeExecutions` is required and nullable: `null` means unknown (the executor could not read it in time), never an empty or an old list; every consumer treats `null` as "not asserted" (reconciliation, silent-run detection, browser-site evidence kept). (c) The 3 s poll bounds apply to the poll path only: commands prepared from the journal (capture start) read the writer without a deadline. (d) The command loop is single-threaded and does writer work before each poll, so the host report also has its own heartbeat loop: on a monotonic clock, when the command loop has sent no poll for 45 seconds it sends report-only polls itself (`?report=1`: the coordinator records the report and hands out no command and no login code, since the reply is dropped). A `410 host-removed` answer stops these polls and hands the removal shutdown to the command loop, which owns the runs and starts it before its next tick. At 2 minutes the loop logs a stack summary of the goroutines once per stall; a summary that does not hold every goroutine says how many it shows of the total. A diagnosis built from a failed journal read, or an Antigravity probe whose quota read failed, is omitted, never sent partial. The macOS LaunchAgent uses `ProcessType` `Standard`, because `Background` throttles CPU and IO under load. The home-folder scan (`hostPaths`) runs on its own goroutine and the poll sends its last result (omitted until the first scan ends); on macOS it reads only `/Users`, never `/home`, which is the autofs `auto_home` map: macOS counts it as a network volume and holds the read on a privacy prompt ("access files on a network volume") until someone answers, which silenced owner-mac's polls on 2026-12-16. Agent runs are denied `/home` and `/net` with `/Volumes`. A refused read (EPERM) is logged and leaves the homes unobserved. Host facts that need a file, a process or another service (capabilities, harness and tool versions, Antigravity probe, readiness, stores, project roots, home folders, git connections, load and disk, update state) come from one host snapshot, refreshed off the poll every 5 s with each probe bounded (2 s by default); the poll and the heartbeat only serialize the latest snapshot, and a field no probe answered within 2 minutes is omitted as unknown. The update.json write waits at most 5 s. `TestHostKeepsAnswering` walks the static call graph from the poll and heartbeat entry points and fails on any path to a file or process call. The executor needs no network-volume permission and must never raise a macOS permission dialog.
*   **Store on a removed host:** artifacts with another replica stay readable; artifacts with no other replica are listed in the preview and become `lost` after confirm (data foundation tombstone rules).
*   **Deep purge of a removed host** runs through `system_purge` like every other kind: the host row goes when no execution, session or artifact references it, which for a host with history is never. That keeps history attributable.

### Archive, delete, purge

**Reference map first.** One Go table in the coordinator: for each kind (`host`, `project`, `task`, `execution`, `session`, `experiment`, `connection`, `artifact`), the list of `(table, column)` pairs that reference it, including JSON paths in `document.data`. A test compares it with the schema and fails when a new foreign key or `*_id` column is not listed.

*   **`<kind>_archive {id}` / `<kind>_unarchive {id}`** for project, task, execution, session, experiment, connection: sets `archived_at`; default lists filter it; anyone with write rights on the object. Journal entry.
*   **`<kind>_delete {id, preview}`** (owner): preview returns the counts of objects that go with it (a project takes its tasks, executions, sessions, experiments' trials of that project) and stored bytes. Confirm tombstones all of them (`tombstoned_at`, since `artifact.deleted_at` already records bytes removed by retention; a project's definition row gets `deleted_at` and stays as the reservation of its id), drops secrets (connection keys, run tokens), sends `teardown` for live worktrees, stops running executions (reason `deleted`). A restrictive row-level policy hides tombstoned rows and every row of a deleted project from every read; host calls still see them, so stops and teardowns land. The setting `system.confirmDelete` (default false) makes the app ask once more; the operation is the same.
*   **`system_purge {preview, kinds?}`** (owner): finds tombstoned rows that no live or tombstoned row references (via the reference map), in dependency order (artifact, execution, task, session, experiment, project, connection, host). Preview returns counts and bytes per kind. Confirm deletes rows, then their store objects through the artifact purge path (data foundation §3), then ClickHouse rows with one lightweight `DELETE FROM <table> WHERE execution_id IN (...)` per table per purge (`event`, `measurement`, `span`); coordinator spans without `execution_id` stay (telemetry, no TTL). A store object that fails to delete stays as a purge task retried by the next purge. Journal: one entry per kind.
*   **Built (M2, first part):** `object_delete` for `project`, `experiment`, `task` and `session`, and `system_purge` for `host`, `project`, `experiment`, `task` and `session` (shapes `ObjectDeleteRequest`, `ObjectDeleteReply`, `SystemPurgeRequest`, `SystemPurgeReply` in `contracts/ops-executions.schema.json`; the cascade is `referenceMap` in `go/coordinator/cleanup.go`). Delete refuses (409) while a live row outside the object keeps one of its objects. Prepared project resource summaries (startup flag, off by default) still count a deleted experiment's trials until purge. A task takes its executions (and child runs), questions and artifacts; it stays while a live task depends on it (`task_dependency`), accepted its artifacts, or names it as creator. A session takes its executions, messages and questions; it stays while a live session was forked or created from it, a live task names it as creator, or one of its executions ran for a live task (delete the task first). An open session working for a task keeps it (archive the session first); an archived one outlives the task (the reference goes stale). Definitions: [definition editors, Delete](fleet-definition-editors.md#delete). Not built: `object_archive`, delete of a single execution, connection or artifact, the System screen's Cleanup panel.
*   **Artifact reservation receipts:** archive preserves every receipt. A pending or initiating receipt keeps its execution so cleanup preserves the evidence for reconciliation. A confirmed receipt with no active initiation follows its execution and is removed in the same purge transaction.
*   **Lab:** experiment delete checks scores and recommendations; a recommendation that cites a trial keeps the trial (it stays referenced).
*   **Releases:** current and previous per host, as [self-update prune](fleet-self-update.md) already does. Shown on screen, no new action.

### Worktree on delivery

*   **`cleanup.keepWhen`** (existing project setting, default today `["uncommitted","teardown-failed"]`) gains `unpushed` in its default. The executor reads it from the project payload it already receives; today it ignores the setting and hard-codes two checks.
    *   `uncommitted`: `git status --porcelain` non-empty.
    *   `unpushed`: `git rev-list @{u}..HEAD` non-empty, or no upstream.
    *   `teardown-failed`: an earlier teardown of this worktree failed.
*   **Trigger and Git retention.** Follow [working-area release](fleet-host-cleanup.md#10-worktree-lifecycle-for-every-run-kind) and [inventory reconciliation](fleet-host-cleanup.md#11-inventory-reconcile). A refused teardown records its keep reason.
*   Journal entry per Fleet teardown (`actor.kind = system`).

### Backups

*   **Nightly job:** the PDS18 system timer at 02:30 UTC takes a private full LZ4 archive as `postgres` and publishes it under `/backup/fleet/daily/` after syncing the file. The coordinator observes completed nightly files for freshness.
*   **Restore proof:** a finished dump starts the proof, which restores the newest nightly archive into an isolated PostgreSQL instance using a private socket. The proof records archive bytes, public tables and exact row counts for `schema_migration`, `task` and `execution`. Each proof binds to the exact archive. A failed restore leaves the preceding verified archive available. Dump and proof end before the ClickHouse and Garage backup starts (03:33 UTC, 2 to 3 hours). A timer at 08:15 UTC repeats a proof that did not run or failed; an archive that is already proved is not restored again.
*   **Rotation:** keep the newest daily PostgreSQL archive and one predecessor. Prefer a verified predecessor while the latest archive awaits proof. Retire the host's weekly copies. Pre-deploy retention follows [self-update](fleet-self-update.md#31-layout). Keep the newest ClickHouse copy and default to two dated Garage trees.
*   **Garage restore point:** capture the source object paths before copying. Copy that inventory and independently read and compare the bytes of its objects from the staged tree and source bucket. Verify exact inventory coverage before publishing the tree and pruning older dated backups. Objects absent from the captured inventory are eligible on the next run. The proof receipt records the tree, nonempty object count and bytes. Keep the inventory and raw comparisons on the host.
*   **Run evidence:** the local jobs spool one receipt per backup and proof under the Fleet user's private data directory. If host storage is unwritable, jobs fall back to the Fleet user's runtime filesystem. The coordinator imports both spools into the audit journal and opens a Problem for failures. PostgreSQL retention runs even if a receipt write fails. The provider's daily pull from `/backup` is the off-host copy.
*   **Restore** stays a runbook step (stop coordinator, `pg_restore` into `fleet`), linked from the screen. An in-app restore would replace the database that runs the app.
*   **`backups_list` (target)** returns rows of `backup` with the last drill.

### System screen

One screen (owner decision), from `packages/ui` only, dark theme first. Per-screen buttons stay only where the object already shows (session archive, execution stop).

| Panel | Read from | Actions |
|---|---|---|
| Problems | `problems_list`: owner, phase and note per row, the owner's problem conversation beside it | none: the person writes in the conversation |
| Services | [telemetry §8](fleet-telemetry.md#8-system-screen-read-half) | none |
| Hosts | `hosts_list`, heartbeat readings | pause, resume, remove (preview), rotate secret |
| Stores | `stores_list`, `store_free` | set free-space warning |
| Releases | `hosts_list` versions, current and previous | none (self-update owns it) |
| Backups | `backups_list` | run dump now, run drill |
| Tokens | `connections_token_list` | revoke |
| Cleanup | `system_purge {preview: true}`, archived and deleted counts | purge (preview first) |
| Journal | `journal_list` | filter |

### Changes screen

Requirements for one answer to "is every host on the same setup, and what has not reached it" ([changes](../design-system/pages/changes.md)). Agents and skills travel with each task from the coordinator, so a host needs only the release and the pinned harnesses; a definition change is waiting until its new revision is active, not until a host picks it up.

* **One row per change**, with columns repository, active (the coordinator's store) and one per host:
  * a shipped definition change that is not active yet (`repository-changed`, [definition editors](fleet-definition-editors.md#library)), grouped by the commit or pull request that changed the files ("Skill modern-web-guidance for 9 agents · #672": merged, 0 of 9 active); action: take the repository version;
  * a definition whose repository version differs for another reason (one row each); action: see the change;
  * the release: published, coordinator version, and the version each host runs; action: open a host that is behind;
  * one row per pinned component ([host updates](fleet-host-updates.md#2-one-shape-for-every-kind): agent CLIs in `config/harness-pins.json`, host tools in `config/tool-pins.json`), grouped by kind under the kind's open proposal (`automation/<kind>-pins`: number, the components it changes, stage offline, on hosts, merging, landed, reverting or failed, and its Lab trials passed of total): pinned, the proposal's version with its trial result, and per host on the pin, behind `<version>`, installing, refused `<reason>` or `N of M runs failed` (the pin watch); a kind whose pins are off shows `own` dimmed ("pins off · hosts keep their own"). A host cell opens that host's update history.
* A cell is done, waiting, not reached (with the value it has, such as `1.261119.0`) or not needed. An offline host shows its last heartbeat.
* **Made in Fleet, not in the repository:** counts of store-only agents and pipelines with the ones that ran this month named; action: save to the repository ([CUJ 8](fleet-definition-editors.md#cuj-8-save-what-was-made-in-fleet-to-the-repository)).
* Data: `definition_list` states, `hosts_list` versions and harness reports, the release manifest; `system_changes` `components` joins the release's pin files with the proposals and the pin watch the delivery pass read last (at most once a minute; `go/coordinator/pins_view.go`). Grouping by commit needs the release to record, per shipped definition file, the commit that last changed it; until then a row names the files.
* The System screen's Releases panel keeps its one line per host and links here.
* **Host update history** (System › Hosts › host, Updates): every change of the update result the host reported, newest first, from `host_update_history` (one page per request, loaded on scroll): state, release, the components it brought against the host's last switched release, reason and time on the right; consecutive switches without a component change fold into one `×N` row. A switch to a new release is also an audit journal entry (`host:<id>`, field `release`).

### Operations contract

`$defs` for `contracts/ops.schema.json` (wave 2). `Actor` is the type in [definition editors](fleet-definition-editors.md#contract-defs).

```json
{
  "ObjectKind": {"type": "string", "enum": ["host", "project", "task", "execution", "session", "experiment", "connection", "artifact"]},
  "KindCount": {"type": "object", "required": ["kind", "count"], "properties": {"kind": {"$ref": "#/$defs/ObjectKind"}, "count": {"type": "integer"}, "bytes": {"type": "integer"}}},
  "JournalEntry": {"type": "object", "required": ["seq", "id", "at", "actor", "operation", "target"], "properties": {
    "seq": {"type": "integer"}, "id": {"type": "string"}, "at": {"type": "string", "format": "date-time"}, "actor": {"$ref": "#/$defs/Actor"},
    "operation": {"type": "string"}, "target": {"type": "string"}, "projectId": {"type": "string"}, "field": {"type": "string"},
    "previous": {}, "value": {}, "traceId": {"type": "string"}, "note": {"type": "string"}}},
  "JournalListRequest": {"type": "object", "properties": {"target": {"type": "string"}, "projectId": {"type": "string"}, "actor": {"type": "string"}, "before": {"type": "integer"}, "limit": {"type": "integer", "minimum": 1}}},
  "JournalListReply": {"type": "object", "required": ["entries"], "properties": {"entries": {"type": "array", "items": {"$ref": "#/$defs/JournalEntry"}}}},
  "HostsRemoveRequest": {"type": "object", "required": ["id", "preview"], "properties": {"id": {"type": "string"}, "preview": {"type": "boolean"}}},
  "HostsRemoveReply": {"type": "object", "required": ["id", "runningExecutions", "openSessions", "unreplicatedArtifacts", "removed"], "properties": {
    "id": {"type": "string"}, "runningExecutions": {"type": "integer"}, "openSessions": {"type": "integer"},
    "unreplicatedArtifacts": {"type": "integer"}, "removed": {"type": "boolean"}}},
  "ArchiveRequest": {"type": "object", "required": ["kind", "id"], "properties": {"kind": {"$ref": "#/$defs/ObjectKind"}, "id": {"type": "string"}, "unarchive": {"type": "boolean"}}},
  "ArchiveReply": {"type": "object", "required": ["kind", "id", "archived"], "properties": {"kind": {"$ref": "#/$defs/ObjectKind"}, "id": {"type": "string"}, "archived": {"type": "boolean"}}},
  "DeleteRequest": {"type": "object", "required": ["kind", "id", "preview"], "properties": {"kind": {"$ref": "#/$defs/ObjectKind"}, "id": {"type": "string"}, "preview": {"type": "boolean"}}},
  "DeleteReply": {"type": "object", "required": ["affected", "deleted"], "properties": {"affected": {"type": "array", "items": {"$ref": "#/$defs/KindCount"}}, "deleted": {"type": "boolean"}}},
  "SystemPurgeRequest": {"type": "object", "required": ["preview"], "properties": {"preview": {"type": "boolean"}, "kinds": {"type": "array", "items": {"$ref": "#/$defs/ObjectKind"}}}},
  "SystemPurgeReply": {"type": "object", "required": ["removed", "purged"], "properties": {"removed": {"type": "array", "items": {"$ref": "#/$defs/KindCount"}}, "purged": {"type": "boolean"}, "retryLater": {"type": "integer"}}},
  "BackupKind": {"type": "string", "enum": ["daily", "weekly", "pre-deploy", "drill"]},
  "Backup": {"type": "object", "required": ["id", "kind", "startedAt", "outcome"], "properties": {
    "id": {"type": "string"}, "kind": {"$ref": "#/$defs/BackupKind"}, "path": {"type": "string"}, "bytes": {"type": "integer"}, "sha256": {"type": "string"},
    "startedAt": {"type": "string", "format": "date-time"}, "endedAt": {"type": "string", "format": "date-time"},
    "outcome": {"type": "string", "enum": ["running", "ok", "error"]}, "error": {"type": "string"}, "offHost": {"type": "boolean"}}},
  "BackupsListRequest": {"type": "object", "properties": {"limit": {"type": "integer", "minimum": 1}}},
  "BackupsListReply": {"type": "object", "required": ["backups"], "properties": {"backups": {"type": "array", "items": {"$ref": "#/$defs/Backup"}}, "lastDrill": {"$ref": "#/$defs/Backup"}}},
  "BackupRunRequest": {"type": "object", "properties": {"drill": {"type": "boolean"}, "id": {"type": "string"}}},
  "BackupRunReply": {"type": "object", "required": ["backup"], "properties": {"backup": {"$ref": "#/$defs/Backup"}}}
}
```

Archive and delete are one operation each with a `kind` (`object_archive`, `object_delete`) rather than one per kind: the handler is one function over the reference map. `backup_run` covers both "dump now" and the drill.

### Rights

*   Owner: everything. Hard delete, purge, backup and drill are owner-only.
*   Holder: pause, resume, remove of hosts they hold; rotate their secret.
*   Director or project writer: archive in their projects.
*   PM agent with `fleetOperations`: everything its director may, through the same operations; journal `actor.kind = agent`, `directedBy` set. No extra confirmation unless `system.confirmDelete` is on.

## Alternatives Considered

### Hard delete at once instead of tombstone and purge

*   **Pros:** one step, no tombstones.
*   **Cons:** breaks history: executions, spans and journal entries would point at nothing.
*   **Reason for rejection:** Rejected by author (owner decision): tombstone keeps history attributable; purge removes what nothing references.

### Time-based worktree expiry

*   **Reason for rejection:** Rejected by author (owner decision): delivery is the signal; a time limit would remove work in progress.

### Problems as a separate alert service (Alertmanager)

*   **Reason for rejection:** Rejected by author: the cause-question mechanism exists and gives grouping, single ask and self-close; a second service adds a process and a store.

### Problems as questions addressed to the duty bot

*   **Pros:** the smallest change: dedupe, withdraw and the PM hand-off stay as they are.
*   **Cons:** a fact with occurrences, phases and a watched fix lives as a question with answer buttons; "is this a decision?" becomes "who is it addressed to"; the buttons come back the first time a bot is missing.
*   **Reason for rejection:** Rejected by author (consilium of three models, owner approved 2026-11-26): questions hold decisions only.

### Attempt caps, wake budgets and cooldowns for the duty bot

*   **Pros:** bound cost when a noisy class flaps.
*   **Cons:** an invented limit that stops work the owner wants done.
*   **Reason for rejection:** Rejected by author (owner rule: no invented limits): no progress turns a problem `stuck` and shows it loud; work continues.

### Backups by a host cron script outside Fleet

*   **Pros:** proven, small.
*   **Cons:** invisible to the app; no problem when it fails; no drill.
*   **Reason for rejection:** Rejected by author: the owner runs Fleet from the app; the pass records every dump and drill.

### Physical backups with WAL archiving (pgBackRest)

*   **Pros:** point-in-time recovery.
*   **Cons:** a new tool and a WAL store for a database of a few GB.
*   **Reason for rejection:** Rejected by author: 20/80; daily logical dumps plus pre-deploy dumps cover the loss window the owner accepts. Revisit when the database or the loss window outgrows it.

### Keep `setting-change` documents as the journal

*   **Reason for rejection:** Rejected by author: they cover settings only, live in the generic `document` table without an actor type, and cannot hold archive, delete or purge without stretching `field`.

--------------------------------------------------------------------------------

## Non-Functional Requirements

*   **Never lose the journal.** Entry and change in one transaction.
*   **Preview equals effect.** Delete and purge compute the preview and the effect with the same query; confirm recomputes and returns the actual counts.
*   **Backup safety.** Prune only after a good dump; dumps written to `.tmp` then renamed; checksum stored.
*   **Secrets.** Removed hosts and deleted connections drop secrets at confirm, before purge; the journal never stores a secret value (`value` is `"<dropped>"`).

## Risks & Mitigations

*   **Reference map misses a column.** The schema test fails the build; purge skips rows whose kind the map does not cover.
*   **PR poll rate.** One request per open PR per 5 minutes; GitHub's 5,000 per hour per token covers far more than Fleet's open PRs.
*   **Drill uses disk.** The drill database is dropped at once; a disk-full drill fails, opens `problem:backup:drill-failed`, and the `store-fill` rule shows why.

## Detailed Implementation

Names packages and areas; wave 1 renames Go files.

| Stage | Content | Done when |
|---|---|---|
| M0 Audit journal | `journal` table, writer, copy of `setting-change`, `journal_list`; every existing writer switched | journal rows for `hosts_update` and budget changes |
| M1 Host remove | `hosts_remove` with preview, 410 for removed hosts, list filter | two paused hosts removed from the app |
| M2 Archive, delete, purge | reference map with schema test, `object_archive`, `object_delete`, `system_purge` | owner clears acceptance data in the app |
| M3 Worktree on delivery | executor reads `keepWhen`, `unpushed`, PR merge poll, local branch delete | merged session's worktree gone, branch on remote |
| M4 Problems | `problem` table, writers moved off questions, `problems_list`, `problem_get`, `problem_update`, `problem_escalate`, duty, `problem` trigger kind, watchdog, System › Problems | Needs you on prod holds only owner-level questions; HAL0 takes a new problem, links its fix and closes it |
| M5 System screen | panels of the table above | owner answers "is the system healthy" on one screen |
| M6 Backups | `backup` table, pass, rotation, off-host copy, drill, `backups_list`, `backup_run` | drill passes and shows on screen |

Order: M0 before M1 and M2. M3 independent. M4 needs telemetry stage 1 rules for rule causes (direct causes work without). M5 needs M1, M2, M4 and telemetry §8.

Files and areas:

1.  **Coordinator schema** (Postgres migrations area): tables `journal`, `backup`; columns `archived_at` and `tombstoned_at` on task, execution, session, experiment, connection, `deleted_at` and `purged_at` on the project definition; host documents gain fields `state`, `removedAt` (no migration).
2.  **Coordinator journal area:** writer, migration copy, `journal_list`; replace `setting-change` writes in hosts, accounts, budgets, people, connections and task director code, and the agent-actor path in the router.
3.  **Coordinator hosts area:** `hosts_remove`; 410 in poll handling; list filter.
4.  **Coordinator cleanup area (new):** reference map, its schema test, `object_archive`, `object_delete`, `system_purge`.
5.  **Coordinator problems area (new):** `problems.sync` over `openCauseQuestion`; dispatch stall moves to call it with source `dispatch`; grouping.
6.  **Coordinator forge pass:** PR merge poll; teardown on merge or acceptance.
7.  **Coordinator backup area (new):** pass, rotation, off-host copy, drill, `backups_list`, `backup_run`.
8.  **Executor worktree area:** `keepWhen` from the command, `unpushed`, local branch delete, 410 handling. Remote branches are not deleted by Fleet: owner decision of 2026-12-21, GitHub's "Automatically delete head branches" setting (already on for `taskqorg/fleet`) deletes the branch after merge, and a cancelled task's branch stays.
9.  **Contracts:** `contracts/host-protocol.schema.json` teardown `Command` gains `deleteBranch` (bool; `keepWhen` comes from the project payload); the `ops` `$defs` above go to `contracts/ops.schema.json` in wave 2.
10. **App (`packages/ui`):** System screen.
11. **Docs:** [people access §7](fleet-people-access.md) stall alert points at Problems here when next edited; `docs/designs/README.md` rows for this design and telemetry.

Tests (`tests/go` and package tests):

1.  Journal: a failing journal insert rolls back the change.
2.  Host remove: preview counts; a poll after remove gets 410; history still names the host.
3.  Reference map: a test schema column `foo_project_id` not in the map fails the test.
4.  Purge: a tombstoned project with a referenced trial keeps the trial and the project; an unreferenced one goes with its files.
5.  Worktree: unpushed worktree kept with reason; clean merged worktree removed, remote branch untouched.
6.  Problems: two runs without a cause close it; a host offline absorbs its executions' error findings.
7.  Backup: rotation keeps 7 and 4 and never prunes after a failed dump; a drill on a corrupted dump fails and opens `problem:backup:drill-failed`.
