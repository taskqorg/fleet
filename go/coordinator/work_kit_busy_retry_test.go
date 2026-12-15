package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// Requirement: a due item skipped on a busy lock runs soon after the lock frees, not a whole queue period later
// (fleet-analytics.md, work kit). Risk: an owner's answer waits a full task-lifecycle period (5 s), or several, behind
// a short writer holding fleet:write, as tests/ui/rework-note.check.ts saw in main CI.
func TestKitLoopRetriesBusySkipBeforePeriod(t *testing.T) {
	e := openTestCoordinator(t, false)
	k := newWorkKit(e.app, time.Now, 1)
	var tries, done atomic.Int32
	q := &kitQueue{
		Name: "test-busy-retry", Period: time.Hour, Limit: 1,
		Due: func(_ *Request, now time.Time, _ int) ([]*kitClaim, error) {
			if done.Load() > 0 {
				return nil, nil
			}
			return []*kitClaim{{Key: "item", DueAt: now}}, nil
		},
		Step: func(r *Request, _ time.Time, _ *kitClaim) error {
			tries.Add(1)
			if err := kitLock(r, GLOBAL); err != nil {
				return err
			}
			done.Add(1)
			return nil
		},
		Retry: kitRetry{Table: "publishing_gc_work", Key: "id", Guard: "true", Class: func(error) string { return "test" }},
	}
	k.queues = []*kitQueue{q}
	k.health[q.Name] = &kitHealthState{}

	release := holdGlobal(t, e)
	defer release()
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	go kitLoop(ctx, k, k.queues, make(chan string))
	waitUntil(t, "a busy-skipped pass", func() bool { return tries.Load() >= 1 })
	if done.Load() != 0 {
		t.Fatal("step ran while GLOBAL was held")
	}
	release()
	start := time.Now()
	waitUntil(t, "the skipped item after the lock freed", func() bool { return done.Load() == 1 })
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("skipped item ran %s after the lock freed", d)
	}
	if k.busyPending(q) {
		t.Fatal("queue still reports a busy skip after the item ran")
	}
}

func TestKitBusyDelayDoublesToPeriod(t *testing.T) {
	for n, want := range []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, time.Second, time.Second} {
		if got := kitBusyDelay(time.Second, n); got != want {
			t.Fatalf("kitBusyDelay(1s, %d) = %s, want %s", n, got, want)
		}
	}
	if got := kitBusyDelay(time.Hour, 1000); got != time.Hour {
		t.Fatalf("kitBusyDelay(1h, 1000) = %s, want 1h", got)
	}
}
