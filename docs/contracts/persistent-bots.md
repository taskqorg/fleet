# Persistent bots

Bot memory and session boundaries, wake admission, automation scheduling, and execution attribution. These rules extend the [Fleet contract](../../fleet.md).

## What a bot does

One row per function and per signal that can reach a bot. A harness column names a fixed limit of that harness and its source; `—` means none known. Results are not kept here: they stay with the check. The [quick check](#check-the-bots) covers the rows whose column names one of its steps.

A new wake cause needs a row here that names it as ``wake `<cause>` `` ([design rule S13](../../go/coordinator/DESIGN_RULES.md)).

| Function | How to cause it | Fleet record that proves it | Claude | Codex | Antigravity | Quick check, or other proof |
|---|---|---|---|---|---|---|
| **Someone reaches the bot** |   |   |   |   |   |   |
| Message | Write in the bot's conversation on the web, or `message_send`; wake `message` | `message` and the run that it started | — | — | Gets the bot's instructions inside the user message, not as system text (`go/executor/harness_acp.go`) | Quick check: hello |
| Picture | Attach it to a message | `message` attachments and the run's start | Opens the file with `Read`, so its profile needs that tool (`go/executor/attachments.go`) | — (also given as image input) | Gets only the file's path (`go/executor/harness_acp.go`) | Quick check: hello |
| File | Attach it to a message, or `artifact_save` then `message_send` | `message` attachments and the run's start | — | — | Gets only the file's path | Quick check: hello |
| Run now | Press Run now, or `bot_run`; wake `manual` | Run history: cause `manual` | — | — | — | Quick check: new conversation |
| Talk about a Problem | Open the Problem and talk to the bot, or `problem_talk`; wake `manual` | Run history and the Problem's conversation | — | — | — | Not in it: same path as Run now |
| Message from another bot or agent | `message_send` to the bot's conversation | `message` with the sending run | — | — | — | Not in it: Fleet answers another agent's `message_send` into a bot's conversation with 403 (`go/coordinator/agent_tools.go`) |
| Mention in a room | `board_post` that names the bot | `board_message` mentions, then a `board-wake:` message | — | — | — | Quick check: helpers |
| Telegram message | not built for saved bots | none | not built | not built | not built | Not in it |
| Voice | not built | none | not built | not built | not built | Not in it |
| Photo or file from Telegram | not built | none | not built | not built | not built | Not in it |
| **Fleet wakes the bot** |   |   |   |   |   |   |
| Rule on a change | A duty, or an automation on questions or Problems; wake `needs_you`, or wake `trigger` where a skipped rule wake names no cause | Run history cause, or `trigger_log` | — | — | — | Quick check: rule |
| Schedule | A daily automation; wake `schedule` | Run history: cause `schedule` | — | — | — | Not in it: the [nightly check](../designs/fleet-triggers.md) proves it |
| Problem | A Problem that the bot owns or diagnoses; wake `needs_you` | Run history and the Problem's history | — | — | — | Quick check: Problem |
| Stalled work | A task or Problem stall; wake `work-stall` | Run history and the stall's record | — | — | — | Not in it: real stalls |
| Owner deadline | A Problem's owner lets its deadline pass; wake `owner-deadline` | Run history and the Problem's history | — | — | — | Not in it: real deadlines |
| Decision recommendation | A decision waits for a recommendation; wake `decision-recommendation` | The question's recommendation | — | — | — | Not in it: real decisions |
| CI, delivery and recovery news | A published change or a recovery changes state | A `wake` or `reply:` message in the conversation | — | — | — | Not in it: task delivery |
| **The bot acts** |   |   |   |   |   |   |
| Memory | Ask it to remember; `bot_memory_save`, `bot_get` | New `bot_memory_revision` with the text | — | A compacted thread can drop the body; it reads `bot_get` again | — | Quick check: hello, new conversation |
| Tool, connection, Code Mode | Ask for a fact that only a tool gives | The tool call in the run's transcript | — | — | — | Quick check: hello (one Fleet tool, no connection), and the working bots' last start record |
| Files and shell in its workspace | Ask it to write a file | The tool call in the run's transcript | Only the profile's native `tools` | Its sandbox | Its sandbox, `accept-edits` (`config/agents/bot-antigravity.json`) | Not in it: by hand in its `fleet-canary` folder |
| Read another project | Ask about it: the reading operations take its `projectId` ([general bots](#general-bots)) | The tool call with that `projectId` | — | — | — | Not in it: by hand |
| Refused act | Ask it to change its own settings (`bot_settings_save`) | The call answers 403 and no new bot revision appears | — | — | — | Quick check: hello |
| Question to a person | `question_ask` | `question` with the run | — | — | — | Quick check: hello |
| Answer | Answer it on the web or in Telegram | `question` answer, then a `reply:` message in the same conversation | — | — | — | Quick check: answer |
| Task | `task_create`, in its own or another project | Task with the creating run | — | — | — | Quick check: answer |
| Helpers | `session_start` | `session` rows with the creating run | — | — | — | Quick check: answer |
| Helper results | A helper ends | A `wake:<execution>` message, once per result | — | — | — | Quick check: results |
| Swarm | The `swarm-coordinator` profile | Board plan and its posts | No shipped coordinator or worker role; verifier only (`config/agents/swarm-verifier-claude.json`) | Coordinator and worker roles (`config/agents/swarm-*.json`) | No shipped role | Not in it: a later swarm check |
| **Its life** |   |   |   |   |   |   |
| Message during a run | Send with Steer while it works | `queued_message` state: `steered` reached the turn, `started` waited | No: waits for the next turn, no protocol session (`go/executor/harness_codex.go`) | Yes | No: waits for the next turn (`go/executor/harness_acp.go`) | Quick check: interrupt |
| Stop | Stop the run, or `bot_stop` | `command` of kind `stop` and the run `cancelled` | — | — | — | Quick check: stop |
| Pause and resume | Pause the bot, let a wake come, resume | `trigger_log` skip while paused, then one `bot-resume:` message | — | — | — | Quick check: pause |
| New conversation | Run now, or start a conversation | A new conversation with its own native thread | — | — | — | Quick check: new conversation |
| Same thread goes on | Write again in the conversation | The run's native session id | — | — | — | Not in it: answer proves the same conversation, not the native thread |
| Branch a conversation | `session_fork` | Fork record | — | — | No native branch: gets a summary (`go/coordinator/agent_context.go`) | Not in it: by hand |
| Long conversation: fresh thread | PM profile only, after 100 turns | Handoff with strategy `pm_rollover` | not built for other profiles | not built for other profiles | not built for other profiles | Not in it: [PM rollover](../execution-continuity.md#pm-rollover) |
| Compaction | The harness does it in a long thread; Fleet has no owner | A harness event in the transcript, where one is sent | — | May drop the memory body (see Memory) | No event known | Not in it: read a real case |
| Lost host | The host stops or restarts | Execution observation and state; the replacement run | — | — | — | Not in it: smoke restart step (`tests/trial/run.ts`, stub Codex) |
| Account at its limit | The account's quota runs out | The run's placement record and wait reason | — | — | — | Not in it: smoke subscription step and placement tests |
| Change of model or harness | Change the profile's model, or pick another for the conversation | The next run's model, and a handoff when the harness changes | — | — | — | Not in it: by hand |

## Check the bots

`bots_check` runs a fixed script on the three [general bots](#general-bots), on request only ([FLT-120](https://youtrack.ufobe.com/issue/FLT-120)). The owner or any agent asks, a bot too; the caller gives no text and no target. A bot's run may not start another bot, so the operation records the request and Fleet's triggers pass runs the script (`go/coordinator/bots_check.go`). One check runs at a time: a second caller gets the running one. `runId` reads a check without starting one. The reply holds the whole check, with the measured minutes.

The bots run the script side by side, and one bot runs its steps side by side. Pause runs after all other steps.

A verdict and a removal rest only on the record that names the check's own act: the call of its run, the request id it made, the run that id started. A tool counts when the run called it directly; the script says so, and a Code Mode job is not judged.

| Step | Signal | Cases, judged by Fleet's records |
|---|---|---|
| hello | A message with a picture of a number and a file with a code | `message`; `picture`, `file`, `memory`: the value is in a memory revision; `tool`: a `project_context` call; `refused`: a `bot_settings_save` call of the run answered 403; `question`: a question of the run |
| answer | Fleet answers that question | `answer`: a run from the reply; `task`: a task of the run that is held; `helpers`: two conversations it opened |
| results | The helpers end and post a mention | `results`: a turn took each helper's result; `mention`: a `board-wake:` message |
| interrupt | A message while `sleep 40` runs | `interrupt`: `queued_message` is `steered`; `cannot` for a harness that takes no text into a turn |
| stop | Stop while `sleep 120` runs | `stop`: the run is `cancelled` |
| rule | A temporary trigger and a test Problem that the bot owns | `rule`: a run of the trigger; `problem`: its message names the Problem |
| new conversation | A manual wake in a fresh conversation | `newconversation`: the run reports the word it saved |
| pause | Pause, a second test Problem, resume | `pause`: a skipped wake in `trigger_log` and no run; `resume`: a run from the `bot-resume:` message |

Every value is new for each check, bot and attempt. A profile without exactly one bot in `fleet-canary` is `not checked`. The working bots, those of project `fleet`, get nothing: the check reports whether their last run with a start record had its Fleet operations, and raises no Problem for them, which would wake a duty bot. A reply holds the part of each project only for a caller with a grant to it, without memory or planted values.

A case is `works`, `broken` (the signal did not arrive or a tool is missing), `not tried`, `cannot` with the reason, or `not checked` (host, account limit, or a needed case). A step whose bot did not try runs again in a fresh conversation, three attempts in all; `tries` shows "2 of 3". A missing tool is seen only where the harness records its connected tool servers (Claude); elsewhere it reads `not tried`, and the reason says so. A `broken` verdict is final for its case. Every attempt keeps its date, the model that answered, host, CLI, Fleet version and run. A `broken` case keeps one Problem per case and harness (`bots-check:<case>:<harness>`), and `works` closes it.

The check ends after 15 minutes at the latest. Then, within 5 minutes, it resumes a bot that it paused, deletes the trigger, closes the test Problems, stops its runs, archives the conversations it opened, withdraws their questions, cancels their tasks, deletes its attachments and removes the lines it added to the memory. What is left is in `leftovers`. The state is the `system_setting` rows `bots_check.current` and `bots_check.run.<id>`, so a coordinator restart changes nothing. A paused bot is not checked. The question goes to the bot's director as any question does, and Fleet answers it as `fleet:bots-check`.

## General bots

`bot-claude`, `bot-codex` and `bot-antigravity` (`config/agents/`) are one bot per harness, with the same instructions, connections and rights and no duty or schedule. They live in project `fleet-canary`. Each keeps its files in its own folder there: `bots/claude/`, `bots/codex/` or `bots/antigravity/`, which that project's rules must allow.

A general bot's run is a run in its own project that works for it, a task's worker excepted (`generalBotHome`, `go/coordinator/bot_limits.go`).

- **Reads** reach every project that the director may read, also without a focus. They include the operations that are bound to the run's own project for other runs: `project_context`, `project_readiness` with `mode: status`, `project_detail`, `project_resources`, `project_resource_items`, `session_presets`, `service_grant_status`, `execution_status` with a `sessionId`, and `publishing_capabilities`, `publishing_status` and `publishing_ci_recovery`. They also include the reads that run as long operations: `telemetry_trace`, `telemetry_findings`, `telemetry_disk`, `execution_host_pressure`, `ci_job_host_pressure`, `gitlab_ci_pipeline`, `host_diagnose`, `host_read`, `host_health` and `host_metrics_series`. `analytics_query` and `spend_summary` are not narrowed to the project.
- **Writes** keep to the bot's project, also after `focus_set`: `project_update`, `project_prepare_checkout`, `question_ask`, `service_grant_ask`, `session_start`, `session_task_attach`, the publishing writes and every other write. Fleet narrows the database scope of the call to that project, so an object of another project is not found.
- **One exception:** `task_create` reaches another project. A task created there is how the bot asks for a change.

Other bots keep their focus and their director's rights.

## Rules

A saved bot has a director, allowed projects, Fleet profile, versioned instructions and SOUL, and durable project-scoped memory. Settings and memory grant no new authority. Apply the profile and current grants to placement, runtime, native tools and Code Mode. Pin settings and memory revisions and execution project per turn.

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
