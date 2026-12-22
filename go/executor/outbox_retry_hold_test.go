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

// Requirement (C05): a publishing receipt whose delivery times out never blocks the run's completion, stays queued,
// is delivered again unchanged and leaves once the coordinator confirms it. Risk (21 Dec 2026): it was set aside for
// good, so Fleet never learned of the pushed head or the merge request.
func TestPublishingReceiptOutlivesCompletion(t *testing.T) {
	for _, action := range []string{"publish_draft", "republish_draft", "request_merge"} {
		t.Run(action, func(t *testing.T) {
			resetRetryRows(t)
			var mu sync.Mutex
			var delivered []string
			var bodies []string
			confirm := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				defer mu.Unlock()
				delivered = append(delivered, r.URL.Path)
				if r.URL.Path == contract.RoutePublishingRecord.Path {
					bodies = append(bodies, string(body))
					if !confirm {
						w.WriteHeader(http.StatusGatewayTimeout)
					}
				}
				io.WriteString(w, "{}")
			}))
			defer server.Close()
			db := journal(t)
			defer db.Close()
			receipt := M{"action": action, "commandId": "start", "executionId": "run", "requestId": "r"}
			if err := queue(db, contract.RoutePublishingRecord.Path, receipt); err != nil {
				t.Fatal(err)
			}
			if err := queue(db, contract.RouteReceipts.Path, M{"executionId": "run", "commandId": "start", "status": "completed"}); err != nil {
				t.Fatal(err)
			}
			pass := func() {
				t.Helper()
				_ = flush(db, server.URL, "invented-token", "fixture-host") // reports the retained row
				holdMu.Lock()
				for key := range holds {
					if strings.HasPrefix(key, "row ") {
						delete(holds, key) // the backoff has passed
					}
				}
				holdMu.Unlock()
			}
			pass()
			if len(delivered) != 2 || delivered[1] != contract.RouteReceipts.Path || count(db, "outbox") != 1 {
				t.Fatalf("the completion waited for the receipt: %v", delivered)
			}
			for range timeoutAttemptLimit {
				pass()
			}
			if count(db, "outbox") != 1 || count(db, "outbox_failed") != 0 {
				t.Fatal("the receipt was dropped while its outcome is unknown")
			}
			confirm = true
			pass()
			pass()
			if len(bodies) != timeoutAttemptLimit+2 || count(db, "outbox") != 0 || count(db, "outbox_failed") != 0 {
				t.Fatalf("the confirmed receipt was not retired once: %d deliveries", len(bodies))
			}
			for _, body := range bodies {
				if body != bodies[0] {
					t.Fatalf("the receipt changed between deliveries: %s", body)
				}
			}
		})
	}
}

// A receipt that failed leaves its execution's lane only under the limits that set other rows aside, and never when the
// row is not a durable receipt.
func TestReceiptOutlivesLane(t *testing.T) {
	failed := outboxRow{durable: true, lastIndividualRetry: "delivery timed out", timeoutStreak: 1, enqueuedAt: nowMs()}
	limit, aged, fresh, other := failed, failed, failed, failed
	limit.timeoutStreak = timeoutAttemptLimit
	aged.enqueuedAt -= serverFailLimit
	fresh.lastIndividualRetry = ""
	other.durable = false
	for _, c := range []struct {
		name       string
		row        outboxRow
		completion bool
		want       bool
	}{
		{"one failure keeps the order", failed, false, false},
		{"completion behind", failed, true, true},
		{"timeout limit", limit, false, true},
		{"failing for 30 minutes", aged, false, true},
		{"not tried yet", fresh, true, false},
		{"other row", other, true, false},
	} {
		if got := c.row.outlivesLane(c.completion); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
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
