package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The Problems watchdog reads a task row with FOR SHARE NOWAIT (TaskStateShareNowait, deliveryRecoveryTaskFence) and
// treats a row another transaction holds as busy: while a cancellation holds the row, and after it commits, neither
// escalateCriticalProblem nor reconcileUnavailableReaders recreates the delivery card or raises a grouped alert; a busy
// live task does not close an existing reader-watch alert (steps 2a and 2a-ii of the deleted
// TestCancelledTaskRetiresDeliveryRecoveryDecisions).
func TestProblemsWatchdogTreatsLockedTaskAsBusy(t *testing.T) {
	e := openTestCoordinator(t, false)
	head := strings.Repeat("a", 40)
	targetOf := func(taskID, sid, run, num string) deliveryRecoveryTarget {
		return deliveryRecoveryTarget{
			ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/delivery"},
			worker: db.DeliveryCIWorkersRow{
				TaskID: &taskID, SessionID: &sid, ExecutionID: run, ProjectID: ptr("specq"),
				Number: num, Branch: "fleet/" + sid, BaseBranch: "main",
			},
		}
	}
	orphanTaskID, orphanSID, orphanRun := newID(), newID(), newID()
	lifecycleTask(t, e, orphanTaskID, orphanSID, orphanRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", orphanTaskID)
	orphanTarget := targetOf(orphanTaskID, orphanSID, orphanRun, "44")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, orphanTaskID)
		if err != nil {
			return err
		}
		return legacyDeliveryCancelCard(q, task, orphanTarget, head, deliveryRoute, "No eligible route")
	}); err != nil {
		t.Fatal(err)
	}
	var orphanProblemID, orphanCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(orphanTaskID, deliveryRecoveryCause)).Scan(&orphanProblemID, &orphanCardID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, orphanCardID)

	// 2a. Watchdog straddling cancellation: while a concurrent transaction locks the task row (in-flight cancel)
	// and after it commits state='cancelled', neither escalateCriticalProblem nor reconcileUnavailableReaders
	// may recreate the card or emit a grouped reader-watch alert.
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='stopped-duty-bot', opened_at=now()-interval '2 hours' WHERE id=$1`, orphanProblemID)
	var staleProblem db.Problem
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) (err error) {
		staleProblem, err = q.db().ProblemGet(q.ctx(), orphanProblemID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var groupedBefore, readerWatchBefore int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT count(*) FROM question WHERE state='open' AND task_id IS NULL),
		(SELECT count(*) FROM problem WHERE state='open' AND source='reader-watch')`).
		Scan(&groupedBefore, &readerWatchBefore); err != nil {
		t.Fatal(err)
	}
	assertWatchdogQuiet := func(phase string) {
		t.Helper()
		var orphanOpenQuestions, groupedAfter, readerWatchAfter int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM question WHERE task_id=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE state='open' AND task_id IS NULL),
			(SELECT count(*) FROM problem WHERE state='open' AND source='reader-watch')`, orphanTaskID).
			Scan(&orphanOpenQuestions, &groupedAfter, &readerWatchAfter); err != nil ||
			orphanOpenQuestions != 0 || groupedAfter != groupedBefore || readerWatchAfter != readerWatchBefore {
			t.Fatalf("%s: recreated card or grouped alert on cancelled task: taskOpen=%d grouped=%d->%d readerWatch=%d->%d err=%v",
				phase, orphanOpenQuestions, groupedBefore, groupedAfter, readerWatchBefore, readerWatchAfter, err)
		}
	}
	tx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.ctx, `SELECT 1 FROM task WHERE id=$1 FOR UPDATE`, orphanTaskID); err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
		if _, err := reconcileUnavailableReaders(q, time.Now()); err != nil {
			return err
		}
		return escalateCriticalProblem(q, staleProblem)
	}); err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatalf("watchdog under concurrent task lock: %v", err)
	}
	// Check immediately after the locked pass, before cancellation commits or any later cleanup pass runs.
	assertWatchdogQuiet("under concurrent task lock")
	if _, err := tx.Exec(e.ctx, `UPDATE task SET state='cancelled' WHERE id=$1`, orphanTaskID); err != nil {
		_ = tx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, func(q *Request) error {
		return escalateCriticalProblem(q, staleProblem)
	}); err != nil {
		t.Fatalf("escalateCriticalProblem after task cancelled: %v", err)
	}
	assertWatchdogQuiet("after cancellation commit")
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	assertWatchdogQuiet("after problemsWatch")

	// 2a-ii. Busy active task must not cause reconcileUnavailableReaders to close an existing reader-watch alert.
	busyID, busySID, busyRun := newID(), newID(), newID()
	lifecycleTask(t, e, busyID, busySID, busyRun, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id='specq' WHERE id=$1", busyID)
	busyTarget := targetOf(busyID, busySID, busyRun, "47")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		task, err := taskLoad(q, busyID)
		if err != nil {
			return err
		}
		return legacyDeliveryCancelCard(q, task, busyTarget, head, deliveryRoute, "No eligible route")
	}); err != nil {
		t.Fatal(err)
	}
	var busyProblemID, busyCardID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(busyID, deliveryRecoveryCause)).Scan(&busyProblemID, &busyCardID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, busyCardID)
	lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id='stopped-duty-bot', opened_at=now()-interval '2 hours' WHERE id=$1`, busyProblemID)
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		t.Fatal(err)
	}
	var alertID, alertQuestionID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, coalesce(question_id,'') FROM problem WHERE cause='problem:reader-unavailable:stopped' AND state='open'`).
		Scan(&alertID, &alertQuestionID); err != nil || alertQuestionID != "" {
		t.Fatalf("expected open reader-watch Problem with no owner question (D4): id=%q q=%q err=%v", alertID, alertQuestionID, err)
	}
	busyTx, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := busyTx.Exec(e.ctx, `SELECT 1 FROM task WHERE id=$1 FOR UPDATE`, busyID); err != nil {
		_ = busyTx.Rollback(e.ctx)
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{"problems:watch"}, problemsWatch); err != nil {
		_ = busyTx.Rollback(e.ctx)
		t.Fatal(err)
	}
	_ = busyTx.Rollback(e.ctx)
	var alertState string
	var deferredOpenQuestions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM problem WHERE id=$1),
		(SELECT count(*) FROM question WHERE state='open' AND task_id IS NULL AND data->>'problemId'=$1)`, alertID).
		Scan(&alertState, &deferredOpenQuestions); err != nil || alertState != "open" || deferredOpenQuestions != 0 {
		t.Fatalf("deferred reader-watch alert closed or escalated while task locked: state=%q openQ=%d err=%v", alertState, deferredOpenQuestions, err)
	}

}

func legacyDeliveryCancelCard(q *Request, task db.Task, target deliveryRecoveryTarget, head string, code deliveryRecoveryCode, reason string) error {
	if err := deliveryRecoveryProblem(q, task, target, head, code, reason); err != nil {
		return err
	}
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(task.ID, deliveryRecoveryCause))
	if err != nil {
		return err
	}
	_, err = createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: p.Text, AskedBy: ptr("fleet"),
		TaskID: task.ID, ProjectID: deref(task.ProjectID), DirectToOwner: true,
		Options: jsonBytes([]string{closedChangeCancel}),
		Data:    jsonBytes(workStallDecision{ProblemID: p.ID, Escalation: "authority", Actions: []string{closedActionCancel}}),
	}, ownerEmail(q))
	return err
}
