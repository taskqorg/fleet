-- name: QuestionOwnerForAdmission :one
SELECT t.state FROM task t WHERE t.id=recovery_question_owner(
 sqlc.narg(project_id)::text,sqlc.narg(task_id)::text,sqlc.narg(execution_id)::text,
 sqlc.narg(session_id)::text,sqlc.arg(id)::text,sqlc.arg(data)::jsonb) FOR SHARE;

-- name: RecoveryProblemOwnerForAdmission :one
SELECT t.state FROM task t WHERE t.id=recovery_problem_owner(
 sqlc.narg(project_id)::text,sqlc.arg(source)::text,sqlc.arg(cause)::text,sqlc.arg(data)::jsonb,
 (SELECT p.work FROM problem p WHERE p.cause=sqlc.arg(cause)::text
  ORDER BY (p.state='open') DESC,p.closed_at DESC NULLS LAST,p.seq DESC LIMIT 1)) FOR SHARE;

-- name: RecoveryProblemTask :one
SELECT t.id,t.project_id FROM task t JOIN problem p ON p.id=sqlc.arg(problem_id)::text
WHERE t.id=recovery_problem_owner(p.project_id,p.source,p.cause,p.data,p.work);

-- name: TerminalTaskQuestions :many
SELECT q.id,q.project_id,
 (CASE
  WHEN t.state='cancelled' AND q.data @> '{"taskLaunch":true}' THEN 'Requested launch withdrawn because the task was cancelled'
  WHEN t.state='cancelled' AND q.data->'productChoice' ? 'unsealedArtifacts' THEN 'Design handoff withdrawn because its design task was cancelled'
  WHEN q.data ? 'taskFailureTriage' THEN 'Fleet reconciled the installed delivery'
  ELSE 'Task reached a terminal state: '||t.state::text
 END)::text AS reason
FROM question q JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
WHERE q.state='open' AND q.tombstoned_at IS NULL
 AND t.id=sqlc.arg(task_id)::text AND NOT coalesce(recovery_failure_decision(t,q),false)
ORDER BY q.seq;

-- name: TerminalTaskRecoveryProblems :many
SELECT p.id FROM problem p
WHERE p.state='open' AND p.tombstoned_at IS NULL
 AND recovery_problem_owner(p.project_id,p.source,p.cause,p.data,p.work)=sqlc.arg(task_id)::text
ORDER BY p.seq;

-- name: TerminalRecoveryProblemSweepEnd :one
SELECT coalesce(max(seq),0)::bigint FROM problem;

-- name: TerminalRecoveryProblemPage :many
SELECT p.id,p.seq,t.id AS task_id FROM problem p
JOIN task t ON t.id=recovery_problem_owner(p.project_id,p.source,p.cause,p.data,p.work)
WHERE t.state IN ('completed','cancelled','failed') AND p.state='open' AND p.tombstoned_at IS NULL
 AND p.seq>sqlc.arg(after_seq)::bigint AND p.seq<=sqlc.arg(through_seq)::bigint
ORDER BY p.seq LIMIT sqlc.arg(page_size)::int;

-- name: TerminalTaskBacklogCounts :one
SELECT
 (SELECT count(*) FROM problem p WHERE p.state='open' AND p.tombstoned_at IS NULL)::bigint AS open_problems,
 (SELECT count(*) FROM problem p
  JOIN task t ON t.id=recovery_problem_owner(p.project_id,p.source,p.cause,p.data,p.work)
  WHERE p.state='open' AND p.tombstoned_at IS NULL AND t.state IN ('completed','cancelled','failed'))::bigint AS recovery_problems,
 (SELECT count(*) FROM question q
  JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
  WHERE q.state='open' AND q.tombstoned_at IS NULL AND t.state IN ('completed','cancelled','failed')
   AND NOT coalesce(recovery_failure_decision(t,q),false))::bigint AS questions,
 (SELECT count(*) FROM question q
  JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
  WHERE q.state='open' AND q.tombstoned_at IS NULL AND q.data ? 'approval'
   AND t.state IN ('completed','cancelled','failed'))::bigint AS approvals,
 (SELECT count(*) FROM question q
  JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
  WHERE q.state='open' AND q.tombstoned_at IS NULL AND q.data ? 'taskFailureTriage'
   AND recovery_failure_decision(t,q))::bigint AS failed_triage,
 (SELECT count(*) FROM question q
  JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
  WHERE q.state='open' AND q.tombstoned_at IS NULL AND NOT (q.data ? 'taskFailureTriage')
   AND recovery_failure_decision(t,q))::bigint AS failed_authority;

-- name: TerminalTaskBacklogReceipt :one
SELECT value FROM audit_log WHERE field=sqlc.arg(field)::text AND target=ANY(sqlc.arg(targets)::text[])
ORDER BY seq DESC LIMIT 1;

-- name: MarkFailureAuthorityDecision :exec
UPDATE question SET data=jsonb_set(data,'{failureAuthorityTaskId}',to_jsonb(sqlc.arg(task_id)::text))
WHERE id=sqlc.arg(question_id)::text AND state='open';

-- name: FailureAuthorityDecisionOpen :one
SELECT EXISTS (SELECT FROM question q
 JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
 WHERE q.id=sqlc.arg(question_id)::text AND q.state='open' AND recovery_failure_decision(t,q));

-- name: TaskOwnedQuestionState :one
SELECT t.state,coalesce(recovery_failure_decision(t,q),false)::boolean AS failure_exception
FROM question q JOIN task t ON t.id=recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)
WHERE q.id=sqlc.arg(question_id)::text;

-- name: SettledProblemHeldTasks :many
-- An automatic hold is proven by Fleet's original work link audit, or its legacy automatic note.
SELECT DISTINCT t.id FROM task t JOIN entity_code c ON c.type='T' AND c.entity_id=t.id
JOIN problem p ON p.work=c.code
WHERE t.state='paused' AND t.pause_reason='held' AND t.held_by='fleet' AND t.created_by='fleet'
 AND t.state_before_pause='queued' AND p.state='closed' AND p.tombstoned_at IS NULL
 AND (p.note='Tracked by held task '||c.code OR EXISTS (
   SELECT FROM audit_log a WHERE a.target='problem:P-'||p.seq AND a.field='work'
   AND a.actor='fleet' AND a.value=to_jsonb(c.code)))
 AND (sqlc.narg(problem_ids)::text[] IS NULL OR p.id=ANY(sqlc.narg(problem_ids)::text[]))
 AND (sqlc.narg(task_id)::text IS NULL OR t.id=sqlc.narg(task_id)::text)
 AND NOT EXISTS (SELECT FROM problem other WHERE other.state='open' AND other.tombstoned_at IS NULL
   AND (upper(btrim(other.work))=upper(t.id)
     OR EXISTS (SELECT FROM entity_code alias WHERE alias.type='T' AND alias.entity_id=t.id AND alias.code=upper(btrim(other.work)))
     OR recovery_problem_owner(other.project_id,other.source,other.cause,other.data,other.work)=t.id
     OR ((other.project_id IS NULL OR other.project_id=t.project_id) AND (
       SELECT e.data->'report'->>'summary' FROM execution e WHERE e.task_id=t.id AND e.kind='agent_run'
        AND e.tombstoned_at IS NULL AND e.data ? 'report' ORDER BY e.seq DESC LIMIT 1
      ) ~ ('\mP-'||other.seq||'\M'))))
 AND NOT EXISTS (SELECT FROM question q WHERE q.state='open' AND q.tombstoned_at IS NULL
   AND recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)=t.id)
 ORDER BY t.id;

-- name: ClosedHistoricalRecoveryProblem :one
SELECT id FROM problem WHERE cause=sqlc.arg(cause)::text AND source='task-recovery' AND state='closed'
 AND tombstoned_at IS NULL AND data->>'historicalInstalledDelivery'='true'
 ORDER BY seq DESC LIMIT 1;

-- name: RetainClosedHistoricalRecoveryProblem :one
UPDATE problem SET data=data||'{"historicalInstalledDelivery":true}'::jsonb
WHERE id=(SELECT id FROM problem WHERE cause=sqlc.arg(cause)::text
 AND source='task-recovery' AND state='closed' AND tombstoned_at IS NULL ORDER BY seq DESC LIMIT 1)
RETURNING id;

-- name: InsertHistoricalRecoveryProblem :exec
INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,closed_at,close_reason,note,owner_bot_id)
VALUES (sqlc.arg(id),sqlc.arg(cause),'task-recovery','',sqlc.narg(project_id),sqlc.arg(text),sqlc.arg(data)::jsonb,
 'closed',now(),'cleared','Task reached a terminal state: failed',sqlc.narg(owner_bot_id));

-- name: PriorRecoveryDecisions :many
WITH audited AS (
 SELECT a.value->>'questionId' AS question_id FROM audit_log a
 WHERE sqlc.arg(cause)::text='problem:task-recovery:'||sqlc.arg(task_id)::text||':delivery-nonconvergence'
  AND a.target='task:'||sqlc.arg(task_id)::text AND a.field='delivery-closed-decision'
  AND a.value->>'change'=sqlc.arg(change)::text
)
SELECT sqlc.embed(q) FROM question q
WHERE q.kind='operator_decision' AND q.tombstoned_at IS NULL
 AND (
   (recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)=sqlc.arg(task_id)::text
    AND (q.cause=sqlc.arg(cause)::text OR q.id=sqlc.narg(question_id)::text
      OR q.data->>'problemId'=sqlc.arg(problem_id)::text
      OR EXISTS (SELECT FROM problem prior WHERE prior.id=q.data->>'problemId' AND prior.cause=sqlc.arg(cause)::text)
      OR (sqlc.arg(legacy_closed)::bool AND q.state='answered' AND q.asked_by='fleet'
        AND (q.data->'closedChange'->>'change'=sqlc.arg(change)::text OR (
          strpos(q.text,sqlc.arg(change)::text)>0 AND (
            strpos(lower(q.text),'closed this published change without a merge')>0 OR strpos(lower(q.text),'closed without merge')>0
          ))))))
   OR (q.id IN (SELECT question_id FROM audited)
    AND coalesce(recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data),
                sqlc.arg(task_id)::text)=sqlc.arg(task_id)::text)
 )
ORDER BY q.seq DESC;

-- name: SpecificTaskRecoveryDecisions :many
SELECT q.* FROM question q
WHERE q.state='open' AND q.tombstoned_at IS NULL
 AND q.kind IN ('agent_question','operator_decision','acceptance')
 AND recovery_question_owner(q.project_id,q.task_id,q.execution_id,q.session_id,q.id,q.data)=sqlc.arg(task_id)::text
 AND (q.data ?| ARRAY['blocker','deliveryAuthority','deliveryPremise','closedChange','reviewConvergence','productChoice','siteAccessKeys']
      OR (q.id IS DISTINCT FROM sqlc.narg(question_id)::text
          AND coalesce(q.data->>'problemId','')='' AND q.class IN ('owner_decision','bot_decision')))
ORDER BY q.seq;
