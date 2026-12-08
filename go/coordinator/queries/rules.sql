-- Rules pass, Postgres half (rules.go, docs/designs/fleet-telemetry.md §6): the state its rules read.

-- name: RulesStoresDown :many
-- Observed stores that are full or unreachable (store-fill, absence-store).
SELECT id,host_id,state,capacity_bytes,free_space_warning_bytes FROM store WHERE observed_at IS NOT NULL AND state IN ('full','unreachable');

-- name: RulesStuckExecutions :many
-- Confirmed running executions started over stuck_secs ago, with idle time since their last event or fresh dispatch handoff.
-- A selected step and its run already have an actionable dispatch finding while the reserved child is waiting for placement.
SELECT e.id,e.project_id,e.host_id,extract(epoch FROM now()-greatest(
 coalesce((SELECT max(d.updated_at) FROM event d WHERE NOT d.delta
  AND d.execution_id=e.id AND d.type <> 'resource.observation'), e.started_at),
 CASE WHEN e.kind IN ('pipeline_run','pipeline_step') THEN (
  SELECT to_timestamp(max(p.dispatch_handed_off_at_ms) / 1000.0) FROM pipeline_step p
  WHERE p.run_id=CASE WHEN e.kind='pipeline_run' THEN e.id ELSE e.parent_execution_id END
   AND p.ref_mode='fresh' AND (e.kind='pipeline_run' OR p.ref_execution_id=e.id)
 ) END))::float8 AS idle
FROM execution e WHERE e.state='running' AND e.observation='confirmed' AND NOT coalesce((e.data->>'stopRequested')::boolean,false)
 AND e.started_at < now() - make_interval(secs => sqlc.arg(stuck_secs)::float8)
 AND (e.kind NOT IN ('pipeline_run','pipeline_step') OR NOT EXISTS (
  SELECT 1 FROM pipeline_step p
  JOIN execution step ON step.id=p.ref_execution_id AND step.state='running'
  JOIN execution native ON native.id=p.native_execution_id AND native.parent_execution_id=step.id
  WHERE p.run_id=CASE WHEN e.kind='pipeline_run' THEN e.id ELSE e.parent_execution_id END
   AND (e.kind='pipeline_run' OR step.id=e.id)
   AND p.ref_mode='fresh' AND p.dispatch_phase='reserved' AND native.kind='agent_run'
   AND native.state='preparing' AND native.host_id IS NULL AND native.wait_reason IS NOT NULL AND coalesce(native.data->>'waitDetail','')<>''
 ));

-- name: RulesResourceFailing :many
-- Resource work whose attempts reached the failing level (work_kit.go): an execution's work, a project build, a metadata repair.
SELECT ('execution '||execution_id)::text AS item FROM (SELECT DISTINCT execution_id FROM resource_work WHERE last_error IS NOT NULL AND attempts>=sqlc.arg(attempts)::int) w
UNION ALL SELECT ('build of project '||project_id)::text FROM resource_build WHERE NOT ready AND attempts>=sqlc.arg(attempts)::int
UNION ALL SELECT ('metadata repair '||repair_id::text)::text FROM resource_metadata_repair WHERE attempts>=sqlc.arg(attempts)::int ORDER BY 1;

-- name: RulesActivityGroups :many
WITH grouped AS (
 SELECT kind, group_key, title, count(*) AS n
 FROM activity
 WHERE (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
   AND at > sqlc.arg(observed_at)::timestamptz - interval '3 hours' AND at <= sqlc.arg(observed_at)::timestamptz
 GROUP BY kind, group_key, title
)
SELECT kind, group_key, title, n, sum(n) OVER ()::bigint AS total,
       (n > 50 AND n * 4 > sum(n) OVER ())::bool AS flood
FROM grouped
ORDER BY n DESC, kind COLLATE "C", group_key COLLATE "C", title COLLATE "C"
LIMIT 3;

-- name: RulesCompletedTasks :many
SELECT id FROM task
WHERE state = 'completed' AND tombstoned_at IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
  AND coalesce(accepted_at, state_at) > sqlc.arg(observed_at)::timestamptz - interval '6 hours'
  AND coalesce(accepted_at, state_at) <= sqlc.arg(observed_at)::timestamptz;

-- name: RulesStaleYoutrack :one
SELECT count(*) FROM youtrack_binding b
JOIN trigger tr ON tr.id = b.id AND tr.bot_id = b.bot_id AND tr.enabled AND tr.preset_id = 'youtrack-project'
JOIN bot ON bot.id = b.bot_id AND NOT bot.paused AND bot.tombstoned_at IS NULL
JOIN definition p ON p.kind = 'project' AND p.id = b.project_id AND p.retired_at IS NULL AND p.deleted_at IS NULL
JOIN youtrack_task l ON l.binding_id = b.id AND l.tombstoned_at IS NULL
JOIN task t ON t.id = l.task_id AND t.project_id = b.project_id AND t.tombstoned_at IS NULL
WHERE NOT b.disconnected AND b.tombstoned_at IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR b.project_id = sqlc.narg(project_id)::text)
  AND (cardinality(b.issue_ids) = 0 OR l.issue_id = ANY(b.issue_ids))
  AND t.state IN ('completed', 'cancelled')
  AND (CASE WHEN t.state = 'completed' THEN coalesce(t.accepted_at, t.state_at) ELSE t.state_at END)
      < sqlc.arg(observed_at)::timestamptz - interval '24 hours'
  AND NOT coalesce(l.issue_resolved, EXISTS (
    SELECT 1 FROM youtrack_comment_work w
    WHERE w.binding_id = b.id AND w.issue_id = l.issue_id AND w.kind = 'accepted'
      AND w.confirmed_at IS NOT NULL AND w.tombstoned_at IS NULL
  ));


-- name: RulesHostOutboxes :many
SELECT o.id, coalesce(o.payload->>'outbox','')::text AS outbox
FROM host_observation o
LEFT JOIN host h ON h.host_id=o.id
WHERE h.state IS DISTINCT FROM 'removed';
