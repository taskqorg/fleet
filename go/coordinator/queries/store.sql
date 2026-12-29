-- The transaction plumbing of store.go: advisory locks, the transaction's settings, and its small shared writes.

-- name: AdvisoryXactLock :exec
SELECT pg_advisory_xact_lock(hashtextextended(@lock::text, 0));

-- name: TryAdvisoryXactLock :one
SELECT pg_try_advisory_xact_lock(hashtextextended(@lock::text, 0));

-- name: TxSetLockTimeout :exec
SELECT set_config('lock_timeout', @timeout::text, true);

-- name: TxResetLockTimeout :exec
SET LOCAL lock_timeout = DEFAULT;

-- name: TxPlanMode :one
SELECT current_setting('plan_cache_mode')::text;

-- name: TxSetPlanMode :exec
-- force_generic_plan: a prepared statement keeps one plan, made once per connection.
SELECT set_config('plan_cache_mode', @mode::text, true);

-- name: TxSetActor :exec
SELECT set_config('fleet.actor', @actor::text, true);

-- name: TxSetScope :exec
SELECT set_config('fleet.project_ids', @project_ids::text, true), set_config('fleet.person', @person::text, true);

-- name: TxSetScopeFirstRead :exec
-- A read transaction's first statement: its scope, and its copy of pg_stat_activity taken with its snapshot, so the
-- stream horizon (stream.go, since) lists a running xid of another database that was in the snapshot.
SELECT set_config('fleet.project_ids', @project_ids::text, true), set_config('fleet.person', @person::text, true),
  (SELECT count(*) FROM pg_catalog.pg_stat_activity);

-- name: TxScope :one
SELECT coalesce(current_setting('fleet.project_ids', true), '')::text AS project_ids,
  coalesce(current_setting('fleet.person', true), '')::text AS person;

-- name: TxVisibility :one
SELECT coalesce(current_setting('fleet.project_ids', true), '')::text AS project_ids,
  coalesce(current_setting('fleet.person', true), '')::text AS person,
  coalesce(current_setting('fleet.deleted', true), '')::text AS deleted;

-- name: TxShowDeleted :exec
SELECT set_config('fleet.deleted', @shown::text, true);

-- name: QuestionAsk :exec
INSERT INTO question(id, kind, project_id, text, options, asked_by, data)
VALUES (@id, @kind::question_kind, sqlc.narg(project_id), @text, sqlc.narg(options), @asked_by, @data);

-- name: ConnTokensWrite :exec
-- A model tool call's token split and model (gateway usageFields), measured as an agent run's are: the price lookup
-- matches them by model and token kind. Runs after ConnectionCostWrite, which creates the row.
UPDATE execution_totals SET
  tokens_input = @input::bigint, tokens_input_basis = 'measured',
  tokens_output = @output::bigint, tokens_output_basis = 'measured',
  tokens_cache_read = sqlc.narg(cache_read)::bigint, tokens_cache_read_basis = CASE WHEN sqlc.narg(cache_read)::bigint IS NULL THEN 'unavailable' ELSE 'measured' END,
  tokens_cache_write = sqlc.narg(cache_write)::bigint, tokens_cache_write_basis = CASE WHEN sqlc.narg(cache_write)::bigint IS NULL THEN 'unavailable' ELSE 'measured' END,
  tokens_reasoning = sqlc.narg(reasoning)::bigint, tokens_reasoning_basis = CASE WHEN sqlc.narg(reasoning)::bigint IS NULL THEN 'unavailable' ELSE 'measured' END,
  tokens_long = sqlc.narg(kinds)::jsonb, model = @model::text, computed_at = now()
WHERE execution_id = @id::text;

-- name: ConnectionCostWrite :exec
-- The connection_cost total and measured duration of one tool_run.
INSERT INTO execution_totals(execution_id, project_id, directed_by, billing_basis, connection_cost, connection_cost_basis,
  wall_ms, wall_ms_basis, active_ms, active_ms_basis, computed_at)
SELECT e.id, e.project_id, e.directed_by, fleet_billing_basis(e.account_id, e.data->>'connection'), sqlc.narg(cost)::jsonb, @basis::text,
  CASE WHEN e.started_at IS NOT NULL AND e.ended_at IS NOT NULL THEN greatest(0, (extract(epoch FROM e.ended_at - e.started_at) * 1000)::bigint) END,
  CASE WHEN e.started_at IS NOT NULL AND e.ended_at IS NOT NULL THEN 'measured' ELSE 'unavailable' END,
  CASE WHEN e.started_at IS NOT NULL AND e.ended_at IS NOT NULL THEN greatest(0, (extract(epoch FROM e.ended_at - e.started_at) * 1000)::bigint) END,
  CASE WHEN e.started_at IS NOT NULL AND e.ended_at IS NOT NULL THEN 'measured' ELSE 'unavailable' END,
  now()
FROM execution e WHERE e.id = @id
ON CONFLICT (execution_id) DO UPDATE SET
  project_id = excluded.project_id,
  directed_by = coalesce(excluded.directed_by, execution_totals.directed_by),
  billing_basis = CASE WHEN execution_totals.billing_basis = 'unavailable' THEN excluded.billing_basis ELSE execution_totals.billing_basis END,
  connection_cost = excluded.connection_cost,
  connection_cost_basis = excluded.connection_cost_basis,
  wall_ms = coalesce(excluded.wall_ms, execution_totals.wall_ms),
  wall_ms_basis = CASE WHEN coalesce(excluded.wall_ms, execution_totals.wall_ms) IS NOT NULL THEN 'measured' ELSE execution_totals.wall_ms_basis END,
  active_ms = coalesce(excluded.active_ms, execution_totals.active_ms),
  active_ms_basis = CASE WHEN coalesce(excluded.active_ms, execution_totals.active_ms) IS NOT NULL THEN 'measured' ELSE execution_totals.active_ms_basis END,
  computed_at = now();

-- name: ExecutionLockBlockers :many
-- PostgreSQL reports both hard and soft blockers. Match them against one lock
-- snapshot and confirm the edge again after that snapshot for queue ordering.
WITH blockers AS MATERIALIZED (
  SELECT pg_catalog.pg_blocking_pids(@waiter_pid::int) AS pids
  WHERE EXISTS (
    SELECT 1 FROM pg_catalog.pg_stat_activity a
    WHERE a.pid = @waiter_pid::int
      AND a.client_addr IS NOT DISTINCT FROM nullif(@waiter_client_addr::text, '')::inet
      AND a.client_port = @waiter_client_port::int
  )
), locks AS MATERIALIZED (
  SELECT l.pid, l.database, l.classid, l.objid, l.objsubid, l.locktype, l.mode, l.granted
  FROM blockers CROSS JOIN LATERAL (
    SELECT * FROM pg_catalog.pg_locks
    WHERE cardinality(blockers.pids) > 0
    OFFSET 0
  ) l
), edges AS MATERIALIZED (
  SELECT coalesce(b.pid, 0)::int AS blocker_pid,
    CASE
      WHEN NOT bool_or(b.granted) THEN 'queued'
      WHEN EXISTS (SELECT 1 FROM locks chained WHERE chained.pid = b.pid AND NOT chained.granted) THEN 'held_chained'
      ELSE 'held'
    END::text AS kind
  FROM blockers, locks w
  JOIN locks b ON b.locktype = w.locktype AND b.database = w.database
    AND b.classid = w.classid AND b.objid = w.objid AND b.objsubid = w.objsubid
  WHERE w.pid = @waiter_pid::int AND NOT w.granted AND w.locktype = 'advisory'
    AND w.objsubid = 1 AND w.mode = 'ExclusiveLock'
    AND w.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
    AND coalesce(b.pid, 0) <> w.pid AND coalesce(b.pid, 0) = ANY(blockers.pids)
  GROUP BY b.pid
), confirmed AS MATERIALIZED (
  SELECT pg_catalog.pg_blocking_pids(@waiter_pid::int) AS pids
  WHERE EXISTS (SELECT 1 FROM edges)
)
SELECT edges.blocker_pid, edges.kind, coalesce(host(a.client_addr), '')::text AS blocker_client_addr,
  coalesce(a.client_port, 0)::int AS blocker_client_port
FROM edges JOIN confirmed ON edges.blocker_pid = ANY(confirmed.pids)
LEFT JOIN pg_catalog.pg_stat_activity a ON a.pid = edges.blocker_pid;

-- name: ExecutionLockReadOnly :exec
SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY;
