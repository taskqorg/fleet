// Executor telemetry (docs/designs/fleet-telemetry.md): spans go to <data>/spans/current.jsonl and leave through the
// outbox to POST /api/hosts/spans; one host.heartbeat check span per minute with host readings, and one process.reading per Fleet
// process under it; one execution span per finished run with the CPU and peak memory of its process tree.
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
	"fleet/projectpublisher"

	"golang.org/x/sys/unix"
)

// fleetProcesses: process name (fleet.process) to the ps command names that count as it (setting telemetry.processUnits).
var fleetProcesses = map[string][]string{
	"coordinator": {"fleet-coordinator"}, "gateway": {"fleet-gateway"}, "executor": {"fleet-executor"}, "fleet-update": {"fleet-update"},
	"postgres": {"postgres"}, "clickhouse": {"clickhouse-server", "clickhouse"}, "garage": {"garage"}, "cloudflared": {"cloudflared"},
}

const spanHostFile = "host-id"

var (
	spanDir            string
	spanOutboxDropped  atomic.Uint64
	spanProcessStarted = strconv.FormatInt(time.Now().UnixMilli(), 10)
)

const (
	// spanOutboxBytes: the span batches a host keeps while the coordinator does not take them. owner-mac wrote 62 KB a
	// minute, 90 MB a day (measured 2026-12-23); this is a day at twice that rate.
	spanOutboxBytes  = 200_000_000
	spanStagingBytes = 32 * maxRequestBytes // the file of one minute, shared with the sidecars
)

func startTelemetry(root string, db *sql.DB, host string) bool {
	obs.Service, obs.HostID, obs.Version = "executor", host, version
	// Unexpected errors and panics go to Bugsink (docs/designs/fleet-error-tracking.md): FLEET_BUGSINK_DSN, else the
	// release default; none, no events.
	if err := errtrack.Start(errtrack.DSN(), "executor", host, version); err != nil {
		log.Printf("error tracking off: %v", err)
	}
	spanDir = filepath.Join(root, "spans")
	if os.MkdirAll(spanDir, 0o700) != nil {
		return false
	}
	// The count of lost lines is this process's, as fleet.process_started says.
	_ = os.Remove(filepath.Join(spanDir, obs.SpoolLostFile))
	obs.SetSink(appendSpan)
	// The executor's child programs stamp their spans with this host.
	if err := os.WriteFile(filepath.Join(spanDir, spanHostFile), []byte(host), 0o600); err != nil {
		log.Printf("telemetry: host id for child programs: %v", err)
	}
	var memoryOnset hostMemoryOnset
	memoryOnset.start(root, db)
	errtrack.Go("telemetry.minute", func() {
		prev := map[int]float64{}
		var memoryActivity hostMemoryActivity
		var cpu hostCPUSampler
		for t := time.Now(); ; t = time.Now() {
			heartbeat(root, prev, &memoryActivity, &memoryOnset, &cpu)
			drainPublisherSpans(context.Background(), host)
			queueSpans(db, spanOutboxBytes)
			time.Sleep(time.Until(t.Add(time.Minute)))
		}
	})
	return true
}

// appendSpan: the sink. One line per span; a failed write loses the span (help, never block).
func appendSpan(s *obs.Span) {
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	obs.SpoolLine(spanDir, b, spanStagingBytes)
}

// drainPublisherSpans moves the publisher's spans into this host's staged file: the publisher runs as its own service
// user with no folder the executor can read, so it keeps them in memory until asked. Only PDS18 has its socket.
func drainPublisherSpans(ctx context.Context, host string) {
	if _, err := os.Stat(projectpublisher.Socket); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lines, err := projectpublisher.DrainSpans(ctx)
	if err != nil {
		return // an older or stopped publisher keeps what it has
	}
	for _, line := range lines {
		var s obs.Span
		if json.Unmarshal(line, &s) == nil {
			s.HostID = host
			appendSpan(&s)
		}
	}
}

// queueSpans rotates the shared spool and any browser file left by an older executor.
func queueSpans(db *sql.DB, maxBytes int64) {
	files, _ := filepath.Glob(filepath.Join(spanDir, "pending-*.jsonl"))
	if len(files) == 0 {
		if lock := obs.LockSpool(spanDir); lock != nil {
			current := filepath.Join(spanDir, "current.jsonl")
			if st, err := os.Stat(current); err == nil && st.Size() > 0 {
				os.Rename(current, filepath.Join(spanDir, fmt.Sprintf("pending-%d.jsonl", time.Now().UnixNano())))
			}
			lock.Close()
		}
		if _, err := os.Stat(filepath.Join(spanDir, "browser-current.jsonl")); err == nil {
			// Browser sidecars and the poller use the same file lock for append and rotation.
			withBrowserSpanFile(spanDir, func(current string) {
				os.Rename(current, filepath.Join(spanDir, fmt.Sprintf("pending-browser-%d.jsonl", time.Now().UnixNano())))
			})
		}
		files, _ = filepath.Glob(filepath.Join(spanDir, "pending-*.jsonl"))
	}
	sort.Strings(files)
	trimmed := false
	for _, f := range files {
		batches, err := spanBatches(f)
		// Telemetry is best effort. Unlink before enqueue so a restart cannot replay a committed rotation.
		if removeErr := os.Remove(f); removeErr != nil {
			if !os.IsNotExist(removeErr) {
				log.Printf("telemetry: remove staged host spans: %v", removeErr)
			}
			continue
		}
		if err != nil {
			log.Printf("telemetry: dropping unreadable host span file, span count unknown: %v", err)
		} else if err := queueSpanBatches(db, batches, maxBytes); err != nil {
			// A failing journal must not turn staging files into another retry queue.
			var dropped uint64
			for _, batch := range batches {
				dropped += uint64(len(batch.Spans))
			}
			log.Printf("telemetry: queue host spans: %v", err)
			countSpanOutboxDrop(dropped, "journal write failed")
		} else {
			trimmed = true
		}
	}
	if !trimmed {
		if err := queueSpanBatches(db, nil, maxBytes); err != nil {
			log.Printf("telemetry: trim span outbox: %v", err)
		}
	}
}

// queueSpanBatches adds the batches and keeps the newest maxBytes: the oldest batches go, except the one being sent. What
// went becomes one telemetry.gap span in the same transaction, so the coordinator learns of it whenever it answers again.
func queueSpanBatches(db *sql.DB, batches []contract.SpanBatchRequest, maxBytes int64) error {
	spanFlight.Lock()
	defer spanFlight.Unlock()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	add := func(b contract.SpanBatchRequest) error {
		_, err := tx.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", spansRoute, enc(b))
		return err
	}
	for _, b := range batches {
		if err := add(b); err != nil {
			return err
		}
	}
	// octet_length reads no body. A batch over the request limit can never be sent.
	rows, err := tx.Query(`DELETE FROM outbox WHERE route=? AND rowid<>? AND (octet_length(body)>? OR rowid IN (
			SELECT id FROM (SELECT rowid AS id, sum(octet_length(body)) OVER (ORDER BY rowid DESC) AS total FROM outbox WHERE route=?)
			WHERE total>?))
		RETURNING rowid, enqueued_at, coalesce(json_array_length(body,'$.spans'),0),
			CASE WHEN json_extract(body,'$.spans[0].name')=? THEN json_extract(body,'$.spans[0]') ELSE '' END`,
		spansRoute, spanFlight.rows[db], maxRequestBytes, spansRoute, maxBytes, spanGap)
	if err != nil {
		return err
	}
	defer rows.Close()
	var dropped uint64
	var gone []int64
	gaps := map[string]*obs.Span{} // by reason; a gap that goes leaves its loss, already counted, to the next one
	for rows.Next() {
		var id, at, n int64
		var raw string
		if err := rows.Scan(&id, &at, &n, &raw); err != nil {
			return err
		}
		gone = append(gone, id)
		var old obs.Span
		if json.Unmarshal([]byte(raw), &old) == nil && old.Items != nil {
			addSpanGap(gaps, &old)
		} else {
			dropped += uint64(n)
			addSpanGap(gaps, newSpanGap("bound", at, uint64(n)))
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, gap := range gaps {
		if err := add(spanGapBatch(gap)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, id := range gone {
		clearRetry(spanBatchKey(id))
	}
	countSpanOutboxDrop(dropped, "outbox bound or oversized batch")
	return nil
}

// spanGap: the span that tells the coordinator of lost spans, with their number, interval and fleet.drop_reason: bound
// (the outbox was full) or refused (the coordinator refused the batch).
const spanGap = "telemetry.gap"

const spanDropReason = "fleet.drop_reason"

func newSpanGap(reason string, at int64, items uint64) *obs.Span {
	return spanGapFrom(reason, time.UnixMilli(at).UTC().Format(obs.TimeFormat), 0, items)
}

func spanGapFrom(reason, start string, duration, items uint64) *obs.Span {
	_, gap := obs.Start(context.Background(), spanGap, obs.KindCheck)
	gap.Start, gap.DurationNs, gap.Items = start, duration, &items
	gap.Set(spanDropReason, reason)
	return gap
}

func addSpanGap(gaps map[string]*obs.Span, loss *obs.Span) {
	reason := loss.Attrs[spanDropReason]
	into := gaps[reason]
	if into == nil {
		// A new id: the coordinator may already have taken the evicted gap and would drop a larger one as its repeat.
		gaps[reason] = spanGapFrom(reason, loss.Start, loss.DurationNs, *loss.Items)
		return
	}
	since, _ := time.Parse(obs.TimeFormat, into.Start)
	start, _ := time.Parse(obs.TimeFormat, loss.Start)
	until := since.Add(time.Duration(into.DurationNs))
	if end := start.Add(time.Duration(loss.DurationNs)); end.After(until) {
		until = end
	}
	if start.Before(since) {
		since, into.Start = start, loss.Start
	}
	*into.Items += *loss.Items
	into.DurationNs = uint64(until.Sub(since))
}

func spanGapBatch(gap *obs.Span) contract.SpanBatchRequest {
	return contract.SpanBatchRequest{BatchId: "gap-" + gap.SpanID, Spans: []json.RawMessage{json.RawMessage(enc(gap))}}
}

func countSpanOutboxDrop(n uint64, reason string) {
	if n > 0 {
		spanOutboxDropped.Add(n)
		log.Printf("telemetry: dropped %d host spans (%s)", n, reason)
	}
}

var spansRoute = contract.RouteSpans.Path

// The span lane claims one row before reading its body. Eviction protects only that row.
// heads: the oldest batch when a later one was taken before it.
var spanFlight = struct {
	sync.Mutex
	rows  map[*sql.DB]int64
	heads map[*sql.DB]spanHead
}{rows: make(map[*sql.DB]int64), heads: make(map[*sql.DB]spanHead)}

type spanHead struct{ id, attempts int64 }

const spanRetryKey = "row spans"

// spanBatchKey: the pause of one batch that fails while others are taken (passStuckSpans). The key names no journal handle:
// the lane writes with one, the poll reads with another.
func spanBatchKey(id int64) string { return spanRetryKey + " " + strconv.FormatInt(id, 10) }

// stuckSpans: the batches with a pause of their own that is so, oldest first.
func stuckSpans(is func(*hold) bool) []int64 {
	holdMu.Lock()
	defer holdMu.Unlock()
	out := []int64{}
	for key, h := range holds {
		if raw, ok := strings.CutPrefix(key, spanRetryKey+" "); ok && is(h) {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out
}

func anyHold(*hold) bool { return true }

// spanBatchRefused: the coordinator's own JSON error refuses this batch: it says batchId, or that the body it read is too
// large. Any other answer may come from the way there (a proxy page, "Invalid JSON body" after a stalled upload).
func spanBatchRefused(a answer) bool {
	var e struct {
		StatusCode int    `json:"statusCode"`
		Message    string `json:"message"`
	}
	return a.kind == answerReject && json.Unmarshal([]byte(a.text), &e) == nil && e.StatusCode == a.status &&
		(a.status == http.StatusRequestEntityTooLarge && e.Message == "Body over 1 MiB" ||
			(a.status == http.StatusBadRequest || a.status == http.StatusUnprocessableEntity) && strings.Contains(e.Message, "batchId"))
}

// spansPlain: the next span batch goes uncompressed. A coordinator from before gzip answers 400 to a compressed one, so
// after a rollback each batch fails once and then goes through.
var spansPlain atomic.Bool

// postSpans sends a span batch gzip-compressed: the wait for the body was most of a far host's upload.
func postSpans(ctx context.Context, c *http.Client, url, token string, v any) answer {
	if spansPlain.Swap(false) {
		return postHost(ctx, c, url, token, v)
	}
	var body bytes.Buffer
	w := gzip.NewWriter(&body)
	_, _ = io.WriteString(w, enc(v)) // into memory: neither call fails
	_ = w.Close()
	r, err := postBody(ctx, c, url, token, "gzip", &body)
	a := hostAnswer(ctx, r, err)
	spansPlain.Store(a.kind == answerReject && a.status == http.StatusBadRequest && !spanBatchRefused(a))
	return a
}

// nextSpanBatch: the oldest batch, except that one of the last minute goes before a backlog on its first try. So a host
// that comes back shows its present state at once. Every query reads the columns after the body in one row only. The caller
// holds spanFlight.
func nextSpanBatch(db *sql.DB) (id int64, body string, err error) {
	err = db.QueryRow(`SELECT rowid,body FROM outbox WHERE rowid=(SELECT rowid FROM outbox WHERE route=? ORDER BY rowid DESC LIMIT 1)
		AND attempts=0 AND enqueued_at>?`, spansRoute, nowMs()-time.Minute.Milliseconds()).Scan(&id, &body)
	if errors.Is(err, sql.ErrNoRows) {
		err = db.QueryRow("SELECT rowid,body FROM outbox WHERE route=? AND rowid NOT IN (SELECT value FROM json_each(?)) ORDER BY rowid LIMIT 1",
			spansRoute, enc(stuckSpans(func(h *hold) bool { return nowMs() < h.nextAt }))).Scan(&id, &body)
	}
	return id, body, err
}

// spanLane sends one batch per scan, so a long backlog leaves at most ten times a second and never two at once. A batch
// stays, under its id, until the coordinator takes it or refuses its content.
func (p *outboxPass) spanLane() error {
	if p.stopped() || retryWaiting(spanRetryKey) {
		return nil
	}
	db := p.db
	spanFlight.Lock()
	rowID, body, err := nextSpanBatch(db)
	if err == nil {
		spanFlight.rows[db] = rowID
	}
	spanFlight.Unlock()
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		spanFlight.Lock()
		delete(spanFlight.rows, db)
		spanFlight.Unlock()
	}()

	value := decM(body)
	a, refused := answer{kind: answerReject, status: http.StatusRequestEntityTooLarge}, true
	if len(body) <= maxRequestBytes {
		a = hostDelivery(context.Background(), deliveryClient, p.url, p.token, spansRoute, value)
		refused = spanBatchRefused(a)
	}
	own := spanBatchKey(rowID)
	if a.kind != answerOK && !refused {
		// No timeout streak: a span batch is never set aside for timeouts, also not by an older executor after a rollback.
		if _, err := db.Exec("UPDATE outbox SET attempts=attempts+1,last_error=? WHERE rowid=?", outboxFailure(a), rowID); err != nil {
			return err
		}
		if slices.Contains(stuckSpans(anyHold), rowID) {
			markRetry(own) // the others go on
		} else {
			markRetry(spanRetryKey)
		}
		p.mu.Lock()
		if p.retryErr == nil {
			p.retryErr = fmt.Errorf("%s: %s", spansRoute, outboxFailure(a))
		}
		p.mu.Unlock()
		return nil
	}
	batch := typed[contract.SpanBatchRequest](value)
	if err := settleSpanBatch(db, rowID, batch, refused); err != nil {
		return err
	}
	clearRetry(own)
	clearRetry(spanRetryKey)
	if err := passStuckSpans(db, rowID); err != nil {
		return err
	}
	if refused {
		countSpanOutboxDrop(uint64(len(batch.Spans)), fmt.Sprintf("batch %s refused, HTTP %d", batch.BatchId, a.status))
		return nil
	}
	p.mu.Lock()
	p.sent = true
	p.mu.Unlock()
	lastSent.Store(nowMs())
	return nil
}

// settleSpanBatch removes an answered batch. A refused one leaves its gap in the same transaction; a refused gap leaves
// none, or a coordinator that refuses gaps would get one after another.
func settleSpanBatch(db *sql.DB, rowID int64, batch contract.SpanBatchRequest, refused bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var at int64
	if err := tx.QueryRow("DELETE FROM outbox WHERE rowid=? RETURNING enqueued_at", rowID).Scan(&at); err != nil {
		return err
	}
	if refused && !strings.HasPrefix(batch.BatchId, "gap-") {
		if _, err := tx.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", spansRoute,
			enc(spanGapBatch(newSpanGap("refused", at, uint64(len(batch.Spans)))))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// passStuckSpans: the coordinator took a later batch, then the oldest one failed, then it took another later batch. The
// oldest gets a pause of its own (backoff, up to 5 minutes) and the lane goes on with the others. It keeps its place, so
// the bound still removes it first; after a day the outbox report names it.
func passStuckSpans(db *sql.DB, done int64) error {
	spanFlight.Lock()
	defer spanFlight.Unlock()
	var head spanHead
	err := db.QueryRow(`SELECT rowid,attempts FROM outbox WHERE rowid=(SELECT rowid FROM outbox WHERE route=? AND rowid NOT IN
		(SELECT value FROM json_each(?)) ORDER BY rowid LIMIT 1)`, spansRoute, enc(stuckSpans(anyHold))).Scan(&head.id, &head.attempts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	last := spanFlight.heads[db]
	delete(spanFlight.heads, db)
	if err != nil || head.id > done {
		return nil
	}
	if last.id == head.id && head.attempts > last.attempts {
		markRetry(spanBatchKey(head.id))
	} else if last.id == head.id {
		spanFlight.heads[db] = last
	} else {
		spanFlight.heads[db] = head
	}
	return nil
}

func durationMs(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

func toolSpanContext(db *sql.DB, command, execution string) context.Context {
	if command == "" || execution == "" {
		return nil
	}
	var bound, tp string
	if db.QueryRow(`SELECT json_extract(body,'$.executionId'), json_extract(body,'$.traceparent')
		FROM commands WHERE id=?`, command).Scan(&bound, &tp) != nil || bound != execution {
		return nil
	}
	if _, _, ok := obs.ParseTraceparent(tp); !ok {
		return nil
	}
	return obs.WithRun(obs.WithRemote(context.Background(), tp), obs.Run{ExecutionID: execution})
}

func setToolAttrs(s *obs.Span, route, operation, key string) {
	s.Set("http.route", route)
	if _, known := contract.Operations[operation]; known {
		s.Set("fleet.operation", operation)
	}
	// Project requests can use a caller-supplied id. Correlate without sending that value to telemetry.
	s.Set("fleet.request", wakeName(key))
}

func toolDeliverySpan(db *sql.DB, r outboxRow, body M) (context.Context, *obs.Span) {
	if r.route != contract.RouteAgentTools.Path && r.route != contract.RouteProjectOperations.Path {
		return context.Background(), nil
	}
	command, operation, key := toolDeliveryIdentity(r.route, body)
	if parent := toolSpanContext(db, command, r.execution); parent != nil {
		ctx, s := obs.Start(parent, "fleet.tool.delivery", obs.KindClient)
		setToolAttrs(s, r.route, operation, key)
		if age := nowMs() - r.queuedAt.Int64; r.queuedAt.Valid && age >= 0 {
			s.Set("fleet.queue_ms", strconv.FormatInt(age, 10))
		} else {
			s.Set("missing.queue_ms", "enqueue time unavailable")
		}
		if r.queuedBehind.Valid {
			s.Set("fleet.queued_behind_execution_row", strconv.FormatBool(r.queuedBehind.Bool))
		}
		return ctx, s
	}
	return context.Background(), nil
}

func toolDeliveryIdentity(route string, body M) (command, operation, key string) {
	b := typed[struct {
		CommandId string `json:"commandId"`
		AgentKey  string `json:"agentToolKey"`
		Request   struct {
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		} `json:"request"`
		Delegation struct {
			Operation string `json:"operation"`
			RequestId string `json:"requestId"`
		} `json:"delegation"`
	}](body)
	switch route {
	case contract.RouteAgentTools.Path:
		operation, key = b.Request.Params.Name, b.AgentKey
	case contract.RouteProjectOperations.Path:
		operation, key = b.Delegation.Operation, b.CommandId+":"+b.Delegation.RequestId
	}
	return b.CommandId, operation, key
}

func eventDeliverySpan(db *sql.DB, tool outboxRow, started time.Time) (context.Context, *obs.Span) {
	command, _, key := toolDeliveryIdentity(tool.route, decM(tool.body))
	if parent := toolSpanContext(db, command, tool.execution); key != "" && parent != nil {
		ctx, s := obs.StartAt(parent, "fleet.event.delivery", obs.KindClient, started)
		s.Set("fleet.request", wakeName(key))
		return ctx, s
	}
	return context.Background(), nil
}

// A tool may have entered this lane while its event request was on the wire.
func lateEventDeliverySpan(db *sql.DB, event outboxRow, after int64, started time.Time) *obs.Span {
	tool := outboxRow{execution: event.execution}
	err := db.QueryRow(`SELECT route,body FROM outbox WHERE rowid>? AND route IN (?,?)
		AND tool_queued_at IS NOT NULL AND CASE WHEN json_valid(body) THEN json_extract(body,'$.executionId')=? ELSE 0 END
		AND (`+outboxBoardWaitSQL+`)=0 ORDER BY rowid LIMIT 1`, after,
		contract.RouteAgentTools.Path, contract.RouteProjectOperations.Path, event.execution,
		contract.RouteAgentTools.Path, contract.BoardReadMaxWaitSeconds).Scan(&tool.route, &tool.body)
	if err != nil {
		return nil
	}
	_, span := eventDeliverySpan(db, tool, started)
	return span
}

func observeToolAnswer(s *obs.Span, a answer, route string, elapsed time.Duration) {
	observeDeliveryAnswer(s, a, elapsed)
	if a.kind != answerOK {
		return
	}
	reply := typedRaw[struct {
		Error  jsonValue `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}](a.value)
	if (reply.Error.Set && reply.Error.V != nil) || route == contract.RouteAgentTools.Path && reply.Result.IsError {
		s.Set("fleet.tool_outcome", "error")
	} else {
		s.Set("fleet.tool_outcome", "result")
	}
}

func observeDeliveryAnswer(s *obs.Span, a answer, elapsed time.Duration) {
	s.Set("fleet.http_ms", durationMs(elapsed))
	if a.status != 0 {
		s.Set("http.response.status_code", strconv.Itoa(a.status))
	}
	switch a.kind {
	case answerOK:
		s.Set("fleet.transport", "answered")
	case answerReject:
		s.Set("fleet.transport", "rejected")
		s.Outcome, s.ErrorClass = obs.HTTPOutcome(a.status, a.status == 403 || a.status == 409)
	case answerEdge:
		s.Set("fleet.transport", "edge")
		s.Fail("network")
	case answerRetry:
		s.Set("fleet.transport", "retry")
		switch {
		case a.cancelled:
			s.Outcome = obs.Cancelled
		case a.timeout:
			s.Fail("timeout")
		case a.status == 0:
			s.Fail("network")
		default:
			s.Outcome, s.ErrorClass = obs.HTTPOutcome(a.status, false)
		}
	}
}

// An MCP process records a deadline independently of the delivery lane, including when the row has yet to send.
// Append to the host's bounded spool. A telemetry failure cannot change the reply.
func recordToolPending(db *sql.DB, host, command, execution, route, operation, key string, started time.Time) {
	ctx := toolSpanContext(db, command, execution)
	if ctx == nil {
		return
	}
	_, s := obs.StartAt(ctx, "fleet.tool.wait", obs.KindInternal, started)
	s.Service, s.HostID, s.Version = "executor", host, version
	setToolAttrs(s, route, operation, key)
	s.Set("fleet.wait", "pending")
	s.Fail("timeout")
	s.End(nil)
	line, err := json.Marshal(s)
	if err != nil {
		return
	}
	dir := journalDir(db)
	if dir == "" {
		return
	}
	obs.SpoolLine(filepath.Join(dir, "spans"), line, spanStagingBytes)
}

func withBrowserSpanFile(dir string, use func(string)) {
	if dir == "" {
		return
	}
	lock, err := os.OpenFile(filepath.Join(dir, "browser.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
		use(filepath.Join(dir, "browser-current.jsonl"))
	}
}

type browserToolTelemetry struct {
	Root        string               `json:"root"`
	Host        string               `json:"host"`
	Traceparent string               `json:"traceparent"`
	ExecutionID string               `json:"executionId"`
	Run         *contract.CommandRun `json:"run"`
}

// browserRefusal is the adapter's error text for a failed call (project_browser.cjs): its reason code, then whether the
// call was refused before dispatch.
var browserRefusal = regexp.MustCompile(`^Browser operation (?:denied|failed|timed out) \[([a-z-]{1,40})\]\. (Action refused before dispatch\. )?`)

// record writes the span of one tool reply: payload is the reply's JSON-RPC error (failed) or result.
func (b *browserToolTelemetry) record(request mcpRequest, payload json.RawMessage, failed bool, started time.Time) {
	ctx := obs.WithRun(obs.WithRemote(context.Background(), b.Traceparent), commandSpanRun(b.Run, b.ExecutionID))
	_, s := obs.StartAt(ctx, "project-browser.call", obs.KindInternal, started)
	s.Service, s.HostID, s.Version = "executor", b.Host, version
	if _, _, ok := obs.ParseTraceparent(b.Traceparent); !ok {
		s.Set("missing.parent", "command trace context unavailable")
	}
	bytes := uint64(len(payload))
	s.Bytes = &bytes
	s.Set("fleet.reply_bytes", strconv.FormatUint(bytes, 10)) // The trace operation exposes attributes.
	s.Set("fleet.operation", str0(request.Params.Name))
	s.Set("fleet.include_text", strconv.FormatBool(request.Params.Arguments.IncludeText))
	if failed {
		refusal := browserRefusal.FindStringSubmatch(typedRaw[struct {
			Message string `json:"message"`
		}](payload).Message)
		if refusal != nil {
			s.Set("fleet.reason", refusal[1])
		}
		if refusal != nil && refusal[2] != "" {
			s.Outcome = obs.Refused // no action was dispatched: not an error for the error-spike rule
		} else {
			s.Fail("internal")
		}
		if strings.HasSuffix(s.Attrs["fleet.reason"], "-timeout") {
			s.ErrorClass = "timeout"
		}
	}
	s.End(nil)
	if b.Root == "" {
		return
	}
	line, err := json.Marshal(s)
	if err == nil {
		obs.SpoolLine(filepath.Join(b.Root, "spans"), line, spanStagingBytes)
	}
}

func spanBatches(file string) ([]contract.SpanBatchRequest, error) {
	fh, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<16), 1<<22)
	base := strings.TrimSuffix(filepath.Base(file), ".jsonl")
	var out []contract.SpanBatchRequest
	var batch []json.RawMessage
	ordinal := 0
	cut := func() {
		if len(batch) == 0 {
			return
		}
		id := base + "-" + strconv.Itoa(ordinal)
		ordinal++
		const wrapperBytes = 256 // batch id, JSON envelope and host id
		from, part, size := 0, 0, wrapperBytes
		for i, row := range batch {
			if i > from && size+len(row)+1 > maxRequestBytes {
				out = append(out, contract.SpanBatchRequest{BatchId: id + "-" + strconv.Itoa(part), Spans: batch[from:i]})
				from, part, size = i, part+1, wrapperBytes
			}
			size += len(row) + 1
		}
		if part > 0 {
			id += "-" + strconv.Itoa(part)
		}
		out = append(out, contract.SpanBatchRequest{BatchId: id, Spans: batch[from:]})
		batch = nil
	}
	for sc.Scan() {
		if !json.Valid(sc.Bytes()) {
			continue // a torn line: skipped
		}
		batch = append(batch, append(json.RawMessage(nil), sc.Bytes()...))
		if len(batch) == 1000 {
			cut()
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	cut()
	return out, nil
}

// Uploads report a histogram on the next heartbeat. A per-upload span would trigger another upload.
var spanUploads struct {
	sync.Mutex
	counts [2][6]uint64
}

var spanUploadLatency = [...]time.Duration{
	20 * time.Millisecond, 100 * time.Millisecond, time.Second, 5 * time.Second, 30 * time.Second,
}

func recordSpanUpload(elapsed time.Duration, ok bool) {
	bucket := len(spanUploadLatency)
	for i, upper := range spanUploadLatency {
		if elapsed <= upper {
			bucket = i
			break
		}
	}
	result := 0
	if ok {
		result = 1
	}
	spanUploads.Lock()
	spanUploads.counts[result][bucket]++
	spanUploads.Unlock()
}

func spanUploadHistogram(hb *obs.Span) {
	spanUploads.Lock()
	counts := spanUploads.counts
	clear(spanUploads.counts[:])
	spanUploads.Unlock()
	if counts != [2][6]uint64{} {
		hb.Set("fleet.span_upload_ms_buckets", "20,100,1000,5000,30000,overflow")
		hb.Set("fleet.span_upload_failed_counts", enc(counts[0]))
		hb.Set("fleet.span_upload_success_counts", enc(counts[1]))
	}
}

var heartbeatReadingsCall = &boundedCall[heartbeatReadings]{name: "heartbeat-readings"}

type heartbeatReadings struct {
	metrics  obs.Span
	activity hostMemoryActivity
	table    []proc
}

// heartbeat writes host.heartbeat with host readings and, as its children, one process.reading per running Fleet
// process. prev holds each Fleet pid's CPU seconds at the previous beat.
func heartbeat(root string, prev map[int]float64, memoryActivity *hostMemoryActivity, memoryOnset *hostMemoryOnset, cpu *hostCPUSampler) {
	ctx, hb := obs.Start(context.Background(), "host.heartbeat", obs.KindCheck)
	spanUploadHistogram(hb)
	// The next two counts are of this process's time: its start tells them from those of the process before.
	hb.Set("fleet.process_started", spanProcessStarted)
	hb.Set("fleet.span_outbox_dropped", strconv.FormatUint(spanOutboxDropped.Load(), 10))
	hb.Set("fleet.span_staging_dropped", strconv.FormatUint(obs.SpoolLost(spanDir), 10))
	if lock := obs.LockSpool(spanDir); lock != nil {
		if n, ok := obs.SpoolCapDrops(lock); ok {
			hb.Set("fleet.span_staging_cap_dropped", strconv.FormatUint(n, 10))
		}
		lock.Close()
	}
	hb.Set("fleet.cpus", strconv.Itoa(runtime.NumCPU()))
	previousActivity := *memoryActivity
	readings, ok := heartbeatReadingsCall.run(probeSlowAfter, func() heartbeatReadings {
		return readHeartbeat(root, previousActivity, cpu)
	})
	if ok {
		hb.Load1, hb.MemFree, hb.DiskFree = readings.metrics.Load1, readings.metrics.MemFree, readings.metrics.DiskFree
		maps.Copy(hb.Attrs, readings.metrics.Attrs)
		*memoryActivity = readings.activity
		recordProcessReadings(ctx, prev, readings.table)
	} else {
		const reason = "heartbeat readings timed out or still running"
		hb.Set("missing.load1", reason)
		hb.Set("missing.mem_free", reason)
		hb.Set("missing.swap", reason)
		hb.Set("missing.disk_free", reason)
		hb.Set("missing.work_disk_free", reason)
		var unknown hostMemoryActivity
		*memoryActivity = unknown
		clear(prev)
	}
	memoryOnset.record(ctx, hb, time.Now())
	hb.End(nil)
}

// The collector owns its scratch readings and CPU sampler until it exits, even if the heartbeat has moved on.
func readHeartbeat(root string, activity hostMemoryActivity, cpu *hostCPUSampler) heartbeatReadings {
	var readings heartbeatReadings
	hb := &readings.metrics
	if l, ok := load1(); ok {
		hb.Load1 = &l
	} else {
		hb.Set("missing.load1", "unreadable")
	}
	memAt := time.Now().UnixMilli()
	if free, total, ok := memory(); ok {
		hb.MemFree = &free
		hb.Set("fleet.mem_total", strconv.FormatFloat(total, 'f', 0, 64))
		hb.Set("fleet.mem_sample_at", strconv.FormatInt(memAt, 10))
	} else {
		hb.Set("missing.mem_free", "unreadable")
	}
	var pressure contract.HostLoad
	workers := hostPressure(&pressure, cpu)
	hb.Set("fleet.platform", platform())
	hostPressureReadings(hb)
	recordHostRSS(hb, cpu.topRSS)
	for k, v := range map[string]*float64{"fleet.swap_used": pressure.SwapUsed, "fleet.swap_total": pressure.SwapTotal,
		"fleet.mem_compressed": pressure.MemCompressed, "fleet.tmp_used": pressure.TmpUsed, "fleet.tmp_total": pressure.TmpTotal} {
		if v != nil {
			hb.Set(k, strconv.FormatFloat(*v, 'f', 0, 64))
		}
	}
	if len(pressure.Top) > 0 {
		hb.Set("fleet.top", topAttr(pressure.Top))
	}
	recordHostCPU(hb, pressure.TopCpu, workers)
	activity.sample(hb)
	readings.activity = activity
	if pressure.SwapUsed == nil {
		hb.Set("missing.swap", "unavailable")
	}
	sweptAt := urgentSweepAt.Load() // before the read: a marked reading was taken after the sweep finished
	if free, total, source := readHostDisk(root); free != nil {
		hb.DiskFree = free
		if total != nil {
			hb.Set("fleet.disk_total", strconv.FormatFloat(*total, 'f', 0, 64))
		}
		if source != "" {
			hb.Set("fleet.disk.source", source)
		}
		if sweptAt != 0 {
			hb.Set("fleet.disk.urgent_sweep_at", strconv.FormatInt(sweptAt, 10))
		}
	} else {
		hb.Set("missing.disk_free", "unreadable")
	}
	work := envOr("FLEET_SESSIONS_ROOT", filepath.Join(root, "sessions"))
	if free := hostWorkDisk(work); free != nil {
		hb.Set("fleet.work_disk_free", strconv.FormatFloat(*free, 'f', 0, 64))
	} else {
		hb.Set("missing.work_disk_free", "unavailable")
	}
	readings.table, _ = snapshotPS()
	return readings
}

func recordProcessReadings(ctx context.Context, prev map[int]float64, table []proc) {
	if table != nil {
		// CPU per beat is summed per pid (CPU now minus at the last beat, all of it for a pid started since), so a
		// child that exited does not pull the total down; its last minute is lost.
		type sum struct {
			rss uint64
			cpu float64
		}
		sums, seen := map[string]*sum{}, map[int]float64{}
		first := len(prev) == 0
		for _, p := range table {
			for name, comms := range fleetProcesses {
				for _, c := range comms {
					if p.name == c {
						if sums[name] == nil {
							sums[name] = &sum{}
						}
						sums[name].rss += p.rssKB * 1024
						sums[name].cpu += max(p.cpu-prev[p.pid], 0)
						seen[p.pid] = p.cpu
					}
				}
			}
		}
		for name, s := range sums {
			_, r := obs.Start(ctx, "process.reading", obs.KindCheck)
			r.Set("fleet.process", name)
			rss := s.rss
			r.RSSBytes = &rss
			if !first {
				d := s.cpu
				r.CPUSeconds = &d
			} else {
				r.Set("missing.cpu_seconds", "first beat")
			}
			r.Set("missing.open_files", "not collected")
			r.End(nil)
		}
		clear(prev)
		for pid, c := range seen {
			prev[pid] = c
		}
		if len(prev) == 0 {
			prev[0] = 0 // a beat happened: the next one is not the first
		}
	}
}

func commandSpanRun(run *contract.CommandRun, execution string) obs.Run {
	if run == nil {
		return obs.Run{ExecutionID: execution}
	}
	return obs.Run{ExecutionID: execution, ProjectID: str0(run.ProjectId), TaskID: str0(run.TaskId), ExperimentID: str0(run.ExperimentId), AccountID: str0(run.AccountId), Actor: str0(run.Actor)}
}

// executionSpan: one execution span for a finished run, with the CPU seconds and peak resident memory of its owned process tree.
func executionSpan(execution string, l *live) {
	if l.spanned {
		return // a later step of the finish failed and the run is finished again next tick
	}
	l.spanned = true
	c := l.command
	tp := str0(c.Traceparent())
	ctx := obs.WithRun(obs.WithRemote(context.Background(), tp), commandSpanRun(c.Run(), execution))
	_, s := obs.StartAt(ctx, "execution", obs.KindInternal, l.workerExit.StartedAt)
	s.SpanID = runSpanID(c.Id()) // the worker hangs what the run does under this id
	if _, _, ok := obs.ParseTraceparent(tp); !ok {
		s.Set("missing.parent", "command trace context unavailable")
	}
	if c.Script != nil {
		s.Set("fleet.harness", "script")
	} else {
		s.Set("fleet.harness", commandHarness(l.command))
	}
	if l.workerExit.HasCPU {
		cpu := l.workerExit.CPUSeconds
		peak := l.workerExit.PeakRSS
		s.CPUSeconds = &cpu
		s.PeakRSSBytes = &peak
	} else {
		s.Set("missing.cpu_seconds", "no sample")
	}
	memory := l.workerExit.ScopeMemory
	if memory.Peak > 0 {
		s.Set("fleet.worker.memory_peak_bytes", strconv.FormatUint(memory.Peak, 10))
	}
	if memory.SampledPeak > 0 {
		s.Set("fleet.worker.memory_sampled_peak_bytes", strconv.FormatUint(memory.SampledPeak, 10))
	}
	if memory.Limit > 0 {
		s.Set("fleet.worker.memory_limit_bytes", strconv.FormatUint(memory.Limit, 10))
	}
	if memory.ParentLimit > 0 {
		s.Set("fleet.worker.memory_parent_limit_bytes", strconv.FormatUint(memory.ParentLimit, 10))
	}
	if memory.OOMCause != "" {
		s.Set("fleet.worker.oom_cause", string(memory.OOMCause))
	}
	decision := obs.NewDecision(obs.DecisionOK, obs.ReasonNone)
	switch {
	case l.workerExit.TimedOut:
		s.Fail("timeout")
		decision = obs.NewDecision(obs.DecisionError, obs.ReasonTimeout)
	case l.workerExit.Stopped:
		s.Outcome = obs.Cancelled
		decision = obs.NewDecision(obs.DecisionCancelled, obs.ReasonCancelled)
	case !l.workerExit.Succeeded || l.workerExit.CleanupUnknown:
		s.Fail("internal")
		decision = obs.NewDecision(obs.DecisionError, obs.ReasonUnknown)
	}
	if l.workerExit.CleanupUnknown {
		decision.Outcome = obs.DecisionUnknown
	}
	s.RecordDecision(decision)
	if ex := l.workerExit; ex.CleanupUnknown {
		if stage := ex.CleanupCause.stage(); stage != "" {
			s.Set("fleet.worker.cleanup.stage", stage)
			s.Set("fleet.worker.cleanup.reason", string(ex.CleanupCause))
			s.Set("fleet.command_id", c.Id())
		}
	}
	if isDesignCaptureJob(c) && l.workerExit.ExitCode != nil && *l.workerExit.ExitCode == 1 {
		if failure, ok := contract.ParseDesignCaptureBrokerFailure(str0(l.workerExit.StderrTail)); ok {
			s.Set("fleet.design_capture.failure_step", failure.Step)
			s.Set("fleet.design_capture.failure_detail", failure.Detail)
		}
	}
	s.Set("fleet.orphans", strconv.Itoa(l.workerExit.Orphans))
	s.End(nil)
}

func recordHostRSS(hb *obs.Span, consumers []contract.HostRSSConsumer) {
	if len(consumers) == 0 {
		hb.Set("missing.top_rss", "no readable process samples")
	}
	for i, process := range consumers {
		data, err := json.Marshal(process)
		if err == nil && len(data) <= obs.AttrMaxBytes {
			hb.Set("fleet.top_rss."+strconv.Itoa(i), string(data))
		}
	}
}

// recordHostCPU keeps the JSON intact across the span attribute size boundary.
func recordHostCPU(hb *obs.Span, top []contract.HostCPUConsumer, workers []int64) {
	if len(top) == 0 {
		return
	}
	data, err := json.Marshal(top)
	if err != nil {
		return
	}
	for i := 0; len(data) > 0; i++ {
		n := min(len(data), obs.AttrMaxBytes)
		for n > 0 && n < len(data) && !utf8.RuneStart(data[n]) {
			n--
		}
		if n == 0 {
			return
		}
		hb.Set("fleet.top_cpu."+strconv.Itoa(i), string(data[:n]))
		data = data[n:]
	}
	ids, _ := json.Marshal(workers)
	hb.Set("fleet.top_cpu_workers", string(ids))
}
