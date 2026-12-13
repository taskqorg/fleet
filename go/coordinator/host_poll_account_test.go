package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func bindStartAccount(t *testing.T, e *testCoordEnv, run, account string) {
	t.Helper()
	lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('effectiveAccount',$2::jsonb) WHERE id=$1`,
		run, jsonBytes(resolvedAccount{AccountID: account, Holder: testOwnerEmail}))
	lifecycleSQL(t, e, `UPDATE command SET payload='{"payload":{}}' WHERE execution_id=$1 AND kind='start'`, run)
}

func holdStartAccount(t *testing.T, e *testCoordEnv, account string) func() {
	t.Helper()
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		_, err := q.db().AccountRowOfForUpdate(q.ctx(), account)
		return err
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("lock account: %v", err)
	}
	return func() {
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
		}
	}
}

func placeTasklessStart(t *testing.T, e *testCoordEnv, host, account string) string {
	t.Helper()
	sid, run := newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", sid, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,host_id)
		VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4)`, run, sid, testOwnerEmail, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
		VALUES($1,$2,$3,$4,'start','pending',false,'{}')`, newID(), run, sid, host)
	bindStartAccount(t, e, run, account)
	return run
}

func TestStartHandoutRetriesAccountContention(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now()
	account := newID()
	lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)
	const host = "task-start"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	task, _, run := seedPlacedRunOnHost(t, e, host, false, now)
	bindStartAccount(t, e, run, account)
	var competitors [4]string
	for i := range competitors {
		otherHost := "taskless-" + newID()[:8]
		e.registerHost(t, otherHost)
		placeTasklessStart(t, e, otherHost, account)
		competitors[i] = otherHost
	}
	finishLock := holdStartAccount(t, e, account)
	unlockAt := time.Now().Add(2 * time.Second)
	for _, otherHost := range competitors {
		locked, retry, err := e.app.pollReadyCommands(e.ctx, otherHost, nil)
		if err != nil || !retry || len(locked) != 0 {
			t.Fatalf("competing starts during the lock: %d commands, retry=%v, err=%v", len(locked), retry, err)
		}
	}

	// Use the actual long poll. No command write or heartbeat should be needed to wake this start.
	reply := make(chan struct {
		code int
		body map[string]any
	}, 1)
	go func() {
		code, body := e.callJSON(t, "POST", "/api/hosts/poll?wait=7s", doc{"hostId": host, "platform": "win32"}, headers)
		reply <- struct {
			code int
			body map[string]any
		}{code, body}
	}()

	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var detail *string
		if err := e.ownerStore.pool.QueryRow(ctx, "SELECT data->>'waitDetail' FROM execution WHERE id=$1", run).Scan(&detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(deref(detail), account) {
			break
		}
		select {
		case res := <-reply:
			t.Fatalf("start left the poll while its account was locked: %d %v", res.code, res.body)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("the account wait did not commit")
		}
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		signals, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now.Add(executionHandoffLimit+time.Minute), &task))
		if err == nil && (len(signals) != 1 || signals[0].StallKind != handoffStall ||
			!strings.Contains(signals[0].Reason, "account row lock") || !strings.Contains(signals[0].Reason, account)) {
			t.Errorf("expected handoff stall naming the account lock, got %+v", signals)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Hold the lock for two seconds with the task and competing taskless
	// starts pending, then allow the same long poll to deliver the start.
	<-time.After(time.Until(unlockAt))
	finishLock()
	for _, otherHost := range competitors {
		competing, _, err := e.app.pollReadyCommands(e.ctx, otherHost, nil)
		if err != nil || len(competing) != 1 {
			t.Fatalf("taskless poll returned %d starts (%v)", len(competing), err)
		}
	}
	res := <-reply
	var poll contract.PollReply
	if err := json.Unmarshal(jsonBytes(res.body), &poll); err != nil || res.code != 200 ||
		!slices.ContainsFunc(poll.Commands, func(c contract.Command) bool { return c.ExecutionId() == run }) {
		t.Fatalf("long poll did not deliver the task start: %d %v (%v)", res.code, res.body, err)
	}
	var handed, cleared bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.handed_out,e.wait_reason IS NULL AND e.data->>'waitDetail' IS NULL
		FROM command c JOIN execution e ON e.id=c.execution_id WHERE e.id=$1 AND c.kind='start'`, run).Scan(&handed, &cleared); err != nil || !handed || !cleared {
		t.Fatalf("start handed out=%v wait cleared=%v (%v)", handed, cleared, err)
	}
}

func TestExecutionStopSettlesUnhandedStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, prior := range []bool{false, true} {
		_, _, run, host := seedPlacedRun(t, e, false, time.Now())
		if prior {
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload)
				SELECT $1,id,session_id,host_id,'stop','unknown','{}' FROM execution WHERE id=$2`, newID(), run)
			lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"stopRequested":true}' WHERE id=$1`, run)
		}
		var stop contract.ExecutionStopReply
		e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &stop)
		if stop.Status != "stopped" || stop.Stop.Outcome != "proven" || stop.Stop.State != "cancelled" {
			t.Fatalf("local stop (prior=%v) = %+v", prior, stop)
		}
		commands, _, err := e.app.pollReadyCommands(e.ctx, host, nil)
		if err != nil || len(commands) != 0 {
			t.Fatalf("stopped start was eligible: %d commands (%v)", len(commands), err)
		}
	}
}
