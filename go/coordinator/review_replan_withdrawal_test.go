package main

import (
	"testing"
	"time"

	"fleet/contract"
)

func TestReviewReplanWithdrawalDoesNotRedirectAnswer(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		sourceReplan, targetReplan bool
	}{
		{name: "replan to replan", sourceReplan: true, targetReplan: true},
		{name: "ordinary to replan", targetReplan: true},
		{name: "replan to ordinary", sourceReplan: true},
	} {
		t.Run(tc.name, func(t *testing.T) {

			e := openTestCoordinator(t, false)
			taskID, plan := startReplanForDeadline(t, e)
			if got := replanDeadlineStep(t, e, taskID, plan.StartedAt.Add(recoveryWindow+time.Minute)); got != "review replan timed out" {
				t.Fatalf("fixture did not escalate the replan: %q", got)
			}
			var current string
			var before int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.question_id,
		(SELECT count(*) FROM execution WHERE task_id=$2 AND kind='agent_run')
		FROM problem p WHERE p.cause=$1`, reviewReplanCause(taskID), taskID).Scan(&current, &before); err != nil {
				t.Fatal(err)
			}
			// Model an earlier visible card with matching typed metadata and scope,
			// but not the exact current question linked from the Problem.
			stale := newID()
			lifecycleSQL(t, e, `INSERT INTO question(id, kind, project_id, task_id, session_id, text, options, asked_by,
		addressed_to, data, state, cause) SELECT $1, kind, project_id, task_id, session_id, text, options, asked_by,
		addressed_to, CASE WHEN $3::boolean THEN data ELSE data - 'reviewConvergence' END, 'open', NULL
		FROM question WHERE id=$2`, stale, current, tc.sourceReplan)
			if !tc.targetReplan {
				lifecycleSQL(t, e, `UPDATE question SET data=data - 'reviewConvergence' WHERE id=$1`, current)
			}

			var withdrawal contract.QuestionsWithdrawReply
			e.opInto(t, "questions_withdraw", doc{"ids": []string{stale}, "reason": "The recorded current card superseded this one."}, e.ownerHeaders(), &withdrawal)
			if len(withdrawal.Withdrawn) != 1 || withdrawal.Withdrawn[0] != stale {
				t.Fatalf("stale withdrawal = %+v", withdrawal)
			}
			runLifecycleWake(t, e, "task:"+taskID, time.Now().UTC().Add(time.Second))

			var linked, currentState, staleState string
			var escalated bool
			var after int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.question_id, q_current.state::text, q_stale.state::text,
		coalesce((p.data->>'escalated')::boolean,false),
		(SELECT count(*) FROM execution WHERE task_id=$2 AND kind='agent_run')
		FROM problem p JOIN question q_current ON q_current.id=$3 JOIN question q_stale ON q_stale.id=$4
		WHERE p.cause=$1`, reviewReplanCause(taskID), taskID, current, stale).Scan(
				&linked, &currentState, &staleState, &escalated, &after); err != nil {
				t.Fatal(err)
			}
			if linked != current || currentState != "open" || staleState != "withdrawn" || !escalated || after != before {
				t.Fatalf("stale withdrawal changed current decision: link=%q exact=%q old=%q escalated=%v runs=%d before=%d",
					linked, currentState, staleState, escalated, after, before)
			}

			code, body := e.callJSON(t, "POST", "/api/ops/questions_answer", doc{
				"questionId": stale, "answer": reviewConvergenceCancel,
			}, e.ownerHeaders())
			if code != 409 {
				t.Fatalf("withdrawn decision redirected to another card: HTTP %d: %v", code, body)
			}
			var taskState string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state::text, q.state::text FROM task t
		JOIN question q ON q.id=$2 WHERE t.id=$1`, taskID, current).Scan(&taskState, &currentState); err != nil {
				t.Fatal(err)
			}
			if currentState != "open" || taskState != "waiting" {
				t.Fatalf("stale answer changed current card or task: card=%q task=%q", currentState, taskState)
			}
			if !tc.targetReplan {
				return
			}
			var answered contract.QuestionRow
			e.opInto(t, "questions_answer", doc{"questionId": current, "answer": reviewConvergenceCancel}, e.ownerHeaders(), &answered)
			if answered.Id != current || answered.State != "answered" || deref(answered.Answer) != reviewConvergenceCancel {
				t.Fatalf("a direct answer to the current replan card did not succeed: %+v", answered)
			}
		})
	}
}
