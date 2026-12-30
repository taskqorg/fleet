# Persistent bots

Bot memory and session boundaries, wake admission, automation scheduling, and execution attribution. These rules extend the [Fleet contract](../../fleet.md).

## What a bot does

Bot operation admission and the run it may request have separate [service decisions](../designs/fleet-telemetry.md#service-decisions). Existing bot runs and trigger receipts identify the work admitted by automation.

One row per function and per signal that can reach a bot. A harness column names a fixed limit of that harness and its source; `—` means none known. Results are not kept here: they stay with the check. The quick check ("check the bots", [FLT-120](https://youtrack.ufobe.com/issue/FLT-120)) is the [check-bots skill](../../config/skills/check-bots/SKILL.md); its column names the step that covers the row.

A new wake cause needs a row here that names it as ``wake `<cause>` `` ([design rule S13](../../go/coordinator/DESIGN_RULES.md)).

| Function | How to cause it | Fleet record that proves it | Claude | Codex | Antigravity | Quick check, or other proof |
|---|---|---|---|---|---|---|
| **Someone reaches the bot** |   |   |   |   |   |   |
| Direct conversation | `session_start {botId, effort?}` | A new subjectless bot conversation, titled from its first exchange. The optional effort applies to that conversation’s turns. | — | — | — | Quick check: new conversation |
| Message | Write in the bot's conversation on the web, or `message_send`; wake `message` | `message` and the run that it started | — | — | Gets the bot's instructions inside the user message, not as system text (`go/executor/harness_acp.go`) | Quick check: hello |
| Picture | Attach it to a message | `message` attachments and the run's start | Opens the file with `Read`, so its profile needs that tool (`go/executor/attachments.go`) | — (also given as image input) | Gets only the file's path (`go/executor/harness_acp.go`) | Quick check: hello |
| File | Attach it to a message, or `artifact_save` then `message_send` | `message` attachments and the run's start | — | — | Gets only the file's path | Quick check: hello |
| Run now | Press Run now on a named automation, or call `bot_run`; wake `manual` | Run history: cause `manual` | — | — | — | Quick check: new conversation |
| Talk about a Problem | Open the Problem and talk to the bot, or `problem_talk`; wake `manual` | Run history and the Problem's conversation | — | — | — | Not in it: same path as Run now |
| Message from another bot or agent | `message_send` to the bot's conversation | `message` with the sending run | — | — | — | Quick check: pause |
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
| Tool, connection, Code Mode | Ask for a fact that only a tool gives | The tool call in the run's transcript | — | — | — | Quick check: hello, and the working bots' tool list |
| Files and shell in its workspace | Ask it to write a file | The tool call in the run's transcript | Only the profile's native `tools` | Its sandbox | Its sandbox, `accept-edits` (`config/agents/bot-antigravity.json`) | Not in it: by hand in its `fleet-canary` folder |
| Read another project | Ask about it: the reading operations take its `projectId` ([general bots](#general-bots)) | The tool call with that `projectId` | — | — | — | Not in it: by hand |
| Refused act | Ask it to change its own settings (`bot_settings_save`) | The call answers 403 and no new bot revision appears | — | — | — | Quick check: hello |
| Question to a person | `question_ask` | `question` with the run | — | — | — | Quick check: hello |
| Answer | Answer it on the web or in Telegram | `question` answer, then a `reply:` message in the same conversation | — | — | — | Quick check: answer |
| Task | `task_create`, in its own or another project | Task with the creating run | — | — | — | Quick check: answer |
| Helpers | `session_start` | `session` rows with the creating run | — | — | — | Quick check: answer |
| Helper results | A helper ends | A `wake:<execution>` message, once per result | — | — | — | Quick check: results |
| Swarm | Ask a general bot to lead a [Swarm](../designs/fleet-swarm.md#independent-verification) | Board plan, linked coordinator and child executions with actual harnesses, and verification posts | — | — | — | Separate on-demand [swarm check](../../config/skills/check-bots/SKILL.md#check-the-swarm) |
| **Its life** |   |   |   |   |   |   |
| Message during a run | Send with Steer while it works | `queued_message` state: `steered` reached the turn, `started` waited | No: waits for the next turn, no protocol session (`go/executor/harness_codex.go`) | Yes | No: waits for the next turn (`go/executor/harness_acp.go`) | Quick check: interrupt |
| Stop | Stop one run with `bot_stop`, or request stops for all active turns with `bot_stop_all` | The normal stop outcome for each selected execution | — | — | — | Quick check: stop |
| Pause and resume | Pause the bot, let a wake come, resume | `trigger_log` skip while paused, then one `bot-resume:` message | — | — | — | Quick check: pause |
| New conversation | New chat, or `session_start {botId}` | A new conversation with its own native thread | — | — | — | Quick check: new conversation |
| Same thread goes on | Write again in the conversation | The run's native session id | — | — | — | Quick check: answer |
| Branch a conversation | `session_fork` | Fork record | — | — | No native branch: gets a summary (`go/coordinator/agent_context.go`) | Not in it: by hand |
| Long conversation: fresh thread | PM profile only, after 100 turns | Handoff with strategy `pm_rollover` | not built for other profiles | not built for other profiles | not built for other profiles | Not in it: [PM rollover](../execution-continuity.md#pm-rollover) |
| Compaction | The harness does it in a long thread; Fleet has no owner | A harness event in the transcript, where one is sent | — | May drop the memory body (see Memory) | No event known | Not in it: read a real case |
| Lost host | The host stops or restarts | Execution observation and state; the replacement run | — | — | — | Not in it: smoke restart step (`tests/trial/run.ts`, stub Codex) |
| Account at its limit | The account's quota runs out | The run's placement record and wait reason | — | — | — | Not in it: smoke subscription step and placement tests |
| Change of model or harness | Change the profile's model, or pick another for the conversation; a [model line](#model-lines) changes it by itself | The next run's model, and a handoff when the harness changes | — | — | — | Not in it: by hand |

## General bots

`bot-claude`, `bot-codex` and `bot-antigravity` (`config/agents/`) are one bot per harness, with the same instructions, connections and rights and no duty or schedule. They live in project `fleet-canary`. Each keeps its files in its own folder there: `bots/claude/`, `bots/codex/` or `bots/antigravity/`, which that project's rules must allow.

A general bot's run is a run in its own project that works for it, a task's worker excepted (`generalBotHome`, `go/coordinator/bot_limits.go`).

- **Reads** reach every project that the director may read, also without a focus. They include the operations that are bound to the run's own project for other runs: `project_context`, `project_readiness` with `mode: status`, `project_detail`, `project_resources`, `project_resource_items`, `session_presets`, `service_grant_status`, `execution_status` with a `sessionId`, and `publishing_capabilities`, `publishing_status` and `publishing_ci_recovery`. They also include the reads that run as long operations: `telemetry_trace`, `telemetry_findings`, `telemetry_disk`, `execution_host_pressure`, `ci_job_host_pressure`, `gitlab_ci_pipeline`, `host_diagnose`, `host_read`, `host_health` and `host_metrics_series`. `analytics_query` and `spend_summary` are not narrowed to the project.
- **Writes** keep to the bot's project, also after `focus_set`: `project_update`, `project_prepare_checkout`, `question_ask`, `service_grant_ask`, `session_start`, `session_task_attach`, the publishing writes and every other write. Fleet narrows the database scope of the call to that project, so an object of another project is not found.
- **One exception:** `task_create` reaches another project. A task created there is how the bot asks for a change.

Other bots keep their focus and their director's rights. One read is wider: a read of the Fleet duty bot (profile `fleet-ops`) or of a PM (profile `pm`) that names a `projectId` within its director's grants is answered also outside the session focus (`readsPastFocus`). It gives no new right: such a run can set its own focus to the same projects with `focus_set`. A viewer's PM cannot, so its focus holds. A read without `projectId`, every write and a project outside those grants behave as before.

## Home and spare host

Bot detail reports the visible agent turn with the highest execution sequence as the latest run. Both the turn and its conversation must belong to the bot. The lookup takes the newest eligible turn from each visible conversation, then takes the newest of those turns.

Bot reads return up to 20 active turns newest first across the bot’s conversations, with the execution ID, session ID, subject, state and nullable start time. The nullable `conversationId` continues to identify the legacy subjectless destination. Stop all selects every visible active turn at the time of the request, including turns beyond the read limit. It uses the same authority and execution lifecycle as Stop.

A turn of the bot's own conversation runs on `homeHost` (absent: the Fleet server, as `pds18-state.json` records it) or, when the home cannot take it, on `spareHost`, and on no other host. Both are settings of `bot_settings_save`, pinned to the turn with its other settings. An installation without that record and without a named host limits nothing.

## Model lines

A profile can name a line in `modelLine`; `model` then holds the line's current model, and Fleet changes it. A profile saved without `model` starts from the line's seed (`contract.ModelLines`); a shipped file names its model. The general bots follow one each. Code: `go/coordinator/model_lines.go`.

| Line | `modelLine` | Models of the line | Newer means |
|---|---|---|---|
| Claude Opus | `claude-opus` | `claude-opus-<major>-<minor>` | a higher version |
| Codex Sol | `codex-sol` | `gpt-<version>-sol` | a higher version |
| Gemini Orchestrator | `gemini-orchestrator` | `gemini-pro-orchestrator-<codename>` | no order: any codename the profile never had |

Every step runs when a login reports the models it offers (`account-inspect`); there is no timer. A profile has one candidate at a time and at most one open question. A question is about one move and stands only while Fleet can make it (from the current model, to a candidate); otherwise Fleet withdraws it, which decides nothing: the move is judged again if it returns. A person's answer or dismissal of a move from the current model holds, whatever the price later does.

1. A newer model of the line starts the host qualification of [host updates](../designs/fleet-host-updates.md) as a Lab experiment: one trial (`pins-qualify`) on each live host whose ready login offers it.
2. A failed trial, or one that another model answered, raises a Problem and the profile keeps its model.
3. A passed trial moves the model when both models have input and output prices, the same token units (cache rates included) in the same currencies, and none is higher. Otherwise Fleet asks the owner once; only the owner, in person, can answer, and without "Take the new model" nothing changes.
4. The move is a new revision of the profile, with `previousModel` and `modelUnchecked`; a person's unsaved draft stays. One step back is an edit of `model`; a model the profile once had is not taken again.
5. A model that a login stops offering, and no other ready login offers, raises a Problem. A model that no login ever listed by name is not noticed this way. A login that answers an empty list counts as offering nothing here; placement reads it as not probed.

`bot_get` and the bot's page show the line and model, the previous model, "new model, not checked" while `modelUnchecked` is set, and the model that answered the last run that reported one. A different answering model is shown as a mismatch. A Codex run reports the model its thread was started, resumed or forked with, and a later reroute. The bot check does not clear `modelUnchecked` yet.

The line keys stay in the coordinator: a start payload leaves them out.

## Rules

A saved bot has a director, allowed projects, Fleet profile, versioned instructions and SOUL, and durable project-scoped memory. Settings and memory grant no new authority. Apply the profile and current grants to placement, runtime, native tools and Code Mode. Pin settings and memory revisions and execution project per turn.

### Closed to every agent

An agent may do what the person it works for may do, except one list that is closed to every agent: every run and every outside agent, a bot's or not (owner decision 2026-12-25). Fleet refuses these with 403 at the gate of every operation and does not offer them in a tool list. A run is also not offered `project_forge_hygiene_apply`, which [no managed run may call](execution-and-dispatch.md). A new operation is open unless it gets a line there. The list is `closedToAgents` in [`go/coordinator/closed_ops.go`](../../go/coordinator/closed_ops.go). Each line there names the words of the owner that it rests on, with their date, or says that none were found. The owner accepted the kinds below, not the single operations:

- key values, and binding a login found on a host to a subscription (`account_connect`). An agent may create a connection without a key (`connections_create`), but not one that says where a key goes (`project-http`);
- money and budgets, a subscription's settings (`account_update`, except `plan` and `monthlyFeeUsd`: an agent writes the plan name and the fee that the owner named, owner decision 2026-12-29), a connection's budget by `access_onboard` and how a connection's calls are paid (`connections_set_intake` `billing`) included. Moving work between subscriptions that are paid already is open (`balance_set`, `balance_undo`, owner decision 2026-12-29); the [installation agent-type preference](#owner-delegated-agent-type-preference) keeps its card. Prices (`price_add`, `price_refresh`), a new subscription record (`account_create`) and quota links (`account_quotas_link`) are open: they spend nothing, and a price stays in the history;
- the access of people: people, groups, grants, service grants, project apps, the YouTrack reviewer of a project and the person whose rights its tasks get (a person makes the first `youtrack_project_connect`; an agent changes or reconnects that binding with the same two, and does not turn `agentHandoff` on), and promoting a Lab variant (`lab_promote`: its host, account and profile then serve everybody). Repeating the Cloudflare rule of the present roster (`people_access_sync`) is open;
- removing anything for good, triggers included, and archiving a project. Closing a pull request (`publishing_close_pr`) is open: its branch stays, and it can be opened again. The [one-time Tight cleanup](../designs/fleet-people-access.md#limit-history-pool-and-projection) has its own fixed scope and installation-owner check;
- messages to live users: no Fleet operation sends one today;
- widening its own rights: connections and their tools, keys and access, new servers and shared definitions. The pause and the limits of a connection (`connections_set_intake`, `connections_set_limits`), disconnecting a YouTrack project (`youtrack_project_disconnect`) and its webhook setup (`youtrack_hooks_connect`) are open (owner decision 2026-12-29). A bot's run does not save its own bot's settings. A service login that agents share cannot change `approvals`, `integration.visualAcceptance` or `integration.visualConditions` either. No agent changes a project's `integration` or `approvals` settings or sets them for a new project (auto-merge is off there), and no agent changes which harnesses a host admits (`hosts_update` `harnesses`);
- accepting or reviewing its own work ([R7](../../fleet.md#system-requirements), independent review);
- stopping another agent's work: a run stops only itself, its conversation's runs and what they started (`execution_stop`, `executions_abandon`, `task_cancel`), and stops or pauses only the bot it works for. A run that no host has taken is no running work: `task_update` `cancel` with `expectedPausedRuns` ends a paused task with it;
- answering a question whose answer gives an approval, access, money or a higher limit (`withheldAnswers`);
- the connection tools `mr_merge` and `auto_merge_enable`, which pass around the human-stop check. `publishing_request_merge` is the way to merge, under the project's `integration.autoMerge`.

Reading another run is allowed within the rights to its project. A rerun of a failed check that deploys nothing is open to every worker for its own change (`integration.ciRerun`).

The owner's authenticated Hub connection may call [`access_grant_people` for direct assignments of existing service identities](../designs/fleet-project-access.md#change-an-existing-grant-audience-through-the-hub). Native runs and bots keep the existing restriction. The exception preserves human and group access.

Besides the list, a bot's run has these limits of its own:

- a [general bot](#general-bots) (`bot-claude`, `bot-codex`, `bot-antigravity`) changes neither the balance, a subscription nor the pause or limits of a connection: they belong to the installation;
- it does not start or resume its own bot while that bot is paused, by `bot_run`, `bot_pause`, `trigger_run` or `problem_talk`;
- with `project_update` it changes only `name`, `description`, `domain`, colours, context, `environments`, `worktree` and `artifact_rules`; any other setting, also one that Fleet does not know, is a person's. A project it creates takes only these, `repos`, `roles`, `placement`, and `data` when it is `personal`. Every other setting stays at its default and the reply's `note` names it; `integration.autoMerge` is off.

The bot hands a refused act up: `problem_escalate` with kind `coordinator` and the reason, or, without a Problem in hand, it ends the run with the request in its report. The refusal says so.

#### Owner-delegated agent-type preference

`balance_agent_preference_get` and `balance_agent_preference_set` serve one installation preference for a registered harness. The director or connected person must retain full installation access. The Hub also requires an allowed `projectId` for both calls. That project scopes the call and approval, while the setting applies to the installation.

Read the stored and effective preference, optional expiry and current revision with `balance_agent_preference_get {harness}`. Preview with `balance_agent_preference_set {harness, value, until?, expectedRevision, dryRun: true}`. The values are `prefer`, `normal` (stored as `default` when a timed fallback is needed) and `avoid`. Omit `until` for a permanent preference, or send a future Unix timestamp in milliseconds. Preview returns the current and proposed preference and writes no setting or approval.

To request and apply the change, call the same set operation with `dryRun` omitted or false and supply a stable `requestId`. Fleet opens an approval card for the owner in person, for that exact harness, value, expiry and base revision. Only the same Hub connection or Fleet conversation acting for the same director can retry it. Approval changes no setting by itself. Retry the same arguments after approval, then read the setting back. A repeated committed request returns its recorded result while its revision is current. A different current revision or different arguments for the same request return a conflict. A new proposal needs a fresh preview and request ID.

Installation preference cards belong to the installation and do not hold a task. A stale base revision or expired deadline makes the card unavailable for approval. Fleet withdraws such a card when an answer or retry reaches it. General bots retain their [project write boundary](#general-bots).

#### Capacity numbers of placement

`balance_capacity_set` changes when a host takes no new run and what a starting run reserves. The numbers are the same for every host: `loadPerCpu`, `memoryPressure`, `freeMemoryShare`, `freeMemoryGiB`, `startGiB` and `startMinutes` ([what each does](../work-allocation.md#host-overload)). A person with full installation access may call it, and so may an agent that acts for one, without an approval card (owner decision 2026-12-29). It carries no share, cap or budget. A [general bot](#general-bots) changes nothing with it in its own run; a task worker acts for its director and may. The Hub requires an allowed `projectId`, which scopes the call; the setting applies to the installation.

- `{capacity: {loadPerCpu: 1.5}, reason?}` changes the named numbers and leaves the others. `null` returns a number to Fleet's own. A number outside its range is refused with the range.
- `dryRun: true` changes nothing. The reply holds the numbers in force (`before`), the numbers after the change (`capacity`) and the queued runs that would be placed differently (`preview`). On the Hub these are the runs of the named project.
- Each change is in the journal with who made it and for whom, and History names each number with its old and new value. The reply's `changeId` takes it back: `{undo: changeId}`, while no newer change of these numbers exists. `balance_undo` does the same.

A high number inside its range can stop new work on every host, so look at the preview first. A change has no end time. It reaches the next placement pass and running work goes on.

A bot's run is a run in the bot's conversation or one that works on the bot's behalf: work that a bot started keeps the bot's two limits above and its attribution. Fleet answers it when it inserts the execution, and keeps the answer in `works_for_bot_id`, empty for nobody. The placement of a run on a task asks once more, because the run gets the task's text as it reads then (`bot_id` and `spend_bot_id` stay the attribution of runs and cost). The bot goes with everything a run starts:

- a task that a bot's run created, in whatever project, whoever starts its worker, and the follow-up task when a person retries it. A link to the bot, or one run that the bot starts, does not make a person's task the bot's: only that run and what it starts count;
- every run on a task whose title, expected outcome or live check a bot's run wrote last, because Fleet puts the task's text at the head of each. A person's later change of that field makes it a person's text again. A task that a person created and no bot's run wrote to stays free. Fleet records each edit in `audit_log` (field `edited`, the names of the changed fields);
- a conversation it opened, forked or delegated, with or without a task, a pipeline run with its steps, and a Lab experiment;
- the run that its message or board post starts in another agent's conversation, and the recovery turn that it asks for with a reason: that one run, not the person's later ones. A run follows the one whose message starts it, also in a conversation that a bot opened: a person's message there starts the person's run. Only the bot's own conversation stays the bot's. A run that reads a board, an answer, a conversation or a changed task with its own tools is not limited by what it reads;
- the run that a trigger starts, when a run that works for the bot saved the trigger last or fired it. A trigger that a person saved and that fires by its clock stays the person's;
- the turn with which Fleet goes on with such a run: its replacement after a lost native session, the answer to its question, the result of a child or a conversation that it opened, a move to another project, a start that Fleet took back.

Every start names its starter (`starter` in `go/coordinator/bot_limits.go`): a run, a person, or Fleet itself with a reason from a short list. `executionInsert` refuses a run without one, and the functions that send a message or start a turn take it as an argument. What waits before a start keeps the starter of the act that made it: a queued message stores it in `startedBy`, and the new execution keeps it in its data. The rules:

- the starter is whoever wrote the text that the run gets; a person who sends, posts, answers or retries something of his own is that writer, also in a conversation that a bot opened. In a request that a run makes, a start by Fleet is that run's too;
- Fleet itself is a closed list of names (`fleetActor`): `fleet`, `operator` or no name for a request without a login, and the prefixes `fleet:` and `system:`. A run is a run. Every other name is a login that Fleet admitted: a person, his outside agent, or a machine such as `site-agents` that acts for one. It is free for what it sends, posts, answers, retries or decides, whatever the form of its name. A name that Fleet does not know counts as such a login, because a limit of a bot needs a bot's run behind it and a new login must not lose its rights in silence;
- the rule for a takeover outside Fleet asks another question and still counts only a person who is signed in himself;
- the end of a child names two runs: the one that ended, which wrote the report, and the one that opened its conversation;
- an answer names whoever answered and the run that asked. So a person's answer to a question that a bot's run asked gives a limited run: it goes on with the bot's work;
- one run of a bot among the starters limits the turn. Fleet joins only its own notices about ended conversations into one turn, never a person's message. The person's next turn is free;
- a start by Fleet alone follows the run that opened the conversation;
- a message that an older release queued without a starter still starts. Fleet derives the starter from its sender, for a trigger also from who saved it, for the end of a child from the run that its request id names, else from the conversation's last run, and marks it `fleet:derived`.

A run from before `works_for_bot_id` has its bot in `bot_id` or `spend_bot_id`.

Two ways stay open. A shell on a host with a stored forge or site login can merge, close or deploy with that login's own command, and Fleet does not see it. A YouTrack issue that a bot creates becomes a Fleet task that no run created, so Fleet does not know that its worker works for the bot.

One difference between the bot and the worker of a task: the worker keeps `pipeline_retry` and `job_retry`, because `publishing_rerun_failed` works on GitHub only and a GitLab worker has no other way to run a failed CI job again. A bot still saves its own memory and manages its own triggers. The [settings and memory rules](#settings-authority-and-revision-history) apply to all runs.

Queued promotion and direct message admission read the bot's director, project, profile, and current settings and memory revisions together. They use that turn context for the authority and compatibility checks and pin it when they admit a run. The same live automation check applies before an automatic turn is admitted.

Give a fresh native thread the memory body once in its instructions. A resumed Codex run with `bot_get` gets stable instructions pointing to that operation and the current memory revision after its request. Other resumed runs keep the body in their instructions.

### Settings authority and revision history

A run may save bot settings, instructions and SOUL included, only for an existing bot in its execution project, with the director's configuration grant. The bot it works for remains closed to settings writes. An agent's change of profile, duty or execution hosts requires a Fleet owner approval card marked `humanOnly`. Fleet binds the card to the asking conversation, bot, base revision and exact proposed settings. `bot_settings_save` returns the approval state and question ID while the change waits. After approval, the same conversation retries the same proposed settings. A conflicting revision requires a fresh proposal. A person with the configuration grant creates bots. Duty changes by a person require Fleet owner authority.

A run may save a trigger only within its execution project and for its own conversation or bot. The check applies to direct saves and conversation commands, including when the director administers Fleet. An agent-saved conversation trigger watches project changes only in the project recorded on that revision. It shares change scans only with triggers of the same watch scope.

Each new settings, working memory and trigger revision records the actor and, for a run, its execution ID. Bot attribution follows the execution's recorded `works_for_bot_id` with its legacy fallbacks. Human, other agent and Fleet revisions retain their own actor kinds. Revisions that predate attribution may have no recorded actor. With the configuration grant, read past bot settings or memory through `bot_get` with `settingsRevision` or `memoryRevision`. Reapply those values with the corresponding save and current base revision. With the trigger management grant, read a past revision through `trigger_revision_get`. Restore it through `trigger_save` with `restoreRevision` and the current base revision. A restore creates a new revision and follows the same authority rules. Trigger settings from before Fleet started retaining snapshots are available only if Fleet still has that revision when it first records its history.

### Library bot configuration

The bot header opens the bot’s filtered Conversations workspace and starts a separate conversation with `session_start {botId}`. The named automation row is the Library’s Run now entry point. It sends the automation ID with the bot ID and retains scoped run history.

Configuration shows Purpose, the saved profile’s standing instructions, Persona (bot SOUL), each named automation’s prompt, operator directives and working memory as distinct sources. Each shows the available revision and recorded author. Bot readers can request the assigned profile’s standing instructions with `bot_get`; profile definitions retain their own access rules. Revision history can identify older authors by kind alone. Inherited defaults fold below the saved values. An unavailable or stale source says so. **Instruct bot to change…** opens an editable proposal request for the observed source and revision. Sending starts a separate conversation. The conversation does not grant configuration authority. The existing settings, memory and trigger editors retain their rules.

Saving settings creates or advances the bot definition without creating a conversation. Explicit chats and wakes create or reuse conversations through their own operations. Historical conversation links and saved bot and conversation pins retain their independent identities.

### Operator directives and working memory

**Operator directives** live in the existing Instructions field of bot settings. A person with the configuration grant, or an agent that acts for one and does not work for that bot, writes those instructions and SOUL (owner decision 2026-12-29). Their settings revision advances independently of bot working memory. Automated wakes pin both revisions and receive the directives as developer instructions. Existing memory stays intact. Directors can still inspect and repair working memory. A run can write working memory only for the bot it works for, within that bot's project.

#### Delegated temporary operator directive

For a temporary change, a bot has one temporary operator directive beside its Instructions, with its own revision history, author and optional expiry. It changes no Instructions, SOUL, profile, duty, host, grant or memory.

- `bot_directive_get {botId}` reads the bot's director or a person with full installation access, and their agent: the current revision, text and expiry, whether it is active, the limits of a change, the open approval card and the last admitted turn with the revision it was given (`lastTurn`).
- `bot_directive_save {botId, projectId, baseRevision, text, until?}` writes it. `text` is at most 2000 characters; an empty `text` revokes. `until` is a future time in milliseconds; absent means until revoked.
- The caller needs the bot's configuration grant. A run that works for any bot is refused, so no bot changes its own or another's directive. A run must belong to the bot's project.
- A signed-in person applies at once. An agent, a Fleet run or an outside agent on the Hub, gets an owner approval card (`humanOnly`) bound to the caller, project, bot, base revision, text and expiry. The same call after the approval applies it; no second decision is asked. `cancel: true` with the same arguments withdraws the open card. A cancelled or declined change stays so; propose it again with a changed text or expiry. Text in a chat approves nothing.
- A stale `baseRevision` answers 409. The same text and expiry at the current or preceding revision returns the current directive without a new revision.
- A turn pins the directive revision at admission and its expiry is judged when the turn starts. While active it follows the standing instructions, with precedence over them, over skills and over automation instructions where they conflict. An explicit request of the owner still applies. A turn that starts after expiry, or is admitted after revocation, is told that the revision has ended and that the usual policy applies. A turn already running keeps what it was given.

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

The managed-task page query resolves the visible bot and its current revision once. It orders visible links by descending link sequence and task ID, checks task visibility and the state filter in that order until the page is full, and reads question and run counts for the page under the caller’s access.

Web shows active, waiting and historical managed tasks, bot runs, triggers, questions and errors. Fleet analytics provides lifetime and period wall time, active time, tokens and cost by bot and recorded execution project, with execution links.

Bots → Automations manages independently named, versioned manual, daily and Needs you triggers. Each automation supplies its own instructions, runs in the bot's granted project, and inherits its Fleet profile and tools under current grants.

The event filter selects questions, execution problems, owned problems or any of them in that project; owned problems include those without a project. Add trigger types through the shared operation contract and wake admission. The creation catalog lists only supported types.

Daily schedules use an explicit IANA time zone and fire at most once per local date. Recovery catches up today's eligible slot and skips earlier dates and nonexistent local times.

A retained event cursor and per-automation deduplication identities prevent repeat delivery. An automation starts watching at enable time. Stable event identities survive edits, pauses and restarts.

If a bot is busy, daily and manual wake attempts record a skip. Eligible Needs you work waits for the bot to become free. Pausing an automation suppresses future automatic wakes. Run now is an explicit request. Stop uses the existing execution control.

Run history retains the automation revision, cause, outcome and execution link. Existing bot settings schedules and event wakes keep their saved behavior.

Capture direct and delegated attribution when work is created. Count each execution once and preserve its attribution across reassignment and continuation. Retain cost basis, currency and unknown observations.

Refresh public standard API-equivalent model prices through the scoped, audited [provider pricing workflow](../designs/fleet-analytics.md#provider-pricing-refresh). Preserve historical tariff entries and distinguish subscription equivalents from billed amounts.
