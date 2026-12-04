-- name: DesignVerifierLatest :many
SELECT field, observed_at, value
FROM design_verifier_state
ORDER BY observed_at DESC, field DESC;

-- name: DesignVerifierUpsert :exec
INSERT INTO design_verifier_state (field, observed_at, value)
VALUES (@field, clock_timestamp(), @value)
ON CONFLICT (field) DO UPDATE
SET observed_at = EXCLUDED.observed_at, value = EXCLUDED.value;

-- name: DesignVerifierPublishingSources :many
-- Managed executor observations, fenced to the upstream PR's exact original SHA and branch.
SELECT DISTINCT e.id AS execution, COALESCE(e.task_id, s.task_id, '')::text AS task
FROM audit_log a
JOIN execution e ON e.id = a.value->>'sourceExecutionId'
LEFT JOIN session s ON s.id = e.session_id AND s.project_id = 'fleet' AND s.tombstoned_at IS NULL
WHERE a.project_id = 'fleet' AND a.target = 'publishing:taskqorg/fleet'
  AND a.field IN ('publish_draft', 'status', 'mark_ready', 'request_merge')
  AND a.value->>'commandId' <> '' AND COALESCE(a.value->>'error', '') = ''
  AND a.value->>'provider' = 'github' AND a.value->>'host' = 'github.com'
  AND a.value->>'kind' = 'pull_request' AND a.value->>'state' = 'OPEN' AND a.value->>'baseBranch' = 'main'
  AND a.value->>'number' = @number::text AND a.value->>'branch' = @branch::text AND a.value->>'headSha' = @head::text
  AND e.project_id = 'fleet' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL;

-- name: TaskLatestVisualPublication :one
-- Use the most recent exact managed push for this task, including rebases.
SELECT e.id AS execution, (a.value->>'number')::text AS number,
 (a.value->>'branch')::text AS branch, (a.value->>'headSha')::text AS head
FROM audit_log a
JOIN execution e ON e.id = a.value->>'sourceExecutionId'
LEFT JOIN session s ON s.id = e.session_id AND s.project_id = 'fleet' AND s.tombstoned_at IS NULL
WHERE a.project_id = 'fleet' AND a.target = 'publishing:taskqorg/fleet'
 AND a.field IN ('publish_draft', 'republish_draft')
 AND a.value->>'commandId' <> '' AND coalesce(a.value->>'error', '') = ''
 AND a.value->>'provider' = 'github' AND a.value->>'host' = 'github.com'
 AND a.value->>'kind' = 'pull_request' AND a.value->>'baseBranch' = 'main'
 AND a.value->>'state' = 'OPEN' AND a.value->>'number' <> '' AND a.value->>'branch' <> '' AND a.value->>'headSha' <> ''
 AND e.project_id = 'fleet' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
 AND coalesce(e.task_id, s.task_id) = @task_id
ORDER BY a.seq DESC LIMIT 1;
