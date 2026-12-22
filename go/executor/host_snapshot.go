package main

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

// The host snapshot (fleet-system-management.md#hosts): everything the host report reads from files, processes or
// other services is probed here, on one background refresher, each probe under its own bound. The poll and the
// heartbeat only serialize the latest snapshot; a field no probe answered within snapshotStale is sent as unknown
// (omitted). TestPollPathReachesNoFileAccess holds the poll to that statically.

const (
	snapshotEvery = 5 * time.Second
	snapshotStale = 2 * time.Minute
)

// snapshotBound: the longest one probe may run before its field is sent as unknown. A variable only so tests can
// shorten it.
var snapshotBound = 2 * time.Second

type snapField[T any] struct {
	v    T
	at   time.Time
	call boundedCall[T]
}

type storeSample struct {
	reports []contract.StoreReport
	trace   json.RawMessage
}

type hostSnapshot struct {
	mu          sync.Mutex
	versions    snapField[[]contract.HarnessVersion]
	caps        snapField[[]string]
	antigravity snapField[*contract.AntigravitySandboxProbe]
	stores      snapField[storeSample]
	roots       snapField[[]string]
	hostPaths   snapField[[]string]
	tools       snapField[[]contract.ToolVersion]
	gitConns    snapField[[]string]
	readiness   snapField[[]contract.HostReadinessEntry]
	load        snapField[*contract.HostLoad]
	update      snapField[contract.UpdateStateFile]
}

// probeField runs one probe under bound and keeps its answer; a probe that does not answer leaves the field to age.
func probeField[T any](s *hostSnapshot, f *snapField[T], name string, bound time.Duration, probe func() T) (T, bool) {
	f.call.name = name
	v, ok := f.call.run(bound, probe)
	if ok {
		s.mu.Lock()
		f.v, f.at = v, time.Now()
		s.mu.Unlock()
	}
	return v, ok
}

// fresh answers the field's value when a probe answered it within snapshotStale.
func fresh[T any](s *hostSnapshot, f *snapField[T]) (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.at.IsZero() || time.Since(f.at) > snapshotStale {
		var zero T
		return zero, false
	}
	return f.v, true
}

// refreshSnapshot probes every field once.
func (e *executor) refreshSnapshot() {
	s := &e.snapshot
	versions, vok := probeField(s, &s.versions, "harness-versions", snapshotBound, managedVersions)
	if vok {
		probeField(s, &s.caps, "capabilities", snapshotBound, func() []string {
			ready, _ := e.productionBrowserStatus()
			caps := capabilities(e.browserCapabilityReady(ready != nil && *ready), versions)
			return caps
		})
		probeField(s, &s.antigravity, "antigravity-probe", journalReadTimeout+snapshotBound, func() *contract.AntigravitySandboxProbe {
			return e.antigravitySandboxProbe(versions)
		})
		probeField(s, &s.readiness, "readiness", snapshotBound, func() []contract.HostReadinessEntry {
			return e.observeReadiness(versions)
		})
	}
	probeField(s, &s.stores, "stores", 3*time.Second, func() storeSample {
		r, t := e.stores()
		return storeSample{r, t}
	})
	probeField(s, &s.roots, "project-roots", snapshotBound, reportedRoots)
	probeField(s, &s.hostPaths, "host-paths", snapshotBound, observeHostPaths)
	probeField(s, &s.tools, "tool-versions", snapshotBound, toolVersions)
	probeField(s, &s.gitConns, "git-connections", snapshotBound, func() []string { return gitConnections(connectionsDir()) })
	probeField(s, &s.load, "host-load", snapshotBound, e.sampleHostLoad)
	probeField(s, &s.update, "update-state", snapshotBound, func() contract.UpdateStateFile { return localUpdateState(e.root) })
}

// startSnapshot refreshes the snapshot until ctx ends.
func (e *executor) startSnapshot(ctx context.Context) {
	errtrack.Go("host.snapshot", func() {
		t := time.NewTicker(snapshotEvery)
		defer t.Stop()
		for {
			e.refreshSnapshot()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}
