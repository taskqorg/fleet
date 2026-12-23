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
UPDATE execution SET data = data || jsonb_build_object('environmentBlockers',
 coalesce(data->'environmentBlockers','{}') || jsonb_build_object(sqlc.arg(blocker)::text,true))
WHERE id=sqlc.arg(execution_id);

-- name: ExecutionBindReviewAlias :one
-- Updates only the alias metadata. Reuse must still be eligible at the write, after any intervening placement or stop.
UPDATE execution SET data = jsonb_set(data, '{reviewAliases}',
 CASE WHEN data->'reviewAliases' ? sqlc.arg(start_request)::text THEN data->'reviewAliases'
      ELSE coalesce(data->'reviewAliases', '[]'::jsonb) || jsonb_build_array(sqlc.arg(start_request)::text) END)
WHERE id = sqlc.arg(execution_id) AND tombstoned_at IS NULL
 AND (NOT sqlc.arg(waiting_only)::boolean OR (
   kind = 'agent_run' AND state = 'preparing' AND host_id IS NULL AND data->>'stopRequested' IS DISTINCT FROM 'true'))
RETURNING coalesce(data->>'reviewLastSlot' = 'true', false)::boolean AS last_slot;

-- name: TaskEnvironmentBlockers :many
SELECT DISTINCT coalesce(host_id,'')::text AS host_id,
 (data->'environmentBlockers' @> '{"linux":true}')::boolean AS linux,
 (data->'environmentBlockers' @> '{"avoid_current_host":true}')::boolean AS avoid_host
FROM execution WHERE task_id=$1 AND kind='agent_run' AND data ? 'environmentBlockers';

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
SELECT * FROM execution WHERE id=$1 AND kind IN ('agent_run','host_job');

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
SELECT e.id, coalesce(e.host_id, '')::text AS host_id,
  (CASE WHEN jsonb_typeof(x.dispatch->'workspaceKey') = 'string' THEN x.dispatch->>'workspaceKey' ELSE '' END)::text AS workspace_key
FROM execution e, jsonb_to_record(e.data) AS x(dispatch jsonb)
WHERE e.kind IN ('agent_run','host_job') AND e.session_id=sqlc.arg(session_id)::text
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
SELECT coalesce(e.state::text,'')::text AS state, coalesce(e.observation::text,'')::text AS observation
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

-- name: ExecutionBehalfBot :one
-- The bot on whose behalf a new run works ('' for none): the bot whose conversation it is, else the bot of the run that
-- created its task, in any project, else that of the runs that started the turn (final: a person has none), else that
-- of its parent, else that of the run that opened, delegated or forked its conversation, else that of the run that
-- asked for its experiment.
SELECT coalesce(
 (SELECT s.bot_id FROM session s WHERE s.id=sqlc.narg(session_id)),
 (SELECT nullif(coalesce(c.works_for_bot_id,c.bot_id,c.spend_bot_id),'') FROM task t JOIN execution c ON c.id=t.created_by_execution_id WHERE t.id=sqlc.narg(task_id)),
 CASE WHEN cardinality(sqlc.arg(starters)::text[]) > 0 THEN coalesce(
  (SELECT nullif(coalesce(m.works_for_bot_id,m.bot_id,m.spend_bot_id),'') FROM execution m WHERE m.id IN (SELECT substring(a FROM '^execution:(.*)$') FROM unnest(sqlc.arg(starters)::text[]) a)
   AND nullif(coalesce(m.works_for_bot_id,m.bot_id,m.spend_bot_id),'') IS NOT NULL LIMIT 1),'') END,
 (SELECT nullif(coalesce(p.works_for_bot_id,p.bot_id,p.spend_bot_id),'') FROM execution p WHERE p.id=sqlc.narg(parent_execution_id)),
 (SELECT nullif(coalesce(o.works_for_bot_id,o.bot_id,o.spend_bot_id),'') FROM session s JOIN execution o
   ON o.id IN (s.created_by_execution_id,s.parent_execution_id,s.payload->'forkOf'->>'executionId')
  WHERE s.id=sqlc.narg(session_id) AND nullif(coalesce(o.works_for_bot_id,o.bot_id,o.spend_bot_id),'') IS NOT NULL LIMIT 1),
 (SELECT nullif(coalesce(r.works_for_bot_id,r.bot_id,r.spend_bot_id),'') FROM experiment x JOIN execution r ON r.id=x.requested_by_execution WHERE x.id=sqlc.narg(experiment_id)),
 '')::text;

-- name: TurnContinues :many
-- The runs whose work a turn of Fleet's own goes on with, by the requests that it answers: the run that it replaces, the
-- one that asked the question, delegated the child or opened the conversation that ended. Any other request has none.
WITH request AS (
 SELECT coalesce(m.request_id, k.id) AS id FROM unnest(@request_ids::text[]) k(id)
 LEFT JOIN queued_message m ON m.id = substring(k.id FROM '^fold:(.*)$')
)
SELECT run.id::text AS id FROM (SELECT coalesce(
  substring(r.id FROM '^native-reset:(.*)$'), substring(r.id FROM '^project-transition:(.*)$'),
  (SELECT q.execution_id FROM question q WHERE q.id=substring(r.id FROM '^reply:(.*)$')),
  (SELECT d.delegation->>'parentExecutionId' FROM execution d WHERE d.delegation IS NOT NULL AND d.delegation->>'id'=substring(r.id FROM '^child-result:(.*)$') LIMIT 1),
  (SELECT s.created_by_execution_id FROM execution c JOIN session s ON s.id=c.session_id
   WHERE c.id=regexp_replace(substring(r.id FROM '^wake:(.*)$'),'^(review-result|receipt-restored):',''))) AS id FROM request r) run
WHERE run.id IS NOT NULL;

-- name: SessionBotID :one
SELECT coalesce(bot_id, '')::text FROM session WHERE id=$1;

-- name: SessionLatestExecutionBotID :one
SELECT coalesce(bot_id, '')::text FROM execution WHERE session_id=$1 AND bot_id IS NOT NULL ORDER BY seq DESC LIMIT 1;

-- name: ExecutionUpdate :exec
-- executionPutRaw's write of an existing run: its columns and the open rest in data, keeping the trace of its first write.
UPDATE execution SET observation= @observation, project_id= sqlc.narg(project_id), task_id=coalesce(task_id, sqlc.narg(task_id)), bot_id=coalesce(bot_id, sqlc.narg(bot_id)), experiment_id= sqlc.narg(experiment_id),
 variant= sqlc.narg(variant), parent_execution_id= sqlc.narg(parent_execution_id), session_id= sqlc.narg(session_id), account_id= sqlc.narg(account_id),
 host_id= sqlc.narg(host_id), harness= sqlc.narg(harness), model= sqlc.narg(model), config_ref= @config_ref, started_at= sqlc.narg(started_at), ended_at= sqlc.narg(ended_at),
 data= jsonb_delete(@data::jsonb, 'directedBy') || jsonb_strip_nulls(jsonb_build_object('traceparent',data->'traceparent','traceActor',data->'traceActor','directedBy',coalesce(data->'directedBy',to_jsonb(directed_by)))),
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
 SELECT payload->'data'->'resources' AS r, updated_at
 FROM event
 WHERE NOT delta AND execution_id= @id::text AND type='process.closed'
 ORDER BY seq DESC LIMIT 1
), parsed AS (
 SELECT
  jsonb_typeof(r)='object' AS has_obj,
  fleet_token_count(r->'cpuMs') AS cpu_ms,
  fleet_token_count(r->'peakMemoryBytes') AS peak_mem,
  fleet_token_count(r->'memoryNearPeakMs') AS near_peak_ms,
  updated_at,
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
 memory_near_peak_ms=CASE WHEN p.peak_mem > 0 AND @kind::text IN ('agent_run','host_job') THEN p.near_peak_ms END,
 memory_sample_at=CASE WHEN p.peak_mem > 0 AND p.near_peak_ms IS NOT NULL AND @kind::text IN ('agent_run','host_job') THEN p.updated_at END,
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

-- name: TaskAgentRunCount :one
-- Non-tombstoned agent_run executions counted once per task over its lifetime (writer, reviewer, replan, recovery
-- and agent steps of pipeline runs bound to the task); no narrowing, answer or replan resets it. Not counted:
-- host-fault attempt copies, rejected native launches, runs cancelled because review is not converging, and runs
-- that failed in preparation before the agent started. With with_pending_rejected a rejected native launch whose
-- replacement (nativeResumeOf) is not admitted yet still counts. Not counted either: a released slot, a run cancelled
-- as superseded before any handout (never started, confirmed, every start command unhanded, or unplaced - no host, only unhanded stop commands; missing
-- command history is not provable); with with_released it still counts, as for an automatic admission (task-lifecycle.md#run-budget).
-- Each branch of runs uses its own index (task_id, review_task_id, pipelineRunId; execution_data).
-- Share visible string replacement keys across release checks in this count. The producer is read only when
-- the command history could release a slot. Pending rejection has its own live-only replacement rule.
WITH runs AS (
  SELECT x.id FROM execution x WHERE x.task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.data ? 'pipelineRunId' AND x.data->>'pipelineRunId' = ANY(ARRAY(
    SELECT p.id FROM execution p WHERE p.task_id = @task_id::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL))
),
visible_replacement_keys AS MATERIALIZED (
  SELECT CASE WHEN jsonb_typeof(r.data->'hostFaultOf') = 'string' THEN r.data->>'hostFaultOf' END AS host_fault_of,
         CASE WHEN jsonb_typeof(r.data->'nativeResumeOf') = 'string' THEN r.data->>'nativeResumeOf' END AS native_resume_of
  FROM execution r
  WHERE jsonb_typeof(r.data->'hostFaultOf') = 'string' OR jsonb_typeof(r.data->'nativeResumeOf') = 'string'
)
SELECT count(*)::bigint
FROM runs JOIN LATERAL (SELECT * FROM execution e WHERE e.id = runs.id OFFSET 0) e ON true
WHERE e.kind = 'agent_run'
  AND e.tombstoned_at IS NULL
  AND NOT (e.data ? 'hostFaultOf')
  AND NOT (e.data ? 'resumeReplacedBy')
  AND NOT (e.state = 'cancelled' AND coalesce(e.data->>'automaticStop', '') = 'review-not-converging')
  AND NOT (e.state = 'failed' AND e.started_at IS NULL AND coalesce(e.problem, '') LIKE 'preparation failed%')
  AND (@with_released::boolean OR NOT (CASE WHEN e.state IS NOT DISTINCT FROM 'cancelled' AND e.observation IS NOT DISTINCT FROM 'confirmed' AND e.started_at IS NULL AND e.tombstoned_at IS NULL
    AND e.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded'
    AND e.data->>'stopDetail' IS NOT DISTINCT FROM 'stopped before dispatch'
    AND NOT (e.data ? 'hostOfflineLost')
    AND NOT (e.data ? 'hostFaultOf') AND NOT (e.data ? 'nativeResumeOf') AND NOT (e.data ? 'resumeReplacedBy')
    AND (
      (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script'))
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script')
         AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
      OR (e.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'stop')
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id
         AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped')))))
    THEN NOT EXISTS (SELECT 1 FROM visible_replacement_keys r WHERE r.host_fault_of = e.id COLLATE "C" OR r.native_resume_of = e.id COLLATE "C")
    ELSE false END))
  AND (CASE WHEN NOT (e.data ? 'nativeLaunchRejected') THEN true
    WHEN @with_pending_rejected::boolean
    THEN NOT EXISTS (SELECT 1 FROM execution r WHERE r.data @> jsonb_build_object('nativeResumeOf', e.id) AND r.tombstoned_at IS NULL)
    ELSE false END);

-- name: TaskAgentRunKinds :many
-- The counted agent_run executions of a task (same rules as TaskAgentRunCount) by kind (reviewer when attributed by
-- review_task_id, step for a pipeline agent step, else writer) with observed priced spend per currency and the runs
-- without a priced spend row.
WITH runs AS (
  SELECT x.id FROM execution x WHERE x.task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.data ? 'pipelineRunId' AND x.data->>'pipelineRunId' = ANY(ARRAY(
    SELECT p.id FROM execution p WHERE p.task_id = @task_id::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL)))
SELECT CASE WHEN e.review_task_id = @task_id::text THEN 'reviewer'
            WHEN e.task_id IS DISTINCT FROM @task_id::text THEN 'step' ELSE 'writer' END::text AS kind,
       count(DISTINCT e.id)::bigint AS runs,
       coalesce(s.cost_currency, '')::text AS currency,
       coalesce(sum(s.cost_value), 0)::float8 AS spend,
       count(DISTINCT e.id) FILTER (WHERE s.cost_value IS NULL)::bigint AS unpriced
FROM runs JOIN LATERAL (SELECT * FROM execution e WHERE e.id = runs.id OFFSET 0) e ON true
LEFT JOIN execution_spend s ON s.execution_id = e.id AND s.tombstoned_at IS NULL AND s.cost_value IS NOT NULL
WHERE e.kind = 'agent_run'
  AND e.tombstoned_at IS NULL
  AND NOT (e.data ? 'hostFaultOf')
  AND NOT (e.data ? 'resumeReplacedBy')
  AND NOT (e.state = 'cancelled' AND coalesce(e.data->>'automaticStop', '') = 'review-not-converging')
  AND NOT (e.state = 'failed' AND e.started_at IS NULL AND coalesce(e.problem, '') LIKE 'preparation failed%')
  AND NOT (CASE WHEN e.state IS NOT DISTINCT FROM 'cancelled' AND e.observation IS NOT DISTINCT FROM 'confirmed' AND e.started_at IS NULL AND e.tombstoned_at IS NULL
    AND e.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded'
    AND e.data->>'stopDetail' IS NOT DISTINCT FROM 'stopped before dispatch'
    AND NOT (e.data ? 'hostOfflineLost')
    AND NOT (e.data ? 'hostFaultOf') AND NOT (e.data ? 'nativeResumeOf') AND NOT (e.data ? 'resumeReplacedBy')
    AND (
      (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script'))
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script')
         AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
      OR (e.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'stop')
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id
         AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped')))))
    THEN NOT EXISTS (SELECT 1 FROM execution r WHERE r.data @> jsonb_build_object('hostFaultOf', e.id) OR r.data @> jsonb_build_object('nativeResumeOf', e.id))
    ELSE false END)
  AND NOT (e.data ? 'nativeLaunchRejected')
GROUP BY 1, 3
ORDER BY 1, 3;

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

-- name: TaskSingleRunApprovals :many
-- Answered, unspent single-run decisions of a task that the Fleet owner answered personally, oldest first
-- (docs/contracts/task-lifecycle.md#run-budget). The owner's own answer is the "run-budget-owner-answer" question
-- audit entry written with the answer; an agent, outside agent, bot or operator answer has none. A decision is spent
-- by its "run-budget-single-run" task audit entry, written in the admitting transaction: a rolled-back admission
-- leaves it unspent, and nothing after the commit (failure, tombstone, restart, replan) makes it unspent again. The one
-- exception is a spend whose admitted run was cancelled as superseded before any handout (provably unstarted, as
-- TaskAgentRunCount): it frees the decision once per such run, never when any attempt may have run, or its execution is
-- missing or tombstoned. With with_released (an automatic admission) that spend stays spent.
SELECT q.* FROM question q
WHERE q.task_id = @task_id::text
  AND q.kind = 'operator_decision'
  AND q.state = 'answered'
  AND q.tombstoned_at IS NULL
  AND q.data->>'escalation' = 'authority'
  AND q.answer IN ('Allow one writer turn', 'Allow one exact-head review')
  AND EXISTS (
    SELECT 1 FROM audit_log o
    WHERE o.target = 'question:' || q.id
      AND o.field = 'run-budget-owner-answer'
      AND o.actor = q.answered_by
      AND o.on_behalf_of IS NULL
      AND o.value->>'answer' = q.answer
  )
  AND NOT EXISTS (
    SELECT 1 FROM audit_log a
    WHERE a.target = 'task:' || @task_id::text
      AND a.field = 'run-budget-single-run'
      AND a.value->>'questionId' = q.id
      AND (@with_released::boolean OR NOT EXISTS (
        SELECT 1 FROM execution x WHERE x.id = a.value->>'executionId'
          AND (x.state IS NOT DISTINCT FROM 'cancelled' AND x.observation IS NOT DISTINCT FROM 'confirmed' AND x.started_at IS NULL AND x.tombstoned_at IS NULL
    AND x.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded'
    AND x.data->>'stopDetail' IS NOT DISTINCT FROM 'stopped before dispatch'
    AND NOT (x.data ? 'hostOfflineLost')
    AND NOT (x.data ? 'hostFaultOf') AND NOT (x.data ? 'nativeResumeOf') AND NOT (x.data ? 'resumeReplacedBy')
    AND NOT EXISTS (SELECT 1 FROM execution r WHERE r.data @> jsonb_build_object('hostFaultOf', x.id) OR r.data @> jsonb_build_object('nativeResumeOf', x.id))
    AND (
      (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = x.id AND c.kind IN ('start', 'script'))
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = x.id AND c.kind IN ('start', 'script')
         AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
      OR (x.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = x.id AND c.kind = 'stop')
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = x.id
         AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped'))))))))
  )
ORDER BY q.answered_at, q.seq;

-- name: TaskRunBudgetUpperBoundBelowLimit :one
-- No visible live pipeline parent means no pipeline steps to attribute. Count distinct direct and reviewer
-- runs before applying any exclusions. Each arm has unique IDs, so any arm reaching the cap proves the
-- bound is at least the budget. If neither reaches it, the union sees both complete sets.
SELECT (CASE WHEN EXISTS (
  SELECT 1 FROM execution p
  WHERE p.task_id = @task_id::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL
) THEN false ELSE (
  SELECT count(*) FROM (
    (SELECT x.id FROM execution x WHERE x.task_id = @task_id::text AND x.kind = 'agent_run'
      AND x.tombstoned_at IS NULL LIMIT @budget::bigint)
    UNION
    (SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text AND x.kind = 'agent_run'
      AND x.tombstoned_at IS NULL LIMIT @budget::bigint)
    LIMIT @budget::bigint
  ) capped
) < @budget::bigint END)::boolean;

-- name: TaskRunBudgetAuditedCount :one
-- The count of the latest run-budget or run-budget-single-run audit when the stop was not cleared after it, else -1.
-- A run admitted by a single-run decision is recorded, so it never reopens the Problem. run-budget-applied audits of
-- earlier builds are ignored: the budget is a lifetime hard stop.
SELECT coalesce((SELECT (a.value->>'count')::bigint FROM audit_log a
  WHERE a.target = 'task:' || @task_id::text AND a.field IN ('run-budget', 'run-budget-single-run', 'run-budget-progress')
   AND a.seq > coalesce((SELECT max(b.seq) FROM audit_log b WHERE b.target = a.target AND b.field = 'run-budget-cleared'), 0)
  ORDER BY a.seq DESC LIMIT 1), -1)::bigint;

-- name: TaskRunBudgetAuditedLiveNoop :one
-- Read-only audit for an enabled budget and an audited count at or above it.
-- Use TaskAgentRunCount's live attribution and exclusions. A run that could
-- release a slot widens the interval until the command and replacement checks
-- establish its exact contribution. An interval inside the unchanged-stop
-- range needs neither of those checks. When the lower bound reaches the budget
-- and the upper bound exceeds the audited count, stop at the number of
-- releases needed to prove the count is within the audited range.
WITH runs AS (
  SELECT x.id FROM execution x WHERE x.task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.data ? 'pipelineRunId' AND x.data->>'pipelineRunId' = ANY(ARRAY(
    SELECT p.id FROM execution p WHERE p.task_id = @task_id::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL))
),
items AS MATERIALIZED (
  SELECT e.id, e.host_id, (
    e.state IS NOT DISTINCT FROM 'cancelled' AND e.observation IS NOT DISTINCT FROM 'confirmed' AND e.started_at IS NULL
    AND e.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded'
    AND e.data->>'stopDetail' IS NOT DISTINCT FROM 'stopped before dispatch'
    AND NOT (e.data ? 'hostOfflineLost') AND NOT (e.data ? 'nativeResumeOf')
  ) AS possibly_released
  FROM runs JOIN LATERAL (SELECT * FROM execution e WHERE e.id = runs.id OFFSET 0) e ON true
  WHERE e.kind = 'agent_run'
    AND e.tombstoned_at IS NULL
    AND NOT (e.data ? 'hostFaultOf')
    AND NOT (e.data ? 'resumeReplacedBy')
    AND NOT (e.state = 'cancelled' AND coalesce(e.data->>'automaticStop', '') = 'review-not-converging')
    AND NOT (e.state = 'failed' AND e.started_at IS NULL AND coalesce(e.problem, '') LIKE 'preparation failed%')
    AND NOT (e.data ? 'nativeLaunchRejected')
),
visible_replacement_keys AS MATERIALIZED (
  SELECT CASE WHEN jsonb_typeof(r.data->'hostFaultOf') = 'string' THEN r.data->>'hostFaultOf' END AS host_fault_of,
         CASE WHEN jsonb_typeof(r.data->'nativeResumeOf') = 'string' THEN r.data->>'nativeResumeOf' END AS native_resume_of
  FROM execution r
  WHERE jsonb_typeof(r.data->'hostFaultOf') = 'string' OR jsonb_typeof(r.data->'nativeResumeOf') = 'string'
),
bounds AS (
  SELECT count(*) FILTER (WHERE NOT possibly_released) AS lower_count, count(*) AS upper_count
  FROM items
),
classified AS (
  SELECT *, (lower_count >= @budget::bigint AND upper_count <= @audited::bigint)::boolean AS interval_noop,
    (lower_count >= @budget::bigint AND lower_count <= @audited::bigint AND upper_count > @audited::bigint)::boolean AS release_threshold_eligible
  FROM bounds
)
SELECT interval_noop, release_threshold_eligible, (CASE WHEN interval_noop THEN true
 WHEN release_threshold_eligible THEN (
  SELECT count(*) = upper_count - @audited::bigint
  FROM (
    SELECT 1 FROM items e
    WHERE NOT (CASE WHEN e.possibly_released AND (
          (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script'))
           AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script')
             AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
          OR (e.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'stop')
           AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id
             AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped')))))
        THEN EXISTS (SELECT 1 FROM visible_replacement_keys r WHERE r.host_fault_of = e.id COLLATE "C" OR r.native_resume_of = e.id COLLATE "C")
        ELSE true END)
    LIMIT greatest(0, upper_count - @audited::bigint)
  ) AS proven_releases
 ) ELSE (
  SELECT count(*) BETWEEN @budget::bigint AND @audited::bigint
  FROM items e
  WHERE CASE WHEN e.possibly_released AND (
    (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script'))
     AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script')
       AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
    OR (e.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'stop')
     AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id
       AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped')))))
  THEN EXISTS (SELECT 1 FROM visible_replacement_keys r WHERE r.host_fault_of = e.id COLLATE "C" OR r.native_resume_of = e.id COLLATE "C")
  ELSE true END
) END)::boolean AS noop
FROM classified;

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
  -- LATERAL with LIMIT keeps the step lookup per pipeline run on execution_pipeline_run_id (no hash of all steps).
  SELECT t.id FROM task t
  CROSS JOIN LATERAL (SELECT 1 AS one FROM execution p
    CROSS JOIN LATERAL (SELECT 1 AS one FROM execution e WHERE e.data ? 'pipelineRunId' AND e.data->>'pipelineRunId' = p.id
      AND e.kind = 'agent_run' AND e.tombstoned_at IS NULL LIMIT 1) step
    WHERE p.task_id = t.id AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL LIMIT 1) bound
  WHERE t.tombstoned_at IS NULL AND t.state IN ('queued','in_progress','waiting','paused')
) c
ORDER BY c.id;

-- name: TaskRunBudgetUnauditedLiveNoop :one
-- Background read-only audit with an enabled budget and no recorded stop.
-- Use the same live attribution and exclusions as TaskRunBudgetAuditedLiveNoop.
-- Between the bounds, count only as many proven releases as are needed to put
-- the live count below budget. Check the open stop only for a below-budget result.
WITH runs AS (
  SELECT x.id FROM execution x WHERE x.task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.review_task_id = @task_id::text
  UNION
  SELECT x.id FROM execution x WHERE x.data ? 'pipelineRunId' AND x.data->>'pipelineRunId' = ANY(ARRAY(
    SELECT p.id FROM execution p WHERE p.task_id = @task_id::text AND p.kind = 'pipeline_run' AND p.tombstoned_at IS NULL))
),
items AS MATERIALIZED (
  SELECT e.id, e.host_id, (
    e.state IS NOT DISTINCT FROM 'cancelled' AND e.observation IS NOT DISTINCT FROM 'confirmed' AND e.started_at IS NULL
    AND e.data->>'automaticStop' IS NOT DISTINCT FROM 'superseded'
    AND e.data->>'stopDetail' IS NOT DISTINCT FROM 'stopped before dispatch'
    AND NOT (e.data ? 'hostOfflineLost') AND NOT (e.data ? 'nativeResumeOf')
  ) AS possibly_released
  FROM runs JOIN LATERAL (SELECT id, kind, state, observation, last_seen_at, project_id, task_id, experiment_id, variant, parent_execution_id, session_id, account_id, host_id, environment_id, harness, harness_version, model, config_ref, problem, started_at, ended_at, updated_at, delegation, data, seq, request_id, directed_by, wait_reason, definitions, profile_id, profile_revision, pipeline_id, pipeline_revision, step_id, tombstoned_at, system_actor, bot_id, app_id, review_task_id, spend_bot_id FROM execution e WHERE e.id = runs.id OFFSET 0) e ON true
  WHERE e.kind = 'agent_run'
    AND e.tombstoned_at IS NULL
    AND NOT (e.data ? 'hostFaultOf')
    AND NOT (e.data ? 'resumeReplacedBy')
    AND NOT (e.state = 'cancelled' AND coalesce(e.data->>'automaticStop', '') = 'review-not-converging')
    AND NOT (e.state = 'failed' AND e.started_at IS NULL AND coalesce(e.problem, '') LIKE 'preparation failed%')
    AND NOT (e.data ? 'nativeLaunchRejected')
),
visible_replacement_keys AS MATERIALIZED (
  SELECT CASE WHEN jsonb_typeof(r.data->'hostFaultOf') = 'string' THEN r.data->>'hostFaultOf' END AS host_fault_of,
         CASE WHEN jsonb_typeof(r.data->'nativeResumeOf') = 'string' THEN r.data->>'nativeResumeOf' END AS native_resume_of
  FROM execution r
  WHERE jsonb_typeof(r.data->'hostFaultOf') = 'string' OR jsonb_typeof(r.data->'nativeResumeOf') = 'string'
),
bounds AS (
  SELECT count(*) FILTER (WHERE NOT possibly_released) AS lower_count, count(*) AS upper_count
  FROM items
),
classified AS (
  SELECT *,
    upper_count < @budget::bigint AS upper_below_budget,
    lower_count >= @budget::bigint AS lower_at_budget
  FROM bounds
)
SELECT (CASE
  WHEN lower_at_budget THEN 'at_or_over'
  WHEN upper_below_budget THEN (CASE WHEN EXISTS (
    SELECT 1 FROM problem WHERE cause = 'task-run-budget:' || @task_id::text AND state = 'open'
  ) THEN 'below_open' ELSE 'below_clear' END)
  WHEN EXISTS (
    SELECT 1 FROM items e
    WHERE CASE WHEN e.possibly_released AND (
      (EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script'))
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind IN ('start', 'script')
         AND NOT (c.handed_out IS FALSE AND c.status IN ('pending', 'stopped'))))
      OR (e.host_id IS NULL AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id AND c.kind = 'stop')
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id
         AND (c.kind <> 'stop' OR c.handed_out IS TRUE OR c.status NOT IN ('pending', 'stopped')))))
    THEN NOT EXISTS (SELECT 1 FROM visible_replacement_keys r WHERE r.host_fault_of = e.id COLLATE "C" OR r.native_resume_of = e.id COLLATE "C")
    ELSE false END
    -- The zero-based offset selects the (upper count - budget + 1)th proven release.
    LIMIT 1 OFFSET greatest(0, upper_count - @budget::bigint)
  ) THEN (CASE WHEN EXISTS (
    SELECT 1 FROM problem WHERE cause = 'task-run-budget:' || @task_id::text AND state = 'open'
  ) THEN 'below_open' ELSE 'below_clear' END)
  ELSE 'at_or_over'
END)::text AS outcome
FROM classified;

-- name: ExecutionMarkNativeLaunchRejected :exec
-- Mark a rejected native launch excluded as soon as rejection is observed and before replacement admission.
UPDATE execution
SET data = data || '{"nativeLaunchRejected":true}'::jsonb
WHERE id = @id::text;

-- name: ConsumedWriterReply :one
-- A spent personal writer decision only covers the exact task, project and writer conversation.
SELECT EXISTS (
 SELECT 1 FROM question q
 JOIN audit_log o ON o.target='question:' || q.id AND o.project_id=q.project_id
   AND o.field='run-budget-owner-answer' AND o.actor=q.answered_by AND o.on_behalf_of IS NULL
   AND o.value->>'answer'=q.answer AND o.value->>'taskId'=q.task_id
 JOIN audit_log a ON a.target='task:' || q.task_id AND a.project_id=q.project_id
   AND a.field='run-budget-single-run' AND a.value->>'questionId'=q.id
   AND a.value->>'answer'=q.answer AND a.value->>'sessionId'=sqlc.arg(session_id)::text
 JOIN execution e ON e.id=a.value->>'executionId' AND e.task_id=q.task_id AND e.project_id=q.project_id
   AND e.session_id=sqlc.arg(session_id)::text AND e.kind='agent_run' AND e.state='succeeded'
   AND e.observation='confirmed' AND e.started_at IS NOT NULL AND e.ended_at IS NOT NULL AND e.tombstoned_at IS NULL
 WHERE q.id=sqlc.arg(question_id)::text AND q.task_id=sqlc.arg(task_id)::text AND q.project_id=sqlc.arg(project_id)::text
   AND q.kind='operator_decision' AND q.state='answered' AND q.tombstoned_at IS NULL
   AND q.data->>'escalation'='authority' AND q.answer='Allow one writer turn'
   AND jsonb_typeof(q.options)='array' AND q.options ? q.answer
   AND (SELECT count(*) FROM audit_log other WHERE other.target='task:' || q.task_id
        AND other.project_id=q.project_id AND other.field='run-budget-single-run'
        AND other.value->>'questionId'=q.id)=1
)::boolean;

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
