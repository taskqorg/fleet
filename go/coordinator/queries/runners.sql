-- Runners screen (runners.go, docs/design-system/pages/runners.md). Each query repeats two expressions: when an execution
-- ran (end, else start, else the start a gateway call carries in data, else last seen), and its cost from execution_spend.

-- name: RunnerRuns :many
-- Runs of the last 24 hours and every active run, tool calls apart; active first. ponytail: newest 500.
-- session_title: the session's stored or generated title, naming a run without a task.
-- attempt: the run's place among its task's executions (execution_task_seq), 0 without a task (work facts' ×N).
-- The candidates come from indexes RLS can use (migration 114): started or ended in the last day, or not ended.
WITH pick AS MATERIALIZED (
 SELECT e.id,e.kind,e.state,e.host_id,e.harness,e.project_id,e.task_id,e.session_id,e.parent_execution_id,e.problem,e.seq,
  e.ended_at,e.last_seen_at,e.data,e.model,e.account_id,e.started_at
 FROM execution e
 WHERE (e.started_at > now()-interval '24 hours' OR e.ended_at > now()-interval '24 hours' OR e.ended_at IS NULL)
  AND (e.state IN ('preparing','running','waiting') OR coalesce(e.ended_at,e.started_at,CASE WHEN e.data->>'startedAt' ~ '^[0-9]{1,15}$' THEN to_timestamp((e.data->>'startedAt')::bigint/1000.0) END,e.last_seen_at) > now()-interval '24 hours')
  AND e.kind NOT IN ('pipeline_run','pipeline_step','tool_run')
  -- A route test is not a run: the route's own line shows it, and it proves nothing about the host's other routes.
  AND NOT (e.kind='host_job' AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.payload->'payload'->>'routeTest' IS NOT NULL))
 ORDER BY (e.state IN ('preparing','running','waiting')) DESC,e.seq DESC LIMIT 500
)
SELECT e.id,e.kind::text AS kind,e.state::text AS state,e.host_id,e.harness,e.project_id,e.task_id,coalesce(t.title,'')::text AS title,t.code AS task_code,s.title AS session_title,s.code AS session_code,e.session_id,e.parent_execution_id,e.problem,
 (SELECT count(*) FROM execution a WHERE e.task_id IS NOT NULL AND a.task_id=e.task_id AND a.seq<=e.seq AND NOT (a.data ? 'resumeReplacedBy'))::bigint AS attempt,
 e.ended_at,e.last_seen_at,x.wall_ms,x.cpu_ms,x.peak_memory_bytes,
 coalesce(x.model,e.model) AS model,
 x.tokens_input,x.tokens_output,x.tokens_cache_read,x.tokens_cache_write,
 coalesce(p.payload,CASE WHEN p.cost_currency IS NOT NULL OR p.cost_unpriced>0 AND (p.kind='tool_run' OR p.has_conn_cost OR num_nonnulls(x.tokens_input,x.tokens_output,x.tokens_cache_read,x.tokens_cache_write)>0) THEN jsonb_build_array(jsonb_build_object('currency',p.cost_currency,'basis',p.cost_basis,'value',p.cost_value,'unpriced',p.cost_unpriced)) END,'[]')::jsonb AS costs,
 coalesce(e.started_at,coalesce(e.ended_at,e.started_at,CASE WHEN e.data->>'startedAt' ~ '^[0-9]{1,15}$' THEN to_timestamp((e.data->>'startedAt')::bigint/1000.0) END,e.last_seen_at)) AS at
FROM pick e LEFT JOIN execution_totals x ON x.execution_id=e.id LEFT JOIN execution_spend p ON p.execution_id=e.id
LEFT JOIN task t ON t.id=e.task_id LEFT JOIN session s ON s.id=e.session_id
ORDER BY (e.state IN ('preparing','running','waiting')) DESC,e.seq DESC;

-- name: RunnerCallHoursSum :exec
-- The runner_call_hours pass (system scope): the tool calls that ended in [@hour_from, @hour_to), summed per hour, host, caller,
-- project, director, currency and basis, replacing what those hours held (runner_call_hour, migration 115).
WITH gone AS (DELETE FROM runner_call_hour WHERE hour >= @hour_from::timestamptz AND hour < @hour_to::timestamptz),
c AS (
 SELECT date_trunc('hour', e.ended_at) AS hour, e.id, e.seq, coalesce(e.host_id, '')::text AS host,
  coalesce(p.id, e.task_id, 'conn:' || coalesce(e.data->>'connection', ''))::text AS caller,
  e.project_id, CASE WHEN e.project_id IS NULL THEN e.directed_by END AS directed_by,
  e.state::text AS state, e.session_id, e.task_id, e.parent_execution_id, e.problem,
  coalesce(e.problem IN ('unknown:caller-cancelled','step:caller-cancelled') OR coalesce(e.data->>'status','') NOT IN ('401','403')
   AND (e.data->>'errorClass' = 'caller' OR e.data->>'errorClass' IS NULL AND e.data->>'status' IN ('400','404','409','413')), false) AS stopped,
  coalesce(e.started_at, coalesce(e.ended_at,e.started_at,CASE WHEN e.data->>'startedAt' ~ '^[0-9]{1,15}$' THEN to_timestamp((e.data->>'startedAt')::bigint/1000.0) END,e.last_seen_at)) AS at, e.ended_at, x.wall_ms,
  CASE WHEN s.stale OR s.payload IS NOT NULL THEN NULL ELSE s.cost_currency END AS currency,
  CASE WHEN s.stale OR s.payload IS NOT NULL THEN NULL ELSE s.cost_basis END AS basis,
  CASE WHEN s.stale OR s.payload IS NOT NULL THEN NULL ELSE s.cost_value END AS value,
  CASE WHEN s.execution_id IS NULL OR s.stale OR s.payload IS NOT NULL THEN 1 ELSE s.cost_unpriced END AS unpriced
 FROM execution e LEFT JOIN execution p ON p.id=e.parent_execution_id
  LEFT JOIN execution_totals x ON x.execution_id=e.id LEFT JOIN execution_spend s ON s.execution_id=e.id
 WHERE e.ended_at >= @hour_from::timestamptz AND e.ended_at < @hour_to::timestamptz AND e.kind='tool_run'
 UNION ALL
 SELECT date_trunc('hour', e.ended_at), e.id,e.seq,'','conn:' || (e.payload->>'connection'),e.project_id,NULL,
  'succeeded',NULL,NULL,e.parent_execution_id,NULL,false,e.started_at,e.ended_at,e.wall_ms,
  NULL,NULL,NULL,0
 FROM tool_call_telemetry e WHERE e.ended_at >= @hour_from::timestamptz AND e.ended_at < @hour_to::timestamptz
)
INSERT INTO runner_call_hour (hour, host_id, caller, project_id, directed_by, currency, basis, calls, failed, started_min, ended_max,
 wall_ms, value, unpriced, last_seq, session_id, task_id, parent_execution_id, problem, problem_seq)
SELECT c.hour, c.host, c.caller, c.project_id, c.directed_by, c.currency, c.basis, count(*)::bigint, count(*) FILTER (WHERE c.state IN ('failed','cancelled') AND NOT c.stopped)::bigint, min(c.at), max(c.ended_at), sum(c.wall_ms)::bigint,
 sum(c.value)::float8, sum(c.unpriced)::bigint, max(c.seq),
 (array_agg(c.session_id ORDER BY c.seq DESC))[1], (array_agg(c.task_id ORDER BY c.seq DESC))[1], (array_agg(c.parent_execution_id ORDER BY c.seq DESC))[1],
 (array_agg(c.problem ORDER BY c.stopped, c.seq DESC) FILTER (WHERE c.problem IS NOT NULL))[1], max(c.seq) FILTER (WHERE c.problem IS NOT NULL AND NOT c.stopped)
FROM c GROUP BY c.hour, c.host, c.caller, c.project_id, c.directed_by, c.currency, c.basis;

-- name: RunnerCallHourDone :exec
INSERT INTO runner_call_hour_done (hour, summed_at) SELECT h, now() FROM unnest(@hours::timestamptz[]) h
ON CONFLICT (hour) DO UPDATE SET summed_at = now();

-- name: RunnerCallHoursDue :one
-- The first hour of the last day that the pass has not summed (the last day's start when none is missing).
SELECT coalesce((SELECT min(h) FROM generate_series(date_trunc('hour', now() - interval '25 hours'), date_trunc('hour', now()) - interval '1 hour', interval '1 hour') h
 WHERE NOT EXISTS (SELECT 1 FROM runner_call_hour_done d WHERE d.hour = h)), date_trunc('hour', now()))::timestamptz AS due;

-- name: RunnerCallLiveFrom :one
-- Resolve the cutoff in the caller's snapshot before planning the live scan. A subquery parameter in the scan
-- otherwise gets one-third selectivity even when all closed hours were summarized.
SELECT (CASE WHEN EXISTS (SELECT 1 FROM runner_call_hour_done d WHERE d.hour = date_trunc('hour', now()) - interval '1 hour')
 THEN date_trunc('hour', now()) ELSE date_trunc('hour', now() - interval '24 hours') END)::timestamptz;

-- name: RunnerCallGroups :many
-- Tool calls of the last day and every active one, summed per host and caller: the caller run when it exists, else the
-- task, else the connection. Closed hours come from runner_call_hour (by when the calls ended); the hours the pass has
-- not summed yet, the current hour and active calls are read live from execution. Cost per currency and basis comes
-- from execution_spend, priced once per call; a stale or multi-currency spend row counts as unpriced here.
-- A finished call without an end time is old and in no hour: it is left out.
-- A call that its caller stopped, or that was refused for what the caller asked (class caller; the hub's own refusals carry only
-- a status), is not a failed call, but 401 and 403 are: a key or a grant may be lost. Its problem is given only when no call
-- of the group failed. Failed calls without a problem leave the group without one.
WITH summed AS (
 SELECT h.host_id AS host, h.caller, h.currency, h.basis, h.calls, h.failed, false AS running, h.started_min, h.ended_max, h.wall_ms,
  h.value, h.unpriced, h.last_seq, h.session_id, h.task_id, h.parent_execution_id, h.problem, h.problem_seq
 FROM runner_call_hour h WHERE h.hour >= date_trunc('hour', now() - interval '24 hours') AND h.hour < @live_from::timestamptz
), c AS (
 SELECT  e.id, e.seq, coalesce(e.host_id, '')::text AS host,
  coalesce(p.id, e.task_id, 'conn:' || coalesce(e.data->>'connection', ''))::text AS caller,
  e.project_id, CASE WHEN e.project_id IS NULL THEN e.directed_by END AS directed_by,
  e.state::text AS state, e.session_id, e.task_id, e.parent_execution_id, e.problem,
  coalesce(e.problem IN ('unknown:caller-cancelled','step:caller-cancelled') OR coalesce(e.data->>'status','') NOT IN ('401','403')
   AND (e.data->>'errorClass' = 'caller' OR e.data->>'errorClass' IS NULL AND e.data->>'status' IN ('400','404','409','413')), false) AS stopped,
  coalesce(e.started_at, coalesce(e.ended_at,e.started_at,CASE WHEN e.data->>'startedAt' ~ '^[0-9]{1,15}$' THEN to_timestamp((e.data->>'startedAt')::bigint/1000.0) END,e.last_seen_at)) AS at, e.ended_at, x.wall_ms,
  CASE WHEN s.stale OR s.payload IS NOT NULL THEN NULL ELSE s.cost_currency END AS currency,
  CASE WHEN s.stale OR s.payload IS NOT NULL THEN NULL ELSE s.cost_basis END AS basis,
  CASE WHEN s.stale OR s.payload IS NOT NULL THEN NULL ELSE s.cost_value END AS value,
  CASE WHEN s.execution_id IS NULL OR s.stale OR s.payload IS NOT NULL THEN 1 ELSE s.cost_unpriced END AS unpriced
 FROM execution e LEFT JOIN execution p ON p.id=e.parent_execution_id
 LEFT JOIN execution_totals x ON x.execution_id=e.id LEFT JOIN execution_spend s ON s.execution_id=e.id
 WHERE (e.ended_at >= @live_from::timestamptz OR e.ended_at IS NULL AND e.state IN ('preparing','running','waiting')) AND e.kind='tool_run'
 UNION ALL
 SELECT e.id,e.seq,'','conn:' || (e.payload->>'connection'),e.project_id,NULL,
  'succeeded',NULL,NULL,e.parent_execution_id,NULL,false,e.started_at,e.ended_at,e.wall_ms,
  NULL,NULL,NULL,0
 FROM tool_call_telemetry e WHERE e.ended_at >= @live_from::timestamptz
), live AS (
 SELECT c.host, c.caller, c.currency, c.basis, 1::bigint AS calls, (c.state IN ('failed','cancelled') AND NOT c.stopped)::int::bigint AS failed,
  c.state IN ('preparing','running','waiting') AS running, c.at AS started_min, c.ended_at AS ended_max, c.wall_ms,
  c.value::float8 AS value, c.unpriced::bigint AS unpriced, c.seq AS last_seq, c.session_id, c.task_id, c.parent_execution_id, c.problem,
  CASE WHEN c.problem IS NOT NULL AND NOT c.stopped THEN c.seq END AS problem_seq
 FROM c
), r AS (SELECT host, caller, currency, basis, calls, failed, running, started_min, ended_max, wall_ms, value, unpriced, last_seq, session_id, task_id, parent_execution_id, problem, problem_seq FROM summed UNION ALL SELECT host, caller, currency, basis, calls, failed, running, started_min, ended_max, wall_ms, value, unpriced, last_seq, session_id, task_id, parent_execution_id, problem, problem_seq FROM live),
costs AS (
 SELECT z.host, z.caller, jsonb_agg(jsonb_build_object('currency', z.currency, 'basis', z.basis, 'value', z.value, 'unpriced', z.unpriced)) AS j
 FROM (SELECT host, caller, currency, basis, sum(value)::float8 AS value, sum(unpriced)::bigint AS unpriced FROM r GROUP BY 1, 2, 3, 4) z
 GROUP BY z.host, z.caller
)
SELECT r.host, r.caller, sum(r.calls)::bigint AS calls, sum(r.failed)::bigint AS failed, bool_or(r.running)::boolean AS running,
 min(r.started_min)::timestamptz AS started_at, max(r.ended_max)::timestamptz AS ended_at, coalesce(sum(r.wall_ms), -1)::bigint AS wall_ms,
 coalesce(CASE WHEN sum(r.failed) > 0 THEN (array_agg(r.problem ORDER BY r.problem_seq DESC) FILTER (WHERE r.problem_seq IS NOT NULL))[1]
  ELSE (array_agg(r.problem ORDER BY r.problem_seq DESC NULLS LAST) FILTER (WHERE r.problem IS NOT NULL))[1] END, '')::text AS problem,
 coalesce((array_agg(r.session_id ORDER BY r.last_seq DESC))[1], '')::text AS session_id,
 coalesce((array_agg(r.task_id ORDER BY r.last_seq DESC))[1], '')::text AS task_id,
 coalesce((SELECT t.title FROM task t WHERE t.id = (array_agg(r.task_id ORDER BY r.last_seq DESC))[1]), '')::text AS title,
 (SELECT t.code FROM task t WHERE t.id = (array_agg(r.task_id ORDER BY r.last_seq DESC))[1]) AS task_code,
 (SELECT s.code FROM session s WHERE s.id = (array_agg(r.session_id ORDER BY r.last_seq DESC))[1]) AS session_code,
 coalesce((array_agg(r.parent_execution_id ORDER BY r.last_seq DESC))[1], '')::text AS parent_execution_id,
 coalesce(min(k.j::text), '[]')::jsonb AS costs
FROM r LEFT JOIN costs k ON k.host = r.host AND k.caller = r.caller
GROUP BY r.host, r.caller ORDER BY max(r.last_seq) DESC;
-- name: RunnerRunsByKind :many
-- Today's executions per host and kind (execution_spend, by start).
SELECT coalesce(s.host_id, '')::text AS host_id, s.kind::text AS kind, count(*)::bigint AS runs
FROM (
 SELECT host_id,kind FROM execution_spend WHERE started_at >= @since::pg_catalog.timestamptz AND kind NOT IN ('pipeline_run','pipeline_step')
 UNION ALL
 SELECT NULL,'tool_run' FROM tool_call_receipt WHERE started_at >= @since::pg_catalog.timestamptz
) s GROUP BY 1, 2;

-- name: RunnerCallHoursPrune :exec
-- Hours older than the screens' last day are dropped with their done marks.
WITH gone AS (DELETE FROM runner_call_hour WHERE hour < now() - interval '26 hours')
DELETE FROM runner_call_hour_done WHERE hour < now() - interval '26 hours';

-- name: LiveHostStarts :many
-- RLS, saved exclusions and the agent boundary apply before any grouping.
WITH eligible AS MATERIALIZED (
    SELECT host_id::text AS host_id, started_at, coalesce(nullif(harness, ''), 'unknown')::text AS harness,
        (sqlc.narg(focus)::text[] IS NULL OR coalesce(project_id, '-') = ANY(sqlc.narg(focus)::text[])) AS in_focus
    FROM execution
    WHERE host_id = ANY(@hosts::text[]) AND kind NOT IN ('pipeline_run', 'pipeline_step', 'tool_run')
      AND NOT coalesce(project_id, '-') = ANY(@ignored::text[])
      AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(project_id, '-') = ANY(sqlc.narg(agent_projects)::text[]))
      AND ((started_at >= @from_at::timestamptz AND started_at < @until_at::timestamptz)
           OR (started_at >= least(@current_from::timestamptz, @recent_from::timestamptz)
               AND started_at < sqlc.narg(as_of)::timestamptz))
), samples AS (
    SELECT host_id, harness, in_focus, 'closed' AS window_kind,
        date_bin(make_interval(secs => @bucket_seconds::integer), started_at, @from_at::timestamptz) AS bucket
    FROM eligible WHERE started_at >= @from_at::timestamptz AND started_at < @until_at::timestamptz
    UNION ALL
    SELECT host_id, harness, in_focus, 'current', @current_from::timestamptz
    FROM eligible WHERE started_at >= @current_from::timestamptz AND started_at < sqlc.narg(as_of)::timestamptz
    UNION ALL
    SELECT host_id, harness, in_focus, 'recent', @recent_from::timestamptz
    FROM eligible WHERE started_at >= @recent_from::timestamptz AND started_at < sqlc.narg(as_of)::timestamptz
)
SELECT host_id::text AS host_id, harness::text AS harness, window_kind::text AS window_kind, bucket::timestamptz AS bucket,
    count(*) FILTER (WHERE in_focus)::bigint AS starts,
    count(*) FILTER (WHERE NOT in_focus)::bigint AS outside
FROM samples GROUP BY host_id, harness, window_kind, bucket;

-- name: LiveHostActivity :many
-- The overview keeps every timed run/session and one aggregate carrier per bucket.
-- Details use the same eligibility and a descending exclusive sequence cursor.
WITH eligible AS (
 SELECT e.id,e.seq,e.kind::text AS kind,e.state::text AS state,e.started_at,e.ended_at,e.task_id,e.session_id,
   CASE WHEN e.kind='host_job' THEN 'job' WHEN e.task_id IS NOT NULL THEN 'task'
        WHEN e.session_id IS NOT NULL THEN 'session' ELSE 'job' END::text AS track,
   coalesce(e.started_at IS NOT NULL AND (e.ended_at > e.started_at AND e.problem IS DISTINCT FROM 'unknown:abandoned'
     OR e.ended_at IS NULL AND e.state IN ('running','waiting')), false)::boolean AS timed
 FROM execution e
 WHERE e.host_id=sqlc.arg(host)::text AND e.kind NOT IN ('pipeline_run','pipeline_step','tool_run')
   AND (sqlc.narg(focus)::text[] IS NULL OR coalesce(e.project_id,'-')=ANY(sqlc.narg(focus)::text[]))
   AND NOT (coalesce(e.project_id,'-')=ANY(coalesce(sqlc.arg(ignored)::text[],'{}')))
   AND (sqlc.narg(agent_projects)::text[] IS NULL OR coalesce(e.project_id,'-')=ANY(sqlc.narg(agent_projects)::text[]))
   AND (NOT sqlc.arg(only_failures)::boolean OR e.state='failed')
   AND (e.ended_at>sqlc.arg(from_at)::timestamptz OR e.ended_at IS NULL
        OR (e.ended_at=sqlc.arg(from_at)::timestamptz AND (e.started_at IS NULL OR e.started_at=e.ended_at)))
   AND (e.started_at<sqlc.arg(until_at)::timestamptz OR
        (e.started_at IS NULL AND e.ended_at<sqlc.arg(until_at)::timestamptz))
   -- Resolve the exclusion by execution_id for the selected host's jobs. An anti-join
   -- can scan every retained command to hash the few route tests globally.
   AND (e.kind<>'host_job' OR (SELECT true FROM command c
     WHERE c.execution_id=e.id AND c.payload->'payload'->>'routeTest' IS NOT NULL LIMIT 1) IS DISTINCT FROM true)
), selected AS (
 SELECT e.*, date_bin(interval '1 hour', greatest(coalesce(e.started_at,e.ended_at), sqlc.arg(from_at)::timestamptz), sqlc.arg(from_at)::timestamptz)::timestamptz AS bucket
 FROM eligible e
 WHERE (NOT sqlc.arg(detail)::boolean OR e.seq<sqlc.arg(before_seq)::bigint)
), ranked AS (
 SELECT e.*, row_number() OVER (PARTITION BY bucket,track ORDER BY seq) AS rank,
    count(*) OVER (PARTITION BY bucket,track) AS total,
    count(*) FILTER (WHERE state='failed') OVER (PARTITION BY bucket,track) AS failures,
    count(*) FILTER (WHERE started_at>=bucket) OVER (PARTITION BY bucket,track) AS starts,
    count(*) FILTER (WHERE state='failed' AND started_at>=bucket) OVER (PARTITION BY bucket,track) AS failed_starts,
    count(*) FILTER (WHERE timed IS NOT TRUE) OVER (PARTITION BY bucket,track) AS untimed
 FROM selected e
), picked AS (
 SELECT * FROM ranked
 WHERE sqlc.arg(detail)::boolean OR rank=1 OR (track<>'job' AND timed)
 ORDER BY seq DESC LIMIT sqlc.narg(row_limit)::integer
)
SELECT e.id,e.seq,e.kind,e.state,e.started_at,e.ended_at,e.bucket,e.track,e.timed,e.total,e.failures,e.starts,e.failed_starts,e.untimed,
 t.id AS task_id,t.code AS task_code,t.title AS task_title,s.id AS session_id,s.code AS session_code,s.title AS session_title
FROM picked e LEFT JOIN task t ON t.id=e.task_id LEFT JOIN session s ON s.id=e.session_id
ORDER BY e.seq DESC;
