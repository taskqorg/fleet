-- name: ScheduleDates :many
-- The dates that other records carry, soonest first (schedule_view): a task's start time, the end of a Problem's
-- snooze, the end day of an active connection key, the end of a balancing setting. Each table's row security decides
-- what the caller sees. A Problem gives its code, never its words.
SELECT 'task'::text AS kind, t.id::text AS id, coalesce(t.code, '')::text AS code, coalesce(t.project_id, '')::text AS project_id,
       t.title::text AS title, t.not_before::timestamptz AS due_at, coalesce(t.created_by, '')::text AS set_by
FROM task t WHERE t.state IN ('queued', 'waiting') AND t.not_before > now()
UNION ALL
SELECT 'problem'::text, p.id::text, ('P-' || p.seq)::text, coalesce(p.project_id, '')::text, ''::text, p.snoozed_until::timestamptz, ''::text
FROM problem p WHERE p.state = 'open' AND p.phase = 'snoozed' AND p.snoozed_until > now()
UNION ALL
SELECT 'key'::text, k.id::text, ''::text, coalesce(k.project_id, '')::text, k.connection_id::text, (k.payload->>'expiresAt')::date::timestamptz, ''::text
FROM connection_key k WHERE k.state = 'active' AND k.payload->>'expiresAt' ~ '^\d{4}-\d{2}-\d{2}$'
UNION ALL
SELECT 'balance'::text, a.id::text, ''::text, coalesce(a.project_id, '')::text, (a.target || ' ' || a.field)::text,
       to_timestamp(coalesce(a.payload->>'until', a.value->>'until')::bigint / 1000.0)::timestamptz, a.actor::text
FROM audit_log a
WHERE ((a.field IN ('intake', 'maxConcurrent', 'only', 'take', 'weights', 'switchPct') AND a.payload ? 'until' AND (a.payload->>'until')::bigint > (extract(epoch FROM now()) * 1000)::bigint)
    OR ((a.field = 'preference' OR a.field LIKE 'harnessPreferences.%' OR a.field LIKE 'modelPreferences.%')
        AND a.value ? 'until' AND (a.value->>'until')::bigint > (extract(epoch FROM now()) * 1000)::bigint))
  AND NOT EXISTS (SELECT 1 FROM audit_log n WHERE n.target = a.target AND n.field = a.field AND n.seq > a.seq)
ORDER BY due_at, id;

-- name: ScheduleTriggerRuns :many
-- Match the current trigger instance and the same start-day and verdict sources as trigger_usage.
-- The target and execution must both be visible in the caller's transaction.
-- Reading launchTriggerId unpacks the run's whole data, so only a trigger that fired lately is looked up, as in
-- sqlAnalytics, and OFFSET 0 first narrows the runs to its bot or conversation (2.3 s to 0.24 s on prod, 2026-12-29).
WITH matched AS (
  SELECT t.id::text AS trigger_id, e.id::text AS execution_id, e.state::text AS state, e.observation::text AS observation,
         e.started_at, e.ended_at, e.host_id, coalesce(e.problem, '')::text AS problem, coalesce(s.code, '')::text AS session_code,
         e.data,
         row_number() OVER (PARTITION BY t.id ORDER BY e.started_at DESC, e.id) AS position
  FROM trigger t
  CROSS JOIN LATERAL (
    SELECT r.id, r.state, r.observation, r.started_at, r.ended_at, r.host_id, r.problem, r.session_id, r.data
    FROM execution r
    WHERE (r.session_id = t.session_id OR r.bot_id = t.bot_id)
      AND r.kind = 'agent_run' AND r.tombstoned_at IS NULL AND r.system_actor IS NULL
      AND r.started_at >= greatest(@from_at::timestamptz, t.created_at) AND r.started_at < @through_at::timestamptz
    OFFSET 0
  ) e
  JOIN session s ON s.id = e.session_id
  WHERE (@trigger_id::text = '' OR t.id = @trigger_id)
    AND (@project_id::text = '' OR t.project_id = @project_id)
    AND t.last_fire_at >= sqlc.arg(from_at)::timestamptz - interval '1 day'
    AND t.id = e.data->>'launchTriggerId'
)
SELECT trigger_id, execution_id, state, observation, started_at, ended_at, host_id, problem, session_code,
       coalesce(data->>'automationQuiet', data->'botContext'->>'quiet', 'unknown')::text AS verdict
FROM matched WHERE NOT @latest_only::boolean OR position = 1
ORDER BY started_at DESC, execution_id;


-- name: ScheduleActionableProblem :one
-- Only current, observed problems of this exact trigger revision. Held, snoozed and
-- clean observations cannot promote an unknown condition.
SELECT seq, seen_at
FROM problem
WHERE source = 'trigger-monitor' AND state = 'open' AND misses = 0 AND tombstoned_at IS NULL
  AND phase IN ('new', 'working', 'stuck', 'escalated')
  AND cause IN ('problem:trigger:overdue:' || @trigger_id::text, 'problem:trigger:runaway:' || @trigger_id::text,
                'problem:trigger:failed:' || @trigger_id::text, 'problem:trigger:nightly:' || @trigger_id::text)
  AND data->>'scheduleRevision' = @revision::text
  AND seen_at >= @fresh_since::timestamptz
ORDER BY seen_at DESC, seq DESC
LIMIT 1;

-- name: ScheduleOperationRuns :many
-- The operation call pass keeps the completed call, including a structured error,
-- on the triggering rule. Never return the stored result text from this query.
WITH entries AS MATERIALIZED (
  SELECT id, created_at, 'trigger:' || id AS target
  FROM trigger
  WHERE op <> '' AND (@trigger_id::text = '' OR id = @trigger_id)
    AND (@project_id::text = '' OR project_id = @project_id)
), calls AS (
  SELECT t.id::text AS trigger_id, a.seq::text AS run_id, a.at, (a.value ? 'error')::boolean AS failed,
         coalesce(a.value->>'scheduleRevision', '')::text AS revision,
         row_number() OVER (PARTITION BY t.id ORDER BY a.seq DESC) AS position
  FROM entries t
  JOIN audit_log a ON a.target = t.target
  WHERE a.field = 'called'
    AND a.at >= t.created_at AND a.at >= @from_at::timestamptz AND a.at < @through_at::timestamptz
)
SELECT trigger_id, run_id, at, failed, revision
FROM calls WHERE NOT @latest_only::boolean OR position = 1
ORDER BY at DESC, run_id;
