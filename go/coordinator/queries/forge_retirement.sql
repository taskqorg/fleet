-- name: ForgeRetirementGet :one
SELECT * FROM forge_retirement WHERE id = $1 FOR UPDATE;

-- name: ForgeRetirementClosedAt :one
SELECT coalesce((
  SELECT closed_at FROM forge_retirement
  WHERE project_id=sqlc.arg(project_id) AND forge_host=sqlc.arg(forge_host)
    AND (repo=sqlc.arg(repo)::text OR (provider='github' AND lower(repo)=lower(sqlc.arg(repo)::text)))
    AND request_number=sqlc.arg(request_number) AND source_ref=sqlc.arg(source_ref)
    AND expected_head_sha=sqlc.arg(head_sha) AND closed_at IS NOT NULL AND deleted_at IS NULL
  ORDER BY closed_at::timestamptz DESC LIMIT 1
), '')::text;

-- name: ForgeRetirementBegin :one
INSERT INTO forge_retirement (id, project_id, request_id, provider, forge_host, repo, repo_id,
 provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha,
 directed_by, closing_comment, command_id, keep_branch, state)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, 'closing')
ON CONFLICT DO NOTHING RETURNING *;

-- name: ForgeRetirementAdvance :one
UPDATE forge_retirement
SET state = sqlc.arg(next_state),
 closed_at = coalesce(sqlc.narg(closed_at)::text, closed_at),
 closed_by = coalesce(sqlc.narg(closed_by)::text, closed_by),
 blocked_reason = sqlc.narg(blocked_reason)::text
WHERE id = sqlc.arg(id) AND state = sqlc.arg(before_state) AND command_id IS NOT DISTINCT FROM sqlc.narg(command_id)::text
RETURNING *;

-- name: ForgeRetirementHandoff :execrows
UPDATE forge_retirement SET command_id = sqlc.arg(next_command)
WHERE id = sqlc.arg(id) AND state = 'closed' AND command_id IS NOT DISTINCT FROM sqlc.narg(prior_command)::text;

-- name: ForgeRetirementDue :many
SELECT r.id, r.command_id, r.attempts
FROM forge_retirement r
WHERE r.state IN ('closing', 'closed') AND r.next_attempt_at <= sqlc.arg(now)
  AND NOT EXISTS (
    SELECT 1 FROM command c JOIN execution e ON e.id = c.execution_id
    WHERE c.id = r.command_id AND c.status IN ('pending', 'accepted', 'started')
      AND e.state IN ('preparing', 'running', 'waiting')
  )
ORDER BY r.next_attempt_at, r.id
LIMIT sqlc.arg(lim);

-- name: ForgeRetirementCommandActive :one
SELECT EXISTS (
  SELECT 1 FROM command c JOIN execution e ON e.id = c.execution_id
  WHERE c.id = sqlc.arg(command_id) AND c.status IN ('pending', 'accepted', 'started')
    AND e.state IN ('preparing', 'running', 'waiting')
);

-- name: ForgeRetirementInitialCommand :one
SELECT c.id, c.payload, e.directed_by,
 (c.status IN ('pending','accepted','started') AND e.state IN ('preparing','running','waiting')) AS active
FROM command c JOIN execution e ON e.id = c.execution_id
WHERE c.project_id=sqlc.arg(project_id)::text AND c.kind='publishing' AND c.payload->'payload'->>'action'='close_pr'
 AND c.payload->'payload'->>'requestId'=sqlc.arg(request_id)::text
ORDER BY active DESC, c.seq DESC
LIMIT 1;
