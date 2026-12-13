package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestStartHandoutWaitsForAccountRow(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	now := time.Now()
	account := newID()
	lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)

	bindAccount := func(t *testing.T, run string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('effectiveAccount',$2::jsonb) WHERE id=$1`,
			run, jsonBytes(resolvedAccount{AccountID: account, Holder: testOwnerEmail}))
		lifecycleSQL(t, e, `UPDATE command SET payload='{"payload":{}}' WHERE execution_id=$1`, run)
	}
	holdAccount := func(t *testing.T) (<-chan error, *captureLockBarrier) {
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
		return committed, barrier
	}
	type pollResult struct {
		commands []contract.Command
		err      error
	}
	poll := func(host string) <-chan pollResult {
		result := make(chan pollResult, 1)
		go func() {
			ctx, cancel := context.WithTimeout(e.ctx, 8*time.Second)
			defer cancel()
			commands, err := e.app.pollReadyCommands(ctx, host, nil)
			result <- pollResult{commands, err}
		}()
		return result
	}
	assertHandedOut := func(t *testing.T, result <-chan pollResult, runs ...string) {
		t.Helper()
		reply := <-result
		if reply.err != nil || len(reply.commands) != len(runs) {
			t.Fatalf("got %d commands, want %d: %v", len(reply.commands), len(runs), reply.err)
		}
		for _, run := range runs {
			if !slices.ContainsFunc(reply.commands, func(c contract.Command) bool { return c.ExecutionId() == run }) {
				t.Fatalf("poll did not hand out start for %s", run)
			}
			var handedOut bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE execution_id=$1 AND kind='start'", run).Scan(&handedOut); err != nil || !handedOut {
				t.Fatalf("durable handout for %s = %v (%v)", run, handedOut, err)
			}
		}
	}

	seedTasklessStarts := func(t *testing.T, host string, count int) []string {
		t.Helper()
		runs := make([]string, 0, count)
		for range count {
			sid, other := newID(), newID()
			lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", sid, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,host_id)
				VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4)`, other, sid, testOwnerEmail, host)
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
				VALUES($1,$2,$3,$4,'start','pending',false,'{}')`, newID(), other, sid, host)
			bindAccount(t, other)
			runs = append(runs, other)
		}
		return runs
	}

	t.Run("task starts amid taskless starts", func(t *testing.T) {
		_, _, run, host := seedPlacedRun(t, e, false, now)
		bindAccount(t, run)
		otherHosts := []string{"account-handout-other-a", "account-handout-other-b", "account-handout-other-c"}
		var otherRuns []string
		for _, otherHost := range otherHosts {
			e.registerHost(t, otherHost)
			otherRuns = append(otherRuns, seedTasklessStarts(t, otherHost, 1)...)
		}

		committed, barrier := holdAccount(t)
		pending := poll(host)
		waitCaptureTestBlocker(t, e, barrier.pid)
		var competitors []<-chan pollResult
		for _, otherHost := range otherHosts {
			competitors = append(competitors, poll(otherHost))
		}
		select {
		case reply := <-pending:
			t.Fatalf("poll returned while the account row was still locked: %+v", reply)
		case <-time.After(2 * time.Second):
		}
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
		}
		assertHandedOut(t, pending, run)
		for i, result := range competitors {
			assertHandedOut(t, result, otherRuns[i])
		}
	})

	t.Run("expired lock wait records the stall reason and retries", func(t *testing.T) {
		task, _, run, host := seedPlacedRun(t, e, false, now)
		bindAccount(t, run)
		// A full wait for each start would cancel the poll and roll back every wait reason.
		runs := append([]string{run}, seedTasklessStarts(t, host, 7)...)
		committed, barrier := holdAccount(t)
		reply := <-poll(host)
		if reply.err != nil || len(reply.commands) != 0 {
			t.Fatalf("busy account poll returned %+v, %v", reply.commands, reply.err)
		}
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
		}
		var waiting int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution
			WHERE host_id=$1 AND wait_reason=$2 AND strpos(data->>'waitDetail',$3)>0`, host, accountHandoutWaitReason, account).Scan(&waiting); err != nil ||
			waiting != len(runs) {
			t.Fatalf("account lock wait recorded for %d of %d starts (%v)", waiting, len(runs), err)
		}
		err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			signals, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now.Add(executionHandoffLimit+time.Minute), &task))
			if err == nil && (len(signals) != 1 || signals[0].StallKind != handoffStall ||
				!strings.Contains(signals[0].Reason, "account row lock") || !strings.Contains(signals[0].Reason, account)) {
				t.Errorf("expected handoff stall identifying the locked account, got %+v", signals)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		assertHandedOut(t, poll(host), runs...)
		var cleared bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT wait_reason IS NULL AND coalesce(data->>'waitDetail','')='' FROM execution WHERE id=$1`, run).Scan(&cleared); err != nil || !cleared {
			t.Fatalf("handout cleared account wait = %v (%v)", cleared, err)
		}
	})
}
