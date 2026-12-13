-- name: BalanceQueuedIDs :many
-- The same queue as dispatch, narrowed to the requested project under the caller's RLS scope.
SELECT id FROM execution
WHERE host_id IS NULL AND state = 'preparing' AND kind = 'agent_run'
 AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id))
ORDER BY seq;

-- name: BalanceSettingChanges :many
-- Retain per-field provenance for the balance settings on the visible rows.
SELECT DISTINCT ON (target, field) target, field, value, coalesce(on_behalf_of, actor)::text AS set_by, at,
 coalesce(payload->>'reason', '')::text AS reason, payload
FROM audit_log
WHERE target = ANY(@targets::text[]) AND field IN ('intake', 'maxConcurrent', 'only', 'take')
ORDER BY target, field, seq DESC;

-- name: BalanceRecentPicks :many
-- Walk the time index newest first. The lateral lookup applies execution visibility
-- before the 50-row limit, without joining and sorting the full decision history.
SELECT d.execution_id, d.at, d.winner, d.candidates, e.dispatch
FROM route_decision d
JOIN LATERAL (
 SELECT (e.data->'dispatch')::jsonb AS dispatch
 FROM execution e WHERE e.id = d.execution_id
  AND d.winner->>'host' = ANY(@host_ids::text[])
  AND (d.winner #>> '{subscription,id}' IS NULL OR d.winner #>> '{subscription,id}' = ANY(@subscription_ids::text[]))
 LIMIT 1
) e ON true
WHERE d.winner IS NOT NULL
 AND (sqlc.narg(project_id)::text IS NULL OR d.project_id = sqlc.narg(project_id))
ORDER BY d.at DESC, d.id DESC LIMIT 50;

-- name: BalanceActiveWork :many
-- Preparing agent runs already assigned to a host reserve a slot. Preparing
-- host jobs are visible as queued work but do not occupy a slot (B7).
SELECT e.id, e.project_id, e.task_id, t.code AS task_code, e.host_id, e.account_id, e.started_at,
 (e.state = 'running' OR (e.kind = 'agent_run' AND e.host_id IS NOT NULL))::boolean AS occupies_slot
FROM execution e
LEFT JOIN task t ON t.id = e.task_id AND t.project_id = e.project_id
WHERE e.state IN ('preparing', 'running') AND e.kind IN ('agent_run', 'host_job')
 AND e.tombstoned_at IS NULL
 AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id))
ORDER BY e.seq;

-- name: BalanceSummaryWork :many
-- The summary's own read of active work. A Lab trial (experiment) is qualification; task work is work with a task
-- through its own row, its pipeline ancestry or its session (counted once at the agent run or host job).
-- Other conversations are neither. A preparing agent run assigned to a host and not waiting on a hand-out
-- reserves a slot; a preparing host job (a script awaiting executor start) is queued even with a host assigned.
SELECT e.id, e.kind::text AS kind,
 (e.state = 'running' OR (e.kind = 'agent_run' AND e.host_id IS NOT NULL AND e.wait_reason IS NULL))::boolean AS occupies_slot,
 (e.experiment_id IS NOT NULL)::boolean AS qualification,
 (coalesce(e.task_id, p.task_id, g.task_id, s.task_id) IS NOT NULL)::boolean AS task_linked,
 (e.state = 'preparing' AND e.kind = 'agent_run' AND e.host_id IS NULL)::boolean AS unplaced,
 coalesce(e.data->>'waitDetail', e.wait_reason, '')::text AS wait_detail,
 coalesce(e.wait_reason, '')::text AS wait_reason
FROM execution e
LEFT JOIN execution p ON p.id = e.parent_execution_id
LEFT JOIN execution g ON g.id = p.parent_execution_id
LEFT JOIN session s ON s.id = e.session_id
WHERE e.state IN ('preparing', 'running') AND e.kind IN ('agent_run', 'host_job')
 AND e.tombstoned_at IS NULL
 AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id))
ORDER BY e.seq;

-- name: BalanceSummaryScriptWaits :many
-- Script steps waiting for an eligible host: a Preparing pipeline step with a placement reason and no host job
-- yet. The step row carries the run's task and experiment.
SELECT e.id, (e.experiment_id IS NOT NULL)::boolean AS qualification, (e.task_id IS NOT NULL)::boolean AS task_linked,
 (e.data->>'placementWait')::text AS reason
FROM execution e
WHERE e.kind = 'pipeline_step' AND e.state = 'preparing' AND e.tombstoned_at IS NULL
 AND coalesce(e.data->>'placementWait', '') <> ''
 AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id))
ORDER BY e.seq;

-- name: BalanceAuditChange :one
SELECT id, target, field, previous, value, holder, project_id, payload, seq
FROM audit_log WHERE id = @id::text;

-- name: BalanceLatestChange :one
SELECT id, value, payload FROM audit_log WHERE target = @target::text AND field = @field::text ORDER BY seq DESC LIMIT 1;

-- name: BalanceAccountPreferenceSet :exec
UPDATE managed_account
SET payload = CASE WHEN sqlc.narg(preference)::jsonb IS NULL THEN payload - 'preference'
 ELSE jsonb_set(payload, '{preference}', sqlc.narg(preference)::jsonb) END, updated_at = now()
WHERE id = @id::text AND tombstoned_at IS NULL;

-- name: BalancePreviousChangePayload :one
SELECT value, payload FROM audit_log
WHERE target = @target::text AND field = @field::text AND seq < @seq::bigint
ORDER BY seq DESC LIMIT 1;

-- name: BalanceExpiredChanges :many
SELECT a.id FROM audit_log a
WHERE (
 (a.field IN ('intake', 'maxConcurrent', 'only', 'take') AND a.payload ? 'until' AND (a.payload->>'until')::bigint <= @now_ms::bigint)
 OR ((a.field = 'preference' OR a.field LIKE 'harnessPreferences.%' OR a.field LIKE 'modelPreferences.%')
     AND a.value ? 'until' AND (a.value->>'until')::bigint <= @now_ms::bigint)
)
 AND NOT EXISTS (
  SELECT 1 FROM audit_log n WHERE n.target = a.target AND n.field = a.field AND n.seq > a.seq
 )
ORDER BY a.seq;

-- name: BalanceAccountIntakeSet :exec
UPDATE managed_account SET intake = @intake::text, updated_at = now()
WHERE id = @id::text AND tombstoned_at IS NULL;

-- name: BalanceTaskCodes :many
SELECT id, project_id, code FROM task WHERE id = ANY(@ids::text[]);

-- name: BalanceAccountTakeSet :exec
UPDATE managed_account SET payload = jsonb_set(payload, '{take}', @take::jsonb), updated_at = now()
WHERE id = @id::text AND tombstoned_at IS NULL;

-- name: BalanceNewStarts :many
-- The first started agent execution of a root conversation contributes once.
SELECT d.winner FROM route_decision d
JOIN execution e ON e.id = d.execution_id
JOIN session s ON s.id = e.session_id
WHERE d.winner IS NOT NULL
  AND d.winner->>'harness' IN ('codex', 'antigravity', 'claude')
  AND s.parent_execution_id IS NULL AND s.source_session_id IS NULL
  AND s.tombstoned_at IS NULL
  AND e.kind = 'agent_run' AND e.started_at IS NOT NULL AND e.parent_execution_id IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR d.project_id = sqlc.narg(project_id))
  AND NOT EXISTS (
    SELECT 1 FROM execution prior WHERE prior.session_id = e.session_id AND prior.kind = 'agent_run'
      AND prior.seq < e.seq AND prior.started_at IS NOT NULL
  )
  AND NOT EXISTS (
    SELECT 1 FROM route_decision prior WHERE prior.execution_id = e.id
      AND prior.winner IS NOT NULL AND (prior.at, prior.id) < (d.at, d.id)
  )
ORDER BY e.started_at DESC, d.id DESC LIMIT 10;
