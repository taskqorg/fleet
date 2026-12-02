-- name: DeliveryCIWorkers :many
-- Use confirmed publishing receipts to bind a Fleet branch and its owning worker.
SELECT DISTINCT ON (a.value->>'number') (a.value->>'number')::text AS number,
 (a.value->>'branch')::text AS branch, (a.value->>'headSha')::text AS head,
 a.project_id, e.task_id, e.session_id,
 a.at AS ready_at
FROM audit_log a
JOIN execution e ON e.id = a.value->>'sourceExecutionId' AND e.project_id = a.project_id
JOIN task t ON t.id = e.task_id AND t.project_id = e.project_id
WHERE a.target = 'publishing:taskqorg/fleet' AND a.project_id = 'fleet'
 AND a.field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge')
 AND a.value->>'provider' = 'github' AND a.value->>'host' = 'github.com'
 AND a.value->>'kind' = 'pull_request' AND a.value->>'baseBranch' = 'main'
 AND a.value->>'state' = 'OPEN' AND a.value->>'isDraft' = 'false'
 AND coalesce(a.value->>'error', '') = ''
 AND ((a.value->>'number') || ':' || (a.value->>'headSha')) = ANY(sqlc.arg(revisions)::text[])
 AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL
 AND t.state IN ('in_progress', 'waiting') AND t.tombstoned_at IS NULL
 AND NOT EXISTS (
  SELECT FROM audit_log w WHERE w.target = 'task:' || t.id AND w.field = 'pr-ci-wake'
  AND w.value->>'head' = a.value->>'headSha'
 )
ORDER BY a.value->>'number', a.at, a.seq;

-- name: DeliveryCIWakeSeen :one
SELECT EXISTS (
 SELECT FROM audit_log WHERE target = sqlc.arg(task_target)::text AND field = 'pr-ci-wake'
 AND value->>'head' = sqlc.arg(head)::text
)::boolean;
