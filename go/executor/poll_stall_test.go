package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

	// Without the reader the same reads time out and report the last read, never block.
	old := journalReadTimeout
	journalReadTimeout = 200 * time.Millisecond
	defer func() { journalReadTimeout = old }()
	e.obsDB = nil
	start = time.Now()
	if got := e.activeExecutions(); len(got) != 1 || got[0] != "x1" {
		t.Fatalf("stale active executions = %v, want the last read [x1]", got)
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
