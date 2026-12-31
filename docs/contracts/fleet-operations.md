# Fleet operations

HAL0 duty, operations telemetry, PDS18 renderer qualification, and database backups. These rules extend the [Fleet contract](../../fleet.md).

## HAL0 operations duty

The Fleet operations bot uses the display name HAL0 (digit zero); bot display names remain configurable. HAL0 holds the system duty for problems ([routing rule](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)): every problem without a project and those of project `fleet`.

Its instructions live in the repository (owner decision 2026-12-23): the profile [`fleet-ops`](../../config/agents/fleet-ops.json) and the skill [`fleet-ops-cycle`](../../config/skills/fleet-ops-cycle/SKILL.md), changed by a reviewed pull request. The bot's stored instructions stay empty. A lesson from an incident goes into code first and into the text last.

HAL0 works through Fleet operations and its granted connections only. Its profile grants no native tool (`tools: []`): no shell, no file of the host, no web page. New wakes take Codex GPT-6.2 Sol first and Claude Sonnet as fallback through the `fleet-ops` model class. Placement follows the effective harness and model preferences. Each fresh Problems-list wake selects again, including in a standing HAL0 conversation. On Codex, the empty tool grant disables the shell, local image reads, web search and collaboration, removes Code Mode host functions and uses a read-only native sandbox. Only executors that enforce this grant may take the Codex route. A Claude run without the `Read` tool gets no file content in its messages either. Claude's `ToolSearch` stays in every Claude run except Code Mode `only`: it loads the definition of an operation when the run needs it, reads no file, and keeps all other definitions out of the first request. The profile adds [Code Mode](../designs/fleet-code-mode.md), so that HAL0 picks the fields of a large reply in code; there it has only Fleet operations and connections as functions.

- **HAL0-DUTY-1.** HAL0's list is the Problems that did not clear by themselves, the stalled tasks and the questions addressed to it. The coordinator holds the plan, the priorities and what HAL0 hands up. One item has one holder.
- **HAL0-DUTY-2.** Work a wake's [batch](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner) in its fresh conversation, from the dossiers; what the next conversation must know goes into the Problem. Read the retained decision with `problem_get` before asking again or acting, even if there is no open question. A Problem's own conversation is for a long investigation or a person's message there. Match each cause to existing tasks, pull requests and problems, then continue or create one linked fix. Use `problem_recover` for technical recovery and eligible result offers. Never wait for a person to approve a technical fix.
  Fleet first gives a new non-visual telemetry or Problem read gap to a [verifier role](task-lifecycle.md#verifier-role); HAL0 acts on the Problem that remains when that route did not apply or could not finish. A gap that stopped before the route existed can start as a [requested check](task-lifecycle.md#requested-check).
  When a merged change still waits for its installation, or its check lacks something other than Fleet telemetry (a site, a browser, a test session), HAL0 neither fails nor cancels the task. An eligible `fail` alone is no reason to use it. It starts one linked repair with `deliveryRepair: true`, or hands the Problem to the coordinator once and names each missing item.
  When a task-recovery Problem has no eligible `problem_recover` action because the coding worker reported `unavailable_evidence` (`retry: needs_repair`) for read-only Fleet telemetry that coding workers lack by rule, HAL0 does not retry the coding worker, create another telemetry-access repair task, lift holds, request new grants or bypass verification. For non-visual telemetry checks only (never browser, visual, required-original or human-acceptance checks), HAL0 verifies the task's original `liveCheck` criterion, merged change and confirmed installed version, then checks natural post-install traffic read-only through `telemetry_query` and `telemetry_trace` without generating traffic, excluding any span or bucket whose start time precedes installation before counting sample size or metrics. HAL0's own reads are not a saved measurement and `task_live_check_attach` counts only a retained original ([attestations contract](task-lifecycle.md#attestations)), so HAL0 never counts a telemetry check itself: only a [verifier run's saved measurement](task-lifecycle.md#saved-measurement) does. HAL0 records the measurements and installed version in `note` and hands up once via `problem_escalate` (`kind: "coordinator"`) naming the next authorized step; on a measured regression it records `failed` (in `task_live_check_attach` when the run has it, else in `note`) and tracks one fix task; on an incomplete or non-comparable sample it records no pass, writes the observed window, sample size and a verifiable conditional next step in `note` (never setting `watching` or `snoozed`, which task-recovery and stall Problems refuse), and hands up once via `problem_escalate` (`kind: "coordinator"`, omitting `need` and `options`).
- **HAL0-DUTY-3.** An item is finished only with a recorded [outcome](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner): done, waiting for an open task, a question, a run that HAL0 started and `work` names, or a watch, handed up, or closed as nothing to do. Verify a fix on the affected surface before closing as fixed; close a proved duplicate with the other problem named. When the work goes on, record in `restored` whether by a `workaround` or because the `service` answers again. Unknown, stale or partial evidence stays unknown with its reason.
- **HAL0-DUTY-4.** Hand up to the coordinator, with `problem_escalate` and kind `coordinator`, what HAL0 cannot settle. The owner gets only what he alone can give, named in `need`: money, access, deletion, design or a result that would be lost. Say in plain words what he has to decide. Give the diagnosis, prior actions and recommendation. Never ask whether to investigate. Hand up a technical refusal with the existing decision reference, the refusal and the next authorized step.
  The coordinator is the MASTER session. Before a hand-up HAL0 tries what it may do itself (owner decision 2026-12-29), also on a Problem that it handed up and nobody has taken:

  | Action | Operations |
  |---|---|
  | Repeat a check or a run | `task_delivery_check_request`, `problem_recover` with `retry` or `request_review_again`, `message_send` to the task's conversation |
  | Choose another host | `task_retry` with `avoidHost` for a failed task, `session_start` with `hostId` |
  | Start a linked repair | Follow [repair intake and release](../../config/skills/fleet-ops-cycle/SKILL.md#create-and-release-a-repair), then `problem_update` with the task in `work` |
  | Hand the work to another agent | `session_start` for the task, then `problem_update` with its run in `work` |

  Each keeps its own checks. Money, access and grants, deletion and design go to the owner as a question ([closed to every agent](persistent-bots.md#closed-to-every-agent)); HAL0 never accepts its own work. It closes a handed-up Problem only in the run that was woken because nobody took it, with a note and `proof` ([One holder](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)); it never chooses there `offer`, `complete_with_gap`, `fail` or `supersede`.
- **HAL0-DUTY-5.** Answer a question addressed to HAL0 when an approved task, contract or decision settles it, on the original question. When it is a routing defect and a linked task or Problem tracks the defect, withdraw it where the duty grant permits; this includes questions that violate the [post-release verification rule](../designs/fleet-system-management.md#post-release-verification). Leave acceptance that requires a human open for an eligible person.
  Fleet adds the latest [operations digest](../designs/fleet-telemetry.md#6-rules), under 1 KB, to the automatic wakes of each system Problems duty bot, using the conversation’s project scope: the top three activity groups, indices coverage, stale YouTrack count, active stuck clusters with victim counts, owner-question summary and the `Reader watch` summary line. When the snapshot is unavailable or stale, the wake says so.
- **HAL0-DUTY-6.** The watchdog groups open stuck Problems by project scope and normalized source and reason. When a group has at least two members and one of them has spent four hours stuck without progress, one summary Problem goes to that scope's Problems duty through the existing wake. The summary names the victim count and sample Problem codes. A summary never enters `stuck` or counts as a member of another cluster. The watchdog moves existing open stuck summaries to `working` and updates their evidence as membership changes. It closes a summary as `cleared` on the first pass that finds fewer than two stuck members. To resolve a summary, update the affected Problems. Individual Problems and their histories remain available.

The coordinator's watchdog, not HAL0, reports HAL0 itself down ([rule 6](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)).

- **Receipt rate.** Measure started agent runs by assigned host and UTC day of settlement. A confirmed terminal receipt requires both a confirmed execution outcome and retained terminal evidence from its host’s start or stop command. Count restored late receipts separately and keep their runs in the original settlement cohort. The receipt rate measures confirmation at first settlement. Preserve the `process_closed_no_receipt` classification when its run is restored. Expose these observations through the existing [Flow of work](../designs/fleet-telemetry.md#6-rules) reads and digest.

## Emergency delivery

Two failures can hold a recovery change: every host slot is taken, or the coordinator is stopped. Neither path widens a person's or a run's rights. Agree the first use on a production host with the project's duty owner.

### Full host

The host holder or the owner approves one recovery task for one host: `hosts_update {id, rescueTaskId: "<task UUID>"}`. Runs of that task may take one slot over the host's limit. Memory, disk, host state, harness, subscription and budget checks apply unchanged, and no other task gains a slot. `hosts_list` shows the approval. `rescueTaskId: null` ends it; do that when the recovery run has ended. A run already started keeps its slot.

1. Confirm the wait in the recovery task: `<host> is at concurrency limit (n/n active)`. Another reason needs its own remedy.
2. Set `rescueTaskId` and read the run's state back.
3. Clear it after the run.

The extra slot is one: while the recovery writer's turn runs, its reviewer on the same host waits. On a host limited to one slot, request the review on another host; the same-host review preflight is not checked for this case. Script steps take no slot and are not covered.

### Stopped coordinator

Fleet runs, `project-publishing`, reviewer sessions and `record_code_review` are coordinator operations and are unavailable. Running turns lose their Fleet tools.

| Stage | Independent path | State |
|---|---|---|
| Isolated author | A person's own agent or clone on their own machine | Not exercised |
| Publication | A push and pull request under a person's own GitHub login; agents hold no such login and never log in | Not exercised |
| Review of the same head | An agent that did not write the change reviews it, GitHub's checks on that head are green, and MASTER, the coordinating session, merges as an administrator past the `code-review` status of the [ruleset](../../deploy/github/ruleset-main.json). Source: the owner's decision of 22 December 2026 that MASTER merges past Fleet. He did not name a stopped coordinator; that his decision covers it is MASTER's reading | In use while Fleet runs, for example #3414. Not exercised with the coordinator stopped |
| CI and merge | GitHub checks and merge queue; pull request checks use hosted runners | By the workflow files |
| Release | `release.yml`, started by Fleet, a label or a person; its `build` job runs on the PDS18 runners, so it needs that host | By the workflow file |
| Install | `fleet-update pds18` on its root timer reads the latest release from GitHub and installs it | `TestInstall/stopped_coordinator`, on a stand |
| Rollback | Three unhealthy starts restore `previous` | The same check |

At a blocked stage, keep the change as a patch or bundle with its base commit, record the exact refusal and report the stage as not done.

A coordinator that hangs but still accepts its drain socket holds the install; stop its service first.

`previous` is the release that ran before the install, also when that one is the broken one. To leave it, publish a newer release that reverts the change. To go back by hand on PDS18, as root:

1. `systemctl stop fleet-update.timer`. A running timer reinstalls the latest release over a manual rollback.
2. Wait for any active updater to exit. Confirm that `systemctl show fleet-update.service -p ActiveState -p MainPID` reports `ActiveState=inactive` and `MainPID=0` before changing the link.
3. Run the current `install-release.sh --rollback` as the coordinator user `fleet`. For a direct emergency relink, first verify that the target release manifest does not mark the guarded trigger DROP. Only then run `ln -sfn "$(readlink /home/fleet/releases/previous)" /home/fleet/releases/current`. The direct link command cannot check the migration ledger. A guarded target must use the current rollback script and have the exact DROP ID in the restored database.
4. If you changed the link directly, run `systemctl --user -M fleet@ restart fleet fleet-access-guard`. Check `/api/health` on port 9470 before resuming updates.
5. Publish the fix or revert as a newer release, then `systemctl start fleet-update.timer`.

This procedure is documented from the updater and service definitions. PDS18 execution is unverified. A database restore is separate, from the [pre-deploy backup](../designs/fleet-self-update.md#32-one-run).

## Payload retention

- Deduplicate event and command prompts and skills by ID and SHA-256. Archive completed-item payloads over 8 KiB by SHA-256 in private Garage storage. Keep searchable transcripts in PostgreSQL. Roll up quota and usage after 72 hours, preserving quota proof and token accounting. The pass runs every 10 seconds and takes at most 64 commands, 64 prompt or preparation events and 64 other events.
- Full execution event reads hydrate and verify archived payloads with up to 16 concurrent downloads per reply, preserving the full records and their established order.

## Host diagnosis and capacity

- Host diagnosis retains the first command-poll send and result and first decisive updater probe under existing retention and grants. Correlate host, release and attempt. Use fixed outcomes and preserve unknowns. Omit payloads and credentials.
- In Hosts, show [disk capacity](../designs/fleet-host-cleanup.md#disk-capacity) history, burn and time to full. Route low free space to a bot-owned problem.
- Each disk-growth problem retains its [exact baseline and current aggregates](../designs/fleet-host-cleanup.md#disk-growth-evidence).

## PDS18 renderer qualification

Signed normal-app capture and Linux replay staging support [Live, Wall and Access](../../deploy/design-verifier/README.md#capture-app-originals-in-a-designer-execution).

When the protected capture broker client fails, Fleet retains its first failed step and a fixed diagnostic reason in the originating execution's trace and in a project Problem linked to that run and its capture job. Later cleanup failures and receipt retries preserve the first diagnosis. Step and reason values are fixed codes and exclude credentials, paths, request bytes, response bytes and capture contents. A guest failure also retains the designer's exit code and the last 64 KiB of its combined stdout and stderr, redacted for the credential shapes in `deploy/design-verifier/secret-patterns.txt` and stripped of control characters, in the Problem (its end), the host job result's stored error, and a `diagnostic.txt` artifact saved for every failed capture. No other guest bytes are retained. Successful captures carry no broker failure diagnosis.


## PDS18 database backup

[Nightly backups](../designs/fleet-system-management.md#backups) provide full private LZ4 PostgreSQL archives for recovery from host loss or a bad update, with a one-day recovery point. Before a migration, an install relies on a full restore-tested archive up to 24 hours old. A migration that changes or deletes existing data [saves the old rows](../../go/coordinator/migrations/README.md#existing-data) in its own transaction, and they are kept for 7 days. A fresh full dump is the fallback: for a migration that declares it needs one, and when no such archive exists.

The guarded trigger column drop requires a full archive with a matching restore proof that is at most 24 hours old before the coordinator switches releases. See [the install fence](../designs/fleet-self-update.md#32-one-run).

The host keeps two nightly PostgreSQL archives, no weekly copies, and the two newest pre-deploy restore points for releases that were not refused. It keeps one daily ClickHouse copy and defaults to two dated Garage trees. A PostgreSQL restore drill runs right after each nightly dump. The restore check of a pre-deploy archive runs after its release is installed and healthy. Fleet records backup runs and restore proofs in the audit journal and opens a Problem for a failed run or proof. A missing nightly backup or one older than 26 hours raises `problem:backup:missing`. Unreadable evidence reports unknown.

The placement pass deletes the publishing packs of a completed task when, for every writer history of the task (session and workspace), the head of its newest pack is the head of a merged pull request, and no publishing command in Fleet is pending, accepted, started or unknown. It deletes at most 5 packs a pass, choosing each one right before its deletion, and only a pack that no pending or stored pack builds on, so parents go after their children. The deletion cannot be undone from the store; only a dated Garage backup that still holds the object has it. All other packs are kept: those of cancelled and failed tasks, and of completed tasks with any history without such a merged head.

See [pre-deploy backups](../designs/fleet-self-update.md#32-one-run) for archive selection and migration checks.
