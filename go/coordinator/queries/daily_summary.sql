-- Daily owner summary (daily_summary_view and Telegram daily digest): shared read-only queries.

-- name: DailySummaryLastSent :one
-- Most recent acknowledged daily summary outbox row for a private chat.
SELECT id, chat_id, payload, sent_at, created_at
FROM telegram_outbox
WHERE id LIKE 'daily-summary:%' AND chat_id = @chat_id AND state = 'sent' AND sent_at IS NOT NULL
ORDER BY sent_at DESC, id DESC
LIMIT 1;

-- name: DailySummaryDeliveredTasks :many
-- Tasks delivered within (window_start, window_end] in visible non-ignored projects, with active execution duration
-- and live-check verification status.
SELECT
  t.id::text AS id,
  coalesce(t.code, '')::text AS code,
  t.title::text AS title,
  CASE
    WHEN dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' THEN dr.stage_since
    ELSE coalesce(t.accepted_at, t.state_at)
  END AS delivered_at,
  coalesce((
    SELECT sum(GREATEST(0, extract(epoch FROM (coalesce(e.ended_at, e.last_seen_at) - e.started_at)) * 1000))::bigint
    FROM execution e
    WHERE e.task_id = t.id
      AND e.kind <> 'tool_run'
      AND e.started_at IS NOT NULL
      AND coalesce(e.ended_at, e.last_seen_at) IS NOT NULL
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
  AND (
    (t.state = 'completed' AND coalesce(t.accepted_at, t.state_at) > @window_start AND coalesce(t.accepted_at, t.state_at) <= @window_end)
    OR (dr.task_id IS NOT NULL AND dr.proof->>'delivered' = 'true' AND dr.stage_since > @window_start AND dr.stage_since <= @window_end)
  )
ORDER BY active_ms DESC, delivered_at DESC, coalesce(t.code, t.id) ASC;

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
  AND (NOT @scoped::boolean OR q.project_id = ANY(@projects::text[]) OR (@include_outside::boolean AND q.project_id IS NULL))
  AND NOT coalesce(q.project_id = ANY(@excluded::text[]), false)
ORDER BY q.asked_at ASC, q.id ASC
LIMIT 200;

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
