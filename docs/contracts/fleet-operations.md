# Fleet operations

HAL0 duty, operations telemetry, PDS18 renderer qualification, and database backups. These rules extend the [Fleet contract](../../fleet.md).

## HAL0 operations duty

The Fleet operations bot uses the display name HAL0 (digit zero); bot display names remain configurable. HAL0 holds the system duty for problems ([routing rule](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)): every problem without a project and those of project `fleet`.

Its instructions live in the repository (owner decision 2026-12-23): the profile [`fleet-ops`](../../config/agents/fleet-ops.json) and the skill [`fleet-ops-cycle`](../../config/skills/fleet-ops-cycle/SKILL.md), changed by a reviewed pull request. The bot's stored instructions stay empty. A lesson from an incident goes into code first and into the text last.

HAL0 works through Fleet operations and its granted connections only. Its profile grants no native tool (`tools: []`): no shell, no file of the host, no web page. New wakes take Codex GPT-6.2 Sol first and Claude Sonnet as fallback through the `fleet-ops` model class. Placement follows the effective harness and model preferences. Each fresh Problems-list wake selects again, including in a standing HAL0 conversation. On Codex, the empty tool grant disables the shell, local image reads, web search and collaboration, removes Code Mode host functions and uses a read-only native sandbox. Only executors that enforce this grant may take the Codex route. A Claude run without the `Read` tool gets no file content in its messages either. Claude's `ToolSearch` stays in every Claude run except Code Mode `only`: it loads the definition of an operation when the run needs it, reads no file, and keeps all other definitions out of the first request. The profile adds [Code Mode](../designs/fleet-code-mode.md), so that HAL0 picks the fields of a large reply in code; there it has only Fleet operations and connections as functions.

- **HAL0-DUTY-1.** HAL0's list is the Problems that did not clear by themselves, the stalled tasks and the questions addressed to it. The coordinator holds the plan, the priorities and what HAL0 hands up. One item has one holder.
- **HAL0-DUTY-2.** Work a wake's [batch](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner) in its fresh conversation, from the dossiers; what the next conversation must know goes into the Problem. A Problem's own conversation is for a long investigation or a person's message there. Match each cause to existing tasks, pull requests and problems, then continue or create one linked fix. Use `problem_recover` for technical recovery and eligible result offers. Never wait for a person to approve a technical fix.
- **HAL0-DUTY-3.** An item is finished only with a recorded [outcome](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner): done, waiting for an open task, a question, a run that HAL0 started and `work` names, or a watch, handed up, or closed as nothing to do. Verify a fix on the affected surface before closing as fixed; close a proved duplicate with the other problem named. Unknown, stale or partial evidence stays unknown with its reason.
- **HAL0-DUTY-4.** Hand up to the coordinator, with `problem_escalate` and kind `coordinator`, what HAL0 cannot settle. The owner gets only what he alone can give, named in `need`: money, access, deletion, design or a result that would be lost. Say in plain words what he has to decide. Give the diagnosis, prior actions and recommendation. Never ask whether to investigate.
- **HAL0-DUTY-5.** Answer a question addressed to HAL0 when an approved task, contract or decision settles it, on the original question. When it is a routing defect and a linked task or Problem tracks the defect, withdraw it where the duty grant permits; this includes questions that violate the [post-release verification rule](../designs/fleet-system-management.md#post-release-verification). Leave acceptance that requires a human open for an eligible person.
  Fleet adds the latest [operations digest](../designs/fleet-telemetry.md#6-rules), under 1 KB, to the automatic wakes of each system Problems duty bot, using the conversation’s project scope: the top three activity groups, indices coverage, stale YouTrack count, active stuck clusters with victim counts, owner-question summary and the `Reader watch` summary line. When the snapshot is unavailable or stale, the wake says so.
- **HAL0-DUTY-6.** The watchdog groups open stuck Problems by project scope and normalized source and reason. When a group has at least two members and one of them has spent four hours stuck without progress, one summary Problem goes to that scope's Problems duty through the existing wake. The summary names the victim count and sample Problem codes. A summary never enters `stuck` or counts as a member of another cluster. The watchdog moves existing open stuck summaries to `working` and updates their evidence as membership changes. It closes a summary as `cleared` on the first pass that finds fewer than two stuck members. To resolve a summary, update the affected Problems. Individual Problems and their histories remain available.

The coordinator's watchdog, not HAL0, reports HAL0 itself down ([rule 6](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)).

- **Receipt rate.** Measure started agent runs by assigned host and UTC day of settlement. A confirmed terminal receipt requires both a confirmed execution outcome and retained terminal evidence from its host’s start or stop command. Count restored late receipts separately and keep their runs in the original settlement cohort. The receipt rate measures confirmation at first settlement. Preserve the `process_closed_no_receipt` classification when its run is restored. Expose these observations through the existing [Flow of work](../designs/fleet-telemetry.md#6-rules) reads and digest.

## Payload retention

- Deduplicate event and command prompts and skills by ID and SHA-256. Archive completed-item payloads over 8 KiB by SHA-256 in private Garage storage. Keep searchable transcripts in PostgreSQL. Roll up quota and usage after 72 hours, preserving quota proof and token accounting.
- Full execution event reads hydrate and verify archived payloads concurrently, preserving the full records and their established order.

## Host diagnosis and capacity

- Host diagnosis retains the first command-poll send and result and first decisive updater probe under existing retention and grants. Correlate host, release and attempt. Use fixed outcomes and preserve unknowns. Omit payloads and credentials.
- In Hosts, show [disk capacity](../designs/fleet-host-cleanup.md#disk-capacity) history, burn and time to full. Route impending exhaustion to a bot-owned problem.
- Each disk-growth problem retains its [exact baseline and current aggregates](../designs/fleet-host-cleanup.md#disk-growth-evidence).

## PDS18 renderer qualification

Signed normal-app capture and Linux replay staging support [Live, Wall and Access](../../deploy/design-verifier/README.md#capture-app-originals-in-a-designer-execution).

When the protected capture broker client fails, Fleet retains its first failed step and a fixed diagnostic reason in the originating execution's trace and in a project Problem linked to that run and its capture job. Later cleanup failures and receipt retries preserve the first diagnosis. Step and reason values are fixed codes and exclude credentials, paths, request bytes, response bytes and capture contents. A guest failure also retains the designer's exit code and the last 64 KiB of its combined stdout and stderr, redacted for the credential shapes in `deploy/design-verifier/secret-patterns.txt` and stripped of control characters, in the Problem (its end), the host job result's stored error, and a `diagnostic.txt` artifact saved for every failed capture. No other guest bytes are retained. Successful captures carry no broker failure diagnosis.


## PDS18 database backup

[Nightly backups](../designs/fleet-system-management.md#backups) provide full private LZ4 PostgreSQL archives for recovery from host loss or a bad update, with a one-day recovery point. Before a migration, an install relies on a full restore-tested archive up to 24 hours old. A migration that changes or deletes existing data [saves the old rows](../../go/coordinator/migrations/README.md#existing-data) in its own transaction, and they are kept for 7 days. A fresh full dump is the fallback: for a migration that declares it needs one, and when no such archive exists.

The host keeps two nightly PostgreSQL archives, no weekly copies, and the two newest pre-deploy restore points for releases that were not refused. It keeps one daily ClickHouse copy and defaults to two dated Garage trees. A PostgreSQL restore drill runs right after each nightly dump. The restore check of a pre-deploy archive runs after its release is installed and healthy. Fleet records backup runs and restore proofs in the audit journal and opens a Problem for a failed run or proof. A missing nightly backup or one older than 26 hours raises `problem:backup:missing`. Unreadable evidence reports unknown.

The placement pass deletes the publishing packs of a completed task when, for every writer history of the task (session and workspace), the head of its newest pack is the head of a merged pull request, and no publishing command in Fleet is pending, accepted, started or unknown. It deletes at most 5 packs a pass, choosing each one right before its deletion, and only a pack that no pending or stored pack builds on, so parents go after their children. The deletion cannot be undone from the store; only a dated Garage backup that still holds the object has it. All other packs are kept: those of cancelled and failed tasks, and of completed tasks with any history without such a merged head.

See [pre-deploy backups](../designs/fleet-self-update.md#32-one-run) for archive selection and migration checks.
