package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: an outbox row the coordinator needs longer than the heartbeat deadline to ingest is delivered by one
// request; the rows behind it (the terminal receipt) follow without waiting for repeated attempts.
// Risk: each attempt is cut at the heartbeat deadline, the coordinator rolls the cancelled ingest back, and the same
// work restarts from scratch, so a slow process.closed batch holds the whole outbox for several deadlines.
func TestSlowIngestDeliveredByOneRequest(t *testing.T) {
	if deliveryClient.Timeout <= outboxClient.Timeout {
		t.Fatalf("delivery deadline %v is not longer than the heartbeat deadline %v", deliveryClient.Timeout, outboxClient.Timeout)
	}
	// Scaled: ingest 150 ms, heartbeat deadline 40 ms, delivery deadline 1 s.
	oldHeartbeat, oldDelivery := outboxClient, deliveryClient
	outboxClient = &http.Client{Timeout: 40 * time.Millisecond, CheckRedirect: noRedirect}
	deliveryClient = &http.Client{Timeout: time.Second, CheckRedirect: noRedirect}
	defer func() { outboxClient, deliveryClient = oldHeartbeat, oldDelivery }()
	var mu sync.Mutex
	attempts, stored := map[string]int{}, []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // the server notices a client cancel only after the body is read
		mu.Lock()
		attempts[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/api/hosts/events" {
			select { // a slow ingest: longer than the heartbeat deadline, committed only if the client still waits
			case <-time.After(150 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		mu.Lock()
		stored = append(stored, r.URL.Path)
		mu.Unlock()
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	db := journal(t)
	defer db.Close()
	if err := queue(db, "/api/hosts/events", M{"executionId": "fixture", "events": []any{M{"id": "closed", "type": "process.closed"}}}); err != nil {
		t.Fatal(err)
	}
	if err := queue(db, "/api/hosts/receipts", M{"executionId": "fixture", "commandId": "fixture-start", "status": "completed"}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	for i := 0; i < 5 && count(db, "outbox") > 0; i++ { // the outbox loop retries a failed flush
		flush(db, server.URL, "invented-token", "fixture-host")
	}
	mu.Lock()
	defer mu.Unlock()
	if count(db, "outbox") != 0 || attempts["/api/hosts/events"] != 1 || len(stored) != 2 || stored[1] != "/api/hosts/receipts" {
		t.Fatalf("pending=%d event attempts=%d stored=%v", count(db, "outbox"), attempts["/api/hosts/events"], stored)
	}
	t.Logf("slow event and receipt delivered in %v", time.Since(began).Round(time.Millisecond))
}

func TestBundledCloseFallsBackOnLegacyReceiptDecoder(t *testing.T) {
	db := journal(t)
	defer db.Close()
	var mu sync.Mutex
	var stored []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case contract.RouteReceipts.Path:
			var receipt contract.Receipt
			if err := json.NewDecoder(r.Body).Decode(&receipt); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			if receipt.ProcessClosed != nil {
				w.WriteHeader(400)
				io.WriteString(w, `{"message":"Invalid body"}`)
				return
			}
			stored = append(stored, string(receipt.Status))
		case contract.RouteEvents.Path:
			var events contract.HostEvents
			if err := json.NewDecoder(r.Body).Decode(&events); err != nil || len(events.Events) != 1 {
				t.Errorf("legacy close: %+v, %v", events, err)
				w.WriteHeader(500)
				return
			}
			closed := typedRaw[contract.ProcessClosed](events.Events[0].Data)
			if events.Events[0].Id == "old-fixture-start-4" {
				if string(events.Events[0].Data) != "null" {
					t.Error("fallback changed an older close that might already have been delivered")
				}
			} else {
				if !closed.StdoutClosed {
					t.Error("legacy close lost its process evidence")
				}
				var epoch string
				var position int64
				err := db.QueryRow(`SELECT json_extract(body,'$.processClosed.data.receiptJournalEpoch'),
					json_extract(body,'$.processClosed.data.receiptJournalPosition')
					FROM outbox WHERE route=? AND json_extract(body,'$.commandId')='fixture-start'`, contract.RouteReceipts.Path).Scan(&epoch, &position)
				if err != nil || epoch != journalObservationEpoch || closed.ReceiptJournalEpoch == nil || *closed.ReceiptJournalEpoch != epoch ||
					position <= 0 || closed.ReceiptJournalPosition == nil || *closed.ReceiptJournalPosition != position {
					t.Errorf("legacy close lacks the durable receipt observation: stored=%s/%d, err=%v", epoch, position, err)
				}
			}
			stored = append(stored, events.Events[0].Id)
		}
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	closed := newHostEvent("fixture-start", 4, "process.closed", contract.ProcessClosed{StdoutClosed: true, ReceiptJournalPosition: new(int64)})
	receipt := contract.Receipt{HostId: "fixture-host", ExecutionId: "fixture", CommandId: "fixture-start",
		Status: contract.ReceiptStatusCompleted, ProcessClosed: &closed}
	if err := queueTo(db, contract.RouteReceipts, receipt); err != nil {
		t.Fatal(err)
	}
	oldClose := newHostEvent("old-fixture-start", 4, "process.closed", contract.ProcessClosed{StdoutClosed: true})
	oldReceipt := receipt
	oldReceipt.CommandId, oldReceipt.ProcessClosed = "old-fixture-start", &oldClose
	if err := queueTo(db, contract.RouteReceipts, oldReceipt); err != nil {
		t.Fatal(err)
	}
	if err := flush(db, server.URL, "invented-token", receipt.HostId); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if count(db, "outbox") != 0 || !slices.Equal(stored, []string{closed.Id, "completed", oldClose.Id, "completed"}) {
		t.Fatalf("pending=%d stored=%v", count(db, "outbox"), stored)
	}
}

func TestLegacyCloseFailureRecordsAttemptOnStampedBody(t *testing.T) {
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RouteReceipts.Path {
			w.WriteHeader(400)
			io.WriteString(w, `{"message":"Invalid body"}`)
			return
		}
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	closed := newHostEvent("fixture-start", 4, "process.closed", contract.ProcessClosed{StdoutClosed: true, ReceiptJournalPosition: new(int64)})
	receipt := contract.Receipt{HostId: "fixture-host", ExecutionId: "fixture", CommandId: "fixture-start", Status: contract.ReceiptStatusCompleted, ProcessClosed: &closed}
	if err := queueTo(db, contract.RouteReceipts, receipt); err != nil {
		t.Fatal(err)
	}
	_ = flush(db, server.URL, "invented-token", receipt.HostId)
	var attempts, position int
	if err := db.QueryRow(`SELECT attempts, json_extract(body,'$.processClosed.data.receiptJournalPosition') FROM outbox WHERE route=?`, contract.RouteReceipts.Path).Scan(&attempts, &position); err != nil || attempts != 1 || position <= 0 {
		t.Fatalf("attempts=%d position=%d err=%v", attempts, position, err)
	}
}

func TestProjectOperationsRecordsSuccessfulDeliveryLatency(t *testing.T) {
	const delay = 100 * time.Millisecond
	var spans []*obs.Span
	obs.SetSink(func(span *obs.Span) { spans = append(spans, span) })
	t.Cleanup(func() { obs.SetSink(nil) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		io.WriteString(w, "{}")
	}))
	defer server.Close()
	route := contract.RouteProjectOperations.Path
	if a := sendWithClient(t.Context(), outboxClient, server.URL, "invented-token", route, route, M{}); a.kind != answerOK {
		t.Fatalf("project operation: %+v", a)
	}
	if len(spans) != 1 || spans[0].Name != "POST "+route || spans[0].Outcome != obs.OK ||
		spans[0].Attrs["http.route"] != route || time.Duration(spans[0].DurationNs) < delay {
		t.Fatalf("latency spans: %+v", spans)
	}
	t.Logf("%s successful fixture delivery %s", route, time.Duration(spans[0].DurationNs).Round(time.Millisecond))
}
