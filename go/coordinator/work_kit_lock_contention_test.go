package main

import (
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

// Requirement: an overdue claim waits for GLOBAL bounded only by lock_timeout, so a statement timeout shorter than the
// wait neither cuts the wait nor is recorded as a failed attempt; after the wait statement_timeout is restored.
// Risk: a 57014 during the wait recorded as a failure, or treated as contention (P-3118).
func TestKitLockWaitIgnoresStatementTimeout(t *testing.T) {
	t.Setenv("FLEET_DB_STATEMENT_TIMEOUT_MS", "300")
	e := openTestCoordinator(t, false)
	k := newWorkKit(e.app, time.Now, 1)

	// Held for longer than the statement timeout, released before the lock wait ends: acquired, setting restored.
	release := holdGlobal(t, e)
	time.AfterFunc(450*time.Millisecond, release)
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
	err = k.tx(e.ctx, func(r *Request) error { return kitLockWait(r, 400*time.Millisecond, GLOBAL) })
	if !errors.Is(err, errKitSkip) || !errors.Is(err, errAdvisoryBusy) {
		t.Fatalf("busy wait = %v, want skip", err)
	}
	if time.Since(start) < 360*time.Millisecond {
		t.Fatalf("busy wait ended after %s, before lock_timeout", time.Since(start))
	}
}
