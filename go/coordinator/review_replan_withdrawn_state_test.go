package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestReviewReplanWithdrawnWakeRemainsSettled(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, plan := startReplanForDeadline(t, e)
	if got := replanDeadlineStep(t, e, task, plan.StartedAt.Add(recoveryWindow+time.Minute)); got != "review replan timed out" {
		t.Fatalf("fixture escalation: %q", got)
	}
	var question string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT question_id FROM problem
		WHERE cause=$1 AND state='open'`, reviewReplanCause(task)).Scan(&question); err != nil {
		t.Fatal(err)
	}
	// A confirmed terminal run can arrive after escalation. The existing audit
	// rule would consider a succeeded latest run without an open question.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now()
		WHERE id=$1`, plan.ExecutionID)
	e.opInto(t, "questions_withdraw", doc{"ids": []string{question}, "reason": "The owner withdrew this replan choice."}, e.ownerHeaders(), &doc{})
	runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))

	readDisposition := func() *string {
		t.Helper()
		var disposition *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition FROM task_wake
			WHERE id='task:'||$1`, task).Scan(&disposition); err != nil {
			t.Fatal(err)
		}
		return disposition
	}
	before := readDisposition()
	if deref(before) != reviewReplanDecisionWithdrawnPrefix+question {
		t.Fatalf("withdrawal wake disposition = %q", deref(before))
	}
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": task}, e.ownerHeaders(), &detail)
	action := detail.NextAction
	if detail.State != "waiting" || action == nil || action.Kind != contract.TaskNextActionKindReconcile ||
		action.Owner != testOwnerEmail || !strings.HasPrefix(action.Reference, "P-") ||
		!strings.Contains(action.ReleaseCondition, "withdrawn decision") || action.NextAttemptAt != nil {
		t.Fatalf("expected a blocked task with concrete owner guidance, task=%s action=%+v", detail.State, action)
	}

	// Keep a control task eligible for the ordinary missed-result audit.
	other := newID()
	lifecycleTask(t, e, other, newID(), newID(), "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, other, awaitingResult)
	lifecycleSQL(t, e, `DELETE FROM task_wake WHERE id='task:'||$1`, other)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if got := readDisposition(); deref(got) != *before {
		t.Fatalf("audit changed the settled withdrawn decision: before=%q after=%q", *before, deref(got))
	}
	var otherPending bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM task_wake
		WHERE id='task:'||$1 AND disposition IS NULL)`, other).Scan(&otherPending); err != nil || !otherPending {
		t.Fatalf("ordinary task lost its audit wake: pending=%v err=%v", otherPending, err)
	}

	// An independently scheduled task event still reaches the reducer.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return wakeTask(q, task)
	}); err != nil {
		t.Fatal(err)
	}
	if got := readDisposition(); got != nil {
		t.Fatalf("new event did not re-arm the task: %q", *got)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))
	if got := readDisposition(); deref(got) != *before {
		t.Fatalf("unchanged decision did not settle again after a new event: %q", deref(got))
	}

	// Model a changed authoritative link with no delivered edge notification.
	// The previous settled disposition must not suppress repairing this wake.
	changed := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,state,data)
		SELECT $1,kind,project_id,task_id,text,state,data FROM question WHERE id=$2`, changed, question)
	lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE cause=$1`, reviewReplanCause(task), changed)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if got := readDisposition(); got != nil {
		t.Fatalf("prior settled disposition suppressed the changed decision: %q", *got)
	}
	runLifecycleWake(t, e, "task:"+task, time.Now().UTC().Add(time.Second))
	if got := readDisposition(); deref(got) != reviewReplanDecisionWithdrawnPrefix+changed {
		t.Fatalf("changed decision settled against the wrong question: %q", deref(got))
	}
}

func TestReviewReplanDoesNotAwaitWithdrawnOwnerQuestion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause bool
	}{
		{name: "withdrawn active replan"},
		{name: "intentional operator pause", pause: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			taskID, plan := startReplanForDeadline(t, e)
			if got := replanDeadlineStep(t, e, taskID, plan.StartedAt.Add(recoveryWindow+time.Minute)); got != "review replan timed out" {
				t.Fatalf("fixture did not escalate the replan: %q", got)
			}
			var questionID, originalOutcome string
			var started int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, t.expected_outcome,
				(SELECT count(*) FROM execution WHERE task_id=t.id AND kind='agent_run')
				FROM question q JOIN task t ON t.id=q.task_id
				JOIN problem p ON p.question_id=q.id AND p.cause=$2
				WHERE t.id=$1 AND q.state='open' AND q.data ? 'reviewConvergence'`,
				taskID, reviewReplanCause(taskID)).Scan(&questionID, &originalOutcome, &started); err != nil {
				t.Fatal(err)
			}
			if tc.pause {
				var detail contract.TaskDetail
				e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, e.ownerHeaders(), &detail)
				if detail.State != "paused" {
					t.Fatalf("pause returned %q", detail.State)
				}
			}
			var withdrawal contract.QuestionsWithdrawReply
			e.opInto(t, "questions_withdraw", doc{"ids": []string{questionID}, "reason": "The owner rejected the proposed scope choices."}, e.ownerHeaders(), &withdrawal)
			if len(withdrawal.Withdrawn) != 1 || withdrawal.Withdrawn[0] != questionID {
				t.Fatalf("withdrawal = %+v", withdrawal)
			}

			runLifecycleWake(t, e, "task:"+taskID, time.Now().UTC().Add(time.Second))
			var state, disposition, questionState, outcome string
			var openOwnerCards, after int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state::text, coalesce(w.disposition,''), q.state::text, t.expected_outcome,
				(SELECT count(*) FROM question WHERE task_id=t.id AND state='open' AND data ? 'reviewConvergence'),
				(SELECT count(*) FROM execution WHERE task_id=t.id AND kind='agent_run')
				FROM task t JOIN question q ON q.id=$2 JOIN task_wake w ON w.id='task:'||t.id WHERE t.id=$1`,
				taskID, questionID).Scan(&state, &disposition, &questionState, &outcome, &openOwnerCards, &after); err != nil {
				t.Fatal(err)
			}
			if questionState != "withdrawn" || outcome != originalOutcome {
				t.Fatalf("withdrawal wrote question state %q or changed the approved task outcome", questionState)
			}
			if tc.pause {
				if state != "paused" || disposition != "operator pause" || after != started {
					t.Fatalf("operator pause: task=%q wake=%q runs=%d, want paused/operator pause/%d", state, disposition, after, started)
				}
				return
			}
			if disposition != reviewReplanDecisionWithdrawnPrefix+questionID || openOwnerCards != 0 || after != started {
				t.Fatalf("wake=%q, open cards=%d, runs=%d (before=%d)", disposition, openOwnerCards, after, started)
			}
			var replay contract.QuestionsWithdrawReply
			e.opInto(t, "questions_withdraw", doc{"ids": []string{questionID}, "reason": "Repeated withdrawal."}, e.ownerHeaders(), &replay)
			if len(replay.Withdrawn) != 0 || len(replay.Skipped) != 1 || replay.Skipped[0].State != "withdrawn" {
				t.Fatalf("withdrawal replay = %+v", replay)
			}
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(disposition,'') FROM task_wake WHERE id='task:'||$1`,
				taskID).Scan(&got); err != nil || got != disposition {
				t.Fatalf("withdraw replay woke settled task: disposition=%q err=%v", got, err)
			}
		})
	}
}
