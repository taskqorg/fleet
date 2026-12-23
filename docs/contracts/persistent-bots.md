# Persistent bots

Bot memory and session boundaries, wake admission, automation scheduling, and execution attribution. These rules extend the [Fleet contract](../../fleet.md).

A saved bot has a director, allowed projects, Fleet profile, versioned instructions and SOUL, and durable project-scoped memory. Settings and memory grant no new authority. Apply the profile and current grants to placement, runtime, native tools and Code Mode. Pin settings and memory revisions and execution project per turn.

A bot's run controls no bot and needs the owner's grant to merge, deploy or delete (owner decision 2026-12-23). Fleet refuses these to it with 403, whatever its director may do. `go/coordinator/bot_limits.go` holds the list:

- changing the settings, instructions, SOUL, duty or pause of any bot, its own included, and creating one;
- starting or stopping another bot, by `bot_run`, `bot_stop`, `problem_talk` or a stop of a run in the other bot's conversation, and saving another bot's memory;
- starting its own bot while that bot is paused, by `bot_run`, `trigger_run` or `problem_talk`;
- publishing a profile, a skill or another shared definition: the bot proposes it as a pull request in the repository;
- changing the project settings for merge, acceptance, approvals, access or routing. With `project_update` it changes only `name`, `description`, `domain`, colours, context, `environments`, `worktree`, `scripts`, `setupStart`, `cleanup` and artifact rules. A project it creates with `project_create` starts with `integration.autoMerge` off, until a person turns it on;
- changing the tools or the access of a connection, and revoking an access grant (`connections_set_tools`, `connections_set_access`, `access_grant_revoke`);
- answering an approval card, closing a pull request, and deleting a Fleet object, project, definition, account, connection or host;
- the connection tools that merge, deploy or run a pipeline again (`mr_merge`, `auto_merge_enable`, `pipeline_run`, `pipeline_retry`, `job_retry`). The gateway refuses them on the run's token, on every connection.

The project setting `integration.autoMerge`, set by a person, is the owner's grant for merges in that project: `publishing_request_merge` works under it for a bot's run too. The bot hands a refused act up to the coordinator with the reason.

A bot's run is a run in the bot's conversation or one it started, or the worker of a task linked to the bot, by `bot_id` or `spend_bot_id` of its execution: work that a bot started may do no more than the bot. One difference: the worker keeps `pipeline_retry` and `job_retry`, because `publishing_rerun_failed` works on GitHub only and a GitLab worker has no other way to run a failed CI job again. A bot still saves its own memory and manages its own triggers. A person, the coordinator's login and an agent that works for no bot keep their rights.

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
