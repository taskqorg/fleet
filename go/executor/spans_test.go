package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// The cap keeps the newest telemetry while preserving unrelated rows and their delivery identity.
func TestSpanOutboxEvictsOldest(t *testing.T) {
	db := journal(t)
	defer db.Close()
	batch := func(id string, spans int) contract.SpanBatchRequest {
		return contract.SpanBatchRequest{BatchId: id, Spans: slices.Repeat([]json.RawMessage{json.RawMessage(`{}`)}, spans)}
	}
	before := spanOutboxDropped.Load()
	if err := queue(db, contract.RouteEvents.Path, M{"executionId": "test-work"}); err != nil {
		t.Fatal(err)
	}
	if err := queueSpanBatches(db, []contract.SpanBatchRequest{batch("in-flight", 2)}, 1); err != nil {
		t.Fatal(err)
	}
	var inFlight int64
	if err := db.QueryRow("SELECT rowid FROM outbox WHERE route=?", spansRoute).Scan(&inFlight); err != nil {
		t.Fatal(err)
	}
	if err := queueSpanBatches(db, []contract.SpanBatchRequest{batch("older", 3), batch("newest", 4)}, 1); err != nil {
		t.Fatal(err)
	}
	var id string
	var rowID int64
	err := db.QueryRow("SELECT rowid,json_extract(body,'$.batchId') FROM outbox WHERE route=?", spansRoute).Scan(&rowID, &id)
	if err != nil || id != "newest" || rowID <= inFlight || count(db, "outbox") != 2 || spanOutboxDropped.Load()-before != 5 {
		t.Fatalf("retained %q at row %d (previous %d), outbox size %d, dropped %d, err %v",
			id, rowID, inFlight, count(db, "outbox"), spanOutboxDropped.Load()-before, err)
	}
	if err := queue(db, spansRoute, M{"batchId": "legacy", "spans": []M{{"oversized": strings.Repeat("x", maxRequestBytes)}}}); err != nil {
		t.Fatal(err)
	}
	if err := queueSpanBatches(db, nil, 2); err != nil {
		t.Fatal(err)
	}
	if count(db, "outbox") != 2 || spanOutboxDropped.Load()-before != 6 {
		t.Fatal("legacy oversized batch must be dropped even with a free slot")
	}
}
