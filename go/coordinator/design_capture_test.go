package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Hold the real write transaction until pg_blocking_pids observes the ordering.
// Cleanup releases the barrier even when an assertion fails.
type captureLockBarrier struct {
	pid    int
	commit func()
}

func holdCaptureTestTx(t *testing.T, e *testCoordEnv, operation func(*Request) error) (<-chan struct{}, <-chan error, *captureLockBarrier) {
	t.Helper()
	acquired := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	barrier := &captureLockBarrier{commit: sync.OnceFunc(func() { close(release) })}
	t.Cleanup(barrier.commit)
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, 8*time.Second)
		defer cancel()
		result <- e.app.store.writeOnce(ctx, nil, nil, func(q *Request) error {
			if err := q.tx.QueryRow(q.ctx(), "SELECT pg_backend_pid()").Scan(&barrier.pid); err != nil {
				return err
			}
			if err := operation(q); err != nil {
				return err
			}
			close(acquired)
			select {
			case <-release:
				return nil
			case <-q.ctx().Done():
				return q.ctx().Err()
			}
		})
	}()
	return acquired, result, barrier
}

func waitCaptureTestBlocker(t *testing.T, e *testCoordEnv, pid int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := e.ownerStore.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("competing transaction did not wait for capture authority")
		}
	}
}
