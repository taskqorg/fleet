-- Pipeline runs on the work kit (pipeline_work.go, docs/designs/fleet-standard.md S6): one pipeline_work row per run
-- the kit still has to move; the retry columns are the kit's (work_kit.go).

-- name: PipelineWorkDue :many
SELECT run_id,attempts,next_attempt_at FROM pipeline_work WHERE next_attempt_at<=sqlc.arg(now)::pg_catalog.timestamptz ORDER BY next_attempt_at,run_id LIMIT sqlc.arg(lim);

-- name: PipelineReviewerWaitsDueForWake :many
-- No native execution exists yet. A dispatch wake also makes reviewer preflight due in wake-only mode.
SELECT w.run_id FROM pipeline_work w
JOIN execution e ON e.id=w.run_id WHERE e.kind='pipeline_run' AND e.state='running' AND e.tombstoned_at IS NULL
 AND e.data ? 'reviewWait' AND w.attempts=0 AND w.next_attempt_at>sqlc.arg(now)::pg_catalog.timestamptz;

-- name: PipelineWorkEnsure :execrows
-- A running run has its row; nothing when it has one.
INSERT INTO pipeline_work(run_id) VALUES($1) ON CONFLICT DO NOTHING;

-- name: PipelineWorkDelete :exec
DELETE FROM pipeline_work WHERE run_id=$1;

-- name: PipelineRunningPrimaryTaskRuns :many
SELECT id FROM execution WHERE task_id=$1 AND kind='pipeline_run' AND parent_execution_id IS NULL
 AND experiment_id IS NULL AND state='running' AND tombstoned_at IS NULL;

-- name: PipelinePrimaryTaskForRun :one
SELECT task_id FROM execution WHERE id=$1 AND kind='pipeline_run' AND parent_execution_id IS NULL
 AND experiment_id IS NULL AND task_id IS NOT NULL AND tombstoned_at IS NULL;

-- name: PipelineInputRefAdd :exec
-- A preparing run's input by reference waits on the input-refs queue (pipeline_refs.go).
INSERT INTO pipeline_input_ref(id, run_id, path) VALUES(@id, @run_id, @path) ON CONFLICT (run_id, path) DO NOTHING;

-- name: PipelineInputRefDue :many
SELECT id, attempts FROM pipeline_input_ref WHERE next_attempt_at<=sqlc.arg(now)::pg_catalog.timestamptz ORDER BY next_attempt_at, id LIMIT sqlc.arg(lim);

-- name: PipelineInputRefGet :one
SELECT run_id, path FROM pipeline_input_ref WHERE id=$1;

-- name: PipelineInputRefDone :exec
-- One stored input leaves the queue.
DELETE FROM pipeline_input_ref WHERE id=$1;

-- name: PipelineInputRefLeft :one
-- The run's inputs by reference not stored yet.
SELECT count(*)::bigint FROM pipeline_input_ref WHERE run_id=$1;

-- name: PipelineInputRefDrop :exec
-- A run that ended (a failed input, a cancel) stages nothing more.
DELETE FROM pipeline_input_ref WHERE run_id=$1;

-- name: PipelineRunLock :one
-- The run row, locked for this step's transaction.
SELECT id FROM execution WHERE id=$1 FOR UPDATE;

-- name: PipelineRunOfExecution :one
-- The pipeline run an agent or script step's own execution belongs to; '' for any other execution.
SELECT coalesce(data->>'pipelineRunId','')::text AS run_id FROM execution WHERE id=$1;

-- name: LabWorkDue :many
-- The due experiments, and a running experiment without its row (one set running outside the lab queue), first.
SELECT experiment_id,attempts FROM (
 SELECT e.id AS experiment_id,0 AS attempts,NULL::timestamptz AS due FROM experiment e WHERE e.state='running' AND NOT EXISTS(SELECT 1 FROM lab_work w WHERE w.experiment_id=e.id)
 UNION ALL SELECT experiment_id,attempts,next_attempt_at FROM lab_work WHERE next_attempt_at<=sqlc.arg(now)::pg_catalog.timestamptz) d
ORDER BY due NULLS FIRST,experiment_id LIMIT sqlc.arg(lim);

-- name: LabWorkEnsure :execrows
INSERT INTO lab_work(experiment_id) VALUES($1) ON CONFLICT DO NOTHING;

-- name: LabWorkDelete :exec
DELETE FROM lab_work WHERE experiment_id=$1;

-- name: LabExperimentState :one
SELECT state FROM experiment WHERE id=$1;

-- name: PipelineRevokeRunTokens :execrows
-- Every live call token of a run's steps (rows <run>:step:<i>), for a run that left the queue unread.
UPDATE run_token SET revoked_at=to_timestamp(sqlc.arg(at)::float8/1000), updated_at=now()
WHERE starts_with(execution_id, sqlc.arg(run_id)::text || ':step:') AND revoked_at IS NULL;

-- Pipeline authority (pipelineAuthorityStamp, pipeline_plan.go): the rows a dispatch is stamped with, read FOR SHARE
-- (the ...Share forms) inside a write transaction so they cannot change before the stamp is used.

-- name: PipelineProject :one
SELECT head,access_version FROM definition WHERE kind='project' AND id=$1 AND retired_at IS NULL;

-- name: PipelineProjectShare :one
SELECT head,access_version FROM definition WHERE kind='project' AND id=$1 AND retired_at IS NULL FOR SHARE;

-- name: PipelineProfileLive :one
SELECT id FROM definition WHERE kind='agent' AND id=$1 AND retired_at IS NULL;

-- name: PipelineProfileLiveShare :one
SELECT id FROM definition WHERE kind='agent' AND id=$1 AND retired_at IS NULL FOR SHARE;

-- name: PipelineConnectionGrant :one
-- What a connection grants (its record's holder, access, tools and intake, as connAllowed and the stamp read them).
SELECT coalesce(holder,payload->>'holder','')::text AS holder,coalesce(payload->'access','null')::jsonb AS access,
 coalesce(payload->'tools','null')::jsonb AS tools,coalesce(payload->>'intake','')::text AS intake FROM api_connection WHERE id=$1;

-- name: PipelineConnectionGrantShare :one
SELECT coalesce(holder,payload->>'holder','')::text AS holder,coalesce(payload->'access','null')::jsonb AS access,
 coalesce(payload->'tools','null')::jsonb AS tools,coalesce(payload->>'intake','')::text AS intake FROM api_connection WHERE id=$1 FOR SHARE;

-- name: PipelineHost :one
-- A host's record state (its column unless active, as the record shows it) and holder.
SELECT coalesce(CASE WHEN state<>'active' THEN state ELSE payload->>'state' END,'')::text AS state,coalesce(holder,payload->>'holder','')::text AS holder FROM host WHERE id=$1;

-- name: PipelineHostShare :one
SELECT coalesce(CASE WHEN state<>'active' THEN state ELSE payload->>'state' END,'')::text AS state,coalesce(holder,payload->>'holder','')::text AS holder FROM host WHERE id=$1 FOR SHARE;

-- name: PipelineStoredPlan :one
-- The stored plan of a run row, locked (guardPipelineWrite): whether it is a run record, its plan version, plan entry
-- and definition step counts, revision and definition hash.
SELECT (e.data ? 'pipelineId')::bool AS is_run,(CASE WHEN jsonb_typeof(e.data->'planVersion')='number' THEN e.data->>'planVersion' ELSE '' END)::text AS plan_version,
 (SELECT count(*) FROM pipeline_step s WHERE s.run_id=e.id)::int AS entries,
 (CASE WHEN jsonb_typeof(e.data->'definition'->'steps')='array' THEN jsonb_array_length(e.data->'definition'->'steps') ELSE 0 END)::int AS steps,
 coalesce(p.revision,0)::bigint AS revision,coalesce(p.definition_sha256,'')::text AS definition_sha256
FROM execution e LEFT JOIN pipeline_run p ON p.run_id=e.id WHERE e.id=$1 FOR UPDATE OF e;

-- name: PipelinePlanHeadSet :exec
INSERT INTO pipeline_run(run_id,definition_sha256,revision) VALUES(sqlc.arg(run_id),sqlc.arg(definition_sha256),sqlc.arg(revision))
ON CONFLICT (run_id) DO UPDATE SET definition_sha256=EXCLUDED.definition_sha256,revision=EXCLUDED.revision;

-- name: PipelinePlanStepSet :exec
INSERT INTO pipeline_step(run_id,step_index,step_id,definition_sha256,activation,decision,ref_mode,ref_execution_id,ref_source_run_id,
 ref_source_step_id,ref_source_step_index,ref_source_definition_sha256,ref_source_input_sha256,dispatch_phase,dispatch_claim_id,
 dispatch_owner_boot_id,dispatch_handed_off_at_ms,dispatch_authority_sha256,dispatch_native_execution_id,dispatch_command_id,dispatch_host_id,
 dispatch_settled_at_ms,inputs,problem_code,problem_message)
VALUES(sqlc.arg(run_id),sqlc.arg(step_index),sqlc.arg(step_id),sqlc.arg(definition_sha256),sqlc.arg(activation),sqlc.narg(decision),sqlc.narg(ref_mode),
 sqlc.narg(ref_execution_id),sqlc.narg(ref_source_run_id),sqlc.narg(ref_source_step_id),sqlc.narg(ref_source_step_index),sqlc.narg(ref_source_definition_sha256),
 sqlc.narg(ref_source_input_sha256),sqlc.narg(dispatch_phase),sqlc.narg(dispatch_claim_id),sqlc.narg(dispatch_owner_boot_id),sqlc.narg(dispatch_handed_off_at_ms),
 sqlc.narg(dispatch_authority_sha256),sqlc.narg(dispatch_native_execution_id),sqlc.narg(dispatch_command_id),sqlc.narg(dispatch_host_id),
 sqlc.narg(dispatch_settled_at_ms),sqlc.narg(inputs),sqlc.narg(problem_code),sqlc.narg(problem_message))
ON CONFLICT (run_id,step_index) DO UPDATE SET step_id=EXCLUDED.step_id,definition_sha256=EXCLUDED.definition_sha256,activation=EXCLUDED.activation,
 decision=EXCLUDED.decision,ref_mode=EXCLUDED.ref_mode,ref_execution_id=EXCLUDED.ref_execution_id,ref_source_run_id=EXCLUDED.ref_source_run_id,
 ref_source_step_id=EXCLUDED.ref_source_step_id,ref_source_step_index=EXCLUDED.ref_source_step_index,
 ref_source_definition_sha256=EXCLUDED.ref_source_definition_sha256,ref_source_input_sha256=EXCLUDED.ref_source_input_sha256,
 dispatch_phase=EXCLUDED.dispatch_phase,dispatch_claim_id=EXCLUDED.dispatch_claim_id,dispatch_owner_boot_id=EXCLUDED.dispatch_owner_boot_id,
 dispatch_handed_off_at_ms=EXCLUDED.dispatch_handed_off_at_ms,dispatch_authority_sha256=EXCLUDED.dispatch_authority_sha256,
 dispatch_native_execution_id=EXCLUDED.dispatch_native_execution_id,dispatch_command_id=EXCLUDED.dispatch_command_id,
 dispatch_host_id=EXCLUDED.dispatch_host_id,dispatch_settled_at_ms=EXCLUDED.dispatch_settled_at_ms,inputs=EXCLUDED.inputs,
 problem_code=EXCLUDED.problem_code,problem_message=EXCLUDED.problem_message;

-- name: PipelinePlanStepsTrim :exec
-- A plan has one entry per definition step: none past its last.
DELETE FROM pipeline_step WHERE run_id=sqlc.arg(run_id) AND step_index>=sqlc.arg(entries)::int;

-- name: PipelinePlanHeads :many
SELECT run_id,definition_sha256,revision FROM pipeline_run WHERE run_id=ANY(sqlc.arg(run_ids)::text[]);

-- name: PipelinePlanSteps :many
SELECT * FROM pipeline_step WHERE run_id=ANY(sqlc.arg(run_ids)::text[]) ORDER BY run_id,step_index;

-- name: PipelineExecutionExists :one
SELECT EXISTS(SELECT 1 FROM execution WHERE id=$1)::bool;

-- name: PipelineExecutionDefinitions :one
-- The definition pins of an execution in the run's project.
SELECT definitions FROM execution WHERE id=$1 AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text;

-- name: PipelineHostJob :one
-- A host job's record (as execJSON shows it) and its project.
SELECT (data || jsonb_build_object('state',state,'observation',observation,'lastSeenAt',last_seen_at,'projectId',project_id))::jsonb AS record
FROM execution WHERE id=$1 AND kind='host_job';

-- Pipeline runs and steps (pipelines.go): a run is one execution row of kind pipeline_run (its document in data), each
-- selected step one pipeline_step row <run>:step:<i>; their state moves only through executionTransition.

-- name: PipelineRunUpdate :exec
-- The run row's columns and document.
UPDATE execution SET observation=sqlc.arg(observation)::observation,project_id=sqlc.narg(project_id),started_at=sqlc.narg(started_at),ended_at=sqlc.narg(ended_at),
 data=sqlc.arg(data)::jsonb,
 config_ref=CASE WHEN variant IS NULL THEN sqlc.arg(config_ref)::jsonb ELSE config_ref END,experiment_id=coalesce(experiment_id,sqlc.narg(experiment_id)),variant=coalesce(variant,sqlc.narg(variant)),
 task_id=coalesce(task_id,sqlc.narg(task_id)),bot_id=coalesce(bot_id,sqlc.narg(bot_id)),session_id=coalesce(session_id,sqlc.narg(session_id)),directed_by=coalesce(sqlc.narg(directed_by),directed_by),
 pipeline_id=coalesce(sqlc.narg(pipeline_id),pipeline_id),pipeline_revision=coalesce(sqlc.narg(pipeline_revision),pipeline_revision),
 parent_execution_id=coalesce(parent_execution_id,sqlc.narg(parent_execution_id))
WHERE id=sqlc.arg(id);

-- name: PipelineRunDefinitionsSet :exec
UPDATE execution SET definitions=sqlc.arg(definitions)::jsonb,pipeline_id=coalesce(sqlc.narg(pipeline_id),pipeline_id),pipeline_revision=coalesce(sqlc.narg(pipeline_revision),pipeline_revision)
WHERE id=sqlc.arg(id);

-- name: PipelineStepUpdate :exec
UPDATE execution SET observation=sqlc.arg(observation)::observation,project_id=sqlc.narg(project_id),started_at=sqlc.narg(started_at),ended_at=sqlc.narg(ended_at),data=sqlc.arg(data)::jsonb,
 task_id=coalesce(task_id,sqlc.narg(task_id)),session_id=coalesce(session_id,sqlc.narg(session_id)),directed_by=coalesce(sqlc.narg(directed_by),directed_by),
 experiment_id=sqlc.narg(experiment_id),variant=sqlc.narg(variant),
 pipeline_id=coalesce(sqlc.narg(pipeline_id),pipeline_id),pipeline_revision=coalesce(sqlc.narg(pipeline_revision),pipeline_revision),step_id=coalesce(sqlc.narg(step_id),step_id)
WHERE id=sqlc.arg(id);

-- name: PipelineSteps :many
-- The step rows of selected plan entries: owner run, project, the record's open remainder (as execJSON shows it) and
-- the step facts of its plan entry (migration 81).
SELECT e.id,e.parent_execution_id,e.project_id,(e.data || jsonb_build_object('state',e.state,'observation',e.observation,'lastSeenAt',e.last_seen_at))::jsonb AS record,
 p.native_execution_id,p.arguments,p.output,p.output_artifact_id,p.job_id,p.polls,p.usage,p.error,p.step_problem,p.started_at_ms,p.finished_at_ms,p.duration_ms,
 coalesce(native.data->>'waitDetail','')::text AS placement_wait
FROM execution e LEFT JOIN pipeline_step p ON p.run_id=e.parent_execution_id AND p.ref_mode='fresh' AND p.ref_execution_id=e.id
LEFT JOIN execution native ON native.id=p.native_execution_id AND native.parent_execution_id=e.id
 AND p.dispatch_phase='reserved' AND native.kind='agent_run' AND native.state='preparing' AND native.host_id IS NULL AND native.wait_reason IS NOT NULL
WHERE e.kind='pipeline_step' AND e.id=ANY(sqlc.arg(ids)::text[]);

-- name: PipelineStepRecordSet :exec
-- The step facts of a fresh entry's step record.
UPDATE pipeline_step SET native_execution_id=sqlc.narg(native_execution_id),arguments=sqlc.narg(arguments),output=sqlc.narg(output),
 output_artifact_id=sqlc.narg(output_artifact_id),job_id=sqlc.narg(job_id),polls=sqlc.narg(polls),usage=sqlc.narg(usage),error=sqlc.narg(error),
 step_problem=sqlc.narg(step_problem),started_at_ms=sqlc.narg(started_at_ms),finished_at_ms=sqlc.narg(finished_at_ms),duration_ms=sqlc.narg(duration_ms)
WHERE run_id=sqlc.arg(run_id) AND step_index=sqlc.arg(step_index);

-- name: PipelineStepCalls :many
-- The tool calls of steps, with their connection cost.
SELECT e.parent_execution_id::text AS step,e.id,coalesce(e.data->>'tool','')::text AS tool,coalesce(e.data->>'connection','')::text AS connection,t.connection_cost AS cost,
 coalesce(t.connection_cost_basis,'unavailable')::text AS basis
FROM execution e LEFT JOIN execution_totals t ON t.execution_id=e.id
WHERE e.kind='tool_run' AND e.parent_execution_id=ANY(sqlc.arg(ids)::text[]) ORDER BY e.seq;

-- name: PipelineRun :one
-- A run record (as execJSON shows it); none for a Lab trial row whose run has not started.
SELECT (data || jsonb_build_object('state',state,'observation',observation,'lastSeenAt',last_seen_at))::jsonb AS record
FROM execution WHERE id=$1 AND kind='pipeline_run' AND data ? 'pipelineId';

-- name: PipelineCaller :one
-- The execution a pipeline is started from, with the task of its session.
SELECT e.project_id,coalesce(e.task_id,s.task_id) AS task_id,e.session_id,e.directed_by
FROM execution e LEFT JOIN session s ON s.id=e.session_id WHERE e.id=$1;

-- name: PipelineTaskProject :one
SELECT project_id FROM task WHERE id=$1;

-- name: PipelineProblemSet :exec
UPDATE execution SET problem=sqlc.arg(problem)::text WHERE id=sqlc.arg(id);

-- name: PipelineStoredArtifacts :many
-- The stored artifacts of an execution, in upload order.
SELECT id,name AS path,content_hash AS sha256 FROM artifact WHERE execution_id=$1 AND state='stored' ORDER BY seq;

-- name: PipelinePendingArtifacts :one
SELECT count(*)::int FROM artifact WHERE execution_id=$1 AND state='pending';

-- name: PipelineStepCredits :one
SELECT count(*)::int AS calls,coalesce(sum((t.connection_cost->>'credits')::numeric),0)::float8 AS credits
FROM execution e LEFT JOIN execution_totals t ON t.execution_id=e.id WHERE e.parent_execution_id=$1 AND e.kind='tool_run';

-- name: PipelineJobUsage :one
SELECT (t.connection_cost-'connection')::jsonb AS usage FROM execution e JOIN execution_totals t ON t.execution_id=e.id
WHERE e.kind='tool_run' AND e.data ? 'usageKey' AND e.data->>'usageKey'= @usage_key::text AND t.connection_cost IS NOT NULL ORDER BY e.seq LIMIT 1;

-- name: PipelineOpenJobs :many
-- The open jobs under a step, locked.
SELECT id FROM execution WHERE parent_execution_id=$1 AND state IN ('preparing','running','waiting') ORDER BY id FOR UPDATE;

-- name: PipelineScriptCommand :one
-- A script step's command: its id and host (the column, else the record's).
SELECT id,coalesce(host_id,payload->>'hostId','')::text AS host_id FROM command WHERE execution_id=$1 AND kind='script' ORDER BY seq LIMIT 1;

-- name: PipelineOwnedJobIDs :many
-- Every job id a step owns (a step of a run without its plan rows still holds it in its record).
SELECT job_id::text AS id FROM pipeline_step WHERE job_id IS NOT NULL
UNION ALL SELECT coalesce(data->>'jobId','')::text FROM execution WHERE data ? 'jobId';

-- name: PipelineStepJobSet :exec
UPDATE pipeline_step SET job_id=sqlc.arg(job_id)::text WHERE run_id=sqlc.arg(run_id) AND step_index=sqlc.arg(step_index);

-- name: PipelineQuestion :one
-- What an answered question's after-effects read (labAnswerAfter, budgetAnswerAfter).
SELECT id,kind::text AS kind,answer,answered_by,options,data FROM question WHERE id=$1;

-- name: PipelineExecutionPins :one
SELECT definitions FROM execution WHERE id=$1;

-- name: PipelineRunsByRequest :many
-- The runs of one request of a pipeline file (a repeated create answers its run), in order.
SELECT (data || jsonb_build_object('state',state,'observation',observation,'lastSeenAt',last_seen_at))::jsonb AS record
FROM execution WHERE kind='pipeline_run' AND data ? 'pipelineId' AND data->>'requestId'=sqlc.arg(request_id)::text AND data->>'pipeline'=sqlc.arg(pipeline)::text ORDER BY seq;

-- name: PipelineRunsByProjectRequest :many
SELECT (e.data || jsonb_build_object('state',e.state,'observation',e.observation,'lastSeenAt',e.last_seen_at))::jsonb AS record
FROM pipeline_request_lookup r JOIN execution e ON e.id=r.run_id
WHERE e.data->>'projectId'=sqlc.arg(project_id)::text AND r.request_id=sqlc.arg(request_id)::text
ORDER BY e.seq;

-- name: PipelineRunIDsForRecovery :many
-- Resolve only this caller's committed pipeline_run invocation. Two matches are enough to detect ambiguity.
SELECT id FROM execution
WHERE kind='pipeline_run' AND data ? 'pipelineId' AND project_id=sqlc.arg(project_id)::text
 AND data->>'invocation'='pipeline' AND data->>'requestId'=sqlc.arg(request_id)::text
 AND data->'requestedBy' @> sqlc.arg(requested_by)::jsonb
LIMIT 2;

-- name: PipelineRunsByRerun :many
SELECT (data || jsonb_build_object('state',state,'observation',observation,'lastSeenAt',last_seen_at))::jsonb AS record
FROM execution WHERE kind='pipeline_run' AND data ? 'pipelineId' AND data->>'requestId'=sqlc.arg(request_id)::text AND data->>'rerunOf'=sqlc.arg(rerun_of)::text ORDER BY seq;

-- name: PipelineWaitingScriptsDueForWake :many
SELECT w.run_id FROM pipeline_work w
WHERE w.attempts=0 AND w.next_attempt_at>now()
 AND EXISTS (SELECT 1 FROM execution e WHERE e.parent_execution_id=w.run_id
   AND e.kind='pipeline_step' AND e.state='preparing' AND e.data ? 'placementWait')
ORDER BY w.run_id;

-- name: PipelinePaidCapInsert :exec
INSERT INTO pipeline_paid_cap (
  run_id, project_id, request_id, currency, cap_micros, reserved_micros, status, reconcile_reason, price_ids
) VALUES (
  @run_id, @project_id, @request_id, @currency, @cap_micros, @reserved_micros, 'reserved', sqlc.narg(reconcile_reason), @price_ids::jsonb
);

-- name: PipelinePaidCapGet :one
SELECT run_id, project_id, request_id, currency, cap_micros, reserved_micros, actual_micros, known_min_micros, status, reconcile_reason, price_ids, created_at, updated_at, finalized_at
FROM pipeline_paid_cap WHERE run_id = @run_id;

-- name: PipelinePaidCapReconcile :exec
UPDATE pipeline_paid_cap
SET reserved_micros = @reserved_micros,
    actual_micros = sqlc.narg(actual_micros),
    known_min_micros = @known_min_micros,
    status = @status,
    reconcile_reason = sqlc.narg(reconcile_reason),
    updated_at = now(),
    finalized_at = CASE WHEN @status = 'finalized' THEN coalesce(finalized_at, now()) ELSE NULL END
WHERE run_id = @run_id;

-- name: PipelinePaidCapPriceLookup :one
SELECT id, subject, unit, price::text AS price, currency, source, observed_at, effective_from
FROM price_entry
WHERE subject = @subject AND unit = @unit AND effective_from <= @at::pg_catalog.timestamptz
ORDER BY effective_from DESC, seq DESC
LIMIT 1;

-- name: PipelinePaidCapRunOfStep :one
SELECT c.run_id
FROM execution s
JOIN pipeline_paid_cap c ON c.run_id = s.parent_execution_id
WHERE s.id = @step_execution_id AND s.kind = 'pipeline_step';

-- name: PipelinePaidCapSpendRows :many
-- Authoritative spend rows for all tool_run leaves of a pipeline run's steps.
WITH leaves AS (
  SELECT e.id, coalesce(e.parent_execution_id, '')::text AS step_execution_id, e.state::text AS state, e.observation::text AS observation,
    e.started_at, coalesce(e.data->>'connection', '')::text AS connection, coalesce(e.data->>'tool', '')::text AS tool,
    coalesce(e.data->>'outcome', '')::text AS call_outcome,
    t.connection_cost, t.model, t.tokens_input, t.tokens_output, t.tokens_cache_read, t.tokens_cache_write, t.tokens_long,
    (nullif(coalesce(t.model, e.model), '') IS NOT NULL) AS by_tokens,
    fleet_free_call(e.kind::text, e.data, t.connection_cost) AS free_call,
    coalesce(e.data->>'connection', '') || '/' || coalesce(e.data->>'tool', '') AS conn_subject,
    nullif(t.connection_cost->>'unit', '') AS conn_unit,
    CASE WHEN t.connection_cost IS NOT NULL AND t.connection_cost_basis = 'measured' THEN
      CASE
        WHEN nullif(t.connection_cost->>'currency', '') ~ '^[A-Z]{3}$'
         AND coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
         THEN t.connection_cost->>'currency'
        WHEN nullif(t.connection_cost->>'unit', '') ~ '^[A-Z]{3}$'
         AND coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
         THEN t.connection_cost->>'unit'
      END
    END AS direct_currency,
    CASE WHEN t.connection_cost IS NOT NULL AND t.connection_cost_basis = 'measured' THEN
      CASE
        WHEN nullif(t.connection_cost->>'currency', '') ~ '^[A-Z]{3}$'
         AND coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
         THEN coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency'))::numeric
        WHEN nullif(t.connection_cost->>'unit', '') ~ '^[A-Z]{3}$'
         AND coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit')) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
         THEN coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit'))::numeric
      END
    END AS direct_amount,
    CASE
      WHEN t.connection_cost IS NOT NULL AND coalesce(t.connection_cost->>'amount', CASE WHEN nullif(t.connection_cost->>'unit', '') IS NOT NULL THEN t.connection_cost->>(t.connection_cost->>'unit') END) ~ '^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$'
      THEN coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit'))::numeric
    END AS conn_amount
  FROM execution s
  JOIN execution e ON e.parent_execution_id = s.id AND e.kind = 'tool_run'
  LEFT JOIN execution_totals t ON t.execution_id = e.id
  WHERE s.parent_execution_id = @run_id::text AND s.kind = 'pipeline_step'
)
SELECT l.id, l.step_execution_id, l.state, l.observation, l.connection, l.tool, l.call_outcome, l.free_call,
  coalesce(ci.currency, '')::text AS currency,
  coalesce(ci.cost_basis, '')::text AS cost_basis,
  coalesce(ci.amount::text, '')::text AS amount,
  coalesce(ci.unpriced, 0)::bigint AS unpriced
FROM leaves l
LEFT JOIN LATERAL fleet_spend_items('tool_run', l.by_tokens, l.free_call, false, l.direct_currency, l.direct_amount,
  l.conn_subject, l.conn_unit, l.conn_amount, (l.connection_cost IS NOT NULL), coalesce(l.model, ''),
  coalesce(l.started_at, now()), l.tokens_input, l.tokens_output, l.tokens_cache_read, l.tokens_cache_write, l.tokens_long) ci ON true
ORDER BY l.id, cost_basis, currency;
