-- Daily owner summary (daily_summary_view and Telegram daily digest): shared read-only queries.

-- name: DailySummaryLastSent :one
-- Most recent acknowledged daily summary outbox row for a private chat.
SELECT id, chat_id, payload, sent_at, created_at
FROM telegram_outbox
WHERE id LIKE 'daily-summary:%' AND chat_id = @chat_id AND state = 'sent' AND sent_at IS NOT NULL
ORDER BY sent_at DESC, id DESC
LIMIT 1;

-- name: DailySummaryDeliveredTasks :many
-- First delivery within (window_start, window_end], ranked by measured execution time.
SELECT
  t.id::text AS id,
  coalesce(t.code, '')::text AS code,
  t.title::text AS title,
  coalesce((
    SELECT sum(et.active_ms)::bigint
    FROM execution e
    JOIN execution_totals et ON et.execution_id = e.id
    WHERE e.task_id = t.id
      AND e.kind <> 'tool_run'
      AND et.active_ms IS NOT NULL
      AND et.active_ms > 0
  ), 0)::bigint AS active_ms
FROM task t
LEFT JOIN task_delivery_result dr ON dr.task_id = t.id AND dr.project_id IS NOT DISTINCT FROM t.project_id
CROSS JOIN LATERAL (
  SELECT coalesce(
    least(t.accepted_at,
      CASE WHEN dr.proof->>'mergeSha' ~ '^[0-9a-f]{40}$'
        AND pg_input_is_valid(dr.proof->>'mergedAt', 'timestamp with time zone')
        THEN (dr.proof->>'mergedAt')::timestamptz END),
    CASE WHEN dr.proof->>'delivered' = 'true'
      AND pg_input_is_valid(dr.proof->>'deliveredAt', 'timestamp with time zone')
      THEN (dr.proof->>'deliveredAt')::timestamptz END,
    CASE WHEN t.state = 'completed' THEN t.state_at END
  ) AS delivered_at
) delivery
WHERE t.tombstoned_at IS NULL
  AND (NOT @scoped::boolean OR t.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND t.project_id IS NULL))
  AND NOT coalesce(t.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR t.project_id IS NOT NULL)
  AND delivery.delivered_at > @window_start::timestamptz
  AND delivery.delivered_at <= @window_end::timestamptz
ORDER BY active_ms DESC, delivery.delivered_at DESC, coalesce(t.code, t.id) ASC;

-- name: DailySummaryLostOrStoppedTasks :many
-- Tasks that failed without a delivered change, paused tasks, and waiting tasks blocked on a stopped/paused bot.
SELECT
  t.id::text AS id,
  coalesce(t.code, '')::text AS code,
  t.title::text AS title,
  t.state::text AS state,
  t.state_at,
  coalesce(stopped.bot_name, '')::text AS stopped_addressee,
  coalesce(CASE WHEN t.pause_reason = 'held' THEN t.held_by END, pause.actor, '')::text AS pause_actor,
  coalesce(CASE WHEN t.pause_reason = 'held' THEN 'Held' END, pause.reason, t.pause_reason, '')::text AS paused_because
FROM task t
LEFT JOIN LATERAL (
  SELECT coalesce(nullif(br.name, ''), b.code, 'Bot name unavailable')::text AS bot_name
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
LEFT JOIN LATERAL (
  SELECT coalesce(a.on_behalf_of, a.actor) AS actor, a.payload->>'reason' AS reason
  FROM audit_log a
  WHERE a.target = 'task:' || t.id AND a.field = 'pause'
  ORDER BY a.seq DESC
  LIMIT 1
) pause ON t.state = 'paused'
WHERE t.tombstoned_at IS NULL
  AND (NOT @scoped::boolean OR t.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND t.project_id IS NULL))
  AND NOT coalesce(t.project_id = ANY(@excluded::text[]), false)
  AND (NOT @exclude_outside::boolean OR t.project_id IS NOT NULL)
  AND (
    (t.state = 'failed' AND t.accepted_at IS NULL
      AND NOT EXISTS (
        SELECT 1 FROM task_delivery_result dr
        WHERE dr.task_id = t.id AND dr.project_id IS NOT DISTINCT FROM t.project_id
          AND (dr.proof->>'delivered' = 'true' OR (
            dr.proof->>'mergeSha' ~ '^[0-9a-f]{40}$'
            AND pg_input_is_valid(dr.proof->>'mergedAt', 'timestamp with time zone')
          ))
      )
      AND NOT EXISTS (
        SELECT 1 FROM question triage
        WHERE triage.task_id = t.id AND triage.tombstoned_at IS NULL
          AND triage.data ? 'taskFailureTriage'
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
  q.project_id,
  q.text::text AS text,
  q.options,
  q.data,
  q.asked_at,
  coalesce(q.addressed_to, '')::text AS addressed_to,
  coalesce(q.cause, '')::text AS cause
FROM question q
WHERE q.state = 'open'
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
