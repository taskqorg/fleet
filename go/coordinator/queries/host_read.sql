-- host_read (host_read.go, docs/designs/fleet-agent-changes.md#64-host_read): counts from the coordinator's own host.

-- name: HostReadActivity :many
-- One sample of the calling role's other client sessions in this database, and per query prefix the active queries and
-- the age of the oldest. A role reads the query text of its own sessions without pg_read_all_stats; hidden_sessions
-- counts the rows whose text it could not read, so a caller never takes them for no match. No query text is returned.
WITH own AS MATERIALIZED (
  SELECT a.state, a.query, a.query_start
    FROM pg_catalog.pg_stat_activity a
   WHERE a.usename = current_user AND a.datname = current_database()
     AND a.backend_type = 'client backend' AND a.pid <> pg_catalog.pg_backend_pid()
), totals AS (
  SELECT count(*)::bigint AS sessions,
         (count(*) FILTER (WHERE own.state = 'active'))::bigint AS active_sessions,
         (count(*) FILTER (WHERE own.query IS NULL OR own.query = '<insufficient privilege>' OR own.state = 'disabled'))::bigint AS hidden_sessions
    FROM own
)
SELECT m.prefix::text AS prefix, totals.sessions, totals.active_sessions, totals.hidden_sessions,
       (extract(epoch FROM clock_timestamp()) * 1000)::bigint AS sampled_at_ms,
       count(own.query)::bigint AS active,
       coalesce(max(extract(epoch FROM clock_timestamp() - own.query_start)), 0)::float8 AS oldest_age_seconds
  FROM unnest(sqlc.arg(prefixes)::text[]) AS m(prefix)
 CROSS JOIN totals
  LEFT JOIN own ON own.state = 'active' AND starts_with(own.query, m.prefix)
 GROUP BY m.prefix, totals.sessions, totals.active_sessions, totals.hidden_sessions;
