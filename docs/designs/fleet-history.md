# History: one feed of what happened, for every scope

Status: accepted (owner picked option A with the panel, 2026-11-26). Built: Telegram row security and grant moves with their project; the activity table and `history_view`; the History page, Lab's chip and empty pane, the task's History tab and Live's Just now. Seen in production: merges outside Fleet, first on 29 December 2026 (#3312, #3314, #3317 and #3318, 07:50 UTC). Not seen yet: a host update that did not succeed.

## Atlas

`/atlas` is an operator workspace in the application shell. Its day overview and five-minute default activity interval combine three independently counted sources. The Atlas operation also accepts an explicit history end for an older fixed interval, and an optional `since` UTC millisecond lower bound within a day window so an open live page can refresh only the recent overlapping slice and join it by fact identity with its held day snapshot, falling back to a full day read whenever completeness cannot be guaranteed. The legacy 15-minute projection remains available for existing callers and run-formation recording. History uses the scoped activity read with repeats unfolded. Tools reads executor `tool` spans. Coordinator reads `mcp.tool.dispatch`, `dispatch.command`, work-attributed server spans and explicit refusals. A read stays a read. An executor error and a coordinator refusal can both describe one exchange.

The Atlas projection applies the History and telemetry visibility rules and the current project focus. It carries display facts, source identities, recorded timing and outcome codes, and authorized links. Payloads, arguments, results, message text and arbitrary span attributes stay at the source. History identifies observations by activity sequence and spans by trace and span identity. A causal link needs the matching trace and parent/span IDs. Shared task, experiment, run or step links identify shared context. Missing sources, partial windows and unknown facts remain visible.

The map has one contextual search. Overview, activity bounds, playback position, spatial camera, selection and return state are independent. A latest interval can follow fresh data at the next playback cycle. A fixed history interval keeps its absolute times on refresh. See the [Atlas page](../design-system/pages/atlas.md) for playback and restoration. An established run keeps its formation across reloads and clients. Shape and outcome distinguish work without depending on colour or motion. Private comparison data enters at the read boundary in the private preview environment.

The coordinator records a formation once for an execution in its recorded project. It uses a complete observation window before specializing. At least six observations with a coordinator share of one quarter or more form a hive. Otherwise, at least eight observations form a fern if more than 45% are executor commands, and a seed otherwise. Before the first mature observation, the map draws a seed. Pipeline runs and steps keep their branch. Once recorded, late or expired observations change the marks in the formation while its type stays fixed. A restored client snapshot can display its own map while the live read is pending. Its positions do not initialize the live window.

## Problem

Fleet records what happens in many places: runs in `execution`, changes in `audit_log`, questions in `question`, experiments in `experiment`, trigger fires in the runs and messages they sent and in `trigger_log`, Telegram in its journal. On 2026-11-26:

- The only record across kinds, the `change` log, is kept for 24 hours. It serves stream reconnects, not history.
- No read covers more than one kind, and scope filters and cursors differ per operation.
- Live "Just now" is a client fold of the last 24 hours of runs.
- The audit has no screen, and 46 of its last 100 rows were a person's own preferences (pins, widths, panels).
- Some actions leave no lasting record: task state moves, experiment launches and stops.

The owner asked for one mechanism: a feed of everything, and the same history for a section (Lab: its recent runs and experiments), a subsection or one object.

## Model

Use the [Fleet glossary](../../contracts/README.md#fleet-glossary) for event, attribution and filter terminology.

**An event** (table `activity`) records an event surfaced in History. It holds:

- Event type (`kind`): `run`, `call` (an external agent's call through the Hub), `task`, `question`, `lab`, `settings`, `access`, `delivery`, `release`, `problem` or `conversation`;
- `verb`, such as finished, failed, created, answered or changed;
- Result (`outcome`): `ok`, `failed`, `stopped`, `waiting`, `running` or `info`;
- `section`: `work`, `lab` or `system`;
- `subject` (`task:<id>`, `execution:<id>`, an audit target) and its title at the time;
- the actor;
- the project and related objects: task, conversation, event host, bot and experiment;
- a `group_key` for folding repeats;
- small `detail` facts; a failed call by an external agent keeps its stored `errorCode` and `sqlState`, never the query or the database's message.

**One writer.** `fleet_activity()` (`schema/functions.sql`) runs from triggers on `execution`, `task`, `question`, `experiment`, `message`, `route_decision` and `audit_log`, in the same transaction as the write it records. It records:

- an agent run (a child agent too) or pipeline run starting and ending, and a pipeline step or host job ending. A run that failed or was cancelled before it started has one entry, `failed before its start` or `stopped before its start`. A start that failed on one host while the run moved on to another (`hostFaultOf`) reads `start failed, moved on` with the outcome `info`: it is no failure of the work, and folded it stays a row of its own, outside its task's row and an experiment's trials. A failed host job has an entry titled by its kind (`Publishing`). Readiness checks have no entries because they repeat for the same host and project. `/live` shows what runs now, so its Just now asks for entries without the starts;
- a standalone project checkout that finishes successfully is also a host job entry (`run`, `system`). The completed `prepare-checkout` receipt must belong to that job, project and host. History records one event at the job's end with its recorded starter, host, fixed title and outcome. Command content, arguments and receipt text stay at the source. Failed checkouts keep their existing entry. The source records new completions as they happen;
- where Fleet placed a run (`placed`: host, agent and model, with a reason only where placement stored one) or that it found no place (`not placed`, with the sentence that the run had at that moment). A wait for the same causes as the run's decision before it has no entry. Each entry is a row of its own, also folded. A reader limited to projects gets no reason, because it names hosts, accounts and limits of others; `route_decisions` has the same rule. Placements from before this source have no entry. Live's Just now and Lab's empty pane leave them out;
- an external agent's call through the Hub, when it ends. It is stored as a run entry whose detail names the agent connection, and answered as the kind `call`, also for entries from before that kind;
- a task created or moving state. A task held, paused or cancelled keeps the reason given then in the entry (`detail.reason`, `detail.held`), also after the task moves on and forgets it; without one the entry says `no reason given`. Entries from before 29 December 2026 have no reason, and none is made up for them. Every move names who made it: the person, the run, the outside session, or Fleet for its own;
- a question asked, answered or withdrawn;
- an experiment created, moving state or decided;
- a message that starts a run or that a running turn takes, from a person, an agent, a trigger or a wake, as kind `conversation` with the verb `wrote`: who wrote and in which conversation, never the text. Messages from before this source have no entry;
- allowlisted audit changes.

| Audit change | Activity kind |
|---|---|
| Configuration and definition edits, including project, bot, trigger, host, account and connection settings, and what balancing sets for the whole installation: shares, preferences for agents and models, and the [capacity numbers of placement](../contracts/persistent-bots.md#capacity-numbers-of-placement) | `settings` |
| Grants, access administration, people and person group changes. Whoever `person_groups` gives a group reads its changes, as in `setting_changes`. Changes of the people list go to whoever reads the management roster | `access` |
| Publishing actions `publish_draft`, `mark_ready`, `record_code_review`, `request_merge` and `cancel_merge_request` | `delivery` |
| A merge admitted or refused (`publishing-merge:`), with its task where a receipt names one. The admission is stored twice; the row of its command is the entry | `delivery` |
| A pull request of Fleet's own repository merged outside Fleet (`outside-merge:`), written by the delivery history pass when it first sees the merge, within about ten minutes | `delivery` |
| A review's verdict, Pass or Fail (`review-verdict:`), on the task it judges, with the reviewer's run as the actor and the verdict's one-line summary as the reason. It is written where the verdict is stored, so a retry adds none. A Fail is a judgement and no fault: its outcome is `stopped`, as for a refused acceptance. A review without a readable verdict has no entry | `delivery` |
| A Problem opened, returned or closed, with its task; a closing says how (cleared, fixed, …), never the free text | `problem` |
| A host switching to a new release; a host's update that failed, was rolled back, refused or held, with its reason. An update under way has no entry | `release` |
| A task moving from visual to minor UI or nonvisual | `task` |
| A task edited (which fields), its hold reason changed later, a dependency changed, its acceptance refused, each with the reason given | `task` |
| A conversation archived or opened again; the entry takes its project and task from the conversation | `conversation` |

All audit records stay in `audit_log`. Publishing status reads, the steps between a Problem's opening and closing, personal preferences and other audit changes outside the allowlist have no activity entry.

A run uses its task title or the experiment title for a trial. Untitled sessions, including the placeholder `Conversation`, use the session code with available task or bot context. The reader refreshes fallback titles and resolves execution actors to their bot or person in batches under the caller's access scope. An unresolved execution actor reads as Agent.

A changed setting or access, a host's release and Fleet's own delivery step are worded when read (`historyWords`, `history_words.go`): the title is the name of the thing, looked up in the caller's scope, and the verb says what happened with the stored values that are plain words. What a saved definition changed is read from its stored revision and the one before. A removed account is named by its last entry; one removed as a duplicate has no stored name. An access grant that failed has the outcome `failed`; one from before 29 December 2026 has `info`. The stored entry keeps the raw target, field, previous and value; a forge record keeps the number and title of its change.

Who acted reads as the [signature](../contracts/signature.md). An entry carries it in parts (`signature`) and as text (`actor`). An entry keeps the signature its session had at that time; one from before the session had any reads the title of its time, else `Session`. A merge outside Fleet names its author on GitHub (`github:<login>`): the person who has that login in their settings (`githubLogin`, display only, used when exactly one person has it), else the login. It names the agent that the request's own text names ("Generated with …"); no session is known, so it reads `Session`, and without an agent the person alone. The existing **Who** filter takes `actorId`, which each entry carries, not this text. It is the stored actor, but a person reads as the name of their signature and never as their login; the filter finds the login from the name, and a name that two people have gives the entries of both. An act of a shared login has no `actorId`. A Hub call is stored under its person. The stored title can include the External agent label. History displays the operation and keeps the label and its aliases searchable. A task an outside session creates or moves, a question it asks or answers and a setting it changes read the same way: the entry names the session, and the task or question itself keeps the person. `task_get` and `questions_list` answer the session as who created, accepted, asked or answered; `directedBy` stays the person. The moves that Fleet makes itself read `Fleet`, and a host job reads who started it. An experiment that Fleet itself creates, as the qualification of a new agent version, and its trials read `Fleet`, their agents `Ag Session for Fleet`; `requestedBy` and `directedBy` stay the person whose rights they have. Entries of such an experiment from before 29 December 2026 name that person. An entry from before 29 December 2026 can have no name: its record does not say who acted.

The task list, the question card on hover and the question in a conversation name the session too, also for an answered question without a task. `acceptedBy` in every reply says who accepted, as a signature. The stored column keeps the login, as `directedBy` does: rights and counts read it. The acceptance record (`acceptanceEvidence.actor`) stores the signature of that moment, for a person their short name; an older record that holds the login is signed when it is read. No right reads the record's actor. An approval that an external agent asks for (a bot directive, an agent preference) stores the asking connection; it reads as that connection's session without a number. Not named: who asked a question without a task, when the row stores the person. The names take the newest act of an outside session. That holds while an answered question and a completed task never open again; if they ever can, the newest act of anyone must decide.

**The first line of a message** is read from `message` when History is read (`detail.text`), so the right to it is decided then, by the row policies of `message` alone, in the reader's own scope. Without the right, or after the conversation is deleted, there is no row, on the page and through the hub alike. The line is cut at 160 characters and passes `contract.RedactSecrets`, which knows the shapes of credentials; it does not know a password written in plain words. The full text is in the conversation, which the row opens. Live's Just now and Lab's empty pane leave messages out.

The `audit()` writer's rows reach history through the trigger. The function writes in the coordinator's scope, so the writer's row rights never make recording fail a write (any other error of the function does), and a reader sees an entry through the table's policy:

- the reader sees its project;
- or, for an entry without a project, the reader sees its session or holds the entry.

The initial migration backfills from what the source tables still hold. The semantic kinds migration reclassifies earlier audit entries, removes audit-only entries and run starts, and restores task associations for older session-linked runs. Entries have no default expiry ([R5](../../fleet.md)): nothing deletes from `activity` at run time, and the purge of deleted objects leaves the table out. On 29 December 2026 the table held about 101,000 entries in 79 MB, about 780 bytes each with indexes; the day before brought about 18,400, of which 15,400 were calls by external agents. At that rate it grows by about 0.5 GB a month, which is accepted for now.

**One read.** `history_view` (`view: true`, `changes: ["activity"]`) returns entries newest first:

- Narrow with `section`, `projectIds` (`-`: outside projects) or one object (`taskId`, `sessionId`, `botId`, `experimentId`: the id or the code; `hostId`). A code, or on the first page an id, of a task, conversation, bot or experiment under which the reader can read nothing is refused, in the same words whether it exists or not. A host without entries and a later page answer an empty list. An empty id asks for nothing.
- A Hub call by an external agent states whether its operation only reads (`detail.reads`), from the table that declares the tool; it is left out when the record cannot say it.
- Filter with `kinds`, `excludeKinds`, `verbs`, `excludeVerbs` (as stored), `actor`, `outcome` and time (`since`, `until`, in ms). Kind, actor and time have an index each.
- Page older entries with `before` set to the reply's `nextCursor`.
- Every stored entry is one entry of the reply. Fold repeats with `fold: true`; the default is off (owner, 2026-12-29).

The optional `inspect` flag returns event filter values from the same scoped, presented facts as search suggestions. It also includes the stored status and duration of visible external calls when available. SQL state uses the saved code. All activity matches a name shown in a signature with or without an agent app. Agent unspecified matches that name when the signature has no agent app. The legacy actor filter is still supported.

The Fleet Hub operation `history_view` takes the same filters and pages for one project; what the page can ask, an agent can. A host belongs to no project, so its releases are read under project `fleet`, by a person with full access. That wider scope holds for the query of the page only: names, titles and codes are read in the scope of the project. Scope filters use the activity indexes ([data layer](fleet-data-layer.md)).

**Counts and scale.** The separate `history_summary` read shares the list's typed filters and access checks. It counts events and errors before pagination or folding. For bounded periods it returns 60 equal intervals between the inclusive start and exclusive end, including empty intervals. The summary buckets each event at its floored millisecond so selections with boundaries rounded up match the row filter. History reads totals and intervals together, independently of the page's activity-driven refresh. See the [History controls](../design-system/pages/history.md#time) for the timeline, calendar and address.

**Free-text search (selected B).** Rows, suggestions, counts and intervals use the same matches after the scope and typed filters. Every case-insensitive word in the query must appear in the presented row, including its signature and represented party. A placement reason withheld from a project-limited reader produces no match. Search first narrows by time, project and type. When no bounds apply, it searches the last 30 days and reports the effective period. The History page and searches page by event time, with sequence breaking ties. Searches fold only after matching. Positive typed values within a field are alternatives. Different fields and negative conditions apply together. `history_suggestions` returns counts for readable values of matched events and can narrow its suggestions by field and word prefix. With no prefix it returns up to 40 values of each field, highest count first. Project suggestions use the readable name from the caller’s project definitions. A prefix can find a past label for a session. The count still covers all matched events selected by the stable session value. Date words use the request's time zone, UTC by default. The History interface supplies the browser time zone and requests suggestions after a pause in typing.

Search reads up to 512 stored entries per batch in one request snapshot. It reuses the caller's access and actor lookups for that snapshot.

**Folding, only with `fold`.** The History page has it as a switch; Live's Just now and Lab's empty pane always ask for it (OR-58). Consecutive entries of one kind and group with the same verb, outcome and reason fold together. With `foldCalls`, which only the History page's switch asks for, successful calls by an external agent group by its session and the call's title, so equal neighbours fold; a failed call never does. Live shows every call as its own row. Completed turns of the same task, or the same session for taskless work, fold within a page even when other entries intervene. The newest turn determines the row position and identity, the oldest determines `firstAt`, and `n` counts distinct runs. A failure takes precedence over a stop, then a successful finish. Filters apply to stored entries before folding. A start does not fold into completed turns. Lab trials still fold by experiment and count outcomes in `detail`, with those still running.

A folded page consumes a contiguous prefix of matching rows. When full, it can absorb repeats of groups already shown until it reaches the next new group or the raw read boundary. The cursor is the last consumed sequence so intervening entries remain reachable. A group can appear again on a later page.

**Live tail.** Each entry is a change of kind `activity`. A mounted history rereads its first page when one arrives. The first page is small, and entries are far fewer than execution changes. The page keeps the rows of a first page that moved on, so a list left open has no gap; after a jump of more than a page it starts again from the newest entry. A folded row that reaches below the reread page (`firstSeq`) can stand beside its newer version until the list is read again.

**The same list for every scope:**

| Where | Request |
|---|---|
| History (rail) | `{}` |
| Lab › History, Lab's empty detail pane | `{section: "lab"}` |
| An experiment | `{experimentId}` |
| A task's History tab | `{taskId}` |
| A conversation, a host, a bot | `{sessionId}`, `{hostId}`, `{botId}` |

## Screens (option A with the panel)

The board is `docs/design-system/board/drafts/history.bl`.

- **History** is a rail item under Live. It is a list-detail page:
  - kind chips, actor and outcome filters, scope chips (`All › fleet › Lab › …`, × widens);
  - rows with the state icon, title, kind, actor, ×N and the time rightmost (OR-64), grouped by day, loading on scroll;
  - a row click opens its details on the right.
- **Each section** gets a History view chip (Lab: All · Mine · Waiting · History). With nothing selected, its detail pane shows the newest 5 to 10 entries of its history. The heading opens the full scoped History.
- **Objects** (task, conversation, host, bot, experiment) get a History tab. The task's History tab (`task_get.history`, #1006) becomes `history_view {taskId}`, so state moves, delivery and questions interleave with its conversations.
- **Phone:** History is in the bottom bar's More menu (OR-60, owner 2026-11-26). A section's History is a chip, and an object's is a tab.
- **Live "Just now"** becomes the newest entries of this feed, and its heading opens History.

## Not yet recorded

The following have no entry yet:

- delivery stages (`delivery_pr` is a GitHub mirror without an actor);
- a trigger's firing: a run it starts is the entry. About 137 a day at most on 28 December 2026, from 6 triggers; a quiet check starts nothing and has nothing to read;
- host commands without a job of their own, and readiness checks: 6,843 commands in the day, 3,095 of them failed `teardown` commands, which are repaired first;
- Fleet's answers in Telegram. A person's message there is a message like any other.

Each joins through `fleet_activity()` when its source table gets a trigger. A new source is counted for one day before it is switched on: review verdicts were at most 215 on 28 December 2026 (calls of the statement that stores a verdict, `ReviewResultSetVerdict`, in Fleet's telemetry; a retry and an unreadable verdict count there too), against about 16,600 entries that day. Placements were 1,315 on that day (1,019 placed, 296 not placed; 504 repeats are left out).
