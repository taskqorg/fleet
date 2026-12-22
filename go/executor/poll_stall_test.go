package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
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
	bounded("disk sweep", func() { e.sweepOffPoll(startUrgentEpisode(), 0) })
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

// waitProbesIdle waits until no background probe of e (snapshot fields, load sampler, home scan, version checks) runs,
// so a test can restore the hooks the probes read.
func waitProbesIdle(e *executor) {
	for {
		busy := false
		s := &e.snapshot
		calls := []interface{ isBusy() bool }{&s.versions.call, &s.caps.call, &s.antigravity.call, &s.stores.call, &s.roots.call,
			&s.hostPaths.call, &s.tools.call, &s.gitConns.call, &s.readiness.call, &s.load.call, &s.update.call, captureBrokerCall,
			captureStageCall, signalWriteCall}
		for _, c := range calls {
			busy = busy || c.isBusy()
		}
		e.loadMu.Lock()
		busy = busy || e.loadSampling
		e.loadMu.Unlock()
		hostPathsMu.Lock()
		busy = busy || hostPathsRunning
		hostPathsMu.Unlock()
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
}
