-- name: TelemetryCheckReadInsert :exec
INSERT INTO telemetry_check_read (id, execution_id, project_id, task_id, check_key, observed_at, facts, sample)
VALUES (@id, @execution_id, @project_id, @task_id, @check_key, @observed_at, @facts, sqlc.narg(sample));

-- name: TelemetryCheckReadCount :one
SELECT count(*) FROM telemetry_check_read WHERE execution_id=$1;

-- name: TelemetryCheckRead :one
SELECT * FROM telemetry_check_read WHERE id=$1;

-- name: TelemetryCheckReadUpdate :exec
-- Only a signal replay observation changes, until its verdict (signal_replay.go).
UPDATE telemetry_check_read SET observed_at = @observed_at, facts = @facts, sample = @sample WHERE id = @id;

-- name: TelemetryCheckReadExpire :exec
UPDATE telemetry_check_read SET sample=NULL WHERE sample IS NOT NULL AND observed_at < @before::timestamptz;

-- name: TelemetryCheckReadByCheck :many
SELECT id, execution_id, facts FROM telemetry_check_read WHERE task_id=$1 AND check_key=$2 ORDER BY observed_at, id;
