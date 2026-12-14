-- Route health (routehealth.go): the derived state of each route.

-- name: RouteHealthSeen :execrows
-- Claims the execution: zero rows when it was already folded in.
INSERT INTO route_health_seen(execution_id, project_id) VALUES (@execution_id::text, @project_id::text) ON CONFLICT DO NOTHING;

-- name: RouteHealthEnsure :exec
-- The route's row exists (healthy) before it is locked, so two first observations queue on one row.
INSERT INTO route_health(host_id, agent_kind, account_id, project_id, state)
VALUES (@host_id::text, @agent_kind::text, @account_id::text, @project_id::text, 'healthy') ON CONFLICT DO NOTHING;

-- name: RouteHealthLock :one
-- The route's row, locked; no row reads as healthy.
SELECT host_id, agent_kind, account_id, project_id, state, step, last_cause, failures, last_success_at, since, next_check_at, diagnosis, last_execution_id
FROM route_health WHERE host_id = @host_id::text AND agent_kind = @agent_kind::text AND account_id = @account_id::text AND project_id = @project_id::text
FOR UPDATE;

-- name: RouteHealthPut :exec
INSERT INTO route_health(host_id, agent_kind, account_id, project_id, state, step, last_cause, failures, last_success_at, since, next_check_at, last_execution_id)
VALUES (@host_id::text, @agent_kind::text, @account_id::text, @project_id::text, @state::text, @step::int, @last_cause::text, @failures::int,
 sqlc.narg(last_success_at)::timestamptz, @since::timestamptz, sqlc.narg(next_check_at)::timestamptz, @last_execution_id::text)
ON CONFLICT (host_id, agent_kind, account_id, project_id) DO UPDATE SET state = EXCLUDED.state, step = EXCLUDED.step,
 last_cause = EXCLUDED.last_cause, failures = EXCLUDED.failures, last_success_at = EXCLUDED.last_success_at, since = EXCLUDED.since,
 next_check_at = EXCLUDED.next_check_at, last_execution_id = EXCLUDED.last_execution_id;

-- name: RouteHealthList :many
SELECT host_id, agent_kind, account_id, project_id, state, step, last_cause, failures, last_success_at, since, next_check_at, diagnosis
FROM route_health ORDER BY host_id, agent_kind, account_id, project_id;
