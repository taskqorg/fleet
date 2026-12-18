package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
)

func resetRetryRows(t *testing.T) {
	t.Helper()
	clear := func() {
		holdMu.Lock()
		for k := range holds {
			if strings.HasPrefix(k, "row ") {
				delete(holds, k)
			}
		}
		holdMu.Unlock()
	}
	clear()
	heldOnly.Store(false)
	t.Cleanup(func() { clear(); heldOnly.Store(false) })
}

func TestRequeueTimedOutPublishingReceiptOnly(t *testing.T) {
	t.Setenv("FLEET_REPLAY_PUBLISHING_RECEIPTS", "1")
	db := journal(t)
	rows := []struct {
		body   string
		status int
		reason string
	}{
		{`{"action":"publish_draft","commandId":"relay-1","result":{"number":42}}`, 0, "Set aside outbox row 1. Failed before completion: delivery timed out. Outcome unknown."},
		{`{"action":"publish_draft","commandId":"relay-3"}`, 0, "Set aside outbox row 5. Consecutive delivery timeouts 3. Outcome unknown."},
		{`{"action":"publish_draft","commandId":"relay-4"}`, 504, "Set aside outbox row 6. Consecutive delivery timeouts 3. Outcome unknown."},
		{`{"action":"status","commandId":"status-1"}`, 0, "Set aside outbox row 2. Failed before completion: delivery timed out. Outcome unknown."},
		{`{"action":"publish_draft"}`, 0, "Set aside outbox row 3. Failed before completion: delivery timed out. Outcome unknown."},
		{`{"action":"publish_draft","commandId":"relay-2"}`, 403, "refused"},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO outbox_failed(route,body,status,reason,failed_at) VALUES(?,?,?,?,0)`, "/api/hosts/publishing/record", r.body, r.status, r.reason); err != nil {
			t.Fatal(err)
		}
	}
	if err := requeueUnauthorized(db); err != nil {
		t.Fatal(err)
	}
	if count(db, "outbox") != 3 || count(db, "outbox_failed") != 3 {
		t.Fatalf("unexpected replay selection")
	}
	var body string
	if err := db.QueryRow(`SELECT body FROM outbox ORDER BY rowid LIMIT 1`).Scan(&body); err != nil || body != rows[0].body {
		t.Fatalf("body changed: %q %v", body, err)
	}
	if err := requeueUnauthorized(db); err != nil {
		t.Fatal(err)
	}
	if count(db, "outbox") != 3 {
		t.Fatal("requeued twice")
	}
}

func TestPublishingReceiptReplayDefaultsOff(t *testing.T) {
	t.Setenv("FLEET_REPLAY_PUBLISHING_RECEIPTS", "")
	db := journal(t)
	if _, err := db.Exec(`INSERT INTO outbox_failed(route,body,status,reason,failed_at) VALUES(?,?,?,?,0)`, "/api/hosts/publishing/record", `{"action":"publish_draft","commandId":"relay"}`, 0, "Set aside outbox row 1. Failed before completion: delivery timed out. Outcome unknown."); err != nil {
		t.Fatal(err)
	}
	if err := requeueUnauthorized(db); err != nil {
		t.Fatal(err)
	}
	if count(db, "outbox") != 0 || count(db, "outbox_failed") != 1 {
		t.Fatal("replay must stay off until coordinator is ready")
	}
}

func shortDelivery(t *testing.T) {
	t.Helper()
	old := deliveryClient
	deliveryClient = &http.Client{Timeout: 40 * time.Millisecond, CheckRedirect: noRedirect}
	t.Cleanup(func() { deliveryClient = old })
}

// Requirement: a row that times out or gets a 5xx holds only its own execution; other executions' rows keep flowing,
// on its route too. Risk (16 Nov 2026): one cancelled /api/hosts/project-operations request at the head of the outbox
// stopped every later row, including other executions' terminal receipts.
func TestRetryingRowHoldsOnlyItsExecution(t *testing.T) {
	resetRetryRows(t)
	shortDelivery(t)
	var mu sync.Mutex
	delivered := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/api/hosts/project-operations", strings.Contains(string(b), `"slow-event`):
			<-r.Context().Done() // slower than the delivery deadline
			return
		case r.URL.Path == "/api/hosts/delegations":
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "{}")
			return
		}
		mu.Lock()
		delivered[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	rows := []struct {
		route string
		value M
	}{
		{"/api/hosts/project-operations", M{"executionId": "slow-op", "commandId": "slow-cmd", "delegation": M{"requestId": "r1"}}},
		{"/api/hosts/delegations", M{"executionId": "bad-gateway", "commandId": "bg-cmd", "delegation": M{"requestId": "r2"}}},
		{"/api/hosts/events", M{"executionId": "slow-op", "events": []any{M{"id": "held-behind-op"}}}},
		{"/api/hosts/events", M{"executionId": "slow-ingest", "events": []any{M{"id": "slow-event-1"}}}},
		{"/api/hosts/events", M{"executionId": "slow-ingest", "events": []any{M{"id": "slow-event-2"}}}},
		{"/api/hosts/events", M{"executionId": "other", "events": []any{M{"id": "other-1"}}}},
		{"/api/hosts/receipts", M{"executionId": "other", "commandId": "other-cmd", "status": "completed"}},
	}
	for _, r := range rows {
		if err := queue(db, r.route, r.value); err != nil {
			t.Fatal(err)
		}
	}
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err == nil {
		t.Fatal("flush reported success with rows still retrying")
	}
	mu.Lock()
	defer mu.Unlock()
	if delivered["/api/hosts/events"] != 1 || delivered["/api/hosts/receipts"] != 1 {
		t.Fatalf("other execution not delivered past the retrying rows: %v", delivered)
	}
	if n := count(db, "outbox"); n != 5 || count(db, "outbox_failed") != 0 {
		t.Fatalf("pending=%d failed=%d, want the two slow executions' rows and the 502 row queued", n, count(db, "outbox_failed"))
	}
}

// Requirement: a retrying row waits out its own backoff instead of costing a full delivery deadline on every pass.
func TestRetryingRowBacksOff(t *testing.T) {
	resetRetryRows(t)
	shortDelivery(t)
	var mu sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		mu.Lock()
		attempts++
		mu.Unlock()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	if err := queue(db, "/api/hosts/project-operations", M{"executionId": "slow", "commandId": "c", "delegation": M{"requestId": "r"}}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_ = flush(db, server.URL, "invented-token", "fixture-host")
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 || count(db, "outbox") != 1 {
		t.Fatalf("attempts=%d pending=%d, want one attempt inside the backoff and the row kept", attempts, count(db, "outbox"))
	}
}

// Requirement: a connection reset on one row is that row's retry, not an unreachable coordinator; 503 stops the pass.
func TestResetRowRetriesAlone503StopsPass(t *testing.T) {
	resetRetryRows(t)
	shortDelivery(t)
	var mu sync.Mutex
	delivered, unavailable := 0, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		down := unavailable
		mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.Contains(string(b), "reset-me") {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		mu.Lock()
		delivered++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	queue(db, "/api/hosts/agent-tools", M{"executionId": "reset", "commandId": "c", "agentToolKey": "reset-me"})
	queue(db, "/api/hosts/receipts", M{"executionId": "fine", "commandId": "c", "status": "completed"})
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err == nil || delivered != 1 || count(db, "outbox") != 1 {
		t.Fatalf("err=%v delivered=%d pending=%d, want the reset row kept and the other delivered", err, delivered, count(db, "outbox"))
	}
	mu.Lock()
	unavailable = true
	mu.Unlock()
	resetRetryRows(t)
	queue(db, "/api/hosts/receipts", M{"executionId": "later", "commandId": "c", "status": "completed"})
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err == nil || count(db, "outbox") != 2 || !heldOnly.Load() {
		t.Fatalf("err=%v pending=%d heldOnly=%v, want 503 to stop the pass with every row kept", err, count(db, "outbox"), heldOnly.Load())
	}
}

// Requirement: an unreachable coordinator (connection refused) stops the pass at once and keeps every row.
func TestUnreachableCoordinatorStopsFlush(t *testing.T) {
	resetRetryRows(t)
	shortDelivery(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()
	ln.Close()
	db := journal(t)
	defer db.Close()
	for _, route := range []string{"/api/hosts/receipts", "/api/hosts/events", "/api/hosts/agent-tools"} {
		if err := queue(db, route, M{"executionId": route, "commandId": "c"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := flush(db, url, "invented-token", "fixture-host"); err == nil {
		t.Fatal("flush reported success against an unreachable coordinator")
	}
	if count(db, "outbox") != 3 || !heldOnly.Load() {
		t.Fatalf("pending=%d heldOnly=%v, want every row kept and the long interval", count(db, "outbox"), heldOnly.Load())
	}
	holdMu.Lock()
	defer holdMu.Unlock()
	for k := range holds {
		if strings.HasPrefix(k, "row ") {
			t.Fatalf("an unreachable coordinator put rows into backoff: %v", holds)
		}
	}
}

// Requirement: a row the coordinator answers with a server error on every attempt is set aside after serverFailLimit,
// so the rows behind it in its lane deliver. Risk (2026-11-26): a deterministic 500 on an agent tool result held a
// finished run's completion receipt, and the host's update drain, for two hours.
func TestServerErrorRowSetAsideAfterLimit(t *testing.T) {
	resetRetryRows(t)
	var mu sync.Mutex
	events := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		if r.URL.Path == "/api/hosts/agent-tools" {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"can't scan NULL"}`)
			return
		}
		mu.Lock()
		events++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	if err := queue(db, "/api/hosts/agent-tools", M{"executionId": "run", "commandId": "c", "agentToolKey": "c:agent:1"}); err != nil {
		t.Fatal(err)
	}
	if err := queue(db, "/api/hosts/events", M{"executionId": "run", "events": []M{{"id": "after-tool"}}}); err != nil {
		t.Fatal(err)
	}
	_ = flush(db, server.URL, "invented-token", "fixture-host")
	if count(db, "outbox") != 2 || events != 0 {
		t.Fatalf("pending=%d events=%d, want both held behind the failing row", count(db, "outbox"), events)
	}
	holdMu.Lock()
	for _, h := range holds {
		h.firstAt -= serverFailLimit
		h.nextAt = 0
	}
	holdMu.Unlock()
	for range 2 { // the second pass delivers the outbox.failed event the first one queued
		if err := flush(db, server.URL, "invented-token", "fixture-host"); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if count(db, "outbox") != 0 || events != 2 {
		t.Fatalf("pending=%d events=%d, want the failing row set aside and the follower delivered", count(db, "outbox"), events)
	}
	if count(db, "outbox_failed") != 1 {
		t.Fatal("the set-aside row is not recorded for the owner")
	}
}

// A dial failure on the telemetry route must never hold execution deliveries.
func TestUnreachableSpanLaneLeavesWorkAvailable(t *testing.T) {
	resetRetryRows(t)
	t.Cleanup(func() { clearRetry(spanRetryKey) })
	db := journal(t)
	defer db.Close()
	if err := queue(db, spansRoute, M{"batchId": "fixture", "spans": []M{{}}}); err != nil {
		t.Fatal(err)
	}
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	if err := flush(db, closed.URL, "invented-token", "fixture-host"); err == nil {
		t.Fatal("expected span delivery to fail")
	}
	if stoppedUntil(db) || heldOnly.Load() || count(db, "outbox") != 1 {
		t.Fatal("span failure set a global hold or removed the pending batch")
	}

	if err := queue(db, "/api/hosts/events", M{"executionId": "fixture-execution", "events": []M{{"id": "event"}}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == spansRoute {
			http.Error(w, "fixture: rejected span batch", http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/api/hosts/events" {
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		io.WriteString(w, `{}`)
	}))
	defer server.Close()
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err != nil {
		t.Fatal(err)
	}
	var eventRows int
	if err := db.QueryRow("SELECT count(*) FROM outbox WHERE route=?", "/api/hosts/events").Scan(&eventRows); err != nil || eventRows != 0 {
		t.Fatalf("work stayed queued: %d, %v", eventRows, err)
	}
	before := spanOutboxDropped.Load()
	clearRetry(spanRetryKey)
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err != nil {
		t.Fatal(err)
	}
	if count(db, "outbox") != 0 || count(db, "outbox_failed") != 0 || spanOutboxDropped.Load()-before != 1 {
		t.Fatal("permanently rejected span payload was retained or not counted")
	}
}

func TestMergePreflightReplacementRetryState(t *testing.T) {
	for _, mode := range []string{"pending backoff", "aged server failure", "late success", "late failure"} {
		t.Run(mode, func(t *testing.T) {
			resetRetryRows(t)
			db := journal(t)
			defer db.Close()
			const prefix = "pub:fixture:merge-scope:retry"
			const oldKey, newKey = prefix + ":old", prefix + ":new"
			route := contract.RoutePublishingRecord.Path
			queuePreflight := func(key, execution string) {
				t.Helper()
				body := enc(M{"agentToolKey": key, "action": contract.ForgeMergeScopeCheck, "executionId": execution})
				if err := journalOnce(db, key, body, route, ""); err != nil {
					t.Fatal(err)
				}
			}
			rowID := func() int64 {
				t.Helper()
				var id int64
				if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			queuePreflight(oldKey, "old-execution")
			before := rowID()
			replace := func() {
				t.Helper()
				if err := dropMergeScopeAcks(db, prefix, contract.PublishingHostRecord{CommandId: new("fixture")}); err != nil {
					t.Fatal(err)
				}
				queuePreflight(newKey, "new-execution")
				if fresh := rowID(); fresh != before {
					t.Fatalf("fixture did not reuse row id: %d != %d", fresh, before)
				}
			}

			late := strings.HasPrefix(mode, "late ")
			started, release := make(chan struct{}), make(chan struct{})
			var unblock sync.Once
			newAttempts := make(chan struct{}, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), newKey) {
					newAttempts <- struct{}{}
				} else if late {
					close(started)
					<-release
					if mode == "late success" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"ok":true,"mergeScopeChecked":true}`))
						return
					}
				}
				http.Error(w, "fixture local server failure", http.StatusInternalServerError)
			}))
			defer srv.Close()
			defer unblock.Do(func() { close(release) })
			flushOnce := func() error { return flush(db, srv.URL, "invented-token", "fixture-host") }

			if late {
				wait, err := startFlush(db, srv.URL, "invented-token", "fixture-host")
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("old send did not reach the coordinator fixture")
				}
				replace()
				if err := flushOnce(); err == nil || len(newAttempts) != 1 {
					t.Fatalf("replacement did not enter its own retry: %v, attempts=%d", err, len(newAttempts))
				}
				holdMu.Lock()
				for key, h := range holds {
					if strings.HasPrefix(key, "row ") {
						h.nextAt = nowMs() + 64_000
					}
				}
				holdMu.Unlock()
				unblock.Do(func() { close(release) })
				if err := wait(); err != nil {
					t.Fatalf("late settlement failed: %v", err)
				}
				if err := flushOnce(); err != nil || len(newAttempts) != 1 {
					t.Fatalf("late settlement cleared replacement backoff: %v, attempts=%d", err, len(newAttempts))
				}
			} else {
				if err := flushOnce(); err == nil {
					t.Fatal("initial server error did not start a retry")
				}
				holdMu.Lock()
				var old *hold
				for key, h := range holds {
					if strings.HasPrefix(key, "row ") {
						old = h
						break
					}
				}
				if old != nil {
					if mode == "aged server failure" {
						old.firstAt, old.nextAt = nowMs()-serverFailLimit-1000, 0
					} else {
						old.nextAt = nowMs() + 64_000
					}
				}
				holdMu.Unlock()
				if old == nil {
					t.Fatal("old preflight has no local retry state")
				}
				replace()
				if err := flushOnce(); err == nil || len(newAttempts) != 1 {
					t.Fatalf("replacement did not get its first retryable send: %v, attempts=%d", err, len(newAttempts))
				}
			}

			var attempts int
			var replied bool
			if err := db.QueryRow("SELECT attempts FROM outbox WHERE rowid=?", before).Scan(&attempts); err != nil ||
				attempts != 1 || count(db, "outbox_failed") != 0 {
				t.Fatalf("new preflight was lost or prematurely exhausted: attempts=%d, err=%v", attempts, err)
			}
			if err := db.QueryRow("SELECT response IS NOT NULL FROM delegation_requests WHERE id=?", newKey).Scan(&replied); err != nil || replied {
				t.Fatalf("new preflight got an unrelated terminal response: %v, err=%v", replied, err)
			}
			holdMu.Lock()
			var rowHolds int
			for key := range holds {
				if strings.HasPrefix(key, "row ") {
					rowHolds++
				}
			}
			holdMu.Unlock()
			if rowHolds != 1 {
				t.Fatalf("expected only the replacement's hold, got %d", rowHolds)
			}
		})
	}
}
