-- name: TaskLatestVisualPublication :one
-- Use the most recent exact managed push for this task, including rebases.
-- Scope sources before joining the audit JSON so RLS cannot lead to scanning
-- unrelated executions for every publishing record.
WITH sources AS MATERIALIZED (
 SELECT e.id FROM execution e
 WHERE e.task_id = @task_id AND e.project_id = 'fleet' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
 UNION ALL
 SELECT e.id FROM session s JOIN execution e ON e.session_id = s.id
 WHERE s.task_id = @task_id AND s.project_id = 'fleet' AND s.tombstoned_at IS NULL
  AND e.task_id IS NULL AND e.project_id = 'fleet' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
)
SELECT sources.id AS execution, (a.value->>'number')::text AS number,
 (a.value->>'branch')::text AS branch, (a.value->>'headSha')::text AS head
FROM audit_log a
JOIN sources ON sources.id = a.value->>'sourceExecutionId'
WHERE a.project_id = 'fleet' AND a.target = 'publishing:taskqorg/fleet'
 AND a.field IN ('publish_draft', 'republish_draft')
 AND a.value->>'commandId' <> '' AND coalesce(a.value->>'error', '') = ''
 AND a.value->>'provider' = 'github' AND a.value->>'host' = 'github.com'
 AND a.value->>'kind' = 'pull_request' AND a.value->>'baseBranch' = 'main'
 AND a.value->>'state' = 'OPEN' AND a.value->>'number' <> '' AND a.value->>'branch' <> '' AND a.value->>'headSha' <> ''
ORDER BY a.seq DESC LIMIT 1;
