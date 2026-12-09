-- name: TaskCreateRequestGet :one
SELECT task_id, request_sha FROM task_create_request
WHERE requested_by = $1 AND request_id = $2;

-- name: TaskCreateRequestInsert :exec
INSERT INTO task_create_request(requested_by, request_id, request_sha, task_id)
VALUES ($1, $2, $3, $4);

-- name: TaskSimilarOpen :many
SELECT id, code, state, created_by, created_at, duplicate_anchor
FROM task
WHERE project_id = @project_id AND id <> @id
  AND tombstoned_at IS NULL AND state IN ('queued', 'in_progress', 'waiting', 'paused')
  AND normalized_title = lower(btrim(regexp_replace(@title::text, '[[:space:]]+', ' ', 'g')))
  AND created_at >= now() - interval '24 hours'
ORDER BY created_at, seq;

-- name: TaskDuplicateAttach :exec
UPDATE task SET duplicate_anchor = @anchor WHERE id = ANY(@ids::text[])
AND duplicate_anchor IS DISTINCT FROM @anchor;

-- name: TaskDuplicateMembers :many
SELECT t.id, t.code, t.created_by,
       (t.tombstoned_at IS NULL AND t.state IN ('queued', 'in_progress', 'waiting', 'paused')) AS is_open,
       EXISTS (SELECT 1 FROM execution e WHERE e.task_id = t.id AND e.kind = 'agent_run'
                  AND e.started_at IS NOT NULL) AS started
FROM task t WHERE t.duplicate_anchor = @anchor ORDER BY t.created_at, t.seq;

-- name: TaskDuplicateManuallyClosed :one
SELECT EXISTS (
    SELECT 1 FROM problem WHERE cause = $1 AND state = 'closed' AND close_reason IS DISTINCT FROM 'cleared'
);

-- name: TaskDuplicateProblems :many
SELECT cause FROM problem WHERE source = 'task-duplicates' AND state = 'open' ORDER BY id;

-- name: TaskDuplicateProblemRefresh :exec
UPDATE problem SET text = @text WHERE id = @id AND state = 'open' AND text IS DISTINCT FROM @text;

-- name: TaskCodeByID :one
SELECT code FROM task WHERE id = $1;
