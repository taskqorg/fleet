package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"fleet/contract"
)

// Requirement: contracts/host-protocol.schema.json PollRequest.activeExecutions: executor reports non-terminal commands
// and undelivered status receipts on every poll so the coordinator reconciles vanished runs promptly without dropping live ones.
// Risk: finished or failed-outbox runs stay omitted/retained incorrectly, or activeExecutions omits live runs during receipt retry.
func TestPollReportsActiveExecutions(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var captured contract.PollRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &captured)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"commands":[]}`)
	}))
	defer srv.Close()

	reader, err := openJournalReader(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	e := &executor{db: db, ex: db, obsDB: reader, root: t.TempDir(), url: srv.URL, token: "tok", host: "h-active"}
	t.Cleanup(func() { waitProbesIdle(e) })
	e.refreshSnapshot() // host facts (load) come from the snapshot, never from the poll itself

	// 1. Empty journal: non-nil empty slice (marshals as [], distinct from omitted legacy hosts).
	if got := e.activeExecutions(); got == nil || len(got) != 0 {
		t.Fatalf("empty activeExecutions = %#v, want non-nil empty slice", got)
	}
	if _, err := e.pollWait(t.Context(), 0); err != nil {
		t.Fatalf("empty pollWait: %v", err)
	}
	if captured.ActiveExecutions == nil || len(captured.ActiveExecutions) != 0 {
		t.Fatalf("captured empty ActiveExecutions = %#v", captured.ActiveExecutions)
	}
	if captured.Load == nil || captured.Load.Cpus == nil || *captured.Load.Cpus < 1 {
		t.Fatalf("captured poll Load = %#v, want cpus >= 1", captured.Load)
	}

	// 2. Open command (terminal=0) and finished command whose receipt is still in outbox both appear, sorted.
	if _, err := db.Exec(`INSERT INTO commands(id,body,terminal) VALUES
		('cmd-live','{"id":"cmd-live","executionId":"exec-live","kind":"start"}',0),
		('cmd-outbox','{"id":"cmd-outbox","executionId":"exec-outbox","kind":"start"}',1),
		('cmd-done','{"id":"cmd-done","executionId":"exec-done","kind":"start"}',1)`); err != nil {
		t.Fatal(err)
	}
	if err := queueTo(db, contract.RouteReceipts, contract.Receipt{
		HostId: "h-active", CommandId: "cmd-outbox", ExecutionId: "exec-outbox", Status: contract.ReceiptStatusUnknown,
		ProcessClosed: &contract.HostEvent{Data: json.RawMessage(`{"exitCode":0,"turnCompleted":true}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := queueTo(db, contract.RouteEvents, contract.HostEvents{
		HostId: "h-active", ExecutionId: "exec-done", Events: []contract.HostEvent{},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`UPDATE outbox SET enqueued_at=?,attempts=2,last_error='delivery timed out' WHERE route=?`,
		nowMs()-310000, contract.RouteReceipts.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pollWait(t.Context(), 0); err != nil {
		t.Fatalf("active pollWait: %v", err)
	}
	want := []string{"exec-live", "exec-outbox"}
	if !reflect.DeepEqual(captured.ActiveExecutions, want) {
		t.Fatalf("captured ActiveExecutions = %#v, want %#v", captured.ActiveExecutions, want)
	}

	snapshot := captured.Outbox
	if snapshot == nil || snapshot.JournalEpoch == nil || *snapshot.JournalEpoch != journalObservationEpoch ||
		snapshot.JournalPosition == nil || *snapshot.JournalPosition <= 0 || snapshot.Depth != 2 || len(snapshot.Executions) != 2 || snapshot.Oldest == nil ||
		snapshot.Oldest.Route != contract.RouteReceipts.Path || snapshot.Oldest.AgeMs < 310000 ||
		snapshot.Oldest.Attempts != 2 || snapshot.Oldest.LastError == nil || *snapshot.Oldest.LastError != "delivery timed out" {
		t.Fatalf("outbox evidence: %+v", snapshot)
	}
	queued := snapshot.Executions[1]
	if queued.ExecutionId != "exec-outbox" || !queued.TerminalQueued || queued.Depth != 1 || queued.OldestAgeMs < 310000 ||
		queued.Close == nil || queued.Close.ExitCode == nil || *queued.Close.ExitCode != 0 ||
		queued.Close.TurnCompleted == nil || !*queued.Close.TurnCompleted ||
		queued.Close.CleanupUnknown == nil || !*queued.Close.CleanupUnknown {
		t.Fatalf("execution queue evidence: %+v", queued)
	}

	// 3. Once the receipt leaves outbox (delivered or poisoned to outbox_failed), exec-outbox is no longer reported active.
	if _, err := db.Exec(`DELETE FROM outbox WHERE route=?`, contract.RouteReceipts.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pollWait(t.Context(), 0); err != nil {
		t.Fatalf("after-delete pollWait: %v", err)
	}
	wantAfter := []string{"exec-live"}
	if !reflect.DeepEqual(captured.ActiveExecutions, wantAfter) {
		t.Fatalf("captured ActiveExecutions after receipt leaves = %#v, want %#v", captured.ActiveExecutions, wantAfter)
	}
}
