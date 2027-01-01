-- Tasks, their questions and acceptance (tasks.go), owner problems (problems.go) and execution trace origins
-- (execution_trace.go). tasks.go alone writes task.state (taskTransition); problems.go alone writes problem rows.

-- name: TaskGet :one
SELECT * FROM task WHERE id=$1;

-- name: TaskNotFoundDiag :one
-- Diagnostic visibility lookup for a task row after a 404 (called only with widened scope and fleet.deleted=on).
SELECT
  coalesce(project_id, '')::text AS project_id,
  (tombstoned_at IS NOT NULL)::boolean AS tombstoned,
  (project_id IS NOT NULL AND project_id = ANY (fleet_deleted_projects()))::boolean AS project_deleted
FROM task
WHERE id = $1;

-- name: TaskStateForShare :one
-- The task's state, held against a concurrent cancellation until the caller commits.
SELECT state FROM task WHERE id=$1 FOR SHARE;

-- name: TaskHasOpenBlockingQuestion :one
-- An open question that blocks work (question_blocks_work) is the wait reason "question". An open acceptance offer holds
-- work too, but its task already waits for acceptance, which this reason must not replace.
SELECT EXISTS (SELECT 1 FROM question WHERE task_id=$1 AND state='open' AND kind <> 'acceptance' AND question_blocks_work(holds_work, question.id, task_id, data))::boolean;

-- name: TaskHasOpenBlockingQuestionExcept :one
SELECT EXISTS (SELECT 1 FROM question WHERE task_id=$1 AND state='open' AND question.id <> $2 AND kind <> 'acceptance' AND question_blocks_work(holds_work, question.id, task_id, data))::boolean;

-- name: TaskHasOpenDependency :one
SELECT EXISTS (SELECT 1 FROM task_dependency d LEFT JOIN task t ON t.id=d.depends_on_task_id WHERE d.task_id=$1 AND d.kind='blocks' AND NOT task_result_ready(d.depends_on_task_id))::boolean;

-- name: TaskHasStartedExecution :one
SELECT EXISTS (SELECT 1 FROM execution WHERE task_id=$1 AND state<>'preparing')::boolean;

-- name: TaskNeverRan :one
-- A task that never ran (T-FLT-1125): no session of its own, no execution linked to it directly and none as its
-- delivery verification run.
SELECT (NOT EXISTS (SELECT 1 FROM session WHERE task_id=sqlc.arg(task_id)::text)
 AND NOT EXISTS (SELECT 1 FROM execution WHERE task_id=sqlc.arg(task_id)::text)
 AND NOT EXISTS (SELECT 1 FROM task_delivery_verification WHERE task_id=sqlc.arg(task_id)::text))::boolean AS never_ran;

-- name: TaskSetState :execrows
-- A wait that ends here stays in the recovery deadline (task_recovery_deadline).
WITH waited AS (
 UPDATE task_recovery r SET deadline=task_recovery_deadline(r),clock_at=now() WHERE r.task_id=sqlc.arg(id) AND task_recovery_deadline(r)<>r.deadline
)
UPDATE task SET state= @state,wait_reason=sqlc.narg(wait_reason),state_before_pause=sqlc.narg(state_before_pause),
 pause_reason=sqlc.narg(pause_reason),held_by=sqlc.narg(held_by),held_by_name=sqlc.narg(held_by_name),hold_reason=sqlc.narg(hold_reason),updated_at=now() WHERE id= @id AND state = sqlc.arg(from_state)::task_state;

-- name: TaskCancelLinkedExecutions :many
-- The open runs of a task (its own, those of its sessions, delegated children and pipeline steps of its runs), runs
-- first, locked.
-- Keep each link in a separate branch so this lookup can use task, session and live-run indexes under GLOBAL
-- and DISPATCH (FLT-114 A11).
-- task_id is asked again beside the lock, so a delegated child or pipeline step that another transaction bound to a task
-- while this one waited for its row stays out.
WITH roots AS (
 SELECT r.id,r.kind FROM execution r WHERE r.task_id= sqlc.narg(task_id)
 UNION ALL
 SELECT r.id,r.kind FROM session s JOIN execution r ON r.session_id=s.id
 WHERE s.task_id= sqlc.narg(task_id) AND r.task_id IS NULL
), live_pipeline_children AS MATERIALIZED (
 -- The JSON pipeline binding cannot drive an index under RLS. Walk the live index first.
 SELECT e.id,e.data->>'pipelineRunId' AS pipeline_run_id FROM execution e
 WHERE e.task_id IS NULL AND e.state IN ('preparing','running','waiting')
 ORDER BY e.seq
), linked AS MATERIALIZED (
 SELECT l.id,bool_or(l.root) AS root FROM (
  SELECT r.id,true AS root FROM roots r
  UNION ALL
  SELECT e.id,false FROM roots r JOIN execution e ON e.parent_execution_id=r.id
  WHERE e.task_id IS NULL AND e.delegation IS NOT NULL
  UNION ALL
  SELECT e.id,false FROM live_pipeline_children e WHERE EXISTS (SELECT 1 FROM roots r WHERE r.kind='pipeline_run')
   AND e.pipeline_run_id IN (SELECT r.id FROM roots r WHERE r.kind='pipeline_run')
 ) l GROUP BY l.id
)
SELECT e.id,e.kind FROM linked l JOIN execution e ON e.id=l.id
WHERE (l.root OR e.task_id IS NULL)
AND e.state IN ('preparing','running','waiting')
AND NOT (e.data ? 'receiptHistoryOnly')
AND e.kind IN ('pipeline_run','agent_run','host_job')
 AND NOT (sqlc.narg(idle_before)::timestamptz IS NOT NULL AND e.task_id IS NOT DISTINCT FROM sqlc.narg(task_id)
  AND e.state='preparing' AND e.host_id IS NULL AND e.wait_reason IS NOT DISTINCT FROM 'permission'
  AND e.updated_at<=sqlc.narg(idle_before)::timestamptz)
ORDER BY (e.kind='pipeline_run') DESC,e.seq FOR UPDATE OF e;

-- name: TaskHasActiveLinkedExecutions :one
SELECT task_has_active_linked_executions(sqlc.narg(task_id)::text)::boolean;

-- name: TaskActiveLinkedExecutionCount :one
-- Keep the linked execution scope in sync with TaskCancelLinkedExecutions.
-- Split the disjoint roots so PostgreSQL can use task and session indexes without scanning unrelated taskless executions.
-- The live executions are read in seq order (walkingIndex), so execution_active_seq serves them: the statistics of state
-- often hold no live value, and the planner then read every execution.
WITH live AS MATERIALIZED (
 SELECT e.id,e.task_id,e.parent_execution_id,e.delegation IS NOT NULL AS delegated,e.data->>'pipelineRunId' AS pipeline_run_id
 FROM execution e
 WHERE e.state IN ('preparing','running','waiting')
 AND NOT (e.data ? 'receiptHistoryOnly')
 AND e.kind IN ('pipeline_run','agent_run','host_job')
 ORDER BY e.seq
), roots AS (
 SELECT r.id,r.kind FROM execution r WHERE r.task_id= @task_id
 UNION ALL
 SELECT r.id,r.kind FROM session s JOIN execution r ON r.session_id=s.id
 WHERE s.task_id= @task_id AND r.task_id IS NULL
)
SELECT count(*) FROM live e
WHERE e.id IN (SELECT id FROM roots) OR (e.task_id IS NULL AND (
 (e.delegated AND e.parent_execution_id IN (SELECT id FROM roots)) OR
 e.pipeline_run_id IN (SELECT id FROM roots WHERE kind='pipeline_run')
));

-- name: TaskPausedRunStopCounts :one
WITH targets AS (
 SELECT e.state, e.observation, e.data->'taskStopReceipt'->>'status' AS host_receipt
 FROM audit_log a
 CROSS JOIN LATERAL jsonb_array_elements_text(a.value) run(id)
 LEFT JOIN execution e ON e.id=run.id
 WHERE a.target='task:'||sqlc.arg(task_id)::text AND a.field='paused_run_stop'
)
SELECT count(*) AS total,
 -- A provisional terminal state does not replace the active observation retained by the audited request.
 count(*) FILTER (WHERE host_receipt IS NULL AND (observation IS DISTINCT FROM 'confirmed' OR state IN ('preparing','running','waiting'))) AS active,
 count(*) FILTER (WHERE host_receipt = 'stopped' OR (host_receipt IS NULL AND state = 'cancelled' AND observation = 'confirmed')) AS stopped,
 count(*) FILTER (WHERE host_receipt IS NULL AND observation IS DISTINCT FROM 'confirmed') AS unconfirmed
FROM targets;

-- name: TaskCancelQueuedMessages :exec
UPDATE queued_message m SET state='cancelled',updated_at=now()
WHERE m.state IN ('queued','steering') AND m.tombstoned_at IS NULL
AND (m.task_id= @task_id OR (m.task_id IS NULL AND EXISTS (SELECT 1 FROM session s WHERE s.id=m.session_id AND s.task_id= @task_id)));

-- name: TaskDeleteTriggers :exec
DELETE FROM trigger t USING session s WHERE s.id=t.session_id AND s.task_id=$1;

-- name: TaskSetDirector :exec
UPDATE task SET directed_by= @directed_by,taken_from=sqlc.narg(taken_from),updated_at=now() WHERE id= @id;

-- name: TaskExecutionLink :one
-- The task, project and session of an execution.
SELECT task_id,project_id,session_id FROM execution WHERE id=$1;

-- name: TaskQuestionInsert :exec
INSERT INTO question(id,kind,project_id,task_id,execution_id,session_id,text,options,asked_by,asked_at,request_id,data,addressed_to)
VALUES( @id, @kind,sqlc.narg(project_id),sqlc.narg(task_id),sqlc.narg(execution_id),sqlc.narg(session_id), @text,sqlc.narg(options),
 sqlc.narg(asked_by),coalesce(sqlc.narg(asked_at)::timestamptz,now()),sqlc.narg(request_id), @data, sqlc.narg(addressed_to));

-- name: TaskOpenAcceptances :many
SELECT id,execution_id,asked_by,data FROM question WHERE task_id=$1 AND kind='acceptance' AND state='open'
 AND NOT task_recovery_offer_retired(id);

-- name: TaskUnsupportedAcceptanceOffers :many
-- Open offers from the retired recovery fallback or work outside TaskAcceptanceExecution.
SELECT q.id,q.project_id,(CASE WHEN task_recovery_offer_retired(q.id)
 THEN 'The automatic recovery offer needs a successful work report.'
 ELSE 'The offered execution was ancillary to the task result.' END)::text AS reason
FROM question q JOIN execution x ON x.id=q.execution_id
WHERE q.task_id=$1 AND q.kind='acceptance' AND q.state='open'
 AND (task_recovery_offer_retired(q.id) OR NOT (x.kind NOT IN ('pipeline_step','child_agent','tool_run') AND (x.parent_execution_id IS NULL OR (x.kind='agent_run' AND x.delegation IS NULL AND EXISTS (
  SELECT 1 FROM execution up WHERE up.id=x.parent_execution_id AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM x.task_id)))));

-- name: TaskPendingWork :one
-- One EXISTS per way a run belongs to the task, each reached from the task through an index. Under row security the
-- enum state and kind conditions are not leakproof, so one EXISTS joining these ways with OR read every run in a
-- sequential scan (3.8 s on production, 2026-12-12, under the GLOBAL write lock; 5 ms this way).
SELECT CASE WHEN (
 EXISTS (SELECT 1 FROM execution x WHERE x.task_id= @task_id
  AND x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
  AND x.state IN ('preparing','running','waiting') AND NOT (x.data ? 'receiptHistoryOnly'))
 OR EXISTS (SELECT 1 FROM session s JOIN execution x ON x.session_id=s.id
  WHERE s.task_id= @task_id AND x.task_id IS NULL
  AND x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
  AND x.state IN ('preparing','running','waiting') AND NOT (x.data ? 'receiptHistoryOnly'))
 -- A helper conversation a task run started is the task's open handoff while it is preparing, running or waiting,
 -- however long a passing placement wait lasts. Only a run held by a defect-class placement cause (dispatch.go
 -- placementDefectWait) stops holding back the offer: it needs a fix, not time.
 OR EXISTS (SELECT 1 FROM execution p JOIN session s ON s.created_by_execution_id=p.id JOIN execution x ON x.session_id=s.id
  WHERE p.task_id= @task_id AND x.task_id IS NULL
  AND NOT (x.state='preparing' AND x.wait_reason IS NOT NULL AND coalesce((x.data->>'placementDefect')::boolean, false))
  AND x.kind NOT IN ('child_agent','tool_run') AND x.tombstoned_at IS NULL
  AND x.state IN ('preparing','running','waiting') AND NOT (x.data ? 'receiptHistoryOnly'))
 OR EXISTS (SELECT 1 FROM queued_message qm JOIN session ss ON ss.id=qm.session_id
 WHERE qm.state IN ('queued','steering') AND qm.tombstoned_at IS NULL
  AND (qm.task_id= @task_id OR ss.task_id= @task_id OR ss.payload->>'deliveryId'= @task_id))
 OR (sqlc.arg(include_replies)::boolean AND EXISTS (SELECT 1 FROM task_wake w WHERE w.kind='reply' AND w.disposition IS NULL AND w.task_id= @task_id))
) THEN true
 WHEN sqlc.arg(include_linked)::boolean THEN task_has_active_linked_executions(@task_id)
 ELSE false END::boolean;

-- name: TaskIdle :one
-- A task with no open question or rejection of its latest primary run.
-- The caller has already checked for pending work.
SELECT t.id,t.title,t.project_id,coalesce(l.id,'')::text AS latest_id,coalesce(l.state::text,'')::text AS latest,l.session_id AS latest_session
FROM task t LEFT JOIN LATERAL (SELECT x.id, x.state, x.session_id FROM execution x
 WHERE x.task_id=t.id AND x.kind NOT IN ('pipeline_step','child_agent','tool_run') AND x.tombstoned_at IS NULL
 AND task_primary_attempt(x) ORDER BY x.seq DESC LIMIT 1) l ON true
WHERE t.id=$1 AND (t.state='in_progress' OR (t.state='waiting' AND t.wait_reason IN ('awaiting result','awaiting recovery','delivered')))
AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open'
 AND (qq.kind='acceptance' OR qq.class <> 'information' OR qq.addressed_to LIKE 'bot:%'))
AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.kind='acceptance'
 AND qq.state='answered' AND qq.answer='rejected' AND qq.execution_id IS NOT DISTINCT FROM l.id);

-- name: TaskStartupSettlementIDs :many
SELECT t.id FROM task t WHERE t.state IN ('in_progress','waiting') OR EXISTS (
 SELECT 1 FROM question q WHERE q.task_id=t.id AND q.state='open'
  AND task_recovery_question_cause(q.kind::text,q.asked_by,q.data) IS NOT NULL
)
ORDER BY t.created_at,t.id;

-- name: TaskIdleDecisions :one
SELECT coalesce(array_agg(id),'{}')::text[] FROM question WHERE task_id=$1 AND state='open'
 AND kind='operator_decision' AND asked_by='fleet' AND data->>'idle'='true';

-- name: TaskPipelineRerunIdleDecisions :many
-- An authorized rerun replaces the failure choice for its source run only.
SELECT id FROM question WHERE task_id= @task_id AND execution_id= @execution_id AND state='open'
 AND kind='operator_decision' AND asked_by='fleet' AND data->>'idle'='true' AND NOT (data ? 'taskRecovery');

-- name: TaskAcceptanceExecution :one
-- The task's latest primary run; with earlier, its latest run with a confirmed success. For acceptance, a run that
-- never started ranks after every other run: it is not the latest work.
-- Primary task work has no parent, or is an agent run whose parent agent run is not work of the same task:
-- the director that started the worker (session_start with the task) from its own conversation.
-- A run parented inside the task, a delegation, a pipeline's child and a step stay ancillary.
SELECT id,kind,state,observation,problem,session_id,started_at,ended_at,directed_by,project_id,coalesce(profile_id,data->'agentConfig'->>'id','')::text AS profile_id,coalesce(data->>'automaticStop','')::text AS automatic_stop,coalesce(data->'report'->>'outcome','')::text AS outcome,
 execution_never_started(x)::boolean AS never_started FROM execution x
 WHERE x.task_id= @task_id AND x.kind NOT IN ('pipeline_step','child_agent','tool_run') AND x.tombstoned_at IS NULL
 AND (sqlc.narg(execution_id)::text IS NULL OR x.id = sqlc.narg(execution_id))
 AND (sqlc.narg(session_id)::text IS NULL OR x.session_id = sqlc.narg(session_id))
 AND task_primary_attempt(x)
 AND (NOT sqlc.arg(implementation_report)::bool OR (
  x.kind='agent_run' AND (
   x.data->'report'->>'outcome'='failed'
   OR (x.state='succeeded' AND x.observation='confirmed' AND x.data->'report'->>'outcome'='succeeded')
  )
  AND NOT EXISTS (SELECT 1 FROM task_delivery_verification v WHERE v.execution_id=x.id)
 ))
 AND (NOT @earlier::boolean OR (state='succeeded' AND observation='confirmed'
 AND coalesce(data->'report'->>'outcome',CASE WHEN kind='agent_run' THEN '' ELSE 'succeeded' END)='succeeded'))
 AND x.id<>ALL(coalesce(@without::text[],'{}'))
ORDER BY (@acceptance::boolean AND execution_never_started(x)),seq DESC LIMIT 1;

-- name: TaskLastStartedTurn :one
SELECT id FROM execution
WHERE task_id = @task_id AND session_id = @session_id AND kind = 'agent_run'
 AND started_at IS NOT NULL AND tombstoned_at IS NULL AND task_primary_attempt(execution)
ORDER BY started_at DESC, seq DESC LIMIT 1;

-- name: TaskConversationTurns :many
-- The task's confirmed successful agent runs of one conversation that did not report failure, newest first.
SELECT x.id FROM execution x
WHERE x.task_id = @task_id AND x.session_id = @session_id AND x.kind = 'agent_run' AND x.tombstoned_at IS NULL
 AND task_primary_attempt(x) AND x.state = 'succeeded' AND x.observation = 'confirmed'
 AND coalesce(x.data->'report'->>'outcome', '') <> 'failed'
ORDER BY x.seq DESC;

-- name: TaskLatestSucceededReportSummary :one
-- The summary of the task's latest primary agent run with a confirmed succeeded work report, admitted verification
-- runs included: the experiment verdict reads it (docs/contracts/task-lifecycle.md).
SELECT coalesce(data->'report'->>'summary', '')::text FROM execution x
WHERE x.task_id = @task_id AND x.kind = 'agent_run' AND x.tombstoned_at IS NULL AND task_primary_attempt(x)
 AND x.state = 'succeeded' AND x.observation = 'confirmed' AND x.data->'report'->>'outcome' = 'succeeded'
ORDER BY x.seq DESC LIMIT 1;

-- name: TaskReportedRequirements :many
-- The requirement accounts of the task's succeeded work reports, oldest first: a later entry of a row replaces an
-- earlier one. up_to names the accepted run: a later attempt says nothing about what was accepted.
SELECT id, (data->'report'->'requirements')::jsonb AS requirements FROM execution
WHERE task_id = @task_id::text AND kind = 'agent_run' AND tombstoned_at IS NULL AND data->'report'->>'outcome' = 'succeeded'
 AND (@up_to::text = '' OR seq <= coalesce((SELECT a.seq FROM execution a WHERE a.id = @up_to::text), seq))
 AND jsonb_typeof(data->'report'->'requirements') = 'array'
ORDER BY seq;

-- name: TaskResultReportSummary :one
SELECT coalesce(data->'report'->>'summary', '')::text FROM execution
WHERE id = @execution_id AND task_id = @task_id AND tombstoned_at IS NULL;

-- name: TaskPipelineResultArtifact :one
-- Recheck the canonical binding retained by bindPipelineResult against the final selected step and its stored output.
SELECT sqlc.embed(a)
FROM execution r
JOIN LATERAL (SELECT p.* FROM pipeline_step p WHERE p.run_id=r.id ORDER BY p.step_index DESC LIMIT 1) final ON true
JOIN execution producer ON producer.id=final.ref_execution_id AND producer.parent_execution_id=final.ref_source_run_id
JOIN pipeline_step source ON source.run_id=producer.parent_execution_id AND source.step_index=final.ref_source_step_index
 AND source.activation='selected' AND source.ref_mode='fresh' AND source.ref_execution_id=producer.id
 AND source.step_id=final.step_id AND source.step_id=final.ref_source_step_id AND producer.step_id=source.step_id
 AND source.ref_source_definition_sha256=final.ref_source_definition_sha256
JOIN artifact a ON a.id=source.output_artifact_id AND a.execution_id=producer.id
WHERE r.id=$1 AND r.kind='pipeline_run' AND r.parent_execution_id IS NULL
 AND final.activation='selected' AND final.step_id=r.data->'canonicalResult'->>'stepId'
 AND producer.id=r.data->'canonicalResult'->>'producerExecutionId'
 AND producer.kind='pipeline_step' AND producer.state='succeeded' AND producer.observation='confirmed'
 AND producer.tombstoned_at IS NULL AND producer.project_id IS NOT DISTINCT FROM r.project_id
 AND producer.task_id=r.task_id
 AND a.id=r.data->'canonicalResult'->'artifact'->>'artifactId'
 AND a.content_hash=r.data->'canonicalResult'->'artifact'->>'sha256'
 AND a.project_id IS NOT DISTINCT FROM r.project_id AND (a.task_id IS NULL OR a.task_id=r.task_id)
 AND a.name='output.json' AND a.state='stored' AND a.role='original' AND a.tombstoned_at IS NULL
 AND EXISTS (SELECT 1 FROM artifact_copy c WHERE c.artifact_id=a.id AND c.state='verified' AND c.verified_at IS NOT NULL);

-- name: TaskAcceptanceArtifacts :many
-- The primary execution's stored originals offered for acceptance.
SELECT coalesce(legacy_id,id)::text AS id FROM artifact
WHERE state='stored' AND role='original' AND name NOT LIKE 'mcp-lifecycle-%' AND tombstoned_at IS NULL
 AND execution_id= @execution_id AND (task_id IS NULL OR task_id= @task_id)
ORDER BY seq;

-- name: TaskEarlierArtifactRefusals :many
-- A refused required reservation can have no artifact row at all. A later save of the name, in the same run or
-- another primary run of the task, supplies it.
SELECT DISTINCT coalesce(refused->>'name','')::text AS name,
 coalesce(prior.data->'requiredArtifacts' ? (refused->>'name'),false)::boolean AS declared
 FROM execution current_run
 JOIN execution prior ON prior.task_id=current_run.task_id AND prior.seq<current_run.seq
  AND prior.project_id IS NOT DISTINCT FROM current_run.project_id
 CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(prior.data->'refusedArtifacts')='array'
  THEN prior.data->'refusedArtifacts' ELSE '[]'::jsonb END) AS refused
 WHERE current_run.id= @execution_id AND current_run.task_id= @task_id
  AND prior.kind='agent_run' AND prior.delegation IS NULL AND prior.tombstoned_at IS NULL
  AND (prior.parent_execution_id IS NULL OR EXISTS (
   SELECT 1 FROM execution up WHERE up.id=prior.parent_execution_id
    AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM prior.task_id))
  AND refused->>'name' IS NOT NULL
  AND NOT EXISTS (
   SELECT 1 FROM artifact a JOIN execution saved ON saved.id=a.execution_id
   WHERE saved.task_id=prior.task_id AND saved.project_id IS NOT DISTINCT FROM prior.project_id
    AND saved.tombstoned_at IS NULL AND (saved.id=prior.id OR task_primary_attempt(saved)) AND a.name=refused->>'name'
    AND a.role='original' AND a.state='stored' AND a.deleted_at IS NULL AND a.tombstoned_at IS NULL
    AND a.created_at>(refused->>'at')::timestamptz);

-- name: TaskHasEarlierRequiredOriginal :one
-- A required deliverable on earlier primary work cannot be silently dropped by a follow-up.
SELECT EXISTS (
 SELECT 1 FROM execution current_run
 JOIN execution prior ON prior.task_id=current_run.task_id AND prior.seq<current_run.seq
  AND prior.project_id IS NOT DISTINCT FROM current_run.project_id
 JOIN artifact a ON a.execution_id=prior.id AND (a.task_id IS NULL OR a.task_id=prior.task_id)
  AND a.project_id IS NOT DISTINCT FROM prior.project_id
 WHERE current_run.id= @execution_id AND current_run.task_id= @task_id
  AND prior.kind='agent_run' AND prior.delegation IS NULL AND prior.tombstoned_at IS NULL
  AND prior.state='succeeded' AND prior.observation='confirmed'
  AND prior.data->'report'->>'outcome' IS DISTINCT FROM 'failed'
  AND (prior.parent_execution_id IS NULL OR EXISTS (
   SELECT 1 FROM execution up WHERE up.id=prior.parent_execution_id
    AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM prior.task_id))
  AND a.required AND a.role='original' AND a.state='stored' AND a.name NOT LIKE 'mcp-lifecycle-%'
  AND a.deleted_at IS NULL AND a.tombstoned_at IS NULL
)::boolean;

-- name: TaskEarlierRequiredOriginals :many
-- Earlier confirmed primary runs' stored required originals for this task, newest first.
WITH task_execs AS MATERIALIZED (
 SELECT id, seq FROM execution
 WHERE (task_id = @task_id OR session_id = (SELECT session_id FROM execution WHERE id = @execution_id))
  AND tombstoned_at IS NULL
),
pubs AS MATERIALIZED (
 SELECT e.id AS exec_id, e.seq, a.value->>'headSha' AS head_sha
 FROM task_execs e
 CROSS JOIN LATERAL (
  SELECT p.value FROM audit_log p
  WHERE p.publishing_receipt_source_key = md5(e.id)
   AND p.target LIKE 'publishing:%' AND p.field IN ('publish_draft', 'republish_draft')
  OFFSET 0
 ) a
 WHERE a.value->>'sourceExecutionId' = e.id
  AND coalesce(a.value->>'outcome', 'completed') = 'completed'
  AND coalesce(a.value->>'error', '') = ''
  AND coalesce(a.value->>'headSha', '') <> ''
)
SELECT coalesce(a.legacy_id, a.id)::text AS id, a.name, prior.id AS execution_id,
 coalesce((SELECT c.code FROM entity_code c WHERE c.entity_id = prior.id AND c.superseded_by IS NULL ORDER BY c.issued_at DESC LIMIT 1), prior.id)::text AS execution_code,
 (current_run.session_id IS NOT NULL AND prior.session_id = current_run.session_id)::boolean AS same_session,
 EXISTS (
  SELECT 1 FROM artifact cur WHERE cur.execution_id = current_run.id
   AND (cur.task_id IS NULL OR cur.task_id = current_run.task_id)
   AND cur.name = a.name AND cur.role = 'original' AND cur.state = 'stored'
   AND cur.deleted_at IS NULL AND cur.tombstoned_at IS NULL
 )::boolean AS replaced_by_current,
 EXISTS (
  SELECT 1 FROM pubs lp
  WHERE lp.seq > prior.seq
   AND NOT EXISTS (SELECT 1 FROM pubs pp WHERE pp.exec_id = prior.id AND pp.head_sha = lp.head_sha)
 )::boolean AS before_last_publish
FROM execution current_run
JOIN execution prior ON prior.task_id = current_run.task_id AND prior.seq < current_run.seq
 AND prior.project_id IS NOT DISTINCT FROM current_run.project_id
JOIN artifact a ON a.execution_id = prior.id AND (a.task_id IS NULL OR a.task_id = prior.task_id)
 AND a.project_id IS NOT DISTINCT FROM prior.project_id
WHERE current_run.id = @execution_id AND current_run.task_id = @task_id
 AND prior.kind = 'agent_run' AND prior.delegation IS NULL AND prior.tombstoned_at IS NULL
 AND prior.state = 'succeeded' AND prior.observation = 'confirmed'
 AND prior.data->'report'->>'outcome' IS DISTINCT FROM 'failed'
 AND (prior.parent_execution_id IS NULL OR EXISTS (
  SELECT 1 FROM execution up WHERE up.id = prior.parent_execution_id
   AND up.kind = 'agent_run' AND up.task_id IS DISTINCT FROM prior.task_id))
 AND a.required AND a.role = 'original' AND a.state = 'stored' AND a.name NOT LIKE 'mcp-lifecycle-%'
 AND a.deleted_at IS NULL AND a.tombstoned_at IS NULL
ORDER BY prior.seq DESC, a.seq DESC;

-- name: TaskOwedResult :one
-- A declared required file that an ended primary run never stored. A later primary run supplies it only under the same
-- name; another result is an alternative, not this one. An upload still pending, of an ended run too, is waiting and
-- not lost. Cancelled runs carry no obligation forward.
SELECT owed.name::text AS name, prior.id AS execution_id,
 EXISTS (
  SELECT 1 FROM artifact p JOIN execution saver ON saver.id=p.execution_id
  WHERE saver.task_id=t.id AND saver.seq>=prior.seq AND p.name=owed.name AND p.role='original' AND p.state='pending'
   AND p.tombstoned_at IS NULL) AS pending
FROM task t
JOIN execution prior ON prior.task_id=t.id AND prior.project_id IS NOT DISTINCT FROM t.project_id
CROSS JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(prior.data->'requiredArtifacts')='array'
 THEN prior.data->'requiredArtifacts' ELSE '[]'::jsonb END) AS owed(name)
WHERE t.id= @task_id AND prior.kind='agent_run' AND prior.tombstoned_at IS NULL AND task_primary_attempt(prior)
 AND prior.state IN ('succeeded','failed') AND owed.name NOT LIKE 'mcp-lifecycle-%'
 AND NOT EXISTS (
  SELECT 1 FROM artifact a JOIN execution saved ON saved.id=a.execution_id
  WHERE saved.task_id=t.id AND saved.project_id IS NOT DISTINCT FROM t.project_id AND saved.seq>=prior.seq
   AND (saved.id=prior.id OR task_primary_attempt(saved)) AND a.name=owed.name AND a.role='original'
   -- A purged file was delivered; a stored one without a verified copy cannot be read.
   AND (a.state='deleted' OR a.state='stored' AND EXISTS (
    SELECT 1 FROM artifact_copy c WHERE c.artifact_id=a.id AND c.state='verified')))
ORDER BY pending, prior.seq, owed.name LIMIT 1;

-- name: TaskUnstoredFiles :many
-- The files that failed a run by its artifact gate and that no later run stored under the same name. Unlike
-- TaskOwedResult it includes check runs after acceptance: it reports them and creates no duty.
SELECT DISTINCT (failed.file->>'name')::text AS name, run.id AS execution_id, run.seq
FROM task t
JOIN execution run ON run.task_id=t.id AND run.project_id IS NOT DISTINCT FROM t.project_id
CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(run.data->'error'->'failed')='array'
 THEN run.data->'error'->'failed' ELSE '[]'::jsonb END) AS failed(file)
WHERE t.id= @task_id AND run.tombstoned_at IS NULL AND run.state='failed'
 AND run.data->'error'->>'code' IN ('artifact-required', 'artifact-refused')
 AND NOT EXISTS (
  SELECT 1 FROM artifact a JOIN execution saved ON saved.id=a.execution_id
  WHERE saved.task_id=t.id AND saved.project_id IS NOT DISTINCT FROM t.project_id AND saved.seq>=run.seq
   AND a.name=failed.file->>'name' AND a.state IN ('stored', 'deleted'))
ORDER BY run.seq, name LIMIT 20;

-- name: TaskSessionDeliveredRun :one
-- The run of the current run's conversation that reported success and stored a result original, when every later
-- primary run on the task, the current one included, is a wake or child-result turn that stored no original, and no
-- one rejected that result. Such acknowledge-only follow-ups keep the delivered result.
SELECT prior.id FROM execution current_run
JOIN execution prior ON prior.task_id=current_run.task_id AND prior.session_id=current_run.session_id
 AND prior.seq<current_run.seq AND prior.project_id IS NOT DISTINCT FROM current_run.project_id
WHERE current_run.id= @execution_id AND current_run.task_id= @task_id
 AND prior.kind='agent_run' AND prior.delegation IS NULL AND prior.tombstoned_at IS NULL
 AND prior.state='succeeded' AND prior.observation='confirmed'
 AND prior.data->'report'->>'outcome'='succeeded'
 AND task_primary_attempt(prior)
 AND EXISTS (SELECT 1 FROM artifact a WHERE a.execution_id=prior.id AND (a.task_id IS NULL OR a.task_id=prior.task_id)
  AND a.project_id IS NOT DISTINCT FROM prior.project_id AND a.scope='prod'
  AND a.role='original' AND a.state='stored' AND a.name NOT LIKE 'mcp-lifecycle-%'
  AND a.name NOT LIKE 'code-review-%' AND a.name NOT LIKE 'ui-before-%' AND a.name NOT LIKE 'ui-after-%'
  AND a.name NOT LIKE 'ui-regression-%' AND a.deleted_at IS NULL AND a.tombstoned_at IS NULL)
 AND NOT EXISTS (SELECT 1 FROM question r WHERE r.task_id=prior.task_id AND r.execution_id=prior.id
  AND r.kind='acceptance' AND r.state='answered' AND r.answer='rejected')
 AND NOT EXISTS (SELECT 1 FROM execution later
  WHERE later.task_id=current_run.task_id AND later.seq>prior.seq AND later.seq<=current_run.seq
   AND later.tombstoned_at IS NULL AND task_primary_attempt(later)
   AND (coalesce(later.data->>'automationSource','') NOT IN ('builtin:wake','builtin:child-result')
    OR EXISTS (SELECT 1 FROM artifact b WHERE b.execution_id=later.id AND b.role='original'
     AND b.name NOT LIKE 'mcp-lifecycle-%' AND b.tombstoned_at IS NULL)))
ORDER BY prior.seq DESC LIMIT 1;

-- name: TaskQuestion :one
SELECT * FROM question WHERE id=$1;

-- name: TaskQuestionsByID :many
-- The full rows a list checks for eligibility, read once for the list.
SELECT * FROM question WHERE id = ANY(@ids::text[]);

-- name: TaskQuestionProject :one
-- Older linked questions may have no explicit project. The linked resource still follows RLS.
SELECT coalesce(q.project_id,t.project_id,s.project_id,'')::text AS project
FROM question q LEFT JOIN task t ON t.id=q.task_id LEFT JOIN session s ON s.id=q.session_id
WHERE q.id=$1;

-- name: TaskQuestionForAnswer :one
-- Serialize acceptance authority checks with an in-place change of addressee.
SELECT * FROM question WHERE id=$1 FOR UPDATE;

-- name: TaskRecoveryOfferRetired :one
SELECT task_recovery_offer_retired(sqlc.arg(offer_id)::text)::boolean AS retired;

-- name: TaskAccept :exec
UPDATE task SET accepted_by= @accepted_by,accepted_at=now(),accepted_artifact_ids= @artifact_ids::text[], acceptance_evidence = @evidence::jsonb, delivered_result=NULL WHERE id= @id;

-- name: TaskSetDeliveredResult :exec
UPDATE task SET delivered_result=sqlc.narg(result)::jsonb,updated_at=now() WHERE id = @id;

-- name: TaskQuestions :many
-- Question rows (questions_list): each filter optional; projects keeps those projects (projects_null: and questions
-- outside projects), excluded leaves those out (exclude_null: and questions outside projects).
SELECT id,code,kind,class,project_id,task_id,execution_id,session_id,text,options,asked_by,asked_at,answer,answered_by,answered_at,updated_at,state::text AS state,
 (data->'artifactIds')::jsonb AS artifact_ids,coalesce(to_jsonb(nullif(question.cause, '')), data->'cause')::jsonb AS cause,coalesce(data->>'reworkNote', '')::text AS rework_note,addressed_to,coalesce(CASE WHEN state='withdrawn' THEN data->'withdrawal'->>'reason' END,data->>'unansweredReason','')::text AS unanswered_reason,
 (CASE WHEN @include_eligibility::boolean AND state='open' AND asked_by='fleet:recovery' THEN task_recovery_offer_retired(id) ELSE false END)::boolean AS retired_recovery_offer,
 (data->'coverageResetAt')::jsonb AS coverage_reset,
 CASE WHEN data ?| ARRAY['productChoice','designOffer'] THEN jsonb_build_object('productChoice', data->'productChoice', 'designOffer', data->'designOffer', 'inboxPresentation', data->'inboxPresentation', 'inboxRecommendation', data->'inboxRecommendation', 'samePicturesAs', data->'samePicturesAs') END::jsonb AS choice_data
FROM question
WHERE (sqlc.narg(id)::text IS NULL OR id = sqlc.narg(id))
 AND question_wire_visible(question, @exclude_problem_decisions::boolean, sqlc.narg(outside_project)::text)
 AND (sqlc.narg(task_id)::text IS NULL OR task_id = sqlc.narg(task_id))
 AND (sqlc.narg(bot_id)::text IS NULL
  OR session_id IN (SELECT s.id FROM session s WHERE s.bot_id = sqlc.narg(bot_id) AND s.tombstoned_at IS NULL)
  OR execution_id IN (SELECT e.id FROM execution e WHERE e.bot_id = sqlc.narg(bot_id))
  OR EXISTS (SELECT 1 FROM execution e WHERE e.bot_id = sqlc.narg(bot_id) AND question.asked_by = 'execution:' || e.id)
  OR task_id IN (SELECT bt.task_id FROM bot_task bt WHERE bt.bot_id = sqlc.narg(bot_id) AND bt.tombstoned_at IS NULL))
 -- Keep the literal open predicate available for the partial index under RLS.
 AND (sqlc.narg(state)::text IS DISTINCT FROM 'open' OR state = 'open')
 AND (sqlc.narg(state)::text IS NULL OR sqlc.narg(state)::text = 'open' OR state::text = sqlc.narg(state))
 -- An open question shows only while its task and problem are live (an id lookup still finds it).
 AND (sqlc.narg(id)::text IS NOT NULL OR state <> 'open' OR question_subject_live(id, task_id, data))
 AND (sqlc.narg(kind)::text IS NULL OR kind::text = sqlc.narg(kind))
 AND (sqlc.narg(projects)::text[] IS NULL OR project_id = ANY(sqlc.narg(projects)::text[]) OR (@projects_null::boolean AND project_id IS NULL))
 AND NOT coalesce(project_id = ANY(sqlc.narg(excluded)::text[]), false) AND (NOT @exclude_null::boolean OR project_id IS NOT NULL)
 AND (NOT @people_only::boolean OR (
  question_asks_person(question)
  AND (@include_failure_triage::boolean OR NOT (data ? 'taskFailureTriage'))
 ))
ORDER BY seq
LIMIT sqlc.narg(lim)::bigint;

-- name: TaskAcceptanceContext :many
-- Read context by visible question ID. Use the offered execution and artifacts even when later work exists.
-- The artifact read starts from the question's own artifactIds (primary and legacy id indexes): the task/execution
-- conditions alone let the planner bitmap-scan every stored and task-less artifact once per question (P-4078: 16 s on
-- 612 acceptance questions and 190k artifacts under RLS). artifactIds is a JSON array of ids (every writer); another shape
-- names no artifact.
SELECT qu.id, t.code AS task_code,
 qu.project_id,
 coalesce(e.data->'report'->>'summary','')::text AS report,
 coalesce(e.state='succeeded' AND e.observation='confirmed',false)::boolean AS run_succeeded,
 (qu.data->'delivery')::jsonb AS delivery,
 coalesce(a.summary,'')::text AS artifact_summary
FROM question qu
LEFT JOIN task t ON t.id=qu.task_id AND t.tombstoned_at IS NULL
LEFT JOIN execution e ON e.id=qu.execution_id AND e.task_id=qu.task_id
CROSS JOIN LATERAL (
 SELECT ARRAY(SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(qu.data->'artifactIds')='array' THEN qu.data->'artifactIds' ELSE '[]'::jsonb END))::text[] AS ids
) listed
LEFT JOIN LATERAL (
 SELECT a.summary FROM artifact a
 WHERE (a.id=ANY(listed.ids) OR a.legacy_id=ANY(listed.ids))
 AND a.state='stored' AND a.role='original' AND a.tombstoned_at IS NULL AND a.summary <> ''
 AND ((qu.execution_id IS NULL AND a.task_id=qu.task_id)
      OR ((a.execution_id=qu.execution_id OR (e.kind='pipeline_run' AND a.id=e.data->'canonicalResult'->'artifact'->>'artifactId'))
          AND (a.task_id IS NULL OR a.task_id=qu.task_id)))
 AND (qu.data->'artifactIds') ? coalesce(a.legacy_id,a.id)
 ORDER BY a.seq LIMIT 1
) a ON true
WHERE qu.kind='acceptance' AND qu.id=ANY(@ids::text[]);

-- name: TaskAcceptancePRHistory :many
-- Fleet's retained release observations for PRs named by the offered executions' publishing records.
SELECT number, coalesce(payload->>'headSha','')::text AS head_sha, coalesce(payload->>'release','')::text AS release
FROM delivery_pr WHERE project_id= @project_id AND tombstoned_at IS NULL AND number=ANY(@numbers::bigint[]);

-- name: TaskExecutionsPage :many
-- Execution rows (executions_list) in (seq, id) order after the cursor, each filter optional. system: include, only
-- or anything else (none); projects and excluded as in TaskQuestions. A pipeline step's end is its typed column or
-- the millisecond end older steps kept in data (never inferred from duration, updated_at or the clock; bounds keep the
-- timestamp representable, nested CASE protects casts of malformed legacy JSON).
-- Pick the page while data is still stored. Open each selected run payload once for the report and run work, with
-- OFFSET 0 to keep PostgreSQL from folding that work into each separate field read. Keep the stored payload for Home,
-- which skips both fields, and for tool calls, whose payloads are usually small.
-- The unbounded Needs You list reads those two fields from the stored projection after selecting its rows.
SELECT id,kind,state,observation,last_seen_at,project_id,task_id,experiment_id,variant,parent_execution_id,session_id,account_id,host_id,
 environment_id,harness,harness_version,model,config_ref,problem,started_at,
 (CASE WHEN kind<>'pipeline_step' THEN ended_at
 WHEN state NOT IN ('succeeded','failed','cancelled') THEN NULL
 WHEN ended_at IS NOT NULL THEN ended_at
 WHEN jsonb_typeof(data->'finishedAt')='number' THEN
  CASE WHEN (data->>'finishedAt')::numeric BETWEEN 0 AND 253402300799999
   AND trunc((data->>'finishedAt')::numeric)=(data->>'finishedAt')::numeric
  THEN to_timestamp(((data->>'finishedAt')::bigint/1000)::double precision)
   + ((data->>'finishedAt')::bigint%1000)*interval '1 millisecond' END END)::timestamptz AS end_at,
 definitions,(CASE WHEN payload_id IS NOT NULL THEN problem_report WHEN sqlc.narg(home_since)::timestamptz IS NULL THEN data->'report' END)::jsonb AS report,
 (CASE WHEN payload_id IS NOT NULL THEN problem_run_work WHEN sqlc.narg(home_since)::timestamptz IS NULL THEN data#>'{runHealth,work}' END)::jsonb AS run_work,system_actor,seq,
 (CASE WHEN problem='unknown:abandoned' AND starts_with(data->>'error','abandoned: reconciled (process_closed_') THEN data->>'error'
  WHEN kind='tool_run' AND problem='step:bad-request' AND data->>'connection'='github' AND data->>'tool'='file_at'
   AND NOT data ? 'hubTool' THEN coalesce(data->>'detail', '')
  ELSE '' END)::text AS failure_detail
FROM (
 SELECT id,kind,state,observation,last_seen_at,project_id,task_id,experiment_id,variant,parent_execution_id,session_id,
  account_id,host_id,environment_id,harness,harness_version,model,config_ref,problem,started_at,ended_at,definitions,system_actor,seq,
  payload.execution_id AS payload_id,payload.report AS problem_report,payload.run_work AS problem_run_work,
  CASE WHEN payload.execution_id IS NULL AND sqlc.narg(home_since)::timestamptz IS NULL AND kind<>'tool_run'
   THEN stored_data || '{}'::jsonb ELSE stored_data END AS data
 FROM (SELECT id,kind,state,observation,last_seen_at,project_id,task_id,experiment_id,variant,parent_execution_id,session_id,
 account_id,host_id,environment_id,harness,harness_version,model,config_ref,problem,started_at,ended_at,data AS stored_data,definitions,
 system_actor,seq
FROM execution_observation execution
WHERE (sqlc.narg(id)::text IS NULL OR id = sqlc.narg(id))
 AND (sqlc.narg(task_id)::text IS NULL OR task_id = sqlc.narg(task_id))
 AND (sqlc.narg(project_id)::text IS NULL OR project_id = sqlc.narg(project_id))
 AND (sqlc.narg(parent_execution_id)::text IS NULL OR parent_execution_id = sqlc.narg(parent_execution_id))
 AND (sqlc.narg(session_id)::text IS NULL OR session_id = sqlc.narg(session_id))
 AND (sqlc.narg(bot_id)::text IS NULL OR bot_id = sqlc.narg(bot_id))
 AND (CASE @system::text WHEN 'include' THEN true WHEN 'only' THEN system_actor IS NOT NULL ELSE system_actor IS NULL END)
 AND (NOT @problem::boolean OR problem IS NOT NULL)
 -- home_since (home_view): only runs last seen (else started) since then, or with neither time, and without the report
 -- and run work, which Home does not read: unpacking them for every run of all time was most of the read (P-4921).
 -- A run with neither time stays, and so does one whose time is in the first millisecond of 1970 or before: that is no
 -- known time. Plain columns, so that execution_problem_seen serves it (row security allows no COALESCE as an index
 -- condition).
 AND (sqlc.narg(home_since)::timestamptz IS NULL
  OR last_seen_at >= sqlc.narg(home_since)::timestamptz OR last_seen_at < '1970-01-01 00:00:00.001+00'::timestamptz
  OR (last_seen_at IS NULL AND (started_at >= sqlc.narg(home_since)::timestamptz OR started_at < '1970-01-01 00:00:00.001+00'::timestamptz
   OR started_at IS NULL)))
 -- Needs you: tool calls are per-call gateway records (a dead key asks its own question). A step shows through its run
 -- when the run carries a problem. A binding problem holds only while the execution is open.
 AND (NOT @needs_you::boolean OR (problem IS NOT NULL AND problem NOT IN ('unknown:abandoned','cancelled') AND kind<>'tool_run'
  AND NOT EXISTS (SELECT 1 FROM problem_dismissal x WHERE x.execution_id=execution.id)
  AND NOT (state IN ('succeeded','failed','cancelled') AND (problem LIKE 'unregistered host %' OR problem LIKE 'unregistered account %' OR problem LIKE 'no registered environment of project %'))
  AND NOT (kind='pipeline_step' AND EXISTS (SELECT 1 FROM execution r WHERE r.kind='pipeline_run' AND r.problem IS NOT NULL AND r.id=coalesce(execution.parent_execution_id,split_part(execution.id,':step:',1))))
  AND (project_id IS NULL OR EXISTS (SELECT 1 FROM definition d WHERE d.kind='project' AND d.id=execution.project_id))))
 AND (sqlc.narg(projects)::text[] IS NULL OR project_id = ANY(sqlc.narg(projects)::text[]) OR (@projects_null::boolean AND project_id IS NULL))
 AND NOT coalesce(project_id = ANY(sqlc.narg(excluded)::text[]), false) AND (NOT @exclude_null::boolean OR project_id IS NOT NULL)
 AND (sqlc.narg(after_seq)::bigint IS NULL OR (seq,id) > (sqlc.narg(after_seq)::bigint, sqlc.narg(after_id)::text))
ORDER BY seq,id
LIMIT sqlc.narg(lim)::int) picked
 LEFT JOIN LATERAL (
  SELECT p.execution_id,p.report,p.run_work FROM execution_problem_payload p
  WHERE @needs_you::boolean AND sqlc.narg(lim)::int IS NULL AND sqlc.narg(id)::text IS NULL
   AND sqlc.narg(home_since)::timestamptz IS NULL AND p.execution_id=picked.id
  OFFSET 0
 ) payload ON true
 ORDER BY seq,id
 OFFSET 0
) page
ORDER BY seq,id;

-- name: TaskView :one
-- open_questions keeps only questions whose task and problem are live (question_subject_live), as the Questions list.
SELECT v.execution_count,v.executions_by_state,v.latest_result,(SELECT coalesce(jsonb_agg(a.e ORDER BY a.o), '[]') FROM jsonb_array_elements(v.open_questions) WITH ORDINALITY a(e, o) JOIN question lq ON lq.id = a.e->>'id' WHERE question_subject_live(lq.id, lq.task_id, lq.data))::jsonb AS open_questions FROM task_view v WHERE v.task_id=$1;

-- name: TaskDependencies :many
SELECT d.depends_on_task_id AS id,d.kind,t.code,t.project_id,coalesce(t.title,'')::text AS title,coalesce(t.state::text,'')::text AS state,t.wait_reason,coalesce(task_result_ready(d.depends_on_task_id),false)::boolean AS ready,(t.accepted_at IS NOT NULL)::boolean AS accepted FROM task_dependency d LEFT JOIN task t ON t.id=d.depends_on_task_id WHERE d.task_id=$1;

-- name: TaskAcceptedResult :one
-- A completed task's first accepted result in selection order ($2, a JSON array of ids), among the stored artifacts of
-- its own and delegated runs (the lineage of AnalyticsTaskLineage).
WITH RECURSIVE
 candidate_sessions AS (
  SELECT DISTINCT x.session_id FROM execution x WHERE x.task_id = $1 AND x.session_id IS NOT NULL
 ),
 first_task AS (
  SELECT DISTINCT ON (e.session_id) e.session_id, e.task_id
  FROM execution e
  WHERE e.task_id IS NOT NULL AND e.session_id IN (SELECT session_id FROM candidate_sessions)
  ORDER BY e.session_id, e.seq
 ),
 direct_sessions AS (
  SELECT ss.id AS session_id FROM session ss
  WHERE (ss.task_id = $1 OR (coalesce(nullif(ss.task_id, ''), '') = '' AND ss.id IN (SELECT ft.session_id FROM first_task ft WHERE ft.task_id = $1)))
    AND ss.parent_execution_id IS NULL
 ),
 own_execs AS (
  SELECT e.id, e.session_id
  FROM execution e
  WHERE e.kind <> 'child_agent'
    AND e.delegation IS NULL
    AND (
      e.task_id = $1
      OR (e.task_id IS NULL AND e.session_id IN (SELECT session_id FROM direct_sessions))
      OR (e.kind = 'tool_run' AND e.parent_execution_id IN (
         SELECT p.id FROM execution p
         WHERE p.kind <> 'child_agent'
           AND p.delegation IS NULL
           AND (p.task_id = $1 OR (p.task_id IS NULL AND p.session_id IN (SELECT session_id FROM direct_sessions)))
      ))
    )
 ),
 del_seed AS (
  SELECT e.id, e.session_id, (e.delegation IS NOT NULL) AS follow_session
  FROM execution e
  WHERE (e.parent_execution_id IN (SELECT id FROM own_execs) AND (e.kind = 'child_agent' OR e.delegation IS NOT NULL))
     OR (e.delegation IS NOT NULL AND (e.delegation->>'parentExecutionId' IN (SELECT id FROM own_execs) OR e.delegation->>'parentSessionId' IN (SELECT session_id FROM direct_sessions)))
  UNION
  SELECT e.id, e.session_id, true AS follow_session
  FROM execution e
  JOIN session s ON s.id = e.session_id
  WHERE s.parent_execution_id IN (SELECT id FROM own_execs)
     OR (s.created_by_execution_id IN (SELECT id FROM own_execs) AND coalesce(nullif(s.task_id, ''), '') = '')
     OR (s.created_by_session_id IN (SELECT session_id FROM direct_sessions) AND coalesce(nullif(s.task_id, ''), '') = '')
 ),
 del_tree AS (
  SELECT id, session_id, follow_session FROM del_seed
  UNION
  SELECT e.id, e.session_id, (dt.follow_session OR e.delegation IS NOT NULL) AS follow_session
  FROM execution e
  JOIN del_tree dt ON e.parent_execution_id = dt.id
     OR (dt.follow_session AND e.session_id IS NOT NULL AND dt.session_id IS NOT NULL AND e.session_id = dt.session_id AND e.session_id NOT IN (SELECT session_id FROM direct_sessions) AND e.task_id IS NULL)
     OR (e.delegation IS NOT NULL AND e.delegation->>'parentExecutionId' = dt.id)
 ),
 accepted_results AS (
  SELECT selection.position,a.id AS row_id,jsonb_build_object('id',coalesce(a.legacy_id,a.id),'artifactId',a.id,'executionId',a.execution_id,'path',a.name,'mediaType',a.media_type,'sha256',a.content_hash,'size',a.size) AS result
  FROM jsonb_array_elements_text($2::jsonb) WITH ORDINALITY selection(id,position)
  JOIN artifact a ON a.id=selection.id OR a.legacy_id=selection.id
  WHERE a.state='stored' AND a.execution_id IN (SELECT id FROM own_execs UNION SELECT id FROM del_tree)
 )
SELECT result::jsonb FROM accepted_results ORDER BY position,row_id LIMIT 1;

-- name: TaskList :many
-- task_list: every task with its view, optionally of one project and in one list state (held: paused and held).
SELECT sqlc.embed(t),v.execution_count,v.executions_by_state,(SELECT coalesce(jsonb_agg(a.e ORDER BY a.o), '[]') FROM jsonb_array_elements(v.open_questions) WITH ORDINALITY a(e, o) JOIN question lq ON lq.id = a.e->>'id' WHERE question_subject_live(lq.id, lq.task_id, lq.data))::jsonb AS open_questions FROM task t JOIN task_view v ON v.task_id=t.id
WHERE (sqlc.narg(project_id)::text IS NULL OR t.project_id = sqlc.narg(project_id))
 AND (sqlc.narg(state)::text IS NULL OR (CASE WHEN t.state='paused' AND t.pause_reason='held' THEN 'held' ELSE t.state::text END) = sqlc.narg(state))
ORDER BY t.seq;

-- name: TaskHasAssignedPlacement :one
-- The task row is locked. An unassigned turn already attributed to the task reads the edit at dispatch.
-- A live turn attached to the task after it was queued must settle first.
SELECT EXISTS (
 SELECT 1 FROM execution e
 WHERE (e.task_id = @task_id OR (e.task_id IS NULL AND e.session_id IN (SELECT id FROM session WHERE task_id = @task_id)))
   AND e.kind IN ('agent_run','pipeline_run') AND e.state IN ('preparing','running','waiting')
   AND (e.host_id IS NOT NULL OR e.task_id IS NULL OR e.kind='pipeline_run' OR e.data->>'pipelineRunId' IS NOT NULL)
)::boolean;

-- name: TaskUpdateFields :exec
-- Update only supplied task fields and preserve the rest of the completion policy.
UPDATE task SET title=coalesce(sqlc.narg(title),title),expected_outcome=coalesce(sqlc.narg(expected_outcome),expected_outcome),
 priority=coalesce(sqlc.narg(priority),priority),result_destination=coalesce(sqlc.narg(result_destination),result_destination),
 completion_requirements=CASE
   WHEN sqlc.narg(live_check)::text IS NULL THEN completion_requirements
   WHEN sqlc.narg(live_check)::text = '' THEN completion_requirements - 'liveCheck'
   ELSE jsonb_set(completion_requirements,'{liveCheck}',to_jsonb(sqlc.narg(live_check)::text))
 END,
 not_before=CASE WHEN sqlc.arg(set_not_before)::boolean THEN sqlc.narg(not_before)::timestamptz ELSE not_before END,
 placement=CASE WHEN sqlc.arg(set_placement)::boolean THEN sqlc.narg(placement)::jsonb ELSE placement END,
 repository_id=CASE WHEN sqlc.arg(set_repository)::boolean THEN sqlc.narg(repository_id)::text ELSE repository_id END,updated_at=now()
WHERE id = @id;

-- name: TaskDeclareDesignImpact :exec
UPDATE task SET completion_requirements=jsonb_set(
 CASE WHEN completion_requirements = '[]'::jsonb THEN '{}'::jsonb
      WHEN jsonb_typeof(completion_requirements) = 'array' THEN jsonb_build_object('legacyRequirements',completion_requirements)
      ELSE completion_requirements END,
 '{visualImpact}',to_jsonb(sqlc.arg(impact)::text)),updated_at=now()
WHERE id=sqlc.arg(task_id);

-- name: TaskDeclarePostgreSQLFixture :one
UPDATE task SET completion_requirements=
 (CASE WHEN completion_requirements = '[]'::jsonb THEN '{}'::jsonb
       WHEN jsonb_typeof(completion_requirements) = 'object' THEN completion_requirements
       ELSE jsonb_build_object('legacyRequirements', completion_requirements) END)
 || jsonb_build_object('requiredCapabilities',
       coalesce(nullif(completion_requirements->'requiredCapabilities', 'null'::jsonb), '[]'::jsonb)
       || CASE WHEN completion_requirements->'requiredCapabilities' @> jsonb_build_array(sqlc.arg(capability)::text)
               THEN '[]'::jsonb ELSE jsonb_build_array(sqlc.arg(capability)::text) END),updated_at=now()
WHERE id=sqlc.arg(task_id) AND project_id='fleet' AND state='paused' AND pause_reason='held'
RETURNING id;

-- name: TaskDesignImpactReduced :one
SELECT EXISTS (SELECT 1 FROM task t JOIN audit_log a ON a.target='task:'||t.id AND a.field='designImpactReduction'
 WHERE t.id=$1 AND t.project_id='fleet' AND t.completion_requirements->>'visualImpact' IN ('minor-ui','nonvisual'));

-- name: TaskUnplacedDesignWriters :many
SELECT e.id FROM execution e LEFT JOIN session s ON s.id=e.session_id
 WHERE (e.task_id=sqlc.arg(task_id) OR s.task_id=sqlc.arg(task_id)
        OR e.data->>'deliveryId'=sqlc.arg(task_id) OR s.payload->>'deliveryId'=sqlc.arg(task_id))
 AND e.kind IN ('agent_run','pipeline_step','child_agent') AND e.state='preparing' AND e.tombstoned_at IS NULL
 AND e.host_id IS NULL AND e.started_at IS NULL
 AND coalesce(e.profile_id,e.data->'agentConfig'->>'id','')<>'codex-designer'
 AND coalesce(e.data->'dispatch'->>'access',s.payload->>'access','write')<>'read'
 ORDER BY e.id;

-- name: TaskWriterWaitingOnLegacyDesignDeclaration :one
SELECT EXISTS (SELECT 1 FROM audit_log a
 WHERE a.target='task:'||sqlc.arg(task_id)::text AND a.field='legacyDesignImpactDeclaration'
 AND jsonb_exists(a.value->'waitingWriters',sqlc.arg(execution_id)::text));

-- name: TaskPriorDesignWriterSessions :many
-- The task's runs are found first, each way through its index. One OR over the run and its session read every run and
-- its whole record: 20 s in each dispatch pass, under DISPATCH, while a task without its declaration waited (2026-12-23).
-- A run's own deliveryId, else its conversation's, is its task_id (executionPutRaw).
WITH runs AS MATERIALIZED (
 SELECT x.id FROM execution x WHERE x.task_id=sqlc.arg(task_id)
 UNION
 SELECT e.id FROM session s JOIN execution e ON e.session_id=s.id WHERE s.task_id=sqlc.arg(task_id)
)
SELECT DISTINCT coalesce(e.session_id,'')::text AS session_id FROM runs r JOIN execution e ON e.id=r.id LEFT JOIN session s ON s.id=e.session_id
 WHERE e.kind IN ('agent_run','pipeline_step','child_agent')
 AND (e.started_at IS NOT NULL OR EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='start'))
 AND coalesce(e.data->'dispatch'->>'access',s.payload->>'access','write')<>'read'
 AND NOT (coalesce(e.profile_id,e.data->'agentConfig'->>'id','')='codex-designer' AND coalesce(s.payload->>'role','')='designer');

-- name: TaskDesignPromotionBlocked :one
WITH linked AS (
 SELECT e.id,e.state,e.observation FROM execution e LEFT JOIN session s ON s.id=e.session_id
 WHERE e.kind <> 'tool_run' AND (
  e.task_id=sqlc.arg(task_id) OR s.task_id=sqlc.arg(task_id)
  OR e.data->>'deliveryId'=sqlc.arg(task_id) OR s.payload->>'deliveryId'=sqlc.arg(task_id))
)
SELECT (
 EXISTS (SELECT 1 FROM linked WHERE state IN ('preparing','running','waiting') OR observation='unconfirmed')
 OR EXISTS (SELECT 1 FROM task_delivery_result dr WHERE dr.task_id=sqlc.arg(task_id))
 OR EXISTS (
  SELECT 1 FROM command c JOIN linked e ON c.payload->'payload'->>'sourceExecutionId'=e.id
  WHERE c.kind='publishing' AND c.payload->'payload'->>'action' IN ('publish_draft','republish_draft','mark_ready','request_merge')
 )
 OR EXISTS (
  SELECT 1 FROM audit_log a JOIN linked e ON coalesce(a.value->>'sourceExecutionId',a.value->>'executionId')=e.id
  WHERE a.project_id='fleet' AND a.target LIKE 'publishing:%'
  AND a.field IN ('publish_draft','republish_draft','mark_ready','request_merge')
 )
)::boolean;

-- name: TaskDesignPromotionRetiredSession :one
SELECT EXISTS (
 SELECT 1 FROM audit_log a WHERE a.project_id='fleet' AND a.target='task:'||sqlc.arg(task_id)::text
 AND a.field='designImpactPromotion' AND a.value->'retiredSessions' ? sqlc.arg(session_id)::text
)::boolean;

-- name: TaskAgentQuestionProject :one
-- An agent's question and the project of its question or session.
SELECT coalesce(q.project_id,s.project_id,'')::text AS project_id FROM question q LEFT JOIN session s ON s.id=q.session_id WHERE q.id=$1 AND q.kind='agent_question';

-- name: TaskCount :one
SELECT count(*)::bigint FROM task;

-- name: TaskOpenHeldByTitle :one
SELECT id, coalesce(code, id)::text AS code FROM task
WHERE project_id = @project_id::text AND tombstoned_at IS NULL
  AND state = 'paused' AND pause_reason = 'held' AND held_by IS NOT NULL
  AND normalized_title = lower(btrim(regexp_replace(@title::text, '[[:space:]]+', ' ', 'g')))
ORDER BY created_at, seq LIMIT 1 FOR UPDATE;

-- name: TaskInsert :exec
-- A new task, queued, or with held paused before its first queue (fleet-pm-agent.md §4).
INSERT INTO task(id,project_id,title,expected_outcome,completion_requirements,result_destination,created_by,created_by_execution_id,created_by_session_id,
 state,state_before_pause,pause_reason,held_by,held_by_name,hold_reason,directed_by,requested_by,priority,not_before,repository_id,placement)
VALUES(@id,sqlc.narg(project_id),@title,sqlc.narg(expected_outcome),@completion_requirements,sqlc.narg(result_destination),sqlc.narg(created_by),
 sqlc.narg(created_by_execution_id),sqlc.narg(created_by_session_id),
 CASE WHEN @held::boolean THEN 'paused' ELSE 'queued' END::task_state,CASE WHEN @held::boolean THEN 'queued' END::task_state,
 CASE WHEN @held::boolean THEN 'held' END,CASE WHEN @held::boolean THEN sqlc.narg(held_by)::text END,
 CASE WHEN @held::boolean THEN sqlc.narg(held_by_name)::text END,CASE WHEN @held::boolean THEN sqlc.narg(hold_reason)::text END,sqlc.narg(directed_by),sqlc.narg(directed_by),@priority,sqlc.narg(not_before)::timestamptz,sqlc.narg(repository_id)::text,sqlc.narg(placement)::jsonb);

-- name: TaskDependencyAdd :execrows
-- Rows changed: 0 when the blocks link already exists; a revision_of link on the pair becomes blocks.
INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES(@task_id,@depends_on,'blocks',sqlc.narg(project_id))
ON CONFLICT (task_id,depends_on_task_id) DO UPDATE SET kind='blocks' WHERE task_dependency.kind<>'blocks';

-- name: TaskExecutionSession :one
SELECT session_id FROM execution WHERE id=$1;

-- Owner problems (problems.go).

-- Execution trace origins (execution_trace.go).

-- name: TaskTraceCommand :one
SELECT traceparent,(payload->'run')::jsonb AS run FROM command WHERE id=$1;

-- name: TaskTraceExecution :one
-- An agent run's or host job's trace origin and run attributes.
SELECT project_id,task_id,account_id,experiment_id,coalesce(data->>'traceparent','')::text AS traceparent,
 coalesce(nullif(data->>'traceActor',''),nullif(data->>'directedBy',''),directed_by,'')::text AS actor
FROM (SELECT project_id,task_id,account_id,experiment_id,data,directed_by,kind FROM execution WHERE id=$1 LIMIT 1) e
WHERE e.kind IN ('agent_run','host_job');

-- name: TaskTraceOf :one
SELECT coalesce(data->>'traceparent','')::text AS traceparent FROM execution WHERE id=$1;

-- name: TaskDerivedDrift :one
-- The tasks whose stored derived row differs from the one their executions and questions give (task_derived_check).
SELECT coalesce(jsonb_agg(jsonb_build_object('taskId', d.task_id, 'stored', d.stored, 'expected', d.expected)), '[]')::jsonb AS drifted
FROM task_derived_drift() d;

-- name: TaskRowRecord :one
-- The task's row as a record keyed by column name (taskRow).
SELECT to_jsonb(t)::jsonb FROM task t WHERE t.id=$1;

-- name: TasksWithLinkedExecution :many
SELECT t.id::text AS task_id
FROM unnest(sqlc.arg(task_ids)::text[]) AS t(id)
WHERE EXISTS (SELECT 1 FROM execution WHERE task_id=t.id);

-- name: TaskDeliveryCandidates :many
-- Unaccepted tasks eligible for delivery reconciliation.
SELECT id,coalesce(code,'')::text AS code,coalesce(project_id,'')::text AS project_id,title,
 coalesce(expected_outcome,'')::text AS expected_outcome,state::text AS state,
 completion_requirements,coalesce(result_destination,'')::text AS result_destination,created_at
FROM task
WHERE state IN ('queued','in_progress','waiting','paused')
 AND accepted_at IS NULL AND tombstoned_at IS NULL
ORDER BY created_at;

-- name: TaskDeliverySessions :many
-- Sessions bound to candidate tasks, with all distinct task IDs of their executions.
-- Start from the task indexes. A correlated OR over session probes unrelated execution history.
WITH bound_sessions AS MATERIALIZED (
 SELECT id FROM session WHERE task_id=ANY(@task_ids::text[]) AND tombstoned_at IS NULL
 UNION
 SELECT session_id FROM execution WHERE task_id=ANY(@task_ids::text[]) AND session_id IS NOT NULL
)
SELECT s.id AS session_id,coalesce(s.task_id,'')::text AS task_id,
 coalesce((SELECT array_agg(DISTINCT e.task_id) FROM execution e WHERE e.session_id=s.id AND e.task_id IS NOT NULL),'{}')::text[] AS exec_task_ids
FROM bound_sessions b JOIN session s ON s.id=b.id
WHERE s.tombstoned_at IS NULL;

-- name: TaskDeliveryForgeRefs :many
-- Forge code-review audit entries recording PR repo/branch/headSha for candidate tasks.
SELECT (value->>'taskId')::text AS task_id,coalesce(value->>'repo','')::text AS repo,
 coalesce(value->>'branch','')::text AS branch,coalesce(value->>'headSha','')::text AS head_sha,
 coalesce(value->>'host','')::text AS host,coalesce(value->>'provider','')::text AS provider
FROM audit_log
WHERE split_part(target,':',1)='forge' AND field='code-review' AND (value->>'taskId') = ANY( @task_ids::text[])
ORDER BY seq DESC;

-- name: TaskDeliveryRejections :many
SELECT coalesce(execution_id,'')::text AS execution_id,data,answered_at
FROM question
WHERE task_id=sqlc.arg(task_id)::text AND kind='acceptance' AND state='answered' AND answer='rejected'
UNION ALL
SELECT coalesce(value->>'executionId','')::text AS execution_id,value AS data,at AS answered_at
FROM audit_log
WHERE target='task:'||sqlc.arg(task_id)::text AND field='result_reopened';

-- name: TaskStoredArtifactNames :many
SELECT coalesce(legacy_id,id)::text AS id,name
FROM artifact
WHERE task_id=$1 AND execution_id IS NULL AND state='stored' AND role='original' AND name NOT LIKE 'mcp-lifecycle-%' AND tombstoned_at IS NULL
ORDER BY seq;

-- name: TaskOriginalArtifacts :many
-- Stored originals of the task from any execution (a report-only task's deliverable).
SELECT coalesce(legacy_id,id)::text AS id,name
FROM artifact
WHERE task_id=$1 AND state='stored' AND role='original' AND name NOT LIKE 'mcp-lifecycle-%' AND tombstoned_at IS NULL
ORDER BY seq;

-- name: TaskHistory :many
-- Task history (fleet-conversations.md#entities): the conversations that created the task, run on it, or are a bot's
-- conversation for subject task:<id>, oldest first; host command sessions are not conversations.
SELECT s.id, coalesce(s.code, '')::text AS code,
 coalesce(nullif(s.title, ''), nullif(left(split_part(btrim((SELECT m.text FROM message m WHERE m.session_id = s.id ORDER BY m.seq LIMIT 1)), E'\n', 1), 120), ''), 'Conversation')::text AS title,
 coalesce(nullif(s.payload->>'role', ''), s.payload->'agentConfig'->>'id', '')::text AS role,
 coalesce(s.bot_id, '')::text AS bot_id,
 coalesce((SELECT r.name FROM bot_revision r WHERE r.bot_id = s.bot_id ORDER BY r.revision DESC LIMIT 1), '')::text AS bot_name,
 coalesce(ss.state, 'idle')::text AS state, coalesce(ss.executions, 0)::bigint AS turns, ss.activity_at,
 coalesce(s.id = t.created_by_session_id, false)::boolean AS created_task
FROM task t
CROSS JOIN LATERAL (SELECT x.id FROM session x WHERE x.id = t.created_by_session_id
 UNION SELECT x.id FROM session x WHERE x.task_id = t.id
 UNION SELECT x.id FROM session x WHERE x.bot_id IS NOT NULL AND x.subject = 'task:' || t.id
 UNION SELECT e.session_id FROM execution e WHERE e.task_id = t.id) c
JOIN session s ON s.id = c.id
LEFT JOIN session_summary ss ON ss.session_id = s.id
WHERE t.id = $1 AND s.tombstoned_at IS NULL AND coalesce(s.actor, '') <> 'program-worker'
ORDER BY s.seq;

-- name: TaskManagedBy :one
-- Whether the bot created or manages the task (any of its links), so its runs may act on the task's sessions.
SELECT EXISTS (SELECT 1 FROM bot_task WHERE task_id = sqlc.arg(task_id) AND bot_id = sqlc.arg(bot_id) AND link_kind IN ('created', 'managed') AND tombstoned_at IS NULL);

-- name: TaskManagingBot :one
-- The bot that created or manages a task: a question in the task goes to it, not to a person (askQuestionAs).
SELECT bot_id FROM bot_task WHERE task_id = $1 AND link_kind IN ('created', 'managed') AND tombstoned_at IS NULL
ORDER BY created_at LIMIT 1;

-- name: TaskReusableDecision :one
-- An explicit reference can read a settled cause. Other asks reuse only an open decision.
SELECT * FROM question
WHERE task_id = sqlc.arg(task_id)::text AND tombstoned_at IS NULL
 AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
 AND kind IN ('agent_question', 'operator_decision')
 AND (data @> '{"taskLaunch":true}'::jsonb) = sqlc.arg(task_launch)::boolean
 AND (options->'ownerAction') IS NOT DISTINCT FROM sqlc.narg(owner_action)::jsonb
 AND (state = 'open' OR (sqlc.narg(question_id)::text IS NOT NULL AND state = 'answered'))
 AND (sqlc.narg(question_id)::text IS NULL OR id = sqlc.narg(question_id)::text)
 AND (sqlc.narg(question_text)::text IS NULL OR (text = sqlc.narg(question_text)::text
  AND coalesce(options, '[]'::jsonb) = coalesce(sqlc.narg(question_options)::jsonb, '[]'::jsonb)))
ORDER BY seq LIMIT 1;

-- name: TaskFailureRoomSession :one
-- Prefer the task's own bound work room to the room of its latest primary run.
SELECT w.session_id
FROM telegram_work w JOIN session s ON s.id=w.session_id AND s.tombstoned_at IS NULL
JOIN task t ON t.project_id IS NOT DISTINCT FROM s.project_id
WHERE t.id=sqlc.arg(task_id)::text AND w.closed_at IS NULL
  AND (s.task_id=t.id OR w.session_id=sqlc.narg(run_session))
ORDER BY (s.task_id IS NOT DISTINCT FROM t.id) DESC, w.last_at DESC, w.id
LIMIT 1;

-- name: TaskOpenFailureTriage :many
-- The open failure-triage cards of a task: a retry answers them by reopening the task.
SELECT id,project_id FROM question
WHERE task_id=$1 AND state='open' AND tombstoned_at IS NULL AND data ? 'taskFailureTriage'
ORDER BY seq;

-- name: TaskHasFailureTriage :one
SELECT EXISTS (SELECT 1 FROM question WHERE task_id=$1 AND data ? 'taskFailureTriage')::boolean;

-- name: TaskFailureFollowUp :one
SELECT (data->'taskFailureTriage'->>'followUpCode')::text AS code FROM question
WHERE task_id=$1 AND state='answered' AND nullif(data->'taskFailureTriage'->>'followUpCode', '') IS NOT NULL
ORDER BY seq DESC LIMIT 1;

-- name: TaskHostLossContinuation :one
SELECT e.id FROM message m JOIN execution e ON e.id=m.execution_id
WHERE m.session_id=sqlc.arg(session_id)::text AND m.request_id='recover:host-loss:' || sqlc.arg(lost_execution_id)::text
  AND m.source='wake' AND m.sent_by='Fleet' AND e.task_id=sqlc.arg(task_id)::text
  AND e.state='preparing' AND e.tombstoned_at IS NULL
ORDER BY e.seq DESC LIMIT 1;

-- name: TaskAcceptanceRefusalAudited :one
SELECT EXISTS (
  SELECT 1 FROM audit_log
  WHERE target = 'task:' || @task_id::text
    AND field = 'acceptance_refused'
    AND value->>'executionId' = @execution_id::text
)::boolean;

-- name: TaskSetSiteTarget :exec
UPDATE task SET completion_requirements=CASE
 WHEN sqlc.arg(site_target_id)::text='' THEN
  CASE WHEN jsonb_typeof(completion_requirements)='object' THEN completion_requirements-'siteTargetId' ELSE completion_requirements END
 ELSE jsonb_set(
  CASE WHEN completion_requirements = '[]'::jsonb THEN '{}'::jsonb
       WHEN jsonb_typeof(completion_requirements) = 'object' THEN completion_requirements
       ELSE jsonb_build_object('legacyRequirements',completion_requirements) END,
  '{siteTargetId}',to_jsonb(sqlc.arg(site_target_id)::text)) END,updated_at=now()
WHERE id=sqlc.arg(task_id);

-- name: QuestionRequestExists :one
SELECT EXISTS(SELECT 1 FROM question WHERE task_id = @task_id::text AND request_id = @request_id::text);

-- name: TaskRemainderTold :one
-- What the task closed without and who carries it (carryRemainder).
SELECT value FROM audit_log WHERE target = @target::text AND field = 'task_remainder' ORDER BY seq DESC LIMIT 1;

-- name: TaskRemainderSources :many
SELECT value FROM audit_log
WHERE target = @target::text AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
  AND field = 'task_remainder_source'
ORDER BY seq;

-- name: TaskDeliveryGapReports :many
-- Every turn that reported a gap of this delivery check, a retried check's too.
SELECT id FROM execution WHERE task_id = @task_id::text AND tombstoned_at IS NULL
 AND data->'report'->>'liveCheck' = @key::text AND data->'report'->>'liveCheckGap' IS NOT NULL
ORDER BY seq;

-- name: TaskLiveWaits :many
-- Live's wait facts, per open task: its latest open blocking question (an older one's facts are outdated), the newer
-- wait a primary run stated (stateTaskWait) and one predecessor that still gates it. liveWaits drops a predecessor of
-- a project the caller cannot access.
SELECT t.id,
  (coalesce(asked.question, '{}') || CASE WHEN stated.wait IS NULL
      OR coalesce(asked.asked_at > to_timestamp((stated.wait->>'at')::bigint / 1000.0), false) THEN '{}'::jsonb
    ELSE jsonb_build_object('facts', stated.wait->'facts') END)::jsonb AS question,
  coalesce(dep.code, '')::text AS dependency, coalesce(dep.project_id, '')::text AS dependency_project,
  coalesce(t.project_id, '')::text AS project
FROM task t LEFT JOIN LATERAL (SELECT b.code, b.project_id FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id
    WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id) ORDER BY d.depends_on_task_id LIMIT 1) dep ON true
  LEFT JOIN LATERAL (SELECT jsonb_build_object('facts', oq.data->'wait', 'answeredBy',
      CASE WHEN oq.addressed_to LIKE 'bot:%' THEN 'bot' WHEN oq.class='coordinator' THEN 'coordinator' END) AS question,
      oq.asked_at
    FROM question oq WHERE oq.task_id=t.id AND oq.state='open' AND oq.tombstoned_at IS NULL
      AND question_blocks_work(oq.holds_work, oq.id, oq.task_id, oq.data)
    ORDER BY oq.seq DESC LIMIT 1) asked ON true
  LEFT JOIN LATERAL (SELECT e.data->'taskWait' AS wait FROM execution e
    WHERE e.task_id=t.id AND e.tombstoned_at IS NULL AND e.data ? 'taskWait' AND task_primary_attempt(e)
      AND CASE WHEN e.data->'taskWait' ? 'questionId'
        THEN EXISTS (SELECT 1 FROM question o WHERE o.id=e.data->'taskWait'->>'questionId' AND o.state='open' AND o.tombstoned_at IS NULL)
        ELSE NOT EXISTS (SELECT 1 FROM execution n WHERE n.task_id=t.id AND n.seq > e.seq AND n.kind='agent_run'
          AND n.tombstoned_at IS NULL AND task_primary_attempt(n)) END
    ORDER BY (e.data->'taskWait'->>'at')::bigint DESC, e.seq DESC LIMIT 1) stated ON true
WHERE t.id = ANY(sqlc.arg(ids)::text[]);

-- name: TaskWaitSet :exec
UPDATE execution SET data = jsonb_set(data, '{taskWait}', @wait::jsonb) WHERE id = @execution_id;
