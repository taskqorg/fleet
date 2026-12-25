-- Telemetry (telemetry.go): the executions a host's span batch names, and an execution's trace context.

-- name: TelemetryHostExecutions :many
-- The executions of ids that run on host_id; their work identity is what a span is attributed to.
SELECT e.id, e.project_id, coalesce(e.review_task_id, e.task_id) AS task_id, e.experiment_id, e.account_id, coalesce(nullif(s.payload->>'role',''), e.profile_id, '')::text AS role
FROM execution e LEFT JOIN session s ON s.id = e.session_id WHERE e.id = ANY(@ids::text[]) AND e.host_id = @host_id::text;

-- name: TelemetryExecutionTraceparent :one
SELECT coalesce(data->>'traceparent', '')::text AS traceparent FROM execution WHERE id = $1;

-- name: TelemetryProjectExists :one
SELECT EXISTS(SELECT 1 FROM definition WHERE kind='project' AND id = @id::text);
