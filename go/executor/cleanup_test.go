package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
)

// TestHelperSleep is the marked process of the cleanup tests when FLEET_HELPER_SLEEP is set: the test binary itself,
// because macOS hides the environment of Apple's own programs (sleep, tail) from kern.procargs2.
func TestHelperSleep(t *testing.T) {
	if os.Getenv("FLEET_HELPER_SLEEP") == "1" {
		time.Sleep(time.Minute)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestCleanupRunKeepsUnreadableMarkedProcessUnconfirmed(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command(exe(), "-test.run=^TestHelperSleep$")
	cmd.Env = []string{"FLEET_HELPER_SLEEP=1"}
	if err := markRun(cmd, root, "fixture"); err != nil {
		t.Fatal(err)
	}
	child, err := supervise.Spawn(supervise.Spec{Cmd: cmd})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Kill(); _ = child.Wait() })
	original := identity
	t.Cleanup(func() { identity = original })
	identity = func(pid int) (string, error) {
		if pid == child.Pid {
			return "", errors.New("fixture identity read failed")
		}
		return original(pid)
	}
	var unknown identityUnknown
	if n, err := cleanupRun(root, "fixture"); n != 0 || !errors.As(err, &unknown) || unknown.pid != child.Pid {
		t.Fatalf("cleanup signalled %d and returned %v, want unknown identity for PID %d", n, err, child.Pid)
	}
}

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

// Requirement: host readings name swap and the top memory consumers, the test process among them as not Fleet's
// unless marked. Risk: a saturated host is reported without what saturates it.
func TestHostPressureReadings(t *testing.T) {
	var l contract.HostLoad
	hostPressure(&l, &hostCPUSampler{})
	if l.SwapTotal == nil || l.SwapUsed == nil || len(l.Top) == 0 || len(l.Top) > 5 {
		t.Fatalf("%+v", l)
	}
	for i, c := range l.Top {
		if c.Command == "" || strings.Contains(c.Command, "/") || c.Fleet == nil || c.User == nil || (i > 0 && c.MemBytes > l.Top[i-1].MemBytes) {
			t.Fatalf("%d %+v", i, c)
		}
	}
	if a := topAttr(l.Top); strings.Count(a, ",") != len(l.Top)-1 {
		t.Fatal(a)
	}
}

// Requirement: periodic trim removes shared Go build-cache entries older than maxAge while preserving recent entries,
// top-level metadata files, and module caches. Risk: unbounded build cache fills host disk or breaks active builds.
func TestTrimSharedGoCaches(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.Add(-25 * time.Hour)
	fresh := now.Add(-1 * time.Hour)

	buildDir := filepath.Join(root, "go-cache", "projhash", "build")
	modDir := filepath.Join(root, "go-cache", "projhash", "modules")
	os.MkdirAll(filepath.Join(buildDir, "aa"), 0o700)
	os.MkdirAll(filepath.Join(buildDir, "bb"), 0o700)
	os.MkdirAll(modDir, 0o700)

	oldEntry := filepath.Join(buildDir, "aa", "old-entry-d")
	freshEntry := filepath.Join(buildDir, "bb", "fresh-entry-d")
	readme := filepath.Join(buildDir, "README")
	modEntry := filepath.Join(modDir, "mod.zip")

	os.WriteFile(oldEntry, []byte("12345678"), 0o600)
	os.WriteFile(freshEntry, []byte("1234"), 0o600)
	os.WriteFile(readme, []byte("readme"), 0o600)
	os.WriteFile(modEntry, []byte("module"), 0o600)

	os.Chtimes(oldEntry, old, old)
	os.Chtimes(readme, old, old)
	os.Chtimes(modEntry, old, old)
	os.Chtimes(freshEntry, fresh, fresh)

	c := trimSharedGoCaches(root, 24*time.Hour, now)
	if c.bytes != 8 {
		t.Fatalf("trimmed bytes = %d, want 8", c.bytes)
	}
	if _, err := os.Stat(oldEntry); !os.IsNotExist(err) {
		t.Fatalf("old entry still exists: %v", err)
	}
	for _, keep := range []string{freshEntry, readme, modEntry} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s to be kept: %v", keep, err)
		}
	}
}

// Requirement: T-FLT-1232 the legacy account-home Go cache is swept and counted by owner.
// Risk: a Claude account home keeps filling the disk (121 GB on 2026-12-21) unseen, or a link makes the sweep delete elsewhere.
func TestAccountGoCacheSweepAndCount(t *testing.T) {
	fill := func(home string) {
		cache := filepath.Join(home, ".cache", "go-build", "ab")
		if err := os.MkdirAll(cache, 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(cache, "x-a"), []byte("12345678"), 0o600)
	}
	a, b, cred := t.TempDir(), t.TempDir(), t.TempDir()
	fill(a)
	fill(b)
	fill(cred) // a native-current login launches with HOME=credentialHome
	linked, shared := t.TempDir(), t.TempDir()
	fill(shared)
	os.Symlink(filepath.Join(shared, ".cache"), filepath.Join(linked, ".cache"))
	linkedHome := filepath.Join(t.TempDir(), "home")
	os.Symlink(a, linkedHome) // a home that is itself a link is not swept through
	homes := []accountHome{{"claude", a}, {"claude", cred}, {"agy", b}, {"linked", linked}, {"link", linkedHome}}
	got := accountGoCacheBytes(homes)
	if got[accountHome{"claude", a}] != 8 || got[accountHome{"claude", cred}] != 8 || got[accountHome{"agy", b}] != 8 || len(got) != 3 {
		t.Fatalf("counted %v", got)
	}
	e := &executor{}
	if c := e.sweepAccountGoCaches(homes); c.bytes != 24 {
		t.Fatalf("swept %d bytes, want 24", c.bytes)
	}
	for _, h := range []string{a, b, cred} {
		if _, err := os.Lstat(filepath.Join(h, ".cache", "go-build")); !os.IsNotExist(err) {
			t.Fatalf("legacy cache remains in %s: %v", h, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(shared, ".cache", "go-build")); err != nil {
		t.Fatalf("sweep followed a link out of the home: %v", err)
	}
	// The reading keeps what the sweep found, once; a repeated sweep of an unchanged leftover is not added twice.
	if r := e.accountGoCacheReading(homes); r["claude"] != 16 || r["agy"] != 8 || len(r) != 2 {
		t.Fatalf("reading after sweep = %v", r)
	}
	if r := e.accountGoCacheReading(homes); len(r) != 0 {
		t.Fatalf("second reading = %v", r)
	}
	// A leftover a failed sweep found again is counted once; a second home of the same owner still adds its own bytes.
	fill(a)
	e.accountSeen = map[accountHome]float64{{"claude", a}: 8, {"claude", cred}: 5}
	if r := e.accountGoCacheReading([]accountHome{{"claude", a}, {"claude", cred}}); r["claude"] != 13 {
		t.Fatalf("reading of a leftover and a swept second home = %v, want 13", r)
	}
}

// Requirement: T-FLT-1232 the sweep covers every launch home of an account and nothing else (review F3, F7).
// Risk: a native-current login's cache survives, or the cache of a credential home the harness never launches with is
// deleted.
func TestAccountHomesAreLaunchHomes(t *testing.T) {
	dir := t.TempDir()
	h := func(n string) string { return filepath.Join(dir, n) }
	reg := filepath.Join(dir, "accounts.json")
	os.WriteFile(reg, []byte(`{
		"claude": {"harness": "claude", "home": "`+h("c")+`", "credentialAuthority": "native-current", "credentialHome": "`+h("cc")+`"},
		"agy": {"harness": "antigravity", "home": "`+h("a")+`", "credentialAuthority": "native-current", "credentialHome": "`+h("ac")+`"},
		"stale": {"harness": "claude", "home": "`+h("s")+`", "credentialHome": "`+h("sc")+`"},
		"codex": {"harness": "codex", "home": "`+h("x")+`", "credentialHome": "`+h("xc")+`"},
		"relative": {"harness": "claude", "home": "rel"}
	}`), 0o600)
	t.Setenv("FLEET_NATIVE_ACCOUNTS", reg)
	got := accountHomes()
	want := []accountHome{{"agy", h("a")}, {"agy", h("ac")}, {"claude", h("c")}, {"claude", h("cc")}, {"codex", h("x")}, {"stale", h("s")}}
	if !slices.Equal(got, want) {
		t.Fatalf("launch homes = %v, want %v", got, want)
	}
}

// Requirement: T-FLT-1232 Code Mode shells and MCP children keep every project cache variable.
func TestMCPEnvKeepsProjectCache(t *testing.T) {
	for _, v := range projectCacheVars() {
		t.Setenv(v, "/c/"+v)
	}
	env := mcpChildEnv("/bin")
	wrapper := wrapperEnv()
	for _, v := range projectCacheVars() {
		if !slices.Contains(env, v+"=/c/"+v) {
			t.Errorf("MCP child environment lacks %s: %v", v, env)
		}
		if !slices.Contains(wrapper, any(v)) {
			t.Errorf("MCP wrapper env list lacks %s", v)
		}
	}
}
