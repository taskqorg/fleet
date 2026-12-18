-- The audit (audit.go, migration 82): one audit_log row per changed setting or object, written only by audit(). A
-- record is the row as the API shows it: payload (a reason, a note) under the columns, at in epoch ms.

-- name: AuditInsert :exec
INSERT INTO audit_log(id, target, field, previous, value, actor, on_behalf_of, holder, project_id, payload)
VALUES (@id::text, @target::text, @field::text, sqlc.narg(previous)::jsonb, sqlc.narg(value)::jsonb, @actor::text,
 sqlc.narg(on_behalf_of)::text, sqlc.narg(holder)::text, sqlc.narg(project_id)::text, @payload::jsonb);

-- name: AuditRecords :many
-- setting_changes: newest first, optionally of one target; the people list's own audit only for the owner.
SELECT seq, (payload || jsonb_strip_nulls(jsonb_build_object('id', id, 'target', target, 'field', field, 'actor', actor,
 'onBehalfOf', on_behalf_of, 'holder', holder, 'projectId', project_id, 'at', (extract(epoch FROM at) * 1000)::bigint))
 || jsonb_build_object('previous', previous, 'value', value))::jsonb AS data
FROM audit_log
WHERE (@target::text = '' OR target = @target::text)
 AND (@owner::boolean OR (target <> 'people' AND split_part(target, ':', 1) <> 'person-group'))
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

-- name: AuditAppPackResult :one
SELECT value FROM audit_log
WHERE target = 'publishing:taskqorg/fleet' AND field IN ('publish_draft', 'publish_draft_superseded', 'republish_draft') AND project_id = 'fleet'
  AND value->>'commandId' = @command_id::text AND value->>'hostId' = 'pds18-native'
ORDER BY seq DESC LIMIT 1;

-- name: FleetGarageRestoreProofs :many
SELECT value FROM audit_log
WHERE target LIKE 'backup:%' AND field='garage-restore' AND value->>'status'='ok'
  AND at > sqlc.arg(since)
ORDER BY seq DESC;


-- name: AuditFleetRepublishOwned :one
-- Bind an existing App publication to the same task, repository, branch and PR.
SELECT EXISTS (
 SELECT 1 FROM audit_log a
 JOIN execution e ON e.id = coalesce(a.value->>'sourceExecutionId', a.value->>'executionId')
 WHERE a.target = 'publishing:taskqorg/fleet' AND a.project_id = 'fleet'
   AND a.field = 'publish_draft' AND a.value->>'error' IS NULL AND a.value->>'state' = 'OPEN'
   AND a.value->>'host' = 'github.com' AND a.value->>'provider' = 'github'
   AND a.value->>'baseBranch' = 'main' AND a.value->>'number' = @number::text
   AND a.value->>'branch' = @branch::text AND e.project_id = 'fleet' AND e.task_id = @task_id::text
);

-- name: AuditDraftHeadAuthorized :one
-- Fleet itself authorized a push of exactly this head to this task's branch and PR, so a lost
-- publication receipt does not make the head foreign. A head nobody here authorized stays refused.
-- A relayed remote push records no intent; its handed-out publishing command is Fleet's authorization.
-- The caller already proved the PR number and branch belong to this task.
SELECT (EXISTS (
 SELECT 1 FROM execution e
 JOIN audit_log a ON a.target = 'execution:' || e.id AND a.project_id = e.project_id
 WHERE e.task_id = @task_id::text AND e.project_id = 'fleet' AND e.kind = 'agent_run'
   AND a.field = 'publishing_intent' AND a.value->>'branch' = @branch::text
   AND a.value->>'head' = @head_sha::text AND a.value->>'action' IN ('publish_draft','republish_draft')
   AND a.value->>'number' = @number::text
) OR EXISTS (
 SELECT 1 FROM execution e
 JOIN command c ON c.payload->'payload'->>'sourceExecutionId' = e.id
 WHERE e.task_id = @task_id::text AND e.project_id = 'fleet' AND e.kind = 'agent_run'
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
WITH history AS (
 SELECT seq, field, value FROM audit_log
 WHERE target = @target::text AND project_id = @project_id::text
   AND field IN ('publish_draft', 'republish_draft', 'status', 'merge_veto', 'merge_veto_legacy', 'merge_resume', 'cancel_merge_request')
   AND value->>'error' IS NULL
), binding AS (
 SELECT value->>'number' AS number, value->>'branch' AS branch
 FROM history
 WHERE field IN ('publish_draft', 'republish_draft', 'status', 'cancel_merge_request')
   AND nullif(value->>'number', '') IS NOT NULL AND value->>'number' <> '0'
   AND nullif(value->>'branch', '') IS NOT NULL
   AND (@number::text = '' OR value->>'number' = @number::text)
   AND (@branch::text = '' OR value->>'branch' = @branch::text)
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
      SELECT FROM history i WHERE i.field IN ('merge_veto', 'merge_veto_legacy')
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

-- name: AuditMergeAdmission :one
SELECT field, at, value FROM audit_log
WHERE target = @target::text AND project_id = @project_id::text
  AND field IN ('merge_admitted', 'merge_refused')
ORDER BY seq DESC LIMIT 1;

-- name: AuditAnyMergeAdmission :one
SELECT EXISTS(
  SELECT 1 FROM audit_log WHERE target = ANY(@targets::text[]) AND project_id = @project_id::text
    AND field IN ('merge_admitted', 'merge_refused')
)::boolean;

-- name: AuditTriggerAuthor :one
-- Read the author of this trigger revision from its retained settings record.
SELECT coalesce(on_behalf_of, actor)::text AS author, (on_behalf_of IS NOT NULL)::boolean AS delegated
FROM audit_log
WHERE target = 'trigger:' || @trigger_id::text AND field = 'revision' AND value = to_jsonb(@revision::int)
  AND at >= @created_at::timestamptz
ORDER BY seq DESC LIMIT 1;

-- name: AuditBranchHeadPublished :one
-- A publish_draft or republish_draft of the project pushed this branch at this head (a reviewer's checkout).
SELECT EXISTS (
 SELECT 1 FROM audit_log
 WHERE project_id = @project_id::text AND target LIKE 'publishing:%' AND field IN ('publish_draft', 'republish_draft')
   AND value->>'error' IS NULL AND value->>'branch' = @branch::text AND value->>'headSha' = @head_sha::text
);

-- name: TaskRetryReply :one
-- The reply of the first task_retry that carried this requestId, for an exact replay.
SELECT (payload->'fallback'->'reply')::text AS reply FROM audit_log
WHERE target = @target::text AND field = 'retry' AND payload->'fallback'->>'requestId' = @request_id::text
ORDER BY seq LIMIT 1;

-- name: TaskProgressAuthorizedHead :one
-- Only the fixed Fleet GitHub App direct intent and a fully scoped handed-out
-- relay can authorize progress for a head whose publication receipt is absent.
SELECT (EXISTS (
 SELECT 1 FROM execution e JOIN audit_log a ON a.target='execution:'||e.id AND a.project_id=e.project_id
 WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id='fleet' AND e.kind='agent_run' AND e.session_id=sqlc.arg(writer_session_id)::text
   AND lower(sqlc.arg(provider)::text)='github' AND lower(sqlc.arg(host)::text)='github.com'
   AND lower(sqlc.arg(repo)::text)='taskqorg/fleet'
   AND a.field='publishing_intent' AND a.value->>'branch'=sqlc.arg(branch)::text
   AND lower(a.value->>'head')=lower(sqlc.arg(head_sha)::text)
   AND a.value->>'action' IN ('publish_draft','republish_draft') AND a.value->>'number'=sqlc.arg(number)::text
) OR EXISTS (
 SELECT 1 FROM execution e JOIN command c ON c.payload->'payload'->>'sourceExecutionId'=e.id
 WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id='fleet' AND e.kind='agent_run' AND e.session_id=sqlc.arg(writer_session_id)::text
   AND c.project_id=e.project_id AND c.kind='publishing' AND c.tombstoned_at IS NULL AND c.handed_out IS TRUE
   AND c.payload->'payload'->>'action'='publish_draft' AND c.payload->'payload'->>'branch'=sqlc.arg(branch)::text
   AND lower(c.payload->'payload'->>'expectedHeadSha')=lower(sqlc.arg(head_sha)::text)
   AND lower(c.payload->'payload'->>'provider')=lower(sqlc.arg(provider)::text)
   AND lower(c.payload->'payload'->>'host')=lower(sqlc.arg(host)::text)
   AND lower(c.payload->'payload'->>'repo')=lower(sqlc.arg(repo)::text)
   AND c.payload->'payload'->>'number'=sqlc.arg(number)::text
))::boolean;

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

-- name: AuditOtherPublications :many
-- A record's arrival time is not its forge observation time. Return source evidence for ordering in Go.
SELECT DISTINCT ON (a.value) a.value, a.at, EXISTS(SELECT 1 FROM audit_log m WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target
 AND m.publishing_number=a.publishing_number AND m.target=a.target
 AND m.field='publish_draft_time_unknown' AND m.value=a.value)::boolean AS time_unknown FROM audit_log a
WHERE a.project_id = @project_id::text AND a.publishing_target = lower(@target::text)
 AND a.field IN ('publish_draft', 'publish_draft_superseded', 'republish_draft') AND a.value->>'error' IS NULL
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

-- name: TaskPublishingStatusCancelReceipts :many
-- Probe the indexed request identity before inspecting receipt JSON or source ownership.
WITH receipts AS MATERIALIZED (
 SELECT a.at, a.value FROM audit_log a
 WHERE a.project_id=sqlc.arg(project_id)::text
   AND a.publishing_target=lower('publishing:' || sqlc.arg(repo)::text)
   AND a.publishing_number=sqlc.arg(change_number)::text
   AND a.field='cancel_merge_request' AND a.at>=sqlc.arg(after_at)::timestamptz
)
SELECT a.at, a.value FROM receipts a
WHERE a.value->>'projectId'=sqlc.arg(project_id)::text
  AND a.value->>'action'='cancel_merge_request' AND coalesce(a.value->>'error','')=''
  AND upper(a.value->>'state')='OPEN'
  AND a.value->>'provider'=sqlc.arg(provider)::text
  AND lower(a.value->>'host')=lower(sqlc.arg(host)::text)
  AND lower(a.value->>'repo')=lower(sqlc.arg(repo)::text)
  AND a.value->>'branch'=sqlc.arg(branch)::text
  AND coalesce(a.value->>'baseBranch','')=sqlc.arg(base_branch)::text
  AND a.value->>'headSha'=sqlc.arg(head)::text
  AND (
    EXISTS (
      SELECT FROM (
        SELECT e.project_id, e.task_id, e.session_id, e.kind, e.tombstoned_at
        FROM execution e WHERE e.id=a.value->>'sourceExecutionId'
        OFFSET 0
      ) e LEFT JOIN session s ON s.id=e.session_id AND s.project_id=e.project_id
      WHERE e.project_id=sqlc.arg(project_id)::text AND e.kind='agent_run' AND e.tombstoned_at IS NULL
        AND coalesce(e.task_id,s.task_id)=sqlc.arg(task_id)::text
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
        AND c.project_id=sqlc.arg(project_id)::text AND c.kind='publishing'
        AND c.payload->'payload'->>'action'='cancel_merge_request'
        AND c.payload->'payload'->>'requestId'=a.value->>'requestId'
        AND c.payload->'payload'->>'projectId'=sqlc.arg(project_id)::text
        AND c.payload->'payload'->>'provider'=sqlc.arg(provider)::text
        AND lower(c.payload->'payload'->>'host')=lower(sqlc.arg(host)::text)
        AND lower(c.payload->'payload'->>'repo')=lower(sqlc.arg(repo)::text)
        AND c.payload->'payload'->>'baseBranch'=sqlc.arg(base_branch)::text
        AND nullif(c.payload->'payload'->>'sourceExecutionId','') IS NULL
        AND coalesce(nullif(c.payload->'payload'->>'branch',''),sqlc.arg(branch)::text)=sqlc.arg(branch)::text
        AND coalesce(c.payload->'payload'->>'number',sqlc.arg(change_number)::text)=sqlc.arg(change_number)::text
        AND coalesce(c.payload->'payload'->>'expectedHeadSha',sqlc.arg(head)::text)=sqlc.arg(head)::text
        AND (c.payload->'payload'->>'branch'=sqlc.arg(branch)::text
             OR c.payload->'payload'->>'number'=sqlc.arg(change_number)::text)
    ))
  );
