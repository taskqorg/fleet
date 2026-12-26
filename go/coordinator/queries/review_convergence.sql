-- name: TaskLatestPublishedPR :one
-- The newest change published by a run of the task, its own or its sessions'. Each branch reads execution by its index,
-- and the receipts by their generated source key: jsonb operators are not leakproof, so under RLS an index on a value
-- expression is read whole (T-FLT-1199). A receipt's executionId is the run itself or the publishing host job, which
-- belongs to no task or session, so sourceExecutionId alone names the task.
WITH task_execs AS MATERIALIZED (
  SELECT id FROM execution WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
  UNION
  SELECT e.id FROM session s JOIN execution e ON e.session_id = s.id
  WHERE s.task_id = sqlc.arg(task_id)::text AND s.tombstoned_at IS NULL AND e.tombstoned_at IS NULL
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
FROM task_execs source
CROSS JOIN LATERAL (
  SELECT p.at, p.seq, p.value FROM audit_log p
  WHERE p.publishing_receipt_source_key = md5(source.id)
    AND p.target LIKE 'publishing:%' AND p.field IN ('publish_draft', 'republish_draft')
  OFFSET 0
) a
WHERE a.value->>'sourceExecutionId' = source.id
  AND COALESCE(a.value->>'outcome', 'completed') = 'completed'
  AND COALESCE(a.value->>'error', '') = ''
  AND (CASE WHEN a.value->>'number' ~ '^[0-9]{1,18}$' THEN (a.value->>'number')::bigint ELSE 0 END) > 0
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
 AND publishing_target = lower('publishing:' || sqlc.arg(repo)::text) AND target = 'publishing:' || sqlc.arg(repo)::text
 AND value->>'provider' = sqlc.arg(provider)::text
 AND value->>'host' = sqlc.arg(forge_host)::text
 AND value->>'branch' = sqlc.arg(branch)::text
 AND publishing_number = sqlc.arg(number)::bigint::text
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

-- name: TaskLastAppliedReplan :one
SELECT (data->>'appliedAt')::timestamptz AS applied_at FROM problem
WHERE cause = 'review-nonconvergent:' || sqlc.arg(task_id)::text AND tombstoned_at IS NULL
ORDER BY seq DESC LIMIT 1;

-- name: TaskReviewReplanChanges :many
-- What changed under an agreed task, told in the daily summary: replans, and parts a task closed without.
SELECT a.project_id, a.value, a.at, a.field::text AS field, a.target FROM audit_log a
WHERE a.field IN ('review-replan', 'review-replan-owner-amendment', 'task_remainder') AND a.at >= sqlc.arg(window_start) AND a.at < sqlc.arg(window_end)
ORDER BY at DESC;
