package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// startReplanForDeadline seeds two failed review rounds and runs the task wake
// until the replan execution is admitted. It answers the task and its plan.
func startReplanForDeadline(t *testing.T, e *testCoordEnv) (string, reviewReplan) {
	t.Helper()
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	return admitReplanForDeadline(t, e)
}

func admitReplanForDeadline(t *testing.T, e *testCoordEnv) (string, reviewReplan) {
	t.Helper()
	taskID, writer, executionID := seedWriterTask(t, e, "Narrow the delivery work",
		"Expected outcome:\nReturn a delivery receipt.\n\nAcceptance checks:\nRead task status.")
	now := time.Now().UTC()
	for i := range 2 {
		head := strings.Repeat("a", 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F1 [brief-design] docs/contracts/task-lifecycle.md#delivery-and-proof-states: The premise needs a design.\n")
	}
	status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	if got := replanDeadlineStep(t, e, taskID, time.Now().UTC()); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	return taskID, replanDeadlinePlan(t, e, taskID)
}

func replanDeadlineStep(t *testing.T, e *testCoordEnv, taskID string, now time.Time) string {
	t.Helper()
	var result string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		var err error
		result, _, err = decideTaskAction(q, now, db.TaskWake{SourceID: taskID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

func replanDeadlinePlan(t *testing.T, e *testCoordEnv, taskID string) reviewReplan {
	t.Helper()
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, r, err := reviewReplanLoad(q, taskID)
		plan = r
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if plan.ExecutionID == "" {
		t.Fatalf("replan did not admit an execution: %+v", plan)
	}
	return plan
}

func replanOwnerCards(t *testing.T, e *testCoordEnv, taskID string) int {
	t.Helper()
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question
		WHERE task_id=$1 AND state='open' AND data ? 'reviewConvergence'`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReviewReplanAccountWaitHonorsPreparingDeadline(t *testing.T) {
	t.Run("replan account locked", func(t *testing.T) { testReviewReplanAccountWait(t, false, false, false) })
	t.Run("earlier start shares locked account", func(t *testing.T) { testReviewReplanAccountWait(t, true, false, false) })
	t.Run("replan expires while earlier start waits", func(t *testing.T) { testReviewReplanAccountWait(t, true, false, true) })
	t.Run("later start uses another locked account", func(t *testing.T) { testReviewReplanAccountWait(t, false, true, false) })
}

func testReviewReplanAccountWait(t *testing.T, earlier, later, cancelWhileWaiting bool) {
	t.Helper()
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	const host = "replan-account-deadline-host"
	const account = "invented-deadline-account"
	e.registerHost(t, host)
	lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)

	place := func(run, session, binding string) string {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,
			data=data || jsonb_build_object('effectiveAccount',$3::jsonb) WHERE id=$1`,
			run, host, jsonBytes(resolvedAccount{AccountID: binding, Holder: testOwnerEmail}))
		command := newID()
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
			VALUES($1,$2,$3,$4,'start','pending',false,'{"payload":{}}')`, command, run, session, host)
		return command
	}
	placeTaskless := func(binding string) string {
		t.Helper()
		session, run := newID(), newID()
		lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", session, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by)
			VALUES($1,'agent_run','preparing','confirmed',$2,$3)`, run, session, testOwnerEmail)
		return place(run, session, binding)
	}
	if earlier {
		placeTaskless(account)
	}
	command := place(plan.ExecutionID, plan.SessionID, account)
	lockedAccount := account
	var laterCommand string
	if later {
		lockedAccount = "invented-later-account"
		lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", lockedAccount, testOwnerEmail)
		laterCommand = placeTaskless(lockedAccount)
	}

	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		_, err := q.db().AccountRowOfForUpdate(q.ctx(), lockedAccount)
		return err
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("lock account: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	lifecycleSQL(t, e, `UPDATE problem SET data=data || jsonb_build_object('startedAt',$2::timestamptz) WHERE cause=$1`,
		reviewReplanCause(taskID), deadline.Add(-recoveryWindow))
	ctx, cancel := context.WithTimeout(e.ctx, 8*time.Second)
	defer cancel()
	if cancelWhileWaiting {
		polled := make(chan error, 1)
		go func() {
			_, err := e.app.pollReadyCommands(ctx, host, nil)
			polled <- err
		}()
		waitCaptureTestBlocker(t, e, barrier.pid)
		replanDeadlineStep(t, e, taskID, deadline.Add(time.Second))
		var reason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question
			WHERE task_id=$1 AND state='open' AND data ? 'reviewConvergence'`, taskID).Scan(&reason); err != nil ||
			!strings.Contains(reason, "account row lock") || !strings.Contains(reason, account) {
			t.Fatalf("timeout omitted the account before the poll reached the replan: %q (%v)", reason, err)
		}
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
		}
		if err := <-polled; err != nil {
			t.Fatal(err)
		}
		var handedOut bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", command).Scan(&handedOut); err != nil || handedOut {
			t.Fatalf("cancelled replan handed out = %v (%v)", handedOut, err)
		}
		return
	}
	if !later {
		// The lock stays held until the poll commits the timeout evidence.
		if commands, err := e.app.pollReadyCommands(ctx, host, nil); err != nil || len(commands) != 0 {
			t.Fatalf("locked account poll returned %d commands (%v)", len(commands), err)
		}
		<-time.After(time.Until(deadline))
		var detail string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`,
			plan.ExecutionID).Scan(&detail); err != nil || !strings.Contains(detail, account) {
			t.Fatalf("replan omitted the account lock detail: %q (%v)", detail, err)
		}
	} else {
		commands, err := e.app.pollReadyCommands(ctx, host, nil)
		if err != nil || len(commands) != 1 || commands[0].ExecutionId() != plan.ExecutionID || !time.Now().Before(deadline) {
			t.Fatalf("poll did not deliver the replan before waiting on the later start: %d commands (%v)", len(commands), err)
		}
		var handedOut bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", laterCommand).Scan(&handedOut); err != nil || handedOut {
			t.Fatalf("later start handed out in the replan poll = %v (%v)", handedOut, err)
		}
	}
	barrier.commit()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if !later {
		if _, err := e.app.pollReadyCommands(ctx, host, nil); err != nil {
			t.Fatal(err)
		}
	}
	var handedOut bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", command).Scan(&handedOut); err != nil || handedOut != later {
		t.Fatalf("replan handed out = %v, want %v (%v)", handedOut, later, err)
	}
}

func TestReviewReplanBatchHandsOutTwoStartsAfterAccountUnlock(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "replan-account-batch-host"
	const account = "invented-shared-replan-account"
	e.registerHost(t, host)
	lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	var runs []string
	for range 2 {
		_, plan := admitReplanForDeadline(t, e)
		lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,
			data=data || jsonb_build_object('effectiveAccount',$3::jsonb) WHERE id=$1`,
			plan.ExecutionID, host, jsonBytes(resolvedAccount{AccountID: account, Holder: testOwnerEmail}))
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
			VALUES($1,$2,$3,$4,'start','pending',false,'{"payload":{}}')`, newID(), plan.ExecutionID, plan.SessionID, host)
		runs = append(runs, plan.ExecutionID)
	}
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		_, err := q.db().AccountRowOfForUpdate(q.ctx(), account)
		return err
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("lock account: %v", err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 8*time.Second)
	defer cancel()
	polled := make(chan error, 1)
	go func() {
		commands, err := e.app.pollReadyCommands(ctx, host, nil)
		if err == nil && (len(commands) != 2 || commands[0].ExecutionId() != runs[0] || commands[1].ExecutionId() != runs[1]) {
			err = fmt.Errorf("poll returned %d commands, want both replan starts in order", len(commands))
		}
		polled <- err
	}()
	waitCaptureTestBlocker(t, e, barrier.pid)
	barrier.commit()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-polled; err != nil {
		t.Fatal(err)
	}
}

// P-2568: a replan run that never left preparing kept its unowned Problem
// working for hours. At the replan limit it now goes to the owner at once.
func TestReviewReplanPreparingAtLimitGoesToOwner(t *testing.T) {
	t.Run("unplaced", func(t *testing.T) { testReviewReplanPreparingAtLimit(t, false, false) })
	t.Run("pending start", func(t *testing.T) { testReviewReplanPreparingAtLimit(t, true, false) })
	t.Run("handed out", func(t *testing.T) { testReviewReplanPreparingAtLimit(t, true, true) })
}

func testReviewReplanPreparingAtLimit(t *testing.T, placed, handedOut bool) {
	t.Helper()
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	const lockedAccount = "invented-busy-account"
	if placed {
		host := "replan-prep-host"
		e.registerHost(t, host)
		lifecycleSQL(t, e, `UPDATE execution SET state='preparing', host_id=$2, data=data-'stopRequested' WHERE id=$1`, plan.ExecutionID, host)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
			VALUES($1,$2,$3,$4,'start','pending',$5,'{}')`, newID(), plan.ExecutionID, plan.SessionID, host, handedOut)
	}
	limit := plan.StartedAt.Add(recoveryWindow)
	if got := replanDeadlineStep(t, e, taskID, limit.Add(-time.Minute)); got != "" {
		t.Fatalf("before the limit = %q", got)
	}
	// The old coordinator settled the wake after requesting the stop.
	wakeID := "task:" + taskID
	lifecycleSQL(t, e, `UPDATE problem SET data=data||'{"timedOut":true}'::jsonb WHERE cause=$1`, reviewReplanCause(taskID))
	lifecycleSQL(t, e, `UPDATE task_wake SET disposition='review replan timed out, awaiting stop' WHERE id=$1`, wakeID)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if placed && !handedOut {
		// Commit the poll's wait reason while the deadline handler is waiting to cancel the start.
		acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
			if err := q.db().DispExecLock(q.ctx(), plan.ExecutionID); err != nil {
				return err
			}
			return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: plan.ExecutionID,
				WaitReason: ptr(accountHandoutWaitReason), WaitDetail: ptr((accountHandoutLockTimeout{lockedAccount}).Error())})
		})
		select {
		case <-acquired:
		case err := <-committed:
			t.Fatalf("lock execution: %v", err)
		}
		settled := make(chan error, 1)
		go func() {
			settled <- e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				_, _, err := decideTaskAction(q, limit.Add(time.Minute), db.TaskWake{SourceID: taskID})
				return err
			})
		}()
		waitCaptureTestBlocker(t, e, barrier.pid)
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
		}
		if err := <-settled; err != nil {
			t.Fatal(err)
		}
	} else {
		runLifecycleWake(t, e, wakeID, limit.Add(time.Minute))
	}
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards after a preparing replan expired = %d, want 1", n)
	}
	if placed && !handedOut {
		var reason string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question
			WHERE task_id=$1 AND state='open' AND data ? 'reviewConvergence'`, taskID).Scan(&reason); err != nil ||
			!strings.Contains(reason, "account row lock") || !strings.Contains(reason, lockedAccount) {
			t.Fatalf("replan owner card omitted the account lock wait: %q (%v)", reason, err)
		}
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false)
		FROM execution WHERE id=$1`, plan.ExecutionID).Scan(&state, &stop); err != nil {
		t.Fatal(err)
	}
	if handedOut && (state != "preparing" || stop) || !handedOut && (state != "cancelled" || !stop) {
		var commands string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(kind||':'||status||':'||handed_out,','),'')
			FROM command WHERE execution_id=$1`, plan.ExecutionID).Scan(&commands)
		t.Fatalf("handed_out=%v state=%s stop=%v commands=%s (%v)", handedOut, state, stop, commands, err)
	}
	if got := replanDeadlineStep(t, e, taskID, limit.Add(2*time.Minute)); got != "question" {
		t.Fatalf("after escalation the task waits on the owner card, got %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards after a second pass = %d, want 1", n)
	}
}

// An overdue running replan goes to the owner after a grace period.
func TestReviewReplanRunningGoesToOwnerAfterGrace(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, plan := startReplanForDeadline(t, e)
	host := "replan-run-host"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET state='running', host_id=$2 WHERE id=$1`, plan.ExecutionID, host)
	limit := plan.StartedAt.Add(recoveryWindow)
	if got := replanDeadlineStep(t, e, taskID, limit.Add(time.Minute)); got != "review replan timed out, awaiting completion" {
		t.Fatalf("at the limit = %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 0 {
		t.Fatalf("owner cards during the grace period = %d, want 0", n)
	}
	if got := replanDeadlineStep(t, e, taskID, limit.Add(2*time.Minute)); got != "review replan timed out, awaiting completion" {
		t.Fatalf("inside the grace period = %q", got)
	}
	if got := replanDeadlineStep(t, e, taskID, limit.Add(reviewReplanStopGrace+time.Minute)); got != "review replan timed out" {
		t.Fatalf("after the grace period = %q", got)
	}
	if n := replanOwnerCards(t, e, taskID); n != 1 {
		t.Fatalf("owner cards after the grace period = %d, want 1", n)
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false)
		FROM execution WHERE id=$1`, plan.ExecutionID).Scan(&state, &stop); err != nil || state != "running" || stop {
		t.Fatalf("replan state = %q stop requested = %v (%v)", state, stop, err)
	}
}
