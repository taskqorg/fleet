-- name: PublishingGCEnqueue :execrows
INSERT INTO publishing_gc_work (project_id, provider, host, repo, number, id, branch, head_sha, task_id, reason)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (project_id, provider, host, repo, number) DO NOTHING;

-- name: PublishingGCDue :many
SELECT * FROM publishing_gc_work WHERE next_attempt_at <= sqlc.arg(due_at)
ORDER BY next_attempt_at, id LIMIT sqlc.arg(lim);

-- name: PublishingGCGet :one
SELECT * FROM publishing_gc_work WHERE id = $1;

-- name: PublishingGCDelete :exec
DELETE FROM publishing_gc_work WHERE id = $1;

-- name: PublishingGCPublishedCommits :one
SELECT count(DISTINCT a.value->>'headSha')::int AS head_count
FROM audit_log a
JOIN execution e ON e.id = coalesce(nullif(a.value->>'sourceExecutionId', ''), a.value->>'executionId')
WHERE a.project_id = sqlc.arg(project_id) AND e.session_id = sqlc.arg(session_id)
 AND a.target = 'publishing:' || sqlc.arg(repo)::text AND a.field IN ('publish_draft', 'republish_draft')
 AND a.value->>'state' = 'OPEN'
 AND a.value->>'provider' = sqlc.arg(provider)::text
 AND a.value->>'host' = sqlc.arg(host)::text
 AND a.value->>'number' = sqlc.arg(number)::bigint::text
 AND a.value->>'branch' = sqlc.arg(branch)::text
 AND a.value->>'headSha' = ANY(sqlc.arg(heads)::text[]);

-- name: PublishingGCSessionActive :one
SELECT EXISTS (
 SELECT 1 FROM execution WHERE session_id = sqlc.arg(session_id)::text
 AND state IN ('preparing', 'running', 'waiting') AND tombstoned_at IS NULL
);
