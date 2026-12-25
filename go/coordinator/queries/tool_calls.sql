-- name: ToolCallEnsureDay :one
SELECT fleet_tool_call_day(@started_at::pg_catalog.timestamptz)::boolean AS retained;

-- name: ToolCallPrune :exec
SELECT fleet_tool_call_prune();

-- name: ToolCallReceiptInsert :execrows
INSERT INTO tool_call_receipt(id,project_id,connection,tool,started_at)
SELECT @id,sqlc.narg(project_id),@connection,@tool,@started_at
WHERE NOT EXISTS (SELECT 1 FROM execution WHERE execution.id = @id)
ON CONFLICT (id) DO NOTHING;

-- name: ToolCallTelemetryInsert :exec
INSERT INTO tool_call_telemetry(id,started_at,project_id,system_actor,parent_execution_id,ended_at,wall_ms,payload)
VALUES (@id,@started_at,sqlc.narg(project_id),@system_actor,sqlc.narg(parent_execution_id),@ended_at,@wall_ms,@payload);
