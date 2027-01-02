-- Live change feed (stream.go, stream_shared.go; docs/designs/fleet-operator-app.md, sections 3-4). The horizon subquery
-- (stream.go, since) is repeated in every query that reads up to it: the lowest xid of the statement's snapshot that
-- may still commit change rows in this database.

-- name: StreamActivityCopy :exec
-- Takes this transaction's copy of pg_stat_activity (held until the transaction ends) before the horizon statement's
-- snapshot, unless an earlier statement already took it, so a running xid of another database is still listed with its database (stream.go, since).
SELECT count(*) FROM pg_catalog.pg_stat_activity;

-- name: StreamChangeXid :one
SELECT xid::text FROM change WHERE seq=$1;

-- name: StreamChangesFirst :many
-- Visible changes from the start of the log, in (xid, seq) order.
SELECT seq, kind, id, task_id, session_id, host_id, op, project_id, actor, setting_target, execution_watch_signal, delivery_watch_stage, task_watch_state, spend_impact, xid::text AS xid_text, at FROM change
 WHERE xid < (SELECT coalesce(min(x), pg_snapshot_xmax(pg_current_snapshot())) FROM pg_snapshot_xip(pg_current_snapshot()) x
 WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a WHERE a.backend_xid = xid(x) AND a.datid IS DISTINCT FROM (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())))
 AND coalesce(setting_target, '') NOT LIKE 'heavy-command-group:%'
 ORDER BY xid, seq LIMIT @lim::int;

-- name: StreamChangesAfter :many
-- Visible changes after the change at (xid, seq), in (xid, seq) order.
SELECT seq, kind, id, task_id, session_id, host_id, op, project_id, actor, setting_target, execution_watch_signal, delivery_watch_stage, task_watch_state, spend_impact, xid::text AS xid_text, at FROM change
 WHERE xid < (SELECT coalesce(min(x), pg_snapshot_xmax(pg_current_snapshot())) FROM pg_snapshot_xip(pg_current_snapshot()) x
 WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a WHERE a.backend_xid = xid(x) AND a.datid IS DISTINCT FROM (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())))
 AND (xid, seq) > (CAST(@xid::text AS xid8), @seq::bigint)
 AND coalesce(setting_target, '') NOT LIKE 'heavy-command-group:%'
 ORDER BY xid, seq LIMIT @lim::int;

-- name: StreamChangesWatched :many
-- The rows of StreamChangesAfter up to (to_xid, to_seq) that a trigger condition of these kinds can match: the others
-- never wake, and reading them left a trigger hours behind the log. An execution row with an empty signal is not one.
SELECT seq, kind, id, task_id, session_id, host_id, op, project_id, actor, setting_target, execution_watch_signal, delivery_watch_stage, task_watch_state, spend_impact, xid::text AS xid_text, at FROM change
 WHERE (xid, seq) > (CAST(@xid::text AS xid8), @seq::bigint) AND (xid, seq) <= (CAST(@to_xid::text AS xid8), @to_seq::bigint)
 AND kind = ANY(@kinds::text[]) AND (kind <> 'execution' OR execution_watch_signal IS DISTINCT FROM '')
 AND coalesce(setting_target, '') NOT LIKE 'heavy-command-group:%'
 ORDER BY xid, seq LIMIT @lim::int;

-- name: StreamChangesHeld :one
-- Committed change rows still wait behind a running transaction of this database.
SELECT EXISTS(SELECT 1 FROM change WHERE xid >= (SELECT coalesce(min(x), pg_snapshot_xmax(pg_current_snapshot())) FROM pg_snapshot_xip(pg_current_snapshot()) x
 WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a WHERE a.backend_xid = xid(x) AND a.datid IS DISTINCT FROM (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())))) AS held;

-- name: StreamHead :one
-- The last visible change's seq; 0 when there is none.
SELECT coalesce((SELECT seq FROM change
 WHERE xid < (SELECT coalesce(min(x), pg_snapshot_xmax(pg_current_snapshot())) FROM pg_snapshot_xip(pg_current_snapshot()) x
 WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity a WHERE a.backend_xid = xid(x) AND a.datid IS DISTINCT FROM (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())))
 ORDER BY xid DESC, seq DESC LIMIT 1), 0)::bigint AS seq;

-- name: StreamOldestCursor :one
-- A pruned cursor sorts first so the shared pass still signals resync.
SELECT cursors.seq::bigint AS seq FROM unnest(@cursors::bigint[]) AS cursors(seq)
LEFT JOIN change c ON c.seq = cursors.seq
ORDER BY c.xid NULLS FIRST, cursors.seq LIMIT 1;

-- name: StreamRunKinds :many
-- The narrower kinds of these changes of runs (contracts/README.md): execution.bot and execution.state.
SELECT c.seq, ((SELECT s.bot_id FROM session s WHERE s.id = c.session_id) IS NOT NULL)::boolean AS bot,
 (c.work_state IS NOT NULL OR c.op = 'D' OR coalesce((SELECT e.state IN ('preparing', 'waiting') FROM execution e WHERE e.id = c.id), false))::boolean AS state
FROM change c WHERE c.seq = ANY(@seqs::bigint[]) AND c.kind = 'execution';

-- name: StreamVisibleSeqs :many
-- Which of these changes the viewer's scope (RLS) shows.
SELECT seq FROM change WHERE seq = ANY(@seqs::bigint[]);

-- name: StreamPruneChanges :exec
-- Expire the reconnect log: up to 10000 changes older than 24 hours.
DELETE FROM change WHERE seq IN (SELECT seq FROM change WHERE at < now()-interval '24 hours' ORDER BY at LIMIT 10000);
