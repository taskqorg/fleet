package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"fleet/errtrack"
)

// File system and process probes never run on the poll or the heartbeat (fleet-system-management.md#hosts): a denied
// or hung call (a macOS privacy prompt, a hung mount) would hold the host report. The host snapshot (host_snapshot.go)
// probes them; boundedCall bounds a probe that needs the poll's own inputs.

// probeSlowAfter: a probe still running after this long is logged once.
const probeSlowAfter = 10 * time.Second

// slowProbe logs name once if the probe has not finished after probeSlowAfter; call the result when it finishes.
func slowProbe(name string) func() bool {
	return time.AfterFunc(probeSlowAfter, func() {
		fmt.Fprintf(os.Stderr, "executor: %s probe still running after %s; the poll reports it as unknown\n", name, probeSlowAfter)
	}).Stop
}

// boundedCall runs a probe that needs the poll's current inputs: the poll waits at most its bound, and while one call
// is still running (hung) the next poll does not start another and answers unknown at once.
type boundedCall[T any] struct {
	name string
	mu   sync.Mutex
	busy bool
}

func (b *boundedCall[T]) run(bound time.Duration, fn func() T) (T, bool) {
	var zero T
	b.mu.Lock()
	if b.busy {
		b.mu.Unlock()
		return zero, false
	}
	b.busy = true
	b.mu.Unlock()
	got := make(chan T, 1)
	errtrack.Go("poll.bounded."+b.name, func() {
		v := fn()
		b.mu.Lock()
		b.busy = false
		b.mu.Unlock()
		got <- v
	})
	select {
	case v := <-got:
		return v, true
	case <-time.After(bound):
		fmt.Fprintf(os.Stderr, "executor: %s probe did not answer within %s; the poll reports it as unknown\n", b.name, bound)
		return zero, false
	}
}

func (b *boundedCall[T]) isBusy() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.busy
}

// pollProbeBound: the longest a probe on the poll may run.
const pollProbeBound = time.Second

var (
	captureBrokerCall    = &boundedCall[bool]{name: "capture-broker"}
	captureAdmissionCall = &boundedCall[bool]{name: "capture-admission-broker"}
	captureStageCall     = &boundedCall[[]string]{name: "capture-stages"}
)

// captureBrokerReadyBounded: the broker socket check, unknown (false: not advertised) when it does not answer in time.
func captureBrokerReadyBounded() bool {
	v, _ := captureBrokerCall.run(pollProbeBound, captureBrokerReady)
	return v
}

func captureAdmissionReadyBounded() bool {
	v, _ := captureAdmissionCall.run(pollProbeBound, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), pollProbeBound)
		defer cancel()
		// This query cannot redeem a permit or advance the broker clock.
		_, err := queryCaptureCleanup(ctx, "00000000-0000-0000-0000-000000000000",
			"0000000000000000000000000000000000000000000000000000000000000000", 1<<62, dialCaptureBroker)
		return err == nil
	})
	return v
}

// update.json is written by one goroutine at a time; the poll waits for it at most signalWriteBound. While a write
// hangs, later polls skip their write (the next poll after it finishes writes the latest state). The write never
// holds signalMu, so a hung disk never blocks the poll's signal update.
var signalWriteCall = &boundedCall[error]{name: "update-signal"}

const signalWriteBound = 5 * time.Second

func writeUpdateSignalBounded(root string, sig updateSignal) error {
	err, ok := signalWriteCall.run(signalWriteBound, func() error {
		return writeUpdateSignal(root, sig)
	})
	if !ok {
		return fmt.Errorf("update.json write did not finish within %s", signalWriteBound)
	}
	return err
}

// firstPollLog keeps the first poll's log lines in order on one goroutine: the log file is written off the poll.
var (
	firstPollLog     = make(chan func(), 16)
	firstPollLogOnce sync.Once
)

func (e *executor) logFirstPollAsync(event, traceID, outcome string, status int) {
	firstPollLogOnce.Do(func() {
		errtrack.Go("poll.first-log", func() {
			for f := range firstPollLog {
				f()
			}
		})
	})
	select {
	case firstPollLog <- func() { e.logFirstPoll(event, traceID, outcome, status) }:
	default: // the log writer is stuck: the line is dropped, never the poll
	}
}
