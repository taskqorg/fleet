# Fleet triggers: one mechanism for timed and change wakes

A trigger puts a message into a conversation, or wakes a bot, when its time comes. It can also require that something in its focus has changed since it last fired. It replaces three hard-coded mechanisms: the session watch (`watch.go`: change kinds plus a timer), the bot's own daily wake and Needs you switch (bot settings `scheduleTime`, `scheduleZone`, `wakeOnNeedsYou`), and bot automations (`bot_automations.go`). Presets are ordinary trigger values kept as files.

## Problem

Measured on prod on 2026-11-25: the conversation timer in C-FLT-592 sends a fixed text every 5 minutes, and each such wake read about 400k tokens only to answer "no changes". Two causes were fixed separately: instructions re-injected each turn (#890) and a handoff that grew without bound after host moves (#891). The third cause is the mechanism itself: a timer wakes the model even when nothing changed.

The three mechanisms do the same thing: at a time or on a change, they put a message into a session. Each has its own table or settings fields, its own scheduler, its own fixed message text in code, and its own request-id prefix (`watch:`, `timer:`, `limits:`, `automation:`, `schedule:`). Queries parse these prefixes with `LIKE` to find the source of a message.

## Decisions (owner, 2026-11-25)

1. **One entity.** A trigger has a target: a session (the message arrives in that conversation, with its context) or a bot (the bot wakes in its home session through `admitBotWake`: a bot run, pause and active-run rules). Schedule, condition, text and state are shared. Only delivery depends on the target.
2. **Events now.** Change wakes (watch kinds, Needs you) move into triggers in the same change as timers and daily wakes. An event trigger is not a separate kind: it is `every` at the pass interval (`FLEET_TRIGGER_TICK_MS`, 15 s by default) with a change condition. A trigger that checks each pass counts no quiet checks. `trigger_list` answers the pass interval as `passMs`, so a client that creates an event trigger (the bot page's Needs you) sets `everyMs` to it, and a view tells an event trigger from a timer by it.
3. **Quiet checks show as one line.** A check that finds no change sends no message and makes no model call. The trigger counts quiet checks since its last fire. The conversation shows one collapsed line, updated in place, for example "Timer: 12 checks without changes since 14:05".
4. **Presets are files.** `config/triggers/*.json`, reviewed by pull request like agent profiles. Project presets come later through definitions, if needed.
5. **The condition is on by default.** Migrated watch timers (the HAL0 5-minute timer included) and the conversation-check preset get the condition "only if something changed". A timer without the condition stays available as an edit.
6. **Old storage goes now.** The `watch`, `bot_automation` and `bot_wake_cursor` tables and the bot settings fields `scheduleTime`, `scheduleZone` and `wakeOnNeedsYou` are migrated; their storage is dropped by a later migration, once no release a rollback may start still reads it (`bot_automation` and `bot_wake_cursor`: migration `20261125T2144Z_bot_run_into_execution`). The operations `watch_get`, `watch_set`, `watch_timer_set`, `watch_stop`, `bot_automations` and `bot_automation_save`, and the `timers` and `automations` of `session_context`, were thin wrappers over triggers until the app moved to the trigger operations; they are deleted. The session view and the bot page read `trigger_list` (a bot trigger's last run is its `lastRun`), the composer edits a trigger with `/trigger` commands ([composer](../design-system/controls/composer.md#commands)), and agents call `trigger_list` and `trigger_save`.

Unchanged defaults: no limits (no minimum interval, no trigger count cap); the same rights as today; the "child session finished" notice (`wake:<execution>`, `agent_turn.go`) and board wakes stay built-in notices, not triggers.

## Bot pause

Owner decision, 2026-12-09 (T-FLT-771). Pause switches off every automation of the bot. This includes every saved rule targeting it or any of its conversations, including rules the bot saved itself, and every built-in automatic wake. A person can still write to the bot or use Run now. An already running turn finishes. Stop remains a separate control.

Fleet keeps requests addressed to a paused bot by another agent or by Fleet, including blocker questions, child results and assigned Problems. The bot screen and the Schedule section show how many requests are waiting and identify them. The sender continues through the existing request flow.

On resume, the bot receives one message about current state and waiting requests. Changes observed during the pause do not replay individually.

One policy decides it (`botTurnAutomation`), read where a turn is created (`agentEnqueue`) and again at dispatch and at the first host handout for a turn admitted before the pause. The bot's line says since when and by whom its automations are paused. A skipped scheduled slot keeps its own row in the rule's log; a change wake, which would recur every pass while its cause stays, is recorded once per rule and cause for the pause.

## Trigger

| Field | Meaning |
| --- | --- |
| `id` | UUID chosen by the caller (idempotent create), as bot automations. |
| `sessionId` or `botId` | The target. Exactly one. |
| `projectId` | The project of the target (row-level security); null for a session without a project. |
| `name` | Shown in lists and in the history line. |
| `presetId` | The preset the trigger was made from; a label only. |
| `text` | The message text. It replaces the fixed texts in code. |
| `when` | `every` (`everyMs`), `daily` (`time` `HH:MM`, IANA `zone`), `at` (one time `at`, RFC 3339) or `manual` (only `trigger_run`). |
| `op`, `opInput` | The entry calls one Fleet operation with this input and has no target ([An entry calls an operation](#an-entry-calls-an-operation)). |
| `ifChanged` | Change kinds: `task`, `question`, `execution`, `host`, `limits`, `problem`, `delivery`. Empty: fire on time without a check. `problem` counts a problem this bot owns that opened, reopened or changed phase, any project or none; a raise of an open cause and the bot's own updates count nothing ([problems](fleet-system-management.md#problems-anomalies-with-a-bot-owner)). |
| `deliveryWatch` | Required with `delivery`: one project ID, the canonical HTTPS pull or merge request URL, and the stages that warrant a wake. The project must be in the target’s focus and the director’s current scope. |
| `shadow` | On a timed change trigger watching task, execution or delivery, record the changes that would send a message with their log sequences and observation time, beside the [signal feed's events](fleet-telemetry.md#shadow-reconciliation) of the trigger's project. The shadow cursor is independent and the trigger sends no messages or model calls. Saving `shadow: false` moves the cursor to the current head and records that position, so nothing observed or missed before it wakes anyone, also through a scan shared with older triggers. |
| `enabled` | Paused when false. A paused trigger keeps every value. |
| `revision` | Optimistic concurrency for saves and deletes. |
| state | `cursor` (change log position), `nextAt`, `lastSlot` (daily date), `fires`, `lastFireAt`, `quietChecks` and `quietSince` (checks without change since the last fire), `lastError`, `limitsSignaled`. |

A session trigger on a bot's conversation for one subject (a problem's) limits task, execution and question changes to the tasks linked to that conversation (`bot_task` with its session): its bot's own trigger wakes it for its subject, and a project-wide watch in every such conversation woke all of them for every change (2026-11-26).

Focus for the condition: a session target uses the session's focus (`focus_set` projects, else every project its director may see), as watch does today. A bot target uses the bot's project.

Coordinator reads use the canonical trigger fields. The migration removes `trigger.task_project_id` only after checking every populated legacy value against the canonical operation and project fields and saving the trigger rows. Before merge and again before installation, confirm that the actual rollback coordinator serves Schedule and runs the trigger and both stall reads on either schema. The [guarded installation](fleet-self-update.md#32-one-run) requires the protected qualification for a full restore-tested PostgreSQL archive from the same source, with a snapshot no older than 24 hours, and one-time first-start approval.

For emergency recovery to an older coordinator that still selects the column, keep a compatible coordinator in service while a reviewed migration first adds the nullable column and restores its value on surviving rows by primary key. Update only that column so other fields and later rows survive. Verify the restored schema and reads before starting the older coordinator. Saved rows are kept for seven days. After that, recover the values from a suitable archive on an isolated database and reconcile by key through a reviewed migration before switching readers. See [migration recovery](../../go/coordinator/migrations/README.md#existing-data) and [backup retention](../contracts/fleet-operations.md#pds18-database-backup).

## Pass

One single-flight pass runs every `FLEET_TRIGGER_TICK_MS` (default 15000; a setting, not a limit) and also when the change stream wakes, which the bot pass does today. For each enabled trigger whose time has come:

1. **Busy target.** If a trigger message of this trigger is still queued for the target, skip the live trigger and keep its state. The next pass covers everything. Shadow checks keep observing while the target is busy.
2. **Condition.** If `ifChanged` is not empty, read the change log after `cursor`. A page holds up to 500 rows of the condition's kinds, without execution rows that carry no signal, and a page that reaches the end moves `cursor` to the head. Other rows never count against the page, so a busy log neither delays a trigger by hours nor prunes a quiet one's cursor. Apply the watch filter: kind in `ifChanged`, project in focus, director scope, own executions and child sessions excluded, and each change classified by the [watch table](fleet-pm-agent.md#5-watch-mode). `limits` adds subscriptions projected empty before their reset, once per reset. A pruned history adds "change history was pruned; re-read your focus".
3. **Quiet.** If nothing remains: increase `quietChecks`, set `quietSince` on the first quiet check, move `cursor` to the log head, schedule the next time. Send no message.
4. **Fire.** Otherwise send `text`, followed by the change list when there is one (`Fleet: 3 changes in your focus: task t1 now failed; …`, IDs and states only). The list covers every change kind (limits aside, each trigger signals those itself) that the target's enabled live change triggers of the same project scope watch, read from the earliest of their cursors; a change counts only for a trigger that watches its kind and has not passed it. Afterwards all of them start after it. A change trigger and a 5-minute check on one conversation then never report a change twice and never drop a reported one. Changes go one message per subject ([conversation model](fleet-conversations.md#rules)); several changes of one subject in one check are one message. A session target gets an ordinary queued message per subject with `sentBy: Fleet`, `source: trigger`, `payload.triggerId` and the idempotency key `trigger:<id>:<slot>:<subject>` (`trigger:<id>:<slot>` for a message without changes). A bot target gets, for each subject, a message in the bot's open conversation for that subject, created when none exists; a subjectless firing goes to the bot's `trigger:<id>` conversation. Each conversation runs its own turn. Not built: today a bot target goes through `admitBotWake` for the first item and queues the others in threads of the bot's Home session (`payload.thread`); [migration](fleet-conversations.md#migration-to-the-conversation-model) step 4 replaces this. Then, when the wake was sent or admitted (a paused bot's skipped wake is a `trigger_log` row only, shown as the trigger's `lastRun`), increase `fires`, set `lastFireAt`, reset `quietChecks`; move `cursor`, schedule the next time.
5. **Error.** Keep the state and write `lastError`; lists show it.

`every` schedules `nextAt = now + everyMs` and is due from half a pass before it, so a trigger every pass checks on each pass. `daily` fires once per local date at or after its time, as bot automations do today (a time that a clock change removes is skipped that day). `at` fires once, on the first pass at or after its time; the time stays in `nextAt` and `last_slot` remembers that it was served, so only a new time fires again. A time that passed while Fleet stood still, or while the target was busy, is served on the first pass after it and the message says that it ran late (later than three passes); a save refuses a new time that has already passed. A wake that could not be sent (a paused bot, an archived conversation) stays due and is sent after the resume, as a late run. With `ifChanged`, a quiet check at that time serves the time without a wake. A change of the kind clears the served mark. Schedule lists it under Next (`Once, <time>`), then for one day as `Ran.` or `Ran late.`, then no longer. `manual` fires only through `trigger_run`.

Conversation watches with different project scopes scan independently. Fleet links each change sequence to its automatic wake in the admission transaction. A later watch skips the sequence once the wake has produced a conversation message. A wake cancelled in the queue leaves the sequence eligible for another watch. A later watch still reports eligible changes outside the earlier watch’s scope. Change retention removes the matching receipts.

A task change records its state at creation and when its state, pause reason or wait reason changes. Each reported transition follows the target's cursor. Title, dependency and derived updates still refresh views. For older rows, only the first change for the task in its latest state transaction can carry that state. A retained trigger message reporting the state to the same target since that transition counts as delivery.

An automatic check consumes an older `waiting` transition without reporting it when the task is already `completed`, `failed` or `cancelled`. The check uses the task's current state even if its terminal transition is on a later stream page. This filter applies to the waiting line alone. The cursor still follows stream order, and terminal transitions, questions and execution failures retain their own eligibility.

A task change is reported on entry into `waiting`, `held`, `paused`, `completed`, `failed` or `cancelled`. Entry into `in_progress` or `queued` is not reported and wakes nobody: Fleet makes these steps itself and they leave nothing to decide. This includes a task a person creates, and a task that resumes after a wait, a pause or a failure. One case is reported: a `queued` task that Fleet does not start, because its start failed (it has a wait reason such as `worker start refused`) or because a bot manages it and starts it. The cursor still moves past an unreported change. The target reads the current state of its tasks with `task_page` at its next wake. Measured on prod over 48 hours to 2026-11-30: 99 of 154 `focus-changes` messages in one conversation reported only routine steps, and 156 of 166 resulting runs wrote under 1k output tokens.

An execution change wakes on entry into the current actionable state (`failed` or `unknown`). The change log records that transition when it happens. Execution details and totals updates still refresh views. Each target consumes the transition through its own cursor. For older rows without recorded transitions, a retained trigger message reporting the current signal to the same target counts as delivery.

The delivery pass records each observed entry into a delivery stage in the change log, in the same transaction as its saved snapshot. Each event identifies the project, canonical pull or merge request URL and entered stage. A change in title, head or metadata within the same stage does not wake a watcher. A failed provider read does not establish a transition. An unreadable previous snapshot leaves its transitions unknown until a valid snapshot establishes the baseline. Delivery filters match all three fields. A watched request belongs to one conversation subject within the project.

A problem phase update within 30 seconds of the same problem’s last automatic batch wake stays pending for the next eligible pass. Further updates use the latest phase. New and reopened problems and work stalls awaiting their manager or system pass may wake immediately. Direct questions and refusal routing keep their existing admission paths.

Automatic task change wakes for PM sessions and bots combine adjacent identical signals for a subject in one batch. If the latest admitted automatic wake from the same trigger revision and subject carried the same signals and the task's wait and pause reasons match, a repeat within two minutes of its admission shares that wake. The window starts at admission and repeats do not extend it. A changed signal, including a different question or execution, gets its own admission. Fleet uses durable message and queue receipts and records the suppression trace in the trigger log. Manual, scheduled and direct messages keep their own admission.

The source of a message is `source: trigger` plus `payload.triggerId`, not a request-id prefix. Queries that ask "is a trigger wake still queued" read `payload->>'triggerId'`.

## Monitoring

`trigger_overview` reads across the live bot and conversation targets visible to the caller under
the same project and target access rules as scoped trigger reads. It gives schedule, last fire and evidence; the Schedule section reads the use and the paused bots from it (owner decision, 2026-12-29: System › Triggers moved there). A paused
trigger or bot reads Paused. Manual triggers read Manual. Missing or stale scheduler observations read Unknown.

- **Overdue:** a timed check is still due three pass intervals after its due time, and a scheduler pass observed
  the schedule over at least that long. A queued wake holding the target is an expected delay. A quiet check
  advances the schedule and is evidence of progress. A daily trigger uses the most recent local slot and the same
  skipped-time rules as the scheduler.
- **Firing too often:** at least six confirmed automatic firings in the last ten minutes and at least twice
  the maximum implied by the schedule (allowing one boundary firing and the scheduler's early-check
  allowance), or at least 60 automatic firings in that window. Daily triggers allow one firing in that window. An interval at or below the early-check allowance
  has no time-based upper rate to compare against. Manual runs and individual subject messages within one
  firing do not contribute. A saved schedule change starts a new observation window.
- The scheduler's latest completed inventory pass establishes coverage. Coverage expires after three pass
  intervals of silence or a failed inventory read. A separate minute pass reconciles confirmed findings with
  System › Problems, one cause per trigger and finding type, assigned by project duty with system duty as fallback.
  The change stream refreshes the overview when coverage is gained or lost. Unknown observations preserve open Problems. Confirmed recovery, pause, deletion and a move to manual clear
  them after the standard consecutive clean observations. The monitor does not change a trigger's settings,
  schedule, or ability to fire.

## Schedule

The [Schedule interaction contract](../design-system/pages/schedule.md#selected-interaction-model) governs the redesign. Presentation changes do not grant mutation rights or change scheduling semantics.

Owner decision, 2026-12-29 (YouTrack FLT-143; the agreement round and its approved revision are in the tight repository, `handoff-2026-12-26/schedule-2026-12-29/`): one section, Schedule, shows everything that happens at a time or repeatedly, in general and by project, and triggers are the one mechanism behind what Fleet itself schedules.

`schedule_view` is its one read, the same for the page and for agents. A row has `id`, `group` (`next` one-time by date, `repeating`, `change`, `notify`, `returning`, `outside`), `name`, `does` (what happens when it is due), `when` (the schedule in words), `state` (`ok`, `late`, `failed`, `paused`, `unknown`) with `reason`, `nextAt`, `lastAt`, `setBy` as a signature, `projectId` and a visible open Problem's code. `timing` names the normalized cadence and change condition. `nextCheck` marks observations such as the release queue check. `lastAt` records the last wake or operation call. `lastResult` projects the latest attributed agent execution in the retained UTC window. A row that a trigger operation can change carries `triggerId`, `revision` and `canChange`; any other row is read only. `projectId` in the request keeps one project's rows. `passes` counts the coordinator's own passes (`every` in `background.go`), which are loops of the program and are not listed.

The optional `entryId` reads one visible rule with its recorded executions and three usage periods. History attributes agent executions to the stored launch trigger and current trigger instance and reads the saved no-action verdict, including missing verdicts. Time-triggered operation history uses the call audit records. A call records its trigger revision so a failure from a superseded revision cannot mark a different configuration as failed. A missing measure or incomplete history stays unavailable. The monitor projects a safe attention reason for the same rule revision. A stale or invisible Problem cannot move an Unknown row into Needs a look.

Catalog sources:

- The rows of triggers, from the read and the monitor states of `trigger_overview` (`overdue` reads `late`, `runaway` reads `failed`), so the caller's project access decides what is listed. A trigger whose last firing left an error reads `failed` too.
- The dates that other records carry are read under each table’s row security. `ScheduleDates` reads a task’s start time, the end day of an active connection key and the end of a balancing setting into `next`. Snoozed Problems with a future return are in `returning`. The projection batches recorded owner names and applies the Problems text visibility rules. Fleet’s own Problems through the outside-agent hub show the code and return time. These rows are read only.
- The outside-agent hub offers `schedule_view` with one `projectId`, as its other summary reads. Rows without a project are Fleet's own and show to a person with full access under project `fleet`; a trigger or a task without a project does not, as it can belong to a conversation outside projects.

- Fleet's own jobs are entries like any other (below): the daily summary, the price refresh, the paid use check and the release, in project `fleet`, read by whoever reads that project.

`schedule_outside` reads the entries that run outside Fleet, from where they run, when the page is opened or an agent asks. Nothing polls it, and `schedule_view` stays on the database, so the page shows the rest at once. Each source has 8 seconds. A failed server read reports the host, observation time and a display-safe cause in `unavailableSources`. The gateway distinguishes an unreadable timer reply from a command that returned no answer. Successful sources still return their rows. A successful empty timer list adds neither rows nor a warning.

- GitHub: the workflows of Fleet's repository that GitHub starts by time (`pins.yml`, `vuln.yml`), and the release workflow on dispatch, with the last finished run of today or yesterday, by the coordinator's keyed read. The catalog uses the last run’s reported event. The catalog and history read all events for each workflow. A missing event leaves the trigger unknown. The release workflow reports the external result of a dispatch. The Fleet release rule reports the queue's own interval and next check. The selected workflow's history covers seven UTC days. Jobs require a run and attempt visible in that workflow's results. For a reader of project `fleet`.
- Servers: the timers of every server that has a server connection, by the fixed read command of `server_timers` through the gateway. For a person with full access only; another reader gets `note`. An agent's run never reads them here: it carries its director's rights, while its own `server_timers` covers only the servers of its project. The read pass is issued for that person (`readTokenForPerson`) under the selected connection's grant and audience, so the gateway's record of the call (a `tool_run` execution) has the person as `directed_by`. Usage summaries name the coordinator as the caller, and History does not list the call. No other server command is reachable from the page.

The outside-agent hub offers `schedule_outside` with one required `projectId` and never lists a server's timers; an outside agent reads those with `server_timers`.

### An entry calls an operation

Decided by the coordinator on 29 December 2026 within the owner's aim of one typical block (tight repository, `handoff-2026-12-26/schedule-2026-12-29/what-an-entry-runs.md`). An entry is a time plus one call of a Fleet operation with its input. The older form, an entry that wakes a bot or a conversation with a text, stays as it is and keeps the change watch (`ifChanged`).

- **Form.** `trigger.op` names the operation and `trigger.op_input` holds its input. Such an entry has no bot and no conversation; it stands under the project its input names (`projectId`), else under `fleet`, and keeps that project. It fires by time only: `daily`, `every`, `at`, or `manual` for Run now alone.
- **The list** (`triggerOps`, `trigger_calls.go`): `task_create`, `pipeline_run`, `bot_run`, `message_send` and `fleet_job`. `fleet_job {job}` is Fleet's own work without a model: `price-refresh`, `paid-check`, `daily-summary`, `release`. It needs full access; an agent of a person with full access may call it, except for `release`, which a run may not start.
- **Rights.** Whoever saves, changes, pauses or runs the entry must be able to write in its project and to call that operation with that input himself: the operation's ordinary gate (`mayCall`). At each firing the call is made as whoever saved the entry last, through `runOp` and the same gate: a person as that person (a login without an address such as `site-agents` too), a run as that run with the agent mark, so an operation closed to agents stays closed to an entry an agent saved, and a run's `message_send` reaches only the conversations its own tool call reaches (`agentBoundArguments`, at save and at the call). An entry Fleet made itself has no saver; for it Fleet calls `fleet_job` and nothing else.
- **Input.** At save the input is decoded as the operation decodes it; a wrong input is refused. An input that a later release no longer accepts fails at the call.
- **Request id.** Where the operation takes a `requestId`, the call gets one made from the entry's id and its time; Run now gets a fresh one. A saved `requestId` never counts, so a repeating entry acts each time, and one time repeated after a stop acts once.
- **One time, one call.** The pass `trigger-calls` marks the time as served, then calls the operation outside any transaction, then writes the result. A stop in between loses that one call; it never makes two. Calls run one after another, apart from the pass that wakes bots and conversations.
- **Result.** A failed call leaves its text on the entry: the row reads `failed`, the monitor keeps Problem `problem:trigger:failed:<id>` until a later call succeeds, and the call is not repeated before the next time. Each call writes one audit line `called` on `trigger:<id>` with the operation, as whom, and the reply or the error. A job that found nothing to do (`nothing` in its reply) writes none.
- **Wait until.** An operation may answer "not now, at this time" (`opWait`). The entry keeps its time unserved, writes the answer down once, shows that time as its next one, and calls again then. The daily summary answers so in the owner's quiet hours.
- **A missed daily time** is served once, late, for every daily entry: before today's time, yesterday's is due when it was never served (Fleet stood still, the target was busy, an operation said wait). Only the last missed time, and none from before the entry was made, switched on or changed.
- **Fleet's own four entries** (`fleet-job:daily-summary` at 09:00 in the owner's time zone, `fleet-job:price-refresh` at 00:30 UTC, `fleet-job:paid-check` at 00:40 UTC, `fleet-job:release` every five minutes, [when a release starts](fleet-delivery-pipeline.md#4-automatic-release)) are made at the coordinator's start in production when they are missing, and steered in Schedule from then on. The summary of one day has one outbox id (`daily-summary:<day>`), so a day never gets two, whoever asks. Run now sends today's summary when none went out, and says so otherwise.

Not built: a change (`ifChanged`) that calls an operation other than the wake; the last reply or a link to the task or run on the row (the audit line has it); an operation picker on the page (agents and people save such entries with `trigger_save`).


## Nightly check

A trigger made from the `nightly-check` preset proves each night that a task goes through Fleet: the bot creates it, and Fleet starts, writes, reviews, merges and accepts it on its normal placement. The project needs `integration.autoMerge` and `integration.autoAccept` true, and a repository that deletes merged branches.

The trigger monitor reads the outcome from the task's own records. Two hours after the firing without an accepted task it opens one Problem per trigger, which names the step (not started, task creation by the bot, write and publish, review, merge, acceptance) and, when the newest run waits or failed, its reason. When the newest run waits, for example on a paused subscription or one at its limit, the step is "not started", with the step that comes next in brackets; the check pauses and resumes nothing. The Problem stays open while the next night runs and clears when a task is accepted, also a late one. A task that is still open the next night stays the one under check. A disabled trigger or a paused bot has no nightly Problem.

## Automation accounting

Owner decision, 2026-12-09 (T-FLT-772). Keep every automation visible on the existing trigger surfaces. The Schedule section (System › Triggers until 2026-12-29) shows each rule's run count, no-action count and share, model API time and subscription-equivalent USD for today, yesterday and the last 7 days, beside its switch (Pause, Resume) and the last setter. The switch uses the existing target authority and revision check. A person who turns a rule off keeps it off across agent saves. Disabling ends automatic admission by the next scheduler pass and leaves already started turns intact. Run now remains explicit.

A completed automation run has no action when it succeeded without a recorded state change or a message to a person. An agent re-saving the rule that woke it does not count. Scheduler checks without a run are separate. Historical runs without a retained verdict, API duration or complete subscription valuation show the affected figure as unknown.

The execution stores the trigger ID or the named built-in wake source in JSON. The existing analytics SQL can group those fields and the nullable quiet verdict, so no duplicate attribution columns are needed. See [Analytics](fleet-analytics.md#analytics_query).

## Presets

A preset is a JSON file `config/triggers/<id>.json` with the trigger fields except target, state and revision: `{id, name, description, text, when, ifChanged, target: session|bot}`. `trigger_save` copies the preset's values into the trigger when the request names `presetId` and omits a field. Changing a preset does not change triggers made from it.

| Preset | When | Condition | Text (summary) |
| --- | --- | --- | --- |
| `conversation-check` | every 5 min | task, question, execution | Review your focus with `task_page` and `questions_list`. |
| `focus-changes` | every 15 s (each pass) | task, question, execution | none beyond the change list |
| `daily-reconciliation` | daily 09:00 UTC | none | Reconcile your project: open tasks, Needs you, runs since the last reconciliation. |
| `needs-you` | every 15 s (each pass), bot target | question, execution, problem | Handle new Needs you entries in your project and the problems you own. |
| `nightly-check` | daily 01:30 UTC, bot target | none | Create and release one task that rewrites `lines/nightly.txt`; stop when one is still open. |

## Operations

Agents first ([R7](../../fleet.md#principles)); the UI moves later (the session context panel and composer editing belong to the UI redesign).

| Operation | Request | Reply |
| --- | --- | --- |
| `trigger_overview` | Empty | Visible triggers with state, schedule, recent evidence, and open Problem code and owner when available |
| `schedule_view` | `projectId?` | Every entry of the [schedule](#schedule), one row shape, and the count of the coordinator's own passes |
| `schedule_outside` | `projectId?` | The entries that run [outside Fleet](#schedule): scheduled workflows and server timers, read live. |
| `trigger_list` | `sessionId` or `botId` | triggers with state, `canManage`, presets |
| `trigger_save` | `id`, `baseRevision` (0 creates), target, `presetId?`, fields | the saved trigger |
| `trigger_delete` | `id`, `baseRevision` | `{deleted}` |
| `trigger_run` | `id` | fires now, whatever `when` and the condition say |

The list orders triggers by lowercased name and then by ID. For a bot trigger, it finds the newest visible message by sequence that belongs to the bot's conversations and the current trigger instance and has a visible execution. It compares that execution's timestamp with the timestamp of the latest visible non-shadow log entry for the current instance and reports the later outcome. Legacy messages without an instance use the earliest visible matching queue receipt's creation time, or the message's update time when no matching receipt is visible. Session triggers have no last-run projection in this list.

The message lookup filters by an indexed trigger ID projected from the stored payload before selecting the latest visible wake by sequence. The session, execution and queue receipt stay subject to their existing visibility rules.

Pause and resume are a save with `enabled`. Rights are today's rights: a person who directs the session or the bot (or has full access), and an agent for its own session or for a session or bot its director directs. A wake is a message, not a call: what the woken agent does is checked under its own director, as watch wakes are today.

## Migration

One schema migration:

- Each `watch` row becomes up to two session triggers: its `kinds` become `focus-changes` (every 15 s, `ifChanged = kinds`), and its timer becomes `conversation-check` (`everyMs` from `timerMs` or `pausedTimerMs`, enabled unless paused, `ifChanged = task, question, execution`, text from today's fixed timer text). Both keep the watch's `cursor`, and the timer keeps `nextWakeAt`.
- Each `bot_automation` row becomes a bot trigger with the same id: `schedule` becomes `daily`, `needs_you` becomes every 15 s with `ifChanged` from its event (`all`: question and execution), and `manual` stays `manual`. `instructions` become `text`. The trigger keeps `event_cursor` and `last_schedule_date`.
- A bot whose current settings have `scheduleTime` or `wakeOnNeedsYou` gets the matching bot triggers. Its `bot_wake_cursor` gives the cursor and the last daily slot.
- The `watch` table and the three bot settings columns stay unused (expand only), so a rollback to a release up to five back still starts (`deploy/migrate-check.sh`); a later migration drops them. The settings fields leave the contract now, and the bot editor stops showing them.

The wrappers read and write triggers: `watch_*` uses the session's `focus-changes` and `conversation-check` triggers, and `bot_automation*` uses the bot's triggers with the same ids.

## Not in this change

- UI: a trigger list in the session context panel, the collapsed quiet-check line in the thread, and editing through composer commands. The UI redesign session takes these from the operations above.
- Project presets through definitions.
- Fresh context for a conversation trigger (run the check in a short child session that reports back). A bot target already gives a fresh small context.
