-- Subscriptions and replay (signals.go). The horizon subquery is stream.sql's: a position never passes a transaction
-- that may still commit.

-- name: SignalEvents :many
-- Work transitions after (xid, seq) in (xid, seq) order, in the caller's row-level scope.
SELECT seq, xid::text AS xid_text, kind, id, task_id, session_id, project_id, at, coalesce(work_state, '')::text AS work_state,
 coalesce(work_observation::text, '')::text AS work_observation, work_snapshot FROM change
 WHERE kind IN ('task','execution','problem') AND work_state IS NOT NULL
 AND xid < (SELECT coalesce(min(x), pg_snapshot_xmax(pg_current_snapshot())) FROM pg_snapshot_xip(pg_current_snapshot()) x
 WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a WHERE a.backend_xid = xid(x) AND a.datid IS DISTINCT FROM (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())))
 AND (xid, seq) > (CAST(@xid::text AS xid8), @seq::bigint)
 ORDER BY xid, seq LIMIT @lim::int;

-- name: SignalHead :one
SELECT seq, xid::text AS xid_text FROM change
 WHERE xid < (SELECT coalesce(min(x), pg_snapshot_xmax(pg_current_snapshot())) FROM pg_snapshot_xip(pg_current_snapshot()) x
 WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a WHERE a.backend_xid = xid(x) AND a.datid IS DISTINCT FROM (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())))
 ORDER BY xid DESC, seq DESC LIMIT 1;

-- name: SignalPosition :one
SELECT xid, seq, seen_at FROM signal_position WHERE person = @person AND subscription = @subscription;

-- name: SignalPositionSave :execrows
-- Forward only; the same place with a later observation time refreshes it.
INSERT INTO signal_position (person, subscription, xid, seq, seen_at) VALUES (@person, @subscription, @xid, @seq, @seen_at)
ON CONFLICT (person, subscription) DO UPDATE SET xid = excluded.xid, seq = excluded.seq, seen_at = excluded.seen_at
WHERE (CAST(signal_position.xid AS xid8), signal_position.seq) < (CAST(excluded.xid AS xid8), excluded.seq)
 OR (signal_position.xid = excluded.xid AND signal_position.seq = excluded.seq AND signal_position.seen_at < excluded.seen_at);

-- name: SignalSnapshotTasks :many
SELECT id, project_id, state::text AS state, pause_reason, wait_reason, coalesce(directed_by, created_by, '')::text AS owner, state_at
FROM task WHERE tombstoned_at IS NULL AND (state IN ('waiting','failed') OR pause_reason = 'held')
 AND (cardinality(@project_ids::text[]) = 0 OR project_id = ANY(@project_ids::text[]))
ORDER BY state_at DESC LIMIT 500;

-- name: SignalSnapshotRuns :many
-- Unconfirmed and waiting runs, and runs that failed since the lost position.
SELECT id, project_id, task_id, session_id, state::text AS state, observation::text AS observation, problem, wait_reason,
 coalesce(directed_by, '')::text AS owner, updated_at
FROM execution WHERE tombstoned_at IS NULL AND kind <> 'tool_run'
 AND (observation = 'unconfirmed' AND state NOT IN ('succeeded','failed','cancelled')
   OR state = 'preparing' AND wait_reason IS NOT NULL OR state = 'failed' AND updated_at >= @since)
 AND (cardinality(@project_ids::text[]) = 0 OR project_id = ANY(@project_ids::text[]))
ORDER BY updated_at DESC LIMIT 500;

-- name: SignalSnapshotProblems :many
SELECT id, project_id, cause, rule, source, reopened, state, phase_at,
 coalesce(CASE WHEN target_kind = 'task' THEN target_id ELSE data->>'taskId' END, '')::text AS task_id,
 coalesce(given_to, held_by, 'bot:' || owner_bot_id, '')::text AS owner
FROM problem WHERE state = 'open' AND tombstoned_at IS NULL
 AND (cardinality(@project_ids::text[]) = 0 OR project_id = ANY(@project_ids::text[]))
ORDER BY phase_at DESC LIMIT 500;
