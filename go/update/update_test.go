package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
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

func TestHeld(t *testing.T) {
	f := newFixture(t)
	f.u.now = func() time.Time { return time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC) }
	for _, c := range []struct {
		au   string
		held bool
	}{{"on", false}, {"off", true}, {"2026-11-13T09:00:00Z", true}, {"2026-11-11T09:00:00Z", false}, {"", false}} {
		if f.u.held(c.au) != c.held {
			t.Errorf("held(%q) != %v", c.au, c.held)
		}
	}
	f.release("1.261111.0", 0)
	if r := f.u.cycle(f.p, "off", func() string { return "1.261111.0" }); r.State != "held" || f.current() != "" {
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

func TestPruneDumpsWithUnobservedReleaseHealth(t *testing.T) {
	dir := t.TempDir()
	write := func(ver string) string {
		t.Helper()
		name := filepath.Join(dir, "fleet-pre-"+ver+".dump")
		if err := os.WriteFile(name, []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	older := write("1.261111.10")
	previous := write("1.261111.11")
	unclassified := write("1.261111.12")
	latest := write("1.261111.13")
	if _, err := pruneDumps(dir, &State{}); err != nil {
		t.Fatal(err)
	}
	if !exists(unclassified + ".unknown") {
		t.Fatal("uncertain legacy dump status did not survive the pass")
	}
	if _, err := pruneDumps(dir, &State{}, "1.261111.13"); err != nil {
		t.Fatal(err)
	}
	if !exists(older) || !exists(previous) || !exists(unclassified) {
		t.Fatal("one healthy release displaced an uncertain legacy restore point")
	}
	next := write("1.261111.14")
	if _, err := pruneDumps(dir, &State{}, "1.261111.14", "1.261111.13"); err != nil {
		t.Fatal(err)
	}
	if exists(older) || exists(previous) || exists(unclassified) || exists(unclassified+".unknown") ||
		!exists(latest) || !exists(next) {
		t.Fatal("uncertain legacy dumps did not yield to two newer completed restore points")
	}
}

// Requirement: archives that failed their restore check do not push out the last verified one, and an archive stays while
// its check reads it.
func TestPruneDumpsKeepsVerified(t *testing.T) {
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

func TestPruneDumps(t *testing.T) {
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
	replaced := "fleet-pre-1.261111.14.dump"
	if err := os.WriteFile(filepath.Join(dumps, replaced), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.13"); err != nil {
		t.Fatal(err)
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.15", "1.261111.13"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dumps, replaced)) || exists(filepath.Join(dumps, replaced+".pending")) ||
		!exists(filepath.Join(dumps, pending)) {
		t.Fatal("a superseded dump stayed or a completed restore point was removed")
	}
	link := filepath.Join(t.TempDir(), "pre-deploy")
	if err := os.Symlink(dumps, link); err != nil {
		t.Fatal(err)
	}
	if _, err := pruneDumps(link, &State{Refused: map[string]string{"1.261111.13": "unhealthy"}}); err == nil ||
		!exists(filepath.Join(dumps, pending)) {
		t.Fatal("retention followed a symlink outside the backup directory")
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

// A failed load removes the unit so the next run retries; an unchanged unit runs nothing.
func TestLoadTrigger(t *testing.T) {
	var ran int
	fail := true
	old, oldWait := runTrigger, triggerWait
	defer func() { runTrigger, triggerWait = old, oldWait }()
	triggerWait = 0
	runTrigger = func(argv []string) error {
		ran++
		if fail && argv[0] == "load" {
			return os.ErrPermission
		}
		return nil
	}
	tr := &trigger{file: filepath.Join(t.TempDir(), "u"), body: []byte("x"), load: []step{{argv: []string{"out"}, tolerate: true}, {argv: []string{"load"}, retry: 3}}}
	loadTrigger(tr)
	if exists(tr.file) || ran != 4 {
		t.Fatalf("failed load: file kept or %d runs (want 1 + 3 retries)", ran)
	}
	fail, ran = false, 0
	loadTrigger(tr)
	loadTrigger(tr)
	if !exists(tr.file) || ran != 2 {
		t.Fatalf("load then unchanged: %d runs, want 2", ran)
	}
}

// Requirement: latest.json is a conditional GET (delivery pipeline, section 6): the ETag persists on disk across
// runs, an unchanged file is answered from the cache on 304, and a changed ETag replaces it.
func TestLatestConditionalGet(t *testing.T) {
	etag, body, served, matched := `"one"`, `{"version":"1.261112.1"}`, 0, 0
	asset := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		if etag != "" && r.Header.Get("If-None-Match") == etag {
			matched++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Last-Modified", "Thu, 12 Nov 2026 09:28:29 GMT")
		w.Write([]byte(body))
	}))
	defer asset.Close()
	// As on GitHub: latest.json is a redirect to another host, which holds the ETag and answers the conditional GET.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, asset.URL+"/asset", http.StatusFound)
	}))
	defer srv.Close()
	dir := t.TempDir()
	fresh := func() *updater {
		u := newUpdater(nil)
		u.base, u.cacheDir = srv.URL, dir
		return u
	}
	u := fresh()
	if v := u.latest(); v != "1.261112.1" || served != 1 || matched != 0 {
		t.Fatalf("first: %q served=%d matched=%d", v, served, matched)
	}
	if u.published["1.261112.1"].IsZero() {
		t.Fatal("publish time not kept")
	}
	u = fresh() // a later run: the ETag comes from disk
	if v := u.latest(); v != "1.261112.1" || served != 2 || matched != 1 {
		t.Fatalf("cached: %q served=%d matched=%d", v, served, matched)
	}
	if u.published["1.261112.1"].IsZero() {
		t.Fatal("publish time lost on 304")
	}
	etag, body = `"two"`, `{"version":"1.261112.2"}`
	if v := u.latest(); v != "1.261112.2" || matched != 1 {
		t.Fatalf("changed: %q matched=%d", v, matched)
	}
	if v := u.latest(); v != "1.261112.2" || matched != 2 {
		t.Fatalf("recached: %q matched=%d", v, matched)
	}
	// A bad body (an error page with an ETag) is neither used nor cached; the good entry stays for the next run.
	etag, body = `"three"`, `<html>oops</html>`
	if v := u.latest(); v != "" {
		t.Fatalf("bad body used: %q", v)
	}
	etag, body = `"two"`, `{"version":"1.261112.2"}`
	if v := u.latest(); v != "1.261112.2" || matched != 3 {
		t.Fatalf("good entry lost after bad body: %q matched=%d", v, matched)
	}
	etag, body = `"four"`, `{"version":"1.261112.4"}`
	if v := u.latest(); v != "1.261112.4" || matched != 3 {
		t.Fatalf("after bad body: %q matched=%d", v, matched)
	}
	// A corrupt cache file is replaced within the same run: one conditional request, one full one.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("cache files: %d", len(entries))
	}
	os.WriteFile(filepath.Join(dir, entries[0].Name()), []byte(`{"etag":"\"four\"","body":"bm9wZQ=="}`), 0o600)
	if v := u.latest(); v != "1.261112.4" || matched != 4 || served != 9 {
		t.Fatalf("corrupt cache: %q matched=%d served=%d", v, matched, served)
	}
	// Without an ETag nothing is cached, the stale entry goes and the next request is unconditional.
	etag, body = "", `{"version":"1.261112.5"}`
	u.latest()
	if v := u.latest(); v != "1.261112.5" || matched != 4 {
		t.Fatalf("no etag: %q matched=%d", v, matched)
	}
	if after, _ := os.ReadDir(dir); len(after) != 0 {
		t.Fatalf("stale cache kept: %v", after)
	}
}

// Exercise the install path with its real proof selection and a stubbed dump.
func TestDumpOnlyForMigrations(t *testing.T) {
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
		{name: "newer pre-deploy", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-1.261110.3.dump", age: time.Hour, reliesOn: "pre-deploy/fleet-pre-1.261110.3.dump"},
		{name: "exact boundary", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: 24 * time.Hour, reliesOn: "daily/fleet-20261211.dump"},
		{name: "stale", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: 24*time.Hour + time.Second, dump: true},
		{name: "future", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: -time.Hour, dump: true},
		{name: "unproved", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "missing", dump: true},
		{name: "replaced", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "changed", dump: true},
		{name: "partial archive", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-1.261110.3-without-event.dump", age: time.Hour, dump: true},
		{name: "pending archive", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-1.261110.3.dump", age: time.Hour, invalidate: "pending", dump: true},
		{name: "retry own pending archive", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-" + version + ".dump", age: time.Hour, invalidate: "pending", reliesOn: "pre-deploy/fleet-pre-" + version + ".dump"},
		{name: "retry own unproved archive", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-" + version + ".dump", age: time.Hour, invalidate: "unproved", reliesOn: "pre-deploy/fleet-pre-" + version + ".dump"},
		{name: "unproved archive of another release", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-1.261110.3.dump", age: time.Hour, invalidate: "unproved", dump: true},
		{name: "fresh even when verified", carried: "1\n2 reuse-safe\n3", snapshot: "daily/fleet-20261211.dump", age: time.Hour, dump: true},
		{name: "older staged coordinator", carried: "1\n2", dump: true},
		{name: "unreadable list", dump: true},
		{name: "invalid metadata", carried: "1\n2 unexpected", dump: true},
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
				if invalidate == "unproved" {
					if err := os.Rename(file+".verified", file+unprovedMark); err != nil {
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
			if c.name == "newer pre-deploy" {
				writeArchive("daily/fleet-20261211.dump", 2*time.Hour, "")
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

// TestManagedCLIRuns: a release whose pinned CLI does not run here (another version, a failed start) is refused and the
// host stays on its release; one that answers its version installs.
func TestManagedCLIRuns(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root does not run vendor CLIs")
	}
	for _, c := range []struct {
		name, script, state string
	}{
		{"answers", "#!/bin/sh\necho 'cli 1.2.3'\n", "ok"},
		{"other version", "#!/bin/sh\necho 'cli 1.2.2'\n", "refused"},
		{"fails", "#!/bin/sh\nexit 3\n", "refused"},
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

// TestManagedToolInstalls: host tools install from their own pin file into tools/<name>/<digest>, links included, with
// read-only directories. A tool that names another version is skipped, and the release still installs. Risk: one bad
// tool pin holds a host back on an old release.
func TestManagedToolInstalls(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root does not run vendor tools")
	}
	for _, c := range []struct {
		version   string
		installed bool
	}{{"26.1.0", true}, {"26.1.1", false}} {
		f := newFixture(t)
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		script := "#!/bin/sh\necho v26.1.0\n"
		tw.WriteHeader(&tar.Header{Name: "t/bin/tool", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg})
		tw.Write([]byte(script))
		tw.WriteHeader(&tar.Header{Name: "t/bin/alias", Typeflag: tar.TypeSymlink, Linkname: "tool"})
		tw.Close()
		gz.Close()
		payload := buf.Bytes()
		// playwright's --version runs on node: its script finds node's tool only on the PATH of the earlier tools.
		wrapper := []byte("#!/bin/sh\nexec tool\n")
		tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/wrapper" {
				w.Write(wrapper)
				return
			}
			w.Write(payload)
		}))
		t.Cleanup(tls.Close)
		f.u.client = tls.Client()
		vendorOrigins(t, tls.URL)
		sum := sha256.Sum256(payload)
		wrapperSum := sha256.Sum256(wrapper)
		asset := `{"version":"` + c.version + `","url":"` + tls.URL + `/t.tar.gz","sha256":"` + hex.EncodeToString(sum[:]) + `","entry":"t/bin/tool"}`
		pins := []string{}
		for _, name := range harnessrelease.Tools.Names {
			a := asset
			if name == "playwright" {
				a = `{"version":"` + c.version + `","url":"` + tls.URL + `/wrapper","sha256":"` + hex.EncodeToString(wrapperSum[:]) + `"}`
			}
			pins = append(pins, `"`+name+`":`+a)
		}
		tools := `{"enabled":true,"targets":{"linux-amd64":{` + strings.Join(pins, ",") + `}}}`
		f.release("1.261111.0", 0, []byte(`{"enabled":false}`), []byte(tools))
		r := f.run("1.261111.0")
		if r == nil || string(r.State) != "ok" {
			t.Fatalf("%s: %+v", c.version, r)
		}
		dir := filepath.Join(f.root, "tools", "node", hex.EncodeToString(sum[:]))
		if _, err := os.Stat(dir); c.installed != (err == nil) {
			t.Fatalf("%s: tool cache %v", c.version, err)
		}
		if c.installed {
			if target, err := os.Readlink(filepath.Join(dir, "t/bin/alias")); err != nil || target != "tool" {
				t.Fatalf("link %q %v", target, err)
			}
			if os.Geteuid() != 0 && os.WriteFile(filepath.Join(dir, "t/bin/written.pyc"), nil, 0o644) == nil {
				t.Fatal("a tool can write into its cache")
			}
			// A cache a component changed anyway (written before directories were read-only) is replaced, not refused,
			// though the running release keeps it.
			os.Chmod(filepath.Join(dir, "t/bin"), 0o755)
			os.WriteFile(filepath.Join(dir, "t/bin/written.pyc"), nil, 0o644)
			f.release("1.261111.1", 0, []byte(`{"enabled":false}`), []byte(tools))
			if r := f.run("1.261111.1"); r == nil || string(r.State) != "ok" {
				t.Fatalf("damaged cache: %+v", r)
			}
			if _, err := os.Stat(filepath.Join(dir, "t/bin/written.pyc")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("damaged cache kept: %v", err)
			}
			if aside, _ := filepath.Glob(dir + ".damaged-*"); len(aside) != 0 {
				t.Fatalf("moved copy not pruned: %v", aside)
			}
		}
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

func TestActiveReleaseLockPinsReleaseAndHarnesses(t *testing.T) {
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

func TestSettleSelfExecSkipsRestart(t *testing.T) {
	f := newFixture(t)
	f.p.selfExec = true
	f.release("1.261111.0", 0)
	if r := f.run("1.261111.0"); r == nil || string(r.State) != "ok" {
		t.Fatalf("install: %+v", r)
	}
	if f.restarts != 0 {
		t.Fatalf("restarts = %d, want 0 when selfExec probe turns up", f.restarts)
	}
}

// A release that is current but not yet healthy (the poller missed the first activation lease) gets the in-place
// attempt again on the next run, not a unit restart.
func TestResumeRetriesSelfExecBeforeRestart(t *testing.T) {
	f := newFixture(t)
	f.p.selfExec = true
	f.u.window = 200 * time.Millisecond
	f.release("1.261111.0", 0)
	if r := f.run("1.261111.0"); r == nil || string(r.State) != "ok" {
		t.Fatalf("install: %+v", r)
	}
	if err := os.Remove(filepath.Join(f.root, "1.261111.0", "healthy")); err != nil {
		t.Fatal(err)
	}
	// The old poller still runs through the resume probe, then replaces itself during the activation wait.
	replaced := time.Now().Add(250 * time.Millisecond)
	f.p.health = func(string) probe {
		if time.Now().Before(replaced) {
			return down
		}
		return up
	}
	if r := f.run("1.261111.0"); r == nil || string(r.State) != "ok" {
		t.Fatalf("resume: %+v", r)
	}
	if f.restarts != 0 {
		t.Fatalf("restarts = %d, want 0: the resumed release activates in place", f.restarts)
	}
}

// Requirement: the publisher binary check after try-restart waits a bounded time for the exec (Type=simple returns
// after the fork). Risk: every executor update fails fleet-update.service once although the publisher restarted.
func TestAwaitPublisherMatch(t *testing.T) {
	var calls int
	var waited time.Duration
	wait := func(_ context.Context, d time.Duration) error { waited += d; return nil }
	bg := context.Background()
	if err := awaitPublisherMatch(bg, func() (bool, error) { calls++; return calls > 2, nil }, wait); err != nil || calls != 3 {
		t.Fatalf("late exec: err %v after %d checks, want nil after 3", err, calls)
	}
	calls, waited = 0, 0
	err := awaitPublisherMatch(bg, func() (bool, error) { calls++; return false, nil }, wait)
	if err == nil || !strings.Contains(err.Error(), "still differs") || waited != publisherMatchBound {
		t.Fatalf("never matching: err %v after waiting %s (%d checks), want the difference after %s", err, waited, calls, publisherMatchBound)
	}
	calls = 0
	if err := awaitPublisherMatch(bg, func() (bool, error) { calls++; return false, os.ErrPermission }, wait); !errors.Is(err, os.ErrPermission) || calls != 1 {
		t.Fatalf("check error: %v after %d checks, want it at once", err, calls)
	}
}

// Requirement: the publisher wait stays inside its caller's budget: a deadline shorter than the 5 s bound ends it
// sooner, and a cancelled context ends it at once. Risk: the updater waits past the time its caller allowed.
func TestAwaitPublisherMatchRespectsContext(t *testing.T) {
	never := func() (bool, error) { return false, nil }
	var waited time.Duration
	count := func(_ context.Context, d time.Duration) error { waited += d; return nil }
	short, cancelShort := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancelShort()
	err := awaitPublisherMatch(short, never, count)
	if err == nil || !strings.Contains(err.Error(), "still differs") || waited > 700*time.Millisecond || waited < 500*time.Millisecond {
		t.Fatalf("short deadline: err %v after waiting %s, want the difference within 700 ms", err, waited)
	}
	gone, cancelGone := context.WithCancel(context.Background())
	cancelGone()
	waited = 0
	if err := awaitPublisherMatch(gone, never, count); !errors.Is(err, context.Canceled) || waited != 0 {
		t.Fatalf("cancelled before the wait: err %v after waiting %s, want context.Canceled after one check", err, waited)
	}
	live, cancelLive := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancelLive)
	start := time.Now()
	err = awaitPublisherMatch(live, never, sleepContext)
	if !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Fatalf("cancelled wait: err %v after %s, want context.Canceled well before the 5 s bound", err, time.Since(start))
	}
}
