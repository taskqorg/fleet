package main

// Outbox delivery: rows are queued by the command loop and flushed on a separate goroutine, so polling and accepting
// commands never waits on coordinator latency.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
	"fleet/projectpublisher"
)

// requeueUnauthorized: a 401 is a credential condition of the host, not of the row: at start those rows go back to the
// queue.
// requeueUnauthorized also re-queues event rows set aside for their size (see the oversize condition below).
func requeueUnauthorized(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// An event batch refused for its size (400 "Invalid JSON body" before the coordinator said 413) goes again: it is cut
	// to the cap when sent (shrinkEvents).
	oversize := `route='/api/hosts/events' AND (status=413 OR status=400 AND reason LIKE '%Invalid JSON body%' AND length(CAST(body AS BLOB))>` + fmt.Sprint(maxRequestBytes) + `)`
	// An earlier release set a durable publishing receipt (durableReceipt) aside with an unknown outcome. It goes again:
	// it reports a finished push or merge request, and the coordinator records this exact body once.
	setAsideReceipt := `route='/api/hosts/publishing/record' AND reason LIKE '` + contract.OutboxSetAsideReasonPrefix + `%' AND CASE WHEN json_valid(body) THEN ` + durableReceiptSQL + ` ELSE false END`
	condition := `status=401 OR ` + oversize + ` OR (` + setAsideReceipt + `)`
	if _, err := tx.Exec(`INSERT INTO outbox(route,body) SELECT route,body FROM outbox_failed WHERE ` + condition + ` ORDER BY rowid; DELETE FROM outbox_failed WHERE ` + condition + `;`); err != nil {
		return err
	}
	return tx.Commit()
}

// durableReceiptSQL and durableReceipt name the publishing receipts that are never set aside while their outcome is
// unknown. Each states a finished provider mutation, carries its command identity, and is recorded once by the
// coordinator, so delivering it again repeats nothing. Only a coordinator refusal (4xx) ends one.
const durableReceiptSQL = `(json_extract(body,'$.action') IN ('publish_draft','republish_draft','request_merge') AND coalesce(json_extract(body,'$.commandId'),'')<>'')`

func durableReceipt(route, body string) bool {
	if route != contract.RoutePublishingRecord.Path {
		return false
	}
	r := typedRaw[struct {
		Action    string `json:"action"`
		CommandID string `json:"commandId"`
	}]([]byte(body))
	return r.CommandID != "" && (r.Action == "publish_draft" || r.Action == projectpublisher.RepublishDraft || r.Action == "request_merge")
}

// Answer kinds: one classification of a coordinator answer, shared by the outbox and the transfer client. Edge is a
// condition of the host's edge (a redirect, a 2xx that is not JSON, or the coordinator's 401), never a bad row.
type answerKind int

const (
	answerOK answerKind = iota
	answerEdge
	answerReject
	answerRetry
)

type answer struct {
	kind        answerKind
	value       json.RawMessage
	status      int
	text        string // edge detail, reject body or retry error
	timeout     bool   // the request ran out of time
	unreachable bool   // no connection to the coordinator could be made (dial refused or timed out)
	cancelled   bool   // this executor ended the request itself
}

type class int

const (
	classOK class = iota
	classEdge
	classRetry
	classReject
)

// statusClass is the one status table for coordinator answers (hostToken) and store answers.
func statusClass(status int, hostToken bool) class {
	switch {
	case status >= 300 && status <= 399:
		return classEdge
	case status == 401 && hostToken:
		return classEdge
	case status == 429 || status >= 500:
		return classRetry
	case status >= 400:
		return classReject
	}
	return classOK
}

// location is a redirect's Location without its query or fragment.
func location(r *http.Response) string {
	l := r.Header.Get("Location")
	if i := strings.IndexAny(l, "?#"); i >= 0 {
		l = l[:i]
	}
	return l
}

// transportError: an exchange that failed after the request was made (no answer, or a 2xx body cut while it is read).
type transportError struct{ error }

func (e transportError) Unwrap() error { return e.error }

// outcome is the one classifier of a failed exchange or transfer step (outbox rows, polls, transfer parts and store
// calls): a transport failure, a network-shaped I/O error or a retryable failure is retried; anything else (a missing
// or unreadable local file, a permanent failure) is rejected.
func outcome(err error) answer {
	var f *failure
	if errors.As(err, &f) {
		return answer{kind: map[bool]answerKind{true: answerRetry, false: answerReject}[f.retry], text: f.msg}
	}
	var ne net.Error
	var op *net.OpError
	var te transportError
	a := answer{kind: answerReject, text: err.Error(), timeout: errors.As(err, &ne) && ne.Timeout(), unreachable: errors.As(err, &op) && op.Op == "dial",
		cancelled: errors.Is(err, context.Canceled)}
	if errors.As(err, &te) || errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.Canceled) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENOTCONN) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ETIMEDOUT) ||
		errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
		a.kind = answerRetry
	}
	return a
}

// transportAnswer: a request or body read that failed in transport.
func transportAnswer(err error) answer { return outcome(transportError{err}) }

func classify(r *http.Response, err error) answer {
	if err != nil {
		return transportAnswer(err)
	}
	defer r.Body.Close()
	body, rerr := io.ReadAll(r.Body) // drained so the pooled connection is reused
	s := r.StatusCode
	switch statusClass(s, true) {
	case classEdge:
		if s == 401 {
			return answer{kind: answerEdge, status: 401, text: "the host token is not accepted"}
		}
		return answer{kind: answerEdge, status: s, text: location(r)}
	case classOK:
		// A 2xx body cut while it is read (the request deadline, or a heartbeat poll cancelled when its exchange ends) is
		// a transport failure, not an edge answer: its partial JSON is no login or app page. Other statuses keep their
		// class; their body is only the reason text.
		if rerr != nil && !json.Valid(body) {
			a := transportAnswer(rerr)
			a.text = fmt.Sprintf("%d answer cut after %d bytes read: %v", s, len(body), rerr)
			return a
		}
		if !json.Valid(body) {
			return answer{kind: answerEdge, status: s, text: notJSON(r, body)}
		}
		return answer{kind: answerOK, value: json.RawMessage(body), status: s}
	case classRetry:
		return answer{kind: answerRetry, status: s, timeout: s == http.StatusGatewayTimeout, text: fmt.Sprintf("%d %s", s, body)}
	}
	return answer{kind: answerReject, status: s, text: string(body)}
}

// notJSON describes a complete 2xx answer that is not JSON (an Access login page, the app shell, a proxy page) by its
// content type, length and first bytes (quoted), so the log names what answered.
func notJSON(r *http.Response, body []byte) string {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "no content type"
	}
	return fmt.Sprintf("an answer that is not JSON: %s, %d bytes: %q", ct, len(body), body[:min(len(body), 120)])
}

// redirected is the poll's edge answer, as an error the exchange loop recognizes.
type redirected struct {
	status int
	detail string
}

func (r redirected) Error() string {
	return fmt.Sprintf("coordinator edge answered %d (%s)", r.status, r.detail)
}

// Backoffs in progress, one map with one backoff(): an edge condition by route (a coordinator route, or "store <host>":
// one log line when a route starts and one when it recovers, and a host problem edge-redirect with every poll until
// then) and a retried outbox row by rowKey.
type hold struct {
	status   int
	detail   string
	attempts int
	nextAt   int64
	firstAt  int64 // the first failed delivery of the row; 0 for held routes
}

// serverFailLimit: how long a row may fail with a coordinator server error (5xx other than 503) on every attempt
// before it is set aside like a rejected row. A deterministic 500 otherwise holds its lane and the receipts behind it
// forever (2026-11-26: task_get's created_task scan failed, and pds18-native's finished run kept its completion receipt
// and 41 event batches in the outbox for two hours).
const serverFailLimit = 30 * 60 * 1000

const timeoutAttemptLimit = 3

// serverFailedLong: the row has failed since at least serverFailLimit and the coordinator answered a server error. A
// completion, a publishing receipt and a row that ever timed out wait for a definite answer instead; the host's outbox
// problem shows the wait.
func (r outboxRow) serverFailedLong(a answer) bool {
	if r.completion || r.workerDone || r.durable || r.timeoutStreak > 0 || a.status < 500 || a.status == http.StatusServiceUnavailable || a.unreachable || a.timeout {
		return false
	}
	holdMu.Lock()
	defer holdMu.Unlock()
	h, ok := holds[r.retryKey()]
	return ok && h.firstAt > 0 && nowMs()-h.firstAt >= serverFailLimit
}

var (
	holdMu sync.Mutex
	holds  = map[string]*hold{}
)

// rowKey: an outbox row's backoff key; never a route ("/...") or a store ("store ...").
func rowKey(n int64) string { return "row " + strconv.FormatInt(n, 10) }

func nowMs() int64 { return time.Now().UnixMilli() }

// backoff of transfers and edge-held routes: 2 s doubling to 5 min.
func backoff(attempts int64) int64 {
	if attempts < 0 {
		attempts = 0
	}
	if attempts > 8 {
		attempts = 8
	}
	return min(2000*(int64(1)<<attempts), 300_000)
}

var pollRoute = contract.RoutePoll.Path

func edgeRedirect(route string, status int, detail string) {
	holdMu.Lock()
	defer holdMu.Unlock()
	attempts := 0
	if e, ok := holds[route]; ok {
		// An answer inside the route's backoff (lanes that asked together, a transfer retrying) is the same attempt.
		if route != pollRoute && nowMs() < e.nextAt {
			e.status, e.detail = status, detail
			return
		}
		attempts = e.attempts + 1
	}
	if attempts == 0 {
		fmt.Fprintf(os.Stderr, "executor: the edge answers %s with %d (%s); rows stay queued and are retried\n", route, status, detail)
	}
	wait := int64(2000)
	if route != pollRoute {
		wait = backoff(int64(attempts))
	}
	holds[route] = &hold{status: status, detail: detail, attempts: attempts, nextAt: nowMs() + wait}
}

func edgeOK(route string) {
	holdMu.Lock()
	defer holdMu.Unlock()
	if _, ok := holds[route]; ok {
		delete(holds, route)
		if h, ok := strings.CutPrefix(route, "store "); ok {
			fmt.Fprintf(os.Stderr, "executor: store %s reachable again\n", h)
		} else {
			fmt.Fprintf(os.Stderr, "executor: the edge delivers %s again\n", route)
		}
	}
}

func observe(route string, a answer) {
	switch a.kind {
	case answerEdge:
		edgeRedirect(route, a.status, a.text)
	case answerRetry:
	default:
		edgeOK(route)
	}
}

// edgeClearIdle clears the given routes (and store keys) once no transfer is left to ask them again.
func edgeClearIdle(routes []string) {
	holdMu.Lock()
	defer holdMu.Unlock()
	for r := range holds {
		if strings.HasPrefix(r, "store ") || contains(routes, r) {
			fmt.Fprintf(os.Stderr, "executor: nothing left for %s; edge signal cleared\n", r)
			delete(holds, r)
		}
	}
}

func contains[T comparable](s []T, v T) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func edgeWait(route string) bool {
	holdMu.Lock()
	defer holdMu.Unlock()
	e, ok := holds[route]
	return ok && nowMs() < e.nextAt
}

// edgeProblems is the poll's problems list; the poll's own route is left out.
func edgeProblems(except string) []contract.EdgeProblem {
	holdMu.Lock()
	defer holdMu.Unlock()
	keys := make([]string, 0, len(holds))
	for k := range holds {
		if !strings.HasPrefix(k, "row ") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := []contract.EdgeProblem{}
	for _, route := range keys {
		if route == except {
			continue
		}
		e := holds[route]
		p := contract.EdgeProblem{Kind: contract.ProblemKindEdgeRedirect, Route: route, Status: int64(e.status), Detail: e.detail}
		if e.status >= 300 && e.status < 400 {
			loc := e.detail
			p.Location, p.Detail = &loc, "redirect to "+e.detail
		}
		out = append(out, p)
	}
	return out
}

// outboxClient gives one-off posts a 5 s deadline. Journaled span batches use the 35 s deliveryClient.
var outboxClient = httpClient(5 * time.Second)

// pollClient allows 25s coordinator long-polls plus network margin.
var pollClient = httpClient(35 * time.Second)

// deliveryClient delivers journaled outbox rows with the held-poll deadline. A cancelled row is rolled back by the
// coordinator and resent whole, so a deadline shorter than its ingest never lets it through and holds every row
// behind it, the terminal receipt included.
var deliveryClient = httpClient(pollClient.Timeout)

var boardReadDeliveryClient = httpClient(contract.BoardReadMaxWaitSeconds*time.Second + boardReadHTTPMargin)

func outboxDeliveryClient(boardWait int) *http.Client {
	if boardWait > 0 && time.Duration(boardWait)*time.Second+boardReadHTTPMargin > deliveryClient.Timeout {
		return boardReadDeliveryClient
	}
	return deliveryClient
}

func postJSONCtx(ctx context.Context, c *http.Client, url, token string, v any) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return postBody(ctx, c, url, token, "", bytes.NewBufferString(enc(v)))
}

func postBody(ctx context.Context, c *http.Client, url, token, encoding string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	if parent := obs.Traceparent(ctx); parent != "" {
		req.Header.Set("traceparent", parent)
	}
	return c.Do(req)
}

// postHost is one request to the coordinator. A failure to resolve its name starts the shared wait (name_wait.go); a
// request this executor cancelled says nothing about the name.
func postHost(ctx context.Context, c *http.Client, url, token string, v any) answer {
	r, err := postJSONCtx(ctx, c, url, token, v)
	return hostAnswer(ctx, r, err)
}

func hostAnswer(ctx context.Context, r *http.Response, err error) answer {
	if err != nil && (ctx == nil || ctx.Err() == nil) {
		coordinatorName.failed(err)
	}
	return classify(r, err)
}

func hostDelivery(ctx context.Context, c *http.Client, url, token, reqRoute string, v any) answer {
	if ctx == nil {
		ctx = context.Background()
	}
	// Nothing is sent while the name does not resolve. The answer is unreachable, never a timeout: a row is not set aside
	// for the time it waited here.
	if err := coordinatorName.wait(ctx); err != nil {
		return answer{kind: answerRetry, unreachable: true, text: "the coordinator name does not resolve: " + err.Error()}
	}
	if reqRoute == spansRoute {
		ctx = obs.Unrecorded(ctx) // sending spans records none, or it would never end
		started := time.Now()
		a := postSpans(ctx, c, url+reqRoute, token, v)
		recordSpanUpload(time.Since(started), a.kind == answerOK)
		return a
	}
	path, _, _ := strings.Cut(reqRoute, "?")
	ctx, span := obs.Start(ctx, "POST "+path, obs.KindClient)
	span.Set("http.route", path)
	started := time.Now()
	var record func()
	if path == contract.RouteStoresReport.Path {
		ctx, record = traceStoreReportPost(ctx, span, started)
	}
	a := postHost(ctx, c, url+reqRoute, token, v)
	if record != nil {
		record()
	}
	observeDeliveryAnswer(span, a, time.Since(started))
	span.End(nil)
	return a
}

// HTTP trace callbacks can run concurrently and after the exchange ends. Keep their measurements off the span
// until the post returns, then copy only the milestones observed so far.
func traceStoreReportPost(ctx context.Context, span *obs.Span, started time.Time) (context.Context, func()) {
	var mu sync.Mutex
	milestones := make(map[string]time.Duration, 4)
	note := func(name string) {
		elapsed := time.Since(started)
		mu.Lock()
		if _, seen := milestones[name]; !seen {
			milestones[name] = elapsed
		}
		mu.Unlock()
	}
	trace := &httptrace.ClientTrace{
		GotConn:      func(httptrace.GotConnInfo) { note("got_conn") },
		WroteHeaders: func() { note("wrote_headers") },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				note("wrote_request")
			}
		},
		GotFirstResponseByte: func() { note("first_response_byte") },
	}
	return httptrace.WithClientTrace(ctx, trace), func() {
		mu.Lock()
		defer mu.Unlock()
		for name, elapsed := range milestones {
			span.Set("fleet.store_report."+name+"_us", strconv.FormatInt(elapsed.Microseconds(), 10))
		}
	}
}

func sendWithClient(ctx context.Context, c *http.Client, url, token, reqRoute, metricRoute string, v any) answer {
	a := hostDelivery(ctx, c, url, token, reqRoute, v)
	// Poll replies can hold an ephemeral login code. Keep diagnostics to transport
	// metadata even if a proxy garbles the response or returns it as an HTTP error.
	if metricRoute == pollRoute && a.kind != answerOK && a.status >= 200 {
		switch {
		case a.status == 410 && strings.Contains(a.text, "host-removed"):
			a.text = "host-removed"
		case a.kind == answerEdge && a.status >= 300 && a.status < 400:
			a.text = "coordinator poll redirected"
		case a.status != 401:
			a.text = fmt.Sprintf("coordinator poll returned an unusable reply (HTTP %d)", a.status)
		}
	}
	observe(metricRoute, a)
	return a
}

func send(url, token, route string, v any) answer {
	return sendWithClient(context.Background(), outboxClient, url, token, route, route, v)
}

func sendPoll(ctx context.Context, url, token, reqRoute string, v any) answer {
	return sendWithClient(ctx, pollClient, url, token, reqRoute, pollRoute, v)
}

func post(url, token, route string, v any) (json.RawMessage, error) {
	return answerValue(send(url, token, route, v))
}

func answerValue(a answer) (json.RawMessage, error) {
	switch a.kind {
	case answerOK:
		return a.value, nil
	case answerEdge:
		return nil, redirected{a.status, a.text}
	case answerReject:
		return nil, fmt.Errorf("coordinator %d %s", a.status, a.text)
	}
	return nil, fmt.Errorf("%s", a.text)
}

// queueTo writes one outbox row for host route r (contracts/host-protocol.schema.json routes), its body r's request.
func queueTo[Req, Rep any](db execer, r contract.HostRoute[Req, Rep], v Req) error {
	return queue(db, r.Path, v)
}

// queue: one outbox row for a route chosen at run time (the agent's delegation envelopes); queueTo when it is known.
func queue(db execer, route string, v any) error {
	_, err := db.Exec("INSERT INTO outbox(route,body) VALUES(?,?)", route, enc(v))
	return err
}

var heldOnly atomic.Bool

// A retrying row waits out its own backoff while other rows flow.
func retryWaiting(key string) bool {
	holdMu.Lock()
	defer holdMu.Unlock()
	r, ok := holds[key]
	return ok && nowMs() < r.nextAt
}

func markRetry(key string) {
	holdMu.Lock()
	defer holdMu.Unlock()
	attempts, first := 0, nowMs()
	if r, ok := holds[key]; ok {
		attempts = r.attempts + 1
		if r.firstAt > 0 {
			first = r.firstAt
		}
	}
	pause := backoff(int64(attempts))
	if key == spanRetryKey { // one lane, one small request: after a long outage it goes on within a minute
		pause = min(pause, time.Minute.Milliseconds())
	}
	holds[key] = &hold{attempts: attempts, nextAt: nowMs() + pause, firstAt: first}
}

// pollsOKSince: the first good poll after the last failed one, 0 while polls fail.
var pollsOKSince atomic.Int64

// spansRefusedSince: since when span batches fail although the coordinator answers the polls; 0 when they do not. The
// failures of an outage do not count: the first poll after it still sees them.
func spansRefusedSince() int64 {
	holdMu.Lock()
	defer holdMu.Unlock()
	h, polls := holds[spanRetryKey], pollsOKSince.Load()
	if h == nil || polls == 0 {
		return 0
	}
	return max(h.firstAt, polls)
}

func clearRetry(key string) {
	holdMu.Lock()
	defer holdMu.Unlock()
	delete(holds, key)
}

// Outbox lanes: the rows of one execution are one lane, delivered in rowid order; a row without an execution is in
// its route's lane. Lanes are delivered concurrently (one events request carries one execution,
// contracts/host-protocol.schema.json HostEvents), so an agent tool, delegation or project request waits only behind
// its own execution's earlier rows, never behind other executions' event backlog (17 Nov 2026: with 10-20 executions
// per host their event rows interleaved, went one request each, and agent tool calls waited minutes behind them).
// Each waiting board read has its own lane so it cannot delay a matching post or another read. A failing durable
// publishing receipt moves to its own lane (outlivesLane).
type outboxRow struct {
	n                          int64
	route, body, execution, ln string
	publishingRetry            string // immutable, even before the lazy body read
	durable                    bool   // durableReceipt
	enqueuedAt                 int64
	boardWait                  int
	timeoutStreak              int
	lastIndividualRetry        string
	completion, workerDone     bool
	loaded                     bool // its body was read: still queued
	queuedAt                   sql.NullInt64
	queuedBehind               sql.NullBool
}

func (r outboxRow) retryKey() string {
	if r.publishingRetry != "" {
		return r.publishingRetry
	}
	return rowKey(r.n)
}

// ownLane prefixes the lane of one row that keeps being delivered outside its execution's lane.
const ownLane = "own "

// outlivesLane: a row that stays queued leaves its execution's lane for its own, so the run's completion never waits for
// it: a failing row that ever timed out, and a failing durable receipt (which also leaves after repeated timeouts or 30
// minutes of failures). A child request never leaves: the coordinator takes a new one only before the run's completion.
func (r outboxRow) outlivesLane(completionBehind bool) bool {
	if r.lastIndividualRetry == "" || r.completion || r.workerDone || r.route == contract.RouteDelegations.Path {
		return false
	}
	if r.durable {
		return completionBehind || r.timeoutStreak >= timeoutAttemptLimit || nowMs()-r.enqueuedAt >= serverFailLimit
	}
	return completionBehind && r.timeoutStreak > 0
}

// expired: why the row leaves the queue with its outcome unknown, "" while it is still tried. A row that ever timed out
// (timeoutStreak) never does: the coordinator may have taken it, so the same body goes again until it is confirmed or
// refused. A completion or publishing receipt never leaves this way.
func (r outboxRow) expired(completionBehind bool) string {
	if r.durable || r.completion || r.workerDone || r.timeoutStreak > 0 || !completionBehind || r.lastIndividualRetry == "" {
		return ""
	}
	return setAsideReason(r.n, "Failed before completion: "+r.lastIndividualRetry)
}

// lane: the rows that are delivered in order with this one.
func (r outboxRow) lane() string {
	if r.boardWait > 0 {
		return "board read " + rowKey(r.n)
	} else if r.execution != "" {
		return "execution " + r.execution
	}
	return "route " + r.route
}

func publishingRetryPrefix(db *sql.DB) string {
	return fmt.Sprintf("row publishing %p ", db)
}

// Merge preflight cleanup runs in another process. Retire retry state whose
// claimed publishing rows have disappeared after each complete local scan.
func prunePublishingRetries(db *sql.DB, queued map[string]struct{}) {
	prefix := publishingRetryPrefix(db)
	holdMu.Lock()
	defer holdMu.Unlock()
	for key := range holds {
		if strings.HasPrefix(key, prefix) {
			if _, ok := queued[key]; !ok {
				delete(holds, key)
			}
		}
	}
}

// laneBusy: lanes with a delivery in flight, by journal. A scan skips them; their newer rows go with their next run, in
// order.
type laneID struct {
	db  *sql.DB
	key string
}

var (
	laneMu   sync.Mutex
	laneBusy = map[laneID]bool{}
	// stops, by journal: a lane got unreachable, 429 or 503. Until then every lane, of any pass, holds; after it one
	// request at a time probes the coordinator until one is answered (as the sequential flush did), so a coordinator
	// that asks to slow down is not asked by every lane at once.
	stopMu sync.Mutex
	stops  = map[*sql.DB]*coordinatorStop{}
	// lastSent: when a row was last delivered (Unix ms); the longer interval needs a quiet outbox.
	lastSent atomic.Int64
)

type coordinatorStop struct {
	until   int64
	probing bool
}

func stoppedUntil(db *sql.DB) bool {
	stopMu.Lock()
	defer stopMu.Unlock()
	s := stops[db]
	return s != nil && nowMs() < s.until
}

// mayAsk: whether a lane may send now; after a stop only the one probing request (probe).
func mayAsk(db *sql.DB) (ok, probe bool) {
	stopMu.Lock()
	defer stopMu.Unlock()
	s := stops[db]
	if s == nil {
		return true, false
	}
	if nowMs() < s.until || s.probing {
		return false, false
	}
	s.probing = true
	return true, true
}

// answered records whether the coordinator as a whole took the request (any answer but unreachable, 429 or 503). Only
// the probe's answer lifts a stop: a request sent before the stop says nothing about the coordinator since.
func answered(db *sql.DB, took, probe bool) {
	stopMu.Lock()
	defer stopMu.Unlock()
	if took {
		if probe {
			delete(stops, db)
		}
		return
	}
	if stops[db] != nil && !probe {
		return // a request sent before the stop: the stop and its probe stand
	}
	stops[db] = &coordinatorStop{until: nowMs() + 2000}
}

// probeOpen: a probe whose answer says nothing about the coordinator; the stop stands and the next request probes.
func probeOpen(db *sql.DB, probe bool) {
	stopMu.Lock()
	defer stopMu.Unlock()
	if s := stops[db]; probe && s != nil {
		s.probing = false
	}
}

// outboxPass is one scan's state, shared by the lanes it started.
type outboxPass struct {
	db               *sql.DB
	url, token, host string
	mu               sync.Mutex
	routes           map[string]bool // routes held for this pass
	held, sent       bool
	started          int
	stopErr, failErr error // the coordinator as a whole cannot take rows; a journal failure
	retryErr         error
}

func (p *outboxPass) stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopErr != nil || p.failErr != nil {
		return true
	}
	return stoppedUntil(p.db)
}

func (p *outboxPass) routeHeld(route string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.routes[route]
}

// Positive board waits use a dedicated lane, both during enqueue observation and delivery.
const outboxBoardWaitSQL = `CASE WHEN route=? AND json_valid(body) THEN CASE
			WHEN json_extract(body,'$.request.method')='tools/call'
			AND json_extract(body,'$.request.params.name')='board_read'
			AND typeof(json_extract(body,'$.request.params.arguments.waitSeconds'))='integer'
			THEN max(0,min(?,json_extract(body,'$.request.params.arguments.waitSeconds')))
			ELSE 0 END ELSE 0 END`

// outboxSpansOnceSQL: every row but the span batches, and the oldest of those (two arguments, both the spans route).
const outboxSpansOnceSQL = `(route<>? OR rowid=(SELECT rowid FROM outbox WHERE route=? ORDER BY rowid LIMIT 1))`

func scanOutbox(db *sql.DB, visit func(outboxRow)) error {
	// Of the span batches only the first row is read, enough to start their lane: the columns after a body are behind all
	// its pages, and a day of batches took 65 ms on every scan.
	rs, err := db.Query(`SELECT rowid,route,CASE WHEN route=? THEN '' WHEN json_valid(body) THEN CASE WHEN json_type(body,'$.executionId')='text'
		THEN json_extract(body,'$.executionId') ELSE '' END ELSE '' END,
		`+outboxBoardWaitSQL+`, tool_queued_at, tool_queued_behind, timeout_streak, last_individual_retry,
		CASE WHEN route=? AND json_valid(body) THEN
			coalesce(json_extract(body,'$.request.method')='tools/call'
			  AND json_extract(body,'$.request.params.name')='worker_done',false) ELSE false END,
		CASE WHEN route=? AND json_valid(body) THEN
			coalesce(json_extract(body,'$.status') IN ('completed','failed','stopped','unknown')
			OR json_type(body,'$.processClosed')='object',false) ELSE false END,
		CASE WHEN route=? THEN body ELSE '' END, coalesce(enqueued_at,0)
		FROM outbox WHERE `+outboxSpansOnceSQL+` ORDER BY rowid`, spansRoute, contract.RouteAgentTools.Path, contract.BoardReadMaxWaitSeconds,
		contract.RouteAgentTools.Path, contract.RouteReceipts.Path, contract.RoutePublishingRecord.Path, spansRoute, spansRoute)
	if err != nil {
		return err
	}
	defer rs.Close()
	for rs.Next() {
		var r outboxRow
		if err := rs.Scan(&r.n, &r.route, &r.execution, &r.boardWait, &r.queuedAt, &r.queuedBehind, &r.timeoutStreak, &r.lastIndividualRetry, &r.workerDone, &r.completion, &r.body, &r.enqueuedAt); err != nil {
			return err
		}
		if r.route == contract.RoutePublishingRecord.Path {
			// The retry state belongs to this row and its immutable body.
			r.publishingRetry = fmt.Sprintf("%s%d:%x", publishingRetryPrefix(db), r.n, sha256.Sum256([]byte(r.body)))
			r.durable = durableReceipt(r.route, r.body)
		}
		visit(r)
	}
	return rs.Err()
}

// startFlush scans the outbox and starts every idle lane on its own goroutine. wait returns once they finish: it sets
// the delivery interval (heldOnly) and reports the pass's error. A 4xx row is moved to outbox_failed and reported as an
// executor event; the lane's following rows keep flowing. A row with an edge answer stays queued and holds, for this
// pass, its route and its lane. A row with a 5xx, 429 or timeout stays queued with its own backoff and holds only its
// execution (its route when it has none): one slow row must not stop other executions' events and receipts (16 Nov
// 2026: a cancelled project operation at the head held 435 rows and the update drain). When the coordinator as a whole
// cannot be reached (dial refused or timed out) or answers 429 or 503, every lane holds for 2 s, then one request probes
// it (mayAsk). Span batches use their own backoff and never set the coordinator stop.
func startFlush(db *sql.DB, url, token, host string) (wait func() error, err error) {
	// Claim idle lanes under laneMu so a prior sender releases its lane after the scan. Load bodies lazily, except
	// publishing rows: a merge retry can remove one outside its lane, so retain its body as the claimed identity.
	laneMu.Lock()
	lanes := map[string][]outboxRow{}
	var order []string
	var rows []outboxRow
	completions := map[string]int64{} // the last completion row of each execution lane
	var queuedPublishing map[string]struct{}
	empty := true
	err = scanOutbox(db, func(r outboxRow) {
		empty = false
		if r.publishingRetry != "" {
			if queuedPublishing == nil {
				queuedPublishing = make(map[string]struct{})
			}
			queuedPublishing[r.publishingRetry] = struct{}{}
		}
		r.ln = r.lane()
		if r.completion || r.workerDone {
			completions[r.ln] = r.n
		}
		rows = append(rows, r)
	})
	if err == nil {
		for _, r := range rows {
			if laneBusy[laneID{db, r.ln}] {
				continue
			}
			// Its own lane may still be sending it after the completion that moved it there has left.
			own := ownLane + r.retryKey()
			if laneBusy[laneID{db, own}] {
				continue
			}
			if r.outlivesLane(completions[r.ln] > r.n) {
				r.ln = own
			}
			if _, ok := lanes[r.ln]; !ok {
				order = append(order, r.ln)
			}
			lanes[r.ln] = append(lanes[r.ln], r)
		}
		prunePublishingRetries(db, queuedPublishing)
		for _, key := range order {
			laneBusy[laneID{db, key}] = true
		}
	}
	laneMu.Unlock()
	if err != nil {
		return nil, err
	}
	p := &outboxPass{db: db, url: url, token: token, host: host, routes: map[string]bool{}}
	var wg sync.WaitGroup
	for _, key := range order {
		k := laneID{db, key}
		p.started++
		wg.Add(1)
		rows := lanes[key]
		errtrack.Go("outbox.lane", func() {
			defer wg.Done()
			defer func() { laneMu.Lock(); delete(laneBusy, k); laneMu.Unlock() }()
			if err := p.lane(rows); err != nil {
				p.mu.Lock()
				if p.failErr == nil {
					p.failErr = err
				}
				p.mu.Unlock()
			}
		})
	}
	return func() error {
		wg.Wait()
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case p.failErr != nil:
			return p.failErr
		case p.stopErr != nil:
			// The coordinator as a whole is unreachable or asks to slow down: the longer interval, unless the stop
			// ended while a slow lane of this pass was still delivering.
			heldOnly.Store(stoppedUntil(db))
			return p.stopErr
		}
		// The longer interval only when nothing moved, no other lane of the journal is still delivering and no row was
		// delivered within that interval; a scan that found only busy lanes sets none.
		if p.started > 0 || empty {
			laneMu.Lock()
			others := false
			for k := range laneBusy {
				others = others || k.db == db
			}
			laneMu.Unlock()
			heldOnly.Store(p.held && !p.sent && !others && nowMs()-lastSent.Load() > 2000)
		}
		return p.retryErr
	}, nil
}

// bodies loads the claimed rows that are still queued: a merge retry may have removed a publishing row since the scan.
func bodies(db *sql.DB, rows []outboxRow) error {
	ids := make([]int64, len(rows))
	at := map[int64]int{}
	for i, r := range rows {
		ids[i], at[r.n] = r.n, i
	}
	rs, err := db.Query("SELECT rowid,body FROM outbox WHERE rowid IN (SELECT value FROM json_each(?))", enc(ids))
	if err != nil {
		return err
	}
	defer rs.Close()
	for rs.Next() {
		var n int64
		var body string
		if err := rs.Scan(&n, &body); err != nil {
			return err
		}
		row := &rows[at[n]]
		row.body, row.loaded = body, true
	}
	return rs.Err()
}

// flush delivers the queued rows of every idle lane and returns when they are done.
func flush(db *sql.DB, url, token, host string) error {
	wait, err := startFlush(db, url, token, host)
	if err != nil {
		return err
	}
	return wait()
}

// lane delivers one lane's rows in order until they are sent or one holds the lane. Bodies are read once its head row
// may go, so a held lane does not reread its backlog on every scan.
func (p *outboxPass) lane(rows []outboxRow) error {
	if rows[0].route == spansRoute {
		return p.spanLane()
	}
	db := p.db
	single, read := false, false
	nextTool := 0
	lastCompletion := -1
	for i, r := range rows {
		if r.completion || r.workerDone {
			lastCompletion = i
		}
	}
	for i := 0; i < len(rows); {
		if p.stopped() {
			p.mu.Lock()
			p.held = true
			p.mu.Unlock()
			return nil
		}
		r := rows[i]
		releaseCompletion := i < lastCompletion && !r.completion && !r.workerDone && r.route != contract.RouteDelegations.Path
		expired := r.expired(releaseCompletion)
		// hold ends the lane; route also holds the route for this pass's other lanes.
		hold := func(route bool) {
			p.mu.Lock()
			if route {
				p.routes[r.route] = true
			}
			// A stuck row in its own lane must not slow the scans that other rows wait for.
			p.held = p.held || !strings.HasPrefix(r.ln, ownLane)
			p.mu.Unlock()
		}
		if expired == "" && (p.routeHeld(r.route) || edgeWait(r.route)) {
			hold(true)
			return nil
		}
		if expired == "" && !releaseCompletion && retryWaiting(r.retryKey()) {
			hold(false)
			return nil
		}
		if stoppedUntil(db) {
			hold(false)
			return nil
		}
		if !read {
			if err := bodies(db, rows); err != nil {
				return err
			}
			read, r = true, rows[i]
		}
		if !r.loaded { // left the queue since the scan: nothing to send
			i++
			continue
		}
		value := decM(r.body)
		if expired != "" {
			if err := p.poisoned(r, value, answer{kind: answerRetry}, expired); err != nil {
				return err
			}
			clearRetry(r.retryKey())
			i++
			continue
		}
		var readDeadline time.Time
		var readAttempt time.Duration
		if r.queuedAt.Valid && (r.route == contract.RouteAgentTools.Path || r.route == contract.RouteProjectOperations.Path) &&
			typed[journaledRequest](value).read() {
			readDeadline = time.UnixMilli(r.queuedAt.Int64).Add(time.Duration(toolReplySeconds(r.route, true)+r.boardWait) * replyWaitSecond)
			readAttempt = time.Duration(toolReplySeconds(r.route, false)+r.boardWait) * replyWaitSecond
			if !time.Now().Before(readDeadline) {
				// The caller got a retryable error and a read changes nothing: no outcome is left to confirm.
				if _, err := db.Exec("DELETE FROM outbox WHERE rowid=? AND route=? AND body=?", r.n, r.route, r.body); err != nil {
					return err
				}
				clearRetry(r.retryKey())
				i++
				continue
			}
		}
		// Consecutive event rows of the lane go in one request, under the coordinator's body cap.
		batch := []outboxRow{r}
		if r.route == contract.RouteEvents.Path && !single && r.lastIndividualRetry == "" {
			size := len(r.body)
			for i+len(batch) < len(rows) {
				nx := rows[i+len(batch)]
				events, _ := value["events"].([]any)
				if !nx.loaded || nx.lastIndividualRetry != "" || nx.route != r.route || nx.execution != r.execution || len(events) >= 500 || size+len(nx.body) > maxRequestBytes {
					break
				}
				size += len(nx.body)
				value["events"] = append(events, jArr(decM(nx.body), "events")...)
				batch = append(batch, nx)
			}
		}
		var firstEventID string
		if r.route == contract.RouteEvents.Path {
			if events := jArr(value, "events"); r.execution != "" && len(events) > 0 {
				firstEventID = typed[struct {
					ID string `json:"id"`
				}](events[0]).ID
			}
			shrinkEvents(value, maxRequestBytes) // one event over the cap is cut, never refused whole (2026-11-25: 1-4 MB events lost)
		}
		ok, probe := mayAsk(db)
		if !ok {
			hold(false)
			return nil
		}
		ctx, span := toolDeliverySpan(db, r, value)
		// The lane snapshot supplies the first waiting tool when it was already queued. Later arrivals
		// are visible in the journal at response time, before the event rows leave the queue.
		event := r.route == contract.RouteEvents.Path && r.execution != ""
		var eventSpan *obs.Span
		if event {
			nextTool = max(nextTool, i+len(batch))
			for nextTool < len(rows) {
				tool := rows[nextTool]
				if tool.loaded && tool.queuedAt.Valid {
					ctx, eventSpan = eventDeliverySpan(db, tool, time.Now())
					break
				}
				nextTool++
			}
		}
		httpStart := time.Now()
		cancel := func() {}
		if !readDeadline.IsZero() {
			deadline := httpStart.Add(readAttempt)
			if readDeadline.Before(deadline) {
				deadline = readDeadline
			}
			ctx, cancel = context.WithDeadline(ctx, deadline)
		}
		a := sendWithClient(ctx, outboxDeliveryClient(r.boardWait), p.url, p.token, r.route, r.route, value)
		if r.route == contract.RouteReceipts.Path && legacyReceiptBody(a) {
			var receipt contract.Receipt
			if json.Unmarshal([]byte(r.body), &receipt) == nil && receipt.ProcessClosed != nil {
				legacyAnswer, err := p.deliverLegacyClose(ctx, &r, receipt)
				if err != nil {
					cancel()
					probeOpen(db, probe)
					return err
				}
				a = legacyAnswer
				// The legacy fallback can durably stamp the body even when its HTTP attempt fails.
				// Failure and dequeue checks must use that same row version.
				rows[i].body = r.body
				batch[0].body = r.body
				if a.kind == answerOK {
					value = decM(r.body)
					a = sendWithClient(ctx, deliveryClient, p.url, p.token, r.route, r.route, value)
				}
			}
		}
		httpElapsed := time.Since(httpStart)
		cancel()
		if span != nil {
			observeToolAnswer(span, a, r.route, httpElapsed)
		}
		if event && eventSpan == nil {
			eventSpan = lateEventDeliverySpan(db, r, batch[len(batch)-1].n, httpStart)
		}
		if eventSpan != nil {
			eventSpan.Set("http.route", r.route)
			eventSpan.Set("fleet.event_row", wakeName(fmt.Sprintf("event:%s:%d:%s", r.execution, r.n, firstEventID)))
			eventSpan.Set("fleet.batch_rows", strconv.Itoa(len(batch)))
			observeDeliveryAnswer(eventSpan, a, httpElapsed)
		}
		endEvent := func(disposition string, err error) {
			eventSpan.Set("fleet.event_disposition", disposition)
			eventSpan.End(err)
		}
		stop := a.kind == answerRetry && (a.unreachable || a.status == http.StatusTooManyRequests || a.status == http.StatusServiceUnavailable)
		answered(db, !stop, probe)
		timeoutStreak := 0
		individual := len(batch) == 1
		localRetry := a.kind == answerRetry && !stop
		if a.kind != answerOK {
			obsolete := false
			for _, row := range batch {
				var err error
				var present bool
				timeoutStreak, present, err = recordOutboxFailureForRow(db, row, a, individual, localRetry)
				if err != nil {
					endEvent("observation_failed", err)
					return err
				}
				if !present {
					obsolete = true
				}
			}
			if obsolete {
				for _, row := range batch {
					clearRetry(row.retryKey())
				}
				span.End(nil)
				endEvent("row_replaced", nil)
				return nil
			}
		}
		if individual && localRetry {
			r.timeoutStreak, r.lastIndividualRetry = timeoutStreak, outboxFailure(a)
		}
		if individual && localRetry && releaseCompletion && (r.durable || r.timeoutStreak > 0) {
			// The completion goes now; the next scan gives this row its own lane (outlivesLane).
			markRetry(r.retryKey())
			p.mu.Lock()
			if p.retryErr == nil {
				p.retryErr = fmt.Errorf("%s: %s", r.route, a.text)
			}
			p.mu.Unlock()
			span.End(nil)
			endEvent("row_backoff", nil)
			i++
			continue
		}
		if individual && localRetry {
			expired = r.expired(releaseCompletion)
		}
		if expired != "" {
			err := p.poisoned(r, value, a, expired)
			span.End(err)
			if err != nil {
				endEvent("dequeue_failed", err)
				return err
			}
			clearRetry(r.retryKey())
			endEvent("retry_expired", nil)
			i++
			continue
		}
		serverFailed := individual && localRetry && r.serverFailedLong(a)
		if serverFailed {
			a.kind = answerReject // set aside below, reported as outbox.failed on its execution
		}
		if a.kind != answerOK && a.kind != answerReject {
			span.End(nil)
		}
		var response any
		switch a.kind {
		case answerOK:
			response = a.value
		case answerRetry:
			if stop {
				p.mu.Lock()
				if p.stopErr == nil {
					p.stopErr = fmt.Errorf("%s: %s", r.route, a.text)
				}
				p.mu.Unlock()
				endEvent("coordinator_hold", nil)
				return nil
			}
			if !individual && (a.timeout || releaseCompletion) {
				single = true // Isolate the failing row before setting anything aside.
				endEvent("batch_retry", nil)
				continue
			}
			for _, b := range batch {
				markRetry(b.retryKey())
			}
			p.mu.Lock()
			if p.retryErr == nil {
				p.retryErr = fmt.Errorf("%s: %s", r.route, a.text)
			}
			p.mu.Unlock()
			hold(false)
			endEvent("row_backoff", nil)
			return nil
		case answerEdge:
			hold(true)
			endEvent("edge_hold", nil)
			return nil
		case answerReject:
			// A rolled-back coordinator replies "Invalid body" when strict decoding rejects the extra field.
			// Persist a metadata-only downgrade on the same row before retrying it once.
			if r.route == contract.RouteReceipts.Path && legacyReceiptBody(a) {
				var body string
				err := db.QueryRow(`UPDATE outbox SET body=json_remove(body,'$.nativeSpawn')
					WHERE rowid=? AND json_type(body,'$.nativeSpawn')='object' RETURNING body`, r.n).Scan(&body)
				if err == nil {
					rows[i].body = body
					clearRetry(r.retryKey())
					continue
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			reason := fmt.Sprintf("coordinator %d %s", a.status, a.text)
			_, deleg := value["delegation"]
			_, key := value["agentToolKey"]
			if deleg || key {
				problem := typedRaw[struct {
					Message string `json:"message"`
				}]([]byte(a.text))
				response = M{"error": "Coordinator rejected delegation", "statusCode": a.status, "message": problem.Message}
				if serverFailed {
					// The waiting agent gets the error; the owner sees the set-aside row on the run (outbox.failed).
					if err := p.poisoned(r, value, a, reason+" (server error on every retry for 30 minutes)"); err != nil {
						span.End(err)
						return err
					}
				}
			} else if len(batch) > 1 {
				single = true // retry this batch row by row so only the poisoned row is set aside
				endEvent("batch_rejected", nil)
				continue
			} else {
				if err := p.poisoned(r, value, a, reason); err != nil {
					endEvent("dequeue_failed", err)
					return err
				}
				if serverFailed {
					endEvent("retry_expired", nil)
				} else {
					endEvent("set_aside", nil)
				}
				clearRetry(r.retryKey())
				i++
				continue
			}
		}
		for _, b := range batch {
			clearRetry(b.retryKey())
		}
		i += len(batch)
		p.mu.Lock()
		p.sent = true
		p.mu.Unlock()
		lastSent.Store(nowMs())
		if k := outboxReplyKey(value); k != "" {
			writeStart := time.Now()
			result, err := db.Exec("UPDATE delegation_requests SET response=? WHERE id=?", enc(response), k)
			if span != nil {
				span.Set("fleet.receipt_write_ms", durationMs(time.Since(writeStart)))
				state := "write_failed"
				if err == nil {
					state = "missing_row"
					if n, _ := result.RowsAffected(); n > 0 {
						state = "written"
					}
				}
				span.Set("fleet.local_receipt", state)
			}
			if err != nil {
				span.Fail("internal")
				span.End(nil)
				return err
			}
			wakeStart := time.Now()
			wake(db, k)
			if span != nil {
				span.Set("fleet.receipt_signal_ms", durationMs(time.Since(wakeStart)))
			}
		}
		span.End(nil)
		for _, b := range batch {
			if _, err := db.Exec("DELETE FROM outbox WHERE rowid=? AND route=? AND body=?", b.n, b.route, b.body); err != nil {
				endEvent("dequeue_failed", err)
				return err
			}
		}
		endEvent("dequeued", nil)
	}
	return nil
}

func outboxReplyKey(value M) string {
	if k, ok := value["agentToolKey"].(string); ok {
		return k
	}
	if _, ok := value["delegation"]; ok {
		d := typed[struct {
			CommandId  string `json:"commandId"`
			Delegation struct {
				RequestId string `json:"requestId"`
			} `json:"delegation"`
		}](value)
		return d.CommandId + ":" + d.Delegation.RequestId
	}
	return ""
}

// The row may be gone: a merge retry removes the preflight that it replaces while its sender still waits.
func recordOutboxFailureForRow(db *sql.DB, row outboxRow, a answer, individual, localRetry bool) (int, bool, error) {
	reason := outboxFailure(a)
	var streak int
	err := db.QueryRow(`UPDATE outbox SET attempts=attempts+1,last_error=?,
		timeout_streak=timeout_streak+?, -- timed-out attempts, alone or in a batch; never reset
		last_individual_retry=CASE WHEN NOT ? THEN last_individual_retry WHEN ? THEN ? ELSE '' END
		WHERE rowid=? AND route=? AND body=? RETURNING timeout_streak`,
		reason, localRetry && a.timeout, individual, localRetry, reason, row.n, row.route, row.body).Scan(&streak)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return streak, err == nil, err
}

func setAsideReason(rowID int64, detail string) string {
	return fmt.Sprintf("%s%d. %s. Outcome unknown.", contract.OutboxSetAsideReasonPrefix, rowID, detail)
}

func legacyReceiptBody(a answer) bool {
	return a.kind == answerReject && a.status == http.StatusBadRequest &&
		typedRaw[contract.OpError]([]byte(a.text)).Message == "Invalid body"
}

func (p *outboxPass) deliverLegacyClose(ctx context.Context, row *outboxRow, receipt contract.Receipt) (answer, error) {
	// Stamp the already-durable receipt before sending its standalone close.
	// Keep the same evidence across retries that race another outbox snapshot.
	closed := typedRaw[contract.ProcessClosed](receipt.ProcessClosed.Data)
	if closed.ReceiptJournalPosition == nil {
		// Older fallback code sent a null Data field. Retries must match that frame.
		receipt.ProcessClosed.Data = nil
	} else if *closed.ReceiptJournalPosition == 0 {
		if err := p.db.QueryRow(`UPDATE outbox SET body=json_set(body,
			'$.processClosed.data.receiptJournalEpoch',coalesce(json_extract(body,'$.processClosed.data.receiptJournalEpoch'),?),
			'$.processClosed.data.receiptJournalPosition',coalesce(nullif(json_extract(body,'$.processClosed.data.receiptJournalPosition'),0),?))
			WHERE rowid=? RETURNING body`, journalObservationEpoch, journalObservationPosition.Add(1), row.n).Scan(&row.body); err != nil {
			return answer{}, err
		}
		if err := json.Unmarshal([]byte(row.body), &receipt); err != nil {
			return answer{}, err
		}
	}
	events := contract.HostEvents{HostId: receipt.HostId, ExecutionId: receipt.ExecutionId, Events: []contract.HostEvent{*receipt.ProcessClosed}}
	a := sendWithClient(ctx, deliveryClient, p.url, p.token, contract.RouteEvents.Path, contract.RouteEvents.Path, events)
	if a.kind != answerOK {
		return a, nil
	}
	// Keep the same lane and row identity. A crash before this write retries the same close event.
	err := p.db.QueryRow(`UPDATE outbox SET body=json_remove(body,'$.processClosed')
		WHERE rowid=? RETURNING body`, row.n).Scan(&row.body)
	return a, err
}

// poisoned moves a rejected row to outbox_failed and reports it as an event of its execution.
func (p *outboxPass) poisoned(r outboxRow, value M, a answer, reason string) error {
	now := nowMs()
	tx, err := p.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM outbox WHERE rowid=? AND route=? AND body=?)", r.n, r.route, r.body).Scan(&current); err != nil {
		return err
	}
	if !current {
		return tx.Commit()
	}
	var replyKey string
	if a.kind == answerRetry {
		replyKey = outboxReplyKey(value)
		if replyKey != "" {
			reply := M{"error": "Outcome unknown. Check whether the request took effect before repeating it."}
			if _, err := tx.Exec("UPDATE delegation_requests SET response=? WHERE id=? AND response IS NULL", enc(reply), replyKey); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec("INSERT INTO outbox_failed(route,body,status,reason,failed_at) VALUES(?,?,?,?,?)", r.route, r.body, a.status, reason, now); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM outbox WHERE rowid=? AND route=? AND body=?", r.n, r.route, r.body); err != nil {
		return err
	}
	own := false
	// Only the event types are read: a batch that does not decode otherwise still counts by its types.
	batch := typed[struct {
		Events []struct {
			Type string `json:"type"`
		} `json:"events"`
	}](value)
	for _, e := range batch.Events {
		if e.Type == string(contract.FleetEventTypeOutboxFailed) {
			own = true
		}
	}
	if r.execution != "" && !own {
		// ponytail: seq offset 1e12+rowid keeps clear of harness sequences.
		data := contract.OutboxFailed{Route: r.route, Status: int64(a.status), Reason: reason}
		if r.route == contract.RouteReceipts.Path {
			receipt := typed[contract.Receipt](value)
			if receipt.CommandId != "" && receipt.Status.Valid() {
				data.CommandId = &receipt.CommandId
				data.ReceiptStatus = &receipt.Status
				if receipt.ProcessClosed != nil {
					data.Close = processCloseObservation(receipt.ProcessClosed.Data)
				}
			}
		}
		ev := contract.HostEvent{Id: fmt.Sprintf("outbox-failed-%d", r.n), Seq: 1_000_000_000_000 + r.n, Type: string(contract.FleetEventTypeOutboxFailed),
			Timestamp: now, Data: json.RawMessage(enc(data))}
		if err := queueTo(tx, contract.RouteEvents, contract.HostEvents{HostId: p.host, ExecutionId: r.execution, Events: []contract.HostEvent{ev}}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if replyKey != "" {
		wake(p.db, replyKey)
	}
	return nil
}

// spawnOutbox runs delivery on its own goroutines until the process exits: every 100 ms (2 s while every row is held or
// the coordinator cannot take rows) a scan starts the lanes that are not delivering yet, so a new row of an idle lane
// leaves at once while other lanes are still sending.
func spawnOutbox(db *sql.DB, url, token, host string) {
	errtrack.Go("outbox.scan", func() {
		for {
			wait, err := startFlush(db, url, token, host)
			if err == nil {
				errtrack.Go("outbox.flush", func() { logFlush(wait()) })
			} else {
				logFlush(err)
			}
			time.Sleep(100 * time.Millisecond)
			if heldOnly.Load() {
				time.Sleep(1900 * time.Millisecond)
			}
		}
	})
}

func logFlush(err error) {
	if err != nil {
		// The first failed row's route and answer: a row that keeps failing holds executor update drain.
		fmt.Fprintf(os.Stderr, "executor outbox delivery failed; rows retained, retry pending: %v\n", err)
	}
}
