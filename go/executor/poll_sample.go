package main

import (
	"fmt"
	"os"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

// File system and process probes never run on the poll or the heartbeat (fleet-system-management.md#hosts): a denied
// or hung call (a macOS privacy prompt, a hung mount) would hold the host report. Each probe runs on its own goroutine,
// one at a time; the poll reads its last value, and a value older than the stale bound is sent as unknown (omitted).

// probeSlowAfter: a probe still running after this long is logged once.
var probeSlowAfter = 10 * time.Second

// slowProbe logs name once if the probe has not finished after probeSlowAfter; call the result when it finishes.
func slowProbe(name string) func() bool {
	return time.AfterFunc(probeSlowAfter, func() {
		fmt.Fprintf(os.Stderr, "executor: %s probe still running after %s; the poll reports it as unknown\n", name, probeSlowAfter)
	}).Stop
}

// pollSample is one cached probe value for the poll.
type pollSample[T any] struct {
	name         string
	every, stale time.Duration

	mu      sync.Mutex
	val     T
	at      time.Time
	running bool
}

// get answers the cached value (ok false when none is younger than stale) and starts a refresh when it is due.
func (s *pollSample[T]) get(probe func() T) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running && (s.at.IsZero() || time.Since(s.at) >= s.every) {
		s.running = true
		errtrack.Go("poll.sample."+s.name, func() {
			stop := slowProbe(s.name)
			v := probe()
			stop()
			s.mu.Lock()
			s.val, s.at, s.running = v, time.Now(), false
			s.mu.Unlock()
		})
	}
	if s.at.IsZero() || time.Since(s.at) > s.stale {
		var zero T
		return zero, false
	}
	return s.val, true
}

// reset drops the cached value (tests).
func (s *pollSample[T]) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var zero T
	s.val, s.at = zero, time.Time{}
}

var (
	toolVersionsSample   = &pollSample[[]contract.ToolVersion]{name: "tool-versions", every: 30 * time.Second, stale: 5 * time.Minute}
	gitConnectionsSample = &pollSample[[]string]{name: "git-connections", every: 15 * time.Second, stale: 2 * time.Minute}
)

// toolVersionsCached: the host tools' versions for the poll; nil (unknown) until a probe answered recently.
func toolVersionsCached() []contract.ToolVersion {
	v, ok := toolVersionsSample.get(toolVersions)
	if !ok {
		return nil
	}
	return v
}

// gitConnectionsCached: the connection names for the poll; nil (unknown) until a read answered recently.
func gitConnectionsCached(dir string) []string {
	v, ok := gitConnectionsSample.get(func() []string { return gitConnections(dir) })
	if !ok {
		return nil
	}
	return v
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

const pollProbeBound = time.Second

var (
	updateStateSample = &pollSample[contract.UpdateStateFile]{name: "update-state", every: 5 * time.Second, stale: 2 * time.Minute}
	rootsSample       = &pollSample[[]string]{name: "project-roots", every: 30 * time.Second, stale: 5 * time.Minute}
	captureBrokerCall = &boundedCall[bool]{name: "capture-broker"}
	captureStageCall  = &boundedCall[[]string]{name: "capture-stages"}
	// captureBrokerProbe is the broker socket check (a var so a test can hang it).
	captureBrokerProbe = captureBrokerReady
)

// updateStateCached: update-state.json for the poll; empty (unknown) until a read answered recently.
func updateStateCached(root string) contract.UpdateStateFile {
	v, _ := updateStateSample.get(func() contract.UpdateStateFile { return localUpdateState(root) })
	return v
}

// reportedRootsCached: the project roots for the poll; nil (unknown) until they were resolved recently.
func reportedRootsCached() []string {
	v, ok := rootsSample.get(reportedRoots)
	if !ok {
		return nil
	}
	return v
}

// captureBrokerReadyBounded: the broker socket check, unknown (false: not advertised) when it does not answer in time.
func captureBrokerReadyBounded() bool {
	v, _ := captureBrokerCall.run(pollProbeBound, captureBrokerProbe)
	return v
}
