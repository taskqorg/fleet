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
  COALESCE(a.value->'result'->>'observedAt', '')::text AS observed_at
FROM audit_log a
WHERE a.target LIKE 'publishing:%'
  AND (a.field = 'record_code_review' OR
       (a.field = 'republish_draft' AND a.value->'result'->>'draftRebase' IS DISTINCT FROM 'true'))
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
-- A queued close or a successfully admitted fresh writer owns the recorded change.
SELECT c.change_key::text FROM question q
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
  ));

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
  COALESCE((a.value->>'number')::bigint, 0)::bigint AS number,
  COALESCE(a.value->>'branch', '')::text AS branch,
  COALESCE(NULLIF(a.value->>'baseBranch', ''), 'main')::text AS base_branch,
  COALESCE(a.value->>'headSha', '')::text AS head_sha,
  COALESCE(a.value->>'url', '')::text AS url,
  COALESCE(a.value->>'state', '')::text AS state,
  COALESCE(a.value->>'sourceExecutionId', '')::text AS source_execution_id
FROM audit_log a
WHERE a.target LIKE 'publishing:%'
  AND a.field IN ('publish_draft', 'republish_draft')
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND COALESCE((a.value->>'number')::bigint, 0) > 0
  AND (
    a.value->>'sourceExecutionId' IN (SELECT id FROM task_execs)
    OR a.value->>'executionId' IN (SELECT id FROM task_execs)
  )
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
  AND COALESCE(s.payload->>'role', '') <> 'reviewer'
  AND COALESCE(s.payload->>'preset', '') <> 'review'
ORDER BY e.seq DESC, e.id DESC
LIMIT 1;
