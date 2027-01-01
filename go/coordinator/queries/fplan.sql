-- name: FplanHistory :many
SELECT revision, snapshot, recorded_by, recorded_at
FROM fplan_revision WHERE task_id = $1 ORDER BY revision DESC;

-- name: FplanLatest :one
SELECT revision, snapshot
FROM fplan_revision WHERE task_id = $1 ORDER BY revision DESC LIMIT 1;

-- name: FplanRequest :one
SELECT revision, request, recorded_by
FROM fplan_revision WHERE task_id = $1 AND request_id = $2;

-- name: FplanRecord :exec
INSERT INTO fplan_revision (task_id, project_id, revision, request_id, request, snapshot, recorded_by)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: FplanAnchorsForTask :many
SELECT DISTINCT task_id FROM fplan_revision
WHERE project_id = sqlc.arg(project_id)
AND (task_id = sqlc.arg(linked_task)::text OR EXISTS (
    SELECT 1 FROM jsonb_array_elements(snapshot->'items') item
    WHERE item->'taskIds' ? sqlc.arg(linked_task)::text
))
ORDER BY task_id;

-- name: FplanTrackerGet :one
SELECT * FROM fplan_tracker WHERE task_id = $1;

-- name: FplanTrackerQueue :exec
INSERT INTO fplan_tracker (task_id, project_id)
VALUES ($1, $2)
ON CONFLICT (task_id) DO NOTHING;

-- name: FplanTrackerDue :many
SELECT task_id, attempts, next_attempt_at FROM fplan_tracker
WHERE next_attempt_at <= sqlc.arg(now)::timestamptz
ORDER BY next_attempt_at, task_id LIMIT sqlc.arg(max_rows)::integer;

-- name: FplanTrackerTarget :exec
UPDATE fplan_tracker SET binding_id = $2, issue_id = $3, issue_key = $4, created_issue = $5,
    send_hash = NULL, synced_hash = NULL, sent_at = NULL
WHERE task_id = $1;

-- name: FplanTrackerIntent :exec
UPDATE fplan_tracker SET binding_id = $2, send_hash = $3, sent_at = $4
WHERE task_id = $1;

-- name: FplanTrackerConfirmed :exec
UPDATE fplan_tracker SET synced_hash = send_hash, send_hash = NULL, sent_at = NULL
WHERE task_id = $1;

-- name: FplanTrackerClearIntent :exec
UPDATE fplan_tracker SET send_hash = NULL, sent_at = NULL WHERE task_id = $1 AND sent_at = $2;

-- name: FplanSummaryIssueKnown :one
SELECT EXISTS (SELECT 1 FROM fplan_tracker WHERE binding_id = $1 AND issue_id = $2 AND created_issue);

-- name: FplanSummaryIssueCreating :one
SELECT EXISTS (
    SELECT 1 FROM fplan_tracker
    WHERE binding_id = $1 AND send_hash = 'create' AND
        'Fleet fplan ' || encode(sha256(convert_to(task_id, 'UTF8')), 'hex') = $2
);

-- name: FplanAnchorsForProject :many
SELECT DISTINCT task_id FROM fplan_revision WHERE project_id = $1 ORDER BY task_id;

-- name: FplanImplementRequest :one
SELECT request FROM fplan_revision WHERE task_id = $1 AND revision = 1;

-- name: FplanRevisionRecordedAt :one
SELECT recorded_at FROM fplan_revision
WHERE task_id = @task_id AND revision >= @revision
  AND (revision = @revision OR (request->>'action' = 'report' AND request->>'itemId' = @item_id::text))
ORDER BY recorded_at DESC LIMIT 1;
