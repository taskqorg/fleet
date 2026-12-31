-- Set-based reads for problems_list.waiting recovery eligibility (T-FLT-1678).
-- Every query mirrors its single-item counterpart under the caller's read snapshot and RLS scope.

-- name: WaitingTasksByIDs :many
SELECT * FROM task WHERE id = ANY(sqlc.arg(ids)::text[]);

-- name: WaitingTaskAcceptanceExecutions :many
SELECT DISTINCT ON (x.task_id)
  x.task_id::text AS task_id,
  x.id, x.kind, x.state, x.observation, x.problem, x.session_id, x.started_at, x.ended_at,
  x.directed_by, x.project_id,
  coalesce(x.profile_id, x.data->'agentConfig'->>'id', '')::text AS profile_id,
  coalesce(x.data->>'automaticStop', '')::text AS automatic_stop,
  coalesce(x.data->'report'->>'outcome', '')::text AS outcome,
  execution_never_started(x)::boolean AS never_started
FROM execution x
WHERE x.task_id = ANY(sqlc.arg(task_ids)::text[])
  AND x.kind NOT IN ('pipeline_step','child_agent','tool_run')
  AND x.tombstoned_at IS NULL
  AND task_primary_attempt(x)
ORDER BY x.task_id, x.seq DESC;

-- name: WaitingTaskEarlierExecutions :many
SELECT DISTINCT ON (x.task_id)
  x.task_id::text AS task_id,
  x.id, x.kind, x.state, x.observation, x.problem, x.session_id, x.started_at, x.ended_at,
  x.directed_by, x.project_id,
  coalesce(x.profile_id, x.data->'agentConfig'->>'id', '')::text AS profile_id,
  coalesce(x.data->>'automaticStop', '')::text AS automatic_stop,
  coalesce(x.data->'report'->>'outcome', '')::text AS outcome,
  execution_never_started(x)::boolean AS never_started
FROM execution x
WHERE x.task_id = ANY(sqlc.arg(task_ids)::text[])
  AND x.kind NOT IN ('pipeline_step','child_agent','tool_run')
  AND x.tombstoned_at IS NULL
  AND task_primary_attempt(x)
  AND x.state = 'succeeded' AND x.observation = 'confirmed'
  AND coalesce(x.data->'report'->>'outcome', CASE WHEN x.kind = 'agent_run' THEN '' ELSE 'succeeded' END) = 'succeeded'
ORDER BY x.task_id, execution_never_started(x), x.seq DESC;

-- name: WaitingTaskDeliveryProofs :many
SELECT * FROM task_delivery_result WHERE task_id = ANY(sqlc.arg(task_ids)::text[]);

-- name: WaitingTaskPublishingStatusReceipts :many
WITH task_scope AS MATERIALIZED (
 SELECT id, project_id FROM task
 WHERE id = ANY(sqlc.arg(task_ids)::text[]) AND project_id = ANY(sqlc.arg(project_ids)::text[])
),
task_executions AS MATERIALIZED (
 SELECT t.id AS task_id, source.id, source.project_id, source.kind, source.tombstoned_at
 FROM task_scope t
 JOIN execution source ON source.task_id=t.id AND source.project_id=t.project_id
 UNION ALL
 SELECT t.id AS task_id, source.id, source.project_id, source.kind, source.tombstoned_at
 FROM task_scope t
 JOIN session s ON s.task_id=t.id AND s.project_id=t.project_id AND s.tombstoned_at IS NULL
 CROSS JOIN LATERAL (
  SELECT e.id, e.project_id, e.kind, e.tombstoned_at, e.task_id
  FROM execution e
  WHERE e.session_id=s.id AND e.project_id=t.project_id
  OFFSET 0
 ) source
 WHERE source.task_id IS NULL
), receipts AS MATERIALIZED (
 SELECT source.task_id, a.at, a.value, a.field, a.target, a.project_id, a.publishing_target, a.publishing_number
 FROM task_executions source
 CROSS JOIN LATERAL (
  SELECT a.at, a.value, a.field, a.target, a.project_id, a.publishing_target, a.publishing_number
  FROM audit_log a
  WHERE a.publishing_receipt_source_key=md5(source.id) AND a.project_id=source.project_id
    AND a.target LIKE 'publishing:%'
    AND a.field IN ('publish_draft','republish_draft','status','mark_ready','request_merge','record_code_review')
  OFFSET 0
 ) a
 WHERE source.kind='agent_run' AND source.tombstoned_at IS NULL
   AND a.value->>'sourceExecutionId'=source.id AND a.value->>'projectId'=source.project_id
   AND coalesce(a.value->>'error','')='' AND upper(a.value->>'state') IN ('OPEN','MERGED')
)
SELECT a.task_id::text AS task_id, a.project_id::text AS project_id, a.at, a.value, a.field,
 EXISTS (SELECT FROM audit_log m
  WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
    AND m.target=a.target AND m.field='publish_draft_time_unknown' AND m.value=a.value)::boolean AS time_unknown,
 EXISTS (SELECT FROM audit_log m
  WHERE m.project_id=a.project_id AND m.publishing_target=a.publishing_target AND m.publishing_number=a.publishing_number
    AND m.target=a.target AND m.field='publish_draft_superseded' AND m.value=a.value)::boolean AS superseded
FROM receipts a;

-- name: WaitingTaskOriginalArtifacts :many
SELECT task_id::text AS task_id, coalesce(legacy_id,id)::text AS id, name,
 (execution_id IS NULL)::boolean AS task_only
FROM artifact
WHERE task_id = ANY(sqlc.arg(task_ids)::text[]) AND state='stored' AND role='original'
  AND name NOT LIKE 'mcp-lifecycle-%' AND tombstoned_at IS NULL
ORDER BY task_id, seq;

-- name: WaitingTaskUnscopedFlags :many
-- Caller runs this under unscoped(q, ...) for tasks already proven visible to the caller.
SELECT t.task_id::text AS task_id,
 EXISTS (SELECT 1 FROM question q WHERE q.task_id=t.task_id AND q.state='open' AND q.kind <> 'acceptance'
  AND question_blocks_work(q.holds_work, q.id, q.task_id, q.data))::boolean AS has_open_blocking_question,
 EXISTS (SELECT 1 FROM task_dependency d LEFT JOIN task dep ON dep.id=d.depends_on_task_id
  WHERE d.task_id=t.task_id AND d.kind='blocks' AND NOT task_result_ready(d.depends_on_task_id))::boolean AS has_open_dependency,
 (CASE WHEN (
  EXISTS (SELECT 1 FROM execution x WHERE x.task_id=t.task_id
   AND x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
   AND x.state IN ('preparing','running','waiting') AND NOT (x.data ? 'receiptHistoryOnly'))
  OR EXISTS (SELECT 1 FROM session s JOIN execution x ON x.session_id=s.id
   WHERE s.task_id=t.task_id AND x.task_id IS NULL
   AND x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
   AND x.state IN ('preparing','running','waiting') AND NOT (x.data ? 'receiptHistoryOnly'))
  OR EXISTS (SELECT 1 FROM execution p JOIN session s ON s.created_by_execution_id=p.id JOIN execution x ON x.session_id=s.id
   WHERE p.task_id=t.task_id AND x.task_id IS NULL
   AND NOT (x.state='preparing' AND x.wait_reason IS NOT NULL AND coalesce((x.data->>'placementDefect')::boolean, false))
   AND x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
   AND x.state IN ('preparing','running','waiting') AND NOT (x.data ? 'receiptHistoryOnly'))
  OR EXISTS (SELECT 1 FROM queued_message qm JOIN session ss ON ss.id=qm.session_id
   WHERE qm.state IN ('queued','steering') AND qm.tombstoned_at IS NULL
   AND (qm.task_id=t.task_id OR ss.task_id=t.task_id OR ss.payload->>'deliveryId'=t.task_id))
  OR EXISTS (SELECT 1 FROM task_wake w WHERE w.kind='reply' AND w.disposition IS NULL AND w.task_id=t.task_id)
 ) THEN true ELSE task_has_active_linked_executions(t.task_id) END)::boolean AS pending_work
FROM unnest(sqlc.arg(task_ids)::text[]) AS t(task_id);

-- name: WaitingTaskLivenessWakes :many
SELECT t.task_id::text AS task_id,
 EXISTS (SELECT 1 FROM task_wake w WHERE w.task_id=t.task_id AND w.disposition IS NULL)::boolean AS liveness_wake_pending,
 EXISTS (SELECT 1 FROM task_wake w WHERE w.task_id=t.task_id AND w.disposition IS NULL AND w.kind <> 'problem-task')::boolean AS liveness_wake_pending_offering
FROM unnest(sqlc.arg(task_ids)::text[]) AS t(task_id);

-- name: WaitingTaskRecoveryProblems :many
SELECT p.target_id::text AS task_id, p.id, coalesce(p.data->>'executionId','')::text AS execution_id,
 p.cause, p.question_id, coalesce(p.data->>'stallKind','')::text AS stall_kind,
 CASE WHEN p.question_id IS NOT NULL THEN EXISTS (
  SELECT 1 FROM question q WHERE q.id=p.question_id AND q.state='open' AND question_blocks_work(q.holds_work, q.id, q.task_id, q.data)
 ) ELSE false END::boolean AS question_blocks_recovery
FROM problem p
WHERE p.state='open' AND p.source='task-recovery' AND p.target_kind='task' AND p.target_id = ANY(sqlc.arg(task_ids)::text[]);

-- name: WaitingTaskOpenAcceptances :many
SELECT task_id::text AS task_id, id, execution_id, asked_by, data
FROM question
WHERE task_id = ANY(sqlc.arg(task_ids)::text[]) AND kind='acceptance' AND state='open'
 AND NOT task_recovery_offer_retired(id);

-- name: WaitingTaskBotAcceptances :many
SELECT DISTINCT ON (task_id)
 task_id::text AS task_id, id, project_id, execution_id, data, asked_by, addressed_to
FROM question
WHERE task_id = ANY(sqlc.arg(task_ids)::text[]) AND state='open' AND kind='acceptance'
 AND addressed_to LIKE 'bot:%' AND tombstoned_at IS NULL
ORDER BY task_id, seq;

-- name: WaitingTaskLatestPublishedPRs :many
WITH task_execs AS MATERIALIZED (
 SELECT task_id::text AS task_id, id FROM execution
 WHERE task_id = ANY(sqlc.arg(task_ids)::text[]) AND tombstoned_at IS NULL
 UNION
 SELECT s.task_id::text AS task_id, e.id FROM session s JOIN execution e ON e.session_id = s.id
 WHERE s.task_id = ANY(sqlc.arg(task_ids)::text[]) AND s.tombstoned_at IS NULL AND e.tombstoned_at IS NULL
)
SELECT DISTINCT ON (source.task_id)
 source.task_id::text AS task_id,
 COALESCE(a.value->>'provider', '')::text AS provider,
 COALESCE(a.value->>'host', '')::text AS host,
 COALESCE(a.value->>'repo', '')::text AS repo,
 (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END)::bigint AS number,
 COALESCE(a.value->>'branch', '')::text AS branch,
 COALESCE(NULLIF(a.value->>'baseBranch', ''), 'main')::text AS base_branch,
 COALESCE(a.value->>'headSha', '')::text AS head_sha,
 COALESCE(a.value->>'url', '')::text AS url,
 COALESCE(a.value->>'state', '')::text AS state,
 COALESCE(a.value->>'sourceExecutionId', '')::text AS source_execution_id,
 a.at AS published_at
FROM task_execs source
CROSS JOIN LATERAL (
 SELECT p.at, p.seq, p.value FROM audit_log p
 WHERE p.publishing_receipt_source_key = md5(source.id)
   AND p.target LIKE 'publishing:%' AND p.field IN ('publish_draft', 'republish_draft')
 OFFSET 0
) a
WHERE a.value->>'sourceExecutionId' = source.id
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END) > 0
ORDER BY source.task_id, a.at DESC, a.seq DESC;

-- name: WaitingTaskReviewChangeStates :many
-- Precompute leakproof index keys in keys so audit_log_publishing_identity uses
-- (project_id, publishing_target, publishing_number, field) under FORCE RLS, and
-- scan forge_retirement once per distinct project_id instead of once per key.
WITH keys AS MATERIALIZED (
 SELECT ordinality::int AS candidate,
  (v->>'project_id')::text AS project_id,
  (v->>'provider')::text AS provider,
  (v->>'forge_host')::text AS forge_host,
  (v->>'repo')::text AS repo,
  lower(v->>'repo')::text AS repo_lower,
  ('publishing:' || (v->>'repo'))::text AS target,
  lower('publishing:' || (v->>'repo'))::text AS publishing_target,
  (v->>'number')::bigint AS number,
  ((v->>'number')::bigint)::text AS publishing_number,
  (v->>'branch')::text AS branch
 FROM jsonb_array_elements(sqlc.arg(keys)::jsonb) WITH ORDINALITY AS t(v, ordinality)
), project_numbers AS MATERIALIZED (
 SELECT project_id, array_agg(DISTINCT number) AS numbers
 FROM keys
 GROUP BY project_id
), retirements AS MATERIALIZED (
 SELECT p.project_id, r.provider, r.forge_host, r.repo, r.request_number, r.source_ref, r.expected_head_sha,
  CASE WHEN pg_input_is_valid(r.closed_at, 'timestamp with time zone') THEN r.closed_at::timestamptz END AS observed_at
 FROM project_numbers p
 CROSS JOIN LATERAL (
  SELECT r.provider, r.forge_host, r.repo, r.request_number, r.source_ref, r.expected_head_sha, r.closed_at
  FROM forge_retirement r
  WHERE r.project_id = p.project_id
   AND r.request_number = ANY(p.numbers)
   AND r.closed_at IS NOT NULL
   AND r.deleted_at IS NULL
  OFFSET 0
 ) r
)
SELECT k.candidate, obs.state, obs.head, obs.observed_at
FROM keys k
CROSS JOIN LATERAL (
 SELECT state, head, observed_at FROM (
  SELECT (value->>'state')::text AS state, COALESCE(value->>'headSha', '')::text AS head,
   COALESCE(CASE WHEN value#>>'{result,observedAt}' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T'
     AND pg_input_is_valid(value#>>'{result,observedAt}', 'timestamp with time zone')
     THEN (value#>>'{result,observedAt}')::timestamptz END, at)::timestamptz AS observed_at,
   seq
  FROM audit_log
  WHERE project_id = k.project_id
   AND publishing_target = k.publishing_target AND target = k.target
   AND value->>'provider' = k.provider
   AND value->>'host' = k.forge_host
   AND value->>'branch' = k.branch
   AND publishing_number = k.publishing_number
   AND field IN ('status', 'request_merge', 'mark_ready', 'record_code_review', 'publish_draft', 'republish_draft')
   AND COALESCE(value->>'outcome', 'completed') = 'completed'
   AND COALESCE(value->>'error', '') = ''
   AND lower(value->>'state') IN ('open', 'opened', 'closed', 'merged')
  UNION ALL
  SELECT 'CLOSED'::text, r.expected_head_sha, r.observed_at, NULL::bigint
  FROM retirements r
  WHERE r.project_id = k.project_id AND r.provider = k.provider
   AND r.forge_host = k.forge_host
   AND (r.repo = k.repo OR (r.provider = 'github' AND lower(r.repo) = k.repo_lower))
   AND r.request_number = k.number AND r.source_ref = k.branch
 ) o
 WHERE o.observed_at IS NOT NULL
 ORDER BY o.observed_at DESC, o.seq DESC NULLS FIRST LIMIT 1
) obs;

-- name: WaitingTaskStallObservationSchedulesFields :many
SELECT tr.id, tr.session_id, tr.bot_id, tr.project_id, tr.revision, tr.name, tr.preset_id, tr.text,
       tr.when_kind, tr.every_ms, tr.daily_time, tr.daily_zone, tr.if_changed, tr.enabled, tr.effective_since,
       tr.change_cursor, tr.next_at, tr.last_slot, tr.fires, tr.last_fire_at, tr.quiet_checks, tr.quiet_since,
       tr.last_error, tr.limits_signaled, tr.created_at, tr.observed_schedule_day, tr.scheduled_fires,
       tr.delivery_watch, tr.shadow, tr.enabled_by, tr.op, tr.op_input,
       coalesce(s.task_id, '')::text AS session_task_id
FROM trigger tr JOIN session s ON s.id=tr.session_id
WHERE tr.project_id = ANY(sqlc.arg(project_ids)::text[]) AND s.project_id=tr.project_id
  AND s.tombstoned_at IS NULL AND s.archived_at IS NULL AND s.director_access_revoked_at IS NULL
  AND tr.enabled AND NOT tr.shadow AND tr.name<>'' AND tr.when_kind IN ('daily','every')
  AND (s.task_id = ANY(sqlc.arg(task_ids)::text[]) OR
    (s.task_id IS NULL AND s.bot_id IS NOT NULL AND s.subject='problems' AND tr.when_kind='daily'))
  AND tr.text ~* '^[[:space:]]*(Fleet:[[:space:]]*)?(observe|read-only)[[:space:]]+'
ORDER BY tr.id;

-- name: WaitingTaskStallExternalDecisions :many
SELECT * FROM question
WHERE task_id = ANY(sqlc.arg(task_ids)::text[]) AND tombstoned_at IS NULL
  AND kind='operator_decision' AND state IN ('open','answered')
  AND data->'deliveryAuthority'->>'authority' IN ('external_authority','project_policy','project_grant')
ORDER BY seq DESC;

-- name: WaitingSessionsByIDs :many
SELECT * FROM session WHERE id = ANY(sqlc.arg(ids)::text[]);

-- name: WaitingExecutionActiveOfSessions :many
SELECT DISTINCT ON (session_id) *
FROM execution
WHERE kind IN ('agent_run','host_job') AND session_id = ANY(sqlc.arg(session_ids)::text[])
  AND state IN ('preparing','running','waiting')
  AND CASE WHEN state IN ('preparing','running','waiting') THEN NOT (data ? 'receiptHistoryOnly') ELSE false END
  AND (state <> 'preparing' OR wait_reason IS DISTINCT FROM 'bot-paused')
ORDER BY session_id, seq;

-- name: WaitingQueuedActiveMessagesBySessions :many
SELECT * FROM queued_message
WHERE state IN ('queued','steering') AND session_id = ANY(sqlc.arg(session_ids)::text[])
ORDER BY (sent_by IS NOT DISTINCT FROM 'Fleet' AND NOT (source IS NOT DISTINCT FROM 'wake' AND coalesce(request_id,'') LIKE 'reply:%')),
 created_at, seq;

-- name: WaitingTaskReplyFlags :many
WITH pairs AS MATERIALIZED (
 SELECT (v->>'task_id')::text AS task_id, nullif(v->>'session_id', '')::text AS session_id
 FROM jsonb_array_elements(sqlc.arg(pairs)::jsonb) AS t(v)
)
SELECT p.task_id::text AS task_id, coalesce(p.session_id, '')::text AS session_id,
 EXISTS (
  SELECT 1 FROM task_wake w JOIN question qq ON qq.id=w.source_id
  WHERE w.kind='reply' AND w.disposition IS NULL
  AND (w.task_id=p.task_id OR (p.session_id IS NOT NULL AND qq.session_id=p.session_id))
 )::boolean AS wake_pending_reply,
 EXISTS (
  SELECT 1 FROM task_wake w JOIN question qq ON qq.id=w.source_id
  WHERE w.kind='reply' AND (w.task_id=p.task_id OR (p.session_id IS NOT NULL AND qq.session_id=p.session_id))
  AND w.disposition IN ('reply receipt needs recovery','asking session requires recovery','asking execution unavailable',
    'asking turn ownership requires recovery','reply requires recovery','reconciliation exhausted')
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id=p.task_id AND e.kind='agent_run'
    AND e.started_at>qq.answered_at AND e.tombstoned_at IS NULL
    AND coalesce(e.request_id,'') NOT LIKE 'recover:%' AND coalesce(e.request_id,'') NOT LIKE 'verify-delivery:%')
 )::boolean AS reply_recovery_blocked
FROM pairs p;

-- name: WaitingProblemsOpenByCauses :many
SELECT DISTINCT cause FROM problem WHERE cause = ANY(sqlc.arg(causes)::text[]) AND state = 'open';

-- name: WaitingTaskRecoveries :many
SELECT task_id,project_id,task_recovery_deadline(r)::pg_catalog.timestamptz AS deadline,generation,turns,execution_id,progress,explicit_retry,clock_at
FROM task_recovery r WHERE task_id = ANY(sqlc.arg(task_ids)::text[]);

-- name: WaitingTaskDeliveryRejections :many
SELECT task_id::text AS task_id, coalesce(execution_id,'')::text AS execution_id, data, answered_at
FROM question
WHERE task_id = ANY(sqlc.arg(task_ids)::text[]) AND kind='acceptance' AND state='answered' AND answer='rejected'
UNION ALL
SELECT substring(target from 6)::text AS task_id, coalesce(value->>'executionId','')::text AS execution_id, value AS data, at AS answered_at
FROM audit_log
WHERE target = ANY(sqlc.arg(targets)::text[]) AND field='result_reopened';
