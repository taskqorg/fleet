package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"fleet/contract"
)

func TestHostReadinessCacheWorktreeWriteStatesAndInvalidation(t *testing.T) {
	var mu sync.Mutex
	var probeErr error
	started := make(chan struct{}, 4)
	release := make(chan struct{})

	var cache hostReadinessCache
	cache.probeFn = func(sessions, checkoutPath string) error {
		started <- struct{}{}
		<-release
		mu.Lock()
		defer mu.Unlock()
		return probeErr
	}

	reg := map[string]registryEntry{
		"codex-work":  {Harness: "codex", Readiness: "ready", Executable: "/bin/codex"},
		"claude-work": {Harness: "claude", Readiness: "ready", Executable: "/bin/claude"},
		"agy-work":    {Harness: "antigravity", Readiness: "ready", Executable: "/bin/agy"},
	}
	checkout := "/repos/tight"
	targets := []contract.HostReadinessTarget{{Project: "tight", CheckoutPath: &checkout}}
	ver := "1.0.0"
	versions := []contract.HarnessVersion{
		{Harness: "codex", Observed: &ver},
		{Harness: "claude", Observed: &ver},
	}

	t0 := time.Now()
	first := cache.observeAll(t0, "/sessions", versions, reg, targets)
	if len(first) != 2 {
		t.Fatalf("expected 2 worktree-write entries (codex + claude), got %d: %+v", len(first), first)
	}
	for _, e := range first {
		if e.Check != readinessCheckWorktreeWrite || e.State != contract.ReadinessProbeStateNotMeasured || e.Since == nil || *e.Since != t0.UnixMilli() {
			t.Fatalf("expected not-measured with since=%d, got %+v", t0.UnixMilli(), e)
		}
	}

	// Wait for both probes to start, fail them, and release.
	<-started
	<-started
	mu.Lock()
	probeErr = errors.New("read-only")
	mu.Unlock()
	close(release)

	waitIdle := func() {
		t.Helper()
		for range 200 {
			cache.mu.Lock()
			busy := false
			for _, s := range cache.slots {
				if s.busy {
					busy = true
					break
				}
			}
			cache.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("readiness probes did not settle")
	}
	waitIdle()

	failed := cache.observeAll(t0.Add(time.Second), "/sessions", versions, reg, targets)
	for _, e := range failed {
		if e.State != contract.ReadinessProbeStateFailed || deref(e.Cause) != readinessCauseWorktreeReadOnly {
			t.Fatalf("expected failed worktree-root-readonly, got %+v", e)
		}
	}

	// Input change (new harness version) invalidates cache and ignores delayed reply from prior epoch.
	release2 := make(chan struct{})
	cache.probeFn = func(sessions, checkoutPath string) error {
		started <- struct{}{}
		<-release2
		return nil
	}
	ver2 := "1.0.1"
	versions2 := []contract.HarnessVersion{
		{Harness: "codex", Observed: &ver2},
		{Harness: "claude", Observed: &ver2},
	}
	remeasuring := cache.observeAll(t0.Add(2*time.Second), "/sessions", versions2, reg, targets)
	for _, e := range remeasuring {
		if e.State != contract.ReadinessProbeStateNotMeasured {
			t.Fatalf("version change should invalidate and report not-measured, got %+v", e)
		}
	}
	<-started
	<-started
	close(release2)
	waitIdle()

	passed := cache.observeAll(t0.Add(3*time.Second), "/sessions", versions2, reg, targets)
	for _, e := range passed {
		if e.State != contract.ReadinessProbeStatePassed || e.Cause != nil {
			t.Fatalf("expected passed after recovery, got %+v", e)
		}
	}
}

func TestProbeDirWritable(t *testing.T) {
	dir := t.TempDir()
	if err := probeDirWritable(dir); err != nil {
		t.Fatalf("writable temp dir failed: %v", err)
	}
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		ro := filepath.Join(dir, "readonly")
		if err := os.Mkdir(ro, 0500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(ro, 0700)
		if err := probeDirWritable(ro); err == nil {
			t.Fatal("read-only dir unexpectedly passed write probe")
		}
	}
}
