-- The agent work report (work_report.go, docs/designs/fleet-analytics.md#agent-work-report): reads only, under the
-- caller's row-level security. Agent runs are kind agent_run; the gateway's tool_run rows are no runs, only their cost counts.

-- name: WorkReportRuns :many
-- kind child_agent: a measured child agent (one with totals), which the reply only counts beside the runs.
-- One row per agent run started in [win_from, win_to), with its totals, its priced cost (execution_spend; cost_open:
-- no single ready figure, cost_repricing: of them, a row marked stale by a price change or holding several figures,
-- which spend_summary prices live; cost_partial: a figure that leaves usage out) and the current state of its task.
-- The reply groups them. Session and task are read by key under row security: LIMIT 1 keeps the step apart, since the planner
-- cannot estimate the visible rows, and CASE lets the task's key serve, which COALESCE does not (it is not leakproof).
SELECT e.id, e.kind::text AS kind, e.started_at::pg_catalog.timestamptz AS started_at, e.state::text AS state, left(coalesce(e.problem, ''), 2000)::text AS problem,
  coalesce(e.project_id, '')::text AS project_id, coalesce(e.profile_id, '')::text AS profile_id, coalesce(e.bot_id, '')::text AS bot_id, coalesce(e.spend_bot_id, '')::text AS spend_bot_id,
  coalesce(nullif(t.model, ''), nullif(e.model, ''), '')::text AS model, coalesce(e.host_id, '')::text AS host_id, coalesce(CASE WHEN sqlc.narg(project_id)::text IS NULL THEN e.session_id ELSE s.id END, '')::text AS session_id,
  coalesce(s.code, '')::text AS session_code, left(coalesce(s.title, ''), 120)::text AS session_title,
  coalesce(tk.id, '')::text AS task_id, coalesce(tk.code, '')::text AS task_code, left(coalesce(tk.title, ''), 120)::text AS task_title,
  coalesce(tk.state::text, '')::text AS task_state, coalesce(tk.wait_reason, '')::text AS task_wait_reason,
  coalesce(t.tokens_input, 0)::bigint AS tokens_input, coalesce(t.tokens_output, 0)::bigint AS tokens_output,
  coalesce(t.tokens_cache_read, 0)::bigint AS tokens_cache_read, coalesce(t.wall_ms, 0)::bigint AS wall_ms, coalesce(t.turn_count, 0)::bigint AS turn_count,
  (t.execution_id IS NOT NULL)::bool AS has_totals,
  coalesce(sp.cost_value, 0)::float8 AS cost_value, coalesce(sp.cost_currency, '')::text AS cost_currency, coalesce(sp.cost_basis, '')::text AS cost_basis,
  (sp.execution_id IS NULL OR sp.stale OR sp.payload IS NOT NULL)::bool AS cost_open,
  coalesce(sp.stale OR sp.payload IS NOT NULL, false)::bool AS cost_repricing,
  (coalesce(sp.cost_unpriced, 0) > 0)::bool AS cost_partial
FROM execution e
LEFT JOIN execution_totals t ON t.execution_id = e.id
LEFT JOIN execution_spend sp ON sp.execution_id = e.id
LEFT JOIN LATERAL (SELECT x.id, x.task_id, x.code, x.title FROM session x WHERE x.id = e.session_id
  AND (sqlc.narg(project_id)::text IS NULL OR x.project_id = e.project_id) LIMIT 1) s ON true
LEFT JOIN LATERAL (SELECT x.id, x.code, x.title, x.state, x.wait_reason FROM task x
  WHERE x.id = CASE WHEN e.review_task_id IS NOT NULL THEN e.review_task_id WHEN s.task_id IS NOT NULL THEN s.task_id ELSE e.task_id END
    AND x.project_id IS NOT DISTINCT FROM e.project_id LIMIT 1) tk ON true
WHERE e.kind IN ('agent_run', 'child_agent') AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL)
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
  AND e.started_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
  AND e.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz
ORDER BY e.started_at, e.id;

-- name: WorkReportPaidCalls :many
-- The tool calls started in [win_from, win_to) that cost money or whose cost is not fully known, with the current state of
-- their task. own: Fleet's own calls (system activity). The connection predicate is that of execution_spend_connection_spend.
-- The materialized step finishes the window's calls first (S2a); session and task are read by key, as in WorkReportRuns.
WITH calls AS MATERIALIZED (
  SELECT s.execution_id, s.started_at, s.system_actor, s.project_id, s.cost_value, s.cost_currency, s.cost_basis, s.cost_unpriced,
    (s.stale OR s.payload IS NOT NULL) AS repricing
  FROM execution_spend s
  WHERE s.kind = 'tool_run' AND s.connection IS NOT NULL AND (s.has_conn_cost OR s.cost_unpriced > 0)
    AND (s.stale OR s.payload IS NOT NULL OR s.cost_value > 0 OR s.cost_unpriced > 0)
    AND (sqlc.narg(project_id)::text IS NULL OR s.project_id = sqlc.narg(project_id)::text)
    AND s.started_at >= sqlc.arg(win_from)::pg_catalog.timestamptz
    AND s.started_at < sqlc.arg(win_to)::pg_catalog.timestamptz
)
SELECT c.started_at::pg_catalog.timestamptz AS started_at, (c.system_actor IS NOT NULL)::bool AS own, coalesce(c.project_id, '')::text AS project_id,
  coalesce(CASE WHEN sqlc.narg(project_id)::text IS NULL THEN e.session_id ELSE s.id END, '')::text AS session_id, coalesce(tk.id, '')::text AS task_id, coalesce(tk.state::text, '')::text AS task_state,
  coalesce(tk.wait_reason, '')::text AS task_wait_reason, coalesce(c.cost_value, 0)::float8 AS cost_value,
  coalesce(c.cost_currency, '')::text AS cost_currency, coalesce(c.cost_basis, '')::text AS cost_basis,
  c.repricing::bool AS cost_repricing, (c.cost_unpriced > 0)::bool AS cost_partial
FROM calls c
JOIN execution e ON e.id = c.execution_id AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = c.project_id)
LEFT JOIN LATERAL (SELECT x.id, x.task_id FROM session x WHERE x.id = e.session_id
  AND (sqlc.narg(project_id)::text IS NULL OR x.project_id = e.project_id) LIMIT 1) s ON true
LEFT JOIN LATERAL (SELECT x.id, x.state, x.wait_reason FROM task x
  WHERE x.id = CASE WHEN e.review_task_id IS NOT NULL THEN e.review_task_id WHEN s.task_id IS NOT NULL THEN s.task_id ELSE e.task_id END
    AND x.project_id IS NOT DISTINCT FROM e.project_id LIMIT 1) tk ON true
ORDER BY c.started_at, e.id;

-- name: WorkReportNotStarted :many
-- Agent runs that failed or were cancelled before they started (no started_at, so outside WorkReportRuns), by when
-- they ended, grouped by state, problem, project and profile; current: in the later half [win_mid, win_to).
SELECT e.state::text AS state, left(coalesce(e.problem, ''), 2000)::text AS problem, coalesce(e.project_id, '')::text AS project_id,
  coalesce(e.profile_id, '')::text AS profile_id,
  (coalesce(e.ended_at, e.updated_at) >= sqlc.arg(win_mid)::pg_catalog.timestamptz)::bool AS current, count(*)::bigint AS n
FROM execution e
WHERE e.kind = 'agent_run' AND e.started_at IS NULL AND e.state IN ('failed', 'cancelled')
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
  AND coalesce(e.ended_at, e.updated_at) >= sqlc.arg(win_from)::pg_catalog.timestamptz
  AND coalesce(e.ended_at, e.updated_at) < sqlc.arg(win_to)::pg_catalog.timestamptz
GROUP BY 1, 2, 3, 4, 5;

-- name: WorkReportPreparing :many
-- Agent runs still preparing and never started, with when they were created (the creation time of the run's data,
-- else its last update).
SELECT e.id, e.state::text AS state, coalesce(e.project_id, '')::text AS project_id, coalesce(e.profile_id, '')::text AS profile_id,
  coalesce(e.host_id, '')::text AS host_id,
  coalesce(CASE WHEN sqlc.narg(project_id)::text IS NULL OR EXISTS (SELECT 1 FROM session s WHERE s.id = e.session_id AND s.project_id = e.project_id) THEN e.session_id END, '')::text AS session_id,
  (CASE WHEN e.data->>'createdAt' ~ '^[0-9]{1,15}(\.[0-9]+)?$' THEN to_timestamp((e.data->>'createdAt')::float8 / 1000.0) ELSE e.updated_at END)::pg_catalog.timestamptz AS since
FROM execution e
WHERE e.kind = 'agent_run' AND e.state = 'preparing' AND e.started_at IS NULL AND e.ended_at IS NULL
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
ORDER BY since, e.id;

-- name: WorkReportQueueWait :many
-- Queued messages created in [win_from, win_to) by source, and the wait of those whose run started after them
-- (a message steered into a running run has no wait).
SELECT coalesce(nullif(q.source, ''), 'direct')::text AS source, count(*)::bigint AS messages, count(e.started_at)::bigint AS started,
  coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM e.started_at - q.created_at) * 1000), 0)::float8 AS p50_ms,
  coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY extract(epoch FROM e.started_at - q.created_at) * 1000), 0)::float8 AS p95_ms
FROM queued_message q
LEFT JOIN execution e ON e.id = q.execution_id AND e.started_at >= q.created_at
  AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = q.project_id)
WHERE q.created_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND q.created_at < sqlc.arg(win_to)::pg_catalog.timestamptz
  AND (sqlc.narg(project_id)::text IS NULL OR q.project_id = sqlc.narg(project_id)::text)
GROUP BY 1
ORDER BY 2 DESC, 1;

-- name: WorkReportQuestions :many
-- Questions by kind and state: asked in [win_mid, win_to), asked in the window before it [win_from, win_mid), and
-- those open now with the oldest one's time (epoch milliseconds, 0 without one).
SELECT kind::text AS kind, state::text AS state,
  count(*) FILTER (WHERE asked_at >= sqlc.arg(win_mid)::pg_catalog.timestamptz AND asked_at < sqlc.arg(win_to)::pg_catalog.timestamptz)::bigint AS asked,
  count(*) FILTER (WHERE asked_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND asked_at < sqlc.arg(win_mid)::pg_catalog.timestamptz)::bigint AS previous_asked,
  count(*) FILTER (WHERE state = 'open')::bigint AS open_now,
  coalesce(extract(epoch FROM min(asked_at) FILTER (WHERE state = 'open')) * 1000, 0)::float8 AS oldest_open_ms
FROM question
WHERE tombstoned_at IS NULL AND (state = 'open' OR (asked_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND asked_at < sqlc.arg(win_to)::pg_catalog.timestamptz))
  AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
GROUP BY 1, 2
ORDER BY 1, 2;

-- name: WorkReportMergedPrs :many
-- The delivery history's pull requests merged in [merged_from, merged_to) (RFC 3339 UTC text of whole seconds, as the
-- records keep it), with their project. No index: a scan of the records, 1,330 in 2.5 ms on production (2026-11-30).
SELECT project_id, payload FROM delivery_pr
WHERE payload->>'merged' >= sqlc.arg(merged_from)::text AND payload->>'merged' < sqlc.arg(merged_to)::text
  AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
ORDER BY id;

-- name: WorkReportPrRuns :many
-- The task and session of the runs that published the pull requests merged in [merged_from, merged_to), by Fleet's
-- publishing receipts, with each published head that has a review verdict. A pull request without a row has no Fleet run.
-- Materialized steps finish the number and the run id first, so row security can use the keys of audit_log and execution (S2a).
WITH merged AS MATERIALIZED (
  SELECT p.project_id, p.number, p.number::text AS number_text
  FROM delivery_pr p
  WHERE p.payload->>'merged' >= sqlc.arg(merged_from)::text AND p.payload->>'merged' < sqlc.arg(merged_to)::text
    AND (sqlc.narg(project_id)::text IS NULL OR p.project_id = sqlc.narg(project_id)::text)
), receipts AS MATERIALIZED (
  SELECT m.project_id, m.number, a.value->>'sourceExecutionId' AS execution_id, a.value->>'headSha' AS head
  FROM merged m
  JOIN audit_log a ON a.project_id = m.project_id AND a.publishing_target = sqlc.arg(target)::text AND a.publishing_number = m.number_text
  WHERE a.field IN ('publish_draft', 'republish_draft')
    AND coalesce(a.value->>'outcome', 'completed') = 'completed' AND coalesce(a.value->>'error', '') = ''
)
SELECT DISTINCT r.project_id, r.number, coalesce(e.id, '')::text AS execution_id,
  coalesce(CASE WHEN sqlc.narg(project_id)::text IS NULL THEN coalesce(e.review_task_id, s.task_id, e.task_id) ELSE t.id END, '')::text AS task_id,
  coalesce(CASE WHEN sqlc.narg(project_id)::text IS NULL THEN e.session_id ELSE s.id END, '')::text AS session_id,
  coalesce(CASE WHEN e.id IS NOT NULL AND EXISTS (
    SELECT 1 FROM review_result_work rw
    WHERE rw.review_head = r.head AND rw.verdict <> ''
      AND (sqlc.narg(project_id)::text IS NULL OR EXISTS (
        SELECT 1 FROM execution reviewer WHERE reviewer.id = rw.execution_id AND reviewer.project_id = r.project_id
      ))
  ) THEN r.head END, '')::text AS reviewed_head
FROM receipts r
LEFT JOIN execution e ON e.id = r.execution_id AND e.project_id = r.project_id AND e.kind = 'agent_run'
LEFT JOIN session s ON s.id = e.session_id AND s.project_id = r.project_id
  AND (sqlc.narg(project_id)::text IS NULL OR s.tombstoned_at IS NULL)
LEFT JOIN task t ON sqlc.narg(project_id)::text IS NOT NULL
  AND t.id = coalesce(e.review_task_id, s.task_id, e.task_id)
  AND t.project_id = r.project_id AND t.tombstoned_at IS NULL
WHERE sqlc.narg(project_id)::text IS NOT NULL OR e.id IS NOT NULL;

-- name: WorkReportTaskFlow :one
-- Tasks opened (created) and closed (completed at their acceptance, failed or cancelled) in [win_mid, win_to) and in the
-- window before it [win_from, win_mid), and those created before win_to and not closed by then. rounds: the review rounds
-- of the tasks completed in the window, over their whole life. A round is one head with a recorded verdict.
-- Materialized steps go from those tasks to their runs by key (S2a).
WITH tasks AS (
  SELECT id, project_id, state::text AS state, created_at,
    CASE WHEN state = 'completed' THEN coalesce(accepted_at, state_at) WHEN state IN ('failed', 'cancelled') THEN state_at END AS closed_at
  FROM task
  WHERE tombstoned_at IS NULL AND created_at < sqlc.arg(win_to)::pg_catalog.timestamptz
    AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id)::text)
), done AS MATERIALIZED (
  SELECT id, project_id FROM tasks
  WHERE state = 'completed' AND closed_at >= sqlc.arg(win_mid)::pg_catalog.timestamptz AND closed_at < sqlc.arg(win_to)::pg_catalog.timestamptz
), runs AS MATERIALIZED (
  SELECT d.id, e.id AS execution_id FROM done d JOIN execution e ON e.review_task_id = d.id
  WHERE e.tombstoned_at IS NULL AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = d.project_id)
  UNION ALL
  SELECT d.id, e.id FROM done d JOIN execution e ON e.task_id = d.id
  WHERE e.review_task_id IS NULL AND e.tombstoned_at IS NULL AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = d.project_id)
), reviews AS (
  SELECT r.id, count(DISTINCT coalesce(w.review_head, w.execution_id)) AS rounds
  FROM runs r JOIN review_result_work w ON w.execution_id = r.execution_id
  WHERE w.verdict <> '' GROUP BY r.id
)
SELECT count(*) FILTER (WHERE created_at >= sqlc.arg(win_mid)::pg_catalog.timestamptz)::bigint AS opened,
  count(*) FILTER (WHERE created_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND created_at < sqlc.arg(win_mid)::pg_catalog.timestamptz)::bigint AS previous_opened,
  count(*) FILTER (WHERE closed_at >= sqlc.arg(win_mid)::pg_catalog.timestamptz AND closed_at < sqlc.arg(win_to)::pg_catalog.timestamptz)::bigint AS closed,
  count(*) FILTER (WHERE closed_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND closed_at < sqlc.arg(win_mid)::pg_catalog.timestamptz)::bigint AS previous_closed,
  count(*) FILTER (WHERE closed_at IS NULL OR closed_at >= sqlc.arg(win_to)::pg_catalog.timestamptz)::bigint AS open_at_end,
  (SELECT count(*) FROM reviews)::bigint AS reviewed,
  (SELECT coalesce(sum(rounds), 0) FROM reviews)::bigint AS rounds
FROM tasks;

-- name: WorkReportReliability :one
-- lost: the agent runs of tasks that Fleet lost in [win_from, win_to); resumed: those with a later run of the same task, and
-- the time until it started. stopped_minutes: the minutes in which at least one run waited because no host admitted it, from
-- a decision without a winner to the next decision, the start or the end of the run; overlapping waits count once (each adds
-- what lies after the waits that began before it). stopped_reason: the latest text of the cause with the most waiting time.
-- A wait whose last decision is over 2 days older than the window is not found. Materialized steps go by key (S2a).
WITH lost AS MATERIALIZED (
  SELECT e.id, e.task_id, e.ended_at FROM execution e
  WHERE e.kind = 'agent_run' AND e.problem = 'unknown:abandoned' AND e.task_id IS NOT NULL AND e.tombstoned_at IS NULL
    AND e.ended_at >= sqlc.arg(win_from)::pg_catalog.timestamptz AND e.ended_at < sqlc.arg(win_to)::pg_catalog.timestamptz
    AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
), resumed AS MATERIALIZED (
  SELECT extract(epoch FROM n.started_at - l.ended_at) * 1000 AS ms,
    EXISTS (SELECT 1 FROM queued_message m WHERE m.session_id = n.session_id AND m.execution_id = n.id AND m.source IS NULL AND m.sent_by LIKE '%@%'
      AND (sqlc.narg(project_id)::text IS NULL OR m.project_id = sqlc.narg(project_id)::text)) AS by_person
  FROM lost l CROSS JOIN LATERAL (SELECT x.id, x.session_id, x.started_at FROM execution x
    WHERE x.task_id = l.task_id AND x.kind = 'agent_run' AND x.started_at > l.ended_at
      AND (sqlc.narg(project_id)::text IS NULL OR x.project_id = sqlc.narg(project_id)::text) ORDER BY x.started_at LIMIT 1) n
), decisions AS MATERIALIZED (
  SELECT r.id, r.execution_id, r.at, r.winner IS NULL AS refused, lead(r.at) OVER (PARTITION BY r.execution_id ORDER BY r.id) AS next_at
  FROM route_decision r
  WHERE r.at >= sqlc.arg(win_from)::pg_catalog.timestamptz - interval '2 days' AND r.at < sqlc.arg(win_to)::pg_catalog.timestamptz
    AND (sqlc.narg(project_id)::text IS NULL OR r.project_id = sqlc.narg(project_id)::text)
), ended AS MATERIALIZED (
  SELECT d.id, d.at, coalesce(d.next_at, e.started_at, e.ended_at, CASE WHEN e.state IN ('succeeded', 'failed', 'cancelled') THEN e.updated_at END, now()) AS until
  FROM decisions d JOIN execution e ON e.id = d.execution_id AND (sqlc.narg(project_id)::text IS NULL OR e.project_id = sqlc.narg(project_id)::text)
  WHERE d.refused AND (d.next_at IS NULL OR d.next_at > sqlc.arg(win_from)::pg_catalog.timestamptz)
), waits AS MATERIALIZED (
  SELECT id, greatest(at, sqlc.arg(win_from)::pg_catalog.timestamptz) AS since, least(until, sqlc.arg(win_to)::pg_catalog.timestamptz) AS until
  FROM ended WHERE until > greatest(at, sqlc.arg(win_from)::pg_catalog.timestamptz)
), reasons AS (
  SELECT c.cause, (array_agg(c.skipped ORDER BY w.id DESC))[1] AS skipped, sum(w.until - w.since) AS total
  FROM waits w JOIN route_decision r ON r.id = w.id
  CROSS JOIN LATERAL (SELECT DISTINCT ON (x->>'cause') x->>'cause' AS cause, x->>'skipped' AS skipped
    FROM jsonb_array_elements(r.candidates) x WHERE x->>'cause' IS NOT NULL) c
  GROUP BY c.cause
)
SELECT (SELECT count(*) FROM lost)::bigint AS lost, count(*)::bigint AS resumed, count(*) FILTER (WHERE by_person)::bigint AS resumed_by_person,
  coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY ms), 0)::float8 AS p50_ms, coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY ms), 0)::float8 AS p95_ms,
  (SELECT coalesce(sum(greatest(extract(epoch FROM w.until - greatest(w.since, w.before)), 0)), 0) / 60
   FROM (SELECT since, until, max(until) OVER (ORDER BY since, id ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS before FROM waits) w)::float8 AS stopped_minutes,
  coalesce((SELECT skipped FROM reasons ORDER BY total DESC, cause LIMIT 1), '')::text AS stopped_reason
FROM resumed;
