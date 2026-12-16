package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
)

// pollFixture: a journal with open work and queued outbox rows, a test coordinator that records the poll, and an
// executor whose main handle e.db can be held by a write transaction.
func pollFixture(t *testing.T, reader bool) (*executor, chan contract.PollRequest) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c1',?,0)`, enc(M{"executionId": "x1"})); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox(route,body) VALUES(?,?)`, contract.RouteReceipts.Path, enc(M{"executionId": "x1", "status": "completed"})); err != nil {
		t.Fatal(err)
	}
	e := &executor{db: db, ex: db, root: t.TempDir(), host: "h1", token: "invented"}
	if reader {
		r, err := openJournalReader(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		e.obsDB = r
	}
	sent := make(chan contract.PollRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != contract.RoutePoll.Path {
			io.WriteString(w, "{}")
			return
		}
		var req contract.PollRequest
		json.Unmarshal(b, &req)
		sent <- req
		io.WriteString(w, `{"commands":[]}`)
	}))
	t.Cleanup(srv.Close)
	e.url = srv.URL
	e.firstPollSent.Store(true)
	return e, sent
}

// holdWriter keeps a write transaction open on e.db's only connection: every writer-handle query now waits.
func holdWriter(t *testing.T, e *executor) {
	t.Helper()
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO commands(id,body,terminal) VALUES('held',?,0)`, enc(M{"executionId": "held"})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
}

func pollWithin(t *testing.T, e *executor, bound time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := e.pollWait(context.Background(), 0); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
	case <-time.After(bound):
		t.Fatalf("poll did not leave within %s while the journal writer was held", bound)
	}
}

// The real poll, with a requested diagnosis, queued outbox rows and open work, leaves while a write transaction
// holds e.db; the reader answers every journal field.
func TestPollLeavesWhileWriterHeld(t *testing.T) {
	e, sent := pollFixture(t, true)
	holdWriter(t, e)
	diagnoseNext.Store(true)
	e.drainLaunchProblems.Store(&[]drainLaunchProblem{{execution: "x1", detail: "d"}}) // darwin: drain blocker reads launches
	pollWithin(t, e, 5*time.Second)
	req := <-sent
	if len(req.ActiveExecutions) != 1 || req.ActiveExecutions[0] != "x1" {
		t.Fatalf("activeExecutions = %v, want [x1]", req.ActiveExecutions)
	}
	if req.Outbox == nil || req.Outbox.Depth != 1 {
		t.Fatalf("outbox = %+v, want depth 1", req.Outbox)
	}
	if req.Diagnosis == nil {
		t.Fatal("requested diagnosis missing")
	}
}

// No reader: the poll still leaves, and every journal field is omitted: activity null (unknown), no outbox, no
// diagnosis (never a wait on the writer, never an empty or old value).
func TestPollOmitsJournalFieldsWithoutReader(t *testing.T) {
	e, sent := pollFixture(t, false)
	holdWriter(t, e)
	diagnoseNext.Store(true)
	pollWithin(t, e, 5*time.Second)
	req := <-sent
	if req.ActiveExecutions != nil || req.Outbox != nil || req.Diagnosis != nil {
		t.Fatalf("journal fields without a reader: active=%v outbox=%v diagnosis=%v", req.ActiveExecutions, req.Outbox != nil, req.Diagnosis != nil)
	}
	if b, _ := json.Marshal(contract.PollRequest{}); !strings.Contains(string(b), `"activeExecutions":null`) {
		t.Fatalf("unknown activity is not written as null: %s", b)
	}
}

// The other poll-path inputs, each against a held writer: update-drain blocker (both branches) and the low-disk
// sweep, which must run off the poll goroutine.
func TestPollPathInputsDoNotWaitOnWriter(t *testing.T) {
	e, _ := pollFixture(t, true)
	holdWriter(t, e)
	bounded := func(name string, f func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { f(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s waited on the held writer", name)
		}
	}
	bounded("drain blocker, unknown reports", func() { e.updateDrainBlocker(context.Background(), e.pollDB()) })
	e.drainLaunchProblems.Store(&[]drainLaunchProblem{{execution: "x1", detail: "d"}})
	bounded("drain blocker, reports", func() { e.updateDrainBlocker(context.Background(), e.pollDB()) })
	bounded("disk sweep", e.sweepOffPoll)
	if e.updateDrainBlocker(context.Background(), nil) != nil {
		t.Fatal("drain blocker without a reader must be omitted")
	}
	if got := e.captureStageCapabilities(nil, []string{"x1"}, func(string) bool { return true }); got != nil {
		t.Fatalf("capture stages without a reader = %v, want none", got)
	}
}

// The command loop is stuck before it ever starts a poll (it needs the held writer): the heartbeat loop still sends
// polls on its own, the reply is dropped, and the stall is logged once.
func TestHeartbeatPollsWhileCommandLoopBlockedOnWriter(t *testing.T) {
	e, sent := pollFixture(t, true)
	holdWriter(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.heartbeat(ctx, 10*time.Millisecond, 30*time.Millisecond, 60*time.Millisecond)
	select {
	case req := <-sent:
		if len(req.ActiveExecutions) != 1 {
			t.Fatalf("heartbeat poll activeExecutions = %v", req.ActiveExecutions)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no heartbeat poll while the command loop was blocked on the writer")
	}
	select {
	case <-sent: // keeps coming
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat polls stopped")
	}
}

// A failed journal read must not become a partial diagnosis.
func TestDiagnosisRefusesPartialReport(t *testing.T) {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := diagnosisChecked(db); err != nil {
		t.Fatalf("healthy journal: %v", err)
	}
	db.Close()
	if d, err := diagnosisChecked(db); err == nil {
		t.Fatalf("closed journal gave a report: %+v", d)
	}
}

// Every goroutine is in the summary or the summary says it is incomplete, however many there are.
func TestStackSummaryCompleteOrMarked(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	for range 4000 {
		go func() { <-stop }()
	}
	time.Sleep(50 * time.Millisecond)
	s := stackSummary()
	if !strings.Contains(s, "goroutine ") {
		t.Fatalf("no goroutines in the summary: %.200q", s)
	}
	if len(s) > stackReportAt+256 {
		t.Fatalf("summary is %d bytes, over the cap", len(s))
	}
	if !strings.Contains(s, "INCOMPLETE: ") {
		t.Fatal("a cut summary does not say it is incomplete")
	}
	if small := runtimeGoroutines(); small < 4000 {
		t.Fatalf("fixture has %d goroutines", small)
	}
}

func runtimeGoroutines() int { return runtime.NumGoroutine() }

// A dump cut at its size cap counts every goroutine, not only the blocks it captured.
func TestStackSummaryCutDumpCountsAll(t *testing.T) {
	stop := make(chan struct{})
	defer close(stop)
	for range 8000 {
		go func() { <-stop }()
	}
	time.Sleep(50 * time.Millisecond)
	defer func(old int) { stackDumpMax = old }(stackDumpMax)
	stackDumpMax = 1 << 20 // 8000 stacks do not fit
	s := stackSummary()
	var shown, total int
	i := strings.Index(s, "INCOMPLETE: ")
	if i < 0 {
		t.Fatal("a cut dump is not marked incomplete")
	}
	if _, err := fmt.Sscanf(s[i:], "INCOMPLETE: %d of about %d goroutines shown", &shown, &total); err != nil {
		t.Fatalf("incomplete line: %v: %.120q", err, s[i:])
	}
	if total < 8000 || shown >= total {
		t.Fatalf("shown %d of %d, want the total to count all 8000+ goroutines", shown, total)
	}
}

// The heartbeat's poll is report-only (?report=1): the coordinator hands it nothing, because its reply is dropped.
// The command loop's own poll is not.
func TestHeartbeatPollIsReportOnly(t *testing.T) {
	e, _ := pollFixture(t, true)
	queries := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RoutePoll.Path {
			queries <- r.URL.RawQuery
		}
		io.WriteString(w, `{"commands":[]}`)
	}))
	defer srv.Close()
	e.url = srv.URL
	e.firstPollSent.Store(false)
	if e.sendHeartbeatPoll(context.Background()) {
		t.Fatal("heartbeat reported host removed")
	}
	if q := <-queries; q != "report=1" {
		t.Fatalf("heartbeat poll query = %q, want report=1", q)
	}
	if e.firstPollSent.Load() {
		t.Fatal("the heartbeat took the command loop's first poll")
	}
	if _, err := e.pollWait(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if q := <-queries; strings.Contains(q, "report") {
		t.Fatalf("command loop poll query = %q, must not be report-only", q)
	}
}

// 410 host-removed on a heartbeat poll stops the heartbeat and hands the removal shutdown to the command loop.
func TestHeartbeatHostRemovedStopsAndFlags(t *testing.T) {
	e, _ := pollFixture(t, true)
	polls := make(chan struct{}, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RoutePoll.Path {
			polls <- struct{}{}
		}
		w.WriteHeader(410)
		io.WriteString(w, `{"error":"host-removed"}`)
	}))
	defer srv.Close()
	e.url = srv.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.heartbeat(ctx, 10*time.Millisecond, 30*time.Millisecond, time.Hour)
	select {
	case <-polls:
	case <-time.After(5 * time.Second):
		t.Fatal("no heartbeat poll")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !e.hostRemoved.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !e.hostRemoved.Load() {
		t.Fatal("host-removed not handed to the command loop")
	}
	select {
	case <-polls:
		t.Fatal("heartbeat kept polling a removed host")
	case <-time.After(300 * time.Millisecond):
	}
}

// Unknown activity (nil) deletes no browser-site evidence; a known list that lacks the run still ages it out.
func TestUnknownActivityKeepsSiteEvidence(t *testing.T) {
	old := time.Now().Add(-2 * contract.SiteAccessEvidenceAge).UnixMilli()
	execution := "run1"
	e := &executor{}
	e.siteHealth.busy, e.siteHealth.last = true, time.Now()
	e.siteHealth.proof = map[siteObservationKey]contract.BrowserTargetObservation{
		{"p", "t", execution}: {ProjectId: "p", TargetId: "t", ExecutionId: &execution, StartedAt: old, CheckedAt: old, ReasonCode: "verified"},
	}
	if got := e.projectSiteStatus(nil); len(got) != 1 {
		t.Fatalf("unknown activity dropped evidence: %v", got)
	}
	if got := e.projectSiteStatus([]string{execution}); len(got) != 1 {
		t.Fatalf("active run lost evidence: %v", got)
	}
	if got := e.projectSiteStatus([]string{}); len(got) != 0 {
		t.Fatalf("known list without the run kept old evidence: %v", got)
	}
}

// The heartbeat and the command loop build polls at the same time: the store cache they share is guarded (run with -race).
func TestStoreCacheSharedByConcurrentPolls(t *testing.T) {
	e := &executor{storeCfg: &storeFile{Id: "s1", BackingPath: t.TempDir()}}
	done := make(chan struct{})
	for range 2 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 20 {
				e.stores()
			}
		}()
	}
	<-done
	<-done
}

// stubHostPathScan resets the scan cache and swaps its file system calls for the test.
func stubHostPathScan(t *testing.T, readDir func(string) ([]os.DirEntry, error), stat func(string) (os.FileInfo, error)) {
	t.Helper()
	wait := func() {
		for {
			hostPathsMu.Lock()
			running := hostPathsRunning
			hostPathsMu.Unlock()
			if !running {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	wait()
	prevRead, prevStat := hostPathsReadDir, hostPathsStat
	hostPathsMu.Lock()
	prevAt, prevLast := hostPathsAt, hostPathsLast
	hostPathsReadDir, hostPathsStat = readDir, stat
	hostPathsAt, hostPathsLast = time.Time{}, nil
	hostPathsMu.Unlock()
	t.Cleanup(func() {
		wait()
		hostPathsMu.Lock()
		hostPathsReadDir, hostPathsStat, hostPathsAt, hostPathsLast = prevRead, prevStat, prevAt, prevLast
		hostPathsMu.Unlock()
	})
}

// macOS never reads the autofs maps (/home, /net: a "network volume" to TCC), and agent runs are denied them.
func TestHostPathScanAvoidsNetworkVolumes(t *testing.T) {
	for _, p := range []string{"/home", "/net", "/Volumes"} {
		if slices.Contains(hostPathParents("darwin"), p) {
			t.Errorf("macOS host path scan reads %s", p)
		}
		if !slices.Contains(privateFoldersFor("/Users/o"), p) {
			t.Errorf("%s is not denied to agent runs", p)
		}
	}
}

// A home read refused by the OS (EPERM, a denied privacy prompt) is logged and the poll keeps its hostPaths.
func TestPollKeepsGoingWhenHostPathReadDenied(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("hostPaths is observed on linux and darwin only")
	}
	denied := &fs.PathError{Op: "open", Path: "x", Err: syscall.EPERM}
	stubHostPathScan(t, func(string) ([]os.DirEntry, error) { return nil, denied },
		func(string) (os.FileInfo, error) { return nil, denied })
	e, sent := pollFixture(t, true)
	pollWithin(t, e, 5*time.Second) // starts the scan
	<-sent
	deadline := time.Now().Add(5 * time.Second)
	for {
		pollWithin(t, e, 5*time.Second)
		req := <-sent
		if req.HostPaths != nil {
			if !slices.Contains(req.HostPaths, "/") {
				t.Fatalf("hostPaths after a denied read = %v", req.HostPaths)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the denied scan never reported")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A stat that never returns (a pending privacy prompt, a hung mount) holds neither the command poll nor the heartbeat:
// polls keep leaving, hostPaths omitted.
func TestPollKeepsGoingWhileHostPathStatHangs(t *testing.T) {
	release := make(chan struct{})
	stubHostPathScan(t, func(p string) ([]os.DirEntry, error) { <-release; return nil, fs.ErrNotExist },
		func(string) (os.FileInfo, error) { <-release; return nil, fs.ErrNotExist })
	t.Cleanup(func() { close(release) })
	e, sent := pollFixture(t, true)
	for range 3 {
		pollWithin(t, e, 5*time.Second)
		if req := <-sent; req.HostPaths != nil {
			t.Fatalf("hostPaths while the scan hangs = %v, want omitted", req.HostPaths)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.heartbeat(ctx, 10*time.Millisecond, 30*time.Millisecond, time.Hour)
	for range 2 {
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
			t.Fatal("heartbeat stopped while the host path stat hangs")
		}
	}
}

// The disk reading, the executable check behind tool and CLI versions, and the git connections read each hang (a
// privacy prompt, a hung mount): the poll still leaves on time, and the hung fields are omitted, never old.
func TestPollLeavesWhileFileProbesHang(t *testing.T) {
	release := make(chan struct{})
	prevVolume, prevStat, prevSlow := hostVolumeRead, versionStat, probeSlowAfter
	prevUpdate, prevEval, prevBroker := updateStateRead, evalSymlinks, captureBrokerProbe
	updateStateRead = func(string) ([]byte, error) { <-release; return nil, fs.ErrNotExist }
	evalSymlinks = func(string) (string, error) { <-release; return "", fs.ErrNotExist }
	captureBrokerProbe = func() bool { <-release; return false }
	t.Setenv("FLEET_PROJECT_ROOTS", t.TempDir())
	updateStateSample.reset()
	rootsSample.reset()
	hostVolumeRead = func(string) (*float64, *float64) { <-release; return nil, nil }
	versionStat = func(string) (os.FileInfo, error) { <-release; return nil, fs.ErrNotExist }
	probeSlowAfter = 20 * time.Millisecond
	toolVersionsSample.reset()
	gitConnectionsSample.reset()
	dir := t.TempDir()
	prevReadDir := gitConnectionsReadDir
	gitConnectionsReadDir = func(string) ([]os.DirEntry, error) { <-release; return nil, nil }
	t.Cleanup(func() {
		hostVolumeRead, versionStat, probeSlowAfter, gitConnectionsReadDir = prevVolume, prevStat, prevSlow, prevReadDir
		updateStateRead, evalSymlinks, captureBrokerProbe = prevUpdate, prevEval, prevBroker
		updateStateSample.reset()
		rootsSample.reset()
		toolVersionsSample.reset()
		gitConnectionsSample.reset()
	})
	cliObservationsMu.Lock()
	cliObservations = map[string]*cliObservation{}
	cliObservationsMu.Unlock()
	done := make(chan []string, 1)
	go func() { done <- gitConnectionsCached(dir) }()
	select {
	case got := <-done:
		if got != nil {
			t.Fatalf("git connections while the read hangs = %v, want unknown", got)
		}
	case <-time.After(time.Second):
		t.Fatal("git connections waited on the hung read")
	}
	e, sent := pollFixture(t, true)
	e.host = contract.DesignCaptureHost // the broker socket check runs on this host's poll
	t.Cleanup(func() {                  // runs before the hooks are restored: every probe goroutine has finished reading them
		for {
			e.loadMu.Lock()
			busy := e.loadSampling
			e.loadMu.Unlock()
			toolVersionsSample.mu.Lock()
			busy = busy || toolVersionsSample.running
			toolVersionsSample.mu.Unlock()
			gitConnectionsSample.mu.Lock()
			busy = busy || gitConnectionsSample.running
			gitConnectionsSample.mu.Unlock()
			for _, s := range []*pollSample[contract.UpdateStateFile]{updateStateSample} {
				s.mu.Lock()
				busy = busy || s.running
				s.mu.Unlock()
			}
			rootsSample.mu.Lock()
			busy = busy || rootsSample.running
			rootsSample.mu.Unlock()
			captureBrokerCall.mu.Lock()
			busy = busy || captureBrokerCall.busy
			captureBrokerCall.mu.Unlock()
			cliObservationsMu.Lock()
			for _, o := range cliObservations {
				busy = busy || !o.checking.IsZero()
			}
			cliObservationsMu.Unlock()
			if !busy {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	t.Cleanup(func() { close(release) })
	for range 3 {
		pollWithin(t, e, 5*time.Second)
		req := <-sent
		if req.Load == nil || req.Load.DiskFree != nil || req.Load.MemFree != nil {
			t.Fatalf("load while its sampler hangs = %+v, want memory and disk unknown", req.Load)
		}
		if req.ProjectRoots != nil || req.Update != nil || slices.Contains(req.Capabilities, contract.DesignCaptureCapability) {
			t.Fatalf("hung reads sent as values: roots %v update %v caps %v", req.ProjectRoots, req.Update, req.Capabilities)
		}
		for _, v := range req.ToolVersions {
			if v.Observed != nil {
				t.Fatalf("tool %s version while its stat hangs = %s, want unknown", v.Tool, *v.Observed)
			}
		}
	}
	cliObservationsMu.Lock()
	v := observeCLIVersion(filepath.Join(dir, "claude"))
	cliObservationsMu.Unlock()
	if v != nil {
		t.Fatalf("version while the stat hangs = %v, want unknown", *v)
	}
}
