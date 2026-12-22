package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: the /tmp sweep removes only old entries of the executor user that hold no socket. Risk: a live
// program's endpoint or a fresh cache is removed under it.
func TestSweepTmp(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sweep") // short: a socket path is limited to about 100 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	old := time.Now().Add(-48 * time.Hour)
	for _, d := range []string{"stale/a", "fresh/a", "sock"} {
		os.MkdirAll(filepath.Join(dir, d), 0o700)
	}
	os.WriteFile(filepath.Join(dir, "stale/a/f"), []byte("12345"), 0o600)
	os.Chmod(filepath.Join(dir, "stale/a"), 0o500) // read-only, as a Go module cache is
	os.WriteFile(filepath.Join(dir, "fresh/a/f"), nil, 0o600)
	l, err := net.Listen("unix", filepath.Join(dir, "sock", "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	filepath.Walk(dir, func(p string, _ os.FileInfo, _ error) error {
		if !strings.HasPrefix(p, filepath.Join(dir, "fresh/a/f")) {
			os.Chtimes(p, old, old)
		}
		return nil
	})
	c := sweepTmp(dir, 24*time.Hour, time.Now())
	if c.dirs != 1 || c.bytes != 5 {
		t.Fatalf("%+v", c)
	}
	for d, want := range map[string]bool{"stale": false, "fresh": true} {
		if _, err := os.Stat(filepath.Join(dir, d)); (err == nil) != want {
			t.Fatal(d, err)
		}
	}
}

// Requirement: the sweep removes a session directory only when it holds no worktree (or set-aside copy), its session
// has no journaled launch and nothing changed in it for the age. Risk: a session's work or a running turn's files go.
func TestSweepSessions(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	for _, d := range []string{"done/input", "fresh", "busy", "wt/worktree", "aside/worktree.stale-1", "ws/workspaces/k/worktree", "collision", ".sweep-collision/protected"} {
		os.MkdirAll(filepath.Join(root, d), 0o700)
	}
	os.WriteFile(filepath.Join(root, "done/input/f"), []byte("12345"), 0o600)
	os.MkdirAll(filepath.Join(root, "done/go-cache/x"), 0o700)
	os.Chmod(filepath.Join(root, "done/go-cache/x"), 0o500) // read-only, as a Go module cache is
	filepath.Walk(root, func(p string, _ os.FileInfo, _ error) error {
		if !strings.HasPrefix(p, filepath.Join(root, "fresh")) && !strings.HasPrefix(p, filepath.Join(root, ".sweep-collision")) {
			os.Chtimes(p, old, old)
		}
		return nil
	})
	diagnostic := &inventoryDiagnostic{host: "windows-fixture", secret: []byte("invented-fixture-key")}
	roots := []string{root, filepath.Join(root, "missing")}
	c := sweepSessions(roots, func(s string) contract.InventoryOutcome {
		if s == "busy" {
			return contract.InventoryOutcomeBusyLaunch
		}
		return ""
	}, 24*time.Hour, time.Now(), diagnostic)
	if c.dirs != 1 || c.bytes != 5 {
		t.Fatalf("%+v", c)
	}
	for d, want := range map[string]bool{"done": false, "fresh": true, "busy": true, "wt": true, "aside": true, "ws": true} {
		if _, err := os.Stat(filepath.Join(root, d)); (err == nil) != want {
			t.Fatal(d, err)
		}
	}
	takeInventory(roots, diagnostic)
	outcomes := make(map[string]contract.InventorySweepOutcome)
	for _, r := range diagnostic.sample.Sweep {
		outcomes[r.Key] = r.Outcome
	}
	removed := diagnostic.key(filepath.Join(root, "done"))
	failed := diagnostic.key(filepath.Join(root, "collision"))
	if diagnostic.incomplete || outcomes[removed] != contract.InventorySweepOutcomeRemoved ||
		outcomes[failed] != contract.InventorySweepOutcomeRenameFailed {
		t.Fatalf("ordinary sweep evidence: %+v", diagnostic.sample.Sweep)
	}
	for _, d := range diagnostic.sample.Directories {
		if d.Key == removed {
			t.Fatal("removed directory still in post-sweep census")
		}
	}
}

// Requirement: a session counts as busy while it has an open command (preparing) or a journaled launch. Risk: the sweep
// removes the directory a new turn is preparing into.
func TestSessionBusy(t *testing.T) {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := &executor{db: db}
	db.Exec(`INSERT INTO commands(id,body) VALUES('c1','{"sessionId":"prep"}'),('c2','{"sessionId":"done"}')`)
	db.Exec(`UPDATE commands SET terminal=1 WHERE id='c2'`)
	db.Exec(`INSERT INTO launches(execution,command,session) VALUES('x','c3','run'),('y','c1','prep')`)
	db.Exec(`INSERT INTO commands(id,body) VALUES('c4','{"executionId":"host-job"}')`)
	for s, want := range map[string]contract.InventoryOutcome{
		"prep": contract.InventoryOutcomeBusyLaunchAndCommand, "run": contract.InventoryOutcomeBusyLaunch,
		"host-job": contract.InventoryOutcomeBusyCommand, "done": "", "none": "",
	} {
		if got := e.sessionCleanupBlock(s); got != want || e.sessionBusy(s) != (want != "") {
			t.Errorf("session %s: guard = %q, want %q", s, got, want)
		}
	}
	db.Close()
	if got := e.sessionCleanupBlock("prep"); got != contract.InventoryOutcomeJournalReadError || !e.sessionBusy("prep") {
		t.Fatalf("closed journal: guard = %q, want journal-read-error and busy", got)
	}
}

// The account cache sweep must not follow a link out of the home and delete files that belong to something else.
func TestAccountGoCacheSweepStaysInHome(t *testing.T) {
	outside, linked := t.TempDir(), t.TempDir()
	noErr(t, os.MkdirAll(filepath.Join(outside, ".cache", "go-build"), 0o700))
	noErr(t, os.Symlink(filepath.Join(outside, ".cache"), filepath.Join(linked, ".cache")))
	home := filepath.Join(t.TempDir(), "home")
	noErr(t, os.Symlink(outside, home))
	(&executor{}).sweepAccountGoCaches([]accountHome{{"claude", linked}, {"claude", home}})
	if !exists(filepath.Join(outside, ".cache", "go-build")) {
		t.Fatal("the sweep followed a link out of the home")
	}
}
