-- name: ExternalHandoffGet :one
SELECT * FROM external_handoff WHERE task_id = sqlc.arg(task_id)::text AND project_id = sqlc.arg(project_id)::text;

-- name: ExternalHandoffCreate :one
-- The task lock and the preceding verified PR read belong to the caller's transaction.
INSERT INTO external_handoff(task_id,project_id,execution_id,provider,host,repository,pull_number,branch,head_sha,observed_at,generation,active)
SELECT t.id,t.project_id,e.id,sqlc.arg(provider)::text,sqlc.arg(host)::text,sqlc.arg(repository)::text,sqlc.arg(pull_number)::bigint,sqlc.arg(branch)::text,sqlc.arg(head_sha)::text,sqlc.arg(observed_at)::timestamptz,1,true
FROM task t JOIN execution e ON e.id=sqlc.arg(execution_id)::text AND e.task_id=t.id AND e.project_id=t.project_id
WHERE t.id=sqlc.arg(task_id)::text AND t.project_id=sqlc.arg(project_id)::text AND t.tombstoned_at IS NULL AND e.tombstoned_at IS NULL
ON CONFLICT(task_id) DO NOTHING
RETURNING *;

-- name: ExternalHandoffUpdate :one
-- Generation is the compare-and-swap guard. Other admission checks remain the caller's responsibility.
UPDATE external_handoff
SET head_sha=sqlc.arg(head_sha)::text, observed_at=sqlc.arg(observed_at)::timestamptz,
 active=sqlc.arg(active)::boolean, refresh_invalid=false, generation=generation+1, updated_at=now()
WHERE task_id=sqlc.arg(task_id)::text AND project_id=sqlc.arg(project_id)::text
 AND execution_id=sqlc.arg(execution_id)::text AND generation=sqlc.arg(expected_generation)::bigint
RETURNING *;

-- name: ExternalHandoffRequestGet :one
SELECT * FROM external_handoff_request WHERE project_id=sqlc.arg(project_id)::text AND request_id=sqlc.arg(request_id)::text;

-- name: ExternalHandoffRequestInsert :one
INSERT INTO external_handoff_request(project_id,request_id,task_id,payload_sha,generation,actor,principal)
SELECT t.project_id,sqlc.arg(request_id)::text,t.id,sqlc.arg(payload_sha)::text,sqlc.arg(generation)::bigint,sqlc.arg(actor)::text,sqlc.narg(principal)::text
FROM task t WHERE t.id=sqlc.arg(task_id)::text AND t.project_id=sqlc.arg(project_id)::text AND t.tombstoned_at IS NULL
RETURNING *;

-- name: ExternalHandoffReopen :one
-- A completed handoff may start a new generation for another execution of the same task.
UPDATE external_handoff h
SET execution_id=e.id, provider=sqlc.arg(provider)::text, host=sqlc.arg(host)::text,
 repository=sqlc.arg(repository)::text, pull_number=sqlc.arg(pull_number)::bigint,
 branch=sqlc.arg(branch)::text, head_sha=sqlc.arg(head_sha)::text,
 observed_at=sqlc.arg(observed_at)::timestamptz, refresh_invalid=false, active=true, generation=h.generation+1, updated_at=now()
FROM execution e
WHERE h.task_id=sqlc.arg(task_id)::text AND h.project_id=sqlc.arg(project_id)::text
 AND h.execution_id=sqlc.arg(previous_execution_id)::text AND h.generation=sqlc.arg(expected_generation)::bigint
 AND h.active=false AND e.id=sqlc.arg(execution_id)::text AND e.id<>h.execution_id
 AND e.task_id=h.task_id AND e.project_id=h.project_id AND e.tombstoned_at IS NULL
RETURNING h.*;

-- name: ExternalHandoffGenerationReceipt :one
SELECT * FROM external_handoff_request
WHERE project_id=sqlc.arg(project_id)::text AND task_id=sqlc.arg(task_id)::text AND generation=sqlc.arg(generation)::bigint
ORDER BY created_at DESC LIMIT 1;

-- name: ExternalHandoffPriorIncompleteDiagnosis :one
SELECT EXISTS (
 SELECT 1 FROM question q,
 LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(q.options) = 'array' THEN q.options ELSE '[]'::jsonb END) WITH ORDINALITY AS o(answer, n)
 WHERE q.project_id=sqlc.arg(project_id)::text AND q.task_id=sqlc.arg(task_id)::text
 AND q.state='answered' AND q.tombstoned_at IS NULL AND q.asked_by='fleet'
 AND q.data->>'escalation'='work-stall'
 AND q.data#>>'{stallKey,ExecutionID}'=sqlc.arg(execution_id)::text
 AND q.data#>>'{stallKey,Kind}'='blocked' AND q.data#>>'{stallKey,Blocker}'='incomplete'
 AND q.answer=o.answer AND q.data->'stallActions'->>((o.n-1)::int)='diagnose'
)::boolean;

-- name: ExternalHandoffRefreshBegin :one
UPDATE external_handoff SET refresh_attempt=refresh_attempt+1
WHERE project_id=sqlc.arg(project_id)::text AND task_id=sqlc.arg(task_id)::text AND execution_id=sqlc.arg(execution_id)::text AND generation=sqlc.arg(generation)::bigint AND observed_at=sqlc.arg(observed_at)::timestamptz AND active=true
RETURNING refresh_attempt;

-- name: ExternalHandoffRefreshResult :execrows
UPDATE external_handoff SET refresh_completed=sqlc.arg(attempt)::bigint, refresh_invalid=sqlc.arg(invalid)::boolean, observed_at=CASE WHEN sqlc.arg(invalid)::boolean THEN observed_at ELSE sqlc.arg(observed_at)::timestamptz END, updated_at=now()
WHERE project_id=sqlc.arg(project_id)::text AND task_id=sqlc.arg(task_id)::text AND execution_id=sqlc.arg(execution_id)::text AND generation=sqlc.arg(generation)::bigint AND refresh_attempt>=sqlc.arg(attempt)::bigint AND refresh_completed<sqlc.arg(attempt)::bigint AND active=true;

-- name: ExternalHandoffsForgotten :many
-- Active takeovers of open tasks whose last record or refresh by an operator is older than the limit, unless their
-- Problem is open or was closed within that limit.
SELECT h.task_id FROM external_handoff h JOIN task t ON t.id=h.task_id
WHERE h.active AND t.state IN ('queued','in_progress','waiting') AND t.held_by IS NULL AND t.tombstoned_at IS NULL
 AND (sqlc.narg(task_id)::text IS NULL OR h.task_id=sqlc.narg(task_id)::text)
 AND NOT EXISTS (SELECT 1 FROM external_handoff_request r WHERE r.project_id=h.project_id AND r.task_id=h.task_id
  AND r.created_at>sqlc.arg(before)::timestamptz)
 AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:task-recovery:'||h.task_id||':takeover_forgotten'
  AND (p.state='open' OR p.closed_at>sqlc.arg(before)::timestamptz))
ORDER BY h.updated_at,h.task_id LIMIT 10;
