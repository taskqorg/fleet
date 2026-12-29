-- The execution state machine (execution_states.go, docs/designs/fleet-standard.md S5): the one insert and the one
-- state move of an execution row.

-- name: ExecutionInsert :one
-- A new execution in its first state; nothing when its id or request_id exists.
INSERT INTO execution(id,kind,state,observation,project_id,task_id,review_task_id,spend_bot_id,works_for_bot_id,bot_id,experiment_id,variant,parent_execution_id,session_id,account_id,host_id,
 harness,model,config_ref,started_at,ended_at,data,directed_by,profile_id,profile_revision,pipeline_id,pipeline_revision,step_id,request_id,system_actor,definitions)
VALUES(sqlc.arg(id),sqlc.arg(kind),sqlc.arg(state),coalesce(sqlc.narg(observation)::observation,'confirmed'),sqlc.narg(project_id),sqlc.narg(task_id),sqlc.narg(review_task_id),sqlc.narg(spend_bot_id),sqlc.narg(works_for_bot_id),sqlc.narg(bot_id),
 sqlc.narg(experiment_id),sqlc.narg(variant),sqlc.narg(parent_execution_id),sqlc.narg(session_id),sqlc.narg(account_id),sqlc.narg(host_id),
 sqlc.narg(harness),sqlc.narg(model),sqlc.narg(config_ref),sqlc.narg(started_at),sqlc.narg(ended_at),coalesce(sqlc.narg(data)::jsonb,'{}'),
 sqlc.narg(directed_by),sqlc.narg(profile_id),sqlc.narg(profile_revision),sqlc.narg(pipeline_id),sqlc.narg(pipeline_revision),sqlc.narg(step_id),
 sqlc.narg(request_id),sqlc.narg(system_actor),coalesce(sqlc.narg(definitions)::jsonb,'[]'))
ON CONFLICT DO NOTHING RETURNING id;

-- name: ExecutionLockState :one
SELECT kind,state,observation,problem,started_at,ended_at FROM execution WHERE id=$1 FOR UPDATE;

-- name: ExecutionRetainTaskStopReceipt :exec
-- A late authenticated terminal receipt is evidence for task Stop without rewriting the prior execution result.
UPDATE execution
SET data = data || jsonb_build_object('taskStopReceipt', jsonb_build_object(
 'commandId', sqlc.arg(command_id)::text, 'status', sqlc.arg(status)::text))
WHERE id = sqlc.arg(execution_id) AND data @> '{"taskStopRequested":true}'
  AND NOT (data ? 'taskStopReceipt');

-- name: ExecutionRetainEnvironmentBlocker :exec
-- An avoided host also keeps the worker's reason and the report's place in the sequence, so a later success ends it.
UPDATE execution SET data = data || jsonb_build_object('environmentBlockers',
 coalesce(data->'environmentBlockers','{}') || jsonb_build_object(sqlc.arg(blocker)::text,true))
 || CASE WHEN sqlc.arg(blocker)::text = 'avoid_current_host'
  THEN jsonb_build_object('avoidHostReason', sqlc.arg(reason)::text, 'avoidHostSeq', nextval('fleet_seq'))
  ELSE '{}'::jsonb END
WHERE id=sqlc.arg(execution_id);

-- name: ExecutionBindReviewAlias :one
-- Updates only the alias metadata. Reuse must still be eligible at the write, after any intervening placement or stop.
UPDATE execution SET data = jsonb_set(data, '{reviewAliases}',
 CASE WHEN data->'reviewAliases' ? sqlc.arg(start_request)::text THEN data->'reviewAliases'
      ELSE coalesce(data->'reviewAliases', '[]'::jsonb) || jsonb_build_array(sqlc.arg(start_request)::text) END)
WHERE id = sqlc.arg(execution_id) AND tombstoned_at IS NULL
 AND (NOT sqlc.arg(waiting_only)::boolean OR (
   kind = 'agent_run' AND state = 'preparing' AND host_id IS NULL AND data->>'stopRequested' IS DISTINCT FROM 'true'))
RETURNING id;

-- name: TaskEnvironmentBlockers :many
-- An avoided host stays avoided until another run of the same project, started there after the report, succeeds. A
-- report stored without its place in the sequence counts from the start of the run that made it.
SELECT DISTINCT coalesce(e.host_id,'')::text AS host_id,
 (e.data->'environmentBlockers' @> '{"linux":true}')::boolean AS linux,
 (e.data->'environmentBlockers' @> '{"postgresql_fixture":true}')::boolean AS postgresql_fixture,
 (e.data->'environmentBlockers' @> '{"avoid_current_host":true}' AND NOT EXISTS (
   SELECT 1 FROM execution s JOIN command sc ON sc.execution_id=s.id AND sc.kind='start' AND sc.host_id=e.host_id
    AND sc.seq > coalesce((e.data->>'avoidHostSeq')::bigint,
     (SELECT max(oc.seq) FROM command oc WHERE oc.execution_id=e.id AND oc.kind='start'), e.seq)
   WHERE s.id<>e.id AND s.host_id=e.host_id AND s.project_id=e.project_id AND s.kind='agent_run' AND s.state='succeeded'
    AND s.observation='confirmed'))::boolean AS avoid_host,
 coalesce(e.data->>'avoidHostReason','')::text AS avoid_reason
FROM execution e WHERE e.task_id=$1 AND e.kind='agent_run' AND e.data ? 'environmentBlockers';

-- name: ExecutionMove :exec
-- One move: a success clears the problem; a failure without one records unknown:unreported (a later cause replaces it); an end keeps a known end time, else now; a reopened step loses its end.
UPDATE execution SET state=sqlc.arg(state),
 observation=coalesce(sqlc.narg(observation)::observation,observation),
 problem=CASE WHEN sqlc.arg(state)::execution_state='succeeded' THEN NULL
  WHEN sqlc.arg(state)::execution_state='failed' THEN coalesce(CASE WHEN sqlc.arg(set_problem)::boolean THEN nullif(sqlc.narg(problem)::text,'') ELSE problem END,'unknown:unreported')
  WHEN sqlc.arg(set_problem)::boolean THEN nullif(sqlc.narg(problem)::text,'') ELSE problem END,
 ended_at=CASE WHEN sqlc.arg(ends)::boolean THEN coalesce(ended_at,now()) WHEN sqlc.arg(reopens)::boolean THEN NULL ELSE ended_at END
WHERE id=sqlc.arg(id);

-- Execution record reads, updates and leaf totals (executions.go).

-- name: ExecutionByID :one
-- Look up the unique ID before the kind filter so RLS plans use the primary key.
SELECT * FROM (SELECT * FROM execution WHERE id=$1 LIMIT 1) e
WHERE e.kind IN ('agent_run','host_job');

-- name: ExecutionsByID :many
SELECT * FROM execution WHERE id=ANY(sqlc.arg(ids)::text[]) AND kind IN ('agent_run','host_job');

-- name: Executions :many
SELECT * FROM execution
WHERE kind IN ('agent_run','host_job')
 AND (sqlc.narg(session_id)::text IS NULL OR session_id=sqlc.narg(session_id)::text)
ORDER BY seq;

-- name: ExecutionWorkspacesOfSession :many
-- The session's runs and host jobs in order, with only the host and the workspace key inventoryTeardownOf needs
-- to pick the last run per workspace; it reads only those runs whole. It runs under GLOBAL during a host's
-- inventory, and reading every run's whole record there held GLOBAL for 29-36 s per inventory (A11, 2026-12-21:
-- 12-26 long bot sessions, 1.2-2.6 s each). A blank host reads every host's runs.
-- The workspace relation keeps the dispatch key available without reading the execution JSON.
SELECT e.id, coalesce(e.host_id, '')::text AS host_id, coalesce(w.workspace_key, '')::text AS workspace_key
FROM (
  SELECT id, host_id, kind, seq FROM execution
  WHERE session_id=sqlc.arg(session_id)::text
  OFFSET 0
) e
LEFT JOIN execution_workspace w ON w.execution_id = e.id
WHERE e.kind IN ('agent_run','host_job')
 AND (sqlc.arg(host_id)::text = '' OR e.host_id=sqlc.arg(host_id)::text)
ORDER BY e.seq;

-- name: ExecutionTurnsOfSession :many
-- The session's runs and host jobs in order, with only what a handoff's turn list and the next turn's routing read
-- (transcriptScoped, agentEnqueue). Both run under DISPATCH or the session's lock, and reading every run's whole
-- record there cost 63 MB of JSON per call on a bot session of 529 runs (2026-11-30, promote.enqueue 8.9 s).
-- A field of another JSON type than its reader expects reads as absent, as the record's lenient readers take it.
-- jsonb_to_record opens each run's data once: one -> per field decompressed it once per field (1.6 s against 0.2 s).
SELECT e.id, e.kind::text AS kind, e.state::text AS state, e.observation, coalesce(e.project_id, '')::text AS project_id, coalesce(e.host_id, '')::text AS host_id,
  (CASE WHEN jsonb_typeof(x.dispatch->'projectId') = 'string' THEN x.dispatch->>'projectId' ELSE '' END)::text AS dispatch_project_id,
  (CASE WHEN jsonb_typeof(x."agentConfig"->'harness') = 'string' THEN x."agentConfig"->>'harness' ELSE '' END)::text AS harness,
  (CASE WHEN jsonb_typeof(x.dispatch->'harness') = 'string' THEN x.dispatch->>'harness' ELSE coalesce(e.harness, '') END)::text AS dispatch_harness,
  (e.started_at IS NOT NULL OR coalesce(jsonb_typeof(x."startedAt"), 'null') <> 'null')::boolean AS started,
  (CASE WHEN jsonb_typeof(x.actor) = 'string' THEN x.actor#>>'{}' ELSE '' END)::text AS actor,
  (CASE WHEN jsonb_typeof(x."effectiveAccount"->'accountId') = 'string' THEN x."effectiveAccount"->>'accountId' ELSE coalesce(e.account_id, '') END)::text AS effective_account_id,
  (CASE WHEN jsonb_typeof(x."effectiveAccount"->'binding') = 'string' THEN x."effectiveAccount"->>'binding' ELSE '' END)::text AS effective_binding
FROM execution e
LEFT JOIN LATERAL jsonb_to_record(e.data) AS x(dispatch jsonb, "agentConfig" jsonb, "startedAt" jsonb, actor jsonb, "effectiveAccount" jsonb) ON true
WHERE e.kind IN ('agent_run','host_job') AND e.session_id = @session_id::text
ORDER BY e.seq;

-- name: ExecutionTurnNumber :one
-- The place of a run among its session's runs and host jobs, in the order of ExecutionTurnsOfSession.
SELECT count(*) FROM execution e
WHERE e.kind IN ('agent_run','host_job') AND e.session_id = @session_id::text AND e.seq <= (SELECT x.seq FROM execution x WHERE x.id = @id::text);

-- name: ExecutionActiveOfSession :one
-- The session's oldest open run or host job (agentActive), found by the state column: no ended run's row is read.
-- Reading every run to find it cost 45 MB and 2.8 s per call on a bot session of 391 runs (2026-11-30).
-- CASE keeps that order: a plain AND lets PostgreSQL test data before state, and it then loads the stored record of
-- every ended run (126 ms instead of 1 ms on a session of 556 such runs, once per queued message under DISPATCH, FLT-114 A11).
SELECT * FROM execution
WHERE kind IN ('agent_run','host_job') AND session_id=$1 AND state IN ('preparing','running','waiting')
 AND CASE WHEN state IN ('preparing','running','waiting') THEN NOT (data ? 'receiptHistoryOnly') ELSE false END
 AND (state <> 'preparing' OR wait_reason IS DISTINCT FROM 'bot-paused')
ORDER BY seq LIMIT 1;

-- name: PMRolloverBoundary :one
-- The next turn's sequence is also the first sequence of a new rollover interval.
-- Missing usage cannot trigger the token threshold. Started turns still count.
SELECT next.seq
FROM execution next
WHERE next.id = @execution_id::text AND next.session_id = @session_id::text
  AND EXISTS (
    SELECT 1 FROM execution e
    LEFT JOIN execution_totals t ON @input_limit::bigint > 0 AND t.execution_id = e.id
    WHERE e.session_id = next.session_id AND e.seq >= @since_seq::bigint AND e.seq < next.seq
      AND e.kind = 'agent_run' AND e.started_at IS NOT NULL AND e.tombstoned_at IS NULL
    HAVING count(*) >= @turn_limit::bigint
       OR (@input_limit::bigint > 0
           AND sum(coalesce(t.tokens_input, 0)::numeric + coalesce(t.tokens_cache_read, 0)) >= @input_limit)
  );

-- name: ExecutionStateOf :one
-- An execution's state and observation, both empty when there is none.
SELECT coalesce(e.state::text,'')::text AS state, coalesce(e.observation::text,'')::text AS observation, e.started_at
FROM (VALUES (1)) AS single(n) LEFT JOIN execution e ON e.id=$1;

-- name: ExecutionSessionHasOtherRun :one
-- Another agent run or host job of the session than id.
SELECT EXISTS (SELECT 1 FROM execution WHERE session_id= @session_id AND id<> @id AND kind IN ('agent_run','host_job'));

-- name: ExecutionPipelineRef :one
SELECT pipeline_id, pipeline_revision, step_id FROM execution WHERE id=$1;

-- name: ExecutionBotID :one
SELECT coalesce(bot_id, '')::text FROM execution WHERE id=$1;

-- name: ExecutionBot :one
-- The bot a run works for ('' for none), and whether the run works on a task outside the bot's conversations. A run
-- from before works_for_bot_id has its bot in bot_id or spend_bot_id only.
SELECT coalesce(e.works_for_bot_id, e.bot_id, e.spend_bot_id, '')::text AS bot, (s.bot_id IS NULL AND s.task_id IS NOT NULL)::bool AS worker
FROM execution e LEFT JOIN session s ON s.id = e.session_id WHERE e.id=$1;

-- name: TaskTextBot :one
-- The bot whose run wrote the task ('' for none), and so the text that Fleet puts at the head of every run on it: a run
-- that created the task, in any project, or the task it retries, or the last one that changed its title, expected
-- outcome or live check (audit field 'edited'). A person's later edit of the same field takes that run's place. An
-- edit of a retried task counts until the retry copied its text.
WITH RECURSIVE tasks(id, before) AS (
 SELECT sqlc.arg(task_id)::text, NULL::bigint
 UNION SELECT a.value#>>'{}', a.seq FROM tasks k JOIN audit_log a ON a.target='task:'||k.id AND a.field='retry_of'
), edits AS (
 SELECT DISTINCT ON (f.name) a.actor FROM tasks k
  JOIN audit_log a ON a.target='task:'||k.id AND a.field='edited' AND (k.before IS NULL OR a.seq < k.before)
  CROSS JOIN LATERAL jsonb_array_elements_text(CASE WHEN jsonb_typeof(a.value)='array' THEN a.value ELSE '[]'::jsonb END) f(name)
 WHERE f.name IN ('title','expectedOutcome','liveCheck') ORDER BY f.name, a.seq DESC
)
SELECT coalesce((SELECT nullif(coalesce(c.works_for_bot_id,c.bot_id,c.spend_bot_id),'') FROM execution c
 WHERE c.id IN (SELECT t.created_by_execution_id FROM tasks k JOIN task t ON t.id=k.id UNION SELECT substring(actor FROM '^execution:(.*)$') FROM edits)
  AND nullif(coalesce(c.works_for_bot_id,c.bot_id,c.spend_bot_id),'') IS NOT NULL LIMIT 1),'')::text;

-- name: ExecutionTakesTaskBot :exec
-- The task's text is read when the run is placed, so a bot's edit since the insert makes a free run the bot's.
UPDATE execution SET works_for_bot_id=sqlc.arg(bot)::text WHERE id=sqlc.arg(id) AND coalesce(works_for_bot_id,bot_id,spend_bot_id,'')='';

-- name: ExecutionBehalfBot :one
-- The bot on whose behalf a new run works ('' for none): the bot whose conversation it is, else the bot that wrote its
-- task (TaskTextBot), else that of the runs that started it (final: a person has none). A start by Fleet alone (starter
-- 'fleet:<reason>') takes the bot of its parent, else that of the run that opened, delegated or forked its conversation,
-- else that of the run that asked for its experiment.
-- The ids are read into an array first: under row security substring() and ->> are not leakproof, so a join on them
-- cannot use the key of execution and read the whole table for each new run and tool call.
SELECT coalesce(
 (SELECT s.bot_id FROM session s WHERE s.id=sqlc.narg(session_id)),
 nullif(sqlc.arg(task_bot)::text,''),
 CASE WHEN EXISTS(SELECT 1 FROM unnest(sqlc.arg(starters)::text[]) a WHERE a NOT LIKE 'fleet:%') THEN coalesce(
  (SELECT nullif(coalesce(m.works_for_bot_id,m.bot_id,m.spend_bot_id),'') FROM execution m WHERE m.id = ANY(ARRAY(SELECT substring(a FROM '^execution:(.*)$') FROM unnest(sqlc.arg(starters)::text[]) a))
   AND nullif(coalesce(m.works_for_bot_id,m.bot_id,m.spend_bot_id),'') IS NOT NULL LIMIT 1),'') END,
 (SELECT nullif(coalesce(p.works_for_bot_id,p.bot_id,p.spend_bot_id),'') FROM execution p WHERE p.id=sqlc.narg(parent_execution_id)),
 (SELECT nullif(coalesce(o.works_for_bot_id,o.bot_id,o.spend_bot_id),'') FROM execution o
  WHERE o.id = ANY(ARRAY(SELECT unnest(ARRAY[s.created_by_execution_id,s.parent_execution_id,s.payload->'forkOf'->>'executionId']) FROM session s WHERE s.id=sqlc.narg(session_id)))
   AND nullif(coalesce(o.works_for_bot_id,o.bot_id,o.spend_bot_id),'') IS NOT NULL LIMIT 1),
 (SELECT nullif(coalesce(r.works_for_bot_id,r.bot_id,r.spend_bot_id),'') FROM experiment x JOIN execution r ON r.id=x.requested_by_execution WHERE x.id=sqlc.narg(experiment_id)),
 '')::text;

-- name: SessionLatestRun :one
SELECT id FROM execution WHERE session_id=$1 AND kind='agent_run' ORDER BY seq DESC LIMIT 1;

-- name: SessionBotID :one
SELECT coalesce(bot_id, '')::text FROM session WHERE id=$1;

-- name: SessionLatestExecutionBotID :one
SELECT coalesce(bot_id, '')::text FROM execution WHERE session_id=$1 AND bot_id IS NOT NULL ORDER BY seq DESC LIMIT 1;

-- name: ExecutionUpdate :exec
-- executionPutRaw's write of an existing run: its columns and the open rest in data, keeping the trace of its first write.
UPDATE execution SET observation= @observation, project_id= sqlc.narg(project_id), task_id=coalesce(task_id, sqlc.narg(task_id)), bot_id=coalesce(bot_id, sqlc.narg(bot_id)), experiment_id= sqlc.narg(experiment_id),
 variant= sqlc.narg(variant), parent_execution_id= sqlc.narg(parent_execution_id), session_id= sqlc.narg(session_id), account_id= sqlc.narg(account_id),
 host_id= sqlc.narg(host_id), harness= sqlc.narg(harness), model= sqlc.narg(model), config_ref= @config_ref, started_at= sqlc.narg(started_at), ended_at= sqlc.narg(ended_at),
 data= jsonb_delete(@data::jsonb, 'directedBy') || jsonb_strip_nulls(jsonb_build_object('traceparent',data->'traceparent','traceActor',data->'traceActor','actingSession',data->'actingSession','directedBy',coalesce(data->'directedBy',to_jsonb(directed_by)))),
 profile_id=coalesce(sqlc.narg(profile_id),profile_id), profile_revision=coalesce(sqlc.narg(profile_revision),profile_revision),
 pipeline_id=coalesce(sqlc.narg(pipeline_id),pipeline_id), pipeline_revision=coalesce(sqlc.narg(pipeline_revision),pipeline_revision), step_id=coalesce(sqlc.narg(step_id),step_id)
 WHERE id= @id;

-- name: ExecutionDefinitions :exec
UPDATE execution SET definitions= @definitions, profile_id=coalesce(sqlc.narg(profile_id),profile_id), profile_revision=coalesce(sqlc.narg(profile_revision),profile_revision),
 pipeline_id=coalesce(sqlc.narg(pipeline_id),pipeline_id), pipeline_revision=coalesce(sqlc.narg(pipeline_revision),pipeline_revision) WHERE id= @id;

-- name: ExecutionTaskOf :one
-- The task of an execution, when the task exists.
SELECT e.task_id FROM execution e JOIN task k ON k.id=e.task_id WHERE e.id=$1;

-- name: ExecutionLockKind :one
-- Locks an execution before its totals (parent before totals, the order every totals writer takes).
SELECT kind::text FROM execution WHERE id=$1 FOR UPDATE;

-- name: TotalsConfirmedUsage :exec
-- The totals row of accepted native usage, without completion or process resources.
INSERT INTO execution_totals(execution_id,project_id,directed_by,billing_basis,computed_at)
 SELECT id,project_id,directed_by,CASE
 WHEN account_id IS NOT NULL AND NOT coalesce((SELECT m.is_api_conn FROM fleet_exec_conn_meta('',account_id) m),false) THEN 'subscription'
 WHEN kind IN ('agent_run','child_agent','tool_run') THEN 'metered' ELSE 'unavailable' END,now()
 FROM execution WHERE id=$1
 ON CONFLICT(execution_id) DO UPDATE SET project_id=excluded.project_id,directed_by=excluded.directed_by,
 computed_at=now();

-- name: TotalsWrite :exec
-- The totals row of a leaf execution, merged so a receipt and process.closed converge in any order; the wall time is
-- measured when the run has both ends, unless it was abandoned (it ended when given up).
INSERT INTO execution_totals(execution_id,project_id,directed_by,billing_basis,wall_ms,wall_ms_basis,computed_at)
 SELECT id,project_id,directed_by,
  CASE
   WHEN account_id IS NOT NULL AND NOT coalesce((SELECT m.is_api_conn FROM fleet_exec_conn_meta('', account_id) m), false) THEN 'subscription'
   WHEN kind IN ('agent_run','child_agent','tool_run') THEN 'metered'
   ELSE 'unavailable'
  END,
  CASE WHEN started_at IS NOT NULL AND ended_at IS NOT NULL AND problem IS DISTINCT FROM 'unknown:abandoned' THEN greatest(0,(extract(epoch FROM ended_at-started_at)*1000)::bigint) END,
  CASE WHEN started_at IS NOT NULL AND ended_at IS NOT NULL AND problem IS DISTINCT FROM 'unknown:abandoned' THEN 'measured' ELSE 'unavailable' END,
  now()
 FROM execution WHERE id= @id::text
 ON CONFLICT(execution_id) DO UPDATE SET
  project_id=excluded.project_id,
  directed_by=coalesce(excluded.directed_by,execution_totals.directed_by),
  billing_basis=CASE WHEN execution_totals.billing_basis='metered' AND execution_totals.connection_cost IS NOT NULL THEN 'metered' ELSE excluded.billing_basis END,
  wall_ms=CASE WHEN (SELECT problem FROM execution WHERE id= @id::text)='unknown:abandoned' THEN NULL ELSE coalesce(excluded.wall_ms,execution_totals.wall_ms) END,
  wall_ms_basis=CASE WHEN (SELECT problem FROM execution WHERE id= @id::text)='unknown:abandoned' THEN 'unavailable' WHEN coalesce(excluded.wall_ms,execution_totals.wall_ms) IS NOT NULL THEN 'measured' ELSE 'unavailable' END,
  computed_at=now();

-- name: TotalsModel :exec
-- The model the harness reports (migration 45).
SELECT fleet_write_model(@id::text);

-- name: TotalsTokens :exec
-- Tokens from the harness's usage report (migrations 40, 44, 50).
SELECT fleet_write_tokens(@id::text);

-- name: TotalsNativeObservations :exec
SELECT fleet_write_native_observations(@id::text);

-- name: TotalsRateLimit :exec
-- The last rate-limit reading of the execution.
UPDATE execution_totals SET rate_limit_last=r.payload->'data',rate_limit_last_basis='measured'
 FROM (SELECT payload FROM event WHERE NOT delta AND execution_id= @id::text AND type='limit_reading' ORDER BY seq DESC LIMIT 1) r WHERE execution_id= @id::text;

-- name: TotalsProcessClosed :exec
-- The process resources of the last process.closed event; tool calls for an agent run (kind).
WITH pc AS (
 SELECT payload->'data'->'resources' AS r
 FROM event
 WHERE NOT delta AND execution_id= @id::text AND type='process.closed'
 ORDER BY seq DESC LIMIT 1
), parsed AS (
 SELECT
  jsonb_typeof(r)='object' AS has_obj,
  fleet_token_count(r->'cpuMs') AS cpu_ms,
  fleet_token_count(r->'peakMemoryBytes') AS peak_mem,
  fleet_token_count(r->'activeMs') AS active_ms,
  fleet_token_count(r->'turnCount') AS turn_count,
  CASE WHEN jsonb_typeof(r->'cpuMissingReason')='string' THEN r->>'cpuMissingReason' END AS cpu_reason,
  CASE WHEN jsonb_typeof(r->'memoryMissingReason')='string' THEN r->>'memoryMissingReason' END AS mem_reason,
  CASE WHEN @kind::text='agent_run' AND jsonb_typeof(r)='object' THEN
   jsonb_strip_nulls(jsonb_build_object(
    'byTool', CASE WHEN jsonb_typeof(r->'toolCalls')='object' THEN r->'toolCalls' ELSE '{}'::jsonb END,
    'other', CASE WHEN jsonb_typeof(r->'toolCallsOther')='object' THEN r->'toolCallsOther' END
   ))
  END AS tool_calls
 FROM pc
)
UPDATE execution_totals t SET
 cpu_ms=coalesce(p.cpu_ms,t.cpu_ms),
 cpu_ms_basis=CASE WHEN coalesce(p.cpu_ms,t.cpu_ms) IS NOT NULL THEN 'measured' ELSE t.cpu_ms_basis END,
 cpu_missing_reason=CASE
  WHEN coalesce(p.cpu_ms,t.cpu_ms) IS NOT NULL THEN NULL
  WHEN p.has_obj THEN coalesce(p.cpu_reason,t.cpu_missing_reason)
  ELSE coalesce(t.cpu_missing_reason,'executor_version')
 END,
 peak_memory_bytes=coalesce(p.peak_mem,t.peak_memory_bytes),
 peak_memory_bytes_basis=CASE WHEN coalesce(p.peak_mem,t.peak_memory_bytes) IS NOT NULL THEN 'measured' ELSE t.peak_memory_bytes_basis END,
 memory_missing_reason=CASE
  WHEN coalesce(p.peak_mem,t.peak_memory_bytes) IS NOT NULL THEN NULL
  WHEN p.has_obj THEN coalesce(p.mem_reason,t.memory_missing_reason)
  ELSE coalesce(t.memory_missing_reason,'executor_version')
 END,
 active_ms=coalesce(p.active_ms,t.active_ms),
 active_ms_basis=CASE WHEN coalesce(p.active_ms,t.active_ms) IS NOT NULL THEN 'measured' ELSE t.active_ms_basis END,
 turn_count=coalesce(p.turn_count,t.turn_count),
 turn_count_basis=CASE WHEN coalesce(p.turn_count,t.turn_count) IS NOT NULL THEN 'measured' ELSE t.turn_count_basis END,
 tool_calls=coalesce(p.tool_calls,t.tool_calls),
 tool_calls_basis=CASE WHEN coalesce(p.tool_calls,t.tool_calls) IS NOT NULL THEN 'measured' ELSE t.tool_calls_basis END,
 computed_at=now()
FROM parsed p
WHERE t.execution_id= @id::text;

-- name: ExecutionEnded :exec
-- The end of an agent run, one event with a fixed id.
INSERT INTO event(id,execution_id,session_id,project_id,type,at,payload) SELECT 'ended:'||e.id,e.id,e.session_id,e.project_id,'execution.ended',
 coalesce(e.ended_at,now()),jsonb_build_object('data',jsonb_build_object('fleetNormalized',jsonb_build_object('blocks','[]'::jsonb)))
 FROM execution e WHERE e.id=$1 AND e.kind='agent_run' ON CONFLICT(id) DO NOTHING;

-- name: StoppedRequestBefore :one
-- The text of the request whose run came just before this one in its session, when a stop cancelled that
-- run; nothing otherwise. Its native session still holds that request unanswered (F21).
SELECT coalesce(m.text,'')::text AS text
FROM (SELECT p.id, p.state, p.data FROM execution p JOIN execution c ON c.id = @execution_id::text
      WHERE p.kind = 'agent_run' AND p.session_id = c.session_id AND p.seq < c.seq
      ORDER BY p.seq DESC LIMIT 1) prev
JOIN message m ON m.execution_id = prev.id
WHERE prev.state = 'cancelled' AND prev.data->>'stopRequested' = 'true'
ORDER BY m.seq LIMIT 1;

-- name: ReceiptProcessClosedAt :one
-- Match the same start command, including legacy receipts that sent the close separately.
SELECT at FROM event
WHERE execution_id = @execution_id AND type = 'process.closed' AND NOT delta AND tombstoned_at IS NULL
  AND id = 'event:' || @execution_id || ':' || @command_id::text || '-' || event_seq::text
ORDER BY seq DESC LIMIT 1;

-- name: ReceiptHasNewerSessionTurn :one
-- A cancelled automatic replacement that never reached a host owns no native session state.
SELECT EXISTS (
 SELECT 1 FROM execution old JOIN execution newer ON newer.session_id=old.session_id AND newer.seq>old.seq
 WHERE old.id=$1 AND newer.kind='agent_run' AND newer.tombstoned_at IS NULL
  AND NOT (newer.state='cancelled' AND newer.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded')
)::boolean;

-- name: ExecutionUnhandedStarts :many
SELECT DISTINCT ON (e.id) e.id AS execution_id, c.status::text AS status, c.stop_detail,
 coalesce(CASE WHEN e.data->>'handoffPlacedAt' ~ '^[0-9]{1,15}$'
   THEN to_timestamp((e.data->>'handoffPlacedAt')::float8 / 1000) END,
   LEAST(c.updated_at, sqlc.arg(coordinator_started)::timestamptz))::timestamptz AS placed_at
FROM execution e JOIN command c ON c.execution_id=e.id AND c.host_id=e.host_id
WHERE e.id=ANY(sqlc.arg(execution_ids)::text[]) AND c.kind='start'
 AND c.handed_out=false AND c.status IN ('pending','stopped')
ORDER BY e.id, c.seq DESC;

-- name: ExecutionProcessClosed :one
-- A retained process.closed event means the run's process ended.
SELECT EXISTS (
 SELECT 1 FROM event WHERE execution_id = @execution_id AND type = 'process.closed' AND NOT delta AND tombstoned_at IS NULL
)::boolean;

-- name: TaskRunBudgetCandidates :many
-- Tasks the reconciler checks: those holding an open run-budget Problem (any state, so a finished task's stop
-- closes) and unfinished tasks with a task-bound agent_run. Every branch is index-driven; the set is bounded by
-- open Problems and unfinished tasks, so it is read whole (no limit leaves a task unchecked).
SELECT c.id::text FROM (
  SELECT substr(p.cause, length('task-run-budget:') + 1) AS id FROM problem p
  WHERE p.state = 'open' AND p.cause LIKE 'task-run-budget:%'
  UNION
  SELECT t.id FROM task t
  WHERE t.tombstoned_at IS NULL AND t.state IN ('queued','in_progress','waiting','paused')
    AND (EXISTS (SELECT 1 FROM execution e WHERE e.task_id = t.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL)
      OR EXISTS (SELECT 1 FROM execution e WHERE e.review_task_id = t.id AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL))
  UNION
  -- LATERAL with LIMIT keeps the step lookup per pipeline run on execution_parent (no hash of all steps); under row
  -- security data->>'pipelineRunId' cannot be an index key.
  SELECT t.id FROM task t
  CROSS JOIN LATERAL (SELECT 1 AS one FROM execution p
    CROSS JOIN LATERAL (SELECT 1 AS one FROM execution s JOIN execution e ON e.parent_execution_id = s.id
      WHERE s.parent_execution_id = p.id AND s.kind = 'pipeline_step' AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL LIMIT 1) step
    WHERE p.task_id = t.id AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL LIMIT 1) bound
  WHERE t.tombstoned_at IS NULL AND t.state IN ('queued','in_progress','waiting','paused')
) c
ORDER BY c.id;

-- name: ExecutionMarkNativeLaunchRejected :exec
-- Mark a rejected native launch excluded as soon as rejection is observed and before replacement admission.
UPDATE execution
SET data = data || '{"nativeLaunchRejected":true}'::jsonb
WHERE id = @id::text;

-- name: ExecutionSiteProofRetain :exec
-- Keeps a run's verified browser-session observation on the run (data.siteProof by target). Same grant generation:
-- the union of the retained and reported pages (first seen first, at most 64); a new generation replaces them. Only
-- the host running the execution writes it, and a report that adds no page (or meets a full list) writes nothing.
UPDATE execution SET data = jsonb_set(coalesce(data, '{}'), '{siteProof}',
  coalesce(data->'siteProof', '{}') || jsonb_build_object(sqlc.arg(target_id)::text,
    sqlc.arg(observation)::jsonb || jsonb_build_object('verifiedPaths',
      CASE WHEN (data->'siteProof'->(sqlc.arg(target_id)::text)->>'generation') = sqlc.arg(generation)::text THEN
        (SELECT coalesce(jsonb_agg(p ORDER BY first), '[]') FROM (SELECT p, min(o) AS first FROM (
          SELECT a.p, a.o FROM jsonb_array_elements_text(data->'siteProof'->(sqlc.arg(target_id)::text)->'verifiedPaths') WITH ORDINALITY AS a(p, o)
          UNION ALL SELECT b.p, 1000 + b.o FROM jsonb_array_elements_text(sqlc.arg(observation)::jsonb->'verifiedPaths') WITH ORDINALITY AS b(p, o)
        ) all_paths GROUP BY p ORDER BY first LIMIT 64) kept)
      ELSE sqlc.arg(observation)::jsonb->'verifiedPaths' END)))
WHERE id = sqlc.arg(execution_id) AND project_id = sqlc.arg(project_id) AND host_id = sqlc.arg(host_id)
  AND ((data->'siteProof'->(sqlc.arg(target_id)::text)->>'generation') IS DISTINCT FROM sqlc.arg(generation)::text OR (
    NOT ((data->'siteProof'->(sqlc.arg(target_id)::text)->'verifiedPaths') @> (sqlc.arg(observation)::jsonb->'verifiedPaths'))
    AND coalesce(jsonb_array_length(data->'siteProof'->(sqlc.arg(target_id)::text)->'verifiedPaths'), 0) < 64));

-- name: ExecutionSiteProof :one
-- The browser-session observations ExecutionSiteProofRetain kept on the run, by target.
SELECT coalesce(data->'siteProof', '{}')::jsonb AS site_proof FROM execution WHERE id = sqlc.arg(execution_id);

-- name: TaskRunBudgetRuns :many
-- The run count of the open run-budget Problem of an open task while no live non-tool run of the task (a pipeline
-- run or step included), nor a live reviewer run attributed to it by review_task_id, is preparing or running
-- (sqlRunBudgetRuns in sql_builder.go).
SELECT (pb.data->>'count')::bigint AS runs FROM problem pb
JOIN task t ON t.id = @task_id::text AND t.state::text IN ('queued', 'in_progress', 'waiting', 'paused')
WHERE pb.cause = 'task-run-budget:' || @task_id::text AND pb.state = 'open' AND pb.tombstoned_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id = @task_id::text AND e.kind <> 'tool_run' AND e.state IN ('preparing', 'running') AND e.tombstoned_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.review_task_id = @task_id::text AND e.state IN ('preparing', 'running') AND e.tombstoned_at IS NULL)
LIMIT 1;

-- name: TaskAgentRuns :many
-- The agent runs of a task that really started, oldest first: its writers, its reviewers and the agent steps of its
-- pipeline runs. A copy or a replaced launch of the same run counts once. Each branch of runs uses its own index.
-- A step's runs are found by their parent: under row security data->>'pipelineRunId' cannot be an index key.
WITH runs AS (
  SELECT x.id FROM execution x WHERE x.task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.parent_execution_id = ANY(ARRAY(
    SELECT s.id FROM execution s WHERE s.kind = 'pipeline_step' AND s.parent_execution_id = ANY(ARRAY(
      SELECT p.id FROM execution p WHERE p.task_id = @task_id::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL))))
)
SELECT e.id, e.state::text AS state, coalesce(e.problem, '')::text AS problem, e.started_at::timestamptz AS started_at, e.ended_at,
  -- A reviewer that an agent of the task starts for the task itself has task_id and no review_task_id.
  (CASE WHEN e.review_task_id = @task_id::text OR EXISTS (SELECT 1 FROM review_result_work w WHERE w.execution_id = e.id) THEN 'review'
        WHEN e.task_id IS DISTINCT FROM @task_id::text THEN 'step' ELSE 'work' END)::text AS kind
FROM runs JOIN LATERAL (SELECT * FROM execution e WHERE e.id = runs.id OFFSET 0) e ON true
WHERE e.kind = 'agent_run' AND e.started_at IS NOT NULL AND e.tombstoned_at IS NULL
  AND NOT e.data ?| ARRAY['hostFaultOf', 'resumeReplacedBy', 'nativeLaunchRejected']
ORDER BY e.started_at, e.id;

-- name: TaskRunFacts :many
-- What the runs of a task changed, each fact once at the time it was first recorded: the same head, verdict or file again is
-- no change. Receipts are read by their generated source key (TaskLatestPublishedPR).
SELECT kind::text AS kind, ref::text AS ref, min(at)::timestamptz AS at FROM (
  SELECT CASE a.field WHEN 'mark_ready' THEN 'ready' WHEN 'request_merge' THEN 'merge' ELSE 'head' END AS kind,
    lower(a.value->>'headSha') AS ref, a.at
  FROM (SELECT id FROM execution WHERE task_id = @task_id::text AND tombstoned_at IS NULL) source
  CROSS JOIN LATERAL (
    SELECT p.field, p.at, p.value FROM audit_log p
    WHERE p.publishing_receipt_source_key = md5(source.id) AND p.target LIKE 'publishing:%'
      AND p.field IN ('publish_draft', 'republish_draft', 'mark_ready', 'request_merge')
    OFFSET 0
  ) a
  WHERE a.value->>'sourceExecutionId' = source.id AND coalesce(a.value->>'outcome', 'completed') = 'completed'
    AND coalesce(a.value->>'error', '') = '' AND coalesce(a.value->>'headSha', '') <> ''
  UNION ALL
  SELECT 'verdict', trim(w.verdict || ' ' || lower(coalesce(w.review_head, ''))), coalesce(e.ended_at, w.delivered_at)
  FROM (SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
    UNION SELECT x.id FROM execution x WHERE x.task_id = @task_id::text) reviewer
  JOIN execution e ON e.id = reviewer.id JOIN review_result_work w ON w.execution_id = e.id
  WHERE e.tombstoned_at IS NULL AND w.verdict <> ''
  UNION ALL
  SELECT 'file', a.name || ' ' || left(a.content_hash, 12), a.created_at FROM (
    -- Each branch uses its own index; one condition with OR reads the whole table.
    SELECT x.* FROM artifact x WHERE x.task_id = @task_id::text
    UNION ALL
    SELECT x.* FROM execution e JOIN artifact x ON x.execution_id = e.id WHERE e.task_id = @task_id::text AND x.task_id IS NULL
  ) a
  WHERE a.state = 'stored' AND a.role = 'original' AND a.required
    AND a.tombstoned_at IS NULL AND a.deleted_at IS NULL AND a.name NOT LIKE 'mcp-lifecycle-%'
  UNION ALL
  SELECT 'replan', id, at FROM audit_log
  WHERE target = 'task:' || @task_id::text AND field = 'review-replan' AND value->>'Applied' = 'true'
) facts WHERE at IS NOT NULL
GROUP BY kind, ref ORDER BY 3, 1, 2;

-- name: TaskRunSignalled :one
-- Whether the signal was given since it was last cleared, when somebody last closed it, and the first failed review of the
-- series it was last given for. Records of the former hard stop count as given.
SELECT EXISTS (SELECT 1 FROM audit_log a WHERE a.target = 'task:' || @task_id::text AND a.field = 'run-budget'
    AND a.seq > coalesce((SELECT max(b.seq) FROM audit_log b WHERE b.target = 'task:' || @task_id::text AND b.field = 'run-budget-cleared'), 0))::boolean AS signalled,
  coalesce((SELECT max(p.closed_at) FROM problem p WHERE p.cause = 'task-run-budget:' || @task_id::text AND p.state = 'closed'), 'epoch')::timestamptz AS closed_at,
  coalesce((SELECT a.value->>'executionId' FROM audit_log a WHERE a.target = 'task:' || @task_id::text AND a.field = 'run-budget-reviews'
    ORDER BY a.seq DESC LIMIT 1), '')::text AS reviews_from;
