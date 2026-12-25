# Persistent bots

Bot memory and session boundaries, wake admission, automation scheduling, and execution attribution. These rules extend the [Fleet contract](../../fleet.md).

A saved bot has a director, allowed projects, Fleet profile, versioned instructions and SOUL, and durable project-scoped memory. Settings and memory grant no new authority. Apply the profile and current grants to placement, runtime, native tools and Code Mode. Pin settings and memory revisions and execution project per turn.

## Home and spare host

A bot's run in its own conversation goes to its home host: the bot setting `homeHost`, or without one the Fleet server (the executor on the coordinator's machine, as `pds18-state.json` records it). Where neither is known, nothing limits the host. The one other host that may take it is `spareHost`; no third host does, and neither a host the run names nor the host of its last turn changes this (`go/coordinator/bot_hosts.go`). Both are settings of `bot_settings_save`.

- The spare takes the run at once when the home refuses: no login for the agent, offline, paused, or any other refusal that does not end by itself.
- A home that is only busy (overloaded, at its limit of runs, updating) is waited for `spareAfterMinutes` (default 2), then the spare takes the run.
- While the bot is not on its home, its page says why (`bot_get` `hostLine`). The line follows the last placement of a run; saving settings clears it.
- When neither host takes it, the line says the cause of each, that the bot's work waits and who acts; the bot's page and Live show it (`hostBlocked`). Unless both reasons end by themselves, one Problem `bot-host:<bot>` goes to the coordinator's list, not to a bot. It closes when a run is placed.

A subscription binding marked "bots only" ([R3.8](../designs/fleet-lab.md#where-claude-runs-r38)) serves these runs and no other. Task, pipeline, Lab and review runs of a bot are not among them.

## What a bot's run may not do

A bot's run controls no bot and needs the owner's grant to merge, deploy or delete (owner decision 2026-12-23). Fleet refuses these to it with 403, whatever its director may do. `go/coordinator/bot_limits.go` holds the lists.

In the groups of operations that hold access (`contracts/ops-<group>.schema.json` for `accounts`, `people`, `projects`, `bots` and `telegram`, and the operations `hosts_*`) every write is refused, a new operation too, unless `botAllowedOps` names it with a reason. Allowed are asking a person (`access_grant_ask`, `budget_ask`, `connections_key_request`, `project_app_ask`, `service_grant_ask`), reading from a provider or a host (`access_check`, `account_discover`, `subscription_limits_refresh`), `focus_set`, `project_create`, `project_update`, `project_prepare_checkout`, its own `bot_memory_save`, `bot_run`, `bot_stop` and `bot_task_link`, and `youtrack_comment_sync`. `access_check` does not add a check tool to a connection for a bot.

So a bot's run is refused:

- changing the settings, instructions, SOUL, duty, pause, name or picture of any bot, its own included, and creating one;
- starting or stopping another bot, by `bot_run`, `bot_stop`, `problem_talk` or a stop of a run in the other bot's conversation, saving another bot's memory and linking tasks to it;
- starting its own bot while that bot is paused, by `bot_run`, `trigger_run` or `problem_talk`;
- publishing a profile, a skill or another shared definition: the bot proposes it as a pull request in the repository;
- changing the project settings for merge, acceptance, approvals, access, routing or the setup and teardown of a workspace (`scripts`, `setupStart`, `cleanup`): the bot proposes the value to a person. With `project_update` it changes only `name`, `description`, `domain`, colours, context, `environments`, `worktree` and `artifact_rules`; any other setting, also one that Fleet does not know, is refused. A project it creates with `project_create` takes from the bot only these, `repos`, `roles`, `placement`, and `data` when it is `personal`, stricter than the default. Every other setting stays at its default and the reply's `note` names it; `integration.autoMerge` is off. A person sets the rest;
- changing people, groups, accounts, budgets, hosts, project apps and service grants, the tools, access, policy, keys and tokens of a connection, and the audience or life of an access grant;
- answering a question whose answer gives an approval, access, money or a higher limit: an approval card, a delivery authority question, a budget or Lab budget question (`botWithheldAnswers`; a request for site access or a key is answered only outside a run).
- closing a pull request, and deleting a Fleet object, project, definition, account, connection or host;
- the connection tools that merge, deploy, run a pipeline again or change a server (`mr_merge`, `auto_merge_enable`, `pipeline_run`, `pipeline_retry`, `job_retry`, `server_restart`, `server_release`). The gateway refuses them on the run's token, on every connection.

The project setting `integration.autoMerge`, set by a person, is the owner's grant for merges in that project: `publishing_request_merge` works under it for a bot's run too. The bot hands a refused act up: `problem_escalate` with kind `coordinator` and the reason, or, without a Problem in hand, it ends the run with the request in its report. The refusal says so. It also tells a person who asked for the act that he can do it himself, or start a new conversation or task of his own. The refused connection tools are missing from the run's tool list, so one line in the prompt of a run that works for a bot says why (`botLimitLine`; pipeline and Lab runs keep their exact instructions and do not get it).

A bot's run is a run in the bot's conversation or one that works on the bot's behalf: work that a bot started may do no more than the bot. Fleet answers it when it inserts the execution, and keeps the answer in `works_for_bot_id`, empty for nobody. The placement of a run on a task asks once more, because the run gets the task's text as it reads then (`bot_id` and `spend_bot_id` stay the attribution of runs and cost). The bot goes with everything a run starts:

- a task that a bot's run created, in whatever project, whoever starts its worker, and the follow-up task when a person retries it. A link to the bot, or one run that the bot starts, does not make a person's task the bot's: only that run and what it starts count;
- every run on a task whose title, expected outcome or live check a bot's run wrote last, because Fleet puts the task's text at the head of each. A person's later change of that field makes it a person's text again. A task that a person created and no bot's run wrote to stays free. Fleet records each edit in `audit_log` (field `edited`, the names of the changed fields);
- a conversation it opened, forked or delegated, with or without a task, a pipeline run with its steps, and a Lab experiment;
- the run that its message or board post starts in another agent's conversation, and the recovery turn that it asks for with a reason: that one run, not the person's later ones. A run follows the one whose message starts it, also in a conversation that a bot opened: a person's message there starts the person's run. Only the bot's own conversation stays the bot's. A message with `delivery: steer` joins a running turn only when that turn is limited too or the message does not work for a bot. Else it waits and starts its own, limited turn, and the running turn stays free (`limitsSteer`). `steer` is the only command that puts text into a running turn. Any other message waits for the next turn, and a run that reads a board, an answer, a conversation or a changed task with its own tools is not limited by what it reads;
- the run that a trigger starts, when a run that works for the bot saved the trigger last or fired it. A trigger that a person saved and that fires by its clock stays the person's;
- the turn with which Fleet goes on with such a run: its replacement after a lost native session, the answer to its question, the result of a child or a conversation that it opened, a move to another project, a start that Fleet took back.

Every start names its starter (`starter` in `go/coordinator/bot_limits.go`): a run, a person, or Fleet itself with a reason from a short list. `executionInsert` refuses a run without one, and the functions that send a message or start a turn take it as an argument. What waits before a start keeps the starter of the act that made it: a queued message stores it in `startedBy`, and the new execution keeps it in its data. The rules:

- the starter is whoever wrote the text that the run gets; a person who sends, posts, answers or retries something of his own is that writer, also in a conversation that a bot opened. In a request that a run makes, a start by Fleet is that run's too;
- Fleet itself is a closed list of names (`fleetActor`): `fleet`, `operator` or no name for a request without a login, and the prefixes `fleet:` and `system:`. A run is a run. Every other name is a login that Fleet admitted: a person, his outside agent, or a machine such as `site-agents` that acts for one. It is free for what it sends, posts, answers, retries or decides, whatever the form of its name. A name that Fleet does not know counts as such a login, because a limit needs a bot's run behind it and a new login must not lose its rights in silence;
- the rule for a takeover outside Fleet asks another question and still counts only a person who is signed in himself;
- the end of a child names two runs: the one that ended, which wrote the report, and the one that opened its conversation;
- an answer names whoever answered and the run that asked. So a person's answer to a question that a bot's run asked gives a limited run: it goes on with the bot's work;
- a task text that a review replan proposed is the replan run's, also when a person accepts it;
- one run of a bot among the starters limits the turn. Fleet joins only its own notices about ended conversations into one turn, never a person's message. The person's next turn is free;
- a start by Fleet alone follows the run that opened the conversation;
- a message that an older release queued without a starter still starts. Fleet derives the starter from its sender, for a trigger also from who saved it, for the end of a child from the run that its request id names, else from the conversation's last run, and marks it `fleet:derived`.

A run from before `works_for_bot_id` has its bot in `bot_id` or `spend_bot_id`.

Two ways stay open. A shell on a host with a stored forge or site login can merge, close or deploy with that login's own command, and Fleet does not see it. A YouTrack issue that a bot creates becomes a Fleet task that no run created, so Fleet does not know that its worker works for the bot.

One difference between the bot and the worker of a task: the worker keeps `pipeline_retry` and `job_retry`, because `publishing_rerun_failed` works on GitHub only and a GitLab worker has no other way to run a failed CI job again. A bot still saves its own memory and manages its own triggers. A person, the coordinator's login and an agent that works for no bot keep their rights.

Queued promotion and direct message admission read the bot's director, project, profile, and current settings and memory revisions together. They use that turn context for the authority and compatibility checks and pin it when they admit a run. The same live automation check applies before an automatic turn is admitted.

Give a fresh native thread the memory body once in its instructions. A resumed Codex run with `bot_get` gets stable instructions pointing to that operation and the current memory revision after its request. Other resumed runs keep the body in their instructions.

Set `baseRevision` to the `bot.memoryRevision` read with the edited memory. Identical saves at the current or immediately preceding revision return current memory. Otherwise a stale base or intervening save returns `409 Bot memory changed. Reload before saving`.

On conflict, call `bot_get`, reconcile edits with current `bot.memory` and save using its latest `bot.memoryRevision`.

Bots work in one conversation per subject (task, question, pull request, host or trigger), with the standard queue, sender provenance, transcript, questions and execution links. Managed tasks retain their own Fleet histories.

Resume the native thread when project, workspace, host, profile and account are compatible. Otherwise use a retained handoff scoped to the execution project. Recheck authority before launching queued work or returning historical context or usage.

[PM conversations roll over](../execution-continuity.md#pm-rollover) between turns at a configurable turn or input-token threshold. A fresh native session gets a compact project-scoped handoff. The conversation, queue, workspace and history carry forward.

On an account-only change, resume the account's thread for this conversation if its latest run succeeded on that thread. Include the turns since that run. Other handoffs carry at most the last 12 turns.

Run now, scheduled wakes and new Needs you entries share one flow. Retain wake cause and deduplication identity. Run one turn per conversation and parallel conversations with no per-bot limit. Persist wake and schedule state across coordinator restarts.

Pause blocks future wakes. Stop requests lifecycle cancellation and reports the observed outcome. Runs shows quiet wakes and skipped, queued, failed and unconfirmed work.

A running native agent turn that its host still reports active opens one Problem and receives an
automatic stop after `FLEET_NATIVE_INACTIVITY_MS` without native events. The coordinator uses retained
native event receipt times, or the run's start time before its first event. The default is one hour
and zero disables the watchdog. Host heartbeats, quota readings and process samples do not count
as native progress. The stop preserves queued work and keeps the run active until the existing
stop or loss reconciliation confirms its outcome.

Two consecutive confirmed launch failures of a bot's own turns with the same normalized problem
open one launch Problem for that bot. While it is open, its own failed execution signals cannot
cause an automatic wake, including wakes already queued. A successful native launch or closing the
Problem resets the sequence. Scheduled, explicit and independent change wakes remain eligible.
A bot's inactivity or launch Problem does not automatically wake the affected bot through Problems duty.

Web shows active, waiting and historical managed tasks, bot runs, triggers, questions and errors. Fleet analytics provides lifetime and period wall time, active time, tokens and cost by bot and recorded execution project, with execution links.

Bots → Automations manages independently named, versioned manual, daily and Needs you triggers. Each automation supplies its own instructions, runs in the bot's granted project, and inherits its Fleet profile and tools under current grants.

The event filter selects questions, execution problems, owned problems or any of them in that project; owned problems include those without a project. Add trigger types through the shared operation contract and wake admission. The creation catalog lists only supported types.

Daily schedules use an explicit IANA time zone and fire at most once per local date. Recovery catches up today's eligible slot and skips earlier dates and nonexistent local times.

A retained event cursor and per-automation deduplication identities prevent repeat delivery. An automation starts watching at enable time. Stable event identities survive edits, pauses and restarts.

If a bot is busy, daily and manual wake attempts record a skip. Eligible Needs you work waits for the bot to become free. Pausing an automation suppresses future automatic wakes. Run now is an explicit request. Stop uses the existing execution control.

Run history retains the automation revision, cause, outcome and execution link. Existing bot settings schedules and event wakes keep their saved behavior.

Capture direct and delegated attribution when work is created. Count each execution once and preserve its attribution across reassignment and continuation. Retain cost basis, currency and unknown observations.

Refresh public standard API-equivalent model prices through the scoped, audited [provider pricing workflow](../designs/fleet-analytics.md#provider-pricing-refresh). Preserve historical tariff entries and distinguish subscription equivalents from billed amounts.
