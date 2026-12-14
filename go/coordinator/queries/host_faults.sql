-- Host faults (hostfault.go): a start that failed before the agent ran, kept as an attempt of the run that went on.

-- name: ExecutionHostFaultAttempt :exec
-- The failed start as its own failed execution: the copy keeps the run's record, is marked hostFaultOf and replaced
-- (resumeReplacedBy, so run counts skip it) and holds the failed start's host. The one writer of its state is
-- executionHostFaultAttempt (execution_states.go).
INSERT INTO execution(id,kind,state,observation,last_seen_at,project_id,task_id,experiment_id,variant,
 parent_execution_id,session_id,account_id,host_id,environment_id,harness,harness_version,model,config_ref,problem,started_at,
 ended_at,updated_at,data,directed_by,definitions,profile_id,profile_revision,pipeline_id,pipeline_revision,step_id,
 system_actor,bot_id,app_id,review_task_id,spend_bot_id,seq)
SELECT @attempt_id::text,kind,'failed','confirmed',last_seen_at,project_id,task_id,experiment_id,variant,
 parent_execution_id,session_id,account_id,host_id,environment_id,harness,harness_version,model,config_ref,@problem::text,NULL,
 now(),now(),data||jsonb_build_object('hostFaultOf',id,'hostFaultCause',@cause::text,'resumeReplacedBy',id,'finishedAt',@finished_at::bigint),
 directed_by,definitions,profile_id,profile_revision,pipeline_id,pipeline_revision,step_id,
 system_actor,bot_id,app_id,review_task_id,spend_bot_id,seq FROM execution WHERE id= @execution_id::text;

-- name: HostFaultMoveCommand :exec
UPDATE command SET execution_id= @attempt_id::text WHERE id= @command_id::text;

-- name: HostFaultMoveEvents :exec
-- The failed start's events go with it: the next host numbers its events from the start.
UPDATE event SET execution_id= @attempt_id::text,
 payload=CASE WHEN payload ? 'executionId' THEN jsonb_set(payload,'{executionId}',to_jsonb(@attempt_id::text)) ELSE payload END
WHERE execution_id= @execution_id::text;

-- name: HostFaultRequeued :exec
-- The run takes a new sequence: the attempt keeps the old one, so the run stays the latest of its task and conversation.
UPDATE execution SET problem=NULL,ended_at=NULL,wait_reason=NULL,seq=DEFAULT WHERE id=$1;

-- name: HostFaultMarks :many
-- The hosts the work of a queued execution failed preparing on, with no run started on them since the attempt ended,
-- and the hosts that lost a run of that work (unknown:abandoned, hostLostSeq), with no run started there after the
-- loss that succeeded. A loss mark wins over a preparation mark on the same host.
-- A late receipt of the lost run keeps its mark; only a run
-- started after the loss that succeeds clears it.
WITH marks AS (
 SELECT a.host_id::text AS host, coalesce(a.data->>'hostFaultCause','')::text AS cause, false AS lost, a.ended_at
 FROM execution me JOIN execution a ON a.kind='agent_run' AND a.data ? 'hostFaultOf' AND a.host_id IS NOT NULL AND a.tombstoned_at IS NULL
  AND ((me.task_id IS NOT NULL AND a.task_id=me.task_id) OR (me.task_id IS NULL AND a.session_id=me.session_id))
 WHERE me.id= @execution_id::text AND NOT EXISTS (SELECT 1 FROM execution s WHERE s.host_id=a.host_id AND NOT (s.data ? 'hostFaultOf')
   AND ((s.kind='agent_run' AND s.started_at IS NOT NULL AND EXISTS (SELECT 1 FROM command sc WHERE sc.execution_id=s.id AND sc.kind='start' AND sc.host_id=a.host_id AND sc.seq > (a.data->>'hostFaultSeq')::bigint))
    OR (s.kind='host_job' AND s.state='succeeded' AND s.ended_at > a.ended_at)))
 UNION ALL
 SELECT a.host_id::text, 'lost'::text, true, a.ended_at
 FROM execution me JOIN execution a ON a.kind='agent_run' AND a.data ? 'hostLostSeq' AND a.host_id IS NOT NULL
  AND a.tombstoned_at IS NULL AND a.id<>me.id
  AND ((me.task_id IS NOT NULL AND a.task_id=me.task_id) OR (me.task_id IS NULL AND a.session_id=me.session_id))
 WHERE me.id= @execution_id::text AND NOT EXISTS (SELECT 1 FROM execution s JOIN command sc ON sc.execution_id=s.id AND sc.kind='start'
   AND sc.host_id=a.host_id AND sc.seq > (a.data->>'hostLostSeq')::bigint
  WHERE s.host_id=a.host_id AND s.kind='agent_run' AND s.state='succeeded' AND s.observation='confirmed')
)
SELECT DISTINCT ON (host) host::text AS host, cause::text AS cause, lost::bool AS lost FROM marks ORDER BY host, lost DESC, ended_at DESC;

-- name: HostFaultReplay :one
-- A replayed receipt of a start that a host fault moved to an attempt.
SELECT EXISTS (SELECT 1 FROM command c JOIN execution a ON a.id=c.execution_id
 WHERE c.id = @command_id::text AND c.host_id = @host_id::text AND a.data->>'hostFaultOf' = @execution_id::text)::bool;

-- name: HostFaultMarkSeq :exec
-- The fault's place in the sequence: the run's new sequence, taken in the same transaction. A start counts as later
-- only when its command was created after it.
UPDATE execution SET data = data || jsonb_build_object('hostFaultSeq', (SELECT r.seq FROM execution r WHERE r.id = @execution_id::text))
WHERE id = @attempt_id::text;

-- name: HostLostSeq :one
-- The loss's place in the sequence (hostfault.go): a start counts as later than the loss only when its command was
-- created after it.
SELECT nextval('fleet_seq')::bigint;
