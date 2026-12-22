# Fleet operations

HAL0 duty, operations telemetry, PDS18 renderer qualification, and database backups. These rules extend the [Fleet contract](../../fleet.md).

## HAL0 operations duty

The Fleet operations bot uses the display name HAL0 (digit zero); bot display names remain configurable. HAL0 holds the system duty for problems ([routing rule](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)): it owns every problem without a project and those of project `fleet`, and wakes on a new or changed problem it owns, on new Needs you entries and on its daily reconciliation.

The [Fleet ops-cycle skill](../../config/skills/fleet-ops-cycle/SKILL.md) gives the procedure for a duty pass.

- **HAL0-DUTY-1.** Work a batched wake in the `problems` conversation. Use the individual problem conversation for a long investigation or to respond to a person there. Read the evidence (`problem_get`, `telemetry_findings`, `telemetry_trace`, `agent_gaps`, `delivery_history`, Bugsink) and match it to existing tasks, pull requests and problems.
  Continue or create one linked fix and set the phase (`working`, `review`, or `watching` for Problems outside task recovery). Verify the fix on the affected surface before closing as fixed; close a proved duplicate with the other problem named. Never wait for a person to approve a technical fix.
- **HAL0-DUTY-2.** Use `problem_recover` for technical recovery and eligible result offers. Use `problem_escalate` for `only-you`, `product` or `authority` choices. Give the diagnosis, prior actions, options and recommendation. Never ask whether to investigate.
- **HAL0-DUTY-3.** The daily reconciliation reports in HAL0's conversation, quietly: problems opened, fixed and stuck since the last one, open escalations, and any uncovered interval. Unknown, stale or partial telemetry stays unknown with its reason.
- **HAL0-DUTY-4.** Preserve active runs, explicit holds and dependencies; reread the task and current execution before acting. A wake that changes nothing records a quiet pass.
- **HAL0-DUTY-5.** HAL0's automatic wakes, including Flow watch and daily reconciliation, carry the latest [operations digest](../designs/fleet-telemetry.md#6-rules), under 1 KB. The digest gives the top three activity groups, indices coverage, stale YouTrack count, active stuck clusters with victim counts, owner-question summary and the `Reader watch` summary line. When the snapshot is unavailable or stale, the wake says so. Fleet builds the digest for each system Problems duty bot using the conversation’s project scope.
  On question wakes, triage the open questions named by the wake. In daily reconciliation, review the open questions in the granted duty scope, including older unresolved questions. Recheck each question's state, addressee, answer eligibility and linked work. Answer a technical question when the approved task or contract settles it and the authorized answer route permits HAL0 to answer. Use the existing project PM, task manager or Problems duty route for technical work outside HAL0's authority. Use the shared question answer rule. Leave acceptance requiring a human open for an eligible person. Use the original question and its audit trail. A stale, duplicate or superseded question needs verified evidence and an authorized disposition.
  When triage confirms an owner-addressed worker question is a routing defect and a linked task or Problem tracks it, withdraw the question without waiting for an owner answer where the duty grant permits. This includes questions that violate the [post-release verification rule](../designs/fleet-system-management.md#post-release-verification). Keep the linked work and genuine owner decisions open.
- **HAL0-DUTY-6.** The watchdog groups open stuck Problems by project scope and normalized source and reason. After any member has spent four hours stuck without progress, one summary Problem goes to that scope's Problems duty through the existing wake. The summary names the victim count and sample Problem codes. A summary never enters `stuck` or counts as a member of another cluster. The watchdog moves existing open stuck summaries to `working` and updates their evidence as membership changes. It closes a summary as `cleared` on the first pass that finds no stuck members. To resolve a summary, update the affected Problems. Individual Problems and their histories remain available.

The coordinator's watchdog, not HAL0, reports HAL0 itself down ([rule 6](../designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner)).

- **Receipt rate.** Measure started agent runs by assigned host and UTC day of settlement. A confirmed terminal receipt requires both a confirmed execution outcome and retained terminal evidence from its host’s start or stop command. Count restored late receipts separately and keep their runs in the original settlement cohort. The receipt rate measures confirmation at first settlement. Preserve the `process_closed_no_receipt` classification when its run is restored. Expose these observations through the existing [Flow of work](../designs/fleet-telemetry.md#6-rules) reads and digest.

## Payload retention

- Deduplicate event and command prompts and skills by ID and SHA-256. Archive completed-item payloads over 8 KiB by SHA-256 in private Garage storage. Keep searchable transcripts in PostgreSQL. Roll up quota and usage after 72 hours, preserving quota proof and token accounting.

## Host diagnosis and capacity

- Host diagnosis retains the first command-poll send and result and first decisive updater probe under existing retention and grants. Correlate host, release and attempt. Use fixed outcomes and preserve unknowns. Omit payloads and credentials.
- In Hosts, show [disk capacity](../designs/fleet-host-cleanup.md#disk-capacity) history, burn and time to full. Route impending exhaustion to a bot-owned problem.
- Each disk-growth problem retains its [exact baseline and current aggregates](../designs/fleet-host-cleanup.md#disk-growth-evidence).

## PDS18 renderer qualification

Signed normal-app capture and Linux replay staging support [Live, Wall and Access](../../deploy/design-verifier/README.md#capture-app-originals-in-a-designer-execution).

When the protected capture broker client fails, Fleet retains its first failed step and a fixed diagnostic reason in the originating execution's trace and in a project Problem linked to that run and its capture job. Later cleanup failures and receipt retries preserve the first diagnosis. Step and reason values are fixed codes and exclude credentials, paths, request bytes, response bytes and capture contents. A guest failure also retains the designer's exit code and the last 64 KiB of its combined stdout and stderr, redacted for the credential shapes in `deploy/design-verifier/secret-patterns.txt` and stripped of control characters, in the Problem (its end), the host job result's stored error, and a `diagnostic.txt` artifact saved for every failed capture. No other guest bytes are retained. Successful captures carry no broker failure diagnosis.

**Proposed.** The signed PDS18 updater stages fixed renderer inputs and may run one synthetic probe per [exact protected approval](../../deploy/design-verifier/README.md#fleet-qualification-target). Activation uses the existing broker and golden rotation and retains the previous signed payload. The receipt reports guest checks and confirmed teardown at probe time. It grants no capture or release authority.

## PDS18 database backup

[Nightly backups](../designs/fleet-system-management.md#backups) provide full private LZ4 PostgreSQL archives for recovery from host loss or a bad update, with a one-day recovery point. Before a migration, an install relies on a full restore-tested archive up to 24 hours old. A migration that changes or deletes existing data [saves the old rows](../../go/coordinator/migrations/README.md#existing-data) in its own transaction, and they are kept for 7 days. A fresh full dump is the fallback: for a migration that declares it needs one, and when no such archive exists.

The host keeps two nightly PostgreSQL archives, no weekly copies, and the two newest pre-deploy restore points for releases that were not refused. It keeps one daily ClickHouse copy and defaults to two dated Garage trees. PostgreSQL restore drills run after 05:00 UTC. Fleet records backup runs and restore proofs in the audit journal and opens a Problem for a failed run or proof. A missing nightly backup or one older than 26 hours raises `problem:backup:missing`. Unreadable evidence reports unknown.

The coordinator's Fleet publishing pack dry run inventories Garage and the dated Garage restore trees. Keep an object when a retained artifact or recovery dependency may reference it, when a D6 restore tree needs it, or when the evidence is incomplete. The inventory records counts, bytes, candidate keys and reasons as an artifact with a content hash. This operation only previews. A separate data-drop approval bound to the exact revalidated inventory and rollback is required before deletion.

See [pre-deploy backups](../designs/fleet-self-update.md#32-one-run) for archive selection and migration checks.
