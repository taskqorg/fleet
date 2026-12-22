package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// holdGlobal holds the GLOBAL advisory lock until the returned release func runs; it returns once the lock is held.
func holdGlobal(t *testing.T, e *testCoordEnv) (release func()) {
	t.Helper()
	ready, done, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		held <- e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error {
			close(ready)
			<-done
			return nil
		})
	}()
	select {
	case <-ready:
	case err := <-held:
		t.Fatalf("hold GLOBAL: %v", err)
	}
	var once bool
	return func() {
		if once {
			return
		}
		once = true
		close(done)
		if err := <-held; err != nil {
			t.Error(err)
		}
	}
}

type kitRow struct {
	attempts  int
	lastError *string
	next      time.Time
	seq       int64
}

func queryKitRows(t *testing.T, e *testCoordEnv, sql string) map[string]kitRow {
	t.Helper()
	rows, err := e.ownerStore.pool.Query(e.ctx, sql)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]kitRow{}
	for rows.Next() {
		var id string
		var r kitRow
		if err := rows.Scan(&id, &r.attempts, &r.lastError, &r.next, &r.seq); err != nil {
			t.Fatal(err)
		}
		out[id] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func gcRows(t *testing.T, e *testCoordEnv) map[string]kitRow {
	return queryKitRows(t, e, `SELECT id,attempts,last_error,next_attempt_at,0::bigint FROM publishing_gc_work`)
}

func grantRows(t *testing.T, e *testCoordEnv) map[string]kitRow {
	return queryKitRows(t, e, `SELECT name,attempts,last_error,next_attempt_at,check_sequence FROM service_grant`)
}

func insertGC(t *testing.T, e *testCoordEnv, id string, n int, age string) {
	lifecycleSQL(t, e, `INSERT INTO publishing_gc_work(project_id,provider,host,repo,number,id,branch,head_sha,task_id,reason,attempts,next_attempt_at,created_at)
		VALUES('no-such-project','github','github.com','invented/repo',$1,$2,'fleet/x','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','t','abandoned',0,now()-$3::interval,now())`, n, id, age)
}

func insertGrant(t *testing.T, e *testCoordEnv, name, age string) {
	lifecycleSQL(t, e, `INSERT INTO service_grant(name,project_id,request_id,asked_by,role,project_ids,approved_at,next_attempt_at)
		VALUES($1,'fleet',$1,'a@b.c','viewer',ARRAY['fleet'],now(),now()-$2::interval)`, name, age)
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Requirement: an overdue claim waits for GLOBAL bounded only by lock_timeout, so a statement timeout shorter than the
// wait neither cuts the wait nor is recorded as a failed attempt; after the wait statement_timeout is restored.
// Risk: a 57014 during the wait recorded as a failure, or treated as contention (P-3118).
func TestKitLockWaitIgnoresStatementTimeout(t *testing.T) {
	t.Setenv("FLEET_DB_STATEMENT_TIMEOUT_MS", "300")
	e := openTestCoordinator(t, false)
	k := newWorkKit(e.app, time.Now, 1)

	// Held for longer than the statement timeout, released before the lock wait ends: acquired, setting restored.
	release := holdGlobal(t, e)
	time.AfterFunc(900*time.Millisecond, release)
	var after string
	err := k.tx(e.ctx, func(r *Request) error {
		if err := kitLockWait(r, 5*time.Second, GLOBAL); err != nil {
			return err
		}
		return r.tx.QueryRow(e.ctx, `SELECT current_setting('statement_timeout')`).Scan(&after)
	})
	if err != nil {
		t.Fatalf("wait longer than the statement timeout: %v", err)
	}
	if after != "300ms" {
		t.Fatalf("statement_timeout after the wait = %q, want 300ms", after)
	}

	// Still held when lock_timeout ends: a busy skip (55P03), again past the statement timeout.
	release = holdGlobal(t, e)
	defer release()
	start := time.Now()
	err = k.tx(e.ctx, func(r *Request) error { return kitLockWait(r, 700*time.Millisecond, GLOBAL) })
	if !errors.Is(err, errKitSkip) || !errors.Is(err, errAdvisoryBusy) {
		t.Fatalf("busy wait = %v, want skip", err)
	}
	if time.Since(start) < 650*time.Millisecond {
		t.Fatalf("busy wait ended after %s, before lock_timeout", time.Since(start))
	}
}

// Requirement: with a statement timeout shorter than the hold, overdue claims of both queues are processed once GLOBAL
// is released, recording no attempt or error; fresh claims keep try-locking: skipped at once, nothing recorded, still
// queued, WaitLock 0.
func TestOverdueKitClaimsSurviveStatementTimeout(t *testing.T) {
	t.Setenv("FLEET_DB_STATEMENT_TIMEOUT_MS", "300")
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 40*time.Second)
	defer cancel()
	k := newWorkKit(e.app, time.Now, 1)
	insertGC(t, e, "gc-overdue", 1, "2 minutes")
	insertGrant(t, e, "sg-overdue", "2 minutes")

	release := holdGlobal(t, e)
	time.AfterFunc(900*time.Millisecond, release)
	for _, name := range []string{publishingGCQueue, serviceGrantQueue} {
		if name == serviceGrantQueue {
			release = holdGlobal(t, e)
			time.AfterFunc(900*time.Millisecond, release)
		}
		start := time.Now()
		if err := k.passQueue(ctx, k.queue(name)); err != nil {
			t.Fatalf("%s pass: %v", name, err)
		}
		if time.Since(start) < 800*time.Millisecond {
			t.Fatalf("%s pass did not wait for the held lock (%s)", name, time.Since(start))
		}
	}
	if left := gcRows(t, e); len(left) != 0 {
		t.Fatalf("overdue gc item still queued: %v", left)
	}
	g := grantRows(t, e)["sg-overdue"]
	if g.attempts != 0 || g.lastError != nil || g.seq != 1 {
		t.Fatalf("overdue grant after release = %+v, want processed once with no attempt or error", g)
	}

	// Fresh claims: try-lock skip while GLOBAL is held.
	insertGC(t, e, "gc-fresh", 2, "2 seconds")
	insertGrant(t, e, "sg-fresh", "2 seconds")
	var claims []*kitClaim
	for _, name := range []string{publishingGCQueue, serviceGrantQueue} {
		if err := k.read(ctx, func(r *Request) error {
			cs, err := k.queue(name).Due(r, time.Now(), 16)
			claims = append(claims, cs...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range claims {
		if c.WaitLock != 0 {
			t.Fatalf("fresh claim %s WaitLock = %s, want 0", c.Key, c.WaitLock)
		}
	}
	release = holdGlobal(t, e)
	defer release()
	start := time.Now()
	for _, name := range []string{publishingGCQueue, serviceGrantQueue} {
		if err := k.passQueue(ctx, k.queue(name)); err != nil {
			t.Fatalf("%s fresh pass: %v", name, err)
		}
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("fresh claims waited for the lock (%s)", time.Since(start))
	}
	gc, sg := gcRows(t, e)["gc-fresh"], grantRows(t, e)["sg-fresh"]
	if gc.attempts != 0 || gc.lastError != nil || sg.attempts != 0 || sg.lastError != nil || sg.seq != 0 {
		t.Fatalf("fresh claims recorded something: gc %+v grant %+v", gc, sg)
	}
	if _, ok := gcRows(t, e)["gc-fresh"]; !ok {
		t.Fatal("fresh gc item left the queue")
	}
}

// Requirement: an explicit cancel of a waiting overdue claim (pg_cancel_backend) is a recorded failure, its pause runs
// from the failure, and the retry applies the step's effect exactly once.
func TestOverdueKitClaimCancelIsRecordedFailure(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 40*time.Second)
	defer cancel()
	k := newWorkKit(e.app, time.Now, 1)
	insertGrant(t, e, "sg-cancel", "2 minutes")

	release := holdGlobal(t, e)
	defer release()
	done := make(chan error, 1)
	go func() { done <- k.passQueue(ctx, k.queue(serviceGrantQueue)) }()

	cancelWaiter := func() bool {
		var n int
		err := e.appStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks l, LATERAL pg_cancel_backend(l.pid) c
			WHERE l.locktype='advisory' AND NOT l.granted AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND c`).Scan(&n)
		return err == nil && n > 0
	}
	waitUntil(t, "the claim waiting on GLOBAL", func() bool {
		var n int
		_ = e.appStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n)
		return n > 0
	})
	time.Sleep(300 * time.Millisecond) // the pass starts long before the failure
	cancelledAt := time.Now()
	if !cancelWaiter() {
		t.Fatal("pg_cancel_backend found no waiting claim")
	}
	if err := <-done; err == nil {
		t.Fatal("cancelled claim was not reported as a failure")
	}
	g := grantRows(t, e)["sg-cancel"]
	if g.attempts != 1 || g.lastError == nil || g.seq != 0 {
		t.Fatalf("cancelled grant = %+v, want one recorded attempt and no applied effect", g)
	}
	if !g.next.After(cancelledAt.Add(kitRetryBase)) {
		t.Fatalf("next attempt %s is not measured from the failure at %s", g.next, cancelledAt)
	}

	// Retry once due and the lock is free: the effect applies once.
	release()
	lifecycleSQL(t, e, `UPDATE service_grant SET next_attempt_at=now()-interval '2 minutes' WHERE name='sg-cancel'`)
	if err := k.passQueue(ctx, k.queue(serviceGrantQueue)); err != nil {
		t.Fatal(err)
	}
	g = grantRows(t, e)["sg-cancel"]
	if g.seq != 1 || g.attempts != 0 || g.lastError != nil {
		t.Fatalf("retried grant = %+v, want processed exactly once", g)
	}
}

// Requirement: a cancel while an overdue service-grant claim waits to record its provider result is a recorded failure
// (the claim's guard already names the committed check, not the one the selection saw).
func TestOverdueGrantResultWaitCancelIsRecordedFailure(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 40*time.Second)
	defer cancel()
	k := newWorkKit(e.app, time.Now, 1)
	insertGrant(t, e, "sg-result", "2 minutes")
	lifecycleSQL(t, e, `UPDATE service_grant SET check_sequence=1, check_started_at=now() WHERE name='sg-result'`)
	c := &kitClaim{Key: "sg-result", Guard: []any{int64(0)}, WaitLock: taskWakeLockTimeout, DueAt: time.Now().Add(-2 * time.Minute),
		Result: serviceGrantWorkResult{sequence: 1, observation: &serviceGrantObservation{}}}

	release := holdGlobal(t, e)
	defer release()
	done := make(chan error, 1)
	go func() {
		stepErr, bookErr := k.one(context.WithValue(ctx, kitPassKey{}, true), k.queue(serviceGrantQueue), time.Now(), c)
		done <- errors.Join(stepErr, bookErr)
	}()
	waitUntil(t, "the result recording waiting on GLOBAL", func() bool {
		var n int
		_ = e.appStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n)
		return n > 0
	})
	if err := e.appStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks l, LATERAL pg_cancel_backend(l.pid) c
		WHERE l.locktype='advisory' AND NOT l.granted AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND c`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("cancelled result recording was not reported as a failure")
	}
	if g := grantRows(t, e)["sg-result"]; g.attempts != 1 || g.lastError == nil {
		t.Fatalf("grant after cancelled result wait = %+v, want one recorded attempt", g)
	}
}
