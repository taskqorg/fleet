package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"fleet/contract"
)

func waitForLocalLockQueue(t *testing.T, ctx context.Context, q *transactionQueue, want int) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		count, oldest := q.waiting()
		if count >= want && oldest.Milliseconds() > 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("local lock waiters = %d, want at least %d", count, want)
		case <-tick.C:
		}
	}
}

// GLOBAL holds up nothing that can do without it: a committed receipt answers while it is held, and a write waiting on
// a row lock does not hold it. The two share one coordinator; each uses its own rows.
func TestGlobalQueueHealth(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Run("receipt replay while held", func(t *testing.T) { receiptReplaysWhileGlobalHeld(t, e) })
	t.Run("slow worker_done", func(t *testing.T) { slowWorkerDoneLeavesGlobalAvailable(t, e) })
}

// A committed task_update answers a same-key retry from its receipt while GLOBAL is held: the exact stored result,
// one mutation, and the identity conflict of a changed payload (T-FLT-1090).
func receiptReplaysWhileGlobalHeld(t *testing.T, e *testCoordEnv) {
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Receipt task"}, e.ownerHeaders(), &task)
	const run = "receipt-run"
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES ('receipt-session','specq',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,started_at)
		VALUES ($1,'agent_run','running','confirmed','receipt-session','specq',now())`, run)

	call := func(ctx context.Context, body doc) (any, error) {
		q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + run
		return e.app.runOp(q, "task_update", jsonBytes(body), &toolReceipt{key: ptr("invented-update-key"), execution: run})
	}
	first, err := call(e.ctx, doc{"taskId": task.Id, "priority": "background"})
	if err != nil {
		t.Fatal(err)
	}

	hold := make(chan struct{})
	held := make(chan struct{})
	go e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { close(held); <-hold; return nil })
	<-held
	defer close(hold)

	ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		again, err := call(ctx, doc{"taskId": task.Id, "priority": "background"})
		if err != nil {
			t.Fatalf("lookup %d under held GLOBAL: %v", i, err)
		}
		var a, b any
		if json.Unmarshal(jsonBytes(first), &a) != nil || json.Unmarshal(jsonBytes(again), &b) != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("replay differs: %s vs %s", jsonBytes(first), jsonBytes(again))
		}
	}
	var he *HTTPError
	if _, err := call(ctx, doc{"taskId": task.Id, "priority": "urgent"}); !errors.As(err, &he) || he.Code != http.StatusConflict {
		t.Fatalf("changed payload under the same key: %v", err)
	}
	// A refusal the locked path gives first (here an unknown execution) is answered at once, not queued behind GLOBAL.
	q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	q.agent = "execution:missing-run"
	if _, err := e.app.runOp(q, "task_update", jsonBytes(doc{"taskId": task.Id, "priority": "background"}), &toolReceipt{key: ptr("invented-other-key"), execution: "missing-run"}); !errors.As(err, &he) {
		t.Fatalf("unknown execution under held GLOBAL: %v", err)
	}
	var receipts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM agent_tool_receipt WHERE id='invented-update-key'`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("receipts: %d, %v", receipts, err)
	}
}

// A completion waiting on a slow execution write must leave GLOBAL available.
// Replaying its journal key returns the committed acknowledgement.
func slowWorkerDoneLeavesGlobalAvailable(t *testing.T, e *testCoordEnv) {
	const run = "slow-report-run"
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES ('slow-report-session','specq',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,started_at)
		VALUES ($1,'agent_run','running','confirmed','slow-report-session','specq',now())`, run)

	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	blocker, err := e.ownerStore.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(e.ctx)
	var pid int
	if err := blocker.QueryRow(ctx, "SELECT pg_backend_pid() FROM execution WHERE id=$1 FOR UPDATE", run).Scan(&pid); err != nil {
		t.Fatal(err)
	}

	call := func() (any, error) {
		q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + run
		return e.app.runOp(q, "worker_done", jsonBytes(doc{"executionId": run, "outcome": "succeeded"}), &toolReceipt{
			key: ptr("invented-slow-completion"), execution: run,
		})
	}
	type result struct {
		reply any
		err   error
	}
	done := make(chan result, 1)
	go func() {
		reply, err := call()
		done <- result{reply, err}
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		err := e.ownerStore.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case res := <-done:
			t.Fatalf("worker_done finished before the execution row was released: %+v", res)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}

	probe, stopProbe := context.WithTimeout(ctx, time.Second)
	defer stopProbe()
	if err := e.appStore.Write(probe, nil, []string{GLOBAL}, func(*Request) error { return nil }); err != nil {
		t.Fatalf("slow worker_done blocked GLOBAL: %v", err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	if reply := res.reply.(contract.WorkerDoneReply); reply.Action != "accepted" {
		t.Fatalf("worker_done: %+v", reply)
	}
	replay, err := call()
	if err != nil {
		t.Fatal(err)
	}
	var receipt contract.WorkerDoneReply
	if err := json.Unmarshal(jsonBytes(replay), &receipt); err != nil || !reflect.DeepEqual(receipt, res.reply) {
		t.Fatalf("replayed acknowledgement differs from committed result: %s, %v", jsonBytes(replay), err)
	}
}
