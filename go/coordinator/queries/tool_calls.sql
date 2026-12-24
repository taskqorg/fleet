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

-- name: ToolCallBackfillCandidates :many
-- These are detached, final gateway successes with only duration totals. Keep old system-read cleanup and
-- work-linked or metered records on their existing paths.
SELECT e.id,e.seq,coalesce(e.started_at,'epoch')::pg_catalog.timestamptz AS started_at FROM execution e
JOIN execution_totals t ON t.execution_id=e.id
WHERE e.system_actor IS NOT NULL AND e.seq > @after_seq::bigint AND e.kind='tool_run' AND e.state='succeeded'
 AND e.id LIKE 'call:%' AND e.started_at IS NOT NULL AND e.ended_at IS NOT NULL AND t.wall_ms IS NOT NULL
 AND e.problem IS NULL AND e.tombstoned_at IS NULL AND e.directed_by IS NULL
 AND e.config_ref IS NULL AND e.request_id IS NULL AND e.observation='confirmed'
 AND e.started_at < date_trunc('day',now(),'UTC') + interval '48 hours'
 AND t.active_ms=t.wall_ms AND t.wall_ms_basis='measured' AND t.active_ms_basis='measured'
 AND coalesce(e.data->>'connection','')<>'' AND jsonb_typeof(e.data->'tool')='string'
 AND NOT (e.data ?| ARRAY['transfer','phase','legacySystemRead','usageKey','pipelineRunId'])
 AND num_nonnulls(e.last_seen_at,e.task_id,e.session_id,e.experiment_id,e.variant,e.bot_id,e.profile_id,e.app_id,
   e.pipeline_id,e.step_id,e.account_id,e.model,e.host_id,e.environment_id,e.harness,e.delegation,
   t.connection_cost,t.model,t.tokens_input,t.tokens_output,t.tokens_cache_read,t.tokens_cache_write,t.tokens_reasoning,
   t.cpu_ms,t.peak_memory_bytes,t.api_ms,t.turn_count,t.tool_calls)=0
 AND e.definitions='[]'
 AND NOT EXISTS (SELECT 1 FROM execution p WHERE p.id=e.parent_execution_id)
 AND NOT EXISTS (SELECT 1 FROM execution child WHERE child.parent_execution_id=e.id)
 AND NOT EXISTS (SELECT 1 FROM resource_contribution c WHERE c.execution_id=e.id AND c.included)
-- A small batch: its whole transaction, deletes included, must finish within the statement budget after a restart.
ORDER BY e.seq LIMIT 200 FOR UPDATE OF e,t;

-- name: ToolCallBackfillReceipts :exec
INSERT INTO tool_call_receipt(id,project_id,connection,tool,started_at)
SELECT id,project_id,data->>'connection',data->>'tool',started_at FROM execution WHERE id=ANY(@ids::text[])
ON CONFLICT (id) DO NOTHING;

-- name: ToolCallBackfillDetail :exec
INSERT INTO tool_call_telemetry(id,started_at,project_id,system_actor,parent_execution_id,seq,ended_at,wall_ms,payload)
SELECT e.id,e.started_at,e.project_id,e.system_actor,e.parent_execution_id,e.seq,e.ended_at,t.wall_ms,e.data
FROM execution e JOIN execution_totals t ON t.execution_id=e.id WHERE e.id=ANY(@ids::text[])
ON CONFLICT (started_at,id) DO NOTHING;

-- name: ToolCallBackfillDelete :exec
DELETE FROM execution WHERE id=ANY(@ids::text[]);

-- name: ToolCallBackfillDeleteResourceWork :exec
-- Fence a concurrent replacement before removing the excluded contribution. The source deletion
-- enqueued its own work in this transaction, so no new work is needed for these disappeared leaves.
DELETE FROM resource_work WHERE execution_id=ANY(@ids::text[]);

-- name: ToolCallBackfillDeleteExcludedContributions :exec
DELETE FROM resource_contribution WHERE execution_id=ANY(@ids::text[]) AND NOT included;
