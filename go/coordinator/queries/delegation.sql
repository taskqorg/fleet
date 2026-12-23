-- Delegation website sources read on the work kit (delegation_work.go, docs/designs/fleet-standard.md S6).

-- name: DelegationSourceWorkDue :many
SELECT delegation_id,attempts FROM delegation_source_work WHERE next_attempt_at<=sqlc.arg(now)::pg_catalog.timestamptz ORDER BY next_attempt_at,delegation_id LIMIT sqlc.arg(lim);

-- name: DelegationSourceWorkEnsure :execrows
-- The files to read for a delegation; nothing when they are already asked for.
INSERT INTO delegation_source_work(delegation_id,payload) VALUES($1,$2) ON CONFLICT DO NOTHING;

-- name: DelegationSourceWorkFiles :one
SELECT payload FROM delegation_source_work WHERE delegation_id=$1;

-- name: DelegationSourceWorkDelete :exec
DELETE FROM delegation_source_work WHERE delegation_id=$1;

-- name: DelegationParentTaskCancelled :one
-- Whether the task of a delegation's parent execution (its own, else its session's) is cancelled.
SELECT EXISTS(SELECT 1 FROM execution p LEFT JOIN session s ON s.id=p.session_id JOIN task t ON t.id=coalesce(p.task_id,s.task_id)
 WHERE p.id=$1 AND t.state='cancelled')::boolean AS cancelled;

-- name: DelegationExecutionsWithArtifacts :many
-- Of ids, the executions with a stored artifact.
SELECT DISTINCT execution_id::text AS id FROM artifact WHERE state='stored' AND execution_id=ANY(sqlc.arg(ids)::text[]);

-- name: DelegationByID :one
SELECT delegation FROM execution WHERE delegation IS NOT NULL AND delegation->>'id'= @id::text LIMIT 1;

-- name: Delegations :many
SELECT delegation FROM execution
WHERE delegation IS NOT NULL
 AND (sqlc.narg(parent_execution_id)::text IS NULL OR delegation->>'parentExecutionId'=sqlc.narg(parent_execution_id)::text)
 AND (sqlc.narg(child_execution_id)::text IS NULL OR delegation->>'childExecutionId'=sqlc.narg(child_execution_id)::text)
ORDER BY seq;

-- name: DelegationResultWaits :one
-- A finished child's result that its parent conversation has not received.
SELECT EXISTS (SELECT 1 FROM execution WHERE delegation IS NOT NULL AND delegation->>'parentSessionId' = @session_id::text
  AND delegation->>'state' = 'result-retained' AND coalesce(delegation->>'continuationExecutionId', '') = '')::boolean;

-- name: DelegationPut :execrows
-- A delegation record on its child execution; the child's parent once known.
UPDATE execution SET delegation= @delegation, parent_execution_id=coalesce(parent_execution_id, sqlc.narg(parent_execution_id)) WHERE id= @id;
