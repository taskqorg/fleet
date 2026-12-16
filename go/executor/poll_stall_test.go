package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

// The real poll, with a requested diagnosis, queued outbox rows and open work, leaves while a write transaction
// holds e.db; the reader answers every journal field.
func TestPollLeavesWhileWriterHeld(t *testing.T) {
	e, sent := pollFixture(t, true)
	holdWriter(t, e)
	diagnoseNext.Store(true)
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

func TestStackSummaryAndWatchdog(t *testing.T) {
	if s := stackSummary(); !strings.Contains(s, "goroutine ") {
		t.Fatalf("stack summary has no goroutines: %q", s)
	}
	e := &executor{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.watchPolls(ctx, 40*time.Millisecond)
	time.Sleep(150 * time.Millisecond) // no poll leaves: the watchdog logs once and does not spin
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
