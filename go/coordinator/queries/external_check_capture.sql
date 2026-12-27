-- name: ExternalCheckCaptureInsert :exec
INSERT INTO external_check_capture (execution_id, id, finished, project_id, task_id, target_id,
    grant_generation, host_id, observed_at, content_hash, facts)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (execution_id, id, finished) DO NOTHING;

-- name: ExternalCheckCaptureSample :one
SELECT * FROM external_check_capture WHERE execution_id=$1 AND id=$2 AND finished=$3;

-- name: ExternalCheckCaptureForOriginal :many
-- Caller must authorize reading the protected original before using this lookup.
SELECT c.* FROM artifact a JOIN external_check_capture c
  ON c.project_id=a.project_id AND c.task_id=a.task_id AND c.execution_id=a.execution_id AND c.content_hash=a.content_hash
WHERE a.id=sqlc.arg(artifact_id) AND a.project_id=sqlc.arg(project_id) AND a.task_id=sqlc.arg(task_id)
  AND a.state='stored' AND a.role='original' AND a.scope='prod' AND a.tombstoned_at IS NULL
  AND a.media_type='image/png; fleet-personal-data=possible' AND c.finished;

-- name: ExternalCheckGitLabInstallation :one
SELECT (state #> ARRAY['repos', sqlc.arg(repository_key)::text, 'gitLabInstalls', sqlc.arg(project_id)::text,
    sqlc.arg(merge_sha)::text])::jsonb
FROM delivery_snapshot WHERE id='last'
  AND coalesce(state #>> ARRAY['repos', sqlc.arg(repository_key)::text, 'problem'], '')='';
