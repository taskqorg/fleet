package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"fleet/obs"
)

// A burst during the mutex wait or publication must retain only one follow-up.
// The follow-up must see intervening commits even when the first write fails.
func TestGatewaySnapshotCoalescesWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		restore := setCoalescedScope(context.Background(), &bgTracker{})
		defer restore()

		lockAvailable, finishPublish := make(chan struct{}), make(chan struct{})
		unlock := sync.OnceFunc(func() { close(lockAvailable) })
		finish := sync.OnceFunc(func() { close(finishPublish) })
		defer unlock()
		defer finish()

		type refresh struct {
			caller, execution string
			version           int
		}
		var mu sync.Mutex
		var started []string
		var published []refresh
		var committed int
		run := coalesced("snapshot", func(_ context.Context, trigger snapshotTrigger) error {
			caller := trigger.caller
			mu.Lock()
			started = append(started, caller)
			mu.Unlock()
			<-lockAvailable
			mu.Lock()
			version := committed
			mu.Unlock()
			<-finishPublish
			if caller == "first" || caller == "failure" {
				return errors.New("test snapshot publication failure")
			}
			mu.Lock()
			published = append(published, refresh{caller, trigger.run.ExecutionID, version})
			mu.Unlock()
			return nil
		}, snapshotCoalescing)
		burst := func() {
			var workers sync.WaitGroup
			for range 32 {
				workers.Go(func() { run(snapshotTrigger{caller: "burst"}) })
			}
			workers.Wait()
			synctest.Wait()
		}

		run(snapshotTrigger{caller: "first"})
		synctest.Wait()
		burst()
		if !slices.Equal(started, []string{"first"}) {
			t.Fatalf("refreshes waiting for the mutex = %v, want only first", started)
		}
		unlock()
		synctest.Wait() // first has read the old state and is still publishing
		mu.Lock()
		committed = 1
		mu.Unlock()
		burst()
		run(snapshotTrigger{caller: "post-commit", run: obs.Run{ExecutionID: "last-trigger"}})
		synctest.Wait()
		if !slices.Equal(started, []string{"first"}) {
			t.Fatalf("refreshes started during publication = %v, want only first", started)
		}
		finish()
		synctest.Wait()
		if !slices.Equal(started, []string{"first", "post-commit"}) ||
			!slices.Equal(published, []refresh{{"post-commit", "last-trigger", 1}}) {
			t.Fatalf("drained refreshes = %v, published = %+v, want one follow-up with committed state and latest attribution", started, published)
		}

		run(snapshotTrigger{caller: "failure"})
		synctest.Wait()
		if !slices.Equal(started, []string{"first", "post-commit", "failure"}) || len(published) != 1 {
			t.Fatalf("idle failure retried or published unexpectedly: %v, %+v", started, published)
		}
		run(snapshotTrigger{caller: "recovery"})
		synctest.Wait()
		if !slices.Equal(published, []refresh{{"post-commit", "last-trigger", 1}, {"recovery", "", 1}}) {
			t.Fatalf("published = %+v, want recovery on next trigger", published)
		}
	})
}
