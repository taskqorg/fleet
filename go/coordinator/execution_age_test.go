package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

func seedPlacedRun(t *testing.T, e *testCoordEnv, handedOut bool, placedAt time.Time) (taskID, sid, run, host string) {
	t.Helper()
	host = "age-host-" + newID()[:8]
	e.registerHost(t, host)
	taskID, sid, run = seedPlacedRunOnHost(t, e, host, handedOut, placedAt)
	return
}

func seedPlacedRunOnHost(t *testing.T, e *testCoordEnv, host string, handedOut bool, placedAt time.Time) (taskID, sid, run string) {
	t.Helper()
	taskID, sid, run = newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, run, "preparing")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, started_at=NULL WHERE id=$1`, run, host)
	status := "pending"
	if handedOut {
		status = "accepted"
	}
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
		VALUES($1,$2,$3,$4,'start',$5::command_status,$6,'{}')`, newID(), run, sid, host, status, handedOut)
	lifecycleSQL(t, e, `UPDATE command SET updated_at=$2 WHERE execution_id=$1`, run, placedAt)
	lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('handoffPlacedAt',$2::bigint) WHERE id=$1`,
		run, placedAt.UnixMilli())
	return taskID, sid, run
}

func checkExecutionHandoffExpiryHonorsConcurrentHostHandout(t *testing.T, e *testCoordEnv) {
	sinceDeploy(t)
	now := time.Now().UTC()
	_, _, run, _ := seedPlacedRun(t, e, false, now.Add(-20*time.Minute))
	var commandID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM command WHERE execution_id=$1 AND kind='start'", run).Scan(&commandID); err != nil {
		t.Fatal(err)
	}
	// A host marks handout under the execution row lock before returning its response.
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		if err := q.db().DispExecLock(q.ctx(), run); err != nil {
			return err
		}
		return q.db().CommandHandOut(q.ctx(), commandID)
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("host handout did not hold the execution: %v", err)
	}
	audit := make(chan error, 1)
	go func() { audit <- auditWorkStalls(e.ctx, e.app, now) }()
	waitCaptureTestBlocker(t, e, barrier.pid)
	barrier.commit()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-audit; err != nil {
		t.Fatal(err)
	}
	var state string
	var stop bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce((data->>'stopRequested')::boolean,false)
		FROM execution WHERE id=$1`, run).Scan(&state, &stop); err != nil || state != "preparing" || stop {
		t.Fatalf("the host received the start: state=%q stop=%v (%v)", state, stop, err)
	}
}

func checkExecutionHandoffExpiryRereadsConcurrentBlocker(t *testing.T, e *testCoordEnv) {
	sinceDeploy(t)
	now := time.Now().UTC()
	task, sid, run, _ := seedPlacedRun(t, e, false, now.Add(-20*time.Minute))
	// The pending transition leaves the stall open after the automatic retry is refused.
	lifecycleSQL(t, e, `UPDATE session SET payload=payload||'{"pendingTransition":{}}' WHERE id=$1`, sid)
	var command string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM command WHERE execution_id=$1 AND kind='start'", run).Scan(&command); err != nil {
		t.Fatal(err)
	}
	reason := (&handoutAccountLock{id: "invented-stall-account"}).Error()
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		if err := q.db().DispExecLock(q.ctx(), run); err != nil {
			return err
		}
		return setStartHandoutWait(q, pollCommandView{ID: command, ExecutionID: run, Kind: "start", HandedOut: new(false)}, handoffStall, reason)
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("could not hold the poll transaction: %v", err)
	}
	audit := make(chan error, 1)
	go func() { audit <- auditWorkStalls(e.ctx, e.app, now) }()
	waitCaptureTestBlocker(t, e, barrier.pid)
	barrier.commit()
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if err := <-audit; err != nil {
		t.Fatal(err)
	}
	var observed string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'reason' FROM problem
		WHERE data->>'taskId'=$1 AND state='open' AND data->>'stallKind'='handoff'`, task).Scan(&observed); err != nil ||
		!strings.Contains(observed, reason) {
		t.Fatalf("ordinary stall omitted the committed blocker: %q (%v)", observed, err)
	}
	if card := workStallCardText(workStallEvidence{Kind: handoffStall, Reason: observed}, db.Task{Title: "Task"}, "en"); !strings.Contains(card, reason) {
		t.Fatalf("owner card omitted the committed blocker: %q", card)
	}
}

func TestExecutionAgeStallCardNamesObservedState(t *testing.T) {
	for kind, want := range map[string]string{handoffStall: "no event", silentStall: "no progress updates"} {
		text := workStallCardText(workStallEvidence{Kind: kind}, db.Task{Title: "Task"}, "en")
		if !strings.Contains(text, want) || strings.Contains(text, "failed") {
			t.Errorf("%s card text = %q", kind, text)
		}
	}
}

func TestStallCardTextNothingDeliveredAwaitingRecovery(t *testing.T) {
	code := "T-INV-1"
	task := db.Task{Code: &code, Title: "Invented task", WaitReason: ptr(awaitingRecovery)}
	for _, lang := range []string{"en", "ru"} {
		text := workStallCardText(workStallEvidence{Kind: "blocked", Blocker: nothingDelivered}, task, lang)
		for _, want := range []string{"T-INV-1 Invented task", nothingDelivered, awaitingRecovery} {
			if !strings.Contains(text, want) {
				t.Errorf("%s card text = %q, want %q", lang, text, want)
			}
		}
	}
}

func TestStallCardTextAlwaysNamesWaitReason(t *testing.T) {
	task := db.Task{Title: "Invented task", WaitReason: ptr(awaitingRecovery)}
	for _, e := range []workStallEvidence{
		{Kind: "idle"}, {Kind: "question"}, {Kind: recoveryExhaustedStall}, {Kind: deliveryProofStall}, {Kind: handoffStall, Reason: "host wait detail"}, {Kind: silentStall},
		{Kind: "blocked", Blocker: "failed"}, {Kind: "blocked", Blocker: "unknown_blocker"},
	} {
		if text := workStallCardText(e, task, "en"); !strings.Contains(text, awaitingRecovery) {
			t.Errorf("%s/%s card text = %q", e.Kind, e.Blocker, text)
		}
	}
}

func TestTelegramStallSummaryKeepsCause(t *testing.T) {
	task := db.Task{Code: ptr("T-INV-1"), Title: "Fix API. Restore delivery", WaitReason: ptr(awaitingRecovery)}
	for _, lang := range []string{"en", "ru"} {
		text := workStallCardText(workStallEvidence{Kind: "blocked", Blocker: nothingDelivered}, task, lang)
		if got := telegramCardSummary(text, true); !strings.Contains(got, awaitingRecovery) {
			t.Errorf("%s summary = %q", lang, got)
		}
	}
}

// The handoff expiry rereads what a concurrent host poll committed. Both checks share one database.
func TestExecutionHandoffExpiryUnderConcurrentPoll(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Run("a concurrent handout keeps the start", func(t *testing.T) { checkExecutionHandoffExpiryHonorsConcurrentHostHandout(t, e) })
	t.Run("a concurrent blocker reaches the stall", func(t *testing.T) { checkExecutionHandoffExpiryRereadsConcurrentBlocker(t, e) })
}
