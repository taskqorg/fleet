-- name: SpendConfigurationCandidates :many
-- Result milestones, not task or run state, choose the cohort. A delivery
-- that precedes the window can still qualify through a live check inside it.
SELECT sqlc.embed(t)
FROM task t
LEFT JOIN task_delivery_result d ON d.task_id=t.id AND d.project_id=t.project_id
WHERE t.project_id=sqlc.arg(project_id) AND t.tombstoned_at IS NULL AND (
 (t.accepted_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND t.accepted_at < sqlc.arg(win_to)::pg_catalog.timestamptz)
 OR (t.accepted_at IS NULL AND d.proof->>'delivered'='true' AND (
   CASE WHEN pg_input_is_valid(d.proof->>'deliveredAt', 'timestamp with time zone')
        THEN (d.proof->>'deliveredAt')::timestamptz END >= sqlc.arg(win_from)
   OR EXISTS (SELECT 1 FROM execution e
    WHERE e.task_id=t.id AND e.project_id=t.project_id AND e.kind='agent_run'
     AND e.data->'report'->>'liveCheck'=d.verification_key AND e.ended_at >= sqlc.arg(win_from)
     AND e.ended_at < sqlc.arg(win_to))
 ))
)
ORDER BY t.id;

-- name: SpendConfigurationAcceptedExecution :one
-- A later diagnostic turn cannot replace the selected run. Preserve explicit
-- selection even when the result contains no artifact.
SELECT coalesce(
 (SELECT q.execution_id FROM question q
  WHERE q.task_id=t.id AND q.project_id=t.project_id AND q.kind='acceptance'
    AND q.state='answered' AND q.answer='accepted' AND q.answered_at<=t.accepted_at
    AND q.answered_by=t.accepted_by AND q.execution_id IS NOT NULL
  ORDER BY q.answered_at DESC, q.seq DESC LIMIT 1),
 (SELECT a.value #>> '{}' FROM audit_log a
  WHERE a.target=t.id AND a.project_id=t.project_id AND a.field='result_auto_accepted'
  ORDER BY a.seq DESC LIMIT 1),
 '')::text AS execution_id
FROM task t WHERE t.id=$1;

-- name: SpendConfigurationAcceptedDelivery :one
SELECT a.value
FROM audit_log a JOIN task t ON t.id=a.target AND t.project_id=a.project_id
WHERE t.id=$1 AND a.field='delivery_reconciled' AND a.at<=t.accepted_at
ORDER BY a.seq DESC LIMIT 1;

-- name: SpendConfigurationRuns :many
-- A turn that never started cost nothing and is no run.
SELECT e.id, e.task_id, e.started_at, e.ended_at,
 coalesce(e.profile_id,'')::text AS profile,
 coalesce(e.profile_revision::text,'')::text AS revision,
 coalesce(nullif(x.model,''),e.model,'')::text AS model,
 coalesce(e.harness,'')::text AS harness,
 coalesce(e.host_id,'')::text AS host,
 x.api_ms, coalesce(x.api_ms_basis,'unavailable')::text AS api_basis,
 (coalesce(e.request_id LIKE 'recover:' || e.task_id || ':%', false)
  OR EXISTS (SELECT 1 FROM task_delivery_verification v
    WHERE v.execution_id=e.id AND v.task_id=e.task_id AND v.project_id=e.project_id AND v.attempt>1)
 )::bool AS recovery
FROM execution e
LEFT JOIN execution_totals x ON x.execution_id=e.id AND x.project_id=e.project_id
WHERE e.project_id=sqlc.arg(project_id) AND e.task_id=ANY(sqlc.arg(task_ids)::text[])
 AND e.kind='agent_run' AND e.tombstoned_at IS NULL
 AND e.started_at<sqlc.arg(win_to)::pg_catalog.timestamptz
ORDER BY e.task_id,e.started_at,e.id;

-- name: SpendConfigurationRecovery :many
SELECT a.target, a.at
FROM audit_log a
WHERE a.project_id=sqlc.arg(project_id) AND a.target=ANY(sqlc.arg(targets)::text[])
 AND (a.field='retry_of' OR (a.field='recovery' AND a.value='"retry"'::jsonb)
  OR a.field='delivery-recovery-admission')
 AND a.at<sqlc.arg(win_to)::pg_catalog.timestamptz;
