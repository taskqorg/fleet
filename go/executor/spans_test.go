package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"fleet/contract"

	"fleet/obs"
)

func TestPsTime(t *testing.T) {
	for in, want := range map[string]float64{"0:01.50": 1.5, "12:03.00": 723, "01:02:03": 3723, "2-00:00:01": 172801} {
		if got := psTime(in); got != want {
			t.Fatal(in, got)
		}
	}
}

// The terminal execution span must be joinable to the start receipt and must
// emit only the fixed first cause carried by the worker's private exit record.
func TestWorkerCleanupSpan(t *testing.T) {
	const execution, cid = "fixture-execution", "fixture-start"
	command := commandOf(enc(M{"id": cid, "executionId": execution, "kind": "start", "payload": M{"harness": "codex"}}))
	var ended *obs.Span
	obs.SetSink(func(s *obs.Span) { ended = s })
	t.Cleanup(func() { obs.SetSink(nil) })
	for _, tc := range []struct {
		cause           workerCleanupCause
		closed, unknown bool
		stage           string
	}{
		{cleanupScanFailed, true, true, "observe_owned"},
		{cleanupSettlementScan, true, true, "settle_owned"},
		{cleanupIdentityUnreadable, true, true, "settle_owned"},
		{cleanupProcessesRemaining, true, true, "settle_owned"},
		{cleanupHarnessExit, true, true, "shutdown_grace"},
		{cleanupMCPOwnerClose, true, true, "mcp_owner"},
		{cleanupGroupUnconfirmed, true, true, "mcp_groups"},
		{cleanupOwnedFailed, true, true, "cleanup_owned"},
		{cleanupProtocolFailed, true, true, "protocol"},
		{cleanupStdoutUnconfirmed, false, true, "drain_stdout"},
		{cleanupRunScanFailed, false, true, "cleanup_owned"},
		{cleanupScanFailed, true, false, ""},
		{"", true, true, ""},
		{"invented raw error", true, true, ""},
	} {
		cause := tc.cause
		if tc.stage != "" {
			cause = ""
			cause.remember(tc.cause)
			cause.remember(cleanupOwnedFailed)
		}
		ex := workerExit{StdoutClosed: tc.closed, CleanupUnknown: tc.unknown, CleanupCause: cause}
		var retained workerExit
		if err := json.Unmarshal([]byte(enc(ex)), &retained); err != nil {
			t.Fatal(err)
		}
		ended = nil
		executionSpan(execution, &live{command: command, workerExit: &retained})
		if ended == nil || ended.ExecutionID == nil || *ended.ExecutionID != execution {
			t.Fatal("attributed execution span missing")
		}
		var reason, commandID string
		if tc.stage != "" {
			reason, commandID = string(tc.cause), cid
		}
		if ended.Attrs["fleet.worker.cleanup.stage"] != tc.stage ||
			ended.Attrs["fleet.worker.cleanup.reason"] != reason || ended.Attrs["fleet.command_id"] != commandID {
			t.Errorf("unexpected cleanup attributes for %+v: %v", tc, ended.Attrs)
		}
	}
}

// A heartbeat writes host readings; they leave through the outbox as one batch, and the file is removed once queued.
func TestHeartbeatShips(t *testing.T) {
	root := t.TempDir()
	spanDir = filepath.Join(root, "spans")
	os.MkdirAll(spanDir, 0o700)
	obs.SetSink(appendSpan)
	defer obs.SetSink(nil)
	prev := map[int]float64{}
	var memoryActivity hostMemoryActivity
	heartbeat(root, prev, &memoryActivity, &hostMemoryOnset{}, &hostCPUSampler{})
	b, _ := os.ReadFile(filepath.Join(spanDir, "current.jsonl"))
	var hb obs.Span
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var s obs.Span
		json.Unmarshal([]byte(l), &s)
		if s.Name == "host.heartbeat" {
			hb = s
		}
	}
	if hb.MemFree == nil || hb.DiskFree == nil || hb.Load1 == nil || hb.Attrs["fleet.cpus"] == "" || hb.Kind != "check" {
		t.Fatalf("heartbeat %s", b)
	}
	got := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			BatchId string
			Spans   []json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&req)
		got += len(req.Spans)
		w.Write([]byte(`{"accepted":1,"skipped":0}`))
	}))
	defer srv.Close()
	db := journal(t)
	queueSpans(db, defaultSpanOutboxMaxBatches)
	if left, _ := filepath.Glob(filepath.Join(spanDir, "*.jsonl")); len(left) != 0 || count(db, "outbox") != 1 {
		t.Fatal("the batch is queued and its file removed", left)
	}
	if err := flush(db, srv.URL, "t", "host"); err != nil || got == 0 || count(db, "outbox") != 0 {
		t.Fatal(err, got)
	}
}

// An onset capture can make the normal span batch exceed the host request limit.
// Split it without changing IDs for the other original count-based batches.
func TestSpanBatchesRequestSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-fixture.jsonl")
	line := `{"attrs":{"fleet.fixture":"` + strings.Repeat("a", maxRequestBytes/2) + `"}}` + "\n"
	data := strings.Repeat(line, 2) + strings.Repeat("{}\n", 999)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	batches, err := spanBatches(path)
	if err != nil || len(batches) != 3 {
		t.Fatalf("got %d batches, %v", len(batches), err)
	}
	want := []string{"pending-fixture-0-0", "pending-fixture-0-1", "pending-fixture-1"}
	total := 0
	for i, batch := range batches {
		if batch.BatchId != want[i] || len(enc(batch)) > maxRequestBytes {
			t.Fatalf("batch %s exceeds size or changed identity", batch.BatchId)
		}
		total += len(batch.Spans)
	}
	if total != 1001 {
		t.Fatalf("batched %d spans, want 1001", total)
	}
}

// Requirement: a heartbeat reports up to five consumers by interval CPU, with complete names and metadata.
// Risk: lifetime CPU time, a reused PID, or the attribute size boundary corrupts the ranking in history.
func TestHostCPUTelemetry(t *testing.T) {
	start := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	var sampler hostCPUSampler
	var before, after []hostProcessSample
	for i := 1; i <= 7; i++ {
		p := hostProcessSample{HostCPUConsumer: contract.HostCPUConsumer{Pid: int64(i), User: "worker", Command: "compiler",
			MemBytes: float64(i * 1000), AgeSeconds: 600}, cpuSeconds: 500}
		before = append(before, p)
		p.AgeSeconds += 60
		p.cpuSeconds += float64(i * 12)
		if i == 7 {
			p.AgeSeconds = 12
		}
		if i == 6 {
			p.Command = strings.Repeat("界", 100)
			before[i-1].Command = p.Command
		}
		after = append(after, p)
	}
	var initial, latest contract.HostLoad
	sampler.rank(&initial, before, start)
	sampler.rank(&latest, after, start.Add(time.Minute))
	if len(initial.TopCpu) != 0 || len(latest.TopCpu) != 5 || latest.TopCpu[0].Pid != 6 ||
		latest.TopCpu[0].CpuPct != 120 || latest.TopCpu[4].Pid != 2 || latest.Top[0].Pid != 7 {
		t.Fatalf("initial CPU=%+v, latest CPU=%+v RAM=%+v", initial.TopCpu, latest.TopCpu, latest.Top)
	}
	var hb obs.Span
	recordHostCPU(&hb, latest.TopCpu, []int64{6})
	var data strings.Builder
	for i := 0; ; i++ {
		part, ok := hb.Attrs["fleet.top_cpu."+strconv.Itoa(i)]
		if !ok {
			break
		}
		if !utf8.ValidString(part) || len(part) > obs.AttrMaxBytes {
			t.Fatalf("invalid span attribute %d", i)
		}
		data.WriteString(part)
	}
	var top []contract.HostCPUConsumer
	if err := json.Unmarshal([]byte(data.String()), &top); err != nil || !slices.Equal(top, latest.TopCpu) ||
		hb.Attrs["fleet.top_cpu_workers"] != "[6]" {
		t.Fatalf("heartbeat CPU=%+v workers=%q err=%v", top, hb.Attrs["fleet.top_cpu_workers"], err)
	}
}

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

func TestSpanStagingBound(t *testing.T) {
	dir := t.TempDir()
	appendSpanLine(dir, []byte(`{}`), 3)
	appendSpanLine(dir, []byte(`{}`), 3)
	got, err := os.ReadFile(filepath.Join(dir, "current.jsonl"))
	lock := lockSpanSpool(dir)
	if lock == nil {
		t.Fatal("staging lock unavailable")
	}
	defer lock.Close()
	dropped, known := stageCapDrops(lock)
	if err != nil || string(got) != "{}\n" || !known || dropped != 1 {
		t.Fatalf("staged %q, dropped %d (known %v), err %v", got, dropped, known, err)
	}
}

func TestSpanRotationDoesNotReplayAfterJournalFailure(t *testing.T) {
	originalDir := spanDir
	t.Cleanup(func() { spanDir = originalDir })
	spanDir = t.TempDir()
	appendSpanLine(spanDir, []byte(`{}`), spanStagingBytes)
	db := journal(t)
	db.Close()
	before := spanOutboxDropped.Load()
	queueSpans(db, 1)
	files, err := filepath.Glob(filepath.Join(spanDir, "*.jsonl"))
	if err != nil || len(files) != 0 || spanOutboxDropped.Load()-before != 1 {
		t.Fatalf("staged files %v, dropped %d, err %v", files, spanOutboxDropped.Load()-before, err)
	}
}

func TestStuckSpanRotationStillTrimsJournal(t *testing.T) {
	originalDir := spanDir
	t.Cleanup(func() { spanDir = originalDir })
	spanDir = t.TempDir()
	stuck := filepath.Join(spanDir, "pending-stuck.jsonl")
	if err := os.MkdirAll(filepath.Join(stuck, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	db := journal(t)
	defer db.Close()
	for _, id := range []string{"old", "new"} {
		if err := queue(db, spansRoute, M{"batchId": id, "spans": []M{{}}}); err != nil {
			t.Fatal(err)
		}
	}
	before := spanOutboxDropped.Load()
	queueSpans(db, 1)
	var id string
	err := db.QueryRow("SELECT json_extract(body,'$.batchId') FROM outbox").Scan(&id)
	if err != nil || id != "new" || count(db, "outbox") != 1 || spanOutboxDropped.Load()-before != 1 {
		t.Fatalf("retained %q, dropped %d, err %v", id, spanOutboxDropped.Load()-before, err)
	}
}

func TestSpanEvictionProtectsInFlightBatch(t *testing.T) {
	resetRetryRows(t)
	db := journal(t)
	defer db.Close()
	batch := func(id string) contract.SpanBatchRequest {
		return contract.SpanBatchRequest{BatchId: id, Spans: []json.RawMessage{json.RawMessage(`{}`)}}
	}
	if err := queueSpanBatches(db, []contract.SpanBatchRequest{batch("sending"), batch("waiting")}, 2); err != nil {
		t.Fatal(err)
	}
	before := spanOutboxDropped.Load()
	entered, release := make(chan string, 2), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body contract.SpanBatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		entered <- body.BatchId
		<-release
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	defer unblock()
	wait, err := startFlush(db, srv.URL, "invented-token", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-entered:
		if id != "sending" {
			t.Fatalf("first batch = %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("first batch did not reach the fixture")
	}
	if err := queueSpanBatches(db, []contract.SpanBatchRequest{batch("replacement")}, 2); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	if err := flush(db, srv.URL, "invented-token", "fixture"); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-entered:
		if id != "replacement" {
			t.Fatalf("second batch = %q", id)
		}
	default:
		t.Fatal("replacement batch did not reach the fixture")
	}
	if spanOutboxDropped.Load()-before != 1 || count(db, "outbox") != 0 {
		t.Fatalf("dropped %d, pending %d", spanOutboxDropped.Load()-before, count(db, "outbox"))
	}
}
