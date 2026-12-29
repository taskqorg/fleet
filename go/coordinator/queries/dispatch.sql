-- Dispatch, executions, artifact placement and message attachments (dispatch.go, executions.go, placement.go,
-- attachments.go; docs/designs/fleet-standard.md S2).

-- Placement (placement.go).

-- name: DispRuleConfirmed :one
SELECT EXISTS(SELECT 1 FROM artifact_rule_confirmation WHERE project_id= @project_id AND rule_hash= @rule_hash)::boolean;

-- name: DispStoredArtifactCopies :many
SELECT c.artifact_id,c.store_id,c.state,c.last_error,c.attempts,c.next_attempt_at,(c.next_attempt_at IS NULL OR c.next_attempt_at<=now())::boolean AS due
FROM artifact_copy c JOIN artifact a ON a.id=c.artifact_id
WHERE a.state='stored';

-- name: DispCopyStart :exec
-- A copy queued to a store: copying under a six-hour lease, an earlier attempt's backoff and error cleared.
INSERT INTO artifact_copy(artifact_id,store_id,project_id,state,upload_id,staging_key,lease_expires_at)
VALUES(@artifact_id,@store_id,sqlc.narg(project_id),'copying',@upload_id,@staging_key,now()+interval '6 hours')
ON CONFLICT(artifact_id,store_id) DO UPDATE SET state='copying',next_attempt_at=NULL,upload_id=excluded.upload_id,
 staging_key=excluded.staging_key,lease_expires_at=excluded.lease_expires_at,last_error=NULL;

-- name: DispCopySharers :many
-- The projects of the other stored artifacts with the same content whose verified copy sits on the store.
SELECT a.project_id FROM artifact a JOIN artifact_copy c ON c.artifact_id=a.id
WHERE a.id<> @id AND a.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text AND a.scope= @scope AND a.content_hash= @content_hash
 AND a.state='stored' AND c.store_id= @store_id AND c.state='verified';

-- name: DispCopyShared :one
SELECT EXISTS(SELECT 1 FROM artifact y JOIN artifact_copy z ON z.artifact_id=y.id
 WHERE y.id<> @id AND y.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text AND y.scope= @scope AND y.content_hash= @content_hash
 AND y.state='stored' AND z.store_id= @store_id AND z.state='verified')::boolean;

-- name: DispArtifactHeld :one
-- A verified copy of the artifact on an unreachable store.
SELECT EXISTS(SELECT 1 FROM artifact_copy c JOIN store s ON s.id=c.store_id
 WHERE c.artifact_id=$1 AND c.state='verified' AND s.state='unreachable')::boolean;

-- name: DispVerifiedStores :many
SELECT store_id FROM artifact_copy WHERE artifact_id=$1 AND state='verified';

-- name: DispArtifactDelete :exec
UPDATE artifact SET state='deleted',deleted_at=now(),deleted_by= @deleted_by WHERE id= @id;

-- name: DispPurgesPending :many
SELECT c.artifact_id,c.store_id,a.project_id,a.scope,a.content_hash FROM artifact_copy c JOIN artifact a ON a.id=c.artifact_id
WHERE c.state='purge_pending';

-- name: DispArtifactWaits :many
-- The agent runs and host jobs waiting for their artifacts, with the names they declared; expired: waiting since before or host upload failed before reserve.
SELECT id,(data->'declaredArtifacts')::jsonb AS declared,
 ((coalesce((data->>'waitingSince')::bigint,0) < @before::bigint)
  OR EXISTS (SELECT 1 FROM event ev WHERE NOT ev.delta AND ev.execution_id=execution.id AND ev.type='outbox.failed'
   AND ev.payload->'data'->>'route'='/api/hosts/artifacts/failed'))::boolean AS expired
FROM execution WHERE kind IN ('agent_run','host_job') AND state='waiting' AND data->>'waitReason'='artifacts'
ORDER BY seq;

-- name: DispRulePreview :many
SELECT id,name,size FROM artifact WHERE state='stored' AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text AND scope= @scope
 AND created_at <= now() - (@days::text||' days')::interval ORDER BY seq;

-- name: DispRuleConfirm :exec
INSERT INTO artifact_rule_confirmation(project_id,rule_hash,confirmed_by) VALUES(@project_id,@rule_hash,@confirmed_by)
ON CONFLICT(project_id,rule_hash) DO UPDATE SET confirmed_by=excluded.confirmed_by,confirmed_at=now();

-- name: DispCopyRetry :one
UPDATE artifact_copy SET next_attempt_at=now(),attempts=0 WHERE artifact_id=$1 AND store_id=$2 AND state='failed' RETURNING artifact_id;

-- Attachments (attachments.go).

-- name: DispAttachmentJoin :execrows
-- An upload joins a conversation once. The caller checks the project's grant and the session in scope.
UPDATE artifact SET session_id= @session_id WHERE id= @id AND (session_id= @session_id OR session_id IS NULL);

-- Executions (executions.go).

-- name: DispExecLab :one
SELECT experiment_id,variant FROM execution WHERE id = @id AND project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text;

-- name: DispMarkObservation :one
WITH prior AS MATERIALIZED (SELECT id,state,observation,task_id FROM execution WHERE id=$1 FOR UPDATE)
UPDATE execution e SET observation = $2::observation,
 last_seen_at=CASE WHEN $2::text='confirmed' THEN now() ELSE e.last_seen_at END
FROM prior WHERE e.id=$1 AND e.id=prior.id
RETURNING coalesce(CASE WHEN prior.state IN ('succeeded','failed','cancelled')
 AND prior.observation IS DISTINCT FROM $2::observation THEN (SELECT id FROM task WHERE id=prior.task_id) END,'')::text AS task_id;

-- name: DispHarnessVersion :exec
UPDATE execution SET harness_version = @version::text WHERE id = @id AND harness_version IS DISTINCT FROM @version::text;

-- name: DispExecParent :one
-- The fields a child agent row inherits from its parent execution.
SELECT project_id,task_id,bot_id,session_id,host_id,harness,directed_by,pipeline_id,pipeline_revision,step_id,profile_id,profile_revision
FROM execution WHERE id=$1;

-- name: DispExecEnded :one
SELECT EXISTS(SELECT 1 FROM execution WHERE id=$1 AND ended_at IS NOT NULL)::boolean;

-- name: DispDetectProblems :exec
-- Registration problems of open executions (an unknown host or account, no environment of the project on the host);
-- a retained runtime cause stays. The open executions are read in seq order (walkingIndex), so execution_active_seq
-- serves them: under row security the planner read every execution instead.
WITH found AS MATERIALIZED (SELECT e.id,CASE
    WHEN e.host_id IS NOT NULL AND NOT (e.host_id = ANY(@hosts::text[]) OR EXISTS (SELECT 1 FROM host_observation h WHERE h.id=e.host_id)) THEN 'unregistered host '||e.host_id
    WHEN e.account_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM managed_account a WHERE a.id=e.account_id) THEN 'unregistered account '||e.account_id
    WHEN e.project_id IS NOT NULL AND e.host_id IS NOT NULL AND jsonb_array_length(coalesce(@environments::jsonb->e.project_id,'[]'))>0 AND NOT (@environments::jsonb->e.project_id) ? e.host_id THEN 'no registered environment of project '||e.project_id||' on host '||e.host_id
   END AS problem FROM execution e WHERE e.state IN ('preparing','running','waiting') AND e.kind<>'child_agent' ORDER BY e.seq)
UPDATE execution x SET problem=found.problem FROM found WHERE x.id=found.id
 AND (x.problem IS NULL OR x.problem LIKE 'unregistered host %' OR x.problem LIKE 'unregistered account %' OR x.problem LIKE 'no registered environment of project %')
 AND x.problem IS DISTINCT FROM found.problem;

-- name: ReviewParentTaskCancelled :one
-- Whether the task of a reviewer's parent execution (its own, else its session's) is cancelled.
SELECT EXISTS(SELECT 1 FROM execution p LEFT JOIN session s ON s.id=p.session_id JOIN task t ON t.id=coalesce(p.task_id,s.task_id)
 WHERE p.id=$1 AND t.state='cancelled')::boolean AS cancelled;

-- name: DispLockExecutionTask :exec
-- Execution writers lock the task before the execution. Review attribution of a native pipeline step
-- is not an ordinary task-start binding. The pipeline owns the primary-task gate for its prepared command.
SELECT 1 FROM task WHERE id=(SELECT coalesce(e.task_id,
 CASE WHEN nullif(e.data->>'pipelineRunId','') IS NULL THEN coalesce(e.review_task_id,nullif(s.payload->>'deliveryId','')) END,
 s.task_id)
 FROM execution e LEFT JOIN session s ON s.id=e.session_id WHERE e.id=$1)
FOR NO KEY UPDATE;

-- name: DispMarkPausedStarts :exec
-- The caller holds the task lock. Keep the fence even if the task resumes before dispatch can take back the start.
-- Commands can be projectless. Only write executions bound to this exact task with proven unhanded start history.
WITH linked AS (
 SELECT id FROM execution WHERE task_id=sqlc.arg(task_id)::text AND state='preparing' AND host_id IS NOT NULL
 UNION
 SELECT id FROM execution WHERE task_id IS NULL AND review_task_id=sqlc.arg(task_id)::text
   AND state='preparing' AND host_id IS NOT NULL
 UNION
 SELECT e.id FROM session s JOIN execution e ON e.session_id=s.id
 WHERE s.task_id=sqlc.arg(task_id)::text AND e.task_id IS NULL AND e.review_task_id IS NULL
   AND e.state='preparing' AND e.host_id IS NOT NULL AND nullif(s.payload->>'deliveryId','') IS NULL
 UNION
 -- Legacy placements without a typed task binding: inspect only placed preparing rows.
 SELECT e.id FROM execution e JOIN session s ON s.id=e.session_id
 WHERE e.task_id IS NULL AND e.review_task_id IS NULL AND e.state='preparing' AND e.host_id IS NOT NULL
   AND nullif(s.payload->>'deliveryId','')=sqlc.arg(task_id)::text
)
UPDATE execution e SET data=e.data||'{"pausedBeforeHandoff":true}'::jsonb
FROM linked
WHERE e.id=linked.id AND e.kind='agent_run' AND e.state='preparing' AND e.host_id IS NOT NULL
  -- A native pipeline command owns the separate Prepared ledger (preparePipelineCommand).
  AND nullif(e.data->>'pipelineRunId','') IS NULL
  AND e.tombstoned_at IS NULL AND e.data->>'stopRequested' IS DISTINCT FROM 'true'
  AND e.data->>'pausedBeforeHandoff' IS DISTINCT FROM 'true'
  AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.host_id=e.host_id
              AND c.kind='start' AND c.status='pending' AND c.handed_out IS FALSE)
  AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind IN ('start','script')
                  AND (c.handed_out IS DISTINCT FROM false OR c.status NOT IN ('pending','stopped')));

-- name: TaskStartPauseBlocked :one
-- Ordinary starts lock the task before the execution; a concurrent task writer defers the start.
-- Native pipeline steps use their own primary-task check and command ledger.
WITH bound AS MATERIALIZED (
 SELECT t.id FROM execution e LEFT JOIN session s ON s.id=e.session_id
 JOIN task t ON t.id=coalesce(e.task_id,e.review_task_id,
                              nullif(s.payload->>'deliveryId',''),s.task_id)
 WHERE e.id=sqlc.arg(execution_id)::text AND e.kind='agent_run'
   AND nullif(e.data->>'pipelineRunId','') IS NULL
)
SELECT (EXISTS (SELECT 1 FROM bound) AND NOT EXISTS (
 SELECT 1 FROM task t JOIN bound b ON b.id=t.id WHERE t.state<>'paused'
  AND coalesce(t.wait_reason,'') NOT LIKE 'finishing outside Fleet%'
 FOR SHARE OF t SKIP LOCKED))::boolean;

-- name: DesignRepairStartQuestion :one
SELECT q.id, q.task_id
FROM message m JOIN question q ON q.id = split_part(m.request_id, ':', 2)
WHERE m.execution_id = $1 AND m.request_id = 'design-repair:' || q.id
  AND q.data#>>'{designRepair,designer}' = m.session_id
  AND q.project_id = m.project_id
LIMIT 1;

-- name: DispExecLock :exec
SELECT 1 FROM execution WHERE id=$1 FOR UPDATE;

-- name: DispStartNeverHandedOut :one
SELECT coalesce(bool_and(handed_out IS FALSE AND status IN ('pending','stopped')), false)::boolean
FROM command WHERE execution_id=$1 AND kind IN ('start','script');

-- name: DispRefusedBeforeHandOut :one
-- Placement ended the run before any host got it: no start command, and only routing decisions without a winner.
SELECT coalesce(bool_and(winner IS NULL) AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id=$1 AND c.kind IN ('start','script')), false)::boolean
FROM route_decision WHERE execution_id=$1;

-- name: DispStartVerifiesCheckoutOrigin :one
-- Keep the requirement when a previously prepared start is returned to placement after coordinator rollback.
SELECT EXISTS(SELECT 1 FROM command WHERE execution_id=$1 AND kind='start' AND status='pending'
 AND handed_out IS FALSE AND payload #> '{payload,verifyCheckoutOrigin}' = 'true'::jsonb)::boolean;

-- name: DispHasStartCommand :one
SELECT EXISTS(SELECT 1 FROM command WHERE execution_id=$1 AND kind IN ('start','script'))::boolean;

-- name: DispWorktreeRemoved :one
-- A teardown removed the session's worktree on this host and workspace after the run that last reported its native
-- session started (startCommand). The host sweeps a session directory without a worktree, and with it the account
-- binding marker, so it refuses to resume that native session. Both times are taken on the coordinator's side (the
-- event's arrival and the run's start or end receipt), not on the host.
-- A session without a worktree answers "no-worktree"; when that same teardown released the workspace, its directory went
-- too, unless the host says that it kept it.
-- It runs under the global write queue, so it starts from the session's events since that time (event_activity),
-- never from every run of the session: a run's data is read only for a run with such a teardown (OFFSET 0 keeps that
-- order). An event's session_id is its execution's (host_events.go ingestIn writes it from the execution).
SELECT EXISTS(SELECT 1 FROM (SELECT ev.execution_id FROM event ev
  WHERE ev.session_id=sqlc.arg(session_id)::text
   AND NOT ev.delta AND ev.type='teardown' AND (ev.payload->'data'->>'removed'='true'
    OR ev.payload->'data'->>'reason'='no-worktree' AND EXISTS(SELECT 1 FROM command c WHERE c.execution_id=ev.execution_id
     AND c.kind='teardown' AND c.payload->'payload'->>'releaseWorkspace'='true'
     AND ev.id='event:' || c.execution_id || ':' || c.id || '-' || ev.event_seq::text)
     AND ev.payload->'data'->>'detail' IS DISTINCT FROM 'directory-kept')
   AND ev.payload->'data'->>'dehydrated' IS DISTINCT FROM 'true'
   AND ev.updated_at > (SELECT coalesce(x.started_at, x.ended_at) FROM execution x WHERE x.id=sqlc.arg(reported_by)::text)
  OFFSET 0) t JOIN execution e ON e.id=t.execution_id
 WHERE e.session_id=sqlc.arg(session_id)::text AND e.host_id=sqlc.arg(host_id)::text
  AND coalesce(e.data->'dispatch'->>'workspaceKey','')=sqlc.arg(workspace_key)::text)::boolean;

-- name: DispStartNamedCheckout :one
-- The execution was started with a host checkout, so its native session began in a worktree.
SELECT EXISTS(SELECT 1 FROM command WHERE execution_id=$1 AND kind='start'
 AND (coalesce(payload::jsonb->'payload'->'project'->'environments', '[]') NOT IN ('[]', 'null')
  OR coalesce(payload::jsonb->'payload'->>'workingDirectory', '')<>''))::boolean;

-- name: DispLatestReconciliation :one
SELECT jsonb_build_object('id', id, 'at', (extract(epoch FROM at) * 1000)::bigint, 'items', payload)::jsonb FROM reconciliation ORDER BY seq DESC LIMIT 1;

-- name: DispReconciliationPut :exec
-- One reconciliation pass: its items (agent.go reconcile).
INSERT INTO reconciliation(id, payload) VALUES (@id::text, @items::jsonb);

-- name: DispExecSessions :many
-- The sessions of the executions and the sessions that created them.
SELECT DISTINCT s::text FROM (SELECT e.session_id AS s FROM execution e WHERE e.id = ANY(@ids::text[])
 UNION SELECT s.created_by_session_id AS s FROM execution e JOIN session s ON s.id=e.session_id WHERE e.id = ANY(@ids::text[])) x
WHERE coalesce(s,'')<>'';

-- name: DispProblemDismiss :exec
-- An execution's problem taken off Needs you (executions_dismiss); the problem stays on the execution.
INSERT INTO problem_dismissal(execution_id, project_id, problem, reason, actor) VALUES (@execution_id::text, sqlc.narg(project_id)::text, @problem::text, @reason::text, @actor::text);

-- name: DispExecDismissRow :one
SELECT state::text AS state,project_id,problem,
 EXISTS (SELECT 1 FROM problem_dismissal d WHERE d.execution_id=execution.id)::boolean AS dismissed
FROM execution WHERE execution.id=$1 FOR UPDATE;

-- name: DispLostCandidates :many
-- Unfinished runs no host will finish (executions.go), silent for secs or finished/dropped by their host.
WITH flagged AS (
 SELECT execution.id, execution.kind::text AS kind, execution.state::text AS state, execution.seq,
  (kind IN ('agent_run','host_job') AND (state IN ('preparing','running') OR (state='waiting' AND coalesce(data->>'waitReason','')<>'artifacts')) AND EXISTS (
   SELECT 1 FROM event ev JOIN command c ON c.id=ev.payload->'data'->>'commandId' AND c.execution_id=execution.id
    WHERE NOT ev.delta AND ev.execution_id=execution.id AND ev.type='outbox.failed'
     AND ev.payload->'data'->>'route'='/api/hosts/receipts'
     AND ev.payload->'data'->>'receiptStatus' IN ('completed','failed','stopped')
     AND c.kind NOT IN ('input','steer','stop','teardown'))) AS is_outbox_failed,
  execution.host_id, ho.last_seen_at AS last_poll,
  coalesce(proof.settled, false)::boolean AS targeted_settlement, coalesce(closed.updated_at,queued.closed_at) AS closed_at,
  coalesce(closed.close_data->>'exitCode',queued.close_data->>'exitCode','')::text AS exit_code,
  coalesce(ho.payload->>'outbox','')::text AS outbox,
  coalesce((queued.closed_at IS NOT NULL AND jsonb_typeof(ho.payload->'outbox'->'executions')='array') OR (
   ho.payload->'outbox'->>'journalEpoch'=nullif(closed.close_data->>'receiptJournalEpoch','')
   AND jsonb_typeof(ho.payload->'outbox'->'journalPosition')='number'
   AND jsonb_typeof(closed.close_data->'receiptJournalPosition')='number'
   AND closed.close_data->'receiptJournalPosition'>'0'::jsonb
   AND ho.payload->'outbox'->'journalPosition'>closed.close_data->'receiptJournalPosition'
  ),false)::boolean AS outbox_covers_close,
  (closed.close_data->>'cleanupUnknown' IS DISTINCT FROM 'false'
   AND queued.close_data->>'cleanupUnknown' IS DISTINCT FROM 'false'
   OR coalesce(closed.close_data->>'cleanupUnknown'='true',false)
   OR coalesce(queued.close_data->>'cleanupUnknown'='true',false)
   OR coalesce(closed.close_data->>'observedOwnedProcessesRemaining'='true',false)
  )::boolean AS cleanup_unconfirmed,
  (coalesce(closed.close_data->>'turnCompleted',queued.close_data->>'turnCompleted','false')='true'
   OR (closed.updated_at IS NOT NULL AND EXISTS (
    SELECT 1 FROM event ev WHERE ev.execution_id=execution.id AND NOT ev.delta
     AND (ev.type='turn.completed' OR ev.payload->'data'->'fleetNormalized'->>'lifecycle'='turn.completed')
     AND ev.event_seq < closed.event_seq)))::boolean AS turn_completed,
  (closed.updated_at IS NOT NULL AND ho.last_seen_at > closed.updated_at
   AND jsonb_typeof(ho.payload->'activeExecutions')='array'
   AND NOT (ho.payload->'activeExecutions' ? execution.id)
   AND jsonb_typeof(ho.payload->'outbox'->'executions')='array'
   AND NOT coalesce(queued.terminal_queued,false)) AS closed_missing,
  (coalesce(closed.updated_at,queued.closed_at) IS NOT NULL AND coalesce(ho.last_seen_at,closed.updated_at) <
   clock_timestamp() - make_interval(secs => @host_offline_secs::float8)) AS closed_offline,
  coalesce(queued.pending,false)::boolean AS reported_outbox_pending,
  coalesce(queued.terminal_queued AND ho.last_seen_at >= clock_timestamp() - make_interval(secs => @host_offline_secs::float8),false) AS terminal_queued,
  (kind IN ('agent_run','host_job') AND (state IN ('preparing','running') OR (state='waiting' AND coalesce(data->>'waitReason','')<>'artifacts')) AND EXISTS (
   SELECT 1 FROM command c WHERE c.execution_id=execution.id AND c.kind IN ('start','script','publishing') AND c.status IN ('completed','failed','stopped')
    AND c.updated_at < now() - make_interval(secs => @closed_grace_secs::float8))
   AND NOT EXISTS (
    SELECT 1 FROM command c2 WHERE c2.execution_id=execution.id AND c2.kind IN ('start','script','publishing') AND c2.status IN ('pending','accepted','started','unknown'))) AS is_terminal_cmd,
  (kind IN ('agent_run','host_job') AND (state IN ('preparing','running') OR (state='waiting' AND coalesce(data->>'waitReason','')<>'artifacts')) AND EXISTS (
   SELECT 1 FROM event ev WHERE NOT ev.delta AND ev.execution_id=execution.id AND ev.type='teardown'
    AND ev.payload->'data'->>'removed'='true'
    AND ev.updated_at < now() - make_interval(secs => @closed_grace_secs::float8))) AS is_teardown,
  (kind IN ('agent_run','host_job') AND host_id IS NOT NULL AND (state IN ('preparing','running') OR (state='waiting' AND coalesce(data->>'waitReason','')<>'artifacts')) AND EXISTS (
   SELECT 1 FROM host h WHERE h.host_id=execution.host_id AND h.state='removed'
    AND h.updated_at < now() - make_interval(secs => @closed_grace_secs::float8))) AS is_host_removed,
  (kind IN ('agent_run','host_job') AND host_id IS NOT NULL
   AND (state='running' OR (state='waiting' AND coalesce(data->>'waitReason','')<>'artifacts')
    OR (state='preparing' AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=execution.id
     AND ((c.kind IN ('start','script','publishing') AND c.status IN ('accepted','started','unknown'))
      OR (c.kind='publishing' AND c.status='pending' AND c.handed_out AND c.payload->'payload'->>'action'='close_pr')))))
   AND EXISTS (
    SELECT 1 FROM host_observation h WHERE h.id=execution.host_id AND h.last_seen_at > now() - interval '300 seconds'
     AND ((jsonb_typeof(h.payload->'activeExecutions')='array' AND NOT (h.payload->'activeExecutions' ? execution.id))
       OR proof.settled)
     AND coalesce(execution.last_seen_at, execution.started_at, execution.updated_at) < h.last_seen_at - make_interval(secs => @closed_grace_secs::float8)
     AND coalesce(execution.last_seen_at, execution.started_at, execution.updated_at) < now() - make_interval(secs => @closed_grace_secs::float8))) AS is_missing_active,
  execution_offline_reclaimable(execution, @host_offline_run_secs::float8) AS is_host_offline,
  (kind='host_job' AND state IN ('preparing','running') AND host_id IS NOT NULL
   AND coalesce(execution.last_seen_at, execution.started_at, execution.updated_at) < now() - make_interval(secs => @closed_grace_secs::float8)
   AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=execution.id AND c.kind='publishing'
    AND c.status IN ('pending','accepted','started') AND (c.payload->'payload'->>'action'='close_pr' OR c.payload->'payload'->>'requestId' LIKE 'owner-merge:%'))
   AND NOT EXISTS (SELECT 1 FROM host_observation h WHERE h.id=execution.host_id
    AND h.last_seen_at > now() - make_interval(secs => @retirement_host_offline_secs::float8))) AS lost_retirement_host,
  (kind='host_job' AND state='running' AND observation='confirmed' AND coalesce(execution.last_seen_at, started_at, execution.updated_at) < now() - make_interval(secs => @secs::float8)
   AND EXISTS (SELECT 1 FROM host_observation h WHERE h.id=execution.host_id AND h.last_seen_at > now() - interval '300 seconds'
    AND jsonb_typeof(h.payload->'activeExecutions')='array')) AS is_silent_host_job,
  (kind IN ('agent_run','host_job') AND NOT (state='running'
   AND coalesce(ho.last_seen_at > now() - interval '300 seconds', false)
   AND jsonb_typeof(ho.payload->'activeExecutions') IS DISTINCT FROM 'array')
   AND (observation='unconfirmed' OR
   (CASE WHEN pg_input_is_valid(data->>'stopRequested', 'boolean') THEN (data->>'stopRequested')::boolean ELSE false END AND EXISTS (SELECT 1 FROM command c
   WHERE c.execution_id=execution.id AND c.kind='stop' AND c.status IN ('pending','unknown'))))
   AND coalesce(
     CASE WHEN pg_input_is_valid(data->>'updatedAt', 'double precision') THEN (data->>'updatedAt')::float8 END,
     extract(epoch FROM coalesce(started_at, execution.updated_at)) * 1000
   ) < extract(epoch FROM now() - make_interval(secs => @secs::float8)) * 1000) AS is_unconfirmed,
  (kind='pipeline_step' AND coalesce(started_at, execution.updated_at) < now() - make_interval(secs => @secs::float8)
   AND (
    (observation='unconfirmed' AND NOT EXISTS (SELECT 1 FROM execution r WHERE r.kind='pipeline_run' AND r.id=CASE WHEN execution.parent_execution_id IS NOT NULL THEN execution.parent_execution_id ELSE split_part(execution.id,':step:',1) END))
    OR EXISTS (SELECT 1 FROM execution r WHERE r.kind='pipeline_run' AND r.id=CASE WHEN execution.parent_execution_id IS NOT NULL THEN execution.parent_execution_id ELSE split_part(execution.id,':step:',1) END AND r.state IN ('succeeded','failed','cancelled') AND coalesce(r.ended_at, r.updated_at) < now() - make_interval(secs => @closed_grace_secs::float8))
   )) AS is_orphan_step
 FROM execution
 LEFT JOIN host_observation ho ON ho.id=execution.host_id
 LEFT JOIN LATERAL (
  SELECT true AS settled
  WHERE jsonb_typeof(ho.payload->'activeExecutions') IS DISTINCT FROM 'array'
   AND ho.payload->'attemptObservations'->execution.id->>'state'='settled'
   AND ho.payload->'attemptObservations'->execution.id->>'commandId'=(
    SELECT c.id FROM command c WHERE c.execution_id=execution.id AND c.host_id=execution.host_id
     AND c.kind IN ('start','script','input') ORDER BY c.seq DESC LIMIT 1)
   AND NOT EXISTS (SELECT 1 FROM task t WHERE t.id=execution.task_id AND (t.state='paused' OR t.held_by IS NOT NULL))
 ) proof ON TRUE
 LEFT JOIN LATERAL (
  SELECT ev.updated_at,ev.event_seq,
   CASE WHEN ev.type='process.closed' THEN ev.payload->'data' ELSE ev.payload->'data'->'close' END AS close_data
  FROM event ev WHERE NOT ev.delta AND ev.execution_id=execution.id
   AND (ev.type='process.closed' OR (ev.type='outbox.failed' AND jsonb_typeof(ev.payload->'data'->'close')='object'))
  ORDER BY (ev.type='process.closed') DESC,ev.event_seq DESC LIMIT 1
 ) closed ON kind IN ('agent_run','host_job') AND host_id IS NOT NULL
  AND (state <> 'waiting' OR coalesce(data->>'waitReason','') <> 'artifacts')
 LEFT JOIN LATERAL (
  SELECT true AS pending, ex->>'terminalQueued'='true' AS terminal_queued,
   CASE WHEN ex->>'terminalQueued'='true' THEN ex->'close' END AS close_data,
   CASE WHEN ex->>'terminalQueued'='true' AND jsonb_typeof(ex->'close')='object'
    AND (state<>'waiting' OR coalesce(data->>'waitReason','')<>'artifacts') THEN ho.last_seen_at END AS closed_at
  FROM jsonb_array_elements(CASE
   WHEN jsonb_typeof(ho.payload->'outbox'->'executions')='array' THEN ho.payload->'outbox'->'executions'
   WHEN jsonb_typeof(ho.payload->'lastCompleteOutbox'->'executions')='array' THEN ho.payload->'lastCompleteOutbox'->'executions'
   ELSE '[]'::jsonb END) ex
  WHERE ex->>'executionId'=execution.id AND (ex->>'terminalQueued'='true'
   OR (jsonb_typeof(ex->'depth')='number' AND ex->'depth'>'0'::jsonb)) LIMIT 1
 ) queued ON kind IN ('agent_run','host_job')
 WHERE state IN ('preparing','running','waiting')
  AND execution.seq > sqlc.arg(after_seq)::bigint
  AND (sqlc.narg(ids)::text[] IS NULL OR execution.id = ANY(sqlc.narg(ids)::text[]))
)
SELECT id, seq, kind, state, host_id, last_poll, (closed_at IS NOT NULL)::boolean AS has_close, exit_code, turn_completed, outbox, outbox_covers_close, cleanup_unconfirmed, reported_outbox_pending,
 CASE
  WHEN is_outbox_failed THEN 'outbox_failed_receipt'
  WHEN is_terminal_cmd THEN 'terminal_command_open_execution'
  WHEN is_teardown THEN 'workspace_teardown'
  WHEN is_host_removed THEN 'host_removed'
  WHEN closed_missing THEN 'process_closed_host_missing'
  WHEN closed_offline THEN 'process_closed_host_offline'
  WHEN closed_at IS NULL AND NOT terminal_queued AND is_missing_active THEN
    CASE WHEN targeted_settlement THEN 'executor_attempt_settled' ELSE 'missing_from_host_active_executions' END
  WHEN closed_at IS NULL AND NOT terminal_queued AND is_silent_host_job THEN 'silent_host_job'
  WHEN closed_at IS NULL AND NOT terminal_queued AND is_host_offline THEN 'host_offline'
  WHEN closed_at IS NULL AND lost_retirement_host THEN 'retirement_host_offline'
  WHEN closed_at IS NULL AND NOT terminal_queued AND is_unconfirmed THEN 'unconfirmed_expired'
  WHEN is_orphan_step THEN 'orphan_pipeline_step'
 END::text AS cause
FROM flagged
WHERE is_outbox_failed OR is_terminal_cmd OR is_teardown OR is_host_removed OR closed_missing OR closed_offline
 OR (closed_at IS NULL AND (lost_retirement_host OR (NOT terminal_queued AND (is_missing_active OR is_silent_host_job OR is_host_offline OR is_unconfirmed))))
 OR is_orphan_step
ORDER BY seq;

-- name: DispLockLost :one
-- The caller reruns DispLostCandidates after taking this lock so the reason and its evidence come from one read.
SELECT execution.id FROM execution WHERE execution.id=$1 AND state IN ('preparing','running','waiting') FOR UPDATE SKIP LOCKED;

-- name: DispStalledTurnShutdowns :many
-- A live executor still owns the run. Ask it to clean up before releasing the slot.
SELECT e.id,e.seq,e.host_id,e.project_id,e.session_id
FROM execution e
JOIN host_observation h ON h.id=e.host_id
WHERE e.kind='agent_run' AND e.state='running' AND e.observation='confirmed'
 AND e.seq > sqlc.arg(after_seq)::bigint
 AND (sqlc.narg(ids)::text[] IS NULL OR e.id=ANY(sqlc.narg(ids)::text[]))
 AND e.harness IN ('codex','acp','antigravity')
 AND e.last_seen_at < now() - make_interval(secs => @closed_grace_secs::float8)
 AND h.last_seen_at > now() - interval '300 seconds'
 AND h.payload->'activeExecutions' ? e.id
 AND NOT coalesce(h.payload->'outbox'->'executions' @> jsonb_build_array(
  jsonb_build_object('executionId',e.id,'terminalQueued',true)),false)
 AND EXISTS (SELECT 1 FROM event ev WHERE ev.execution_id=e.id AND NOT ev.delta AND ev.type='outbox.failed'
  AND ev.payload->'data'->>'route'='/api/hosts/events')
 AND EXISTS (SELECT 1 FROM event ev WHERE ev.execution_id=e.id AND NOT ev.delta AND ev.type='turn.completed'
  AND ev.payload->'data'->'fleetNormalized'->>'lifecycle'='turn.completed'
  AND ev.updated_at < now() - make_interval(secs => @closed_grace_secs::float8))
 AND NOT EXISTS (SELECT 1 FROM event ev WHERE ev.execution_id=e.id AND NOT ev.delta AND ev.type='process.closed')
 AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='start' AND c.status='started')
 AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='stop')
ORDER BY e.seq;

-- name: DispExecStates :many
SELECT id, kind::text AS kind, state::text AS state, coalesce(data->>'waitReason','')::text AS wait_reason FROM execution WHERE id = ANY(@ids::text[]);

-- name: DispAbandonRow :one
SELECT state::text AS state,kind::text AS kind,project_id FROM execution WHERE id=$1 FOR UPDATE;

-- name: DispOrphanStep :one
-- A pipeline step whose run row is gone or already terminal.
SELECT EXISTS(SELECT 1 FROM execution s WHERE s.id=$1 AND s.kind='pipeline_step'
 AND (
  NOT EXISTS (SELECT 1 FROM execution r WHERE r.kind='pipeline_run' AND r.id=coalesce(s.parent_execution_id,split_part(s.id,':step:',1)))
  OR EXISTS (SELECT 1 FROM execution r WHERE r.kind='pipeline_run' AND r.id=coalesce(s.parent_execution_id,split_part(s.id,':step:',1)) AND r.state IN ('succeeded','failed','cancelled'))
 ))::boolean;

-- name: DispAbandonData :exec
UPDATE execution SET data=data||jsonb_build_object('stopDetail','abandoned','error','abandoned: ' || @reason::text) WHERE id = @id;

-- name: DispAbandonProblem :exec
UPDATE execution SET problem='unknown:abandoned' WHERE id=$1;

-- name: DispTotalsWallUnknown :exec
-- An abandoned execution's run time is unknown, never start-to-abandon.
UPDATE execution_totals SET wall_ms=NULL,wall_ms_basis='unavailable' WHERE execution_id=$1;

-- name: DispOpenQuestions :many
-- For host-loss recovery a task question keeps custody of the task and its reply.
SELECT id FROM question WHERE execution_id=sqlc.arg(execution_id) AND state='open' AND kind='agent_question'
AND (NOT sqlc.arg(preserve_task_questions)::boolean OR task_id IS NULL);

-- Dispatch (dispatch.go).

-- name: DispPendingSessions :many
-- The sessions with queued messages or unplaced agent runs. The runs are read in seq order (walkingIndex), so
-- execution_undispatched serves them: under row security the planner read every execution without a host instead.
-- OFFSET 0 works out each message's task id first: with the payload read inside the join, row security kept task_pkey
-- out of it, so every message read every task and its session's payload once per task.
WITH unplaced AS MATERIALIZED (
 SELECT session_id FROM execution WHERE host_id IS NULL AND state='preparing' AND kind='agent_run' AND session_id IS NOT NULL ORDER BY seq
)
SELECT DISTINCT sid::text FROM (
 SELECT m.session_id AS sid FROM (
  SELECT m.session_id, m.sent_by, m.source, coalesce(nullif(s.payload->>'deliveryId',''),s.task_id) AS task_id
  FROM queued_message m LEFT JOIN session s ON s.id=m.session_id WHERE m.state='queued' OFFSET 0
 ) m
 LEFT JOIN task t ON t.id=m.task_id
 WHERE (t.state IS DISTINCT FROM 'paused' AND coalesce(t.wait_reason,'') NOT LIKE 'finishing outside Fleet%'
  OR m.sent_by IS NOT DISTINCT FROM 'Fleet' OR coalesce(m.source,'') NOT IN ('','agent','web','telegram'))
 UNION ALL
 SELECT session_id AS sid FROM unplaced
) x WHERE coalesce(sid,'')<>'';

-- name: DispNeedsSweep :one
-- Open stall problems (causes matching the pattern), unfinished executions or a queued task nothing
-- has started (one waiting for a worker role is rechecked on the next explicit pass). A task scheduled ahead
-- (task_scheduled) needs no sweep until its time: the fallback pass sees it once it is due.
-- unfinished: read in seq order (walkingIndex) from execution_active_seq; with none, every execution was read.
WITH unfinished AS MATERIALIZED (SELECT seq FROM execution WHERE state IN ('preparing','running','waiting') ORDER BY seq LIMIT 1)
SELECT (EXISTS(SELECT 1 FROM problem WHERE state = 'open' AND cause ~ @pattern::text)
 OR EXISTS(SELECT 1 FROM unfinished)
 OR EXISTS(SELECT 1 FROM task t WHERE t.state='queued' AND t.project_id IS NOT NULL AND t.tombstoned_at IS NULL AND t.accepted_at IS NULL
  AND coalesce(t.wait_reason,'') NOT IN ('no worker role','no designer role','worker start refused')
  AND NOT task_scheduled(t.state, t.not_before, now())
  AND NOT EXISTS(SELECT 1 FROM execution e WHERE e.task_id=t.id AND e.kind NOT IN ('child_agent','tool_run'))
  AND NOT EXISTS(SELECT 1 FROM session s WHERE s.task_id=t.id AND s.tombstoned_at IS NULL)
 AND NOT EXISTS(SELECT 1 FROM bot_task bt WHERE bt.task_id=t.id AND bt.link_kind='managed')
  AND NOT EXISTS(SELECT 1 FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id))))::boolean;

-- name: DispQueuedIDs :many
SELECT id FROM execution WHERE host_id IS NULL AND state='preparing' AND kind='agent_run' ORDER BY seq;

-- name: DispPlacedUnhandedIDs :many
-- Placed agent runs whose newest start command no host has taken yet: placement may still replace them.
SELECT e.id FROM execution e
WHERE e.host_id IS NOT NULL AND e.state='preparing' AND e.kind='agent_run'
  AND EXISTS(SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.host_id=e.host_id AND c.kind='start'
             AND c.handed_out=false AND c.status IN ('pending','stopped'))
ORDER BY e.seq;

-- name: DispLockOrphanedPreparing :one
-- A taskless run may still have a live pipeline or conversation that owns its placement.
SELECT e.id FROM execution e
LEFT JOIN session s ON s.id = e.session_id
WHERE e.id = @id AND e.state = 'preparing' AND e.kind = 'agent_run'
  AND e.host_id IS NULL AND e.task_id IS NULL AND s.task_id IS NULL
  AND e.tombstoned_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id = e.id)
  AND CASE WHEN coalesce(s.pipeline_run_id, nullif(e.data->>'pipelineRunId', '')) IS NOT NULL THEN
    NOT EXISTS (
      SELECT 1 FROM execution p WHERE p.id = coalesce(s.pipeline_run_id, e.data->>'pipelineRunId')
        AND p.kind = 'pipeline_run' AND p.state IN ('preparing','running','waiting')
        AND p.tombstoned_at IS NULL
    )
  ELSE s.id IS NULL OR s.archived_at IS NOT NULL OR s.tombstoned_at IS NOT NULL END
FOR UPDATE OF e;

-- name: DispQueuedRank :many
-- The facts of each queued execution that queue priority sorts by (queue_priority.go). unlocks counts the open tasks of
-- the same project that accepting this execution's task alone would make ready.
SELECT e.id, coalesce(t.project_id,'')::text AS project_id,
 coalesce(t.priority,'')::text AS priority,
 concat_ws('|', coalesce(e.data->'dispatch'->>'harness',''), coalesce(e.model,''),
  coalesce(e.data->'dispatch'->>'host',''), coalesce(e.data->'dispatch'->>'account',''))::text AS resources,
 coalesce((e.data->>'createdAt')::bigint,0)::bigint AS queued_at,
 (SELECT count(*) FROM task_dependency d JOIN task c ON c.id=d.task_id
  WHERE d.depends_on_task_id=t.id AND d.kind='blocks' AND c.project_id=t.project_id
   AND c.tombstoned_at IS NULL AND c.accepted_at IS NULL AND c.held_by IS NULL
   AND NOT task_scheduled(c.state, c.not_before, now())
   AND (c.state='queued' OR (c.state='waiting' AND c.wait_reason='dependency'))
   AND NOT EXISTS(SELECT 1 FROM task_dependency o JOIN task b ON b.id=o.depends_on_task_id
    WHERE o.task_id=c.id AND o.kind='blocks' AND o.depends_on_task_id<>t.id AND NOT task_result_ready(b.id)))::int AS unlocks
FROM execution e LEFT JOIN task t ON t.id=(SELECT coalesce(e.task_id, e.review_task_id))
WHERE e.host_id IS NULL AND e.state='preparing' AND e.kind='agent_run';

-- name: DispQueuedForFailure :one
SELECT project_id, task_id FROM execution
WHERE id=$1 AND host_id IS NULL AND state='preparing' AND kind='agent_run'
 AND tombstoned_at IS NULL AND data->>'stopRequested' IS DISTINCT FROM 'true'
FOR UPDATE;

-- name: DispRouteDecision :exec
INSERT INTO route_decision(execution_id,project_id,host_id,candidates,winner)
VALUES(@execution_id,sqlc.narg(project_id),sqlc.narg(host_id),@candidates,sqlc.narg(winner));

-- name: DispWaitReason :exec
-- A new wait detail is written outside placement (a gate, a pause of a bot, a hand-out): the host refusals and the
-- placement defect recorded by the last placement pass no longer describe the wait, so they go with it.
UPDATE execution
SET wait_reason=sqlc.narg(wait_reason)::text,
 data=CASE WHEN sqlc.narg(wait_detail)::text IS NULL THEN data
      ELSE (data - 'dispatchHostRefusals' - 'placementDefect') || jsonb_build_object('waitReason', sqlc.narg(wait_reason)::text, 'waitDetail', sqlc.narg(wait_detail)::text) END
WHERE id = @id;

-- name: DispHasOtherTaskBrowserWait :one
-- Use the task index before checking state so a large unrelated dispatch queue is not part of this lookup.
SELECT EXISTS (
 SELECT 1 FROM execution
 WHERE task_id=sqlc.arg(task_id)::text AND id<>sqlc.arg(placed_execution)::text AND state::text='preparing' AND host_id IS NULL
  AND tombstoned_at IS NULL AND data->>'stopRequested' IS DISTINCT FROM 'true'
  AND data->>'waitDetail' LIKE 'coding tool unavailable: browser on %'
)::boolean;

-- name: DispRunningByHost :many
-- A host job counts once it runs, or once its script command is handed out to the host (pending/accepted before started);
-- a script step not yet handed out takes no slot (work-allocation B7). The open runs are read in seq order (walkingIndex),
-- so execution_active_seq serves them: under row security the planner combined three large indexes instead.
SELECT e.host_id::text AS host_id, count(*)::int AS n, count(*) FILTER (WHERE e.kind = 'agent_run')::int AS agent_runs
FROM (SELECT r.host_id, r.kind FROM execution r
 WHERE r.host_id IS NOT NULL AND r.kind IN ('agent_run','host_job') AND r.state IN ('preparing','running')
  AND (
    r.kind <> 'host_job'
    OR r.state = 'running'
    OR EXISTS (
      SELECT 1 FROM command c
      WHERE c.execution_id = r.id AND c.host_id = r.host_id
        AND c.kind = 'script' AND c.status IN ('pending', 'accepted') AND c.handed_out = true
    )
  )
 ORDER BY r.seq) e
GROUP BY 1;

-- name: DispAssignedMemoryRuns :many
-- Of the host jobs only a script takes the memory: the checks and errands Fleet sends (readiness and the like) are short.
-- Read in seq order (walkingIndex), as DispRunningByHost.
SELECT coalesce(e.host_id, '')::text AS host_id, e.started_at
FROM execution e
WHERE e.host_id IS NOT NULL AND e.state IN ('preparing','running')
  AND (e.kind='agent_run' OR e.kind='host_job'
   AND EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='script'))
ORDER BY e.seq;

-- name: DispReviewSiblings :many
-- Pending reviews whose callers occupy a full host. Placement follows those reviews across eligible hosts.
SELECT parent.id AS caller_id, review.id AS review_id
FROM execution parent
JOIN session child ON child.created_by_execution_id=parent.id
JOIN execution review ON review.session_id=child.id
WHERE parent.host_id=sqlc.arg(host_id)::text AND parent.kind='agent_run' AND parent.state='running'
  AND child.tombstoned_at IS NULL
  AND review.kind='agent_run' AND review.state='preparing' AND review.host_id IS NULL
  AND review.data->'dispatch'->>'reviewer'<>'';

-- name: DispQueuedHostJobsByHost :many
-- Preparing host jobs not yet handed out: no slot (DispRunningByHost), but scriptHost spreads new unpinned
-- script steps by them so a burst does not queue on one host. Excludes handed-out scripts already counted in DispRunningByHost.
SELECT e.host_id::text AS host_id, count(*)::int AS n FROM execution e
WHERE e.host_id IS NOT NULL AND e.kind = 'host_job' AND e.state = 'preparing'
  AND NOT EXISTS (
    SELECT 1 FROM command c
    WHERE c.execution_id = e.id AND c.host_id = e.host_id
      AND c.kind = 'script' AND c.status IN ('pending', 'accepted') AND c.handed_out = true
  )
GROUP BY 1;

-- name: DispStartableTasks :many
-- Ordinary autostart is first-turn only. A full-design task can advance between
-- stages after earlier runs. A task reclassified before selection can start its first
-- writer after preview work settles. Admission is rechecked under the task lock.
SELECT t.id, coalesce(t.code,'')::text AS code, t.project_id::text AS project_id, t.title,
 coalesce(t.expected_outcome,'')::text AS expected_outcome, coalesce(t.wait_reason,'')::text AS wait_reason,
 coalesce(t.directed_by,'')::text AS directed_by,
 coalesce(t.project_id='fleet' AND t.completion_requirements->>'visualImpact' IN ('visual','unknown'), false)::boolean AS full_design,
 coalesce(reduction.id, '')::text AS design_reduction_id
FROM task t
LEFT JOIN LATERAL (
 SELECT a.id FROM audit_log a WHERE a.target='task:'||t.id AND a.field='designImpactReduction' ORDER BY a.seq DESC LIMIT 1
) reduction ON t.project_id='fleet' AND t.completion_requirements->>'visualImpact' IN ('minor-ui','nonvisual')
WHERE t.project_id IS NOT NULL AND t.tombstoned_at IS NULL AND t.accepted_at IS NULL AND t.held_by IS NULL
 AND NOT task_scheduled(t.state, t.not_before, now())
 -- Every branch below needs one of these states: the other open tasks are dropped before their lookups run.
 AND t.state IN ('queued','in_progress','waiting')
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND NOT EXISTS(SELECT 1 FROM bot_task bt WHERE bt.task_id=t.id AND bt.link_kind='managed')
 AND NOT EXISTS(SELECT 1 FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id))
 AND (
  (t.project_id='fleet' AND t.completion_requirements->>'visualImpact' IN ('visual','unknown')
   AND t.state IN ('queued','in_progress','waiting'))
  OR ((t.state='queued' OR (t.state='waiting' AND t.wait_reason IN ('no worker role','no designer role','worker start refused'))
   OR (reduction.id IS NOT NULL AND t.state IN ('waiting','in_progress')))
   AND NOT EXISTS(SELECT 1 FROM execution e WHERE e.task_id=t.id AND e.kind NOT IN ('child_agent','tool_run')
    AND NOT (reduction.id IS NOT NULL AND e.kind='agent_run' AND e.observation='confirmed'
     AND e.state IN ('succeeded','failed','cancelled')
     AND (coalesce(e.profile_id,e.data->'agentConfig'->>'id','')=sqlc.arg(designer_profile)::text
      OR (e.state='cancelled' AND e.started_at IS NULL
       AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='start')))))
   AND NOT EXISTS(SELECT 1 FROM session s WHERE s.task_id=t.id AND s.tombstoned_at IS NULL AND (
    (reduction.id IS NULL AND s.project_id='fleet' AND s.archived_at IS NULL AND s.director_access_revoked_at IS NULL AND s.payload->'agentConfig'->>'id'=sqlc.arg(designer_profile)::text)
    OR EXISTS(SELECT 1 FROM execution e WHERE e.session_id=s.id AND e.kind='agent_run' AND e.state IN ('preparing','running','waiting') AND e.tombstoned_at IS NULL)
    OR EXISTS(SELECT 1 FROM queued_message m WHERE m.session_id=s.id AND m.state IN ('queued','steering') AND m.tombstoned_at IS NULL)
   )))
 )
ORDER BY t.priority DESC, t.created_at;

-- name: DispLatestDesignCard :one
SELECT q.id,q.updated_at,q.state,q.answer FROM question q WHERE q.task_id=$1
 AND (q.data ? 'designOffer' OR q.data->'productChoice' ? 'unsealedArtifacts')
ORDER BY q.seq DESC LIMIT 1;

-- name: DispDesignPreviewReserved :one
SELECT (EXISTS(
 SELECT 1 FROM session s WHERE s.task_id=sqlc.arg(task_id) AND s.tombstoned_at IS NULL
 AND s.archived_at IS NULL AND s.director_access_revoked_at IS NULL
 AND s.payload->>'role'='designer' AND s.payload->'agentConfig'->>'id'=sqlc.arg(designer_profile)::text
 AND (sqlc.narg(withdrawn_at)::timestamptz IS NULL OR s.created_at>sqlc.narg(withdrawn_at)::timestamptz
      OR NOT EXISTS (SELECT 1 FROM execution e WHERE e.session_id=s.id AND e.kind='agent_run'))
) OR EXISTS(
 SELECT 1 FROM execution e WHERE e.task_id=sqlc.arg(task_id) AND e.kind='agent_run'
 AND coalesce(e.profile_id,e.data->'agentConfig'->>'id')=sqlc.arg(designer_profile)::text
 AND (sqlc.narg(withdrawn_at)::timestamptz IS NULL OR e.started_at>sqlc.narg(withdrawn_at)::timestamptz)
))::boolean AS reserved;

-- name: DispDesignPreviewBlocked :one
-- A pre-selection writer can be parked without holding up the preview. A start
-- already bound to a host, including an unconfirmed one, must settle first.
-- Find executions by task or by a matching session before applying the blocking rules.
SELECT EXISTS(
 SELECT 1 FROM (
  SELECT x.id, x.session_id, x.kind, x.state, x.observation, x.project_id,
         x.tombstoned_at, x.host_id, x.started_at, x.profile_id, x.data
  FROM execution x WHERE x.task_id=sqlc.arg(task_id)
  UNION ALL
  SELECT x.id, x.session_id, x.kind, x.state, x.observation, x.project_id,
         x.tombstoned_at, x.host_id, x.started_at, x.profile_id, x.data
  FROM session linked JOIN execution x ON x.session_id=linked.id
  WHERE (linked.task_id=sqlc.arg(task_id) OR linked.delivery_id=sqlc.arg(task_id))
  AND x.task_id IS DISTINCT FROM sqlc.arg(task_id)
 ) e
 LEFT JOIN session s ON s.id=e.session_id
 WHERE e.kind NOT IN ('tool_run','child_agent') AND e.tombstoned_at IS NULL
 AND (e.state IN ('preparing','running','waiting') OR e.observation='unconfirmed')
 AND NOT (e.kind='agent_run' AND e.project_id IS NOT DISTINCT FROM 'fleet' AND e.state='preparing' AND e.host_id IS NULL AND e.started_at IS NULL
          AND coalesce(e.profile_id,e.data->'agentConfig'->>'id','')<>'codex-designer'
          AND coalesce(e.data->'dispatch'->>'access',s.payload->>'access','write')<>'read'
          AND NOT EXISTS (SELECT 1 FROM command c WHERE c.execution_id=e.id AND c.kind='start'))
) AS blocked;

-- name: DispActiveDesigner :one
SELECT EXISTS (
 SELECT 1 FROM execution e WHERE e.task_id=sqlc.arg(task_id)::text
 AND e.kind='agent_run' AND e.tombstoned_at IS NULL AND e.state IN ('preparing','running','waiting')
 AND coalesce(e.profile_id,e.data->'agentConfig'->>'id')=sqlc.arg(designer_profile)::text
)::boolean;

-- name: DispLatestDesignerRun :one
-- The designer run a request for draft pictures continues: the task's newest one, whatever ran after it.
SELECT e.id FROM execution e WHERE e.task_id=sqlc.arg(task_id)::text
 AND e.kind='agent_run' AND e.tombstoned_at IS NULL
 AND coalesce(e.profile_id,e.data->'agentConfig'->>'id')=sqlc.arg(designer_profile)::text
ORDER BY e.seq DESC LIMIT 1;

-- name: DispTaskSetWaitReason :exec
UPDATE task SET wait_reason=sqlc.narg(wait_reason), updated_at=now() WHERE id= @id AND state='queued' AND wait_reason IS DISTINCT FROM sqlc.narg(wait_reason);

-- name: ExecutionOfflineReclaimable :one
-- Whether the run is one no offline host can finish (execution_offline_reclaimable): the stop settles it here.
SELECT execution_offline_reclaimable(e, @offline_secs::float8)::boolean AS reclaimable FROM execution e WHERE e.id=sqlc.arg(id)::text;

-- name: HostOfflineFacts :one
SELECT f.last_seen::timestamptz AS last_seen, f.name::text AS name FROM host_offline_facts(sqlc.arg(id)::text) f;

-- name: DispTaskStarted :one
-- Whether an agent already ran for the task: its later runs pass the project start gate.
SELECT EXISTS (SELECT 1 FROM execution WHERE task_id = @task_id AND kind = 'agent_run' AND started_at IS NOT NULL);
