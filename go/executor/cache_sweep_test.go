package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func projectHash(p string) string { s := sha256.Sum256([]byte(p)); return hex.EncodeToString(s[:]) }

// cacheFile writes size bytes at <root>/go-cache/<hash(project)>/<rel> with the given age.
func cacheFile(t *testing.T, root, project, rel string, size int, age time.Duration) {
	t.Helper()
	p := filepath.Join(root, "go-cache", projectHash(project), rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-age)
	os.Chtimes(p, ts, ts)
}

func withFree(t *testing.T, free float64) {
	old := hostVolumeRead
	hostVolumeRead = func(string) (*float64, *float64) { return new(free), new(1e12) }
	t.Cleanup(func() { hostVolumeRead = old })
}


func newJournalExecutor(t *testing.T) *executor {
	t.Helper()
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &executor{db: db}
}

// Requirement: T-FLT-1234 the free-space reserve evicts registry entries oldest first, in eviction order, until restored,
// and the ledger reports bytes per category. Risk: the sweep stops short, deletes past the reserve, or takes modules
// before build. The volume is 1e12 bytes: floor 5e10, reserve 1e11.
func TestEvictStopsAtReserveAndOrdersTiers(t *testing.T) {
	root := t.TempDir()
	withFree(t, 100e9-100)
	e := newJournalExecutor(t)
	cacheFile(t, root, "p", "modules/m", 60, 30*time.Hour) // oldest overall, but tier 2
	cacheFile(t, root, "p", "path/x", 60, 20*time.Hour)
	cacheFile(t, root, "p", "build/aa/new", 60, time.Hour)
	cacheFile(t, root, "p", "build/bb/old", 60, 3*time.Hour)
	c := e.evictForReserve(root, 2)
	b := filepath.Join(root, "go-cache", projectHash("p"))
	// 100 needed: build/bb/old (60) then build/aa/new (60) = 120 >= 100; stops before path.
	if exists(filepath.Join(b, "build/bb/old")) || exists(filepath.Join(b, "build/aa/new")) || !exists(filepath.Join(b, "path/x")) {
		t.Fatalf("eviction order wrong: %v", c.byCategory)
	}
	// Next pass at 100 needed again: path first, then modules.
	withFree(t, 100e9-100)
	cacheFile(t, root, "p", "build/cc/z", 10, time.Hour)
	c = e.evictForReserve(root, 2)
	if exists(filepath.Join(b, "path/x")) || exists(filepath.Join(b, "modules/m")) || c.byCategory["path"] != 60 || c.byCategory["modules"] != 60 || c.byCategory["build"] != 10 {
		t.Fatalf("tiers = %v", c.byCategory)
	}
	// Reserve restored: nothing evicted.
	withFree(t, 200e9)
	cacheFile(t, root, "p", "build/dd/y", 10, time.Hour)
	if c = e.evictForReserve(root, 2); c.bytes != 0 {
		t.Fatal("evicted above the reserve")
	}
}

// Requirement: T-FLT-1234 modules/ and path/ are evicted only while no run of the project is in the journal.
// Risk: a live build loses its module cache mid-run.
func TestEvictSkipsLiveProjectExclusiveDirs(t *testing.T) {
	root := t.TempDir()
	withFree(t, 100e9-1000)
	e := newJournalExecutor(t)
	cacheFile(t, root, "live", "modules/m", 60, time.Hour)
	cacheFile(t, root, "live", "path/x", 60, time.Hour)
	cacheFile(t, root, "idle", "modules/m", 60, 2*time.Hour)
	e.db.Exec(`INSERT INTO commands(id,body) VALUES('c','{"payload":{"projectId":"live"}}')`)
	e.db.Exec(`INSERT INTO launches(execution,command,session) VALUES('x','c','s')`)
	c := e.evictForReserve(root, 2)
	live := filepath.Join(root, "go-cache", projectHash("live"))
	if !exists(filepath.Join(live, "modules/m")) || !exists(filepath.Join(live, "path/x")) {
		t.Fatal("live project's exclusive caches were evicted")
	}
	if exists(filepath.Join(root, "go-cache", projectHash("idle"), "modules/m")) || c.byCategory["modules"] != 60 {
		t.Fatalf("idle project not evicted: %v", c.byCategory)
	}
}

// Requirement: T-FLT-1234 the urgent sweep re-arms each pass and escalates one tier, at most once an hour.
func TestUrgentSweepEscalatesAcrossPasses(t *testing.T) {
	now := time.Now()
	old := sweepClock
	t.Cleanup(func() { sweepClock = old })
	sweepClock = func() time.Time { return now }
	var e executor
	var tiers []int
	read := func() (*float64, *float64) { return new(10e9), new(1e12) }
	sweep := func(_ int64, tier int) { tiers = append(tiers, tier) }
	pass := func() { e.placementDisk(read, sweep) }
	pass()
	pass() // same hour: re-armed, same tier
	now = now.Add(61 * time.Minute)
	pass()
	now = now.Add(61 * time.Minute)
	pass()
	now = now.Add(61 * time.Minute)
	pass() // capped at the last tier
	want := []int{0, 0, 1, 2, 2}
	if len(tiers) != len(want) {
		t.Fatalf("tiers = %v", tiers)
	}
	for i := range want {
		if tiers[i] != want[i] {
			t.Fatalf("tiers = %v, want %v", tiers, want)
		}
	}
}

// Requirement: T-FLT-1234 every projectCacheEnv folder is in the registry. Risk: a new cache grows unbounded.
func TestBoundedDirsCoverProjectCacheEnv(t *testing.T) {
	have := map[string]bool{}
	for _, b := range boundedDirs {
		have[b.sub] = true
	}
	for _, kv := range projectCacheEnv {
		if !have[kv[1]] {
			t.Errorf("%s (%s) has no boundedDirs entry", kv[1], kv[0])
		}
	}
}

// Requirement: T-FLT-1234 WSL runs fstrim after a sweep that freed bytes; a refusal is reported, not fatal.
func TestWSLFstrimAfterFreeingBytes(t *testing.T) {
	oldH, oldR := wslHost, runFstrim
	t.Cleanup(func() { wslHost, runFstrim = oldH, oldR })
	wslHost = func() bool { return true }
	calls := 0
	var fail error
	runFstrim = func(string) error { calls++; return fail }
	var c cleanupLedger
	c.trimVolume("/r")
	if calls != 0 {
		t.Fatal("fstrim ran with nothing freed")
	}
	c.freed("build", 5)
	c.trimVolume("/r")
	if calls != 1 || c.fstrim != "ok" {
		t.Fatalf("calls=%d fstrim=%q", calls, c.fstrim)
	}
	fail = errString("fstrim: /r: the discard operation failed: Operation not permitted")
	c.trimVolume("/r")
	if c.fstrim != "refused" {
		t.Fatalf("fstrim = %q", c.fstrim)
	}
	wslHost = func() bool { return false }
	calls = 0
	c.trimVolume("/r")
	if calls != 0 {
		t.Fatal("fstrim ran off WSL")
	}
}

type errString string

func (e errString) Error() string { return string(e) }
