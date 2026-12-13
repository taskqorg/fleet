package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"fleet/coordinator/db"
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

// GLOBAL waiters must leave write connections available, and health must report
// PostgreSQL reachability even if all those connections are checked out.
func TestGlobalQueueHealth(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldHealthApp := healthApp
	healthApp = e.app
	t.Cleanup(func() { healthApp = oldHealthApp })

	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	holding := make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(*Request) error {
			close(holding)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	select {
	case <-holding:
	case err := <-holder:
		t.Fatalf("GLOBAL holder: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer func() {
		cancel()
		<-holder
	}()

	const n = 20
	done := make(chan error, n)
	writers, cancelWriters := context.WithCancel(ctx)
	var writersWG sync.WaitGroup
	defer func() {
		cancelWriters()
		writersWG.Wait()
	}()
	for range n {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			done <- e.appStore.Write(writers, nil, []string{GLOBAL}, func(*Request) error {
				return errors.New("writer ran while GLOBAL was held")
			})
		}()
	}
	queued, stopWaiting := context.WithTimeout(ctx, 2*time.Second)
	defer stopWaiting()
	waitForLocalLockQueue(t, queued, &e.appStore.globalQueue, n)
	checkHealth := func(inUse int32) {
		t.Helper()
		started := time.Now()
		code, out := e.callJSON(t, http.MethodGet, "/api/health", nil, nil)
		elapsed := time.Since(started)
		writes, _ := out["writes"].(map[string]any)
		waiters, _ := writes["waiters"].(float64)
		age, _ := writes["oldestWaitMs"].(float64)
		if code != 200 || elapsed >= 3*time.Second || out["database"] != "ok" ||
			waiters < 19 || age <= 0 || writes["poolInUse"] != float64(inUse) {
			t.Fatalf("health after %s: HTTP %d %v (want poolInUse=%d)", elapsed, code, out, inUse)
		}
	}
	checkHealth(1)
	if err := e.appStore.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
		return q.db().HostObservationPut(q.ctx(), db.HostObservationPutParams{
			ID: "invented-health-fixture", Payload: []byte("{}"),
		})
	}); err != nil {
		t.Fatalf("non-GLOBAL write: %v", err)
	}
	func() {
		pool := e.appStore.pool
		slots := pool.Stat().MaxConns()
		for range slots - 1 {
			conn, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
		}
		checkHealth(slots)
	}()

	cancelWriters()
	for range n {
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled writer: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("canceled writers did not leave the GLOBAL queue")
		}
	}
	if count, oldest := e.appStore.globalQueue.waiting(); count != 0 || oldest != 0 {
		t.Fatalf("canceled waiters remain: count=%d oldest=%s", count, oldest)
	}
}

// Every autostart candidate must commit under its own GLOBAL hold.
func TestTaskAutostartSeparateGlobalHolds(t *testing.T) {
	e := openTestCoordinator(t, false)
	for i := range 3 {
		lifecycleSQL(t, e, "INSERT INTO task(id,title,project_id,state,directed_by) VALUES($1,$2,'desiign','queued',$3)",
			newID(), fmt.Sprintf("Autostart fixture %d", i), testOwnerEmail)
	}

	previousThreshold, previousLog := globalHoldLogThreshold, logGlobalHold
	globalHoldLogThreshold = 0
	holds := 0
	logGlobalHold = func(_ context.Context, caller, _ string, _, _ time.Duration, err error) {
		if caller != "dispatch.autostart" || err != nil {
			t.Errorf("unexpected GLOBAL hold: caller=%q, err=%v", caller, err)
		}
		holds++
	}
	t.Cleanup(func() { globalHoldLogThreshold, logGlobalHold = previousThreshold, previousLog })

	if err := dispatchStep(e.ctx, "dispatch.autostart", e.app.taskAutoStart); err != nil {
		t.Fatal(err)
	}
	var started int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution e JOIN task t ON e.task_id=t.id
		WHERE t.title LIKE 'Autostart fixture %' AND e.kind='agent_run'`).Scan(&started); err != nil {
		t.Fatal(err)
	}
	if holds != 3 || started != 3 {
		t.Fatalf("autostart: %d GLOBAL holds, %d tasks started, want 3 each", holds, started)
	}
}
