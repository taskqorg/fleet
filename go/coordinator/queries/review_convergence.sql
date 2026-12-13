-- name: TaskReviewRounds :many
WITH task_sessions AS (
  SELECT id FROM session WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
),
task_execs AS (
  SELECT id FROM execution WHERE tombstoned_at IS NULL AND (
    task_id = sqlc.arg(task_id)::text
    OR session_id IN (SELECT id FROM task_sessions)
  )
),
task_pipeline_runs AS (
  SELECT id FROM execution
  WHERE tombstoned_at IS NULL AND kind = 'pipeline_run'
    AND (task_id = sqlc.arg(task_id)::text OR data->>'deliveryId' = sqlc.arg(task_id)::text)
)
SELECT
  e.id AS execution_id,
  COALESCE(NULLIF(w.review_head, ''), '')::text AS parsed_head,
  COALESCE(NULLIF(w.review_head, ''), NULLIF(s.payload->>'reviewHead', ''), '')::text AS review_head,
  COALESCE(w.verdict, '')::text AS verdict,
  COALESCE(w.verdict_summary, '')::text AS verdict_summary,
  COALESCE((s.payload->'reviewRecovery')::text, 'null')::text AS review_recovery,
  COALESCE(
    NULLIF(w.artifact_id, ''),
    (SELECT a.id FROM artifact a
     WHERE a.execution_id = e.id AND a.state = 'stored' AND a.tombstoned_at IS NULL
       AND a.name IN ('review-reply.md', 'review.md')
     ORDER BY a.seq DESC LIMIT 1),
    ''
  )::text AS artifact_id,
  (e.state = 'succeeded')::bool AS completed,
  COALESCE(
    CASE WHEN e.data->>'createdAt' ~ '^[0-9]{13}$' THEN to_timestamp((e.data->>'createdAt')::double precision / 1000) END,
    s.created_at,
    '1970-01-01T00:00:00Z'::timestamptz
  ) AS requested_at,
  COALESCE(e.ended_at, w.delivered_at, e.started_at, e.updated_at) AS finished_at,
  EXISTS (
    SELECT 1 FROM artifact a
    WHERE a.tombstoned_at IS NULL AND a.state = 'stored'
      AND (a.id = w.artifact_id OR (w.artifact_id IS NULL AND a.execution_id = e.id AND a.name IN ('review-reply.md', 'review.md')))
  )::bool AS artifact_stored
FROM execution e
JOIN session s ON s.id = e.session_id
LEFT JOIN review_result_work w ON w.execution_id = e.id
WHERE e.tombstoned_at IS NULL
  AND s.tombstoned_at IS NULL
  AND e.kind = 'agent_run'
  AND e.state IN ('succeeded', 'failed', 'cancelled')
  AND e.observation = 'confirmed'
  AND (
    w.execution_id IS NOT NULL
    OR (s.payload->'branch' = 'false'::jsonb
        AND (s.payload->>'preset' = 'review' OR s.payload->>'role' = 'reviewer' OR COALESCE(s.payload->>'reviewChoice', '') <> ''))
  )
  AND (
    e.task_id = sqlc.arg(task_id)::text
    OR s.task_id = sqlc.arg(task_id)::text
    OR s.subject = 'task:' || sqlc.arg(task_id)::text
    OR s.created_by_session_id IN (SELECT id FROM task_sessions)
    OR s.created_by_execution_id IN (SELECT id FROM task_execs)
    OR s.pipeline_run_id IN (SELECT id FROM task_pipeline_runs)
  )
ORDER BY COALESCE(e.ended_at, w.delivered_at, e.started_at, e.updated_at) ASC, e.id ASC;

-- name: TaskLastUsedPassReceipts :many
WITH task_sessions AS (
  SELECT id FROM session WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
),
task_execs AS (
  SELECT id FROM execution WHERE tombstoned_at IS NULL AND (
    task_id = sqlc.arg(task_id)::text
    OR session_id IN (SELECT id FROM task_sessions)
  )
)
SELECT
  a.at AS audit_at,
  COALESCE(a.value->'result'->>'observedAt', '')::text AS observed_at
FROM audit_log a
WHERE a.target LIKE 'publishing:%'
  AND (a.field = 'record_code_review' OR
       (a.field = 'republish_draft' AND a.value->'result'->>'draftRebase' IS DISTINCT FROM 'true'))
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND COALESCE(a.value->>'headSha', '') <> ''
  AND (a.field <> 'republish_draft' OR COALESCE(a.value->'result'->>'artifactId', '') <> '')
  AND (
    a.value->>'sourceExecutionId' IN (SELECT id FROM task_execs)
    OR a.value->>'executionId' IN (SELECT id FROM task_execs)
  );

-- name: TaskReviewConvergenceQuestion :one
SELECT * FROM question
WHERE task_id = sqlc.arg(task_id)::text
  AND kind = 'operator_decision'
  AND state IN ('open', 'answered', 'withdrawn')
  AND tombstoned_at IS NULL
  AND data ? 'reviewConvergence'
ORDER BY asked_at DESC, id DESC
LIMIT 1;

-- name: TaskReviewConvergenceQuestionLocked :one
SELECT * FROM question
WHERE task_id = sqlc.arg(task_id)::text
  AND kind = 'operator_decision'
  AND state IN ('open', 'answered', 'withdrawn')
  AND tombstoned_at IS NULL
  AND data ? 'reviewConvergence'
ORDER BY asked_at DESC, id DESC
LIMIT 1
FOR UPDATE;

-- name: ReviewConvergenceQuestionRefresh :exec
UPDATE question
SET text = sqlc.arg(text)::text,
    data = sqlc.arg(data)::jsonb,
    updated_at = now()
WHERE id = sqlc.arg(id)::text AND state = 'open';

-- name: ReviewConvergenceQuestionByCloseRequest :one
SELECT * FROM question
WHERE kind = 'operator_decision'
  AND tombstoned_at IS NULL
  AND data->'reviewConvergence'->>'closeRequestId' = sqlc.arg(close_request_id)::text
LIMIT 1;

-- name: ReviewConvergenceOwnedChanges :many
-- Review convergence owns retirement before and after the forge close receipt.
SELECT c.change_key::text AS change_key FROM question q
CROSS JOIN LATERAL (SELECT q.data->'reviewConvergence' AS decision) d
CROSS JOIN LATERAL (
  SELECT (d.decision->>'prProvider') || ':' || (d.decision->>'prHost') || '/' ||
         (d.decision->>'prRepo') || '#' || (d.decision->>'prNumber') AS change_key
) c
WHERE q.task_id = sqlc.arg(task_id)::text
  AND q.kind = 'operator_decision' AND q.state = 'answered' AND q.tombstoned_at IS NULL
  AND d.decision->>'appliedAction' = 'Narrow scope'
  AND c.change_key IS NOT NULL
  AND (d.decision->>'restartSessionId' <> '' OR (
    d.decision->>'closePending' = 'true' AND d.decision->>'closeRequestId' <> ''
  ))
UNION
SELECT c.change_key::text AS change_key FROM problem p
CROSS JOIN LATERAL (SELECT p.data->'change' AS change) d
CROSS JOIN LATERAL (
  SELECT (d.change->>'prProvider') || ':' || (d.change->>'prHost') || '/' ||
         (d.change->>'prRepo') || '#' || (d.change->>'prNumber') AS change_key
) c
WHERE p.cause = 'review-nonconvergent:' || sqlc.arg(task_id)::text
  AND p.source = 'review-convergence' AND p.tombstoned_at IS NULL
  AND c.change_key IS NOT NULL AND d.change->>'closeRequestId' <> ''
  AND (d.change->>'closePending' = 'true' OR d.change->>'closedAt' <> '');

-- name: TaskLatestPublishedPR :one
WITH task_sessions AS (
  SELECT id FROM session WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
),
task_execs AS (
  SELECT id FROM execution WHERE tombstoned_at IS NULL AND (
    task_id = sqlc.arg(task_id)::text
    OR session_id IN (SELECT id FROM task_sessions)
  )
)
SELECT
  COALESCE(a.value->>'provider', '')::text AS provider,
  COALESCE(a.value->>'host', '')::text AS host,
  COALESCE(a.value->>'repo', '')::text AS repo,
  (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END)::bigint AS number,
  COALESCE(a.value->>'branch', '')::text AS branch,
  COALESCE(NULLIF(a.value->>'baseBranch', ''), 'main')::text AS base_branch,
  COALESCE(a.value->>'headSha', '')::text AS head_sha,
  COALESCE(a.value->>'url', '')::text AS url,
  COALESCE(a.value->>'state', '')::text AS state,
  COALESCE(a.value->>'sourceExecutionId', '')::text AS source_execution_id,
  a.at AS published_at
FROM audit_log a
WHERE a.target LIKE 'publishing:%'
  AND a.field IN ('publish_draft', 'republish_draft')
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END) > 0
  AND (
    a.value->>'sourceExecutionId' IN (SELECT id FROM task_execs)
    OR a.value->>'executionId' IN (SELECT id FROM task_execs)
  )
ORDER BY a.at DESC, a.seq DESC
LIMIT 1;

-- name: TaskReviewPublishedChanges :many
WITH task_sessions AS (
  SELECT id FROM session WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
),
task_execs AS (
  SELECT id FROM execution WHERE tombstoned_at IS NULL AND (
    task_id = sqlc.arg(task_id)::text
    OR session_id IN (SELECT id FROM task_sessions)
  )
)
SELECT
  COALESCE(a.value->>'provider', '')::text AS provider,
  COALESCE(a.value->>'host', '')::text AS host,
  COALESCE(a.value->>'repo', '')::text AS repo,
  (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END)::bigint AS number,
  COALESCE(a.value->>'branch', '')::text AS branch,
  COALESCE(NULLIF(a.value->>'baseBranch', ''), 'main')::text AS base_branch,
  COALESCE(a.value->>'headSha', '')::text AS head_sha,
  COALESCE(a.value->>'url', '')::text AS url,
  COALESCE(a.value->>'state', '')::text AS state,
  COALESCE(a.value->>'sourceExecutionId', '')::text AS source_execution_id,
  a.at AS published_at
FROM audit_log a
WHERE a.target LIKE 'publishing:%'
  AND a.field IN ('publish_draft', 'republish_draft')
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END) > 0
  AND (
    a.value->>'sourceExecutionId' IN (SELECT id FROM task_execs)
    OR a.value->>'executionId' IN (SELECT id FROM task_execs)
  )
ORDER BY a.at ASC, a.seq ASC;

-- name: TaskReviewChangeState :one
WITH observations AS (
SELECT (value->>'state')::text AS state, COALESCE(value->>'headSha', '')::text AS head,
 COALESCE(CASE WHEN value#>>'{result,observedAt}' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T'
   AND pg_input_is_valid(value#>>'{result,observedAt}', 'timestamp with time zone')
   THEN (value#>>'{result,observedAt}')::timestamptz END, at)::timestamptz AS observed_at,
 seq
FROM audit_log
WHERE project_id = sqlc.arg(project_id)::text
 AND target = 'publishing:' || sqlc.arg(repo)::text
 AND value->>'provider' = sqlc.arg(provider)::text
 AND value->>'host' = sqlc.arg(forge_host)::text
 AND value->>'branch' = sqlc.arg(branch)::text
 AND value->>'number' = sqlc.arg(number)::bigint::text
 AND field IN ('status', 'request_merge', 'mark_ready', 'record_code_review', 'publish_draft', 'republish_draft')
 AND COALESCE(value->>'outcome', 'completed') = 'completed'
 AND COALESCE(value->>'error', '') = ''
 AND lower(value->>'state') IN ('open', 'opened', 'closed', 'merged')
UNION ALL
-- The verified retirement receipt supplies its own exact head even when the
-- closed change has disappeared from the delivery snapshot.
SELECT 'CLOSED'::text, expected_head_sha,
 CASE WHEN pg_input_is_valid(closed_at, 'timestamp with time zone') THEN closed_at::timestamptz END,
 NULL::bigint
FROM forge_retirement
WHERE project_id = sqlc.arg(project_id)::text AND provider = sqlc.arg(provider)::text
 AND forge_host = sqlc.arg(forge_host)::text
 AND (repo = sqlc.arg(repo)::text OR (provider = 'github' AND lower(repo) = lower(sqlc.arg(repo)::text)))
 AND request_number = sqlc.arg(number)::bigint AND source_ref = sqlc.arg(branch)::text
 AND closed_at IS NOT NULL AND deleted_at IS NULL
)
SELECT state, head, observed_at FROM observations
WHERE observed_at IS NOT NULL
ORDER BY observed_at DESC, seq DESC NULLS FIRST LIMIT 1;

-- name: TaskActiveWriterExecution :one
SELECT e.id, e.session_id
FROM execution e
JOIN session s ON s.id = e.session_id
WHERE e.tombstoned_at IS NULL
  AND s.tombstoned_at IS NULL
  AND e.kind = 'agent_run'
  AND e.state IN ('preparing', 'running')
  AND (e.task_id = sqlc.arg(task_id)::text OR s.task_id = sqlc.arg(task_id)::text)
  AND COALESCE(s.payload->>'branch', 'true') <> 'false'
  AND COALESCE(s.payload->>'role', '') <> 'reviewer'
  AND COALESCE(s.payload->>'preset', '') <> 'review'
ORDER BY e.seq DESC, e.id DESC
LIMIT 1;

-- name: TaskLastWriterExecution :one
SELECT e.id, e.session_id
FROM execution e
JOIN session s ON s.id = e.session_id
WHERE e.tombstoned_at IS NULL
  AND s.tombstoned_at IS NULL
  AND e.kind = 'agent_run'
  AND e.state IN ('succeeded', 'failed', 'cancelled') AND e.observation = 'confirmed' AND e.ended_at IS NOT NULL
  AND (e.task_id = sqlc.arg(task_id)::text OR s.task_id = sqlc.arg(task_id)::text)
  AND COALESCE(s.payload->>'branch', 'true') <> 'false'
  AND COALESCE(s.payload->>'role', '') <> 'reviewer'
  AND COALESCE(s.payload->>'preset', '') <> 'review'
ORDER BY e.seq DESC, e.id DESC
LIMIT 1;

-- name: TaskReviewLatestRefusal :one
SELECT value FROM audit_log
WHERE target = 'task:' || sqlc.arg(task_id)::text AND field = 'review-not-converging'
  AND value->>'action' = 'replan_pending'
ORDER BY seq DESC LIMIT 1;

-- name: TaskReviewOwnerAnswers :many
SELECT q.text, COALESCE(q.answer,'')::text AS answer, COALESCE(q.answered_by, '')::text AS answered_by
FROM question q
LEFT JOIN execution e ON q.answered_by = 'execution:' || e.id
WHERE q.task_id = sqlc.arg(task_id)::text AND q.state = 'answered' AND q.tombstoned_at IS NULL
  AND q.answered_by IS NOT NULL
  AND (lower(q.addressed_to) = lower(sqlc.arg(owner_email)::text)
    OR lower(q.answered_by) = lower(sqlc.arg(owner_email)::text)
    OR lower(e.directed_by) = lower(sqlc.arg(owner_email)::text))
ORDER BY q.seq;

-- name: TaskReviewReplanProblem :one
SELECT * FROM problem WHERE cause = 'review-nonconvergent:' || sqlc.arg(task_id)::text AND tombstoned_at IS NULL
ORDER BY seq DESC LIMIT 1;

-- name: TaskReviewReplanChanges :many
SELECT a.project_id, a.value, a.at, ''::text AS pending_task FROM audit_log a
WHERE a.field IN ('review-replan', 'review-replan-owner-amendment') AND a.at >= sqlc.arg(window_start) AND a.at < sqlc.arg(window_end)
UNION ALL
SELECT p.project_id, p.data, q.asked_at, COALESCE(t.code, t.id)::text
FROM problem p
JOIN question q ON q.id=p.question_id
JOIN task t ON t.id=q.task_id
WHERE p.source='review-convergence' AND p.tombstoned_at IS NULL AND p.closed_at IS NULL
  AND q.tombstoned_at IS NULL AND q.state='open'
  AND q.asked_at >= sqlc.arg(window_start) AND q.asked_at < sqlc.arg(window_end)
ORDER BY at DESC;


-- name: TaskReviewReplanByClose :one
SELECT * FROM problem WHERE source = 'review-convergence' AND tombstoned_at IS NULL
 AND data->'change'->>'closeRequestId' = sqlc.arg(request_id)::text
ORDER BY seq DESC LIMIT 1;

-- name: TaskReviewReplanSpend :one
SELECT jsonb_build_object('value', cost_value, 'currency', cost_currency, 'basis', cost_basis,
 'groups', payload, 'unpricedCalls', cost_unpriced)
FROM execution_spend WHERE execution_id = sqlc.arg(execution_id)::text AND tombstoned_at IS NULL
 AND NOT stale;


-- name: TaskReviewReplanActiveWork :one
-- Queued messages stay attached to their conversations while existing executions stop.
SELECT EXISTS (
 SELECT 1 FROM execution e LEFT JOIN session s ON s.id=e.session_id
 WHERE e.tombstoned_at IS NULL AND e.kind IN ('agent_run','pipeline_run')
 AND e.state IN ('preparing','running','waiting') AND NOT (e.data ? 'receiptHistoryOnly')
 AND (e.task_id = sqlc.arg(task_id) OR s.task_id = sqlc.arg(task_id))
)::boolean;

-- name: ReviewReplanRunning :exec
UPDATE problem SET owner_bot_id=NULL, phase='working', phase_at=now(), wake_reason=NULL, note=''
WHERE id=$1 AND state='open' AND source='review-convergence';

-- name: ReviewReplanHandOff :exec
UPDATE problem SET owner_bot_id=sqlc.narg(owner_bot_id), phase='new', phase_at=now(),
  woken_at=NULL, wake_reason=CASE WHEN sqlc.narg(owner_bot_id)::text IS NOT NULL THEN 'changed' END, note = @note
WHERE id = @id AND state='open' AND source='review-convergence';

-- name: ExpiredReviewReplanPreparations :many
SELECT t.id FROM problem p JOIN task t ON t.id=p.data->>'taskId'
JOIN execution e ON e.id=p.data->>'executionId'
CROSS JOIN LATERAL (SELECT date_trunc('milliseconds',(p.data->>'startedAt')::timestamptz) + sqlc.arg(preparing_seconds)::int * interval '1 second' AS deadline) prep
WHERE p.source='review-convergence' AND p.cause='review-nonconvergent:'||t.id
 AND p.state='open' AND p.tombstoned_at IS NULL AND t.tombstoned_at IS NULL
 AND e.state IN ('preparing','running','waiting') AND e.tombstoned_at IS NULL
 AND NOT (p.data ?| ARRAY['timedOut','restartReason','restartRequested','finished','escalated','appliedAt'])
 AND prep.deadline <= sqlc.arg(due_at)::timestamptz
 AND (e.started_at IS NULL OR e.started_at >= prep.deadline)
ORDER BY p.seq LIMIT sqlc.arg(lim)::int;
