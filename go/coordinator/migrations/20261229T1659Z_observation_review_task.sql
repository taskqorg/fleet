-- analytics_query with system calls reads review_task_id through this view, which was made before that column (20261211T1333Z).
CREATE OR REPLACE VIEW execution_observation WITH (security_invoker = true) AS
SELECT id,kind,state,observation,last_seen_at,project_id,task_id,experiment_id,variant,parent_execution_id,session_id,
 account_id,host_id,environment_id,harness,harness_version,model,config_ref,problem,started_at,ended_at,
 updated_at,delegation,data,seq,request_id,directed_by,wait_reason,definitions,profile_id,profile_revision,
 pipeline_id,pipeline_revision,step_id,tombstoned_at,system_actor,bot_id,app_id,NULL::bigint AS telemetry_wall_ms,review_task_id
FROM execution
UNION ALL
SELECT id,'tool_run','succeeded','confirmed',NULL,project_id,NULL,NULL,NULL,parent_execution_id,NULL,
 NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,started_at,ended_at,ended_at,NULL,payload,seq,NULL,NULL,NULL,
 '[]',NULL,NULL,NULL,NULL,NULL,NULL,system_actor,NULL,NULL,wall_ms,NULL
FROM tool_call_telemetry;
