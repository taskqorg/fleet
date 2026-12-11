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
  s.id AS session_id,
  COALESCE(s.payload->>'reviewBranch', '')::text AS review_branch,
  COALESCE(NULLIF(w.review_head, ''), '')::text AS parsed_head,
  COALESCE(NULLIF(w.review_head, ''), NULLIF(s.payload->>'reviewHead', ''), '')::text AS review_head,
  COALESCE(w.verdict, '')::text AS verdict,
  COALESCE(w.verdict_summary, '')::text AS verdict_summary,
  w.brief_design_themes,
  (w.brief_design_themes IS NOT NULL)::bool AS themes_parsed,
  COALESCE(
    NULLIF(w.artifact_id, ''),
    (SELECT a.id FROM artifact a
     WHERE a.execution_id = e.id AND a.state = 'stored' AND a.tombstoned_at IS NULL
       AND a.name IN ('review-reply.md', 'review.md')
     ORDER BY a.seq DESC LIMIT 1),
    ''
  )::text AS artifact_id,
  (e.state = 'succeeded')::bool AS completed,
  COALESCE(e.ended_at, w.delivered_at, e.started_at, e.updated_at) AS finished_at,
  COALESCE(e.started_at, s.created_at)::timestamptz AS began_at,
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
    OR s.payload->>'pipelineRunId' IN (SELECT id FROM task_pipeline_runs)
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
  COALESCE(a.value->>'number', '')::text AS publication_number,
  COALESCE(a.value->'result'->>'observedAt', '')::text AS observed_at
FROM audit_log a
WHERE a.target LIKE 'publishing:%'
  AND a.field IN ('record_code_review', 'republish_draft')
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND COALESCE(a.value->>'headSha', '') <> ''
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
-- A queued close or successfully admitted fresh writer owns the recorded change.
SELECT c.change_key::text FROM question q
CROSS JOIN LATERAL (SELECT q.data->'reviewConvergence' AS decision) d
CROSS JOIN LATERAL (
  SELECT (d.decision->>'prProvider') || ':' || (d.decision->>'prHost') || '/' ||
         (d.decision->>'prRepo') || '#' || (d.decision->>'prNumber') AS change_key
) c
WHERE q.task_id = sqlc.arg(task_id)::text
  AND q.kind = 'operator_decision' AND q.state = 'answered' AND q.tombstoned_at IS NULL
  AND d.decision->>'appliedAction' IN ('Narrow scope', 'Narrow with the replan text')
  AND c.change_key IS NOT NULL
  AND (d.decision->>'restartSessionId' <> '' OR (
    d.decision->>'closePending' = 'true' AND d.decision->>'closeRequestId' <> ''
  ))
UNION
SELECT (d.delivery->>'prProvider') || ':' || (d.delivery->>'prHost') || '/' ||
       (d.delivery->>'prRepo') || '#' || (d.delivery->>'prNumber')
FROM problem p
CROSS JOIN LATERAL (SELECT p.data->'replan'->'delivery' AS delivery) d
WHERE p.source = 'review-replan' AND p.state = 'open'
  AND p.data->>'taskId' = sqlc.arg(task_id)::text
  AND p.data->'replan'->>'stage' IN ('closing', 'apply', 'restart')
  AND d.delivery->>'closeRequestId' <> ''
UNION
SELECT p.data->>'supersededChange' FROM problem p
WHERE p.source = 'review-replan' AND p.data->>'taskId' = sqlc.arg(task_id)::text
  AND p.data->>'supersededChange' <> '';

-- name: TaskLatestPublishedPR :one
WITH task_sessions AS (
  SELECT id FROM session WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
),
task_execs AS (
  SELECT id FROM execution WHERE tombstoned_at IS NULL AND (
    task_id = sqlc.arg(task_id)::text
    OR session_id IN (SELECT id FROM task_sessions)
  )
), publications AS (
  SELECT a.* FROM audit_log a
  WHERE a.target LIKE 'publishing:%'
    AND a.field IN ('publish_draft', 'republish_draft')
    AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
    AND COALESCE(a.value->>'error', '') = ''
    AND a.value->>'number' ~ '^[1-9][0-9]{0,17}$'
    AND (
      a.value->>'sourceExecutionId' IN (SELECT id FROM task_execs)
      OR a.value->>'executionId' IN (SELECT id FROM task_execs)
    )
)
SELECT
  COALESCE(a.value->>'provider', '')::text AS provider,
  COALESCE(a.value->>'host', '')::text AS host,
  COALESCE(a.value->>'repo', '')::text AS repo,
  COALESCE((a.value->>'number')::bigint, 0)::bigint AS number,
  COALESCE(a.value->>'branch', '')::text AS branch,
  COALESCE(NULLIF(a.value->>'baseBranch', ''), 'main')::text AS base_branch,
  COALESCE(a.value->>'headSha', '')::text AS head_sha,
  COALESCE(a.value->>'url', '')::text AS url,
  COALESCE(a.value->>'state', '')::text AS state,
  COALESCE(a.value->>'sourceExecutionId', '')::text AS source_execution_id,
  (SELECT min(p.at) FROM publications p
   WHERE p.value->>'number' = a.value->>'number'
     AND p.target = a.target
     AND EXISTS (SELECT 1 FROM publications other
                 WHERE other.target <> a.target OR other.value->>'number' <> a.value->>'number')
  )::timestamptz AS replacement_at,
  ARRAY(
    SELECT DISTINCT previous.value->>'headSha' FROM publications previous
    WHERE (previous.target <> a.target OR previous.value->>'number' <> a.value->>'number')
      AND previous.value->>'headSha' ~ '^[a-f0-9]{40}$'
      AND NOT EXISTS (
        SELECT 1 FROM publications current
        WHERE current.target = a.target AND current.value->>'number' = a.value->>'number'
          AND current.value->>'headSha' = previous.value->>'headSha'
      )
  )::text[] AS superseded_heads
FROM publications a
ORDER BY a.at DESC, a.seq DESC
LIMIT 1;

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
  AND COALESCE(s.payload->>'role', '') NOT IN ('reviewer', 'review-replan')
  AND COALESCE(s.payload->>'preset', '') <> 'review'
ORDER BY e.seq DESC, e.id DESC
LIMIT 1;

-- name: TaskLastAppliedReviewReplan :one
SELECT at FROM audit_log
WHERE target = 'task:' || sqlc.arg(task_id)::text AND field = 'review-replan'
  AND value->>'result' = 'applied'
ORDER BY seq DESC LIMIT 1;

-- name: TaskReviewReplanAttempted :one
SELECT EXISTS (
  SELECT 1 FROM audit_log
  WHERE target = 'task:' || sqlc.arg(task_id)::text AND field = 'review-replan'
  UNION ALL
  SELECT 1 FROM problem
  WHERE cause = 'review-nonconvergent:' || sqlc.arg(task_id)::text AND source = 'review-replan'
    AND COALESCE(data->'replan'->>'executionId', '') <> ''
);

-- name: TaskPendingReviewRefusal :one
SELECT value FROM audit_log a
WHERE a.target = 'task:' || sqlc.arg(task_id)::text AND a.field = 'review-not-converging'
  AND a.value->>'action' = 'replan_pending'
  AND NOT EXISTS (
    SELECT 1 FROM audit_log applied
    WHERE applied.target = a.target AND applied.field IN ('review-replan', 'review-convergence-decision')
      AND applied.seq > a.seq
  )
ORDER BY a.seq DESC LIMIT 1;

-- name: TaskReviewReplanDecisions :many
SELECT text, COALESCE(answer, '')::text AS answer
FROM question
WHERE task_id = sqlc.arg(task_id)::text AND state = 'answered' AND tombstoned_at IS NULL
  AND kind = 'operator_decision' AND class IN ('owner_action', 'owner_decision')
ORDER BY asked_at, id;

-- name: ReviewReplanUpdateProblem :exec
UPDATE problem SET data = data || sqlc.arg(data)::jsonb,
    phase = CASE WHEN sqlc.arg(data)::jsonb #>> '{replan,stage}' = 'question' THEN 'escalated' ELSE 'working' END,
    phase_at = now(), wake_reason = NULL
WHERE id = sqlc.arg(id)::text AND state = 'open';

-- name: ReviewReplanPRClose :one
SELECT * FROM problem WHERE source = 'review-replan' AND state = 'open'
  AND data->'replan'->'delivery'->>'closeRequestId' = sqlc.arg(request_id)::text
FOR UPDATE;


-- name: TaskClearReviewReplanWait :exec
UPDATE task SET wait_reason = NULL, updated_at = now()
WHERE id = sqlc.arg(task_id)::text AND state = 'waiting' AND wait_reason = 'review_replan';
