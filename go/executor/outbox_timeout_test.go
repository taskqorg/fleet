package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A timed-out tool must leave the lane after bounded retries so the run can
// report its remaining events and completion in order, even across a restart.
func TestTimedOutToolDoesNotStrandTerminalReceipt(t *testing.T) {
	for _, status := range []int{http.StatusGatewayTimeout, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			checkFailureAheadOfReceipt(t, status)
		})
	}
}

func checkFailureAheadOfReceipt(t *testing.T, status int) {
	t.Helper()
	resetRetryRows(t)
	shortDelivery(t)
	var mu sync.Mutex
	var delivered []string
	toolAttempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/hosts/agent-tools" {
			mu.Lock()
			toolAttempts++
			first := toolAttempts == 1
			mu.Unlock()
			if first || status == http.StatusBadGateway {
				w.WriteHeader(status)
				io.WriteString(w, "{}")
				return
			}
			<-r.Context().Done()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/hosts/receipts" {
			delivered = append(delivered, "completed")
		} else {
			for _, ev := range jArr(decM(string(body)), "events") {
				delivered = append(delivered, jStr(ev, "id"))
			}
		}
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	tool := M{"executionId": "fixture-run", "commandId": "fixture-start", "agentToolKey": "fixture-tool"}
	if err := journalOnce(db, "fixture-tool", enc(tool), "/api/hosts/agent-tools", "fixture-run"); err != nil {
		t.Fatal(err)
	}
	var toolRow int64
	if err := db.QueryRow("SELECT rowid FROM outbox").Scan(&toolRow); err != nil {
		t.Fatal(err)
	}
	if err := queue(db, "/api/hosts/events", M{"executionId": "fixture-run", "events": []M{{"id": "last-report"}}}); err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		if err := flush(db, server.URL, "invented-token", "fixture-host"); err == nil {
			t.Fatal("expected a timeout while the tool can still retry")
		}
		if count(db, "outbox") != 2 || count(db, "outbox_failed") != 0 {
			t.Fatal("the report passed a row that was still retryable")
		}
		if !retryWaiting(rowKey(toolRow)) {
			t.Fatal("expected the timed-out tool to be in backoff")
		}
		if attempt == 0 {
			clearRetry(rowKey(toolRow)) // the backoff is in memory and disappears on restart
		}
	}
	if err := queue(db, "/api/hosts/receipts", M{"executionId": "fixture-run", "commandId": "fixture-start", "status": "completed"}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // deliver the receipt, then the generated outbox.failed report
		if err := flush(db, server.URL, "invented-token", "fixture-host"); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"last-report", "completed", "outbox-failed-1"}; !slices.Equal(delivered, want) {
		t.Fatalf("delivered %v, want %v", delivered, want)
	}
	var reason, response string
	if err := db.QueryRow("SELECT reason FROM outbox_failed WHERE body=?", enc(tool)).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT response FROM delegation_requests WHERE id='fixture-tool'").Scan(&response); err != nil {
		t.Fatal(err)
	}
	if pending := count(db, "outbox"); toolAttempts != 2 || pending != 0 || !strings.Contains(reason, "row 1") ||
		!strings.Contains(response, "Outcome unknown") {
		t.Fatalf("attempts=%d, pending=%d, reason=%q, response=%q", toolAttempts, pending, reason, response)
	}
}

// Requirement: terminal receipts follow acknowledged events; risk: an oversized slow batch retries forever and leaves a physically closed execution running.
func TestEventBatchTimeoutFallsBackWithoutLosingTerminal(t *testing.T) {
	old := deliveryClient
	deliveryClient = &http.Client{Timeout: 40 * time.Millisecond, CheckRedirect: noRedirect}
	defer func() { deliveryClient = old }()
	var mu sync.Mutex
	seen := map[string]bool{}
	terminal := false
	batches := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		v := decM(string(b))
		events := jArr(v, "events")
		mu.Lock()
		if len(events) > 1 {
			batches++
			seen[jStr(events[0], "id")] = true
			mu.Unlock()
			<-r.Context().Done()
			return
		}
		for _, ev := range events {
			seen[jStr(ev, "id")] = true
		}
		if r.URL.Path == "/api/hosts/receipts" {
			terminal = len(seen) == 2
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	for _, id := range []string{"fixture-1", "fixture-2"} {
		if err := queue(db, "/api/hosts/events", M{"executionId": "fixture", "events": []any{M{"id": id}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := queue(db, "/api/hosts/receipts", M{"executionId": "fixture", "commandId": "fixture-start", "status": "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if batches != 1 || len(seen) != 2 || !terminal || count(db, "outbox") != 0 || count(db, "outbox_failed") != 0 {
		t.Fatalf("batches=%d events=%d terminal=%v pending=%d", batches, len(seen), terminal, count(db, "outbox"))
	}
}

// Completion reports survive repeated timeouts and settle with the same
// tool key before the run's terminal receipt.
func TestWorkerDoneOutboxSurvivesDeadline(t *testing.T) {
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	var attempts, completed int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/hosts/agent-tools" {
			if jStr(decM(string(body)), "agentToolKey") != "fixture-done" {
				t.Error("completion tool identity changed")
			}
			attempts++
			if attempts <= timeoutAttemptLimit {
				w.WriteHeader(http.StatusGatewayTimeout)
			}
		} else if r.URL.Path == "/api/hosts/receipts" {
			completed++
		}
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	report := M{"executionId": "fixture-run", "agentToolKey": "fixture-done", "request": M{
		"method": "tools/call", "params": M{"name": "worker_done", "arguments": M{"outcome": "succeeded"}},
	}}
	if err := journalOnce(db, "fixture-done", enc(report), "/api/hosts/agent-tools", "fixture-run"); err != nil {
		t.Fatal(err)
	}
	if err := queue(db, "/api/hosts/receipts", M{"executionId": "fixture-run", "status": "completed"}); err != nil {
		t.Fatal(err)
	}
	for range timeoutAttemptLimit {
		if err := flush(db, server.URL, "invented-token", "fixture-host"); err == nil || count(db, "outbox") != 2 {
			t.Fatalf("completion reports were lost or overtaken after timeout: %v", err)
		}
		clearRetry(rowKey(1))
	}
	if err := flush(db, server.URL, "invented-token", "fixture-host"); err != nil {
		t.Fatal(err)
	}
	if completed != 1 || count(db, "outbox") != 0 || count(db, "outbox_failed") != 0 {
		t.Fatal("completion did not settle after the request recovered")
	}
}

func TestSpanTimeoutUsesFailedOutbox(t *testing.T) {
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	for range diagnosedOutboxFailures {
		if _, err := db.Exec("INSERT INTO outbox_failed(route,body,status,reason,failed_at) VALUES(?,?,?,?,?)",
			spansRoute, "{}", 504, "invented prior timeout", nowMs()); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer server.Close()
	if err := queue(db, spansRoute, M{"batchId": "fixture", "spans": []M{{}}}); err != nil {
		t.Fatal(err)
	}
	for range timeoutAttemptLimit {
		_ = flush(db, server.URL, "invented-token", "fixture-host")
		clearRetry(spanRetryKey)
	}
	var body string
	if err := db.QueryRow("SELECT body FROM outbox_failed ORDER BY rowid DESC LIMIT 1").Scan(&body); err != nil {
		t.Fatal(err)
	}
	report := diagnosis(db)
	if body != "{}" || count(db, "outbox") != 0 || count(db, "outbox_failed") != diagnosedOutboxFailures ||
		len(report.OutboxFailed) != diagnosedOutboxFailures || !strings.Contains(report.OutboxFailed[0].Reason, "row 1") {
		t.Fatalf("span timeout did not retain bounded metadata: payload=%q, diagnoses=%+v", body, report.OutboxFailed)
	}
}
