-- The question state machine (question_states.go, docs/designs/fleet-standard.md S5).

-- name: QuestionLockState :one
SELECT state FROM question WHERE id=$1 FOR UPDATE;

-- name: QuestionOpenLive :one
-- The question can still be answered: open and not tombstoned.
SELECT EXISTS (SELECT 1 FROM question WHERE id=$1 AND state='open' AND tombstoned_at IS NULL);

-- name: QuestionAnswer :exec
UPDATE question SET state='answered',answer=sqlc.arg(answer),answered_by=sqlc.narg(answered_by),
 answered_at=CASE WHEN sqlc.arg(answered_now)::boolean THEN clock_timestamp() ELSE sqlc.narg(answered_at) END,
 data=CASE WHEN sqlc.narg(answer_data)::jsonb IS NULL THEN data ELSE coalesce(data,'{}'::jsonb)||sqlc.narg(answer_data)::jsonb END WHERE id=sqlc.arg(id);

-- name: QuestionWithdraw :exec
-- A withdrawal, with its record (reason, actor, at) when one is given.
UPDATE question SET state='withdrawn',data=CASE WHEN sqlc.narg(withdrawal)::jsonb IS NULL THEN data ELSE coalesce(data,'{}'::jsonb)||jsonb_build_object('withdrawal',sqlc.narg(withdrawal)::jsonb) END WHERE id=sqlc.arg(id);

-- name: QuestionsWithdrawOpen :many
-- Withdraws the open questions of ids; the ids withdrawn.
UPDATE question SET state='withdrawn' WHERE id=ANY(sqlc.arg(ids)::text[]) AND state='open' RETURNING id;

-- name: QuestionRowRecord :one
-- The question's row as a record keyed by column name (questionRecord: the answer checks and the answer replies).
SELECT to_jsonb(qu)::jsonb FROM question qu WHERE qu.id=$1;

-- name: QuestionExists :one
SELECT EXISTS (SELECT 1 FROM question WHERE id=$1);

-- name: QuestionRestPut :exec
-- An agent question record's fields without a column, and its project once known.
UPDATE question SET data = @data::jsonb
 || CASE WHEN state='answered' AND data ? 'answerReceipt' THEN jsonb_build_object('answerReceipt',data->'answerReceipt') ELSE '{}'::jsonb END
 || CASE WHEN state='answered' AND data ? 'reworkNote' THEN jsonb_build_object('reworkNote',data->'reworkNote') ELSE '{}'::jsonb END,
 project_id=coalesce(project_id, sqlc.narg(project_id)) WHERE id = @id;

-- name: QuestionReceiptChange :exec
-- Refresh receipt consumers without changing the question version or its record.
WITH published AS (
 INSERT INTO change (kind,id,project_id,task_id,session_id,holder,op)
 SELECT 'question',q.id,q.project_id,q.task_id,q.session_id,
  CASE WHEN NOT (q.data ? 'deliveryAuthority') AND coalesce(q.addressed_to,'') NOT LIKE 'bot:%'
   THEN nullif(q.addressed_to,'') END,'U' FROM question q
 WHERE q.id=$1 AND q.state='answered' AND q.tombstoned_at IS NULL
 RETURNING id
)
SELECT fleet_enqueue_wake('fleet_change','') WHERE EXISTS (SELECT 1 FROM published);

-- name: AgentQuestionByID :one
SELECT * FROM question WHERE id=$1 AND kind='agent_question';

-- name: AgentQuestions :many
-- Agent question rows matching optional column filters.
SELECT * FROM question WHERE kind='agent_question'
 AND (sqlc.narg(execution_id)::text IS NULL OR execution_id=sqlc.narg(execution_id)::text)
 AND (sqlc.narg(session_id)::text IS NULL OR session_id=sqlc.narg(session_id)::text)
 AND (sqlc.narg(project_id)::text IS NULL OR project_id=sqlc.narg(project_id)::text)
 AND (sqlc.narg(request_id)::text IS NULL OR request_id=sqlc.narg(request_id)::text)
 AND (sqlc.narg(state)::text IS NULL OR state::text=sqlc.narg(state)::text)
 ORDER BY seq;

-- name: QuestionForCauseRedirect :one
-- Current compatible replacement, or the receipt for a submission made through the original card.
WITH target_cause AS (
  SELECT coalesce(
    sqlc.narg(cause)::text,
    (SELECT p.cause FROM problem p WHERE p.id = sqlc.narg(problem_id)::text LIMIT 1)
  ) AS cause
)
SELECT q.* FROM question q, target_cause tc
WHERE q.tombstoned_at IS NULL AND q.id <> @exclude_id::text
  AND (q.state = 'open' OR (sqlc.arg(follow_receipt)::boolean AND q.state = 'answered'
    AND q.data->'answerReceipt'->>'sourceQuestionId' = @exclude_id::text))
  AND (
    (tc.cause IS NOT NULL AND q.cause = tc.cause)
    OR (sqlc.narg(problem_id)::text IS NOT NULL AND (
      q.data->>'problemId' = sqlc.narg(problem_id)::text
      OR q.id = (SELECT p.question_id FROM problem p WHERE p.id = sqlc.narg(problem_id)::text AND p.state = 'open')
    ))
  )
ORDER BY (q.state = 'answered') DESC, q.asked_at DESC, q.seq DESC LIMIT 1 FOR UPDATE;

-- name: QuestionAnswerReceipts :many
-- The reply request id and the reply's sessions are columns of a materialized row set: an expression of question.id
-- ('reply:'||id is not leakproof) or a subquery in a join condition cannot become an index condition under RLS, so the
-- task_wake, message and queued_message reads would scan their tables once per answered question (P-4078: 46 s on
-- 1.9k answered questions).
WITH answered AS MATERIALIZED (
 SELECT q.id, q.data, q.execution_id, 'reply:'||q.id AS reply_id,
  ARRAY['qlog:'||q.id,'qlog:'||q.id||':ru','qlog:'||q.id||':delivered',
   'qlog:'||q.id||':resend','qlog:'||q.id||':resend:ru','qlog:'||q.id||':resend:delivered',
   'qend:'||q.id,'qend:'||q.id||':delivered']::text[] AS answer_edits,
  (CASE WHEN q.session_id IS NOT NULL THEN ARRAY[q.session_id]
   ELSE ARRAY(SELECT s.id FROM session s WHERE s.task_id=q.task_id) END)::text[] AS reply_sessions
 FROM question q WHERE q.id=ANY(@ids::text[]) AND q.state='answered'
), needs_edit AS MATERIALIZED (
 SELECT DISTINCT ON (o.chat_id,o.edit_message_id)
  split_part(o.id, ':', 3) AS question_id,o.state
 FROM telegram_outbox o
 JOIN answered a ON a.id=split_part(o.id, ':', 3)
 WHERE o.id >= 'qend:qn:' AND o.id < 'qend:qo:'
   AND starts_with(o.id, 'qend:qn:') AND o.state IN ('sent','failed')
 ORDER BY o.chat_id,o.edit_message_id,o.created_at DESC,o.id DESC
), failed_needs AS (
 SELECT DISTINCT question_id FROM needs_edit WHERE state='failed'
)
SELECT question.id, (question.data->'answerReceipt')::jsonb AS receipt, coalesce(question.data->>'reworkNote','')::text AS rework_note,
 e.started_at AS delivered_at,
 (coalesce(edit.state='failed',false) OR failed_needs.question_id IS NOT NULL)::boolean AS channel_update_failed,
 (coalesce(w.disposition NOT IN ('ordinary message admitted','ordinary message recorded',
   'read by asking session','decision recorded','design selection advances implementation'),false)
  OR coalesce(qm.state IN ('failed','cancelled'),false)
  OR coalesce(e.state IN ('failed','cancelled') AND e.started_at IS NULL,false))::boolean AS delivery_ended,
 coalesce(s.title,'')::text AS recipient,
 coalesce(nullif(e.profile_id,''),nullif(origin.profile_id,''),nullif(origin.harness,''),'agent')::text AS agent,
 coalesce(CASE
  WHEN w.disposition NOT IN ('ordinary message admitted','ordinary message recorded') THEN w.disposition
  WHEN e.id IS NOT NULL THEN coalesce(nullif(e.data->>'waitDetail',''),e.wait_reason::text,
   CASE WHEN e.state IN ('failed','cancelled') THEN 'reply run ended before starting' ELSE 'host placement' END)
  WHEN w.cursor_id IS NOT NULL THEN coalesce(w.disposition,w.wait_reason,'waiting for answer read confirmation')
  WHEN qm.state IN ('failed','cancelled') THEN coalesce(nullif(qm.payload->>'error',''),'reply requires recovery')
  WHEN qm.id IS NOT NULL THEN coalesce(nullif(qm.payload->>'error',''),'earlier conversation work')
  WHEN w.id IS NOT NULL THEN coalesce(w.wait_reason,w.disposition,w.last_error,'reply scheduling')
  ELSE 'decision recorded'
 END,'delivery state unavailable')::text AS status,
 coalesce(CASE WHEN e.data->>'waitDetail'<>'' THEN e.id END,'')::text AS waiting_run
FROM answered question
LEFT JOIN task_wake w ON w.id=question.reply_id
LEFT JOIN failed_needs ON failed_needs.question_id=question.id
LEFT JOIN LATERAL (
 SELECT m.execution_id,m.session_id FROM message m WHERE m.request_id=question.reply_id AND m.source='wake' AND m.tombstoned_at IS NULL
 AND m.session_id=ANY(question.reply_sessions)
 ORDER BY m.seq LIMIT 1
) message ON true
LEFT JOIN execution e ON e.id=message.execution_id AND e.tombstoned_at IS NULL
LEFT JOIN session s ON s.id=message.session_id AND s.tombstoned_at IS NULL
LEFT JOIN execution origin ON origin.id=question.execution_id
LEFT JOIN LATERAL (
 SELECT m.id,m.state,m.payload FROM queued_message m WHERE m.request_id=question.reply_id AND m.source='wake' AND m.tombstoned_at IS NULL
 AND m.session_id=ANY(question.reply_sessions)
 ORDER BY m.seq LIMIT 1
) qm ON true
LEFT JOIN LATERAL (
 SELECT o.state FROM telegram_outbox o WHERE o.id=ANY(question.answer_edits)
 ORDER BY o.created_at DESC, o.id DESC LIMIT 1
) edit ON true;

-- name: ModelLineQuestions :many
-- Fleet's cost cards of a profile: only Fleet writes the marker modelLine into a question's data.
SELECT id, state, answer, data FROM question WHERE tombstoned_at IS NULL AND data->>'modelLine' = @profile::text ORDER BY seq;
