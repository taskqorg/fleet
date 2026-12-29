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
SELECT * FROM route_health WHERE host_id = @host_id::text AND agent_kind = @agent_kind::text AND account_id = @account_id::text AND project_id = @project_id::text
FOR UPDATE;

-- name: RouteHealthOpen :many
-- The routes the test pass works on: not healthy, or still named by a Problem. Locked in primary key order.
SELECT * FROM route_health WHERE state <> 'healthy' OR problem_cause <> ''
ORDER BY host_id, agent_kind, account_id, project_id
FOR UPDATE;

-- name: RouteHealthPut :exec
UPDATE route_health SET state = @state::text, last_cause = @last_cause::text, failures = @failures::int,
 last_success_at = sqlc.narg(last_success_at)::timestamptz, since = @since::timestamptz, next_check_at = sqlc.narg(next_check_at)::timestamptz,
 detail = @detail::text, fault = @fault::text, proven_by = @proven_by::text, tested_at = sqlc.narg(tested_at)::timestamptz,
 passed_at = sqlc.narg(passed_at)::timestamptz, held_until = sqlc.narg(held_until)::timestamptz, test_execution_id = @test_execution_id::text,
 test_failures = @test_failures::int, unknown_tests = @unknown_tests::int, problem_cause = @problem_cause::text
WHERE host_id = @host_id::text AND agent_kind = @agent_kind::text AND account_id = @account_id::text AND project_id = @project_id::text;

-- name: RouteHealthDelete :exec
DELETE FROM route_health WHERE host_id = @host_id::text AND agent_kind = @agent_kind::text AND account_id = @account_id::text AND project_id = @project_id::text;

-- name: RouteHealthList :many
SELECT * FROM route_health ORDER BY host_id, agent_kind, account_id, project_id;

-- name: RouteTestResult :one
-- The route test's host job and the readiness report it sent.
SELECT e.state, coalesce(e.data->>'createdAt', '0')::bigint AS created_ms,
 (SELECT ev.payload->'data' FROM event ev WHERE NOT ev.delta AND ev.execution_id = e.id AND ev.type = 'readiness'
   ORDER BY ev.event_seq DESC, ev.seq DESC LIMIT 1)::jsonb AS data
FROM execution e WHERE e.id = @execution_id::text;

-- name: RouteBotStranded :one
-- A queued run of the bot that no host takes while a route it could use is down.
SELECT EXISTS (SELECT 1 FROM execution WHERE kind = 'agent_run' AND state = 'preparing' AND host_id IS NULL
 AND data->'botContext'->>'botId' = @bot_id::text AND data->'dispatchPlacementWait'->>'code' = 'route_down')::bool;

-- name: RouteProblem :one
-- The open Problem of a route, read without a lock (route_health_list is a read).
SELECT seq, held_at, owner_bot_id FROM problem WHERE cause = @cause::text AND state = 'open' AND tombstoned_at IS NULL LIMIT 1;

-- name: RouteProblemTriggersDue :exec
-- The bot's problem trigger is due now: a new route Problem wakes it at once, not at its next interval.
UPDATE trigger SET next_at = now() WHERE bot_id = @bot_id::text AND enabled AND when_kind = 'every' AND 'problem' = ANY(if_changed);

-- name: RouteWatchEnd :execrows
-- A watch on a route Problem ends before its term when the route fails for another reason, or when a test after the start of
-- the watch failed and nothing open is linked. A new watch then needs an open fix task, so the same failure wakes nobody again.
UPDATE problem SET phase = 'working', phase_at = now(), quiet_wakes = 0, wake_reason = 'watch-expired', watch_noisy_at = now()
WHERE cause = @cause::text AND state = 'open' AND phase = 'watching'
 AND (NOT data->>'routeCause' = ANY(@causes::text[]) OR phase_at < sqlc.narg(tested_at)::timestamptz AND problem_waits_for(problem) IS NULL);
