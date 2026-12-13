package main

import (
	"context"
	"encoding/json"
	"fmt"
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

func scopeStartTestToProject(t *testing.T, e *testCoordEnv, task, sid, run string) map[string]string {
	t.Helper()
	// Dispatch's host command has no project ID. Give the operator a grant on
	// the linked execution and task, leaving that command opaque under RLS.
	lifecycleSQL(t, e, "UPDATE task SET project_id='desiign' WHERE id=$1", task)
	lifecycleSQL(t, e, "UPDATE session SET project_id='desiign' WHERE id=$1", sid)
	lifecycleSQL(t, e, "UPDATE execution SET project_id='desiign' WHERE id=$1", run)
	headers := e.ownerHeaders()
	headers["X-Fleet-Person"] = "member@trial.test"
	return headers
}

func TestStartHandoutRetriesAccountContention(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now()
	account := newID()
	lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)
	const host = "task-start"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	task, sid, run := seedPlacedRunOnHost(t, e, host, false, now.Add(-executionDispatchWaitLimit-time.Minute))
	member := scopeStartTestToProject(t, e, task, sid, run)
	bindStartAccount(t, e, run, account)
	var competitors [4]string
	var taskless string
	for i := range competitors {
		otherHost := "taskless-" + newID()[:8]
		e.registerHost(t, otherHost)
		taskless = placeTasklessStart(t, e, otherHost, account)
		competitors[i] = otherHost
	}
	lifecycleSQL(t, e, `UPDATE execution SET data=data||jsonb_build_object('handoffPlacedAt',$2::bigint) WHERE id=$1`,
		taskless, now.Add(-executionHandoffLimit-time.Minute).UnixMilli())
	finishLock := holdStartAccount(t, e, account)
	unlockAt := time.Now().Add(2 * time.Second)
	for _, otherHost := range competitors {
		locked, retry, err := e.app.pollReadyCommands(e.ctx, otherHost, nil)
		if err != nil || !retry || len(locked) != 0 {
			t.Fatalf("competing starts during the lock: %d commands, retry=%v, err=%v", len(locked), retry, err)
		}
	}
	var view contract.ExecutionStatusReply
	e.opInto(t, "execution_status", doc{"executionId": taskless}, e.ownerHeaders(), &view)
	if s := view.StartHandout; s == nil || !s.Stalled || s.HostId != competitors[len(competitors)-1] || !strings.Contains(s.Reason, account) {
		t.Fatalf("taskless hand-out stall = %+v", s)
	}

	// Use the actual long poll. No command write or heartbeat should be needed to wake this start.
	reply := make(chan struct {
		code int
		body map[string]any
	}, 1)
	go func() {
		code, body := e.callJSON(t, "POST", "/api/hosts/poll?wait=9s", doc{"hostId": host, "platform": "win32"}, headers)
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
	var live contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
	if !slices.ContainsFunc(live.Stalls, func(s contract.WorkStallRow) bool {
		return s.TaskId == task && strings.Contains(s.Reason, host) && strings.Contains(s.Reason, account)
	}) {
		t.Fatalf("preparing task row omitted its host or account: %+v", live.Stalls)
	}
	e.opInto(t, "work_stalls_view", doc{}, member, &live)
	if !slices.ContainsFunc(live.Stalls, func(s contract.WorkStallRow) bool {
		return s.TaskId == task && strings.Contains(s.Reason, host) &&
			strings.Contains(s.Reason, "account row lock") && !strings.Contains(s.Reason, account)
	}) {
		t.Fatalf("scoped preparing row lost the blocker or exposed the account ID: %+v", live.Stalls)
	}

	// Hold the lock for two seconds with the task and competing taskless
	// starts pending, then allow the same long poll to deliver the start.
	<-time.After(time.Until(unlockAt))
	polled := make(chan error, len(competitors))
	for _, otherHost := range competitors {
		go func() {
			// Each host retries the same account concurrently with the task poll.
			limit := time.NewTimer(4 * time.Second)
			defer limit.Stop()
			retry := time.NewTicker(startAccountRetry)
			defer retry.Stop()
			for {
				commands, contended, err := e.app.pollReadyCommands(e.ctx, otherHost, nil)
				if err != nil || !contended {
					if err == nil && len(commands) != 1 {
						err = fmt.Errorf("taskless host %s got %d starts", otherHost, len(commands))
					}
					polled <- err
					return
				}
				select {
				case <-retry.C:
				case <-limit.C:
					polled <- fmt.Errorf("taskless host %s did not receive its start", otherHost)
					return
				}
			}
		}()
	}
	finishLock()
	select {
	case res := <-reply:
		var poll contract.PollReply
		if err := json.Unmarshal(jsonBytes(res.body), &poll); err != nil || res.code != 200 ||
			!slices.ContainsFunc(poll.Commands, func(c contract.Command) bool { return c.ExecutionId() == run }) {
			t.Fatalf("long poll did not deliver the task start: %d %v (%v)", res.code, res.body, err)
		}
	case <-time.After(time.Until(unlockAt.Add(4 * time.Second))):
		t.Fatal("task start was not retried before the long poll's final fetch")
	}
	for range competitors {
		if err := <-polled; err != nil {
			t.Fatal(err)
		}
	}
	var handed, cleared bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.handed_out,e.wait_reason IS NULL AND e.data->>'waitDetail' IS NULL
		FROM command c JOIN execution e ON e.id=c.execution_id WHERE e.id=$1 AND c.kind='start'`, run).Scan(&handed, &cleared); err != nil || !handed || !cleared {
		t.Fatalf("start handed out=%v wait cleared=%v (%v)", handed, cleared, err)
	}
}

func TestExecutionStopSettlesUnhandedStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, prior := range []string{"pending", "unknown stop", "refused start"} {
		task, sid, run, host := seedPlacedRun(t, e, false, time.Now().Add(-executionDispatchWaitLimit-time.Minute))
		member := scopeStartTestToProject(t, e, task, sid, run)
		switch prior {
		case "unknown stop":
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,payload)
				SELECT $1,id,session_id,host_id,'stop','unknown','{}' FROM execution WHERE id=$2`, newID(), run)
			lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"stopRequested":true}' WHERE id=$1`, run)
		case "refused start":
			lifecycleSQL(t, e, `UPDATE command SET status='stopped',stop_detail='handoff failed: invented refusal' WHERE execution_id=$1`, run)
			var live contract.WorkStallsViewReply
			e.opInto(t, "work_stalls_view", doc{}, e.ownerHeaders(), &live)
			if !slices.ContainsFunc(live.Stalls, func(s contract.WorkStallRow) bool {
				return s.TaskId == task && strings.Contains(s.Reason, "invented refusal")
			}) {
				t.Fatalf("preparing row lost its stop detail: %+v", live.Stalls)
			}
			e.opInto(t, "work_stalls_view", doc{}, member, &live)
			if !slices.ContainsFunc(live.Stalls, func(s contract.WorkStallRow) bool {
				return s.TaskId == task && strings.Contains(s.Reason, "Start hand-out was refused")
			}) {
				t.Fatalf("scoped preparing row lost the refusal: %+v", live.Stalls)
			}
			var status contract.ExecutionStatusReply
			e.opInto(t, "execution_status", doc{"executionId": run}, member, &status)
			if s := status.StartHandout; s == nil || !s.Stalled || !strings.Contains(s.Reason, "invented refusal") {
				t.Fatalf("scoped execution status lost the refusal: %+v", s)
			}
		}
		var stop contract.ExecutionStopReply
		e.opInto(t, "execution_stop", doc{"executionId": run}, member, &stop)
		if stop.Status != "stopped" || stop.Stop.Outcome != "proven" || stop.Stop.State != "cancelled" {
			t.Fatalf("local stop (%s) = %+v", prior, stop)
		}
		commands, _, err := e.app.pollReadyCommands(e.ctx, host, nil)
		if err != nil || len(commands) != 0 {
			t.Fatalf("stopped start was eligible: %d commands (%v)", len(commands), err)
		}
	}
}
