package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	t.Run("recorded wait", func(t *testing.T) { waitingRunsShareOneCard(t, e) })
	t.Run("import position after a restart", savedSpoolPositionResumes)
}

// A saved position reads its unconfirmed line and what came after it; a file shorter than the position is read whole.
func savedSpoolPositionResumes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2026-12-29.jsonl")
	read := func(content string, from spoolPosition) (got []string, pos spoolPosition) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		lines, pos, err := readSpoolLines(path, from, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			got = append(got, string(line.body))
		}
		return got, pos
	}
	_, pos := read("a\nbb\n", spoolPosition{})
	pos.Retry = []spoolRange{{Offset: 2, Length: 2}}
	var saved spoolPosition
	if err := json.Unmarshal(jsonBytes(pos), &saved); err != nil {
		t.Fatal(err)
	}
	if got, _ := read("a\nbb\nc\n", saved); !reflect.DeepEqual(got, []string{"bb", "c"}) {
		t.Errorf("after a restart: %q", got)
	}
	if got, _ := read("a\n", saved); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("a shorter file: %q", got)
	}
}

// The fault of 23 December 2026: one import hangs in a write, every pipeline worker waits for the import and the other
// runs wait for the workers. One card names the holder and all of them; a run that waits for nothing recorded keeps its own.
func waitingRunsShareOneCard(t *testing.T, e *testCoordEnv) {
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	spool := filepath.Join(gatewayDir(), "state", "spool")
	if err := os.MkdirAll(spool, 0o755); err != nil {
		t.Fatal(err)
	}
	written := time.Now().Add(-42 * time.Minute)
	line := jsonBytes(contract.CallLine{CallId: "invented-call", TokenSha256: ptr("none"), ExecutionId: ptr("none"), UsageKey: ptr("invented"),
		Outcome: contract.CallOutcomeOk, StartedAt: written.UnixMilli()})
	if err := os.WriteFile(filepath.Join(spool, time.Now().UTC().Format("2006-01-02")+".jsonl"), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,started_at)
		SELECT 'run-' || n,'pipeline_run','running','confirmed',now()-interval '69 minutes' FROM generate_series(1,7) n`)
	lifecycleSQL(t, e, `INSERT INTO pipeline_work(run_id,next_attempt_at) SELECT 'run-' || n,now()-make_interval(mins => 20-n) FROM generate_series(1,6) n`)

	hold, held := make(chan struct{}), make(chan struct{})
	go e.appStore.Write(e.ctx, nil, []string{"usageKey:invented"}, func(*Request) error { close(held); <-hold; return nil })
	<-held
	holder := make(chan error, 1)
	go func() {
		_, err := connIngestPass(withDBPoolOperation(e.ctx, "pass.connections"), e.app)
		holder <- err
	}()
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	for e.app.importOldest.Load() == 0 {
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatal("the import did not reach its line")
		}
	}
	k := newWorkKit(e.app, time.Now, 1)
	q := *kitQueueNamed("pipeline")
	q.Step = func(_ *Request, _ time.Time, c *kitClaim) error {
		if c.Result == nil {
			c.Call = func(ctx context.Context) any { _, err := connIngestPass(ctx, e.app); return fmt.Sprint(err) }
		}
		return nil
	}
	kitDefault.Store(e.app, k)
	t.Cleanup(func() { kitDefault.Delete(e.app) })
	pass := make(chan error, 1)
	go func() { pass <- k.passQueue(e.ctx, &q) }()
	waitForLocalLockQueue(t, ctx, &e.app.ingestQueue, q.Workers)

	cards := func() string {
		t.Helper()
		lifecycleSQL(t, e, "UPDATE problem SET seen_at=now()-interval '30 minutes' WHERE source='rules'") // problemQuiet is over
		if err := rulesPass(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		var texts string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(split_part(text,$1,1),E'\n' ORDER BY text),'') FROM problem
			WHERE state='open' AND (cause LIKE 'problem:execution:run-%' OR cause LIKE 'problem:wait:%' OR cause='problem:work:stalled')`, databaseMark).Scan(&texts); err != nil {
			t.Fatal(err)
		}
		return texts
	}
	const own = "Execution run-7 has shown no activity for 69 minutes."
	// All of them came a moment ago, which explains no wait of 15 or 42 minutes: no holder is named and no run joins.
	if got := cards(); strings.Count(got, "has shown no activity") != 7 ||
		!strings.Contains(got, "Queue import: no holder has held long enough to explain it. The oldest gateway call not imported is 42 minutes old.\n") ||
		!strings.Contains(got, "Queue pipeline: 2 due runs wait for a worker, the oldest (run-5) for 15 minutes. In work: run-1, run-2, run-3, run-4. What holds them is unknown.") {
		t.Errorf("cards of a momentary hold:\n%s", got)
	}
	e.app.ingestQueue.mu.Lock()
	for entry := e.app.ingestQueue.entries.Front(); entry != nil; entry = entry.Next() {
		entry.Value.(*transactionWaiter).since = time.Now().Add(-25 * time.Minute)
	}
	e.app.ingestQueue.mu.Unlock()
	cards() // a finding that ended closes its Problem in the second pass
	if got, want := cards(), own+"\nQueue import: held by pass.connections for 25 minutes. The oldest gateway call not imported is 42 minutes old. "+
		"Queue pipeline: all 4 runs in work are here, 2 due runs wait for them, the oldest for 15 minutes. "+
		"Pipeline runs that wait: run-1, run-2, run-3, run-4, run-5, run-6."; got != want {
		t.Errorf("cards:\n%s\nwant:\n%s", got, want)
	}

	close(hold)
	if err := errors.Join(<-holder, <-pass); err != nil {
		t.Fatal(err)
	}
	// Nobody holds the import now, so nothing joins its card: the runs have their own again, and the queue says "unknown".
	lifecycleSQL(t, e, "UPDATE pipeline_work SET next_attempt_at=now()-interval '15 minutes 30 seconds' WHERE run_id='run-6'")
	lifecycleSQL(t, e, "DELETE FROM pipeline_work WHERE run_id<>'run-6'")
	cards()
	got := cards()
	if strings.Contains(got, "Queue import") || strings.Count(got, "has shown no activity") != 7 ||
		!strings.Contains(got, "Queue pipeline: 1 due runs wait for a worker, the oldest (run-6) for 15 minutes. In work: none. What holds them is unknown.") {
		t.Errorf("cards after the import:\n%s", got)
	}

	// One stuck Problem is its own card; the second with the same reason brings the summary, and it ends with one again.
	for i, step := range []struct {
		change string
		want   int
	}{
		{"UPDATE problem SET phase='stuck',phase_at=now()-interval '5 hours',data='{\"reason\":\"invented\"}' WHERE cause='problem:execution:run-1:stuck'", 0},
		{"UPDATE problem SET phase='stuck',phase_at=now(),data='{\"reason\":\"invented\"}' WHERE cause='problem:execution:run-2:stuck'", 1},
		{"UPDATE problem SET phase='new' WHERE cause='problem:execution:run-2:stuck'", 0},
	} {
		lifecycleSQL(t, e, step.change)
		var open int
		if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { return syncStuckProblemClusters(q, time.Now()) }); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE state='open' AND source='stuck-cluster'").Scan(&open); err != nil || open != step.want {
			t.Errorf("step %d: %d summaries, %v; want %d", i, open, err, step.want)
		}
	}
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
