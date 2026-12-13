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

	bindAccount := func(run string) {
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

	t.Run("task starts amid taskless starts", func(t *testing.T) {
		_, _, run, host := seedPlacedRun(t, e, false, now)
		bindAccount(run)
		const otherHost = "account-handout-other-host"
		e.registerHost(t, otherHost)
		var otherRuns []string
		for range 3 {
			sid, other := newID(), newID()
			lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", sid, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,host_id)
				VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4)`, other, sid, testOwnerEmail, otherHost)
			lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
				VALUES($1,$2,$3,$4,'start','pending',false,'{}')`, newID(), other, sid, otherHost)
			bindAccount(other)
			otherRuns = append(otherRuns, other)
		}

		committed, barrier := holdAccount(t)
		pending := poll(host)
		waitCaptureTestBlocker(t, e, barrier.pid)
		competitors := poll(otherHost)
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
		assertHandedOut(t, competitors, otherRuns...)
	})

	t.Run("expired lock wait records the stall reason and retries", func(t *testing.T) {
		task, _, run, host := seedPlacedRun(t, e, false, now)
		bindAccount(run)
		committed, barrier := holdAccount(t)
		reply := <-poll(host)
		if reply.err != nil || len(reply.commands) != 0 {
			t.Fatalf("busy account poll returned %+v, %v", reply.commands, reply.err)
		}
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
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
		assertHandedOut(t, poll(host), run)
		var cleared bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT wait_reason IS NULL AND coalesce(data->>'waitDetail','')='' FROM execution WHERE id=$1`, run).Scan(&cleared); err != nil || !cleared {
			t.Fatalf("handout cleared account wait = %v (%v)", cleared, err)
		}
	})
}
