-- name: LiveExecutionHoursDue :many
SELECT h.hour::timestamptz AS hour
FROM generate_series(fleet_live_execution_window_start(transaction_timestamp()),
  date_bin('1 hour',transaction_timestamp(),'epoch'::timestamptz) - interval '1 hour', interval '1 hour') h(hour)
LEFT JOIN live_execution_hour r USING (hour)
WHERE r.version IS DISTINCT FROM sqlc.arg(version)::integer OR r.prepared_at IS NULL
   OR EXISTS (SELECT 1 FROM live_execution_hour_dirty d WHERE d.hour = h.hour)
ORDER BY h.hour DESC
LIMIT sqlc.arg(batch_size)::integer;

-- name: LiveExecutionHourEnsure :exec
INSERT INTO live_execution_hour (hour,version)
VALUES (sqlc.arg(hour)::timestamptz,sqlc.arg(version)::integer)
ON CONFLICT (hour) DO NOTHING;

-- name: LiveExecutionHourLock :one
SELECT hour FROM live_execution_hour WHERE hour = sqlc.arg(hour)::timestamptz FOR UPDATE;

-- name: LiveExecutionHourRefresh :one
-- One statement observes source facts and consumes only the intents it saw.
WITH facts AS MATERIALIZED (
  SELECT project_id, metric, count(*) AS samples, encode(sha256(convert_to(
     jsonb_agg(jsonb_build_array(id,extract(epoch FROM at)) ORDER BY id COLLATE "C")::text,'UTF8')),'hex') AS revision
  FROM live_execution_clock_fact
  WHERE at >= sqlc.arg(hour)::timestamptz AND at < sqlc.arg(hour)::timestamptz + interval '1 hour'
    AND project_id IS NOT NULL
  GROUP BY project_id,metric
), saved AS (
  INSERT INTO live_execution_hour_scope (hour,project_id,metric,samples,revision)
  SELECT sqlc.arg(hour)::timestamptz,project_id,metric,samples,revision FROM facts
  ON CONFLICT (hour,project_id,metric) DO UPDATE SET samples=excluded.samples, revision=excluded.revision
), removed AS (
  DELETE FROM live_execution_hour_scope s WHERE s.hour = sqlc.arg(hour)::timestamptz
    AND NOT EXISTS (SELECT 1 FROM facts f WHERE f.project_id=s.project_id AND f.metric=s.metric)
), consumed AS (
  DELETE FROM live_execution_hour_dirty WHERE hour = sqlc.arg(hour)::timestamptz
  RETURNING recorded_at
), published AS (
  UPDATE live_execution_hour
  SET prepared_at = statement_timestamp(), version = sqlc.arg(version)::integer
  WHERE hour = sqlc.arg(hour)::timestamptz
  RETURNING prepared_at
)
SELECT coalesce(extract(epoch FROM (published.prepared_at - (SELECT min(recorded_at) FROM consumed))) * 1000,-1)::bigint AS dirty_lag_ms
FROM published;

-- name: LiveExecutionHoursPrune :exec
WITH expired AS (
  DELETE FROM live_execution_hour WHERE hour IN (
    SELECT hour FROM live_execution_hour WHERE hour < fleet_live_execution_window_start(transaction_timestamp()) ORDER BY hour LIMIT 24
  )
)
DELETE FROM live_execution_hour_dirty WHERE id IN (
  SELECT id FROM live_execution_hour_dirty WHERE hour < fleet_live_execution_window_start(transaction_timestamp()) ORDER BY hour LIMIT 1000
);

-- name: LiveExecutionClockSeries :many
WITH bounds AS (
  SELECT 'hour'::text AS kind, hour AS from_at, hour + interval '1 hour' AS to_at
  FROM generate_series(sqlc.arg(win_from)::timestamptz, sqlc.arg(win_to)::timestamptz - interval '1 hour', interval '1 hour') b(hour)
  UNION ALL
  SELECT 'current', date_bin('1 hour',sqlc.arg(as_of)::timestamptz,'epoch'::timestamptz), sqlc.arg(as_of)::timestamptz
  WHERE sqlc.narg(after_execution_id)::text IS NULL
  UNION ALL
  SELECT 'recent', sqlc.arg(as_of)::timestamptz - interval '15 minutes', sqlc.arg(as_of)::timestamptz
  WHERE sqlc.narg(after_execution_id)::text IS NULL
), readiness AS MATERIALIZED (
  SELECT b.*, r.prepared_at
  FROM bounds b LEFT JOIN live_execution_hour r ON r.hour=b.from_at AND b.kind='hour'
    AND sqlc.arg(use_prepared)::boolean AND r.version=sqlc.arg(version)::integer
    AND b.from_at >= fleet_live_execution_window_start(transaction_timestamp())
    AND sqlc.narg(after_execution_id)::text IS NULL
    AND NOT EXISTS (SELECT 1 FROM live_execution_hour_dirty d WHERE d.hour=b.from_at
      AND NOT d.project_id=ANY(sqlc.arg(ignored)::text[])
      AND (sqlc.narg(agent_projects)::text[] IS NULL OR d.project_id=ANY(sqlc.narg(agent_projects)::text[])))
), named_spans AS (
  SELECT kind,min(from_at) AS from_at,max(to_at) AS to_at
  FROM readiness WHERE prepared_at IS NULL GROUP BY kind
), projectless_spans AS (
  SELECT kind,min(from_at) AS from_at,max(to_at) AS to_at FROM bounds GROUP BY kind
), raw_facts AS MATERIALIZED (
  -- Scan each contiguous time span once. A historic replay may be far from
  -- current and recent, so each kind keeps its own range.
  SELECT w.kind,CASE WHEN w.kind='hour' THEN date_bin('1 hour',e.at,'epoch'::timestamptz) ELSE w.from_at END AS from_at,
    e.id,e.at,e.project_id AS scope
  FROM named_spans w JOIN live_execution_clock_fact e ON e.at >= w.from_at AND e.at < w.to_at
  WHERE e.project_id IS NOT NULL AND e.metric=sqlc.arg(metric)::text
    AND NOT e.project_id=ANY(sqlc.arg(ignored)::text[])
    AND (sqlc.narg(agent_projects)::text[] IS NULL OR e.project_id=ANY(sqlc.narg(agent_projects)::text[]))
  UNION ALL
  -- Projectless execution visibility can depend on the director and session.
  SELECT w.kind,CASE WHEN w.kind='hour' THEN date_bin('1 hour',e.at,'epoch'::timestamptz) ELSE w.from_at END,
    e.id,e.at,'-'::text
  FROM projectless_spans w JOIN live_execution_clock_fact e ON e.at >= w.from_at AND e.at < w.to_at
  WHERE e.project_id IS NULL AND e.metric=sqlc.arg(metric)::text AND NOT '-'=ANY(sqlc.arg(ignored)::text[])
    AND (sqlc.narg(agent_projects)::text[] IS NULL OR '-'=ANY(sqlc.narg(agent_projects)::text[]))
), samples AS MATERIALIZED (
  SELECT f.* FROM raw_facts f JOIN readiness b USING (kind,from_at)
  WHERE f.scope='-' OR b.prepared_at IS NULL
), scope_counts AS (
  SELECT kind,from_at,scope,count(*)::bigint AS samples,
    CASE WHEN kind='hour' THEN encode(sha256(convert_to(
      jsonb_agg(jsonb_build_array(id,extract(epoch FROM at)) ORDER BY id COLLATE "C")::text,'UTF8')),'hex') END AS revision
  FROM samples GROUP BY kind,from_at,scope
  UNION ALL
  SELECT b.kind,b.from_at,s.project_id,s.samples,s.revision
  FROM readiness b JOIN live_execution_hour_scope s ON s.hour=b.from_at AND b.prepared_at IS NOT NULL
  WHERE s.metric=sqlc.arg(metric)::text AND NOT s.project_id=ANY(sqlc.arg(ignored)::text[])
    AND (sqlc.narg(agent_projects)::text[] IS NULL OR s.project_id=ANY(sqlc.narg(agent_projects)::text[]))
), classified AS (
  SELECT *, (cardinality(sqlc.arg(focus)::text[])=0 OR scope=ANY(sqlc.arg(focus)::text[])) AS in_focus
  FROM scope_counts
), points AS (
  SELECT kind,from_at,
    sum(samples) FILTER (WHERE in_focus)::bigint AS samples,
    sum(samples) FILTER (WHERE NOT in_focus)::bigint AS outside,
    CASE WHEN kind='hour' THEN encode(sha256(convert_to(
      jsonb_agg(jsonb_build_array(scope,revision) ORDER BY scope COLLATE "C") FILTER (WHERE in_focus)::text,'UTF8')),'hex') END AS revision,
    CASE WHEN kind='hour' THEN encode(sha256(convert_to(
      jsonb_agg(jsonb_build_array(scope,revision) ORDER BY scope COLLATE "C") FILTER (WHERE NOT in_focus)::text,'UTF8')),'hex') END AS outside_revision
  FROM classified GROUP BY kind,from_at
)
SELECT b.kind::text,b.from_at::timestamptz,b.to_at::timestamptz, b.prepared_at::timestamptz,
  coalesce(p.samples,0)::bigint AS samples, coalesce(p.outside,0)::bigint AS outside,
  coalesce(p.revision,'')::text AS revision, coalesce(p.outside_revision,'')::text AS outside_revision,
  ARRAY(SELECT s.id FROM samples s WHERE sqlc.narg(after_execution_id)::text IS NOT NULL AND s.kind=b.kind AND s.from_at=b.from_at
    AND (cardinality(sqlc.arg(focus)::text[])=0 OR s.scope=ANY(sqlc.arg(focus)::text[])) <> sqlc.arg(outside_group)::boolean
    AND (sqlc.narg(anchor_execution_id)::text IS NULL OR s.id=sqlc.narg(anchor_execution_id)::text)
    AND s.id COLLATE "C" > sqlc.narg(after_execution_id)::text
    ORDER BY s.id COLLATE "C" LIMIT sqlc.arg(page_size)::integer)::text[] AS execution_ids
FROM readiness b LEFT JOIN points p USING (kind,from_at)
ORDER BY b.kind,b.from_at;
