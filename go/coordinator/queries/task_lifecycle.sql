-- name: TaskWakeDirty :exec
INSERT INTO task_wake(id,kind,source_id,task_id,project_id)
SELECT 'task:'||t.id,'task',t.id,t.id,t.project_id FROM task t
WHERE t.id=$1 AND (t.state IN ('queued','in_progress','waiting','paused')
 OR (t.state='failed' AND EXISTS (SELECT 1 FROM task_delivery_result dr WHERE dr.task_id=t.id
  AND dr.project_id=t.project_id AND dr.proof->>'stage'='installed' AND dr.proof->>'delivered'='true'
  AND coalesce(dr.proof->>'rollbackConfirmed','false')<>'true')))
ON CONFLICT (id) DO UPDATE SET revision=task_wake.revision+1,disposition=NULL;

-- name: TaskWakeAnswer :exec
INSERT INTO task_wake(id,kind,source_id,task_id,project_id)
SELECT 'reply:'||qq.id,'reply',qq.id,coalesce(qq.task_id,s.task_id),coalesce(qq.project_id,s.project_id,t.project_id)
FROM question qq LEFT JOIN session s ON s.id=qq.session_id
LEFT JOIN task t ON t.id=coalesce(qq.task_id,s.task_id)
WHERE qq.id=$1 AND qq.state='answered' AND qq.kind IN ('agent_question','operator_decision')
 AND NOT (qq.data ? 'reviewConvergence')
 AND (qq.task_id IS NOT NULL OR (qq.session_id IS NOT NULL AND qq.asked_by='execution:'||qq.execution_id))
ON CONFLICT (id) DO NOTHING;

-- name: TaskWakeAuditReviewReplies :many
SELECT w.id
FROM task_wake w JOIN question q ON w.source_id=q.id AND w.id='reply:'||q.id
WHERE w.kind='reply' AND w.task_id=q.task_id AND q.state='answered'
 AND q.kind='operator_decision' AND q.data ? 'reviewConvergence'
 AND w.disposition IS DISTINCT FROM 'decision recorded'
 AND (w.disposition IS NULL OR w.disposition IN ('reply receipt needs recovery','asking session requires recovery',
  'asking execution unavailable','asking turn ownership requires recovery','reply requires recovery','reconciliation exhausted')
  OR EXISTS (SELECT 1 FROM queued_message m
   WHERE m.request_id=w.id AND m.source='wake' AND m.state='queued' AND m.tombstoned_at IS NULL))
ORDER BY w.created_at,w.id LIMIT $1;

-- name: TaskWakeSettleReviewReplies :many
-- These answers already have their own admission path. Keep the wake and queue records as receipts.
WITH settled AS (
 UPDATE task_wake w SET disposition='decision recorded',wait_reason=NULL
 FROM question q
 WHERE w.id=ANY(sqlc.arg(wake_ids)::text[]) AND w.kind='reply'
  AND w.source_id=q.id AND w.id='reply:'||q.id AND w.task_id=q.task_id AND q.state='answered'
  AND q.kind='operator_decision' AND q.data ? 'reviewConvergence'
  AND w.disposition IS DISTINCT FROM 'decision recorded'
 RETURNING w.id,w.task_id
), cancelled AS (
 UPDATE queued_message m SET state='cancelled'
 FROM settled w, session s
 WHERE s.id=m.session_id AND s.task_id=w.task_id AND m.request_id=w.id
  AND m.source='wake' AND m.state='queued' AND m.tombstoned_at IS NULL
)
SELECT DISTINCT task_id FROM settled;

-- name: TaskWakeReplyTarget :one
-- An existing receipt keeps its original destination even if a newer session has since run.
SELECT s.id AS session_id, last_run.id AS execution_id
FROM session s
JOIN LATERAL (
 SELECT e.id,e.seq FROM execution e
 WHERE e.task_id=s.task_id AND e.session_id=s.id AND e.kind='agent_run' AND e.tombstoned_at IS NULL
 ORDER BY e.seq DESC LIMIT 1
) last_run ON true
CROSS JOIN LATERAL (
 SELECT EXISTS (SELECT 1 FROM message m WHERE m.session_id=s.id AND m.request_id=sqlc.arg(request_id)::text)
 OR EXISTS (SELECT 1 FROM queued_message m WHERE m.session_id=s.id AND m.request_id=sqlc.arg(request_id)::text) AS found
) receipt
WHERE s.task_id=sqlc.arg(task_id)::text AND s.tombstoned_at IS NULL
 AND coalesce(nullif(s.payload->>'role',''),s.payload->'agentConfig'->>'id') IN ('worker','pm')
 AND (sqlc.arg(allow_worker)::boolean OR coalesce(nullif(s.payload->>'role',''),s.payload->'agentConfig'->>'id')='pm' OR receipt.found)
ORDER BY receipt.found DESC, last_run.seq DESC
LIMIT 1;

-- name: TaskWakeBlocker :exec
INSERT INTO task_wake(id,kind,source_id,project_id)
SELECT 'blocker:'||t.id,'blocker',t.id,t.project_id FROM task t WHERE t.id=$1
 AND EXISTS (SELECT 1 FROM task_dependency WHERE depends_on_task_id=t.id AND kind='blocks')
ON CONFLICT (id) DO UPDATE SET revision=task_wake.revision+1,disposition=NULL,cursor_id=NULL;

-- name: TaskWakeDue :many
SELECT id,revision,attempts,next_attempt_at FROM task_wake
WHERE disposition IS NULL AND next_attempt_at<=sqlc.arg(due_at)
ORDER BY next_attempt_at,id LIMIT $1;

-- name: TaskWakeWait :exec
UPDATE task_wake SET wait_reason= @reason WHERE id=$1;

-- name: SessionEarlierReply :one
SELECT EXISTS (
 SELECT 1 FROM task_wake w JOIN question answer ON answer.id=w.source_id
 LEFT JOIN question current ON current.id=sqlc.narg(question_id)::text
 WHERE w.kind='reply' AND w.disposition IS NULL
 AND (answer.session_id= @session_id OR (answer.session_id IS NULL AND w.task_id=sqlc.narg(task_id)::text))
 AND CASE WHEN current.id IS NOT NULL THEN
    (answer.answered_at,answer.seq)<(current.answered_at,current.seq)
   ELSE sqlc.narg(before_at)::timestamptz IS NULL OR answer.answered_at<sqlc.narg(before_at)::timestamptz
 END
)::boolean;

-- name: TaskReplyBlockedByQuestion :one
SELECT EXISTS (
 SELECT 1 FROM question other JOIN question answered ON answered.id= @question_id
 WHERE other.task_id= @task_id AND other.state='open' AND other.tombstoned_at IS NULL
 AND other.kind IN ('agent_question','operator_decision','secret')
 AND (other.class <> 'information' OR other.addressed_to LIKE 'bot:%')
 AND NOT (other.session_id IS NOT DISTINCT FROM answered.session_id AND other.session_id IS NOT NULL
  AND other.asked_at >= date_trunc('milliseconds',answered.answered_at) AND other.seq>answered.seq)
)::boolean;

-- name: TaskWakeGet :one
SELECT * FROM task_wake WHERE id=$1 FOR UPDATE;

-- name: TaskWakeFinish :exec
UPDATE task_wake SET disposition=sqlc.arg(disposition),wait_reason=NULL WHERE id=$1;

-- name: TaskWakeReadAnswer :exec
WITH seen AS (
 UPDATE task_wake w SET disposition='read by asking session',wait_reason=NULL
 WHERE w.id=$1 AND w.kind='reply' AND (w.disposition IS NULL OR w.disposition='ordinary message recorded') RETURNING w.id
)
UPDATE queued_message m SET state='cancelled' FROM seen
WHERE m.request_id=seen.id AND m.source='wake' AND m.state='queued';

-- name: TaskWakeDependents :many
SELECT d.task_id FROM task_dependency d
WHERE d.depends_on_task_id=sqlc.arg(blocker)::text AND d.kind='blocks'
 AND d.task_id>sqlc.arg(after_id)::text
ORDER BY d.task_id LIMIT $1;

-- name: TaskWakeAdvance :exec
UPDATE task_wake SET cursor_id=sqlc.arg(cursor_id) WHERE id=$1;

-- name: TaskWakePendingReply :one
SELECT EXISTS (
 SELECT 1 FROM task_wake w JOIN question qq ON qq.id=w.source_id
 WHERE w.kind='reply' AND w.disposition IS NULL
 AND (w.task_id=sqlc.arg(task_id) OR qq.session_id=sqlc.arg(session_id))
)::boolean;

-- name: TaskReplyRecoveryBlocked :one
-- A Problem can be closed as a duplicate while its reply receipt still needs reconciliation.
SELECT EXISTS (
 SELECT 1 FROM task_wake w JOIN question qq ON qq.id=w.source_id
 WHERE w.kind='reply' AND (w.task_id=sqlc.arg(task_id)::text OR qq.session_id=sqlc.narg(session_id)::text)
 AND w.disposition IN ('reply receipt needs recovery','asking session requires recovery','asking execution unavailable',
   'asking turn ownership requires recovery','reply requires recovery','reconciliation exhausted')
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id=sqlc.arg(task_id)::text AND e.kind='agent_run'
   AND e.started_at>qq.answered_at AND e.tombstoned_at IS NULL
   AND coalesce(e.request_id,'') NOT LIKE 'recover:%' AND coalesce(e.request_id,'') NOT LIKE 'verify-delivery:%')
)::boolean;

-- name: LostRunPublishingUnconfirmed :one
-- A publisher can outlive the originating run. A terminal host receipt alone
-- does not establish whether the forge mutation happened.
SELECT (EXISTS (
 SELECT 1 FROM audit_log intent
 WHERE intent.target='execution:'||sqlc.arg(execution_id)::text AND intent.field='publishing_intent'
 AND NOT EXISTS (
  SELECT 1 FROM audit_log a WHERE a.target='publishing:taskqorg/fleet' AND a.project_id=intent.project_id
  AND a.seq>intent.seq AND a.value->>'sourceExecutionId'=sqlc.arg(execution_id)::text
  AND a.field=intent.value->>'action'
  AND (
   (a.value->>'commandId'=intent.value->>'commandId'
    AND a.value->'result'->>'appAuthorizationKey'=intent.value->>'authorizationKey'
    AND coalesce(a.value->>'requestId','')=intent.value->>'requestId')
   OR (intent.value->>'draftRebase'='true' AND a.value->'result'->>'draftRebase'='true'
       AND a.value->>'number'=intent.value->>'number'
       AND a.value->'result'->>'expectedRemoteHeadSha'=intent.value->>'lease')
  )
  AND a.value->>'branch'=intent.value->>'branch'
  AND (intent.value->>'head'='' OR a.value->>'headSha'=intent.value->>'head')
  AND coalesce(a.value->>'error','')=''
 )
) OR EXISTS (
 SELECT 1 FROM command c
 WHERE c.kind='publishing' AND c.tombstoned_at IS NULL
 AND c.payload->'payload'->>'sourceExecutionId'=sqlc.arg(execution_id)::text
 AND c.payload->'payload'->>'action' NOT IN ('status','capabilities')
 AND (c.handed_out OR c.status<>'stopped')
 AND NOT EXISTS (
  SELECT 1 FROM audit_log a WHERE a.target LIKE 'publishing:%' AND a.project_id=c.project_id
  AND a.value->>'commandId'=c.id AND a.field=c.payload->'payload'->>'action'
  AND coalesce(a.value->>'error','')=''
 )
))::boolean;

-- name: DirectPublishingIntentExists :one
SELECT EXISTS (
 SELECT 1 FROM audit_log
 WHERE target='execution:'||sqlc.arg(execution_id)::text AND field='publishing_intent'
 AND value->>'authorizationKey'=sqlc.arg(authorization_key)::text
)::boolean;

-- name: TaskSupersededDeliveryReplyProblems :many
-- A confirmed pre-install follow-up can supersede an old ownership refusal.
-- Conflicting receipts keep their recovery route.
SELECT p.id FROM problem p
JOIN execution e ON e.id=sqlc.arg(followup)::text
WHERE p.cause='problem:task-recovery:'||e.task_id||':reply' AND p.source='task-recovery'
 AND p.state='open' AND p.question_id IS NULL AND p.project_id=e.project_id
 AND p.data->>'sessionId'=e.session_id
 AND e.kind='agent_run' AND e.state='succeeded' AND e.observation='confirmed'
 AND e.tombstoned_at IS NULL AND e.ended_at<sqlc.arg(installed_at)::timestamptz
 AND coalesce(e.request_id,'') NOT LIKE 'recover:%' AND coalesce(e.request_id,'') NOT LIKE 'verify-delivery:%'
 AND EXISTS (
  SELECT 1 FROM question qq JOIN task_wake w ON w.id='reply:'||qq.id
  WHERE qq.state='answered' AND qq.tombstoned_at IS NULL AND qq.project_id=e.project_id
   AND qq.session_id=e.session_id AND qq.execution_id=p.data->>'executionId'
   AND qq.execution_id<>e.id AND qq.answered_at<e.started_at AND w.task_id=e.task_id
   AND w.disposition='asking turn ownership requires recovery'
 );

-- name: TaskWakeAuditAnswers :many
SELECT qq.id FROM question qq LEFT JOIN session s ON s.id=qq.session_id AND qq.asked_by='execution:'||qq.execution_id
LEFT JOIN task t ON t.id=coalesce(qq.task_id,s.task_id)
WHERE qq.state='answered' AND qq.kind IN ('agent_question','operator_decision')
 AND NOT (qq.data ?| ARRAY['deliveryAuthority','stallEscalation','designUnsealedSelection','reviewConvergence'])
 AND qq.data->>'idle' IS DISTINCT FROM 'true'
 AND (t.state IN ('queued','in_progress','waiting','paused')
  OR (s.id IS NOT NULL AND qq.task_id IS NULL AND s.task_id IS NULL
   AND qq.execution_id=(SELECT e.id FROM execution e WHERE e.session_id=s.id AND e.kind='agent_run' ORDER BY e.seq DESC LIMIT 1)))
 AND NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.id='reply:'||qq.id)
 AND NOT EXISTS (SELECT 1 FROM execution newer JOIN execution asker ON asker.id=qq.execution_id
  WHERE newer.session_id=s.id AND newer.kind='agent_run' AND newer.seq>asker.seq)
 AND (s.id IS NOT NULL OR NOT EXISTS (
  SELECT 1 FROM execution newer WHERE newer.task_id=t.id AND newer.kind='agent_run'
   AND newer.started_at>qq.answered_at AND newer.tombstoned_at IS NULL
 ))
ORDER BY qq.answered_at,qq.id LIMIT $1;

-- name: TaskInactiveInProgress :many
-- Repair the stored state even when a Problem already owns recovery.
SELECT t.id FROM task t
WHERE t.state='in_progress' AND t.tombstoned_at IS NULL
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.kind NOT IN ('child_agent','tool_run') AND e.tombstoned_at IS NULL
  AND e.state IN ('preparing','running','waiting') AND NOT (e.data ? 'receiptHistoryOnly')
  AND (e.task_id=t.id OR (e.task_id IS NULL AND EXISTS (
   SELECT 1 FROM session s WHERE s.id=e.session_id AND s.task_id=t.id))))
 AND NOT EXISTS (SELECT 1 FROM queued_message m JOIN session s ON s.id=m.session_id
  WHERE coalesce(nullif(m.task_id,''),s.task_id)=t.id AND m.tombstoned_at IS NULL AND m.state IN ('queued','steering'))
ORDER BY t.updated_at,t.id LIMIT $1;

-- name: TaskNeedsRecoveryWake :one
-- A newly settled recovery wait needs one wake unless its recovery is already owned.
SELECT (NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.id='task:'||sqlc.arg(task_id)::text AND w.disposition IS NULL)
    AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.state='open' AND p.source='task-recovery' AND p.data->>'taskId'=sqlc.arg(task_id)::text))::boolean;

-- name: TaskWakeAuditTasks :many
SELECT candidate.id FROM (
SELECT t.id,t.updated_at FROM task t
LEFT JOIN LATERAL (
 SELECT e.id,e.kind,e.state,e.observation,e.ended_at
 FROM execution e WHERE e.task_id=t.id AND e.kind NOT IN ('pipeline_step','child_agent','tool_run') AND e.tombstoned_at IS NULL
 AND (e.parent_execution_id IS NULL OR (e.kind='agent_run' AND e.delegation IS NULL AND EXISTS (
  SELECT 1 FROM execution up WHERE up.id=e.parent_execution_id AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM e.task_id)))
 AND NOT (e.state='cancelled' AND (
  coalesce(e.data->>'automaticStop','')='superseded' OR (coalesce(e.data->>'automaticStop','')='deadline' AND EXISTS (
   SELECT 1 FROM task_recovery r WHERE r.task_id=e.task_id AND r.generation>1 AND r.execution_id IS DISTINCT FROM e.id
  ))
 ))
 ORDER BY e.seq DESC LIMIT 1
) latest ON true
LEFT JOIN task_recovery recovery ON recovery.task_id=t.id
LEFT JOIN task_wake wake ON wake.id='task:'||t.id
WHERE t.state IN ('waiting','in_progress') AND t.tombstoned_at IS NULL
 AND (wake.id IS NULL OR wake.disposition IS NOT NULL)
 -- Do not re-arm an exact stalled upload until the same durable claim changes.
 -- The audit reads committed materialization/terminal state, whatever order the quiet wake observed.
 AND NOT EXISTS (
  SELECT 1 FROM required_reservation_intent r
  JOIN execution e ON e.id=r.execution_id AND e.task_id=t.id AND e.project_id=r.project_id
  -- Keep the existence check scoped to this cause even for a generic plan.
  JOIN LATERAL (
   SELECT 1 FROM problem p
   WHERE p.cause='problem:artifact-reservation:'||r.artifact_id AND p.project_id=r.project_id
    AND p.source='artifact-reservation' AND p.tombstoned_at IS NULL AND p.data->>'executionId'=r.execution_id
    AND p.opened_at>=coalesce(r.initiation_started_at,r.created_at)
   LIMIT 1
  ) exact_problem ON true
  WHERE starts_with(wake.disposition,'installed original reservation stalled:')
   AND r.artifact_id=substr(wake.disposition,length('installed original reservation stalled:')+1)
   AND r.project_id=t.project_id AND r.state='pending' AND r.initiating
   AND NOT EXISTS (SELECT 1 FROM artifact a WHERE a.id=r.artifact_id)
 )
 AND (
  starts_with(wake.disposition,'installed original reservation stalled:')
  OR (t.wait_reason='dependency' AND NOT EXISTS (
   SELECT 1 FROM task_dependency d LEFT JOIN task b ON b.id=d.depends_on_task_id
   WHERE d.task_id=t.id AND d.kind='blocks' AND b.state IN ('queued','in_progress','waiting','paused')
  ))
  OR EXISTS (
   -- The previous replan timeout settled its wake while waiting for a stop.
   SELECT 1 FROM task_wake w JOIN problem p ON p.cause='review-nonconvergent:'||t.id
   WHERE w.id='task:'||t.id AND w.disposition='review replan timed out, awaiting stop'
     AND p.state='open' AND p.tombstoned_at IS NULL AND p.data->>'timedOut'='true'
     AND p.data->>'escalated' IS DISTINCT FROM 'true' AND p.data->>'finished' IS DISTINCT FROM 'true'
     AND t.held_by IS NULL
  )
  OR EXISTS (
   -- An earlier release settled the wake on a failed retirement admission it stored as terminal.
   SELECT 1 FROM problem p
   WHERE p.cause='review-nonconvergent:'||t.id AND p.state='open' AND p.tombstoned_at IS NULL
    AND p.data ? 'appliedAt' AND t.held_by IS NULL
    AND (p.data->'change'->>'closeError' LIKE 'The exact PR retirement could not be admitted%'
     -- or the coordinator's own pre-forge publisher refusal, stored as terminal before the retry.
     OR ((p.data->'change'->>'closeError' LIKE '409 {%"message":"Publisher command is inactive"}%'
       OR p.data->'change'->>'closeError' LIKE '409 {%"message":"Publishing retirement command is inactive"}%'
       -- or the host's call to the coordinator's publishing route that got no HTTP response.
       OR p.data->'change'->>'closeError' ~ '^\s*Post "https?://[^"\s?#]+/api/hosts/publishing/(app|retirement)": \S[^\r\n]*\s*$')
      AND p.data->'change'->>'appliedAction' IS DISTINCT FROM 'Cancel'))
  )
  OR EXISTS (
   -- Repair a missed terminal wake for a replan without a proposal.
   SELECT 1 FROM problem p JOIN execution e ON e.id=p.data->>'executionId'
   WHERE p.cause='review-nonconvergent:'||t.id AND p.source='review-convergence'
    AND t.wait_reason='review replan' AND t.held_by IS NULL
    AND p.state='open' AND p.tombstoned_at IS NULL AND p.question_id IS NULL
    AND NOT (p.data ?| ARRAY['proposal','finished','escalated','escalationReason','appliedAt','restartState'])
    AND e.state IN ('succeeded','failed','cancelled') AND e.observation='confirmed' AND e.tombstoned_at IS NULL
    AND e.task_id=t.id AND e.project_id=t.project_id
    AND e.session_id=p.data->>'sessionId' AND e.data->>'reviewReplan'='true'
  )
  OR EXISTS (
   SELECT 1 FROM question q JOIN execution e ON e.id=q.execution_id
   WHERE q.task_id=t.id AND q.kind='acceptance' AND q.state='open'
    AND (task_recovery_offer_retired(q.id) OR NOT (e.kind NOT IN ('pipeline_step','child_agent','tool_run') AND (e.parent_execution_id IS NULL OR (e.kind='agent_run' AND e.delegation IS NULL AND EXISTS (
  SELECT 1 FROM execution up WHERE up.id=e.parent_execution_id AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM e.task_id)))))
  )
  OR (
   ((
    t.state='waiting' AND t.held_by IS NULL
    AND t.wait_reason IN ('awaiting result','awaiting recovery',
      'awaiting delivery proof (project delivery observer)','awaiting live-check proof (authorized verification execution)')
    AND coalesce(CASE WHEN recovery.deadline<=now() THEN task_recovery_deadline(recovery) ELSE recovery.deadline END,
      CASE WHEN t.wait_reason<>'awaiting delivery proof (project delivery observer)' THEN greatest(t.state_at,latest.ended_at)
        ELSE (SELECT greatest(t.state_at,latest.ended_at,dr.stage_since) FROM task_delivery_result dr
          WHERE dr.task_id=t.id AND dr.proof->>'delivered'='true') END + sqlc.arg(recovery_window_seconds)::int * interval '1 second') <= now()
    AND NOT (coalesce(latest.state='cancelled',false) AND EXISTS (SELECT 1 FROM task_wake w WHERE w.id='task:'||t.id AND w.disposition='technical recovery blocked'))
    AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open'
      AND qq.tombstoned_at IS NULL AND (qq.kind<>'acceptance' OR coalesce(qq.addressed_to,'') NOT LIKE 'bot:%'))
    AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.state='open'
      AND (p.cause IN ('problem:task-recovery:'||t.id||':recovery_deadline',
                       'problem:task-recovery:'||t.id||':recovery_exhausted')
        OR (p.source='task-recovery' AND p.data->>'taskId'=t.id AND p.stall_since IS NOT NULL AND EXISTS (
          SELECT 1 FROM question qq WHERE qq.id=p.question_id AND qq.state='open' AND qq.tombstoned_at IS NULL
        ))
        OR (p.cause='problem:task-recovery:'||t.id||':delivery' AND EXISTS (
          SELECT 1 FROM task_delivery_result dr WHERE dr.task_id=t.id
            AND dr.proof->>'stage'='installed' AND dr.proof->>'delivered'='true'
        ))))
   ) OR (
    latest.state IN ('succeeded','failed','cancelled')
    AND EXISTS (SELECT 1 FROM problem p WHERE p.state='open' AND p.cause='problem:task-recovery:'||t.id||':missing_result'
     AND p.question_id IS NULL AND coalesce(p.data->>'executionId','')='')
   ) OR (
    NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open')
    -- A task its owner finishes outside Fleet has nothing to reconcile (T-FLT-1141).
    AND coalesce(t.wait_reason,'') NOT LIKE 'finishing outside Fleet%'
    -- The exact withdrawn replan decision already settled this wake. A different
    -- decision or a new event can still wake the task through its normal path.
    AND NOT EXISTS (
     SELECT 1 FROM problem p JOIN question q ON q.id=p.question_id
     WHERE wake.disposition='review replan decision withdrawn: '||q.id AND t.wait_reason='review replan'
       AND p.cause='review-nonconvergent:'||t.id AND p.source='review-convergence'
       AND p.state='open' AND p.tombstoned_at IS NULL AND p.project_id IS NOT DISTINCT FROM t.project_id
       AND p.data->>'taskId'=t.id AND p.data->>'escalated'='true'
       AND p.data->>'finished' IS DISTINCT FROM 'true' AND p.data->>'restartState' IS DISTINCT FROM 'pending'
       AND q.state='withdrawn' AND q.kind='operator_decision' AND q.tombstoned_at IS NULL
       AND q.task_id=t.id AND q.project_id IS NOT DISTINCT FROM t.project_id
       AND q.data->'reviewConvergence'->>'replanProblemId'=p.id
    )
    AND NOT EXISTS (SELECT 1 FROM task_wake settled JOIN problem p
     ON p.state='open' AND p.source='task-recovery' AND p.data->>'taskId'=t.id
     WHERE settled.id='task:'||t.id AND settled.disposition IS NOT NULL)
    AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.state='open' AND p.cause='problem:task-recovery:'||t.id||':stalled')
    AND (t.wait_reason='awaiting result' OR EXISTS (
     SELECT 1 FROM task_delivery_result dr WHERE dr.task_id=t.id
    ) OR (t.wait_reason IS DISTINCT FROM 'awaiting implementation' AND t.wait_reason IS DISTINCT FROM 'awaiting recovery'
     AND latest.state='succeeded' AND latest.kind IN ('agent_run','pipeline_run') AND latest.observation='confirmed'))
   ) OR (
    t.wait_reason='awaiting recovery' AND latest.state='cancelled' AND latest.kind='agent_run' AND latest.observation='confirmed'
    AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open')
    AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.state='open' AND p.source='task-recovery' AND p.data->>'taskId'=t.id
      AND coalesce(p.data->>'executionId','') IN ('',latest.id))
    AND NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.id='task:'||t.id AND w.disposition='technical recovery blocked')
   ))
   AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id=t.id AND e.kind NOT IN ('child_agent','tool_run')
     AND e.state IN ('preparing','running','waiting'))
   AND NOT EXISTS (SELECT 1 FROM queued_message m JOIN session s ON s.id=m.session_id
     WHERE coalesce(nullif(m.task_id,''),s.task_id)=t.id AND m.tombstoned_at IS NULL AND m.state IN ('queued','steering'))
  )
 )
UNION ALL
SELECT t.id,t.updated_at FROM task_delivery_result dr JOIN task t ON t.id=dr.task_id AND t.project_id=dr.project_id
WHERE t.state='failed' AND t.tombstoned_at IS NULL
 AND dr.proof->>'stage'='installed' AND dr.proof->>'delivered'='true'
 AND coalesce(dr.proof->>'rollbackConfirmed','false')<>'true'
 AND NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.id='task:'||t.id
  AND (w.disposition IS NULL OR w.disposition IN ('historical installed delivery gap eligible','historical installed delivery ineligible for gap')))
) candidate
ORDER BY candidate.updated_at,candidate.id LIMIT sqlc.arg(lim)::int;

-- name: TaskUnresolvableDependency :one
SELECT EXISTS (
 SELECT 1 FROM task_dependency d LEFT JOIN task b ON b.id=d.depends_on_task_id
 WHERE d.task_id=$1 AND d.kind='blocks' AND (b.id IS NULL OR b.state IN ('failed','cancelled'))
)::boolean;

-- name: TaskDependencyCyclePath :one
-- The shortest chain dependent -> prerequisite -> ... -> dependent a new blocks link would close; empty when none.
WITH RECURSIVE walk(id, path) AS (
 SELECT p, ARRAY[sqlc.arg(dependent)::text, p] FROM unnest(sqlc.arg(prerequisites)::text[]) p
 UNION ALL
 SELECT d.depends_on_task_id, w.path || d.depends_on_task_id FROM task_dependency d JOIN walk w ON d.task_id=w.id
 WHERE d.kind='blocks' AND w.id<>sqlc.arg(dependent)::text AND NOT d.depends_on_task_id = ANY(w.path[2:])
)
SELECT coalesce((SELECT w.path FROM walk w WHERE w.id=sqlc.arg(dependent)::text ORDER BY cardinality(w.path) LIMIT 1), '{}')::text[] AS path;

-- name: TaskDeliveryProofPut :execrows
-- A proof that ends the wait for delivery, or starts it again, stores the wait in the recovery deadline first.
WITH waited AS (
 UPDATE task_recovery r SET deadline=task_recovery_deadline(r),clock_at=now() WHERE r.task_id=$1
  AND coalesce(($3::jsonb)->>'delivered','') IS DISTINCT FROM
   coalesce((SELECT p.proof->>'delivered' FROM task_delivery_result p WHERE p.task_id=$1),'')
)
INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key)
VALUES ($1,$2,$3,$4)
ON CONFLICT (task_id) DO UPDATE SET proof=excluded.proof,verification_key=excluded.verification_key,
 stage_since=CASE WHEN task_delivery_result.verification_key=excluded.verification_key
   AND task_delivery_result.proof->>'delivered'=excluded.proof->>'delivered'
   THEN task_delivery_result.stage_since ELSE now() END
WHERE (task_delivery_result.proof IS DISTINCT FROM excluded.proof
 OR task_delivery_result.verification_key IS DISTINCT FROM excluded.verification_key)
 AND (task_delivery_result.proof->>'url' IS DISTINCT FROM excluded.proof->>'url'
  OR excluded.proof->>'stage'='ambiguous'
  OR coalesce(CASE WHEN pg_input_is_valid(task_delivery_result.proof->>'mergedAt', 'timestamp with time zone')
       THEN (task_delivery_result.proof->>'mergedAt')::timestamptz END, '-infinity')
     <= coalesce(CASE WHEN pg_input_is_valid(excluded.proof->>'mergedAt', 'timestamp with time zone')
       THEN (excluded.proof->>'mergedAt')::timestamptz END, '-infinity'));

-- name: TaskDeliveryProof :one
SELECT * FROM task_delivery_result WHERE task_id=$1;

-- name: TaskPreMergeBriefMessage :one
SELECT coalesce(m.text,'')::text
FROM task t JOIN session s ON s.task_id=t.id AND s.project_id=t.project_id
JOIN message m ON m.session_id=s.id AND m.project_id=t.project_id
JOIN execution e ON e.id=m.execution_id AND e.task_id=t.id AND e.project_id=t.project_id AND e.session_id=s.id
WHERE t.id=sqlc.arg(task_id) AND m.id=sqlc.arg(message_id)
 AND m.tombstoned_at IS NULL AND e.tombstoned_at IS NULL AND s.tombstoned_at IS NULL
 AND e.kind='agent_run' AND e.started_at<=sqlc.arg(merged_at)::timestamptz AND m.updated_at<=sqlc.arg(merged_at)::timestamptz
 AND m.sent_by IN (t.directed_by,t.created_by,t.requested_by);

-- name: TaskDeliveryProofRekey :exec
UPDATE task_delivery_result SET verification_key=sqlc.arg(verification_key) WHERE task_id=sqlc.arg(task_id);

-- name: TaskHasDeliveryVerification :one
SELECT EXISTS (SELECT 1 FROM task_delivery_verification WHERE task_id=$1)::boolean;

-- name: TaskDeliveryPublisher :one
-- Scope task agent runs and use the stored publication identity for the receipt lookup under RLS.
-- A repeated audit receipt does not move the selected publisher's first publication.
WITH sources AS MATERIALIZED (
 SELECT e.id FROM execution e
 WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id=sqlc.arg(project_id)::text
  AND e.kind='agent_run' AND e.tombstoned_at IS NULL
)
SELECT sources.id::text AS execution_id, min(a.at)::timestamptz AS published_at
FROM audit_log a
JOIN sources ON sources.id = coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId','')
WHERE a.project_id=sqlc.arg(project_id)::text AND split_part(a.target,':',1)='publishing'
 AND a.publishing_target=lower('publishing:' || sqlc.arg(repo)::text)
 AND a.field IN ('publish_draft','publish_draft_superseded','republish_draft','republish_draft_superseded') AND coalesce(a.value->>'error','')=''
 AND lower(coalesce(a.value->>'host',''))=lower(sqlc.arg(host)::text)
 AND a.value->>'branch'=sqlc.arg(branch)::text AND a.value->>'headSha'=sqlc.arg(head_sha)::text
 AND a.publishing_number=sqlc.arg(number)::text
GROUP BY sources.id
ORDER BY max(a.seq) DESC LIMIT 1;

-- name: TaskFinishedOutside :one
-- A person answered the replan question with "finish outside Fleet" after this run's last publication. The audit record
-- alone does not say so: Fleet writes the same record when that question is withdrawn without an answer. The forge's time counts, because a
-- receipt can reach the coordinator late (as in DeliveryReplacementPublications).
SELECT EXISTS (SELECT 1 FROM question o WHERE o.task_id=sqlc.arg(task_id)::text AND o.state='answered' AND o.data ? 'reviewConvergence'
 AND o.answer=sqlc.arg(answer)::text AND o.answered_by IS NOT NULL
 AND o.answered_at>=(SELECT max(coalesce(CASE WHEN pg_input_is_valid(p.value#>>'{result,observedAt}','timestamp with time zone')
    THEN (p.value#>>'{result,observedAt}')::timestamptz END,p.at)) FROM audit_log p
  WHERE p.publishing_receipt_source_key=md5(sqlc.arg(publisher_id)::text) AND p.target LIKE 'publishing:%'
   AND p.field IN ('publish_draft','republish_draft') AND p.value->>'sourceExecutionId'=sqlc.arg(publisher_id)::text
   AND coalesce(p.value->>'outcome','completed')='completed' AND coalesce(p.value->>'error','')=''))::boolean;

-- name: TaskDeliveryReviewPublisher :one
SELECT coalesce(nullif(value->>'sourceExecutionId',''),value->>'executionId','')::text AS execution_id
FROM audit_log
WHERE project_id=sqlc.arg(project_id)::text AND split_part(target,':',1)='forge' AND field='code-review'
 AND value->>'taskId'=sqlc.arg(task_id)::text AND lower(value->>'repo')=lower(sqlc.arg(repo)::text)
 AND value->>'host'=sqlc.arg(host)::text AND value->>'branch'=sqlc.arg(branch)::text
 AND value->>'headSha'=sqlc.arg(head_sha)::text
ORDER BY seq DESC LIMIT 1;

-- name: TaskRegistrationHasManagedReview :one
-- Preserve the exact publishing execution, even when its conversation attests
-- independent review in a later execution.
SELECT coalesce(
 coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId','')=sqlc.arg(publisher_id)::text
 OR (a.value->'independent'='true'::jsonb AND a.value->>'sessionId'=e.session_id
     AND e.session_id=sqlc.arg(publisher_session_id)::text
     AND e.task_id=sqlc.arg(task_id)::text AND e.project_id=sqlc.arg(project_id)::text
     AND e.kind='agent_run' AND e.tombstoned_at IS NULL),
 false)::boolean AS matched
FROM audit_log a
LEFT JOIN execution e ON e.id=coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId','')
WHERE a.project_id=sqlc.arg(project_id)::text AND split_part(a.target,':',1)='forge' AND a.field='code-review'
 AND a.value->>'taskId'=sqlc.arg(task_id)::text AND lower(a.value->>'repo')=lower(sqlc.arg(repo)::text)
 AND a.value->>'host'=sqlc.arg(host)::text AND a.value->>'branch'=sqlc.arg(branch)::text
 AND a.value->>'headSha'=sqlc.arg(head_sha)::text
ORDER BY a.seq DESC LIMIT 1;

-- name: TaskDeliveryHasIndependentReview :one
-- Confirm an independent managed review of the exact delivered head recorded
-- by an agent run in the same task and conversation.
SELECT coalesce(
 a.value->'independent'='true'::jsonb AND a.value->>'sessionId'=e.session_id
  AND e.session_id=sqlc.arg(session_id)::text
  AND e.task_id=sqlc.arg(task_id)::text AND e.project_id=sqlc.arg(project_id)::text
  AND e.kind='agent_run' AND e.tombstoned_at IS NULL,
 false)::boolean AS matched
FROM audit_log a
LEFT JOIN execution e ON e.id=coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId','')
WHERE a.project_id=sqlc.arg(project_id)::text AND split_part(a.target,':',1)='forge' AND a.field='code-review'
 AND a.value->>'taskId'=sqlc.arg(task_id)::text AND lower(a.value->>'repo')=lower(sqlc.arg(repo)::text)
 AND a.value->>'host'=sqlc.arg(host)::text AND a.value->>'branch'=sqlc.arg(branch)::text
 AND a.value->>'headSha'=sqlc.arg(head_sha)::text
ORDER BY a.seq DESC LIMIT 1;

-- name: TaskPausedIndependentReview :one
-- Select one latest exact managed receipt before validating its independence and artifact.
WITH receipt AS (
 SELECT a.seq, a.at, a.value FROM audit_log a
 WHERE a.target='forge:'||sqlc.arg(repo)::text||':'||sqlc.arg(head_sha)::text
 AND a.project_id=sqlc.arg(project_id)::text AND a.field='code-review'
 AND a.value->>'taskId'=sqlc.arg(task_id)::text
 AND a.value->>'repo'=sqlc.arg(repo)::text AND a.value->>'host'=sqlc.arg(host)::text
 AND a.value->>'branch'=sqlc.arg(branch)::text AND a.value->>'headSha'=sqlc.arg(head_sha)::text
 ORDER BY a.seq DESC LIMIT 1
)
SELECT r.seq,r.at,e.id AS source_execution_id,coalesce(e.session_id,'')::text AS session_id,
 a.id AS artifact_id,a.content_hash,a.execution_id AS reviewer_execution_id
FROM receipt r JOIN artifact a ON a.id=r.value->>'artifactId'
JOIN execution e ON e.id=coalesce(nullif(r.value->>'sourceExecutionId',''),r.value->>'executionId','')
WHERE r.value->>'provider'='github' AND r.value->'independent'='true'::jsonb
 AND e.kind='agent_run' AND e.tombstoned_at IS NULL AND e.task_id=sqlc.arg(task_id)::text
 AND e.project_id=sqlc.arg(project_id)::text AND e.session_id=sqlc.arg(session_id)::text
 AND e.session_id=r.value->>'sessionId'
 AND a.execution_id=r.value->>'reviewExecutionId' AND a.project_id=sqlc.arg(project_id)::text
 AND (a.task_id IS NULL OR a.task_id=sqlc.arg(task_id)::text)
 AND a.content_hash=r.value->>'artifactSha256' AND a.state='stored' AND a.role<>'example'
 AND a.tombstoned_at IS NULL AND a.deleted_at IS NULL;

-- name: TaskPausedDetachedReviewActive :one
-- Detached reviews inherit the pause fence through their typed review task.
SELECT EXISTS (
 SELECT 1 FROM execution e
 WHERE e.review_task_id=sqlc.arg(task_id)::text AND e.task_id IS NULL
 AND e.project_id=sqlc.arg(project_id)::text AND e.kind='agent_run'
 AND e.state IN ('preparing','running','waiting') AND e.tombstoned_at IS NULL
 AND NOT (e.data ? 'receiptHistoryOnly')
)::boolean;

-- name: TaskPausedPendingRequiredReservation :one
-- Include initiation before an artifact row is durable and uncertain initiation after receipt confirmation.
WITH linked AS MATERIALIZED (
 SELECT e.id,e.project_id FROM execution e
 WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id=sqlc.arg(project_id)::text
 UNION ALL
 SELECT e.id,e.project_id FROM session s JOIN execution e ON e.session_id=s.id AND e.project_id=s.project_id
 WHERE s.task_id=sqlc.arg(task_id)::text AND s.project_id=sqlc.arg(project_id)::text AND s.tombstoned_at IS NULL
 AND e.task_id IS NULL AND (e.review_task_id IS NULL OR e.review_task_id=sqlc.arg(task_id)::text)
 AND (nullif(s.payload->>'deliveryId','') IS NULL OR s.payload->>'deliveryId'=sqlc.arg(task_id)::text)
)
SELECT EXISTS (
 SELECT 1 FROM linked e JOIN required_reservation_intent i ON i.execution_id=e.id
 WHERE i.project_id=e.project_id AND i.identity->>'required'='true'
 AND (i.state<>'confirmed' OR i.initiating)
)::boolean;

-- name: TaskPausedOtherOriginalWork :one
-- An explicitly selected producer cannot discharge another run's owed originals.
WITH work AS MATERIALIZED (
 SELECT e.id,e.data FROM execution e
 WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id=sqlc.arg(project_id)::text
 AND e.kind IN ('agent_run','pipeline_run') AND e.tombstoned_at IS NULL AND task_primary_attempt(e)
), other_originals AS MATERIALIZED (
 SELECT a.name,a.required FROM work e JOIN artifact a ON a.execution_id=e.id
 WHERE e.id<>sqlc.arg(producer_id)::text AND a.project_id=sqlc.arg(project_id)::text
 AND (a.task_id IS NULL OR a.task_id=sqlc.arg(task_id)::text)
 AND a.role='original' AND a.name NOT LIKE 'mcp-lifecycle-%'
 UNION ALL
 SELECT a.name,a.required FROM artifact a
 WHERE a.task_id=sqlc.arg(task_id)::text AND a.project_id=sqlc.arg(project_id)::text
 AND a.execution_id IS NULL AND a.role='original' AND a.name NOT LIKE 'mcp-lifecycle-%'
)
SELECT (
 EXISTS (SELECT 1 FROM other_originals WHERE required)
 OR EXISTS (SELECT 1 FROM work e WHERE e.id<>sqlc.arg(producer_id)::text AND (
  coalesce(e.data->'requiredArtifacts','[]'::jsonb)<>'[]'::jsonb
  OR coalesce(e.data->'refusedArtifacts','[]'::jsonb)<>'[]'::jsonb
 ))
)::boolean AS owed,
 ARRAY(SELECT DISTINCT name FROM other_originals WHERE sqlc.arg(check_names)::boolean)::text[] AS names;

-- name: TaskDeliveryVerificationAdmit :exec
INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline,attempt)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT (verification_key,attempt) DO UPDATE SET execution_id=excluded.execution_id, deadline=excluded.deadline
WHERE EXISTS (SELECT 1 FROM execution x WHERE x.id=task_delivery_verification.execution_id
 AND x.state='cancelled' AND x.started_at IS NULL AND x.data->>'automaticStop'='superseded');

-- name: TaskDeliveryVerificationAttempts :many
SELECT v.* FROM task_delivery_verification v WHERE v.verification_key=$1
 AND NOT EXISTS (SELECT 1 FROM execution x WHERE x.id=v.execution_id
  AND x.state='cancelled' AND x.started_at IS NULL AND x.data->>'automaticStop'='superseded')
ORDER BY v.attempt;

-- name: TaskDeliveryVerificationSuperseded :one
SELECT coalesce((SELECT x.id FROM task_delivery_verification v JOIN execution x ON x.id=v.execution_id
 WHERE v.verification_key=$1 AND v.attempt=$2
  AND x.state='cancelled' AND x.started_at IS NULL AND x.data->>'automaticStop'='superseded'), '')::text;

-- name: TaskFixtureRecheckDecision :one
SELECT * FROM question WHERE id=sqlc.arg(id) AND task_id=sqlc.arg(task_id)
 AND project_id=sqlc.arg(project_id) AND kind='operator_decision' AND state='answered'
 AND tombstoned_at IS NULL AND answer='Allow one fixture recheck' AND data->>'escalation'='product';

-- name: TaskFixtureRecheckConflictingWork :one
SELECT EXISTS (
 SELECT 1 FROM execution gap JOIN execution later ON later.task_id=gap.task_id AND later.seq>gap.seq
 WHERE gap.id=$1 AND later.tombstoned_at IS NULL AND later.kind IN ('agent_run','pipeline_run')
 AND (later.kind='agent_run' AND later.session_id=gap.session_id AND later.project_id=gap.project_id
  AND later.state='succeeded' AND later.observation='confirmed' AND later.data->>'report' IS NULL
  AND later.ended_at IS NOT NULL) IS NOT TRUE
)::boolean;

-- name: TaskFixtureRecheckSource :one
SELECT t.code FROM execution e JOIN task t ON t.id=e.task_id AND t.project_id=e.project_id
WHERE e.id=sqlc.arg(execution_id) AND t.id=sqlc.arg(task_id) AND t.project_id=sqlc.arg(project_id)
 AND e.state='succeeded' AND e.observation='confirmed' AND e.kind='agent_run'
 AND e.tombstoned_at IS NULL AND t.tombstoned_at IS NULL AND e.data->'report'->>'outcome'='succeeded'
 AND e.ended_at>=sqlc.arg(artifact_created_at)
 AND e.ended_at<sqlc.arg(decision_asked_at)::timestamptz
 AND CASE WHEN jsonb_typeof(e.data->'report'->'at')='number'
   THEN (e.data->'report'->>'at')::numeric<extract(epoch FROM sqlc.arg(decision_asked_at)::timestamptz)*1000
   ELSE false END
 AND ARRAY[sqlc.arg(binding_code)::text,sqlc.arg(report_code)::text] <@
  regexp_split_to_array(e.data->'report'->>'summary', '[^A-Za-z0-9-]+');

-- name: TaskRegisteredCheckReport :many
-- Match a registered turn or a claimed registered key, including the original
-- after a recheck becomes current.
SELECT v.execution_id,v.verification_key,t.id AS task_id,
 p.verification_key=v.verification_key AND p.proof->>'delivered'='true' AS current
FROM task_delivery_verification v JOIN task t ON t.id=v.task_id
JOIN task_delivery_result p ON p.task_id=t.id AND p.project_id IS NOT DISTINCT FROM v.project_id
WHERE (v.execution_id=sqlc.arg(execution_id) OR v.verification_key=sqlc.arg(claimed_key))
 AND v.execution_id IN (
  t.completion_requirements->'liveCheckRegistration'->'receipt'->>'executionId',
  t.completion_requirements->'liveCheckRegistration'->'recheck'->'receipt'->>'executionId'
 );

-- name: TaskDeliveryVerificationOwnsExecution :one
SELECT EXISTS (
 SELECT 1 FROM task_delivery_verification v
 JOIN task_delivery_result p ON p.task_id=v.task_id AND p.verification_key=v.verification_key
 WHERE v.execution_id=$1 AND p.proof->>'delivered'='true'
)::boolean;

-- name: TaskDeliveryOwnedChecks :many
SELECT v.execution_id, v.deadline, v.verification_key FROM task_delivery_verification v
JOIN execution e ON e.id=v.execution_id WHERE v.task_id=$1 AND e.state IN ('preparing','running','waiting');

-- name: TaskDeliveryVerifiedAt :one
SELECT e.ended_at AS verified_at FROM execution e JOIN task t ON t.id=e.task_id
 WHERE e.task_id=sqlc.arg(task_id) AND e.kind='agent_run' AND e.tombstoned_at IS NULL
 AND e.project_id IS NOT DISTINCT FROM t.project_id
 AND e.state='succeeded' AND e.observation='confirmed'
 AND e.data->'report'->>'outcome'='succeeded'
 AND e.data->'report'->>'liveCheck'=sqlc.arg(verification_key)::text
 AND e.ended_at>=sqlc.arg(delivered_at)::timestamptz
 AND (sqlc.narg(admitted_execution)::text IS NULL OR (
  e.id=sqlc.narg(admitted_execution)::text AND e.started_at>=sqlc.arg(delivered_at)::timestamptz
  AND EXISTS (SELECT 1 FROM task_delivery_verification v
   WHERE v.execution_id=e.id AND v.task_id=e.task_id AND v.project_id IS NOT DISTINCT FROM e.project_id
    AND v.verification_key=sqlc.arg(verification_key)::text AND e.ended_at<=v.deadline)
 ))
 ORDER BY e.ended_at LIMIT 1;

-- name: TaskInstalledCheckContinuesPublisher :one
-- The latest primary result is an admitted check, with only reportless turns
-- or earlier admissions for that key in the publisher's conversation.
WITH checked AS (
 SELECT publisher.seq AS publisher_seq,publisher.task_id,publisher.project_id,publisher.session_id,
  publisher.ended_at AS publisher_ended_at,verifier.seq AS verifier_seq,verifier.started_at AS verifier_started_at,
  v.verification_key,v.attempt
 FROM execution publisher
 JOIN execution verifier ON verifier.id=sqlc.arg(verifier_id) AND verifier.seq>publisher.seq
  AND verifier.task_id=publisher.task_id AND verifier.project_id=publisher.project_id
  AND verifier.session_id=publisher.session_id
 JOIN session s ON s.id=publisher.session_id AND s.task_id=publisher.task_id AND s.project_id=publisher.project_id
 JOIN task_delivery_verification v ON v.execution_id=verifier.id AND v.task_id=verifier.task_id AND v.project_id=verifier.project_id
 WHERE publisher.id=sqlc.arg(publisher_id) AND s.tombstoned_at IS NULL
  AND v.verification_key=sqlc.arg(verification_key)::text AND verifier.data->'report'->>'liveCheck'=v.verification_key
  AND verifier.started_at>=sqlc.arg(delivered_at)::timestamptz AND verifier.started_at>=publisher.ended_at
  AND verifier.ended_at BETWEEN verifier.started_at AND v.deadline
  AND NOT EXISTS (
   SELECT 1 FROM execution x JOIN audit_log a ON a.project_id=x.project_id
    AND coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId','')=x.id
   WHERE x.task_id=publisher.task_id AND x.seq>publisher.seq AND x.seq<=verifier.seq
    AND split_part(a.target,':',1)='publishing' AND a.field IN ('publish_draft','republish_draft')
    AND coalesce(a.value->>'error','')='' AND a.at>=sqlc.arg(published_at)::timestamptz
    AND (lower(a.target),lower(a.value->>'host'),a.value->>'number',a.value->>'branch',a.value->>'headSha')
        IS DISTINCT FROM (lower('publishing:'||sqlc.arg(repo)::text),lower(sqlc.arg(host)::text),
         sqlc.arg(number)::text,sqlc.arg(branch)::text,sqlc.arg(head_sha)::text)
  )
), intervening AS (
 SELECT x.id, (
  x.kind='agent_run' AND x.session_id=c.session_id AND x.project_id=c.project_id
  AND x.started_at>=c.publisher_ended_at AND x.ended_at BETWEEN x.started_at AND c.verifier_started_at
  AND (
   x.state='succeeded' AND x.observation='confirmed' AND x.data->>'report' IS NULL
   OR x.state IN ('succeeded','failed','cancelled') AND x.started_at>=sqlc.arg(delivered_at)::timestamptz
    AND coalesce(x.data->'report'->>'liveCheck',c.verification_key)=c.verification_key
    AND EXISTS (
     SELECT 1 FROM task_delivery_verification prior
     WHERE prior.execution_id=x.id AND prior.task_id=c.task_id AND prior.project_id=c.project_id
      AND prior.verification_key=c.verification_key AND prior.attempt<c.attempt
    )
  )) AS related
 FROM checked c JOIN execution x ON x.task_id=c.task_id AND x.seq>c.publisher_seq AND x.seq<c.verifier_seq
 WHERE x.tombstoned_at IS NULL AND x.kind IN ('agent_run','pipeline_run') AND task_primary_attempt(x)
  AND (x.ended_at IS NULL OR x.ended_at>=sqlc.arg(published_at)::timestamptz)
)
SELECT (EXISTS (SELECT 1 FROM checked) AND NOT EXISTS (SELECT 1 FROM intervening WHERE related IS NOT TRUE))::boolean AS continued,
 ARRAY(SELECT id FROM intervening)::text[] AS intervening_ids;

-- name: TaskSessionContinuesPublisher :one
-- The latest primary result is a later turn of the publisher's conversation, with
-- only confirmed successful turns of that conversation between them and no
-- publication of another head since the exact publication.
WITH ends AS (
 SELECT publisher.seq AS publisher_seq,publisher.task_id,publisher.project_id,publisher.session_id,
  publisher.ended_at AS publisher_ended_at,latest.seq AS latest_seq,latest.started_at AS latest_started_at
 FROM execution publisher
 JOIN execution latest ON latest.id=sqlc.arg(latest_id) AND latest.seq>publisher.seq
  AND latest.task_id=publisher.task_id AND latest.project_id=publisher.project_id
  AND latest.session_id=publisher.session_id AND latest.kind='agent_run'
 JOIN session s ON s.id=publisher.session_id AND s.task_id=publisher.task_id AND s.project_id=publisher.project_id
 WHERE publisher.id=sqlc.arg(publisher_id) AND s.tombstoned_at IS NULL
  AND latest.started_at>=publisher.ended_at
  AND NOT EXISTS (
   SELECT 1 FROM execution x JOIN audit_log a ON a.project_id=x.project_id
    AND coalesce(nullif(a.value->>'sourceExecutionId',''),a.value->>'executionId','')=x.id
   WHERE x.task_id=publisher.task_id AND x.seq>publisher.seq AND x.seq<=latest.seq
    AND split_part(a.target,':',1)='publishing' AND a.field IN ('publish_draft','republish_draft')
    AND coalesce(a.value->>'error','')='' AND a.at>=sqlc.arg(published_at)::timestamptz
    AND (lower(a.target),lower(a.value->>'host'),a.value->>'number',a.value->>'branch',a.value->>'headSha')
        IS DISTINCT FROM (lower('publishing:'||sqlc.arg(repo)::text),lower(sqlc.arg(host)::text),
         sqlc.arg(number)::text,sqlc.arg(branch)::text,sqlc.arg(head_sha)::text)
  )
), intervening AS (
 SELECT x.id, (
  x.kind='agent_run' AND x.session_id=c.session_id AND x.project_id=c.project_id
  AND x.started_at>=c.publisher_ended_at AND x.ended_at BETWEEN x.started_at AND c.latest_started_at
  AND x.state='succeeded' AND x.observation='confirmed'
 ) AS related
 FROM ends c JOIN execution x ON x.task_id=c.task_id AND x.seq>c.publisher_seq AND x.seq<c.latest_seq
 WHERE x.tombstoned_at IS NULL AND x.kind IN ('agent_run','pipeline_run') AND task_primary_attempt(x)
)
SELECT (EXISTS (SELECT 1 FROM ends) AND NOT EXISTS (SELECT 1 FROM intervening WHERE related IS NOT TRUE))::boolean AS continued,
 ARRAY(SELECT id FROM intervening)::text[] AS intervening_ids;

-- name: TaskExecutionHasDeletedRequiredOriginal :one
-- A deleted required original still identifies a result the execution owed.
SELECT EXISTS (
 SELECT 1 FROM artifact a WHERE a.execution_id=sqlc.arg(execution_id) AND a.project_id=sqlc.arg(project_id)
  AND (a.task_id IS NULL OR a.task_id=sqlc.arg(task_id)) AND a.role='original' AND a.required
  AND a.name NOT LIKE 'mcp-lifecycle-%'
  AND (a.state='deleted' OR a.deleted_at IS NOT NULL)
)::boolean;

-- name: TaskVisualRecoveryInstalledEvidence :one
-- stage_since records Fleet's installed observation. deliveredAt is release publication time.
SELECT EXISTS (
 SELECT 1 FROM task_delivery_result p
 JOIN execution e ON e.task_id=p.task_id AND e.project_id=p.project_id
 JOIN artifact a ON a.execution_id=e.id AND a.task_id=p.task_id AND a.project_id=p.project_id
 WHERE p.task_id=sqlc.arg(task_id) AND e.id=sqlc.arg(execution_id)
  AND p.proof->>'stage'='installed' AND p.proof->>'delivered'='true'
  AND p.proof->>'url'=sqlc.arg(url)::text AND p.proof->>'headSha'=sqlc.arg(head_sha)::text
  AND p.proof->>'mergeSha'=sqlc.arg(merge_sha)::text AND p.proof->>'release'=sqlc.arg(release_tag)::text
  AND p.proof->>'releaseTarget'=sqlc.arg(release_target)::text
  AND a.name='installed-verification-'||sqlc.arg(head_sha)::text||'.md'
  AND split_part(a.media_type,';',1)='text/markdown' AND a.size>0
  AND a.state='stored' AND a.role='original' AND a.required
  AND a.tombstoned_at IS NULL AND a.deleted_at IS NULL AND a.code IS NOT NULL
  AND a.created_at BETWEEN greatest(p.stage_since,e.started_at) AND e.ended_at
  AND ARRAY(SELECT (token)[1] FROM regexp_matches(e.data->'report'->>'summary',
   '[[:alnum:]-]+(?:\.[[:alnum:]-]+)*','g') AS token)
   @> ARRAY[a.code,sqlc.arg(release_tag)::text,sqlc.arg(release_target)::text]
)::boolean;

-- name: TaskVisualInstalledEvidence :many
-- The current native verification names the retained turn that supplied the live originals.
WITH attempt AS (
 SELECT v.execution_id
 FROM task_delivery_verification v
 JOIN task_delivery_result p ON p.task_id=v.task_id AND p.verification_key=v.verification_key
 WHERE v.task_id=sqlc.arg(task_id) AND v.verification_key=sqlc.arg(verification_key)::text
  AND v.project_id IS NOT DISTINCT FROM p.project_id
 ORDER BY v.attempt DESC LIMIT 1
), verified AS (
 SELECT v.id,v.task_id,v.project_id,v.session_id,v.started_at,v.ended_at,v.data->'report'->>'summary' AS summary
 FROM attempt JOIN execution v ON v.id=attempt.execution_id
 JOIN execution publisher ON publisher.id=sqlc.arg(publisher)
 WHERE v.task_id=publisher.task_id AND v.project_id IS NOT DISTINCT FROM publisher.project_id
  AND v.session_id=sqlc.arg(session_id) AND v.id=ANY(sqlc.arg(admissions)::text[])
  AND v.kind='agent_run' AND v.delegation IS NULL AND v.tombstoned_at IS NULL
  AND v.state='succeeded' AND v.observation='confirmed' AND v.ended_at IS NOT NULL
  AND v.started_at>=sqlc.arg(delivered_at)::timestamptz AND v.started_at>=publisher.ended_at
  AND v.data->'report'->>'outcome'='succeeded' AND v.data->'report'->>'liveCheck'=sqlc.arg(verification_key)::text
), sources AS (
 SELECT DISTINCT source.id,v.task_id,v.project_id,v.ended_at
 FROM verified v JOIN execution source ON source.session_id=v.session_id
 JOIN artifact anchor ON anchor.execution_id=source.id AND anchor.task_id=v.task_id AND anchor.project_id=v.project_id
 WHERE source.id<>sqlc.arg(publisher) AND source.id=ANY(sqlc.arg(admissions)::text[])
  AND source.task_id=v.task_id AND source.project_id=v.project_id
  AND source.kind='agent_run' AND source.delegation IS NULL AND source.tombstoned_at IS NULL
  AND source.state='succeeded' AND source.observation='confirmed' AND source.ended_at>=sqlc.arg(delivered_at)
  AND (source.id=v.id OR (source.ended_at<=v.started_at AND NOT (source.data ? 'report')))
  AND anchor.role='original' AND anchor.required AND anchor.tombstoned_at IS NULL AND anchor.name NOT LIKE 'mcp-lifecycle-%'
  AND anchor.created_at BETWEEN sqlc.arg(delivered_at) AND source.ended_at
  AND anchor.code IN (SELECT regexp_split_to_table(v.summary, '[^A-Za-z0-9-]+'))
)
SELECT sqlc.embed(a),coalesce((SELECT id FROM verified),'')::text AS verification_id
FROM sources s JOIN artifact a ON a.execution_id=s.id AND a.task_id=s.task_id AND a.project_id=s.project_id
WHERE a.role='original' AND a.required AND a.tombstoned_at IS NULL AND a.name NOT LIKE 'mcp-lifecycle-%'
 AND a.created_at<=s.ended_at
ORDER BY a.seq;

-- name: TaskRecoveryStart :exec
INSERT INTO task_recovery(task_id,project_id,deadline) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING;

-- name: TaskRecoveryGet :one
-- The deadline includes the current wait. It has the columns of task_recovery in their order (taskRecovery).
SELECT task_id,project_id,task_recovery_deadline(r)::pg_catalog.timestamptz AS deadline,generation,turns,execution_id,progress,explicit_retry,clock_at
FROM task_recovery r WHERE task_id=$1;

-- name: TaskRecoveryAdmit :exec
-- Rebinding an unhanded draft keeps the turns. The clock stands still from here until the new turn starts.
UPDATE task_recovery r SET deadline=task_recovery_deadline(r),clock_at=now(),
 turns=CASE WHEN sqlc.arg(preserve_turns)::boolean THEN turns
            ELSE sqlc.arg(turns)::integer+1 END,
 execution_id=$2,progress=coalesce(sqlc.arg(progress)::text[],'{}'::text[]),
 explicit_retry=sqlc.arg(explicit_retry) WHERE task_id=$1;

-- name: TaskRecoveryProgress :many
-- Split direct and execution-linked required originals and scope code-review
-- audit rows by target prefix so PostgreSQL uses task, execution and forge indexes.
SELECT ('artifact:'||a.id)::text AS milestone FROM artifact a
WHERE a.task_id=sqlc.arg(task_id) AND a.state='stored' AND a.role='original'
 AND a.required AND a.tombstoned_at IS NULL AND a.deleted_at IS NULL AND a.name NOT LIKE 'mcp-lifecycle-%'
UNION
SELECT ('artifact:'||a.id)::text AS milestone FROM execution e JOIN artifact a ON a.execution_id=e.id
WHERE e.task_id=sqlc.arg(task_id) AND a.task_id IS NULL AND a.state='stored' AND a.role='original'
 AND a.required AND a.tombstoned_at IS NULL AND a.deleted_at IS NULL AND a.name NOT LIKE 'mcp-lifecycle-%'
UNION
SELECT 'review:'||(value->>'headSha') FROM audit_log
WHERE split_part(target,':',1)='forge' AND field='code-review' AND value->>'taskId'=sqlc.arg(task_id) AND value->>'headSha'<>''
UNION
SELECT 'delivery:'||verification_key FROM task_delivery_result WHERE task_id=sqlc.arg(task_id)
UNION
SELECT 'answer:'||id FROM question WHERE task_id=sqlc.arg(task_id) AND state='answered'
 AND kind IN ('agent_question','operator_decision') AND asked_by<>'fleet'
UNION
SELECT 'dependency:'||b.id FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id
WHERE d.task_id=sqlc.arg(task_id) AND d.kind='blocks' AND b.state='completed';

-- name: TaskAutomaticStartLock :execrows
-- The task lock precedes the execution lock used by handout and stop.
SELECT t.id FROM task t JOIN (
 SELECT r.task_id FROM task_recovery r WHERE r.execution_id=sqlc.arg(execution_id)::text
 UNION ALL
 SELECT v.task_id FROM task_delivery_verification v WHERE v.execution_id=sqlc.arg(execution_id)::text
) a ON t.id=a.task_id
FOR SHARE OF t;

-- name: TaskAutomaticStartAllowed :one
-- Absence means an ordinary (non-automatic) turn. Preview can read this
-- predicate in its snapshot, while dispatch first locks the task row.
-- A recovery turn starts on the delivery recorded at its admission (its progress holds that verification key); without
-- it, a turn admitted beside any recorded change could never start. reconcileAutomaticTurns withdraws a waiting turn by
-- the same rule. An automatic draft turn is bound to its open draft instead: the marker matches draftRecoveryProofMarker.
SELECT coalesce(((a.explicit_retry OR a.deadline>clock_timestamp()) AND t.state IN ('queued','in_progress','waiting')
 AND CASE WHEN a.verification_key IS NOT NULL
          THEN dr.verification_key=a.verification_key AND dr.proof->>'delivered'='true'
          WHEN a.explicit_retry AND EXISTS (SELECT 1 FROM unnest(a.progress) AS milestone WHERE milestone LIKE 'delivery:%')
          THEN ('delivery:'||dr.verification_key)=ANY(a.progress)
          ELSE dr.task_id IS NULL OR NOT a.explicit_retry AND coalesce(dr.proof->>'delivered','false')='false'
            AND ('delivery:'||dr.verification_key)=ANY(a.progress)
            AND NOT EXISTS (SELECT 1 FROM unnest(a.progress) AS milestone WHERE milestone LIKE 'draft-recovery:%') OR (
            NOT a.explicit_retry AND dr.project_id=t.project_id AND dr.verification_key<>''
            AND dr.proof->>'stage'='pr_open'
            AND coalesce(dr.proof->>'delivered','false')='false'
            AND coalesce(dr.proof->>'rollbackConfirmed','false')='false'
            AND coalesce(dr.proof->>'closedAt','')='' AND coalesce(dr.proof->>'mergedAt','')=''
            AND coalesce(dr.proof->>'mergeSha','')=''
            AND ('draft-recovery:'|| lower(dr.proof->>'url') || E'\n' || (dr.proof->>'branch') || E'\n' || (dr.proof->>'headSha'))=ANY(a.progress)
          ) END
 AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open'
   AND qq.tombstoned_at IS NULL AND qq.kind IN ('agent_question','operator_decision','secret')
   AND (qq.class <> 'information' OR qq.addressed_to LIKE 'bot:%'))
 AND NOT EXISTS (SELECT 1 FROM task_dependency d LEFT JOIN task b ON b.id=d.depends_on_task_id
   WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id))
),false)::boolean AS allowed,a.deadline,a.explicit_retry,
 CASE WHEN a.verification_key IS NULL AND NOT a.explicit_retry
            AND EXISTS (SELECT 1 FROM unnest(a.progress) AS milestone WHERE milestone LIKE 'draft-recovery:%')
      OR sqlc.arg(execution_id)::text IN (
       t.completion_requirements->'liveCheckRegistration'->'receipt'->>'executionId',
       t.completion_requirements->'liveCheckRegistration'->'recheck'->'receipt'->>'executionId')
      THEN t.id ELSE '' END::text AS task_id,
 coalesce(CASE WHEN a.verification_key IS NULL AND NOT a.explicit_retry THEN
   (SELECT milestone FROM unnest(a.progress) AS milestone WHERE milestone LIKE 'draft-recovery:%' LIMIT 1)
 END,'')::text AS draft_recovery_marker
FROM (
 SELECT r.task_id,task_recovery_deadline(r) AS deadline,r.explicit_retry,r.progress,NULL::text AS verification_key FROM task_recovery r WHERE r.execution_id=sqlc.arg(execution_id)::text
 UNION ALL
 SELECT v.task_id,v.deadline,false,NULL::text[],v.verification_key FROM task_delivery_verification v WHERE v.execution_id=sqlc.arg(execution_id)::text
) a JOIN task t ON t.id=a.task_id
LEFT JOIN task_delivery_result dr ON dr.task_id=t.id;

-- name: TaskLifecycleLock :exec
SELECT 1 FROM task WHERE id=$1 FOR UPDATE;

-- name: TaskRecoveryDecision :one
SELECT id FROM question WHERE task_id=sqlc.arg(task_id) AND kind='operator_decision'
 AND state='open' AND data->>'taskRecovery'=sqlc.arg(cause)::text LIMIT 1;

-- name: TaskFailureDecisions :one
SELECT coalesce(array_agg(id),'{}')::text[] FROM question
WHERE task_id=$1 AND state='open' AND kind='operator_decision' AND asked_by='fleet'
 AND data->>'idle'='true' AND NOT (data ? 'taskRecovery');

-- name: TaskAskerQuestion :one
SELECT * FROM question WHERE id=$1 AND kind IN ('agent_question','operator_decision')
 AND asked_by='execution:'||execution_id AND session_id IS NOT NULL;

-- name: TaskWakeQuestionTask :one
SELECT q.task_id FROM question q WHERE q.id=$1
 AND NOT EXISTS (SELECT 1 FROM task t WHERE t.id=q.task_id
  AND (t.state IN ('completed','cancelled') OR (t.state IN ('paused','failed') AND task_recovery_offer_retired(q.id))));

-- name: TaskWakeForAction :one
SELECT * FROM task_wake WHERE task_id=$1 AND disposition IS NULL
ORDER BY (kind='reply') DESC,next_attempt_at,id LIMIT 1;

-- name: TaskDependencyPending :one
SELECT d.depends_on_task_id FROM task_dependency d LEFT JOIN task b ON b.id=d.depends_on_task_id
WHERE d.task_id=$1 AND d.kind='blocks' AND NOT task_result_ready(b.id) ORDER BY d.depends_on_task_id LIMIT 1;

-- name: TaskDependencyWaive :execrows
DELETE FROM task_dependency WHERE task_id=sqlc.arg(task_id) AND depends_on_task_id=sqlc.arg(blocker) AND kind='blocks';

-- name: TaskFirstPendingMessage :one
SELECT m.id FROM queued_message m JOIN session s ON s.id=m.session_id
WHERE coalesce(nullif(m.task_id,''),s.task_id)=$1 AND m.state IN ('queued','steering') ORDER BY m.seq LIMIT 1;

-- name: TaskWakeHealth :one
SELECT (count(*) FILTER (WHERE disposition IS NULL))::bigint AS pending,
 (count(*) FILTER (WHERE disposition IS NULL AND attempts>0))::bigint AS failing,
 min(next_attempt_at) FILTER (WHERE disposition IS NULL AND next_attempt_at<=now())::timestamptz AS oldest_due_at
FROM task_wake;

-- name: TaskRecoveryReauthorize :exec
UPDATE task_recovery SET generation=generation+1,turns=0,execution_id=NULL,progress='{}',deadline=$2,clock_at=sqlc.arg(clock_at),explicit_retry=false WHERE task_id=$1;

-- name: TaskRecoveryExtend :exec
-- The recovery turn and the delivery checks of a task get a new window; a check only while no host has it. The wait so far
-- is stored and the clock starts anew (task_recovery_deadline), so the time of a takeover does not count twice.
WITH checks AS (
 UPDATE task_delivery_verification v SET deadline=greatest(v.deadline,sqlc.arg(deadline)::timestamptz)
 FROM execution e WHERE v.task_id=sqlc.arg(task_id)::text AND e.id=v.execution_id AND e.state='preparing' AND e.host_id IS NULL
)
UPDATE task_recovery r SET deadline=greatest(task_recovery_deadline(r),sqlc.arg(deadline)::timestamptz),clock_at=greatest(clock_at,now()) WHERE task_id=sqlc.arg(task_id)::text;

-- name: TaskGeneratedRecoveryDecisions :many
SELECT id,coalesce(data->>'taskRecovery','')::text AS cause FROM question
WHERE task_id=$1 AND state='open' AND kind='operator_decision' AND asked_by='fleet' AND data ? 'taskRecovery'
ORDER BY seq;

-- name: LifecycleDecisionSweepEnd :one
SELECT coalesce(max(seq),0)::bigint FROM question;

-- name: StaleLifecycleDecisions :many
-- A generated stall card can have only a problemId and stall key, without question.task_id.
-- The original Fleet-generated stall card used only-you. Explicit escalations have an asking actor.
SELECT DISTINCT ON (decision.seq) decision.id,decision.seq,decision.project_id,decision.reason,decision.close_problem_id FROM (
SELECT q.id, q.project_id, q.seq, (CASE WHEN p.state='closed' THEN 'Recovery Problem closed: P-' || p.seq
  WHEN p.state='open' AND p.stall_since IS NULL AND coalesce(t.state::text,'') NOT IN ('completed','failed','cancelled') THEN 'The work stall is no longer current'
  ELSE 'Task reached a terminal state: ' || t.state::text END)::text AS reason,
 (CASE WHEN t.id=q.task_id AND t.state='cancelled'
   AND q.session_id IS NULL AND q.execution_id IS NULL
   AND q.data->>'escalation' IN ('authority','closed-change')
   AND p.state='open' AND p.source='task-recovery'
   AND p.cause='problem:task-recovery:' || t.id || ':delivery-nonconvergence'
   AND p.question_id=q.id
  THEN p.id ELSE '' END)::text AS close_problem_id, 0 AS priority
FROM question q
LEFT JOIN problem p ON p.id=q.data->>'problemId' AND p.project_id IS NOT DISTINCT FROM q.project_id
LEFT JOIN task t ON t.id=coalesce(nullif(q.data->'stallKey'->>'TaskID',''),p.data->>'taskId',q.task_id)
WHERE q.state='open' AND q.tombstoned_at IS NULL AND q.kind='operator_decision' AND q.asked_by='fleet'
 AND NOT (q.data ? 'taskFailureTriage')
 AND (
  (q.data->>'stallEscalation'='true' AND q.data->>'escalation' IN ('work-stall','only-you')
    AND (p.state='closed' OR t.state IN ('completed','failed','cancelled')
      OR p.state='open' AND p.stall_since IS NULL AND p.question_id=q.id))
  OR (t.id=q.task_id AND t.state IN ('completed','failed','cancelled')
    AND coalesce(q.data->>'escalation','') NOT IN ('product','authority','only-you')
    AND task_recovery_question_cause(q.kind::text,q.asked_by,q.data) IS NOT NULL)
  OR (t.id=q.task_id AND p.state='closed' AND q.data ? 'closedChange')
  -- Fleet's own informational "only you" card (the 30-minute one, a critical alert) has no purpose without its Problem.
  -- A question of an agent or a person has its own asker, and holds work even where an older version kept Fleet as asker.
  OR (p.state='closed' AND NOT q.holds_work AND q.data->>'escalation'='only-you')
  OR (t.id=q.task_id AND t.state='cancelled'
    AND q.session_id IS NULL AND q.execution_id IS NULL
    AND q.data->>'escalation' IN ('authority','closed-change')
    AND p.source='task-recovery'
    AND p.cause='problem:task-recovery:' || t.id || ':delivery-nonconvergence')
 )
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND (sqlc.narg(problem_ids)::text[] IS NULL OR p.id=ANY(sqlc.narg(problem_ids)::text[]))
UNION ALL
-- The validated question target stays fixed when the asking conversation attaches to another task.
SELECT q.id,q.project_id,q.seq,'Requested launch withdrawn because the task was cancelled'::text AS reason,''::text AS close_problem_id, 0 AS priority
FROM question q JOIN task t ON t.id=q.task_id
WHERE q.state='open' AND q.tombstoned_at IS NULL AND t.state='cancelled'
 AND q.kind IN ('agent_question','operator_decision') AND q.data @> '{"taskLaunch":true}'::jsonb
 AND q.project_id IS NOT DISTINCT FROM t.project_id
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND sqlc.narg(problem_ids)::text[] IS NULL
UNION ALL
-- Draft selection and rework belong to the card's bound task, regardless of any task named in the prose.
SELECT q.id,q.project_id,q.seq,'Design handoff withdrawn because its design task was cancelled'::text AS reason,''::text AS close_problem_id, 0 AS priority
FROM question q JOIN task t ON t.id=q.task_id AND t.project_id=q.project_id
WHERE q.state='open' AND q.tombstoned_at IS NULL AND t.state='cancelled' AND t.tombstoned_at IS NULL
 AND q.project_id='fleet' AND q.kind='operator_decision' AND q.class='owner_decision'
 AND jsonb_typeof(q.data->'productChoice'->'unsealedArtifacts')='object'
 AND q.data->'productChoice'->'unsealedArtifacts' <> '{}'::jsonb
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND sqlc.narg(problem_ids)::text[] IS NULL
UNION ALL
-- Retired acceptance offers are withdrawn without scheduling work, including on paused and terminal tasks.
SELECT q.id,q.project_id,q.seq,'The automatic recovery offer needs a successful work report.'::text AS reason,''::text AS close_problem_id, 0 AS priority
FROM question q
WHERE q.state='open' AND q.tombstoned_at IS NULL AND q.kind='acceptance' AND q.asked_by='fleet:recovery'
 AND task_recovery_offer_retired(q.id)
 AND (sqlc.narg(task_id)::text IS NULL OR q.task_id=sqlc.narg(task_id)::text)
 AND sqlc.narg(problem_ids)::text[] IS NULL
UNION ALL
SELECT q.id,q.project_id,q.seq,'Fleet reconciled the installed delivery'::text AS reason,''::text AS close_problem_id, 0 AS priority
FROM question q JOIN task t ON t.id=q.task_id AND t.project_id IS NOT DISTINCT FROM q.project_id
WHERE q.state='open' AND q.tombstoned_at IS NULL AND t.state='completed' AND q.data ? 'taskFailureTriage'
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND sqlc.narg(problem_ids)::text[] IS NULL
UNION ALL
SELECT q.id,q.project_id,q.seq,
 (CASE WHEN q.data ? 'closedChange' THEN 'The task is no longer open for this closed-change decision'
   ELSE 'Task reached a terminal state: ' || t.state::text END)::text, ''::text, 1
FROM question q JOIN task t ON t.id=q.task_id
WHERE q.state='open' AND t.state IN ('completed','cancelled')
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND sqlc.narg(problem_ids)::text[] IS NULL
UNION ALL
-- The audit rechecks the delivery premise in the write transaction against retained evidence.
SELECT q.id,q.project_id,q.seq,''::text,''::text, 2
FROM question q
WHERE q.state='open' AND q.tombstoned_at IS NULL AND q.task_id IS NOT NULL
 AND q.kind='operator_decision' AND q.asked_by='fleet'
 AND (q.data ? 'deliveryPremise' OR q.data ? 'closedChange'
      OR (q.data->>'escalation'='authority' AND q.data->'stallActions'='["cancel"]'::jsonb))
 AND sqlc.narg(task_id)::text IS NULL AND sqlc.narg(problem_ids)::text[] IS NULL
 AND sqlc.arg(audit_delivery)::boolean
) decision
WHERE decision.seq > sqlc.arg(after_seq)::bigint
 AND (sqlc.narg(through_seq)::bigint IS NULL OR decision.seq <= sqlc.narg(through_seq)::bigint)
 AND (sqlc.narg(decision_id)::text IS NULL OR decision.id=sqlc.narg(decision_id)::text)
ORDER BY decision.seq, decision.priority LIMIT sqlc.narg(lim)::int;

-- name: TaskRecoveryTaskLock :one
-- Serialize recovery controls with the task share lock acquired by new messages.
SELECT id FROM task WHERE id=$1 FOR UPDATE;

-- name: TaskTechnicalRecoveryQuestions :many
-- Fleet's structured recovery markers identify the cards independently of their prose or options.
SELECT q.id,q.text,q.execution_id,q.session_id,
 task_recovery_question_cause(q.kind::text,q.asked_by,q.data,e.problem,e.data->'report'->>'outcome',e.data->>'automaticStop')::text AS cause
FROM question q LEFT JOIN execution e ON e.id=q.execution_id AND e.task_id=q.task_id
WHERE q.task_id=$1 AND q.state='open' AND task_recovery_question_cause(q.kind::text,q.asked_by,q.data) IS NOT NULL
ORDER BY q.seq;

-- name: TaskBindingFailureQuestions :many
SELECT id FROM question WHERE task_id=sqlc.arg(task_id) AND execution_id=sqlc.arg(execution_id)
 AND state='open' AND kind='operator_decision' AND asked_by='fleet' AND data->>'idle'='true'
 AND NOT (data ? 'taskRecovery') AND options='["fail task"]'::jsonb ORDER BY seq;

-- name: TaskRecoveryProblemFind :one
SELECT seq,owner_bot_id,text FROM problem WHERE state='open' AND source='task-recovery'
 AND data->>'taskId'=sqlc.arg(task_id)::text
 ORDER BY (data->>'stallKind' IS NOT DISTINCT FROM 'recovery_exhausted') DESC,seq DESC LIMIT 1;

-- name: TaskAutomaticOverdue :many
SELECT e.id FROM (
 SELECT execution_id,deadline FROM task_recovery r WHERE execution_id IS NOT NULL AND NOT explicit_retry AND deadline<=now()
  AND task_recovery_deadline(r)<=now()
 UNION ALL
 SELECT execution_id,deadline FROM task_delivery_verification WHERE deadline<=now()
) automatic JOIN execution e ON e.id=automatic.execution_id
WHERE e.state IN ('preparing','running','waiting') AND e.data->>'stopRequested' IS DISTINCT FROM 'true'
-- A start that a takeover holds waits without a deadline and takes no place here (startHeldByTakeover).
AND NOT (e.state='preparing' AND e.host_id IS NULL AND e.data->>'automaticStart'='true'
 AND EXISTS (SELECT 1 FROM external_handoff h WHERE h.project_id=e.project_id AND h.task_id=e.task_id AND h.active))
ORDER BY automatic.deadline,e.id LIMIT $1;

-- name: TaskProblemWake :many
INSERT INTO task_wake(id,kind,source_id,project_id)
SELECT 'problem:'||p.id||':'||p.reopened||':'||CASE WHEN p.state='open' THEN 'landed' ELSE 'closed' END,
 'problem',p.id,p.project_id
FROM problem p WHERE p.id=ANY(sqlc.arg(problem_ids)::text[])
ON CONFLICT (id) DO NOTHING RETURNING id;

-- name: TaskLandedProblems :many
SELECT DISTINCT p.id,p.work FROM problem p
LEFT JOIN task_wake prev ON prev.id='problem:'||p.id||':'||(p.reopened-1)||':closed'
WHERE (p.project_id IS NULL OR p.project_id=ANY(sqlc.arg(project_ids)::text[])) AND p.state='open'
 AND p.work=ANY(sqlc.arg(fixes)::text[])
 AND (p.reopened=0 OR (sqlc.arg(landing_times)::timestamptz[])[array_position(sqlc.arg(fixes)::text[],p.work)]
   >=coalesce(prev.created_at,p.phase_at))
 AND NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.id='problem:'||p.id||':'||p.reopened||':landed');

-- name: TaskProblemDependents :many
SELECT t.id FROM problem p JOIN task t ON p.project_id IS NULL OR t.project_id=p.project_id
JOIN LATERAL (
 SELECT x.data->'report'->>'summary' AS summary FROM execution x
 WHERE x.task_id=t.id AND x.kind='agent_run' AND x.tombstoned_at IS NULL AND x.data ? 'report'
  AND (x.parent_execution_id IS NULL OR (x.delegation IS NULL AND EXISTS (
   SELECT 1 FROM execution up WHERE up.id=x.parent_execution_id AND up.kind='agent_run' AND up.task_id IS DISTINCT FROM x.task_id)))
 ORDER BY x.seq DESC LIMIT 1
) report ON report.summary ~ ('\mP-'||p.seq||'\M')
WHERE p.id=sqlc.arg(problem_id)::text AND t.id>sqlc.arg(after_id)::text
 AND t.state IN ('queued','waiting','in_progress','paused') AND t.tombstoned_at IS NULL
ORDER BY t.id LIMIT sqlc.arg(batch_size)::int;

-- name: TaskProblemDependentWake :exec
INSERT INTO task_wake(id,kind,source_id,task_id,project_id,created_at)
SELECT 'problem-task:'||w.source_id||':'||split_part(w.id,':',3)||':'||t.id,'problem-task',w.source_id,t.id,t.project_id,w.created_at
FROM task_wake w CROSS JOIN task t
WHERE w.id=sqlc.arg(wake_id)::text AND t.id=sqlc.arg(task_id)::text
ON CONFLICT (id) DO NOTHING;

-- name: TaskLivenessDue :many
SELECT t.id FROM task t
WHERE t.state IN ('queued','waiting','in_progress') AND t.tombstoned_at IS NULL AND t.held_by IS NULL
 AND NOT task_scheduled(t.state, t.not_before, now())
 AND t.updated_at<=sqlc.arg(idle_before)::timestamptz
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id=t.id AND e.tombstoned_at IS NULL
   AND (e.updated_at>sqlc.arg(idle_before)::timestamptz OR (e.state IN ('preparing','running','waiting')
    AND NOT (e.state='preparing' AND e.host_id IS NULL AND e.wait_reason IS NOT DISTINCT FROM 'permission'))))
 AND NOT EXISTS (SELECT 1 FROM session s JOIN execution e ON e.session_id=s.id
   WHERE s.task_id=t.id AND e.task_id IS NULL AND e.tombstoned_at IS NULL AND e.state IN ('preparing','running','waiting'))
 AND NOT EXISTS (SELECT 1 FROM queued_message m JOIN session s ON s.id=m.session_id
   WHERE coalesce(nullif(m.task_id,''),s.task_id)=t.id AND m.tombstoned_at IS NULL AND m.state IN ('queued','steering'))
 AND NOT EXISTS (SELECT 1 FROM task_wake w WHERE w.task_id=t.id AND w.disposition IS NULL
   AND (t.wait_reason='awaiting recovery' OR w.kind<>'problem-task' OR NOT EXISTS (SELECT 1 FROM question offer WHERE offer.task_id=t.id
    AND offer.kind='acceptance' AND offer.state='open' AND offer.addressed_to LIKE 'bot:%' AND offer.tombstoned_at IS NULL)))
 AND NOT EXISTS (SELECT 1 FROM trigger tr JOIN session s ON s.id=tr.session_id
   WHERE s.task_id=t.id AND tr.enabled AND tr.name<>'' AND tr.next_at > now())
 AND NOT EXISTS (SELECT 1 FROM task_dependency d LEFT JOIN task b ON b.id=d.depends_on_task_id
   WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id))
 AND NOT EXISTS (SELECT 1 FROM question qq WHERE qq.task_id=t.id AND qq.state='open' AND qq.tombstoned_at IS NULL
   AND (coalesce(qq.addressed_to,'') NOT LIKE 'bot:%' OR qq.kind='secret'
    OR qq.data ?| ARRAY['approval','deliveryAuthority','escalation'] OR qq.asked_at>sqlc.arg(idle_before)::timestamptz))
 -- A task waits for an own Problem, and is not idle, only while somebody has that Problem: it is on the coordinator's list,
 -- or it is a recovery Problem whose running bot has a pending wake or a live run for it, or that a person or an outside
 -- agent snoozed to a date (the last audit row of the snooze names a run for a bot). Its stall has its own deadlines;
 -- include_open_stall looks past it, to see whether it still holds.
 AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.state='open' AND p.data->>'taskId'=t.id
   AND CASE WHEN p.stall_since IS NOT NULL THEN p.source='task-recovery' AND NOT sqlc.arg(include_open_stall)::boolean
     ELSE problem_waiting_since(p) IS NOT NULL OR p.source='task-recovery' AND CASE WHEN p.phase='snoozed'
      THEN p.snoozed_until>now() AND (SELECT a.actor NOT LIKE 'execution:%' FROM audit_log a WHERE a.target='problem:P-'||p.seq
       AND a.field IN ('phase','snoozedUntil') ORDER BY a.seq DESC LIMIT 1)
      ELSE EXISTS (SELECT 1 FROM bot b WHERE b.id=p.owner_bot_id AND NOT b.paused AND b.tombstoned_at IS NULL
       AND (p.wake_reason IS NOT NULL OR EXISTS (SELECT 1 FROM session s JOIN execution e ON e.session_id=s.id
        WHERE s.bot_id=b.id AND s.subject IN ('problems','problem:'||p.id) AND e.state IN ('preparing','running','waiting')))) END END)
 AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:task-recovery:'||t.id||':stalled'
   AND p.closed_at>sqlc.arg(idle_before)::timestamptz)
ORDER BY t.updated_at,t.id;

-- name: TaskLivenessWakePending :one
SELECT EXISTS (SELECT 1 FROM task_wake w WHERE w.task_id=sqlc.arg(task_id)::text AND w.disposition IS NULL
 AND (w.kind<>'problem-task' OR NOT sqlc.arg(offering)::boolean))::boolean;

-- name: TaskBotAcceptancesInPass :many
SELECT DISTINCT qq.id,qq.project_id,qq.task_id,qq.addressed_to
FROM execution e JOIN message m ON m.execution_id=e.id JOIN session s ON s.id=e.session_id
JOIN question qq ON qq.project_id IS NOT DISTINCT FROM e.project_id
WHERE e.id=$1 AND e.bot_id IS NOT NULL AND m.source='trigger'
 AND qq.kind='acceptance' AND qq.state='open' AND qq.tombstoned_at IS NULL
 AND qq.addressed_to LIKE 'bot:%' AND qq.asked_at<=m.updated_at
 AND (
  (s.subject='task:'||qq.task_id AND qq.addressed_to='bot:'||e.bot_id
   AND strpos(m.text,'question '||qq.id||' on task '||qq.task_id)>0)
  OR (s.subject='problems' AND EXISTS (
   SELECT 1 FROM problem p WHERE p.owner_bot_id=e.bot_id AND p.state='open'
    AND p.cause='problem:task-recovery:'||qq.task_id||':stalled'
    AND p.opened_at<=m.updated_at AND strpos(m.text,' P-'||p.seq||' ×')>0))
 );

-- name: TaskReturnBotAcceptance :execrows
UPDATE question SET addressed_to=NULL,updated_at=now()
WHERE id=sqlc.arg(id) AND state='open' AND kind='acceptance' AND addressed_to=sqlc.narg(holder);

-- name: TaskBotAcceptance :one
SELECT id,project_id,execution_id,data,asked_by,addressed_to FROM question WHERE task_id=$1 AND state='open' AND kind='acceptance'
 AND addressed_to LIKE 'bot:%' AND tombstoned_at IS NULL ORDER BY seq LIMIT 1;

-- name: TaskDeliveryGapHasNewerWork :one
-- The selected result must be the last primary work apart from these exact
-- verification turns, ordinary reportless continuations, and the exact
-- pre-install merge observation for a minor UI publisher.
SELECT EXISTS (
 SELECT 1 FROM execution x
 JOIN execution base ON base.id=sqlc.arg(result_id) AND x.seq>base.seq
 WHERE x.task_id=sqlc.arg(task_id)
 AND x.tombstoned_at IS NULL AND NOT (x.id=ANY(sqlc.arg(attempt_ids)::text[]))
 AND (x.kind='pipeline_run' AND x.parent_execution_id IS NULL OR x.kind='agent_run' AND (
  x.parent_execution_id IS NULL OR (x.delegation IS NULL AND EXISTS (
   SELECT 1 FROM execution up WHERE up.id=x.parent_execution_id AND up.kind='agent_run'
    AND up.task_id IS DISTINCT FROM x.task_id
  ))
 ))
 AND (
  x.kind='agent_run' AND x.observation='confirmed'
  AND (
   x.state='succeeded' AND x.data->>'report' IS NULL
   OR (sqlc.arg(allow_failed_checks)::boolean
    AND base.ended_at IS NOT NULL AND (x.started_at IS NULL OR x.started_at>=base.ended_at)
    AND (
     x.state='failed'
     OR x.state='succeeded' AND x.data->'report'->>'outcome'='failed'
     OR x.state='cancelled' AND x.data->>'report' IS NULL AND EXISTS (
      SELECT 1 FROM audit_log a
      WHERE a.project_id=x.project_id AND lower(a.target)=lower('publishing:' || sqlc.arg(repo)::text) AND a.field='status'
       AND lower(coalesce(a.value->>'host',''))=lower(sqlc.arg(host)::text)
       AND a.value->>'sourceExecutionId'=x.id AND a.value->>'commandId'<>''
       AND coalesce(a.value->>'error','')='' AND a.value->>'state'='MERGED'
       AND a.value->>'number'=sqlc.arg(number)::text AND a.value->>'branch'=sqlc.arg(branch)::text
       AND a.value->>'headSha'=sqlc.arg(head)::text
     )
    ))
  )
  AND x.project_id=base.project_id
  AND coalesce(x.data->'refusedArtifacts','[]'::jsonb)='[]'::jsonb
  AND coalesce(x.data->'requiredArtifacts','[]'::jsonb) <@ coalesce(base.data->'requiredArtifacts','[]'::jsonb)
  AND NOT EXISTS (
   SELECT 1 FROM artifact a WHERE a.execution_id=x.id AND a.role='original'
    AND a.tombstoned_at IS NULL AND a.state<>'deleted'
    AND (NOT sqlc.arg(allow_diagnostics)::boolean OR a.required)
    AND NOT EXISTS (
     SELECT 1 FROM artifact b WHERE b.execution_id=base.id AND b.role='original'
      AND b.tombstoned_at IS NULL AND b.state='stored' AND a.state='stored'
      AND b.name=a.name AND b.content_hash=a.content_hash AND b.size=a.size AND b.media_type=a.media_type
      AND b.project_id=x.project_id AND (b.task_id IS NULL OR b.task_id=x.task_id)
    )
  )
  AND NOT EXISTS (
   SELECT 1 FROM audit_log a
   WHERE a.project_id=x.project_id AND split_part(a.target,':',1)='publishing'
    AND (a.field='publish_draft' OR sqlc.arg(allow_failed_checks)::boolean AND a.field='republish_draft') AND a.value->>'sourceExecutionId'=x.id
    AND coalesce(a.value->>'error','')=''
    AND (a.value->>'branch' IS DISTINCT FROM sqlc.arg(branch)::text
     OR a.value->>'headSha' IS DISTINCT FROM sqlc.arg(head)::text)
  )
  AND x.ended_at IS NOT NULL
  AND (sqlc.arg(ordinary_followups)::boolean OR x.ended_at>=sqlc.arg(installed_at)::timestamptz OR (
   x.ended_at>=sqlc.arg(merged_at)::timestamptz
   AND (
    sqlc.arg(allow_merge_followup)::boolean AND base.problem='unknown:abandoned'
    AND base.state='failed' AND base.observation='unconfirmed' AND x.session_id=base.session_id
    AND EXISTS (
     SELECT 1 FROM audit_log a
     WHERE a.project_id=x.project_id AND a.target='publishing:taskqorg/fleet' AND a.field='status'
      AND a.value->>'sourceExecutionId'=x.id AND a.value->>'commandId'<>''
      AND coalesce(a.value->>'error','')='' AND a.value->>'state'='MERGED'
      AND a.value->>'provider'='github' AND a.value->>'host'='github.com'
      AND a.value->>'kind'='pull_request' AND a.value->>'baseBranch'='main'
      AND a.value->>'number'=sqlc.arg(number)::text AND a.value->>'branch'=sqlc.arg(branch)::text
      AND a.value->>'headSha'=sqlc.arg(head)::text
    )
    OR sqlc.arg(allow_failed_checks)::boolean AND x.state='cancelled' AND x.data->>'report' IS NULL
    AND EXISTS (
     SELECT 1 FROM audit_log a
     WHERE a.project_id=x.project_id AND lower(a.target)=lower('publishing:' || sqlc.arg(repo)::text) AND a.field='status'
      AND lower(coalesce(a.value->>'host',''))=lower(sqlc.arg(host)::text)
      AND a.value->>'sourceExecutionId'=x.id AND a.value->>'commandId'<>''
      AND coalesce(a.value->>'error','')='' AND a.value->>'state'='MERGED'
      AND a.value->>'number'=sqlc.arg(number)::text AND a.value->>'branch'=sqlc.arg(branch)::text
      AND a.value->>'headSha'=sqlc.arg(head)::text
    )
   )
  ))
 ) IS NOT TRUE
)::boolean;

-- name: TaskLinkedGitLabMRs :many
-- Keep observing exact linked requests after they leave GitLab's recent lists.
SELECT DISTINCT substring(link.url FROM length(sqlc.arg(prefix)::text) + 1)::bigint AS iid
FROM task t LEFT JOIN task_delivery_result p ON t.id = p.task_id
CROSS JOIN LATERAL (VALUES (coalesce(sqlc.arg(replacements)::jsonb->>t.id,p.proof->>'url')), (btrim(t.result_destination)),
 (btrim(t.completion_requirements->>'prUrl')), (btrim(t.completion_requirements->>'pullRequest'))) AS link(url)
WHERE t.project_id = sqlc.arg(project_id) AND t.state IN ('queued','in_progress','waiting')
 AND (NOT sqlc.arg(blockers_only)::boolean OR EXISTS (SELECT 1 FROM question q
  WHERE q.task_id=t.id AND q.state='open' AND q.tombstoned_at IS NULL AND q.data->>'blocker'='technical'))
 AND t.tombstoned_at IS NULL AND starts_with(link.url, sqlc.arg(prefix)::text)
 AND substring(link.url FROM length(sqlc.arg(prefix)::text) + 1) ~ '^[0-9]{1,12}$'
ORDER BY iid;

-- name: TaskResumeRejectedBeforeTurn :one
SELECT EXISTS (
 SELECT 1 FROM event WHERE execution_id=sqlc.arg(execution_id)::text AND NOT delta
 AND type='protocol.failed' AND event_seq<sqlc.arg(close_seq)::bigint
 AND payload #>> '{data,resumeRejected}'='true'
 AND starts_with(id, 'event:'||sqlc.arg(execution_id)::text||':'||sqlc.arg(command_id)::text||'-')
) AND NOT EXISTS (
 SELECT 1 FROM event WHERE execution_id=sqlc.arg(execution_id)::text AND NOT delta
 AND (type IN ('turn.started','turn.completed') OR
      (type='protocol.write' AND payload #>> '{data,method}'='turn/start'))
) AS rejected;

-- name: TaskResumeReplaceRecovery :exec
UPDATE task_recovery r SET deadline=task_recovery_deadline(r),clock_at=now(),execution_id= sqlc.arg(replacement)::text WHERE task_id= sqlc.arg(task_id)::text AND execution_id= sqlc.arg(rejected)::text;

-- name: TaskResumeReplaceVerification :exec
UPDATE task_delivery_verification SET execution_id= sqlc.arg(replacement)::text WHERE task_id= sqlc.arg(task_id)::text AND execution_id= sqlc.arg(rejected)::text;

-- name: DesignPicturesWaits :many
-- Fleet's visual tasks whose design stage may be a dead end (designPicturesDeadEnd decides), one row each: the newest
-- designer run and when the wait for its decision card started, the latest of the run's end, the task's last state
-- change (a resume included), a card withdrawal and a request turn that has not started. A task with an open
-- no-pictures problem is listed whatever its state, so that its problem can close.
SELECT t.id AS task_id, coalesce(r.id,'')::text AS run_id, coalesce(r.state::text,'')::text AS run_state,
 coalesce(r.session_id,'')::text AS session_id,
 EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:design:'||t.id||':no-pictures' AND p.state='open')::boolean AS problem_open,
 EXISTS (SELECT 1 FROM execution x WHERE x.session_id=r.session_id AND x.kind='agent_run' AND x.tombstoned_at IS NULL
  AND x.state IN ('preparing','running','waiting') AND x.started_at IS NOT NULL)::boolean AS running,
 greatest(r.ended_at, t.state_at,
  (SELECT max(w.updated_at) FROM question w WHERE w.task_id=t.id AND w.state='withdrawn'
   AND (w.data ? 'designOffer' OR w.data->'productChoice' ? 'unsealedArtifacts')),
  (SELECT min(coalesce(to_timestamp((x.data->>'createdAt')::double precision / 1000), x.updated_at)) FROM execution x
   WHERE x.session_id=r.session_id AND x.kind='agent_run' AND x.tombstoned_at IS NULL
   AND x.state IN ('preparing','running','waiting') AND x.started_at IS NULL),
  (SELECT min(coalesce(m.created_at, m.updated_at)) FROM queued_message m WHERE m.session_id=r.session_id
   AND m.state IN ('queued','steering') AND m.tombstoned_at IS NULL))::timestamptz AS since
FROM task t
LEFT JOIN LATERAL (
 SELECT e.id, e.state, e.session_id, e.ended_at FROM execution e WHERE e.task_id=t.id
  AND e.kind='agent_run' AND e.tombstoned_at IS NULL
  AND coalesce(e.profile_id,e.data->'agentConfig'->>'id')=sqlc.arg(designer_profile)::text
 ORDER BY e.seq DESC LIMIT 1
) r ON true
WHERE (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND (EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:design:'||t.id||':no-pictures' AND p.state='open')
  OR t.project_id='fleet' AND t.tombstoned_at IS NULL AND t.held_by IS NULL
   AND t.state IN ('queued','in_progress','waiting') AND NOT task_scheduled(t.state, t.not_before, now())
   AND t.completion_requirements->>'visualImpact' IN ('visual','unknown')
   AND r.state='succeeded'
   AND NOT EXISTS (SELECT 1 FROM question c WHERE c.task_id=t.id AND c.tombstoned_at IS NULL
    AND (c.data ? 'designOffer' OR c.data->'productChoice' ? 'unsealedArtifacts' OR c.data ? 'designUnsealedSelection')
    AND (c.state='open' OR c.state='answered' AND c.answer IS DISTINCT FROM sqlc.arg(rework)::text)))
ORDER BY t.id;

-- name: TaskOutcomeInputs :many
SELECT sqlc.embed(t), p.proof, coalesce(p.verification_key, '')::text AS verification_key,
 EXISTS (
  SELECT 1 FROM question q
  WHERE q.task_id=t.id AND q.project_id IS NOT DISTINCT FROM t.project_id
   AND q.state='open' AND q.tombstoned_at IS NULL AND sqlc.arg(viewer)::text<>''
   AND q.addressed_to=sqlc.arg(viewer)::text AND (q.data->>'blockerBot') IS NULL
 ) AS waits_for_viewer
FROM task t LEFT JOIN task_delivery_result p
 ON p.task_id=t.id AND p.project_id IS NOT DISTINCT FROM t.project_id
WHERE t.id=ANY(sqlc.arg(task_ids)::text[]) AND t.tombstoned_at IS NULL AND t.created_at>sqlc.arg(since)::timestamptz;

-- name: TaskOutcomeChecks :many
-- A failed ordinary check reports without a key. Its admission binds the failure to the delivery.
SELECT e.id, e.ended_at AS observed_at,
 CASE WHEN e.data->'report'->>'liveCheckGap' IS NOT NULL THEN 'cannot_be_proven'
      WHEN e.state='succeeded' THEN 'proven' ELSE 'not_yet_proven' END::text AS verdict,
 coalesce(e.data->'report'->>'summary', '')::text AS summary
FROM execution e
LEFT JOIN task_delivery_verification v ON v.execution_id=e.id AND v.task_id=e.task_id
 AND v.project_id IS NOT DISTINCT FROM e.project_id AND v.verification_key=sqlc.arg(verification_key)::text
WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
 AND e.kind='agent_run' AND e.tombstoned_at IS NULL
 AND e.ended_at>=sqlc.arg(installed_at)::timestamptz
 AND (sqlc.narg(registered_execution)::text IS NULL OR (
   e.id=sqlc.narg(registered_execution)::text AND e.started_at>=sqlc.arg(installed_at)::timestamptz
   AND e.ended_at<=v.deadline
 ))
 AND (
  (e.observation='confirmed' AND e.data->'report'->>'liveCheckGap' IS NULL AND (
   (e.state='succeeded' AND e.data->'report'->>'outcome'='succeeded'
    AND e.data->'report'->>'liveCheck'=sqlc.arg(verification_key)::text)
   OR (e.state='failed' AND v.execution_id IS NOT NULL AND e.data->'report'->>'outcome'='failed')
  ))
  OR (e.state IN ('succeeded','failed','cancelled') AND v.execution_id IS NOT NULL
   AND e.data->'report'->>'outcome'='failed'
   AND e.data->'report'->>'liveCheck'=sqlc.arg(verification_key)::text
   AND e.data->'report'->>'liveCheckGap' IN ('missing_fixture','expired_observation_window','unavailable_evidence')
   AND nullif(btrim(e.data->'report'->>'summary'), '') IS NOT NULL
   AND (e.observation='confirmed' OR EXISTS (
    SELECT 1 FROM worker_done w
    WHERE w.execution_id=e.id AND w.project_id IS NOT DISTINCT FROM e.project_id
     AND w.payload->>'action'='accepted' AND w.payload->'report'=e.data->'report'
   )))
 );

-- name: TaskOutcomeGaps :many
-- A report-backed Problem records a disposition of an earlier observation.
-- For a disposition made directly by an operator, opened_at is the observation.
SELECT p.id, coalesce(e.ended_at, p.opened_at)::timestamptz AS observed_at, (p.data->>'reason')::text AS reason
FROM problem p
LEFT JOIN execution e ON e.id=p.data->>'executionId' AND e.task_id=sqlc.arg(task_id)::text
 AND e.project_id IS NOT DISTINCT FROM p.project_id AND e.kind='agent_run'
 AND e.data->'report'->>'liveCheck'=sqlc.arg(verification_key)::text
 AND e.ended_at>=sqlc.arg(installed_at)::timestamptz AND e.tombstoned_at IS NULL
WHERE p.cause='delivery-verification-gap:'||sqlc.arg(task_id)::text
 AND p.project_id IS NOT DISTINCT FROM sqlc.narg(project_id)::text
 AND p.source='delivery-verification-gap' AND p.tombstoned_at IS NULL
 AND p.data->>'taskId'=sqlc.arg(task_id)::text AND p.data->>'liveCheck'=sqlc.arg(verification_key)::text
 AND p.opened_at>=sqlc.arg(installed_at)::timestamptz AND nullif(btrim(p.data->>'reason'), '') IS NOT NULL
 AND (nullif(p.data->>'executionId', '') IS NULL OR e.id IS NOT NULL);

-- name: TaskReplyOtherRunActive :one
SELECT EXISTS (
 SELECT 1 FROM execution e WHERE e.task_id= @task_id AND e.session_id IS DISTINCT FROM sqlc.arg(session_id)::text
 AND e.kind='agent_run' AND e.state IN ('preparing','running','waiting') AND e.tombstoned_at IS NULL
 AND NOT (sqlc.arg(beside_takeover)::boolean AND e.state='preparing' AND e.host_id IS NULL AND e.data->>'automaticStart'='true')
)::boolean;

-- name: TaskLatestReworkedDesign :one
SELECT * FROM question WHERE task_id=$1 AND state='answered' AND answer= @rework
 AND (data ? 'designOffer' OR data->'productChoice' ? 'unsealedArtifacts')
ORDER BY seq DESC LIMIT 1;

-- name: TaskLiveCheckAttestationInsert :exec
INSERT INTO task_live_check_attestation (id, task_id, project_id, outcome, complete, observed, installed_version, checked_at, recorded_by)
VALUES (@id, @task_id, sqlc.narg(project_id), @outcome, @complete, @observed, @installed_version, sqlc.narg(checked_at), @recorded_by);

-- name: TaskLiveCheckAttestations :many
SELECT * FROM task_live_check_attestation WHERE task_id=$1 ORDER BY recorded_at, id;

-- name: TaskInstalledCheckEvidenceOwner :one
-- The latest admitted check of this key in the session that succeeded with a report naming the key.
SELECT x.id, x.seq FROM execution x
 JOIN task_delivery_verification v ON v.execution_id=x.id AND v.task_id=x.task_id AND v.project_id IS NOT DISTINCT FROM x.project_id
 WHERE x.task_id=sqlc.arg(task_id) AND x.session_id=sqlc.arg(session_id) AND x.kind='agent_run' AND x.tombstoned_at IS NULL
  AND v.verification_key=sqlc.arg(verification_key)::text AND x.data->'report'->>'liveCheck'=v.verification_key
  AND x.state='succeeded' AND x.observation='confirmed' AND x.data->'report'->>'outcome'='succeeded'
  AND x.started_at>=sqlc.arg(delivered_at)::timestamptz AND x.ended_at BETWEEN x.started_at AND v.deadline
 ORDER BY x.seq DESC LIMIT 1;

-- name: TaskTurnsAfter :many
-- Primary turns after an execution, with whether each owes a required original (stored or purged),
-- is a verified admitted check of the current key, or is an attempt of any key of the same check
-- (ordinary, registered or fixture recheck) that reported failure.
-- An incomplete verification predicate is false, including for an admitted turn without a report.
SELECT x.id, coalesce(x.session_id,'')::text AS session_id, x.state::text AS state, x.observation::text AS observation,
 coalesce(x.data->'report'->>'outcome','')::text AS outcome,
 EXISTS (SELECT 1 FROM artifact a WHERE a.execution_id=x.id AND a.project_id IS NOT DISTINCT FROM x.project_id
  AND (a.task_id IS NULL OR a.task_id=x.task_id) AND a.role='original' AND a.required AND a.name NOT LIKE 'mcp-lifecycle-%'
  AND (a.state='stored' OR a.state='deleted' OR a.deleted_at IS NOT NULL))::boolean AS owes_original,
 ((sqlc.arg(verification_key)::text<>'' AND x.state='succeeded' AND x.observation='confirmed'
  AND x.data->'report'->>'outcome'='succeeded' AND x.data->'report'->>'liveCheck'=sqlc.arg(verification_key)::text
  AND EXISTS (SELECT 1 FROM task_delivery_verification v WHERE v.execution_id=x.id AND v.task_id=x.task_id
   AND v.verification_key=sqlc.arg(verification_key)::text AND x.ended_at BETWEEN x.started_at AND v.deadline)) IS TRUE)::boolean AS verified_check,
 ((x.data->'report'->>'outcome'='failed'
  AND (coalesce(x.data->'report'->>'liveCheck','')=ANY(sqlc.arg(check_keys)::text[])
   OR EXISTS (SELECT 1 FROM task_delivery_verification v WHERE v.execution_id=x.id
    AND v.verification_key=ANY(sqlc.arg(check_keys)::text[])))) IS TRUE)::boolean AS exemptible
 FROM execution sel JOIN execution x ON x.task_id=sel.task_id AND x.seq>sel.seq
 WHERE sel.id=sqlc.arg(execution_id) AND x.tombstoned_at IS NULL AND x.kind IN ('agent_run','pipeline_run')
  AND task_primary_attempt(x)
 ORDER BY x.seq;

-- name: TaskFailedDeliveryWoken :one
-- Whether the task's worker was already woken automatically for this failed head (one wake per repository and head).
SELECT EXISTS (
 SELECT 1 FROM audit_log WHERE target=sqlc.arg(target)::text AND field=sqlc.arg(field)::text
  AND value->>'repo'=sqlc.arg(repo)::text AND value->>'head'=sqlc.arg(head)::text
  AND (NOT sqlc.arg(legacy_only)::boolean OR NOT (value ? 'change' OR value ? 'fingerprint'))
)::boolean;

-- name: TaskDeferredProblemWakes :many
-- The open Problem continuations of a task deferred to a later time (a scheduled start): task_update brings them
-- forward when the schedule changes.
SELECT id FROM task_wake WHERE task_id=sqlc.arg(task_id)::text AND kind='problem-task' AND disposition IS NULL AND next_attempt_at>now();

-- name: TaskRecoveryRescheduled :one
-- rescheduleTaskRecovery renewed this recovery generation (task-lifecycle.md Scheduled start).
SELECT EXISTS (SELECT 1 FROM audit_log WHERE target=sqlc.arg(target)::text AND field='recovery_rescheduled'
 AND value->>'generation'=sqlc.arg(generation)::text)::boolean;

-- name: TaskBudgetReviewRequests :many
-- Server records made after an authenticated managed start reached the budget.
SELECT DISTINCT a.value::jsonb AS request
FROM audit_log a
WHERE a.target = 'task:' || sqlc.arg(task_id)::text
  AND a.project_id = sqlc.arg(project_id)::text
  AND a.field = 'run-budget-review-request'
  AND a.actor = 'execution:' || (a.value->'body'->>'callerExecutionId')
  AND a.on_behalf_of = a.value->>'director'
  AND a.value->'body'->>'reviewHeadSha' = sqlc.arg(head)::text
  AND a.value->'body'->>'reviewBranch' = sqlc.arg(branch)::text
  AND a.at <= sqlc.arg(answered_at)::timestamptz
LIMIT 2;

-- name: BudgetReviewLatestRequester :one
SELECT id FROM execution
WHERE session_id = $1 AND kind = 'agent_run' AND tombstoned_at IS NULL
ORDER BY seq DESC LIMIT 1;

-- name: TaskWakeAuditBudgetReviewReplies :many
-- Pending replies already belong to the work kit.
SELECT w.id FROM task_wake w JOIN question q ON q.id = w.source_id AND q.task_id = w.task_id
WHERE w.kind = 'reply' AND w.id = 'reply:' || q.id
  AND q.state = 'answered' AND q.kind = 'operator_decision' AND q.tombstoned_at IS NULL
  AND q.data->>'escalation' = 'authority' AND q.answer = 'Allow one exact-head review'
  AND w.disposition IN ('ordinary message recorded', 'reply requires recovery', 'reply receipt needs recovery',
    'asking session requires recovery', 'asking execution unavailable', 'asking turn ownership requires recovery',
    'no task worker or PM session', 'read by asking session')
ORDER BY w.created_at, w.id LIMIT sqlc.arg(lim);

-- name: TaskWakeRestoreBudgetReviewReplies :many
-- Reopen the old writer receipt if it still has the same legacy disposition.
UPDATE task_wake SET disposition = NULL, wait_reason = NULL, revision = revision + 1
WHERE id = ANY(sqlc.arg(ids)::text[]) AND disposition IS NOT NULL
  AND disposition NOT LIKE 'exact-head review%'
RETURNING id;

-- name: TaskWakeCancelBudgetReviewReply :exec
-- Only the generated copy of this specific answer can be settled by reviewer delivery.
UPDATE queued_message
SET state = 'cancelled'
WHERE request_id = sqlc.arg(request_id) AND task_id = sqlc.arg(task_id)
  AND source = 'wake' AND sent_by = 'Fleet' AND state = 'queued' AND tombstoned_at IS NULL;

-- name: TaskBudgetReviewSpend :one
SELECT coalesce(value->>'executionId', '')::text
FROM audit_log
WHERE target = 'task:' || sqlc.arg(task_id)::text AND field = 'run-budget-single-run'
  AND value->>'questionId' = sqlc.arg(question_id)::text AND value->>'head' = sqlc.arg(head)::text
ORDER BY seq DESC LIMIT 1;

-- name: TaskProgressReviewResult :many
SELECT w.execution_id FROM review_result_work w
JOIN execution e ON e.id = w.execution_id
JOIN session s ON s.id = e.session_id
JOIN artifact a ON a.id = w.artifact_id
WHERE e.project_id = sqlc.arg(project_id)::text
  AND (e.task_id = sqlc.arg(task_id)::text OR e.review_task_id = sqlc.arg(task_id)::text
       OR s.task_id = sqlc.arg(task_id)::text OR s.payload->>'reviewTaskId' = sqlc.arg(task_id)::text)
  AND (e.task_id IS NULL OR e.task_id = sqlc.arg(task_id)::text)
  AND (e.review_task_id IS NULL OR e.review_task_id = sqlc.arg(task_id)::text)
  AND (s.task_id IS NULL OR s.task_id = sqlc.arg(task_id)::text)
  AND COALESCE(s.payload->>'reviewTaskId', '') IN ('', sqlc.arg(task_id)::text)
  AND s.created_by_session_id = sqlc.arg(writer_session_id)::text
  AND lower(s.payload->>'reviewHead') = sqlc.arg(head)::text
  AND w.review_head = sqlc.arg(head)::text AND w.verdict = 'pass'
  AND a.state = 'stored' AND a.tombstoned_at IS NULL AND e.tombstoned_at IS NULL
ORDER BY w.execution_id;

-- name: TaskAutomaticProgressSpends :one
SELECT count(*)::bigint FROM audit_log
WHERE target = 'task:' || sqlc.arg(task_id)::text AND field = 'run-budget-progress';

-- name: TaskAutomaticProgressSpent :one
SELECT count(*)::bigint FROM audit_log
WHERE target = 'task:' || sqlc.arg(task_id)::text AND field = 'run-budget-progress'
 AND value->>'kind' = sqlc.arg(kind)::text AND value->>'head' = sqlc.arg(head)::text;

-- name: TaskProgressExistingReview :one
SELECT count(*)::bigint FROM execution e JOIN session s ON s.id=e.session_id
WHERE e.project_id=sqlc.arg(project_id)::text AND e.kind='agent_run'
  AND e.tombstoned_at IS NULL AND s.tombstoned_at IS NULL
  AND (e.review_task_id=sqlc.arg(task_id)::text OR s.payload->>'reviewTaskId'=sqlc.arg(task_id)::text OR e.task_id=sqlc.arg(task_id)::text OR s.task_id=sqlc.arg(task_id)::text)
  AND lower(s.payload->>'reviewHead')=sqlc.arg(head)::text
  -- Match the run-budget preparation exclusion, but require confirmed host evidence.
  -- A prior exact-head progress spend keeps the failed review blocking the writer path too.
  AND NOT (
    e.state='failed' AND e.observation='confirmed' AND e.started_at IS NULL
    AND coalesce(e.problem, '') LIKE 'preparation failed%'
    AND NOT EXISTS (
      SELECT 1 FROM audit_log
      WHERE target='task:' || sqlc.arg(task_id)::text AND field='run-budget-progress'
        AND value->>'kind'='review' AND value->>'head'=sqlc.arg(head)::text
    )
  );

-- name: TaskProgressOwnerDeclined :one
-- A refusal binds to the task, PR and head it was answered for: the PR and head of the task's latest publication
-- receipt or authorized push at its answered_at, narrowed by a head the decision text names (a 40-character head
-- directly; a shorter hex token with a letter must prefix that head; digits alone name nothing).
SELECT EXISTS (SELECT 1 FROM question q
  CROSS JOIN LATERAL (
    SELECT lower(a.value->>'repo') AS repo, lower(a.value->>'provider') AS provider, lower(a.value->>'host') AS host, a.value->>'number' AS number,
      a.value->>'branch' AS branch, lower(a.value->>'headSha') AS head, a.at
    FROM audit_log a
    WHERE a.target LIKE 'publishing:%' AND a.field IN ('publish_draft','republish_draft')
      AND COALESCE(a.value->>'outcome','completed')='completed' AND COALESCE(a.value->>'error','')=''
      AND COALESCE(a.value->>'number','') ~ '^[0-9]+$' AND a.at <= q.answered_at
      AND (a.value->>'sourceExecutionId' IN (SELECT id FROM execution WHERE task_id=sqlc.arg(task_id)::text)
        OR a.value->>'executionId' IN (SELECT id FROM execution WHERE task_id=sqlc.arg(task_id)::text))
    ORDER BY a.at DESC, a.seq DESC LIMIT 1) receipt
  CROSS JOIN LATERAL (
    SELECT x.head FROM (
      SELECT receipt.head, receipt.at
      UNION ALL
      SELECT lower(a.value->>'head'), a.at FROM audit_log a JOIN execution e ON a.target='execution:'||e.id
        WHERE e.task_id=sqlc.arg(task_id)::text AND a.project_id=e.project_id AND a.field='publishing_intent'
          AND a.value->>'action' IN ('publish_draft','republish_draft') AND a.value->>'number'=receipt.number
          AND a.value->>'branch'=receipt.branch AND a.at >= receipt.at
          AND EXISTS (SELECT 1 FROM command c WHERE c.id=a.value->>'commandId'
            AND c.tombstoned_at IS NULL AND c.project_id=e.project_id
            AND ((c.kind='publishing'
              AND lower(c.payload->'payload'->>'repo')=receipt.repo
              AND lower(c.payload->'payload'->>'provider')=receipt.provider
              AND lower(c.payload->'payload'->>'host')=receipt.host
              AND COALESCE(NULLIF(c.payload->'payload'->>'number','0'),'') IN ('',receipt.number))
              OR (c.kind IN ('start','input') AND c.execution_id=e.id AND e.project_id='fleet'
                AND receipt.provider='github' AND receipt.host='github.com' AND receipt.repo='taskqorg/fleet')))
      UNION ALL
      SELECT lower(c.payload->'payload'->>'expectedHeadSha'), c.updated_at FROM command c
        JOIN execution e ON c.payload->'payload'->>'sourceExecutionId'=e.id
        WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id=c.project_id AND c.kind='publishing'
          AND c.tombstoned_at IS NULL AND c.handed_out IS TRUE
          AND c.payload->'payload'->>'action'='publish_draft'
          AND c.payload->'payload'->>'branch'=receipt.branch
          AND lower(c.payload->'payload'->>'repo')=receipt.repo
          AND lower(c.payload->'payload'->>'provider')=receipt.provider
          AND lower(c.payload->'payload'->>'host')=receipt.host
          AND COALESCE(NULLIF(c.payload->'payload'->>'number','0'),'') IN ('',receipt.number) AND c.updated_at >= receipt.at
    ) x WHERE x.at <= q.answered_at AND COALESCE(x.head,'') <> '' ORDER BY x.at DESC LIMIT 1) w
  CROSS JOIN LATERAL (
    SELECT array(SELECT m[1] FROM regexp_matches(lower(q.text), '\y((?=[0-9]*[a-f])[0-9a-f]{7,40})\y', 'g') m) AS toks) t
  WHERE q.task_id=sqlc.arg(task_id)::text
  AND q.state='answered' AND q.tombstoned_at IS NULL AND q.kind='operator_decision'
  AND q.data->>'escalation'='authority' AND q.options ?| array['Allow one writer turn','Allow one exact-head review']
  AND q.answer NOT IN ('Allow one writer turn','Allow one exact-head review')
  AND receipt.repo=lower(sqlc.arg(repo)::text) AND receipt.provider=lower(sqlc.arg(provider)::text)
  AND receipt.host=lower(sqlc.arg(host)::text) AND receipt.number=sqlc.arg(number)::text
  AND receipt.branch=sqlc.arg(branch)::text
  AND CASE
    WHEN EXISTS (SELECT 1 FROM unnest(t.toks) tok WHERE length(tok)=40) THEN sqlc.arg(head_sha)::text = ANY(t.toks)
    WHEN cardinality(t.toks) > 0 THEN
      EXISTS (SELECT 1 FROM unnest(t.toks) tok WHERE sqlc.arg(head_sha)::text LIKE tok||'%')
      AND (w.head=sqlc.arg(head_sha)::text OR EXISTS (
        SELECT 1 FROM command c JOIN execution e ON c.payload->'payload'->>'sourceExecutionId'=e.id
        WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id=c.project_id AND c.kind='publishing'
          AND c.tombstoned_at IS NULL AND c.handed_out IS TRUE
          AND c.payload->'payload'->>'action'='publish_draft'
          AND c.payload->'payload'->>'branch'=receipt.branch
          AND lower(c.payload->'payload'->>'repo')=receipt.repo
          AND lower(c.payload->'payload'->>'provider')=receipt.provider
          AND lower(c.payload->'payload'->>'host')=receipt.host
          AND COALESCE(NULLIF(c.payload->'payload'->>'number','0'),'') IN ('',receipt.number)
          AND lower(c.payload->'payload'->>'expectedHeadSha')=sqlc.arg(head_sha)::text
          AND c.updated_at > q.answered_at
          AND NOT EXISTS (SELECT 1 FROM execution job WHERE job.id=c.execution_id AND job.kind='host_job'
            AND job.data->>'createdAt' ~ '^[0-9]{1,15}$'
            AND to_timestamp((job.data->>'createdAt')::double precision / 1000) > q.answered_at)
      ))
    ELSE w.head=sqlc.arg(head_sha)::text OR EXISTS (
      SELECT 1 FROM command c JOIN execution e ON c.payload->'payload'->>'sourceExecutionId'=e.id
      WHERE e.task_id=sqlc.arg(task_id)::text AND e.project_id=c.project_id AND c.kind='publishing'
        AND c.tombstoned_at IS NULL AND c.handed_out IS TRUE
        AND c.payload->'payload'->>'action'='publish_draft'
        AND c.payload->'payload'->>'branch'=receipt.branch
          AND lower(c.payload->'payload'->>'repo')=receipt.repo
          AND lower(c.payload->'payload'->>'provider')=receipt.provider
          AND lower(c.payload->'payload'->>'host')=receipt.host
          AND COALESCE(NULLIF(c.payload->'payload'->>'number','0'),'') IN ('',receipt.number)
        AND lower(c.payload->'payload'->>'expectedHeadSha')=sqlc.arg(head_sha)::text
        AND c.updated_at > q.answered_at
          AND NOT EXISTS (SELECT 1 FROM execution job WHERE job.id=c.execution_id AND job.kind='host_job'
            AND job.data->>'createdAt' ~ '^[0-9]{1,15}$'
            AND to_timestamp((job.data->>'createdAt')::double precision / 1000) > q.answered_at)
    ) END)::boolean;

-- name: TaskProgressReconsiderationInsert :exec
-- Park an authenticated request until a source-backed matching poll arms it.
INSERT INTO task_wake(id,kind,source_id,task_id,project_id,cursor_id,disposition)
VALUES(sqlc.arg(id)::text,'task',sqlc.arg(task_id)::text,sqlc.arg(task_id)::text,sqlc.arg(project_id)::text,sqlc.arg(audit_id)::text,'progress observation pending')
ON CONFLICT (id) DO NOTHING;

-- name: TaskProgressReconsiderationPending :many
SELECT w.* FROM audit_log a JOIN task_wake w ON w.id=a.value->>'wakeId' AND w.cursor_id=a.id
WHERE a.target='task:'||sqlc.arg(task_id)::text AND a.project_id=sqlc.arg(project_id)::text
 AND w.task_id=sqlc.arg(task_id)::text AND w.project_id=sqlc.arg(project_id)::text
 AND w.kind='task' AND w.id LIKE 'progress-review:%' AND w.disposition='progress observation pending'
 AND a.field='run-budget-progress-pending' AND a.value->'binding'->>'Provider'=sqlc.arg(provider)::text
 AND lower(a.value->'binding'->>'Host')=lower(sqlc.arg(host)::text)
 AND lower(a.value->'binding'->>'Repo')=lower(sqlc.arg(repo)::text)
 AND a.value->'binding'->>'Number'=sqlc.arg(number)::text
ORDER BY w.created_at,w.id LIMIT 64;

-- name: TaskProgressReconsiderationArm :execrows
UPDATE task_wake SET disposition=NULL,revision=revision+1,next_attempt_at=now(),attempts=0,last_error=NULL
WHERE id=sqlc.arg(id)::text AND disposition='progress observation pending';

-- name: TaskProgressReconsiderationAudit :one
SELECT * FROM audit_log WHERE id=sqlc.arg(id)::text AND field='run-budget-progress-pending';

-- name: TaskProgressReconsiderationRepoPending :many
SELECT w.* FROM task_wake w JOIN audit_log a ON a.id=w.cursor_id AND a.value->>'wakeId'=w.id
WHERE w.project_id=sqlc.arg(project_id)::text AND w.kind='task' AND w.disposition='progress observation pending'
 AND a.project_id=w.project_id AND a.target='task:'||w.task_id AND a.field='run-budget-progress-pending'
 AND a.value->'binding'->>'Provider'=sqlc.arg(provider)::text
 AND lower(a.value->'binding'->>'Host')=lower(sqlc.arg(host)::text)
 AND lower(a.value->'binding'->>'Repo')=lower(sqlc.arg(repo)::text)
ORDER BY w.id LIMIT 64;

-- name: TaskProgressReconsiderationTimeoutInsert :exec
INSERT INTO task_wake(id,kind,source_id,project_id,next_attempt_at)
VALUES(sqlc.arg(id)::text,'task',sqlc.arg(source_id)::text,sqlc.arg(project_id)::text,sqlc.arg(next_attempt_at)::timestamptz)
ON CONFLICT (id) DO NOTHING;

-- name: TaskFailedDraftReview :one
-- The task's newest delivered independent review at this head, when its verdict is Fail and its report is stored:
-- the report artifact and summary. A later Pass on the head clears it. A review belongs to the task by its own
-- execution, its review binding or its session.
SELECT r.artifact_id::text AS artifact_id, coalesce(r.verdict_summary, '')::text AS summary FROM (
 SELECT w.artifact_id, w.verdict, w.verdict_summary
 FROM review_result_work w
 JOIN execution e ON e.id = w.execution_id
 LEFT JOIN session s ON s.id = e.session_id
 WHERE (e.task_id = sqlc.arg(task_id)::text OR e.review_task_id = sqlc.arg(task_id)::text OR s.task_id = sqlc.arg(task_id)::text)
  AND w.review_head = sqlc.arg(head)::text AND w.verdict IN ('pass', 'fail') AND w.delivered_at IS NOT NULL
 ORDER BY w.delivered_at DESC, w.execution_id DESC LIMIT 1
) r
WHERE r.verdict = 'fail' AND EXISTS (SELECT 1 FROM artifact a WHERE a.id = r.artifact_id AND a.state = 'stored');
