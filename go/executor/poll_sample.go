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
