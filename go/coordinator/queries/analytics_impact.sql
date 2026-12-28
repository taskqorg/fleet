-- Failure impact (analytics_impact.go, docs/designs/fleet-analytics.md#failure-impact). Every read runs under the
-- caller's row-level security and reads at most 20001 rows, one more than the reply holds, to tell a cut.

-- name: ImpactCalls :many
-- The failed tool calls of the window with the run that made each, when one is recorded.
SELECT e.id, e.system_actor, e.task_id, e.parent_execution_id, e.session_id, e.started_at,
  coalesce(e.data->>'connection', '')::text AS connection, coalesce(e.data->>'tool', '')::text AS tool,
  coalesce(e.data->>'errorCode', '')::text AS error_code, coalesce(e.data->>'outcome', '')::text AS outcome,
  coalesce(e.data->'gatewayDecision', e.data->'hubDecision')::jsonb AS decision,
  p.task_id AS run_task_id, p.review_task_id AS run_review_task_id, coalesce(p.state::text, '')::text AS run_state
FROM execution e LEFT JOIN execution p ON p.id = e.parent_execution_id
WHERE e.kind = 'tool_run' AND e.state = 'failed'
  AND e.started_at >= @since::timestamptz AND e.started_at < @until::timestamptz
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
ORDER BY e.started_at, e.id
LIMIT 20001;

-- name: ImpactCallTotals :many
-- Every recorded call of work in the window, the denominator of a call's share.
SELECT coalesce(e.data->>'connection', '')::text AS connection, coalesce(e.data->>'tool', '')::text AS tool,
  coalesce(e.task_id, p.task_id, p.review_task_id, '')::text AS task_id, count(*)::bigint AS calls
FROM execution e LEFT JOIN execution p ON p.id = e.parent_execution_id
WHERE e.kind = 'tool_run' AND e.system_actor IS NULL
  AND e.started_at >= @since::timestamptz AND e.started_at < @until::timestamptz
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
GROUP BY 1, 2, 3;

-- name: ImpactGaps :many
SELECT g.id, g.execution_id, g.source, g.at, g.class, g.tool,
  x.task_id, x.review_task_id, x.session_id, coalesce(x.state::text, '')::text AS run_state, x.started_at, x.ended_at
FROM agent_gap g LEFT JOIN execution x ON x.id = g.execution_id
WHERE g.at >= @since::timestamptz AND g.at < @until::timestamptz
  AND (sqlc.narg(project_id)::text IS NULL OR g.project_id = sqlc.narg(project_id)::text)
ORDER BY g.at, g.id
LIMIT 20001;

-- name: ImpactNoHost :many
-- The runs a placement decision of the window chose no host for; first_at is the run's first such decision ever.
WITH w AS (
  SELECT d.execution_id, count(*)::bigint AS decisions, min(d.at) AS at
  FROM route_decision d
  WHERE d.winner IS NULL AND d.at >= @since::timestamptz AND d.at < @until::timestamptz
    AND (sqlc.narg(project_id)::text IS NULL OR d.project_id = sqlc.narg(project_id)::text)
  GROUP BY d.execution_id
  ORDER BY d.execution_id
  LIMIT 20001
)
SELECT w.execution_id, w.decisions, w.at::timestamptz AS at,
  (SELECT f.at FROM route_decision f WHERE f.execution_id = w.execution_id AND f.winner IS NULL ORDER BY f.at LIMIT 1)::timestamptz AS first_at,
  x.task_id, x.review_task_id, x.session_id, coalesce(x.state::text, '')::text AS run_state, x.started_at, x.ended_at
FROM w LEFT JOIN execution x ON x.id = w.execution_id
ORDER BY w.at, w.execution_id;

-- name: ImpactLaunchTotals :many
-- The runs with any placement decision in the window, the denominator of a launch's share.
SELECT coalesce(x.task_id, x.review_task_id, '')::text AS task_id, count(*)::bigint AS launches
FROM (
  SELECT DISTINCT d.execution_id FROM route_decision d
  WHERE d.at >= @since::timestamptz AND d.at < @until::timestamptz
    AND (sqlc.narg(project_id)::text IS NULL OR d.project_id = sqlc.narg(project_id)::text)
) l LEFT JOIN execution x ON x.id = l.execution_id
GROUP BY 1;

-- name: ImpactNewest :one
-- The newest record of each source in the caller's scope, for freshness; the epoch when the source holds none.
SELECT
  coalesce((SELECT e.started_at FROM execution e WHERE e.kind = 'tool_run' AND e.started_at IS NOT NULL
     AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
   ORDER BY e.started_at DESC LIMIT 1), 'epoch')::timestamptz AS tool_run,
  coalesce((SELECT g.at FROM agent_gap g WHERE sqlc.narg(project_id)::text IS NULL OR g.project_id = sqlc.narg(project_id)::text
   ORDER BY g.at DESC LIMIT 1), 'epoch')::timestamptz AS agent_gap,
  coalesce((SELECT d.at FROM route_decision d WHERE sqlc.narg(project_id)::text IS NULL OR d.project_id = sqlc.narg(project_id)::text
   ORDER BY d.id DESC LIMIT 1), 'epoch')::timestamptz AS route_decision;

-- name: ImpactTasks :many
SELECT id, code, state::text AS state FROM task WHERE id = ANY(@ids::text[]);

-- name: ImpactTask :one
SELECT id FROM task WHERE id = @ref::text OR code = @ref::text;
