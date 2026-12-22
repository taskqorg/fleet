package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5/pgconn"
)

// A detached review whose wait for its report expires holds the requesting task's row until it commits, so a review
// replan cannot apply to the task in between: another session's FOR UPDATE NOWAIT gets 55P03 (lock_not_available).
func TestReviewResultExpiryHoldsTaskRow(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, run = "review-host", "expired-review"
	hostAuth := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	var task contract.TaskCreateReply
	e.opInto(t, "task_create", doc{"title": "Review result fixture", "projectId": "hello-world"}, e.ownerHeaders(), &task)
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,task_id) VALUES ('requester','hello-world',$1)`, task.Id)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,session_id,project_id,task_id,host_id)
		VALUES ('requesting-run','agent_run','running','requester','hello-world',$1,$2)`, task.Id, host)
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,created_by_session_id,created_by_execution_id,payload)
		VALUES ($1,'hello-world','requester','requesting-run',$2)`, run+"-session",
		jsonBytes(doc{"preset": "review", "role": "reviewer", "access": "read", "branch": false}))
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,session_id,project_id,host_id,harness,started_at)
		VALUES ($1,'agent_run','running','confirmed',$2,'hello-world',$3,'codex',now())`, run, run+"-session", host)
	lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,session_id,project_id,host_id,kind,status)
		VALUES ($1,$2,$3,'hello-world',$4,'start','started')`, run+"-start", run, run+"-session", host)
	replayLaunchReceipt(t, e, hostAuth, host, run+"-start", run, contract.ReceiptStatusCompleted, "")
	lifecycleSQL(t, e, `INSERT INTO artifact
		(id,project_id,scope,content_hash,size,media_type,name,execution_id,required,role,state)
		VALUES ($1,'hello-world','prod',$2,12,'text/markdown','code-review-example.md',$3,false,'original','pending')`,
		newID(), strings.Repeat("a", 64), run)
	err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := reviewResultStep(q, time.Now().Add(31*time.Minute), &kitClaim{Key: run}); err != nil {
			return err
		}
		_, err := e.ownerStore.pool.Exec(e.ctx, `SELECT 1 FROM task WHERE id=$1 FOR UPDATE NOWAIT`, task.Id)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			return fmt.Errorf("expiry must hold the task row against replan application, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
