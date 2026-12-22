package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
	"fleet/harnessrelease"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.261111.1", "1.261111.0", true}, {"1.261111.10", "1.261111.9", true}, {"2.250101.0", "1.261231.5", true},
		{"1.261111.0", "1.261111.0", false}, {"1.261110.0", "1.261111.0", false}, {"1.261111.0", "", true},
		{"1.261111.0", "dev", true}, {"dev", "", false}, {"1.261111.01", "", false}, {"0.261111.0", "", false},
		{"v1.261111.0", "", false}, {"1.26111.0", "", false},
	} {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// fixture serves releases signed with a test key; mutate changes what is served.
type fixture struct {
	t        *testing.T
	priv     ed25519.PrivateKey
	files    map[string][]byte // path under /download/ -> body
	served   map[string]int
	override func(path string, n int) []byte // per-request body override
	root     string
	health   map[string]probe // version -> probe answer
	restarts int
	u        *updater
	p        *part
}

func newFixture(t *testing.T) *fixture {
	pub, priv, _ := ed25519.GenerateKey(nil)
	f := &fixture{t: t, priv: priv, files: map[string][]byte{}, served: map[string]int{}, health: map[string]probe{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.served[r.URL.Path]++
		b, ok := f.files[r.URL.Path]
		if f.override != nil {
			if o := f.override(r.URL.Path, f.served[r.URL.Path]); o != nil {
				b, ok = o, true
			}
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	f.u = newUpdater(pub)
	f.u.bugsinkDir = ""
	f.u.base, f.u.target, f.u.window, f.u.tick = srv.URL, "linux-amd64", 50*time.Millisecond, 5*time.Millisecond
	f.root = t.TempDir()
	writableOnCleanup(t, f.root)
	r, err := openReleases(f.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	f.p = &part{r: r, name: "executor", root: f.root, stage: f.root, bins: []string{"fleet-executor"}, st: &State{},
		restart: func() error { f.restarts++; return nil },
		health: func(ver string) probe {
			if p, ok := f.health[ver]; ok {
				return p
			}
			return up
		}}
	return f
}

// release publishes ver; selftest is the exit code of its fleet-executor selftest.
func (f *fixture) release(ver string, selftest int, pins ...[]byte) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, body string, mode int64) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.WriteHeader(&tar.Header{Name: "./config/", Mode: 0o755, Typeflag: tar.TypeDir})
	add("./release.json", `{"version":"`+ver+`"}`, 0o644)
	add("./fleet-executor", "#!/bin/sh\nexit "+string(rune('0'+selftest))+"\n", 0o755)
	if len(pins) > 0 {
		add("./config/harness-pins.json", string(pins[0]), 0o644)
	}
	if len(pins) > 1 {
		add("./config/tool-pins.json", string(pins[1]), 0o644)
	}
	tw.Close()
	gz.Close()
	file := "fleet-" + ver + "-linux-amd64.tgz"
	sum := sha256.Sum256(buf.Bytes())
	sums := []byte(hex.EncodeToString(sum[:]) + "  " + file + "\n")
	at := "/download/v" + ver + "/"
	f.files[at+file], f.files[at+"SHA256SUMS"], f.files[at+"SHA256SUMS.sig"] = buf.Bytes(), sums, ed25519.Sign(f.priv, sums)
}

func (f *fixture) run(target string) *Result {
	r := f.u.cycle(f.p, "on", func() string { return target })
	if r != nil {
		f.p.st.Last = r
	}
	return r
}

func (f *fixture) current() string { return releaseVersion(filepath.Join(f.root, "current")) }

func TestBadSignatureRefused(t *testing.T) {
	f := newFixture(t)
	f.release("1.261111.0", 0)
	f.files["/download/v1.261111.0/SHA256SUMS.sig"][0] ^= 1
	if r := f.run("1.261111.0"); r.State != "refused" || str(r.Error) != "provenance" || f.current() != "" {
		t.Fatalf("%+v", r)
	}
	if r := f.run("1.261111.0"); r != nil {
		t.Fatalf("refused version retried: %+v", r)
	}
}

func TestTransientError(t *testing.T) {
	f := newFixture(t)
	if r := f.run("1.261111.0"); r.State != "error" || len(f.p.st.Refused) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestExecutorHealth(t *testing.T) {
	const version = "1.261111.1"
	for _, c := range []struct {
		name, body string
		state      contract.UpdateState
		outcome    contract.ExecutorProbeOutcome
		status     int64
		attempt    bool
	}{
		{"success", `{"running":"1.261111.1","pollOk":true,"executorStartedAt":1796057875324000}`, "ok", "poll-ok", 0, true},
		{"waiting-network", `{"running":"1.261111.1","pollError":"network","executorStartedAt":1796057875324000}`, "pending", "poll-network", 0, true},
		{"waiting-server", `{"running":"1.261111.1","pollError":"http-503"}`, "pending", "poll-server-error", 503, false},
		{"refused", `{"running":"1.261111.1","pollError":"http-401","executorStartedAt":1796057875324000}`, "refused", "poll-unsuccessful", 401, true},
		{"unavailable", "", "refused", "signal-unavailable", 0, false},
		{"stale-version", `{"running":"1.261111.0","pollOk":true,"executorStartedAt":1796057875324000}`, "refused", "signal-version-mismatch", 0, false},
		{"legacy", `{"running":"1.261111.1","pollOk":true}`, "ok", "poll-ok", 0, false},
		{"malformed-attempt", `{"running":"1.261111.1","pollOk":true,"executorStartedAt":"unknown"}`, "ok", "poll-ok", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.u.window = 0 // Decide on the fixture's one signal read, without a real-time wait.
			f.release("1.261111.0", 0)
			if r := f.run("1.261111.0"); r == nil || r.State != "ok" {
				t.Fatalf("baseline release: %+v", r)
			}
			f.release(version, 0)
			f.p.executorSignal = filepath.Join(t.TempDir(), "update.json")
			if c.body != "" {
				if err := os.WriteFile(f.p.executorSignal, []byte(c.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := f.run(version)
			if r == nil || r.State != c.state {
				t.Fatalf("update health changed: %+v, want %s", r, c.state)
			}
			stateFile := filepath.Join(filepath.Dir(f.p.executorSignal), "update-state.json")
			if err := writeJSON(stateFile, f.p.st, 0o600); err != nil {
				t.Fatal(err)
			}
			var retained State
			if !readJSON(stateFile, &retained) {
				t.Fatal("update state unreadable")
			}
			p := retained.FirstExecutorProbe
			if p == nil || p.Release != version || p.Outcome != c.outcome || p.AttemptAt <= 0 || p.At < p.AttemptAt ||
				(p.ExecutorStartedAt != nil) != c.attempt || (p.Status == nil) != (c.status == 0) || p.Status != nil && *p.Status != c.status {
				t.Fatalf("retained probe: %+v", p)
			}
			if c.state == "refused" && (f.current() != "1.261111.0" || f.restarts != 5) {
				t.Fatalf("rollback: current %s, restart count %d", f.current(), f.restarts)
			}
			if c.state == "pending" {
				f.p.st = &retained
				if err := os.WriteFile(f.p.executorSignal, []byte(`{"running":"1.261111.1","pollOk":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if settled := f.run(version); settled == nil || settled.State != "ok" || retained.FirstExecutorProbe != p || f.restarts != 2 {
					t.Fatalf("pending resume: %+v, probe %+v, restarts %d", settled, retained.FirstExecutorProbe, f.restarts)
				}
			}
		})
	}
}

// Requirement: archives that failed their restore check do not push out the last verified one, and an archive stays while
// its check reads it.
func lastVerifiedPredeployDumpStays(t *testing.T) {
	for _, c := range []struct {
		marks []string // of .1, .2, ... in order
		want  string
	}{
		{[]string{provingMark, ".verified", ".verified", "", ""}, "1 3 5"},
		{[]string{".verified", unprovedMark, unprovedMark}, "1 2 3"}, // .2 still waits for its check
		{[]string{unprovedMark, provingMark, unprovedMark, unprovedMark}, "1 2 3 4"},
		{[]string{overdueMark, unprovedMark, ".verified"}, "2 3"}, // .1 was reported, so it no longer blocks rotation
		{[]string{"", unprovedMark, ".verified"}, "2 3"},
	} {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for i, mark := range c.marks {
			name := fmt.Sprintf("fleet-pre-1.261111.%d.dump", i+1)
			if err := os.WriteFile(filepath.Join(dir, name), []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if mark == overdueMark {
				if err := markPredeployArchive(root, name+overdueMark); err != nil {
					t.Fatal(err)
				}
				mark = unprovedMark
			}
			if mark != "" {
				if err := writeIdentity(root, info, name+mark); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := pruneDumps(dir, &State{}, fmt.Sprintf("1.261111.%d", len(c.marks))); err != nil {
			t.Fatal(err)
		}
		var kept []string
		for i := range c.marks {
			if exists(filepath.Join(dir, fmt.Sprintf("fleet-pre-1.261111.%d.dump", i+1))) {
				kept = append(kept, strconv.Itoa(i+1))
			}
		}
		if got := strings.Join(kept, " "); got != c.want {
			t.Errorf("%q: kept %s, want %s", c.marks, got, c.want)
		}
	}
}

func installedMigrationKeepsItsDump(t *testing.T) {
	dumps := t.TempDir()
	names := []string{
		"fleet-pre-1.261111.0.dump", "fleet-pre-1.261111.1.dump", "fleet-pre-1.261111.10.dump",
		"fleet-pre-1.261111.11-without-event.dump", "fleet-pre-1.261111.11.dump",
		"fleet-pre-1.261111.12.dump", "fleet-pre-1.261111.12.dump.unproved", "unrelated.dump",
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dumps, name), []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	freed, err := pruneDumps(dumps, &State{Refused: map[string]string{"1.261111.12": "unhealthy"}}, "1.261111.11")
	if err != nil || freed == 0 {
		t.Fatalf("pruned bytes = %d, error = %v", freed, err)
	}
	for i, name := range names {
		want := i >= 2 && i <= 4 || i == 7
		if exists(filepath.Join(dumps, name)) != want {
			t.Errorf("retained %s, want %t", name, want)
		}
	}

	pending := "fleet-pre-1.261111.13.dump"
	if err := os.WriteFile(filepath.Join(dumps, pending), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.11"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dumps, names[2])) || !exists(filepath.Join(dumps, pending)) {
		t.Fatal("an unmarked pending dump displaced an installed migration's restore point")
	}
	if !exists(filepath.Join(dumps, pending+".pending")) {
		t.Fatal("the backup from the older updater was never marked pending")
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.11"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dumps, names[2])) || !exists(filepath.Join(dumps, pending)) {
		t.Fatal("a marked pending dump displaced an installed migration's restore point")
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.13"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dumps, names[2])) || exists(filepath.Join(dumps, pending+".pending")) ||
		!exists(filepath.Join(dumps, pending)) {
		t.Fatal("a healthy release did not replace the older restore point")
	}
}

// Requirement: persist the first decisive coordinator failure before trying another start.
func TestCoordinatorFailureRetainedAcrossRollback(t *testing.T) {
	const old, candidate, next = "1.261204.8", "1.261204.12", "1.261204.14"
	const inventedSecret = "invented-secret-from-health"
	const healthy = `{"database":"ok","version":"` + candidate + `"}`
	for _, c := range []struct {
		name, body             string
		health, gateway, guard int
		stage                  contract.CoordinatorFailureStage
		outcome                contract.CoordinatorFailureOutcome
		status                 int64
	}{
		{"coordinator-restart", "", 200, 200, 403, "coordinator-restart", "restart-failed", 0},
		{"sidecar-restart", "", 200, 200, 403, "gateway-origin-guard-restart", "restart-failed", 0},
		{"health-status", inventedSecret, 503, 200, 403, "coordinator-health", "http-status", 503},
		{"database", `{"database":"unreachable","version":"` + candidate + `","secret":"` + inventedSecret + `"}`, 503, 200, 403, "coordinator-health", "database-mismatch", 503},
		{"version", `{"database":"ok","version":"` + old + `","secret":"` + inventedSecret + `"}`, 200, 200, 403, "coordinator-health", "version-mismatch", 0},
		{"incomplete-health", `{"database":"unreachable","secret":"` + inventedSecret + `"}`, 200, 200, 403, "coordinator-health", "unknown", 0},
		{"unknown", `{"database":"unknown","version":"` + inventedSecret + `"}`, 200, 200, 403, "coordinator-health", "unknown", 0},
		{"gateway", healthy, 200, 502, 403, "gateway-health", "http-status", 502},
		{"guard", healthy, 200, 200, 404, "origin-guard", "http-status", 404},
		{"unavailable-guard", healthy, 200, 200, 0, "origin-guard", "unavailable", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.u.window = 0
			f.p.name = "coordinator"
			f.release(old, 0)
			if r := f.run(old); r == nil || r.State != "ok" {
				t.Fatalf("baseline: %+v", r)
			}
			f.release(candidate, 0)
			f.release(next, 0)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status, body := c.health, c.body
				switch r.URL.Path {
				case "/gateway":
					status, body = c.gateway, inventedSecret
				case "/guard":
					status, body = c.guard, inventedSecret
				}
				w.WriteHeader(status)
				w.Write([]byte(body))
			}))
			defer srv.Close()
			f.u.coordURL, f.u.gatewayURL, f.u.guardURL = srv.URL+"/health", srv.URL+"/gateway", srv.URL+"/guard"
			if c.guard == 0 {
				f.u.guardURL = "invalid://guard/" + inventedSecret
			}
			stateFile := filepath.Join(t.TempDir(), "pds18-state.json")
			state := contract.Pds18StateFile{}
			f.p.st = &state.Coordinator
			f.p.saveState = func() error { return writeJSON(stateFile, state, 0o644) }
			f.p.coordinatorHealth = f.u.coordinatorHealth
			f.p.restart = func() error {
				f.restarts++
				switch f.restarts {
				case 2:
					if c.outcome == "restart-failed" {
						return coordinatorRestartFailure(c.stage)
					}
				case 3:
					var saved contract.Pds18StateFile
					if !readJSON(stateFile, &saved) || saved.Coordinator.FirstCoordinatorFailure == nil ||
						saved.Coordinator.FirstCoordinatorFailure.Stage != c.stage {
						t.Errorf("first failure missing before retry: %+v", saved.Coordinator.FirstCoordinatorFailure)
					}
					f.u.coordURL = "invalid://health/" + inventedSecret
				}
				return nil
			}
			if result := f.run(candidate); result == nil || result.State != "refused" || str(result.Error) != "unhealthy" ||
				f.current() != old || f.restarts != 5 || f.run(candidate) != nil {
				t.Fatalf("rollback or refusal changed: %+v, current=%s, restarts=%d", result, f.current(), f.restarts)
			}
			var saved contract.Pds18StateFile
			if !readJSON(stateFile, &saved) {
				t.Fatal("no durable diagnosis")
			}
			got := saved.Coordinator.FirstCoordinatorFailure
			if got == nil || got.Release != candidate || got.Stage != c.stage || got.Outcome != c.outcome ||
				got.AttemptAt <= 0 || got.At < got.AttemptAt || (got.Status == nil) != (c.status == 0) ||
				got.Status != nil && *got.Status != c.status {
				t.Fatalf("retained failure: %+v", got)
			}
			data, err := os.ReadFile(stateFile)
			if err != nil || bytes.Contains(data, []byte(inventedSecret)) {
				t.Fatalf("expected readable state without raw evidence: %v", err)
			}
			if result := f.run(next); result == nil || result.State != "refused" {
				t.Fatalf("subsequent candidate: %+v", result)
			}
			if !readJSON(stateFile, &saved) || saved.Coordinator.FirstCoordinatorFailure.Release != next ||
				saved.Coordinator.FirstCoordinatorFailure.Outcome != "unavailable" {
				t.Fatalf("new candidate did not replace the evidence: %+v", saved.Coordinator.FirstCoordinatorFailure)
			}
		})
	}
}

func TestCoordinatorReadinessRecovery(t *testing.T) {
	const candidate = "1.261204.14"
	u := newUpdater(nil)
	u.tick = 0
	now := time.Unix(1796057900, 0)
	u.now = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	var healthChecks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if healthChecks.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(`{"database":"ok","version":"` + candidate + `"}`))
		case "/guard":
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	u.coordURL, u.gatewayURL, u.guardURL = srv.URL+"/health", srv.URL+"/gateway", srv.URL+"/guard"
	p := &part{coordinatorHealth: u.coordinatorHealth}
	if result, _, failure := u.probe(p, candidate); result != up || failure != nil || healthChecks.Load() != 2 {
		t.Fatalf("transient health failure must clear within the same start: %v, %+v", result, failure)
	}
}

// Exercise the install path with its real proof selection and a stubbed dump.
func migrationNeedsUsableDump(t *testing.T) {
	const version = "1.261111.0"
	// A fixed clock behind the wall clock: every marker the fixture writes gets its time set explicitly, so no subtest
	// depends on when it runs (a wall-clock minute boundary used to put a fresh .verified proof after now).
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, carried, snapshot, invalidate, reliesOn string
		age                                           time.Duration
		dump                                          bool
	}{
		{name: "all applied", carried: "1"},
		{name: "recent nightly", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump"},
		{name: "stale", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: 24*time.Hour + time.Second, dump: true},
		{name: "unproved", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "missing", dump: true},
		{name: "replaced", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "changed", dump: true},
		{name: "pending archive", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-1.261110.3.dump", age: time.Hour, invalidate: "pending", dump: true},
		{name: "fresh even when verified", carried: "1\n2 reuse-safe\n3", snapshot: "daily/fleet-20261211.dump", age: time.Hour, dump: true},
		{name: "unreadable list", dump: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.p.dump = true
			f.u.backupDir = t.TempDir()
			f.u.now = func() time.Time { return now }
			writeArchive := func(relative string, age time.Duration, invalidate string) {
				t.Helper()
				file := filepath.Join(f.u.backupDir, relative)
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("archive"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, now.Add(-age), now.Add(-age)); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if invalidate != "missing" {
					if err := os.WriteFile(file+".verified", []byte(archiveIdentity(info)), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(file+".verified", now.Add(-age), now.Add(-age)); err != nil {
						t.Fatal(err)
					}
				}
				if invalidate == "changed" {
					if err := os.WriteFile(file, []byte("different archive"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if invalidate == "pending" {
					if err := os.WriteFile(file+".pending", nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if c.snapshot != "" {
				writeArchive(c.snapshot, c.age, c.invalidate)
			}
			var dumped bool
			var relied string
			f.u.backupReport = func(job, status, detail string) error {
				if job != "pre-deploy-reuse" || status != "ok" {
					t.Fatalf("wrong reuse receipt: %s %s %s", job, status, detail)
				}
				relied = detail
				return nil
			}
			f.u.dumpCmd = func(ver, file string) error {
				dumped = true
				if filepath.Base(file) != "fleet-pre-"+ver+".dump" {
					t.Fatalf("wrong archive name: %s", file)
				}
				return nil
			}
			f.u.migrates = func(string) (backupMode, error) { return migrationBackup(c.carried, "1") }
			f.release(version, 0)
			r := f.run(version)
			wantReceipt := ""
			if c.reliesOn != "" {
				wantReceipt = "release=" + version + " archive=" + c.reliesOn
			}
			if r.State != "ok" || dumped != c.dump || relied != wantReceipt {
				t.Fatalf("%+v, dumped=%t want %t, reused=%q want %q", r, dumped, c.dump, relied, wantReceipt)
			}
		})
	}
}

// Own test O7: an update installs only what fits and runs, and leaves the files of a running worker.
func TestInstall(t *testing.T) {
	t.Run("UI for its backend", uiNeedsItsBackend)
	t.Run("staged UI", stagedUIIsCheckedAgain)
	t.Run("agent program", harnessMustRun)
	t.Run("tool pin", badToolPinDoesNotHoldTheRelease)
	t.Run("running worker", runningWorkerKeepsItsRelease)
}

// A release whose pinned CLI does not run here (another version, a failed start) is refused and the
// host stays on its release; one that answers its version installs.
func harnessMustRun(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root does not run vendor CLIs")
	}
	for _, c := range []struct {
		name, script, state string
	}{
		{"answers", "#!/bin/sh\necho 'cli 1.2.3'\n", "ok"},
		{"other version", "#!/bin/sh\necho 'cli 1.2.2'\n", "refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(c.script)) }))
			t.Cleanup(tls.Close)
			f.u.client = tls.Client()
			vendorOrigins(t, tls.URL)
			sum := sha256.Sum256([]byte(c.script))
			asset := `{"version":"1.2.3","url":"` + tls.URL + `/cli","sha256":"` + hex.EncodeToString(sum[:]) + `"}`
			pins := `{"enabled":true,"targets":{"linux-amd64":{"codex":` + asset + `,"claude":` + asset + `,"antigravity":` + asset + `}}}`
			f.release("1.261111.0", 0, []byte(pins))
			r := f.run("1.261111.0")
			if r == nil || string(r.State) != c.state || c.state == "refused" && (!strings.Contains(str(r.Error), "harness-version") || f.current() != "") {
				t.Fatalf("%+v current %q", r, f.current())
			}
		})
	}
}

// Risk: one bad tool pin holds every release back.
func badToolPinDoesNotHoldTheRelease(t *testing.T) {
	f := newFixture(t)
	payload := []byte("#!/bin/sh\necho v26.1.0\n")
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(payload) }))
	t.Cleanup(tls.Close)
	f.u.client = tls.Client()
	vendorOrigins(t, tls.URL)
	sum := sha256.Sum256(payload)
	pins := []string{}
	for _, name := range harnessrelease.Tools.Names {
		pins = append(pins, `"`+name+`":{"version":"26.1.1","url":"`+tls.URL+`/tool","sha256":"`+hex.EncodeToString(sum[:])+`"}`)
	}
	f.release("1.261111.0", 0, []byte(`{"enabled":false}`), []byte(`{"enabled":true,"targets":{"linux-amd64":{`+strings.Join(pins, ",")+`}}}`))
	if r := f.run("1.261111.0"); r == nil || r.State != "ok" || f.current() != "1.261111.0" {
		t.Fatalf("%+v current %q", r, f.current())
	}
	if exists(filepath.Join(f.root, "tools", "node", hex.EncodeToString(sum[:]))) {
		t.Fatal("a tool of another version was installed")
	}
}

// vendorOrigins lets every component download from a test server for the test's duration.
func vendorOrigins(t *testing.T, url string) {
	for _, k := range harnessrelease.Kinds {
		saved := maps.Clone(k.Origins)
		for name := range k.Origins {
			k.Origins[name] = url + "/"
		}
		t.Cleanup(func() { maps.Copy(k.Origins, saved) })
	}
}

// writableOnCleanup gives the owner write permission on every directory under dir before the test's TempDir cleanup, as
// cached payloads have read-only directories.
func writableOnCleanup(t *testing.T, dir string) {
	t.Cleanup(func() {
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(path, 0o755)
			}
			return nil
		})
	})
}

func runningWorkerKeepsItsRelease(t *testing.T) {
	f := newFixture(t)
	dataDir := t.TempDir()
	f.p.dataDir = dataDir

	f.release("1.261111.0", 0)
	if r := f.run("1.261111.0"); r == nil || string(r.State) != "ok" {
		t.Fatalf("first install: %+v", r)
	}
	locksDir := filepath.Join(dataDir, "active-releases")
	if err := os.MkdirAll(locksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(locksDir, "1.261111.0.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	f.release("1.261111.1", 0)
	f.release("1.261111.2", 0)
	if r := f.run("1.261111.1"); r == nil || string(r.State) != "ok" {
		t.Fatalf("second install: %+v", r)
	}
	if r := f.run("1.261111.2"); r == nil || string(r.State) != "ok" {
		t.Fatalf("third install: %+v", r)
	}
	// 1.261111.0 is no longer current/previous, but must remain on disk while LOCK_SH is held.
	if _, err := os.Stat(filepath.Join(f.root, "1.261111.0")); err != nil {
		t.Fatalf("pinned release pruned while lock held: %v", err)
	}
	if got := activeReleaseLocks(dataDir); !got["1.261111.0"] {
		t.Fatalf("activeReleaseLocks = %v, want 1.261111.0", got)
	}

	// Releasing LOCK_SH lets the next cycle prune 1.261111.0 and clean up its lock file.
	lf.Close()
	f.release("1.261111.3", 0)
	if r := f.run("1.261111.3"); r == nil || string(r.State) != "ok" {
		t.Fatalf("fourth install: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(f.root, "1.261111.0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpinned release still exists: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale release lock still exists: %v", err)
	}
}
