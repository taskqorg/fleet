-- Receipts keep exact budget counts and deduplication after detailed telemetry expires.
CREATE TABLE tool_call_receipt (
 id text PRIMARY KEY,
 project_id text,
 connection text NOT NULL,
 tool text NOT NULL,
 started_at timestamptz NOT NULL
);
CREATE INDEX tool_call_receipt_window ON tool_call_receipt(started_at) INCLUDE (project_id);
CREATE INDEX tool_call_receipt_connection ON tool_call_receipt(connection, started_at DESC, id COLLATE "C" DESC);

CREATE TABLE tool_call_telemetry (
 id text NOT NULL,
 started_at timestamptz NOT NULL,
 project_id text,
 system_actor text NOT NULL,
 parent_execution_id text,
 seq bigint NOT NULL DEFAULT nextval('fleet_seq'),
 ended_at timestamptz NOT NULL,
 wall_ms bigint NOT NULL,
 payload jsonb NOT NULL,
 PRIMARY KEY (started_at,id)
) PARTITION BY RANGE (started_at);
CREATE INDEX tool_call_telemetry_id ON tool_call_telemetry(id);
CREATE INDEX tool_call_telemetry_parent ON tool_call_telemetry(parent_execution_id);
CREATE INDEX tool_call_telemetry_end ON tool_call_telemetry(ended_at);
CREATE INDEX tool_call_telemetry_seq ON tool_call_telemetry(seq);

-- Read-only compatibility for operations that deliberately include system calls.
CREATE VIEW execution_observation WITH (security_invoker = true) AS
SELECT id,kind,state,observation,last_seen_at,project_id,task_id,experiment_id,variant,parent_execution_id,session_id,
 account_id,host_id,environment_id,harness,harness_version,model,config_ref,problem,started_at,ended_at,
 updated_at,delegation,data,seq,request_id,directed_by,wait_reason,definitions,profile_id,profile_revision,
 pipeline_id,pipeline_revision,step_id,tombstoned_at,system_actor,bot_id,app_id,NULL::bigint AS telemetry_wall_ms
FROM execution
UNION ALL
SELECT id,'tool_run','succeeded','confirmed',NULL,project_id,NULL,NULL,NULL,parent_execution_id,NULL,
 NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,started_at,ended_at,ended_at,NULL,payload,seq,NULL,NULL,NULL,
 '[]',NULL,NULL,NULL,NULL,NULL,NULL,system_actor,NULL,NULL,wall_ms
FROM tool_call_telemetry;
