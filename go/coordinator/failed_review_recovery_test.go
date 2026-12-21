package main

import (
	"strings"
	"testing"

	"fleet/coordinator/db"
)

// T-FLT-1213 item 1: Fleet's own stall escalations never block recovery; a real decision still does.
func TestStallEscalationDoesNotBlockRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, data, options string
		blocks              bool
	}{
		{"work-stall escalation", `{"escalation":"work-stall","stallEscalation":true}`, `'["Retry","Diagnose","Cancel"]'`, false},
		{"owner deadline only-you card", `{"escalation":"only-you"}`, `'null'`, false},
		{"owner deadline only-you card with empty options", `{"escalation":"only-you"}`, `NULL`, false},
		{"authority decision with options", `{"escalation":"authority"}`, `'["Approve","Decline"]'`, true},
		{"decision without escalation key", `{}`, `'["Approve"]'`, true},
		{"closed-change decision", `{"escalation":"only-you","closedChange":{}}`, `'["Retry"]'`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, session, run, problem, question := newID(), newID(), newID(), newID(), newID()
			lifecycleTask(t, e, task, session, run, "succeeded")
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,text,options,asked_by,state,data,class)
				VALUES($1,'operator_decision',$2,'q',`+tc.options+`::jsonb,'fleet','open',$3::jsonb,'only-you')`, question, task, tc.data)
			lifecycleSQL(t, e, `INSERT INTO problem(id,source,cause,state,text,question_id,data)
				VALUES($1,'task-recovery',$2,'open','p',$3,$4::jsonb)`, problem, "c:"+problem, question, `{"taskId":"`+task+`"}`)
			var refused string
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				tk, err := taskLoad(q, task)
				if err != nil {
					return err
				}
				latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task})
				if err != nil {
					return err
				}
				if err := recoveryControlReadyFor(q, tk, latest, prCIRecovery, "retry", false, false, ""); err != nil {
					refused = err.Error()
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(refused, "human decision is pending"); got != tc.blocks {
				t.Fatalf("blocked by decision = %v (refusal %q), want %v", got, refused, tc.blocks)
			}
		})
	}
}

// T-FLT-1213 item 2: a failed review of the draft's head names its artifact for the writer's fix turn, and the
// stuck-task query lists the task until that fix turn is recorded.
func TestFailedReviewRoutesToWriter(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	review, reviewSession, artifact := newID(), newID(), newID()
	const head = "0123456789abcdef0123456789abcdef01234567"
	lifecycleSQL(t, e, `INSERT INTO session(id,directed_by) VALUES($1,$2)`, reviewSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,review_task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '60 seconds',now())`, review, task, reviewSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,artifact_id,delivered_at,attempts,next_attempt_at,review_head,verdict,verdict_summary)
		VALUES($1,'delivered',$2,now(),0,now(),$3,'fail','Fail: F1 breaks the acceptance')`, review, artifact, head)
	storeReviewArtifact(t, e, task, review, artifact)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, task, awaitingDeliveryProof)
	lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,proof,verification_key,stage_since)
		VALUES($1,$2::jsonb,'k',now())`, task, `{"headSha":"`+head+`","stage":"pr-open"}`)
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		row, err := q.db().TaskFailedDraftReview(q.ctx(), db.TaskFailedDraftReviewParams{TaskID: task, Head: head})
		if err != nil {
			return err
		}
		if row.ArtifactID != artifact || !strings.Contains(failedReviewFixText(row.ArtifactID, row.Summary), artifact) {
			t.Fatalf("failed review = %+v", row)
		}
		stuck, err := q.db().TasksStuckOnFailedReview(q.ctx(), 50)
		if err != nil {
			return err
		}
		if len(stuck) != 1 || stuck[0].TaskID != task {
			t.Fatalf("stuck tasks = %+v, want only %s", stuck, task)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A recovery turn admitted for this report removes the task from the stuck list.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "task:"+task, "delivery-recovery-admission", nil, deliveryRecoveryAdmission{FailedReview: artifact}, auditExtra{})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		if stuck, err := q.db().TasksStuckOnFailedReview(q.ctx(), 50); err != nil || len(stuck) != 0 {
			t.Fatalf("after the fix turn: %+v, %v", stuck, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A later Pass on the same head clears the Fail.
	later, laterSession := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)`, laterSession, task, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now(),now())`, later, task, laterSession, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id,status,artifact_id,delivered_at,attempts,next_attempt_at,review_head,verdict)
		VALUES($1,'delivered',$2,now()+interval '1 second',0,now(),$3,'pass')`, later, newID(), head)
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		stuck, err := q.db().TasksStuckOnFailedReview(q.ctx(), 50)
		if err != nil || len(stuck) != 0 {
			t.Fatalf("after a later Pass: %+v, %v", stuck, err)
		}
		if id, _, err := failedReviewForHead(q, task, head); err != nil || id != "" {
			t.Fatalf("failed review after a Pass = %q, %v", id, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func storeReviewArtifact(t *testing.T, e *testCoordEnv, task, run, id string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO artifact (id,task_id,execution_id,scope,content_hash,size,media_type,name,state,role)
		VALUES ($1,$2,$3,'prod',$4,6,'text/markdown','review-reply.md','stored','original')`, id, task, run, sha256hex([]byte(id)))
}

// T-FLT-1213 item 3: a writer's decision request becomes a question for the task's managing bot.
func TestWriterDecisionRequestBecomesQuestion(t *testing.T) {
	text, ok := writerDecisionRequest("Pushed the fix.\n- Decision needed: fix the flaky wait here, or split it?\n")
	if !ok || text != "fix the flaky wait here, or split it?" {
		t.Fatalf("request = %q, %v", text, ok)
	}
	if _, ok := writerDecisionRequest("No decision is needed."); ok {
		t.Fatal("plain prose is not a request")
	}
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	summary := "Decision needed: fix here or split?"
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return recordWriterDecision(q, run, task, "", &summary)
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open' AND request_id=$2`,
		task, "writer-decision:"+run).Scan(&n); err != nil || n != 1 {
		t.Fatalf("questions = %d, %v", n, err)
	}
}
