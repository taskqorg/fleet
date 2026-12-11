-- Daily owner summary (daily_summary_view and Telegram daily digest): shared read-only queries.

-- name: DailySummaryLastSent :one
-- Most recent acknowledged daily summary outbox row for a private chat.
SELECT id, chat_id, payload, sent_at, created_at
FROM telegram_outbox
WHERE id LIKE 'daily-summary:%' AND chat_id = @chat_id AND state = 'sent' AND sent_at IS NOT NULL
ORDER BY sent_at DESC, id DESC
LIMIT 1;

-- name: DailySummaryDeliveredTasks :many
-- Tasks delivered within (window_start, window_end] in visible non-ignored projects, using one stable delivery
-- event timestamp per task (proof deliveredAt/mergedAt, else accepted_at/state_at — unaffected by verification key
-- updates), ranked by recorded active execution time (execution_totals.active_ms, unknown sizes last).
SELECT
  t.id::text AS id,
  coalesce(t.code, '')::text AS code,
  t.title::text AS title,
  t.created_at,
  coalesce(
    CASE WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND pg_input_is_valid(dr.proof->>'deliveredAt', 'timestamp with time zone')
      THEN (dr.proof->>'deliveredAt')::timestamptz END,
    CASE WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND pg_input_is_valid(dr.proof->>'mergedAt', 'timestamp with time zone')
      THEN (dr.proof->>'mergedAt')::timestamptz END,
    t.accepted_at,
    t.state_at
  ) AS delivered_at,
  coalesce((
    SELECT sum(et.active_ms)::bigint
    FROM execution e
    JOIN execution_totals et ON et.execution_id = e.id
    WHERE e.task_id = t.id
      AND e.kind <> 'tool_run'
      AND et.active_ms IS NOT NULL
      AND et.active_ms > 0
  ), 0)::bigint AS active_ms,
  (
    EXISTS (
      SELECT 1 FROM problem p
      WHERE p.state = 'open'
        AND p.tombstoned_at IS NULL
        AND p.source = 'delivery-verification-gap'
        AND (p.cause = 'delivery-verification-gap:' || t.id OR p.data->>'taskId' = t.id)
    )
    OR (
      dr.task_id IS NOT NULL
      AND dr.proof->>'delivered' = 'true'
      AND dr.verification_key <> ''
      AND t.state <> 'completed'
    )
  )::boolean AS unproven
FROM task t
LEFT JOIN task_delivery_result dr ON dr.task_id = t.id
WHERE t.tombstoned_at IS NULL
  AND (NOT @scoped::boolean OR t.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND t.project_id IS NULL))
  AND NOT coalesce(t.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR t.project_id IS NOT NULL)
  AND ((t.state = 'completed' AND (sqlc.narg(legacy_completion_cutoff)::timestamptz IS NULL
        OR t.created_at <= sqlc.narg(legacy_completion_cutoff)::timestamptz))
       OR (dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true'))
  AND coalesce(
    CASE WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND pg_input_is_valid(dr.proof->>'deliveredAt', 'timestamp with time zone')
      THEN (dr.proof->>'deliveredAt')::timestamptz END,
    CASE WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND pg_input_is_valid(dr.proof->>'mergedAt', 'timestamp with time zone')
      THEN (dr.proof->>'mergedAt')::timestamptz END,
    t.accepted_at,
    t.state_at
  ) > @window_start::timestamptz
  AND coalesce(
    CASE WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND pg_input_is_valid(dr.proof->>'deliveredAt', 'timestamp with time zone')
      THEN (dr.proof->>'deliveredAt')::timestamptz END,
    CASE WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND pg_input_is_valid(dr.proof->>'mergedAt', 'timestamp with time zone')
      THEN (dr.proof->>'mergedAt')::timestamptz END,
    t.accepted_at,
    t.state_at
  ) <= @window_end::timestamptz
ORDER BY
  CASE WHEN coalesce((
    SELECT sum(et.active_ms)::bigint
    FROM execution e
    JOIN execution_totals et ON et.execution_id = e.id
    WHERE e.task_id = t.id
      AND e.kind <> 'tool_run'
      AND et.active_ms IS NOT NULL
      AND et.active_ms > 0
  ), 0) > 0 THEN 0 ELSE 1 END ASC,
  active_ms DESC,
  delivered_at DESC,
  coalesce(nullif(t.code, ''), t.id) ASC;

-- name: DailySummaryLostOrStoppedTasks :many
-- Tasks that failed without a delivered change, paused tasks, and waiting tasks blocked on a stopped/paused bot.
SELECT
  t.id::text AS id,
  coalesce(t.code, '')::text AS code,
  t.title::text AS title,
  t.state::text AS state,
  t.state_at,
  coalesce(stopped.bot_name, '')::text AS stopped_addressee
FROM task t
LEFT JOIN LATERAL (
  SELECT coalesce(nullif(br.name, ''), b.code, b.id)::text AS bot_name
  FROM question q
  JOIN bot b ON q.addressed_to = 'bot:' || b.id
  LEFT JOIN bot_revision br ON br.bot_id = b.id AND br.revision = b.revision
  WHERE q.task_id = t.id
    AND q.state = 'open'
    AND q.tombstoned_at IS NULL
    AND (b.paused OR b.tombstoned_at IS NOT NULL)
  ORDER BY q.asked_at ASC, q.id ASC
  LIMIT 1
) stopped ON t.state = 'waiting'
WHERE t.tombstoned_at IS NULL
  AND (NOT @scoped::boolean OR t.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND t.project_id IS NULL))
  AND NOT coalesce(t.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR t.project_id IS NOT NULL)
  AND (
    (t.state = 'failed' AND NOT EXISTS (
      SELECT 1 FROM task_delivery_result dr
      WHERE dr.task_id = t.id AND dr.proof->>'delivered' = 'true'
    ))
    OR t.state = 'paused'
    OR (t.state = 'waiting' AND stopped.bot_name IS NOT NULL)
  )
ORDER BY
  CASE t.state WHEN 'failed' THEN 1 WHEN 'paused' THEN 2 ELSE 3 END ASC,
  t.state_at ASC,
  coalesce(t.code, t.id) ASC;

-- name: DailySummaryOpenQuestions :many
-- Open questions addressed to the owner or unaddressed for people, oldest first, in visible non-ignored projects.
SELECT
  q.id::text AS id,
  coalesce(q.code, '')::text AS code,
  q.kind::text AS kind,
  q.class,
  q.project_id,
  q.text::text AS text,
  q.options,
  q.data,
  q.asked_at,
  coalesce(q.addressed_to, '')::text AS addressed_to,
  coalesce(q.cause, '')::text AS cause
FROM question q
WHERE q.state = 'open' AND q.class IN ('owner_action', 'owner_decision')
  AND q.tombstoned_at IS NULL
  AND (q.addressed_to IS NULL OR q.addressed_to = @owner_email::text)
  AND (q.task_id IS NULL OR task_recovery_question_cause(q.kind::text, q.asked_by, q.data) IS NULL)
  AND (NOT @scoped::boolean OR q.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND q.project_id IS NULL))
  AND NOT coalesce(q.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR q.project_id IS NOT NULL)
ORDER BY q.asked_at ASC, q.id ASC;

-- name: DailySummaryDegradedProblems :many
-- Open host, account or readiness problems that indicate degraded capacity.
SELECT id, cause, source, project_id, text, opened_at, data
FROM problem
WHERE state = 'open'
  AND tombstoned_at IS NULL
  AND (
    source IN ('host', 'readiness', 'account-check')
    OR cause LIKE 'host:%'
    OR cause LIKE 'problem:host:%'
    OR cause LIKE 'account:%'
    OR cause LIKE 'readiness:%'
  )
ORDER BY opened_at ASC, id ASC
LIMIT 100;

-- name: DailySummaryInformationCount :one
SELECT count(*)::bigint FROM question q
WHERE q.class = 'information' AND q.kind <> 'acceptance' AND q.tombstoned_at IS NULL
  AND q.asked_at >= @window_start::timestamptz AND q.asked_at < @window_end::timestamptz
  AND (NOT @scoped::boolean OR q.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND q.project_id IS NULL))
  AND NOT coalesce(q.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR q.project_id IS NOT NULL);


-- name: DailySummaryReviewReplans :many
SELECT (COALESCE(a.value->>'task', '') || ' · ' ||
        COALESCE(a.value->>'theme', 'unknown') || ' · ' ||
        COALESCE(a.value->>'level', 'unknown') || ' · ' ||
        COALESCE(a.value->>'change', 'unknown'))::text AS line
FROM audit_log a
WHERE a.field = 'review-replan'
  AND a.at >= @window_start::timestamptz AND a.at < @window_end::timestamptz
  AND (NOT @scoped::boolean OR a.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND a.project_id IS NULL))
  AND NOT coalesce(a.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR a.project_id IS NOT NULL)
ORDER BY a.seq;
