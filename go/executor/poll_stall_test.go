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

// The host report reads the journal on its own handle: a transaction that keeps the main handle (and, with it, the
// journal's write lock) busy never holds the report back, and a blocked read costs the report a field, not the report.
func TestHostReportReadsContinueWhileJournalWritesBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reader, err := openJournalReader(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	if _, err := db.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c1',?,0)`, enc(M{"executionId": "x1"})); err != nil {
		t.Fatal(err)
	}
	e := &executor{db: db, ex: db, obsDB: reader}

	// The journal writer is stuck: a write transaction open on the only main connection.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c2',?,0)`, enc(M{"executionId": "x2"})); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	start := time.Now()
	if got := e.activeExecutions(); len(got) != 1 || got[0] != "x1" {
		t.Fatalf("active executions = %v, want [x1]", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), journalReadTimeout)
	defer cancel()
	if _, err := outboxSnapshot(ctx, reader); err != nil {
		t.Fatalf("outbox snapshot behind a blocked writer: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("reads took %s behind a blocked writer", d)
	}

	// Without the reader the same reads time out and report unknown, never block.
	old := journalReadTimeout
	journalReadTimeout = 200 * time.Millisecond
	defer func() { journalReadTimeout = old }()
	e.obsDB = nil
	start = time.Now()
	if got := e.activeExecutions(); got != nil {
		t.Fatalf("blocked read = %v, want nil (unknown), not an old list", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("blocked read took %s, want a bounded wait", d)
	}
}

func TestStackSummaryAndWatchdogLogStall(t *testing.T) {
	if s := stackSummary(); !strings.Contains(s, "goroutine ") {
		t.Fatalf("stack summary has no goroutines: %q", s)
	}
	e := &executor{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.watchPolls(ctx, 40*time.Millisecond)
	time.Sleep(150 * time.Millisecond) // no poll leaves: the watchdog must not panic or spin
}

// The poll itself, not only its readers: with a write transaction holding the main journal handle (and a requested
// diagnosis, which reads the journal too) the poll still leaves with its activity list within a bounded time.
func TestPollIsSentWhileJournalWriterBlocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reader, err := openJournalReader(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	if _, err := db.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c1',?,0)`, enc(M{"executionId": "x1"})); err != nil {
		t.Fatal(err)
	}
	sent := make(chan contract.PollRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != contract.RoutePoll.Path {
			io.WriteString(w, "{}")
			return
		}
		var req contract.PollRequest
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("poll body does not decode: %v: %.300s", err, b)
		}
		select {
		case sent <- req:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"commands":[]}`)
	}))
	t.Cleanup(srv.Close)
	e := &executor{db: db, ex: db, obsDB: reader, root: t.TempDir(), url: srv.URL, token: "invented", host: "h1"}
	e.firstPollSent.Store(true)

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c2',?,0)`, enc(M{"executionId": "x2"})); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	diagnoseNext.Store(true)

	done := make(chan error, 1)
	go func() { _, err := e.pollWait(context.Background(), 0); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("poll behind a blocked writer: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("poll did not leave while the journal writer was blocked")
	}
	req := <-sent
	if len(req.ActiveExecutions) != 1 || req.ActiveExecutions[0] != "x1" {
		t.Fatalf("poll activeExecutions = %v, want [x1]", req.ActiveExecutions)
	}
	if req.Diagnosis == nil || req.Outbox == nil {
		t.Fatalf("poll lacks diagnosis or outbox behind a blocked writer: %+v", req)
	}
}

// A failed read is unknown on the wire (null), never an old or empty list.
func TestActiveExecutionsUnknownWhenReadFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	e := &executor{db: db, ex: db}
	e.activeExecutions() // a good read first: must not be replayed
	db.Close()
	if got := e.activeExecutions(); got != nil {
		t.Fatalf("failed read = %v, want nil (unknown)", got)
	}
	if b, _ := json.Marshal(contract.PollRequest{}); !strings.Contains(string(b), `"activeExecutions":null`) {
		t.Fatalf("unknown activity is not written as null: %s", b)
	}
}

// With no reader the diagnosis would wait on the held writer: the poll still leaves, without a diagnosis, and asks again.
func TestPollLeavesWithoutDiagnosisWhenWriterHeldAndNoReader(t *testing.T) {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sent := make(chan contract.PollRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != contract.RoutePoll.Path {
			io.WriteString(w, "{}")
			return
		}
		var req contract.PollRequest
		json.Unmarshal(b, &req)
		select {
		case sent <- req:
		default:
		}
		io.WriteString(w, `{"commands":[]}`)
	}))
	t.Cleanup(srv.Close)
	old := journalReadTimeout
	journalReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { journalReadTimeout = old })
	e := &executor{db: db, ex: db, root: t.TempDir(), url: srv.URL, token: "invented", host: "h1"}
	e.firstPollSent.Store(true)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO commands(id,body,terminal) VALUES('c2',?,0)`, enc(M{"executionId": "x2"})); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	diagnoseNext.Store(true)
	done := make(chan error, 1)
	go func() { _, err := e.pollWait(context.Background(), 0); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("poll did not leave while the writer was held")
	}
	if req := <-sent; req.Diagnosis != nil || req.ActiveExecutions != nil {
		t.Fatalf("diagnosis/activity = %v / %v, want none while the journal is blocked", req.Diagnosis != nil, req.ActiveExecutions)
	}
	if !diagnoseNext.Load() {
		t.Fatal("the diagnosis request was dropped, want it asked again")
	}
	diagnoseNext.Store(false)
}
