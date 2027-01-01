-- The audit (audit.go, migration 82): one audit_log row per changed setting or object, written only by audit(). A
-- record is the row as the API shows it: payload (a reason, a note) under the columns, at in epoch ms.

-- name: AuditInsert :exec
INSERT INTO audit_log(id, target, field, previous, value, actor, on_behalf_of, holder, project_id, payload)
VALUES (@id::text, @target::text, @field::text, sqlc.narg(previous)::jsonb, sqlc.narg(value)::jsonb, @actor::text,
 sqlc.narg(on_behalf_of)::text, sqlc.narg(holder)::text, sqlc.narg(project_id)::text, @payload::jsonb);

-- name: AuditRecords :many
-- setting_changes: newest first, optionally of one target; the people list's own audit only for the owner, a person
-- group's for the owner and for whoever person_groups gives the group.
SELECT seq, (payload || jsonb_strip_nulls(jsonb_build_object('id', id, 'target', target, 'field', field, 'actor', actor,
 'onBehalfOf', on_behalf_of, 'holder', holder, 'projectId', project_id, 'at', (extract(epoch FROM at) * 1000)::bigint))
 || jsonb_build_object('previous', previous, 'value', value))::jsonb AS data
FROM audit_log
WHERE (@target::text = '' OR target = @target::text)
 AND (@owner::boolean OR target <> 'people' AND (split_part(target, ':', 1) <> 'person-group' OR target = ANY(@groups::text[])))
 AND (@architect::boolean OR split_part(target, ':', 1) <> 'heavy-command-group')
 AND (sqlc.narg(before)::bigint IS NULL OR seq < sqlc.narg(before)::bigint)
ORDER BY seq DESC LIMIT @lim::int;

-- name: AuditOfKind :many
-- The audit records of every target of a kind (account, connection: the target's part before ':'), oldest first.
SELECT target, (payload || jsonb_strip_nulls(jsonb_build_object('id', id, 'target', target, 'field', field, 'actor', actor,
 'onBehalfOf', on_behalf_of, 'holder', holder, 'projectId', project_id, 'at', (extract(epoch FROM at) * 1000)::bigint))
 || jsonb_build_object('previous', previous, 'value', value))::jsonb AS data
FROM audit_log WHERE split_part(target, ':', 1) = @kind::text ORDER BY seq;

-- name: PeopleCloudflareAudit :many
-- Retain the latest sync intent or result for each managed email after it leaves the roster.
SELECT DISTINCT ON (field) field, value
FROM audit_log
WHERE target = 'people' AND field LIKE 'cloudflare-access:%'
ORDER BY field, seq DESC;

-- name: AuditLatestOfTargets :many
-- The newest audit record of each named target (connections_drift: a connection's last settings change).
SELECT DISTINCT ON (target) target, (payload || jsonb_strip_nulls(jsonb_build_object('id', id, 'target', target, 'field', field, 'actor', actor,
 'onBehalfOf', on_behalf_of, 'holder', holder, 'projectId', project_id, 'at', (extract(epoch FROM at) * 1000)::bigint)))::jsonb AS data
FROM audit_log WHERE target = ANY(@targets::text[]) ORDER BY target, seq DESC;

-- name: AuditBackupDiskTaken :many
-- The free space each nightly backup took on the database host, most first: free before it minus the lowest sample during
-- it, as fleet-backup.sh reports both in its receipt (importBackupReceipt). A failed backup has no such numbers.
SELECT day::text AS day, taken::bigint AS taken FROM (
  SELECT substring(value->>'detail' FROM 'day=([0-9]{4}-[0-9]{2}-[0-9]{2})') AS day,
    substring(value->>'detail' FROM 'free_before_bytes=([0-9]{1,18})')::bigint
      - substring(value->>'detail' FROM 'free_lowest_sample_bytes=([0-9]{1,18})')::bigint AS taken
  FROM audit_log WHERE target LIKE 'backup:%' AND field = 'fleet-backup'
) night WHERE day IS NOT NULL AND taken > 0 ORDER BY taken DESC;

-- name: AuditAppPackResult :one
SELECT value FROM audit_log
WHERE target = @target::text AND field IN ('publish_draft', 'publish_draft_superseded', 'republish_draft', 'republish_draft_superseded') AND project_id = @project_id::text
  AND value->>'commandId' = @command_id::text AND value->>'hostId' = 'pds18-native'
ORDER BY seq DESC LIMIT 1;

-- name: AuditFleetRepublishOwned :one
-- Bind an existing App publication to the same task, repository, branch and PR. Two proofs:
--  * a publish_draft receipt of the task's own execution (rebase and review recovery);
--  * only when status_proof is set (rebase recovery, P-4150: the publish_draft receipt was lost): a status read by
--    the task's own execution of a fleet/ branch on which that task's own execution also holds a publishing intent
--    or a handed-out publishing command. Review recovery passes status_proof false and keeps the receipt-only proof.
-- One rule for both proofs: the PR is the lowest-numbered PR of the branch whose latest record is OPEN. A PR
-- recorded CLOSED or MERGED since then no longer blocks its replacement, and a replacement opened while the first
-- PR is still open does not bind. The branch's PR numbers come from records that name the branch; each number's
-- latest state comes from every state-carrying record of that number, close_pr and request_merge included (the
-- same fields as the delivery history), whether or not that record names the branch.
WITH branch_numbers AS (
 SELECT DISTINCT m.value->>'number' AS number
 FROM audit_log m
 WHERE m.target = @target::text AND m.project_id = @project_id::text
   AND m.field IN ('publish_draft', 'republish_draft', 'status') AND m.value->>'error' IS NULL
   AND m.value->>'branch' = @branch::text AND (m.value->>'number') ~ '^[1-9][0-9]*$'
), branch_pr AS (
 SELECT n.number, latest.state
 FROM branch_numbers n
 CROSS JOIN LATERAL (
  SELECT upper(s.value->>'state') AS state
  FROM audit_log s
  WHERE s.project_id = @project_id::text AND s.publishing_target = lower(@target::text) AND s.publishing_number = n.number
    AND s.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review', 'close_pr')
    AND coalesce(s.value->>'error', '') = '' AND coalesce(s.value->>'state', '') <> ''
  ORDER BY s.seq DESC
  LIMIT 1
 ) latest
)
SELECT EXISTS (
 SELECT 1 FROM audit_log a
 JOIN execution e ON e.id = coalesce(a.value->>'sourceExecutionId', a.value->>'executionId')
 WHERE a.target = @target::text AND a.project_id = @project_id::text
   AND a.field IN ('publish_draft', 'status') AND a.value->>'error' IS NULL AND a.value->>'state' = 'OPEN'
   AND (a.field = 'publish_draft' OR @status_proof::boolean AND @branch::text LIKE 'fleet/%' AND EXISTS (
     SELECT 1 FROM execution pe
     WHERE pe.task_id = @task_id::text AND pe.project_id = @project_id::text AND pe.kind = 'agent_run'
       AND (EXISTS (
         SELECT 1 FROM audit_log i WHERE i.target = 'execution:' || pe.id AND i.project_id = pe.project_id
           AND i.field = 'publishing_intent' AND i.value->>'branch' = @branch::text
           AND i.value->>'action' IN ('publish_draft','republish_draft'))
       OR EXISTS (
         SELECT 1 FROM command c WHERE c.payload->'payload'->>'sourceExecutionId' = pe.id
           AND c.kind = 'publishing' AND c.tombstoned_at IS NULL AND c.handed_out
           AND c.payload->'payload'->>'action' IN ('publish_draft','republish_draft')
           AND c.payload->'payload'->>'branch' = @branch::text))))
   AND @number::text = (SELECT number FROM branch_pr WHERE state = 'OPEN' ORDER BY number::bigint LIMIT 1)
   AND a.value->>'host' = 'github.com' AND a.value->>'provider' = 'github'
   AND a.value->>'baseBranch' = 'main' AND a.value->>'number' = @number::text
   AND a.value->>'branch' = @branch::text
   AND e.project_id = @project_id::text AND e.task_id = @task_id::text
);

-- name: AuditDraftHeadAuthorized :one
-- Fleet itself authorized a push of exactly this head to this task's branch and PR, so a lost
-- publication receipt does not make the head foreign. A head nobody here authorized stays refused.
-- A relayed remote push records no intent; its handed-out publishing command is Fleet's authorization.
-- An intent that names a PR must name this one. An ordinary publish_draft sends no PR number, so its intent has none.
-- The caller already proved the PR number and branch belong to this task.
SELECT (EXISTS (
 SELECT 1 FROM execution e
 JOIN audit_log a ON a.target = 'execution:' || e.id AND a.project_id = e.project_id
 WHERE e.task_id = @task_id::text AND e.project_id = @project_id::text AND e.kind = 'agent_run'
   AND a.field = 'publishing_intent' AND a.value->>'branch' = @branch::text
   AND a.value->>'head' = @head_sha::text AND a.value->>'action' IN ('publish_draft','republish_draft')
   AND (a.value->>'number' = @number::text OR a.value->>'action' = 'publish_draft' AND a.value->>'number' IS NULL)
) OR EXISTS (
 SELECT 1 FROM execution e
 JOIN command c ON c.payload->'payload'->>'sourceExecutionId' = e.id
 WHERE e.task_id = @task_id::text AND e.project_id = @project_id::text AND e.kind = 'agent_run'
   AND c.kind = 'publishing' AND c.tombstoned_at IS NULL AND c.handed_out
   AND c.payload->'payload'->>'action' = 'publish_draft'
   AND c.payload->'payload'->>'branch' = @branch::text
   AND c.payload->'payload'->>'expectedHeadSha' = @head_sha::text
))::boolean;

-- name: AuditDraftRebaseAttempted :one
-- A previous authorization permits exact readback only, including after a pack relay fails.
SELECT EXISTS (
 SELECT 1 FROM execution source
 JOIN execution prior ON prior.session_id = source.session_id AND prior.task_id = source.task_id AND prior.project_id = source.project_id
 JOIN audit_log a ON a.target = 'execution:' || prior.id AND a.project_id = prior.project_id
 WHERE source.id = @source_id::text AND a.field = 'publishing_intent'
   AND a.value->>'draftRebase' = 'true' AND a.value->>'authorizationKey' <> @authorization_key::text
   AND a.value->>'branch' = @branch::text AND a.value->>'number' = @number::text
   AND a.value->>'head' = @head::text AND a.value->>'lease' = @lease::text
);

-- name: AuditForgeMergeVeto :one
-- Apply intent order. A receipt without intent can represent a legacy veto only
-- when it came from a coordinator cancellation command, not a worker turn.
WITH history AS MATERIALIZED (
 SELECT seq, field, value FROM audit_log
 WHERE target = @target::text AND project_id = @project_id::text
   -- Use the publishing identity index while retaining the exact target match.
   AND publishing_target = lower(@target::text)
   AND field IN ('merge_veto', 'merge_veto_legacy', 'merge_resume', 'cancel_merge_request', 'merge_stopped')
   AND value->>'error' IS NULL
), binding AS (
 SELECT value->>'branch' AS branch
 FROM audit_log
 WHERE target = @target::text AND project_id = @project_id::text
   AND publishing_target = lower(@target::text)
   AND field IN ('publish_draft', 'republish_draft', 'status', 'cancel_merge_request')
   AND value->>'error' IS NULL
   AND publishing_number NOT IN ('', '0')
   AND nullif(value->>'branch', '') IS NOT NULL
   AND (@number::text = '' OR publishing_number = @number::text)
 ORDER BY seq DESC LIMIT 1
), scope AS (
 SELECT nullif(@number::text, '') AS number,
        coalesce(nullif(@branch::text, ''), (SELECT branch FROM binding)) AS branch
), decisions AS (
 SELECT h.seq, h.field,
        coalesce(h.value->>'number', receipt.value->>'number') AS number,
        coalesce(nullif(h.value->>'branch', ''), receipt.value->>'branch') AS branch
 FROM history h
 LEFT JOIN LATERAL (
   SELECT r.value FROM history r
   WHERE h.field = 'merge_veto_legacy' AND r.field = 'cancel_merge_request'
     AND r.value->>'commandId' = h.value->>'commandId'
   ORDER BY r.seq DESC LIMIT 1
 ) receipt ON true
 WHERE h.field IN ('merge_veto', 'merge_resume')
    OR (h.field = 'merge_veto_legacy' AND receipt.value IS NOT NULL)
    OR (h.field = 'cancel_merge_request' AND EXISTS (
      SELECT FROM command c
      WHERE c.id = h.value->>'commandId' AND c.execution_id = h.value->>'executionId'
        AND c.kind = 'publishing' AND c.payload->'payload'->>'action' = 'cancel_merge_request'
    ) AND NOT EXISTS (
      -- merge_stopped: the stopped task is the gate, not a veto (task_stop.go).
      SELECT FROM history i WHERE i.field IN ('merge_veto', 'merge_veto_legacy', 'merge_stopped')
        AND i.value->>'commandId' = h.value->>'commandId'
    ))
)
SELECT coalesce((
 SELECT CASE WHEN d.field <> 'merge_resume' THEN d.seq ELSE 0 END FROM decisions d CROSS JOIN scope s
 WHERE (s.number = d.number OR s.branch = d.branch)
   AND (s.number IS NULL OR d.number IS NULL OR d.number = s.number)
   AND (s.branch IS NULL OR d.branch IS NULL OR d.branch = s.branch)
 ORDER BY d.seq DESC LIMIT 1
), 0)::bigint AS veto_seq;

-- name: PublishedChangeTask :one
-- The task whose execution made the newest receipt of a change, found by number or, without one, by branch.
-- Separate the number branch so generic plans can use the full publishing identity index. Extract the source
-- before the join so RLS allows an indexed lookup on execution.id.
WITH receipts AS MATERIALIZED (
 SELECT a.seq, a.value->>'sourceExecutionId' AS source_id
 FROM (
  SELECT seq, field, value FROM audit_log
  WHERE project_id = @project_id::text AND publishing_target = lower(@target::text)
    AND @number::text <> '' AND publishing_number = @number::text
  UNION ALL
  SELECT seq, field, value FROM audit_log
  WHERE project_id = @project_id::text AND publishing_target = lower(@target::text)
    AND @number::text = '' AND value->>'branch' = @branch::text
 ) a
 WHERE a.field IN ('publish_draft', 'republish_draft', 'mark_ready', 'request_merge')
   AND coalesce(a.value->>'error', '') = ''
)
SELECT coalesce(e.task_id, s.task_id)::text AS task_id
FROM receipts a JOIN execution e ON e.id = a.source_id
LEFT JOIN session s ON s.id = e.session_id
WHERE coalesce(e.task_id, s.task_id) IS NOT NULL
ORDER BY a.seq DESC LIMIT 1;

-- name: ChangeFirstRunStart :one
-- When the run started that first published the newest change of a branch.
WITH receipts AS MATERIALIZED (
 SELECT a.seq, a.publishing_number, coalesce(nullif(a.value->>'sourceExecutionId',''), a.value->>'executionId') AS source_id
 FROM audit_log a
 WHERE a.project_id = @project_id::text AND a.publishing_target = lower(@target::text) AND a.value->>'branch' = @branch::text
   AND a.field IN ('publish_draft', 'publish_draft_superseded') AND coalesce(a.value->>'error', '') = ''
)
SELECT e.started_at::timestamptz AS started_at
FROM receipts r JOIN execution e ON e.id = r.source_id
WHERE e.started_at IS NOT NULL AND r.publishing_number = (SELECT publishing_number FROM receipts ORDER BY seq DESC LIMIT 1)
ORDER BY r.seq LIMIT 1;

-- name: ChangeMergeStop :one
-- The newest reason to switch a change's merge off (its task stopped, or Fleet requested a merge) and the commands
-- queued for it since. by_runs (an ended task): only the merge requests of runs
-- count, not the end itself or a person's own request.
WITH reason AS (
 SELECT greatest(
  (SELECT max(seq) FROM audit_log WHERE target = @task_target::text AND field = 'merge_stop_requested' AND NOT @by_runs::boolean),
  (SELECT max(seq) FROM audit_log WHERE project_id = @project_id::text AND publishing_target = lower(@target::text)
    AND publishing_number = @number::text AND field IN ('request_merge', 'request_merge_superseded')
    AND coalesce(value->>'error', '') = '' AND (NOT @by_runs::boolean OR coalesce(value->>'sourceExecutionId', '') <> '')), 0) AS seq
)
SELECT reason.seq::bigint AS requested, count(a.seq)::bigint AS attempts,
 coalesce((array_agg(a.value->>'commandId' ORDER BY a.seq DESC))[1], '')::text AS command_id
FROM reason LEFT JOIN audit_log a ON a.project_id = @project_id::text AND a.publishing_target = lower(@target::text)
 AND a.publishing_number = @number::text AND a.field = 'merge_stopped' AND a.seq > reason.seq
GROUP BY reason.seq;

-- name: ChangeStopHistory :many
-- Fleet's effective receipts for a change's draft state and merge, and the times a person let its task go on
-- (human_stop.go).
SELECT field, at, COALESCE(value->>'draftEventId', '')::text AS draft_event_id FROM audit_log
WHERE project_id = @project_id::text AND publishing_target = lower(@target::text) AND publishing_number = @number::text
  AND (field IN ('mark_ready', 'request_merge', 'cancel_merge_request') OR (
    field = 'draft_rebase_converted' AND value->>'provider' = @provider::text AND value->>'host' = @host::text))
  AND coalesce(value->>'error', '') = ''
  AND coalesce(value#>>'{result,alreadyReady}', '') <> 'true' AND coalesce(value#>>'{result,alreadyInactive}', '') <> 'true'
UNION ALL
SELECT field, at, ''::text AS draft_event_id FROM audit_log WHERE target = @task_target::text AND field = 'forge_stop_released'
ORDER BY at;

-- name: RecordedDraftRebaseEvent :one
SELECT coalesce((
  SELECT value->>'draftEventId' FROM audit_log
  WHERE project_id = @project_id::text AND publishing_target = lower(@target::text)
    AND publishing_number = @number::text AND field = 'draft_rebase_converted'
    AND value->>'receiptKey' = @receipt_key::text
  ORDER BY seq DESC LIMIT 1
), '')::text;

-- name: AuditMergeAdmission :one
SELECT field, at, value FROM audit_log
WHERE target = @target::text AND project_id = @project_id::text
  AND field IN ('merge_admitted', 'merge_refused')
ORDER BY seq DESC LIMIT 1;

-- name: AuditAnyMergeAdmission :one
SELECT EXISTS(
  SELECT 1 FROM audit_log a WHERE a.target = ANY(@targets::text[]) AND a.project_id = @project_id::text AND a.field = 'merge_admitted'
    AND NOT EXISTS (SELECT 1 FROM audit_log r WHERE r.target = a.target AND r.project_id = a.project_id
      AND r.field = 'merge_refused' AND r.seq > a.seq)
)::boolean;

-- name: DraftRebaseMergeHistory :many
-- A legacy admission may precede any forge-visible merge state. Older admissions
-- carry the task and change in their History payload, without the exact scope hash.
SELECT a.target, a.field, a.value, a.seq FROM audit_log a
WHERE a.project_id = @project_id::text
  AND a.target LIKE 'publishing-merge:%' AND a.field = 'merge_admitted'
  AND (a.value->>'changeScope' = @change_scope::text OR (
    a.value->>'changeScope' IS NULL AND a.at >= @published_at::timestamptz AND a.payload->>'taskId' = @task_id::text
    AND lower(a.payload->>'change') = lower(@change_key::text)))
  AND NOT EXISTS (
    SELECT 1 FROM audit_log r WHERE r.project_id = a.project_id AND r.target = a.target
      AND r.field = 'merge_refused' AND r.seq > a.seq)
UNION ALL
SELECT a.target, a.field, a.value, a.seq FROM audit_log a
WHERE a.project_id = @project_id::text
  AND a.publishing_target = lower(@publishing_target::text) AND a.publishing_number = @number::text
  AND a.field IN ('request_merge', 'request_merge_superseded') AND coalesce(a.value->>'error', '') = '';

-- name: AuditTriggerAuthor :one
-- Read the author of this trigger revision from its retained settings record.
SELECT coalesce(on_behalf_of, actor)::text AS author, (on_behalf_of IS NOT NULL)::boolean AS delegated,
       (actor LIKE 'execution:%')::boolean AS agent_saved, coalesce(project_id, '')::text AS project_id
FROM audit_log
WHERE target = 'trigger:' || @trigger_id::text AND field = 'revision' AND value = to_jsonb(@revision::int)
  AND at >= @created_at::timestamptz
ORDER BY seq DESC LIMIT 1;

-- name: AuditTriggerSaver :one
-- Who saved the trigger last; a deleted trigger can still have a turn in the queue.
SELECT actor FROM audit_log WHERE target = 'trigger:' || @trigger_id::text AND field = 'revision' ORDER BY seq DESC LIMIT 1;

-- name: AuditReviewBranchHeadPublished :one
-- Scope receipt lookup to writer runs before reading audit. A previous execution of the writer can have published.
WITH writer_runs AS MATERIALIZED (
 SELECT id, project_id FROM execution
 WHERE project_id = @project_id::text AND session_id = @writer_session_id::text
   AND kind = 'agent_run' AND tombstoned_at IS NULL
   AND (NOT @require_successful::boolean OR task_id IS NOT DISTINCT FROM sqlc.narg(writer_task_id)::text)
)
SELECT EXISTS (
 SELECT 1 FROM writer_runs source
 CROSS JOIN LATERAL (
  SELECT a.value FROM audit_log a
  WHERE a.publishing_receipt_source_key = md5(source.id) AND a.project_id = source.project_id
    AND a.target LIKE 'publishing:%' AND a.field IN ('publish_draft', 'republish_draft')
   AND (NOT @require_successful::boolean OR a.target = 'publishing:' || @repo::text)
  OFFSET 0
 ) receipt
 WHERE receipt.value->>'sourceExecutionId' = source.id AND receipt.value->>'error' IS NULL
   AND (NOT @require_successful::boolean OR COALESCE(receipt.value->>'outcome','completed') = 'completed')
   AND receipt.value->>'branch' = @branch::text AND receipt.value->>'headSha' = @head_sha::text
   AND receipt.value->>'provider' = @provider::text AND receipt.value->>'host' = @host::text
   AND receipt.value->>'repo' = @repo::text
);

-- name: TaskRetryReply :one
-- The reply of the first task_retry that carried this requestId, for an exact replay.
SELECT (payload->'fallback'->'reply')::text AS reply FROM audit_log
WHERE target = @target::text AND field = 'retry' AND payload->'fallback'->>'requestId' = @request_id::text
ORDER BY seq LIMIT 1;

-- name: AuditPublishingReceiptAt :one
-- Find the first commit of an identical host receipt. Choose the index path separately so prepared generic plans
-- can use the command key. Non-string command IDs use the original lookup because equal JSON numbers can render differently.
WITH matching_receipt AS NOT MATERIALIZED (
  SELECT at, publishing_command_key FROM audit_log
  WHERE project_id = @project_id::text AND target = @target::text
    AND field IN ('publish_draft', 'publish_draft_superseded') AND value = @value::jsonb
)
SELECT (CASE WHEN jsonb_typeof(@value::jsonb->'commandId') = 'string' THEN
    (SELECT min(at) FROM matching_receipt WHERE publishing_command_key = md5(@value::jsonb->>'commandId'))
  ELSE (SELECT min(at) FROM matching_receipt)
  END)::timestamptz AS at;

-- name: AuditPublishingReceiptWasSuperseded :one
-- This durable disposition prevents a replay from reviving an old head after Delivery cache loss.
SELECT EXISTS(SELECT 1 FROM audit_log WHERE project_id = @project_id::text
 AND target = @target::text AND field = 'publish_draft_superseded' AND value = @value::jsonb)::boolean;

-- name: AuditPublishingReceiptTimeUnknown :one
-- An observation rejected as future on first receipt remains unknown on every replay.
SELECT EXISTS(SELECT 1 FROM audit_log WHERE project_id = @project_id::text
 AND target = @target::text AND field = 'publish_draft_time_unknown' AND value = @value::jsonb)::boolean;

-- name: AuditActionReceipt :one
-- Whether this identical receipt of a merge request or a rebase republication is on record, and whether it was filed as
-- historical.
SELECT (count(*) > 0)::boolean AS committed, coalesce(bool_or(field <> @action::text), false)::boolean AS superseded
FROM audit_log
WHERE project_id = @project_id::text AND publishing_target = lower(@target::text)
 AND publishing_number = @value::jsonb->>'number'
 AND field IN (@action::text, @action::text || '_superseded') AND target = @target::text AND value = @value::jsonb;

-- name: AuditLaterPublishingRecords :many
-- Other records of the same change that were committed after an observation. The caller compares their source times.
SELECT value, at FROM audit_log
WHERE project_id = @project_id::text AND publishing_target = lower(@target::text)
 AND publishing_number = (@number::bigint)::text AND at >= @since::timestamptz
 AND field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review', 'cancel_merge_request', 'close_pr')
 AND coalesce(value->>'error', '') = '' AND coalesce(value->>'state', '') <> ''
 AND lower(value->>'provider') = lower(@provider::text) AND lower(value->>'host') = lower(@host::text)
 AND value <> @value::jsonb;

-- name: AuditOtherPublications :many
-- A record's arrival time is not its forge observation time. Return source evidence for ordering in Go.
SELECT DISTINCT ON (a.value) a.value, a.at, EXISTS(SELECT 1 FROM audit_log m WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target
 AND m.publishing_number=a.publishing_number AND m.target=a.target
 AND m.field='publish_draft_time_unknown' AND m.value=a.value)::boolean AS time_unknown FROM audit_log a
WHERE a.project_id = @project_id::text AND a.publishing_target = lower(@target::text)
 AND a.field IN ('publish_draft', 'publish_draft_superseded', 'republish_draft', 'republish_draft_superseded') AND a.value->>'error' IS NULL
 AND a.publishing_number=(@number::bigint)::text
 AND lower(a.value->>'provider')=lower(@provider::text)
 AND lower(a.value->>'host')=lower(@host::text) AND lower(a.value->>'repo')=lower(@repo::text)
 AND a.value <> @value::jsonb AND a.value->>'headSha' <> @value::jsonb->>'headSha' ORDER BY a.value, a.at;

-- name: AuditClosePublications :many
SELECT a.value, a.at FROM audit_log a
WHERE a.project_id = @project_id::text AND a.publishing_target = lower(@target::text)
 AND a.value->>'error' IS NULL AND a.field='close_pr' AND upper(a.value->>'state')='CLOSED'
 AND a.publishing_number=(@number::bigint)::text AND lower(a.value->>'provider')=lower(@provider::text)
 AND lower(a.value->>'host')=lower(@host::text) AND lower(a.value->>'repo')=lower(@repo::text);

-- name: AuditPublicationSuperseded :one
-- A durably closed retirement has its own closure time.
SELECT EXISTS (
 SELECT 1 FROM forge_retirement r
 WHERE r.project_id = @project_id::text AND lower(r.provider) = lower(@provider::text) AND lower(r.forge_host) = lower(@host::text)
   AND lower(r.repo) = lower(@repo::text) AND r.request_number = @number::bigint
   AND r.closed_at IS NOT NULL AND r.deleted_at IS NULL
   AND (sqlc.narg(since)::timestamptz IS NULL OR r.closed_at::timestamptz >= sqlc.narg(since)::timestamptz)
)::boolean;

-- name: RetainedPublishingDisplayHistory :many
-- A single history read for the selected task receipts. Probe the audit identity
-- before inspecting JSON or cancellation authority.
WITH candidates AS MATERIALIZED (
 SELECT i::integer AS candidate, k->>'project_id' AS project_id, k->>'provider' AS provider,
        k->>'host' AS host, k->>'repo' AS repo, k->>'number' AS number,
        k->>'branch' AS branch, k->>'base_branch' AS base_branch, k->>'head' AS head,
        k->>'task_id' AS task_id, (k->>'since')::timestamptz AS since,
        (k->>'cancel_since')::timestamptz AS cancel_since
 FROM jsonb_array_elements(sqlc.arg(bindings)::jsonb) WITH ORDINALITY AS b(k,i)
), project_numbers AS MATERIALIZED (
 SELECT project_id, jsonb_object_agg(number, true) AS numbers
 FROM candidates WHERE number IS NOT NULL GROUP BY project_id
), retirements AS MATERIALIZED (
 SELECT p.project_id, r.provider, r.forge_host, r.repo, r.request_number, r.closed_at
 FROM project_numbers p CROSS JOIN LATERAL (
  SELECT r.provider, r.forge_host, r.repo, r.request_number, r.closed_at
  FROM forge_retirement r
  WHERE r.project_id=p.project_id AND r.closed_at IS NOT NULL AND r.deleted_at IS NULL
    AND p.numbers ? r.request_number::text
  OFFSET 0
 ) r
)
SELECT k.candidate, 'retirement'::text AS field, max(r.closed_at::timestamptz)::timestamptz AS at,
       '{}'::jsonb AS value, false AS time_unknown
FROM candidates k JOIN retirements r ON r.project_id=k.project_id AND lower(r.provider)=lower(k.provider)
 AND lower(r.forge_host)=lower(k.host) AND lower(r.repo)=lower(k.repo) AND r.request_number::text=k.number
WHERE k.since IS NULL OR r.closed_at::timestamptz>=k.since
GROUP BY k.candidate
UNION ALL
SELECT k.candidate, a.field, a.at, a.value, a.time_unknown
FROM candidates k CROSS JOIN LATERAL (
 SELECT DISTINCT ON (a.value) 'publication'::text AS field, a.at, a.value, EXISTS (
   SELECT FROM audit_log m
   WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
     AND m.target=a.target AND m.field='publish_draft_time_unknown' AND m.value=a.value
 )::boolean AS time_unknown
 FROM audit_log a
 WHERE a.project_id=k.project_id AND a.publishing_target=lower('publishing:' || k.repo)
   AND a.publishing_number=k.number AND a.field IN ('publish_draft','publish_draft_superseded','republish_draft','republish_draft_superseded')
   AND a.value->>'error' IS NULL
   AND lower(a.value->>'provider')=lower(k.provider)
   AND lower(a.value->>'host')=lower(k.host) AND lower(a.value->>'repo')=lower(k.repo)
   AND a.value->>'headSha'<>k.head
 -- The first commit is the upper bound of an untimed publication observation.
 ORDER BY a.value,a.at
) a
UNION ALL
SELECT k.candidate, a.field, a.at, a.value, false
FROM candidates k CROSS JOIN LATERAL (
 SELECT a.field, a.at, a.value
 FROM audit_log a
 WHERE a.project_id=k.project_id AND a.publishing_target=lower('publishing:' || k.repo)
   AND a.publishing_number=k.number AND a.field='close_pr'
   AND a.value->>'error' IS NULL AND upper(a.value->>'state')='CLOSED'
   AND lower(a.value->>'provider')=lower(k.provider)
   AND lower(a.value->>'host')=lower(k.host) AND lower(a.value->>'repo')=lower(k.repo)
 OFFSET 0
) a
UNION ALL
SELECT k.candidate, 'cancel_merge_request', a.at, a.value, false
FROM candidates k CROSS JOIN LATERAL (
 SELECT a.at, a.value FROM audit_log a
 WHERE k.cancel_since IS NOT NULL AND a.project_id=k.project_id
   AND a.publishing_target=lower('publishing:' || k.repo) AND a.publishing_number=k.number
   AND a.field='cancel_merge_request' AND a.at>=k.cancel_since
   AND a.value->>'projectId'=k.project_id
    AND a.value->>'action'='cancel_merge_request' AND coalesce(a.value->>'error','')=''
    AND upper(a.value->>'state')='OPEN'
    AND a.value->>'provider'=k.provider
    AND lower(a.value->>'host')=lower(k.host)
    AND lower(a.value->>'repo')=lower(k.repo)
    AND a.value->>'branch'=k.branch
    AND coalesce(a.value->>'baseBranch','')=k.base_branch
    AND a.value->>'headSha'=k.head
    AND (
      EXISTS (
        SELECT FROM (
          SELECT e.project_id, e.task_id, e.session_id, e.kind, e.tombstoned_at
          FROM execution e WHERE e.id=a.value->>'sourceExecutionId'
          OFFSET 0
        ) e LEFT JOIN session s ON s.id=e.session_id AND s.project_id=e.project_id
        WHERE e.project_id=k.project_id AND e.kind='agent_run' AND e.tombstoned_at IS NULL
          AND coalesce(e.task_id,s.task_id)=k.task_id
      )
      OR (nullif(a.value->>'sourceExecutionId','') IS NULL AND EXISTS (
        -- An owner can cancel by change number or branch without naming a source execution.
        -- Require its coordinator-owned command and retain the already bound task in the display.
        SELECT FROM (
          SELECT c.execution_id, c.host_id, c.project_id, c.kind, c.payload
          FROM command c WHERE c.id=a.value->>'commandId'
          OFFSET 0
        ) c
        WHERE c.execution_id=a.value->>'executionId' AND c.host_id=a.value->>'hostId'
          AND c.project_id=k.project_id AND c.kind='publishing'
          AND c.payload->'payload'->>'action'='cancel_merge_request'
          AND c.payload->'payload'->>'requestId'=a.value->>'requestId'
          AND c.payload->'payload'->>'projectId'=k.project_id
          AND c.payload->'payload'->>'provider'=k.provider
          AND lower(c.payload->'payload'->>'host')=lower(k.host)
          AND lower(c.payload->'payload'->>'repo')=lower(k.repo)
          AND c.payload->'payload'->>'baseBranch'=k.base_branch
          AND nullif(c.payload->'payload'->>'sourceExecutionId','') IS NULL
          AND coalesce(nullif(c.payload->'payload'->>'branch',''),k.branch)=k.branch
          AND coalesce(c.payload->'payload'->>'number',k.number)=k.number
          AND coalesce(c.payload->'payload'->>'expectedHeadSha',k.head)=k.head
          AND (c.payload->'payload'->>'branch'=k.branch
               OR c.payload->'payload'->>'number'=k.number)
      ))
    )
 OFFSET 0
) a;

-- name: DeliveryProofVerdict :one
SELECT id, value FROM audit_log
WHERE project_id = @project_id::text AND target = @target::text
  AND field = 'delivery-proof-reconcile:' || @fingerprint::text
ORDER BY seq LIMIT 1;

-- name: ProblemAuditHistory :many
-- Probe exact audit targets under RLS. Only the task's own matching recovery receipt
-- and the visible, confirmed terminal state of a stall pass supplement the Problem audit.
SELECT a.seq, a.at, a.field, coalesce(a.previous #>> '{}','')::text AS previous,
 CASE WHEN a.field = 'takeover' THEN coalesce(a.value->>'action', '') ELSE coalesce(a.value #>> '{}','') END::text AS value,
 a.actor, coalesce(a.payload->>'transition','')::text AS transition,
 coalesce(a.payload->>'reason','') <> '' AS has_reason,
 (a.target = @code_target::text)::bool AS canonical,
 jsonb_build_array(a.at, a.field, a.previous, a.value, a.actor, a.on_behalf_of, a.payload)::text AS signature,
 coalesce(pass.state::text, '')::text AS delivery_outcome
FROM audit_log a
LEFT JOIN LATERAL (
 SELECT e.state FROM execution e
 WHERE a.field = 'stall-pass' AND e.id = (a.value #>> '{}')
   AND e.observation = 'confirmed' AND e.state IN ('failed', 'cancelled', 'succeeded')
 OFFSET 0
) pass ON true
WHERE a.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
 AND ((a.target IN (@code_target::text, @id_target::text)
       AND a.field IN ('open', 'close', 'stall-stage', 'owner_bot_id', 'holder', 'stall-pass', 'given',
         'returned', 'phase', 'snoozedUntil', 'work', 'recovery', 'owner-deadline', 'wake-filter', 'takeover'))
   OR (a.target = 'task:' || sqlc.narg(task_id)::text AND a.field = 'recovery'
       AND starts_with(a.payload->>'reason', @recovery_prefix::text)
       AND EXISTS (SELECT 1 FROM task t WHERE t.id = sqlc.narg(task_id)::text
                   AND t.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text)))
ORDER BY a.seq;

-- name: ProblemFact :one
-- The latest cause proof or restoration of a Problem (fleet-system-management.md, Outcome, cause proof and work result).
SELECT value, at FROM audit_log
WHERE project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text AND target = @target::text AND field = @field::text
ORDER BY seq DESC LIMIT 1;
