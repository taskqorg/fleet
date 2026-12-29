package main

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Own test O9: the host keeps reporting while a command, a disk, the journal or a remote hangs.
func TestHostKeepsAnswering(t *testing.T) {
	t.Run("hung command", hungCommandEnds)
	t.Run("poll without file access", pollReachesNoFileAccess)
	t.Run("journal writer", pollDoesNotWaitForWriter)
	t.Run("unknown activity", unknownActivityIsNotIdle)
	t.Run("heartbeat", heartbeatTakesNoCommands)
	t.Run("hung remote", readinessDoesNotWaitForGit)
	t.Run("spans of an outage", spansSurviveAnOutage)
	t.Run("free memory under a limit", headroomCountsInactiveCache)
}

func headroomCountsInactiveCache(t *testing.T) {
	dir := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(dir, "memory.current"), []byte("5000\n"), 0o600))
	noErr(t, os.WriteFile(filepath.Join(dir, "memory.stat"), []byte("anon 1000\ninactive_file 3000\nactive_file 1000\n"), 0o600))
	if free, ok := cgroupHeadroom(dir, 6000); free != 4000 || !ok {
		t.Fatalf("free %v %v, want 4000: only the inactive page cache counts as free", free, ok)
	}
}

func hungCommandEnds(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	started := time.Now()
	if _, err := boundedOutput(c, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("a hung command held its caller for %s: %v", time.Since(started), err)
	}
}

func readinessDoesNotWaitForGit(t *testing.T) {
	dir := t.TempDir()
	entered, release := filepath.Join(dir, "entered"), filepath.Join(dir, "release")
	bin := filepath.Join(dir, "bin")
	noErr(t, os.Mkdir(bin, 0o700))
	noErr(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n: > '"+entered+"'\nwhile [ ! -f '"+release+"' ]; do /bin/sleep 0.02; done\n"), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	checkout := filepath.Join(dir, "checkout")
	noErr(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o700))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", mustWriteCleanup(t, filepath.Join(dir, "accounts.json"),
		enc(M{"fixture": M{"harness": "codex", "readiness": "ready", "home": dir}})))
	none := filepath.Join(dir, "none") // the browser half of the check ends at once
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", none)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", none)
	ctx, cancel := context.WithCancel(t.Context())
	db := journal(t)
	host := &executor{db: db, ex: db, host: "h1", root: dir, stopCtx: ctx}
	t.Cleanup(func() {
		noErr(t, os.WriteFile(release, nil, 0o600))
		cancel()
		host.stopReadinessWork()
		host.stopLocalBrowserProbe()
	})
	done := make(chan error, 1)
	go func() {
		if err := host.run(M{"id": "ready", "executionId": "ready", "kind": "readiness", "payload": M{"projectId": "fixture", "verifyBeforePlacement": true,
			"project": M{"agentSiteAccess": M{"mode": "web"}, "execution": M{"tools": []any{"browser"}}, "roles": M{"worker": "codex"}, "repos": []any{M{"id": "fixture", "remote": "https://git.example.invalid/example/fixture"}},
				"environments": []any{M{"hostId": "h1", "checkoutPath": checkout}}}}}); err != nil {
			done <- err
			return
		}
		done <- host.tick()
	}()
	select {
	case err := <-done:
		noErr(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a hung git ls-remote blocked the owner loop")
	}
	for until := time.Now().Add(5 * time.Second); !exists(entered); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the readiness check never asked the remote")
		}
	}
}

// A host cut off from the coordinator keeps its spans up to a bound in bytes, sends each batch under one id until it is
// taken, shows its present state first when it is back, and reports what the bound removed. The backlog delays neither
// an update nor the outbox report.
func spansSurviveAnOutage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	db, err := openJournal(path)
	noErr(t, err)
	reader, err := openJournalReader(path) // as the poll reads
	noErr(t, err)
	status, answered, stuck := http.StatusGatewayTimeout, "{}", ""
	var got []contract.SpanBatchRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b contract.SpanBatchRequest
		in := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			in, _ = gzip.NewReader(r.Body)
		}
		json.NewDecoder(in).Decode(&b)
		got = append(got, b)
		if b.BatchId == stuck {
			w.WriteHeader(500)
		} else {
			w.WriteHeader(status)
		}
		io.WriteString(w, answered)
	}))
	defer srv.Close()
	t.Cleanup(func() { clearRetry(spanRetryKey) })
	send := func() {
		clearRetry(spanRetryKey)
		flush(db, srv.URL, "token", "h1") // its error is the refused delivery
	}
	batch := func(id string) contract.SpanBatchRequest {
		return contract.SpanBatchRequest{BatchId: id, Spans: []json.RawMessage{json.RawMessage(`{"name":"` + strings.Repeat("x", 1000) + `"}`)}}
	}
	ids := func() (out []string) {
		for _, b := range got {
			out = append(out, b.BatchId)
		}
		got = nil
		return out
	}
	const limit = 45_000
	for i := range 40 { // more than 32 batches
		noErr(t, queueSpanBatches(db, []contract.SpanBatchRequest{batch(strconv.Itoa(i))}, limit))
	}
	_, err = db.Exec("UPDATE outbox SET enqueued_at=enqueued_at-86400000")
	noErr(t, err)
	for _, status = range []int{504, 504, 504, 503, 403} {
		send()
	}
	// A stalled upload: a 400 that does not speak of the batch.
	status, answered = 400, `{"statusCode":400,"error":"Bad Request","message":"Invalid JSON body"}`
	send()
	if sent := ids(); !slices.Equal(sent, []string{"0", "0", "0", "0", "0", "0"}) || count(db, "outbox") != 40 || count(db, "outbox_failed") != 0 {
		t.Fatalf("sent %v, %d batches left; want the oldest again each time and all 40 kept", sent, count(db, "outbox"))
	}
	polls := pollsOKSince.Load()
	t.Cleanup(func() { pollsOKSince.Store(polls) })
	pollsOKSince.Store(0)
	if s, err := outboxSnapshot(t.Context(), db); err != nil || s.Depth != 40 || s.Oldest != nil {
		t.Fatalf("the first poll after an outage reports %+v, %v", s, err)
	}
	pollsOKSince.Store(1)
	if s, err := outboxSnapshot(t.Context(), db); err != nil || s.Oldest == nil || s.Oldest.Attempts != 6 || s.Oldest.AgeMs > time.Hour.Milliseconds() {
		t.Fatalf("a batch refused since a moment is reported as %+v, %v", s, err)
	}
	if idle, err := (&executor{db: db}).updateIdle(t.Context()); err != nil || idle != "" {
		t.Fatalf("spans hold an update: %v", err)
	}
	status, answered = http.StatusOK, "{}"
	noErr(t, queueSpanBatches(db, []contract.SpanBatchRequest{batch("now")}, limit))
	send()
	send()
	if sent := ids(); !slices.Equal(sent, []string{"now", "0"}) {
		t.Fatalf("after the return: sent %v, want the present minute, then the oldest", sent)
	}
	_, err = db.Exec("UPDATE outbox SET attempts=1") // each was tried once, in its own minute
	noErr(t, err)
	d := diagnosis(db)
	if s, err := outboxSnapshot(t.Context(), db); err != nil || s.Oldest != nil || d.Outbox.OldestAt != nil {
		t.Fatalf("a backlog in delivery is reported as delayed: %+v, %v, %+v", s, err, d.Outbox)
	}
	stuck = "1" // it always fails, and the present minute gets through before it
	for _, id := range []string{"a", "b"} {
		noErr(t, queueSpanBatches(db, []contract.SpanBatchRequest{batch(id)}, limit))
		send()
		send()
	}
	if sent := ids(); !slices.Equal(sent, []string{"a", "1", "b", "2"}) || count(db, "outbox") != 38 {
		t.Fatalf("sent %v, %d left; want the stuck batch passed and kept", sent, count(db, "outbox"))
	}
	// The stuck batch waits by its own growing pause, the others do not, and after a day the report names it.
	row := holds[spanBatchKey(2)]
	if row == nil {
		t.Fatal("the stuck batch has no pause of its own")
	}
	row.nextAt = 0
	send()
	if sent := ids(); !slices.Equal(sent, []string{"1"}) || holds[spanBatchKey(2)].attempts != 1 || retryWaiting(spanRetryKey) {
		t.Fatalf("sent %v; want the stuck batch again, and only it to wait longer", sent)
	}
	if s, err := outboxSnapshot(t.Context(), reader); err != nil || s.Oldest != nil {
		t.Fatalf("a batch that just began to fail alone is reported as %+v, %v", s, err)
	}
	holds[spanBatchKey(2)].firstAt -= stuckSpanTries.Milliseconds()
	if s, err := outboxSnapshot(t.Context(), reader); err != nil || s.Oldest == nil || s.Oldest.AgeMs < stuckSpanReport.Milliseconds() ||
		!strings.HasPrefix(deref(s.Oldest.LastError), "batch 1: ") || !strings.Contains(*s.Oldest.LastError, "500") {
		t.Fatalf("a stuck batch of a day is reported as %+v, %v", s, err)
	}
	stuck = ""
	noErr(t, queueSpanBatches(db, []contract.SpanBatchRequest{batch("c"), batch("d")}, limit))
	for range 3 { // two later batches again, but the oldest was not tried between them
		send()
	}
	if sent := ids(); !slices.Equal(sent, []string{"d", "c", "3"}) {
		t.Fatalf("sent %v; want the untried oldest batch next", sent)
	}
	// Two evictions, the second takes the first gap along.
	before, lost := count(db, "outbox"), spanOutboxDropped.Load()
	noErr(t, queueSpanBatches(db, nil, limit/3))
	first := ""
	noErr(t, db.QueryRow("SELECT json_extract(body,'$.batchId') FROM outbox ORDER BY rowid DESC LIMIT 1").Scan(&first))
	_, err = db.Exec("UPDATE outbox SET enqueued_at=?", nowMs()) // only the gap still knows of yesterday
	noErr(t, err)
	for i := range 20 {
		noErr(t, queueSpanBatches(db, []contract.SpanBatchRequest{batch(fmt.Sprint("new", i))}, limit/3))
	}
	var left, removed int
	if err := db.QueryRow("SELECT 1 FROM outbox WHERE json_extract(body,'$.batchId')=?", first).Scan(new(int)); !strings.HasPrefix(first, "gap-") || err != sql.ErrNoRows {
		t.Fatalf("the larger gap reuses the id %s: %v", first, err)
	}
	var longest int64
	noErr(t, db.QueryRow(`SELECT count(*) FILTER (WHERE items IS NULL), sum(items), max(duration) FROM (SELECT json_extract(body,'$.spans[0].items') AS items,
		json_extract(body,'$.spans[0].duration_ns') AS duration FROM outbox)`).Scan(&left, &removed, &longest))
	if left+removed != before+20 || spanOutboxDropped.Load()-lost != uint64(removed) || longest < int64(23*time.Hour) {
		t.Fatalf("%d spans left, %d in gaps, %d counted, of %d; the longest gap is %s", left, removed, spanOutboxDropped.Load()-lost, before+20, time.Duration(longest))
	}
	send()
	var gap obs.Span
	if len(got) != 1 || json.Unmarshal(got[0].Spans[0], &gap) != nil || gap.Name != spanGap || !obs.Valid(&gap) {
		t.Fatalf("after the bound: sent %+v, want the gap", got)
	}
	// A batch whose content the coordinator refuses goes and leaves a gap; a refused gap leaves none.
	rows := count(db, "outbox")
	noErr(t, queueSpanBatches(db, []contract.SpanBatchRequest{batch("bad")}, limit))
	status, answered, got = 400, `{"statusCode":400,"error":"Bad Request","message":"Expected batchId and at most 5000 spans"}`, nil
	send()
	send()
	gap = obs.Span{}
	if len(got) != 2 || got[0].BatchId != "bad" || json.Unmarshal(got[1].Spans[0], &gap) != nil || gap.Name != spanGap || *gap.Items != 1 ||
		gap.Attrs[spanDropReason] != "refused" || count(db, "outbox") != rows {
		t.Fatalf("after a refusal: sent %+v, %d rows; want the batch, then its gap, and %d rows", got, count(db, "outbox"), rows)
	}
}
