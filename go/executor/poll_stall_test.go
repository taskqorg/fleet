package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// The heartbeat's poll is report-only (?report=1): the coordinator hands it nothing, because its reply is dropped.
// The command loop's own poll is not.
func heartbeatTakesNoCommands(t *testing.T) {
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
	e.lastSendMs.Store(-1)
	if e.sendHeartbeatPoll(context.Background()) {
		t.Fatal("heartbeat reported host removed")
	}
	if q := <-queries; q != "report=1" {
		t.Fatalf("heartbeat poll query = %q, want report=1", q)
	}
	if e.firstPollSent.Load() || e.lastSendMs.Load() != -1 {
		t.Fatal("the heartbeat took the command loop's first poll")
	}
	pollsOKSince.Store(0)
	if _, err := e.pollWait(context.Background(), 0); err != nil || pollsOKSince.Load() == 0 {
		t.Fatalf("an answered poll is not recorded: %v", err)
	}
	if q := <-queries; strings.Contains(q, "report") {
		t.Fatalf("command loop poll query = %q, must not be report-only", q)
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

// A host that restarts names its repositories in the first poll, although the forge answers later than the first snapshot.
func firstReportHasForgeLogins(t *testing.T) {
	e, sent := pollFixture(t, true)
	store, bin := t.TempDir(), t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(store, "config.yml"), []byte("hosts:\n    gitlab.first.test:\n        token: invented\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(bin, "glab"), []byte("#!/bin/sh\nsleep 0.5\necho '{\"username\":\"fleet\"}'\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_CONFIG_DIR", store)
	t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.first.test/group/*")
	ctx, stop := context.WithCancel(context.Background())
	first := e.startSnapshot(ctx)
	<-first.Done()
	stop()
	defer waitProbesIdle(e)
	pollWithin(t, e, 5*time.Second)
	if req := <-sent; !contract.HasCapability(req.Capabilities, contract.ForgeCapability("gitlab.first.test/group/*")) {
		t.Fatalf("the first poll left out the forge login: %v", req.Capabilities)
	}
}

// The heartbeat and the disk sweep read through a handle of their own while a journal write holds the command loop.
func pollDoesNotWaitForWriter(t *testing.T) {
	e, sent := pollFixture(t, true)
	holdWriter(t, e)
	e.drainLaunchProblems.Store(&[]drainLaunchProblem{{execution: "x1", detail: "d"}}) // the drain blocker reads launches
	diagnoseNext.Store(true)
	e.heartbeat(t.Context(), 10*time.Millisecond, 30*time.Millisecond, 60*time.Millisecond)
	swept := make(chan struct{})
	go func() { e.sweepOffPoll(startUrgentEpisode(), 0); close(swept) }()
	for range 2 {
		select {
		case req := <-sent:
			if len(req.ActiveExecutions) != 1 || req.ActiveExecutions[0] != "x1" {
				t.Fatalf("active executions = %v, want [x1]", req.ActiveExecutions)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no report while the journal writer was held")
		}
	}
	select {
	case <-swept:
	case <-time.After(5 * time.Second):
		t.Fatal("the disk sweep waited for the journal writer")
	}
}

func unknownActivityIsNotIdle(t *testing.T) {
	e, sent := pollFixture(t, false)
	holdWriter(t, e)
	pollWithin(t, e, 5*time.Second)
	if req := <-sent; req.ActiveExecutions != nil {
		t.Fatalf("activity without a journal reader = %v", req.ActiveExecutions)
	}
	if b := enc(contract.PollRequest{}); !strings.Contains(b, `"activeExecutions":null`) {
		t.Fatalf("unknown activity is not written as null: %s", b)
	}

	// The same attempt is probed while SQLite cannot provide a connection and after the result finally drains.
	e, _ = pollFixture(t, true)
	e.sessions = filepath.Join(e.root, "sessions")
	target := contract.AttemptProbeTarget{ExecutionId: "attempt", CommandId: "start"}
	cmd := M{"id": target.CommandId, "executionId": target.ExecutionId, "kind": "start"}
	noErr(t, e.run(cmd))
	noErr(t, flush(e.db, e.url, e.token, e.host))
	check := func(want contract.AttemptProbeState) {
		t.Helper()
		if got := e.inspectAttempt(t.Context(), target); got != want {
			t.Fatalf("attempt observation = %s, want %s", got, want)
		}
	}
	dir := workerDirFor(e.root, target.ExecutionId)
	noErr(t, os.MkdirAll(dir, 0700))
	lock, err := lockWorker(dir)
	noErr(t, err)
	defer lock.Close()
	check(contract.AttemptProbeStateWorkerPresent)

	e.obsDB.SetMaxOpenConns(1)
	conn, err := e.obsDB.Conn(t.Context())
	noErr(t, err)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got := e.inspectAttempt(ctx, target); got != contract.AttemptProbeStateWorkerPresent {
		t.Fatalf("held worker with a blocked journal = %s", got)
	}
	diagnosisCtx, cancelDiagnosis := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancelDiagnosis()
	waitCount := e.obsDB.Stats().WaitCount
	if _, err := diagnosisChecked(diagnosisCtx, e.obsDB); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked diagnosis = %v, want deadline", err)
	}
	if e.obsDB.Stats().WaitCount <= waitCount {
		t.Fatal("diagnosis never waited for the occupied journal connection")
	}
	noErr(t, conn.Close())

	// Simulate a diagnostic worker whose log read is still blocked after its caller timed out.
	call := boundedCall[*contract.HostDiagnosis]{name: "diagnosis-test"}
	release := make(chan struct{})
	defer close(release)
	if _, ok := call.run(time.Millisecond, func() *contract.HostDiagnosis {
		<-release
		return nil
	}); ok || !call.isBusy() {
		t.Fatal("timed-out diagnosis lost its in-flight guard")
	}
	second := make(chan struct{}, 1)
	if _, ok := call.run(time.Second, func() *contract.HostDiagnosis {
		second <- struct{}{}
		return nil
	}); ok {
		t.Fatal("a second diagnosis returned while the first was blocked")
	}
	select {
	case <-second:
		t.Fatal("a second diagnosis started while the first was blocked")
	default:
	}
	noErr(t, lock.Close())
	check(contract.AttemptProbeStateWorkerAbsent)

	noErr(t, writeWorkerExit(dir, workerExit{Status: "completed", Seq: 3}))
	check(contract.AttemptProbeStateDeliveryPending)
	noErr(t, e.finishClosed(typedCommand(cmd), "completed", "", &workerExit{Status: "completed", Seq: 3}, contract.ProcessClosed{}))
	noErr(t, os.RemoveAll(dir))
	check(contract.AttemptProbeStateDeliveryPending)
	noErr(t, flush(e.db, e.url, e.token, e.host))
	check(contract.AttemptProbeStateSettled)
}
