package main

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"fleet/contract"
)

// A completion waiting on a slow execution write must leave GLOBAL available.
// Replaying its journal key returns the committed acknowledgement.
func TestSlowWorkerDoneLeavesGlobalAvailable(t *testing.T) {
	e := openTestCoordinator(t, false)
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
