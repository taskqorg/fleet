package obs

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ClickHouse is the HTTP interface of the span store (default port 8123; PDS18 publishes it on 127.0.0.1:9480).
type ClickHouse struct {
	URL, Database, User, Password string
	Client                        *http.Client
}

//go:embed schema.sql
var schemaSQL string

// Migrate applies the span schema: idempotent statements separated by ";" at a line end; "--" lines are comments.
func (c *ClickHouse) Migrate(ctx context.Context) error {
	var b strings.Builder
	for _, l := range strings.Split(schemaSQL, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			b.WriteString(l + "\n")
		}
	}
	for _, st := range strings.Split(b.String(), ";\n") {
		if st = strings.TrimSpace(st); st != "" {
			if _, err := c.do(ctx, st, nil, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// Insert writes JSONEachRow rows into table in one synchronous insert (the server's default is asynchronous since
// 26.2); token makes a retried batch idempotent (insert_deduplication_token).
func (c *ClickHouse) Insert(ctx context.Context, table string, rows []byte, token string) error {
	p := url.Values{"async_insert": {"0"}, "insert_deduplication_token": {token}}
	_, err := c.do(ctx, "INSERT INTO "+table+" FORMAT JSONEachRow", p, rows)
	return err
}

// Exec runs a statement without rows (a lightweight DELETE) with {name:Type} parameters.
func (c *ClickHouse) Exec(ctx context.Context, sql string, params map[string]string) error {
	p := url.Values{}
	for k, v := range params {
		p.Set("param_"+k, v)
	}
	_, err := c.do(ctx, sql, p, nil)
	return err
}

// Query runs a SELECT with {name:Type} parameters and decodes its JSONEachRow rows into out (a pointer to a slice).
func (c *ClickHouse) Query(ctx context.Context, sql string, params map[string]string, out any) error {
	return c.QueryWith(ctx, sql, params, nil, out)
}

// QueryWith is Query under ClickHouse settings of this one statement (limits of a free question).
func (c *ClickHouse) QueryWith(ctx context.Context, sql string, params, settings map[string]string, out any) error {
	body, err := c.queryBody(ctx, sql, params, settings)
	if err != nil {
		return err
	}
	var lines []json.RawMessage
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 1<<20), 1<<26)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) > 0 {
			lines = append(lines, append(json.RawMessage(nil), sc.Bytes()...))
		}
	}
	js, _ := json.Marshal(lines)
	return json.Unmarshal(js, out)
}

// QueryObservedRows decodes each JSONEachRow line directly into the result and traces exchange and decode separately.
func QueryObservedRows[T any](ctx context.Context, c *ClickHouse, sql string, params map[string]string) ([]T, error) {
	var exchange *Span
	exchangeCtx := ctx
	if From(ctx) != nil {
		exchangeCtx, exchange = Start(ctx, "clickhouse.query.exchange", KindInternal)
	}
	body, err := c.queryBody(exchangeCtx, sql, params, nil)
	exchange.End(err)
	if err != nil {
		return nil, err
	}
	var decode *Span
	if From(ctx) != nil {
		_, decode = Start(ctx, "clickhouse.query.decode", KindInternal)
	}
	var rows []T
	for line := range bytes.SplitSeq(body, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row T
		if err := json.Unmarshal(line, &row); err != nil {
			decode.End(err)
			return nil, err
		}
		rows = append(rows, row)
	}
	decode.End(nil)
	return rows, nil
}

func (c *ClickHouse) queryBody(ctx context.Context, sql string, params, settings map[string]string) ([]byte, error) {
	p := url.Values{}
	for k, v := range settings {
		p.Set(k, v)
	}
	for k, v := range params {
		p.Set("param_"+k, v)
	}
	return c.do(ctx, sql+" FORMAT JSONEachRow", p, nil)
}

func (c *ClickHouse) do(ctx context.Context, query string, p url.Values, body []byte) ([]byte, error) {
	if c == nil || c.URL == "" {
		return nil, errors.New("clickhouse: no url")
	}
	if p == nil {
		p = url.Values{}
	}
	p.Set("output_format_json_quote_64bit_integers", "0")
	if c.Database != "" {
		p.Set("database", c.Database)
	}
	var rd io.Reader
	if body != nil {
		p.Set("query", query)
		rd = bytes.NewReader(body)
	} else {
		rd = strings.NewReader(query)
	}
	r, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.URL, "/")+"/?"+p.Encode(), rd)
	if err != nil {
		return nil, err
	}
	if c.User != "" {
		r.Header.Set("X-ClickHouse-User", c.User)
		r.Header.Set("X-ClickHouse-Key", c.Password)
	}
	cl := c.Client
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cl.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		code, _ := strconv.Atoi(resp.Header.Get("X-ClickHouse-Exception-Code"))
		return nil, &clickHouseResponseError{statusCode: resp.StatusCode, code: code, detail: strings.TrimSpace(string(b[:min(len(b), 300)]))}
	}
	return b, nil
}

// limitCodes: the exceptions ClickHouse gives when a statement runs into a limit set on it.
var limitCodes = map[int]string{158: "rows read", 159: "time", 241: "memory", 307: "bytes read", 396: "rows or bytes"}

// LimitHit names the limit that stopped a statement, "" for any other error.
func LimitHit(err error) string {
	var response *clickHouseResponseError
	if errors.As(err, &response) {
		return limitCodes[response.code]
	}
	return ""
}

type clickHouseResponseError struct {
	statusCode int
	code       int // ClickHouse's exception code, 0 when the answer names none
	detail     string
}

func (e *clickHouseResponseError) Error() string {
	return fmt.Sprintf("clickhouse: %d %s", e.statusCode, e.detail)
}

// rowErrorCodes: the exceptions an INSERT gives for the content of a row (ErrorCodes.cpp, 26.8). Every other failure
// says nothing about the rows, whatever its HTTP status: the same rows go again.
var rowErrorCodes = map[int]bool{
	6: true, 25: true, 26: true, 27: true, // CANNOT_PARSE_TEXT, _ESCAPE_SEQUENCE, _QUOTED_STRING, _INPUT_ASSERTION_FAILED
	38: true, 41: true, 72: true, // CANNOT_PARSE_DATE, _DATETIME, _NUMBER
	117: true, 131: true, // INCORRECT_DATA, TOO_LARGE_STRING_SIZE
	321: true, 349: true, 691: true, // VALUE_IS_OUT_OF_RANGE_OF_DATA_TYPE, CANNOT_INSERT_NULL_IN_ORDINARY_COLUMN, UNKNOWN_ELEMENT_OF_ENUM
}

func isRowError(err error) bool {
	var response *clickHouseResponseError
	return errors.As(err, &response) && rowErrorCodes[response.code]
}

func insertErrorClass(err error) string {
	var response *clickHouseResponseError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &response):
		switch response.statusCode / 100 {
		case 4:
			return "http_4xx"
		case 5:
			return "http_5xx"
		default:
			return "http_other"
		}
	default:
		return Classify(err)
	}
}

// WriterLoss counts spans that will never reach ClickHouse, by cause; the store keeps the counts over restarts. The
// LastInsert fields describe the latest failed insert since the process started, which loses nothing. A zero time: never.
type WriterLoss struct {
	QueueDropped, BoundDropped, SetAside int64
	LastAt                               time.Time // of any loss
	LastQueueDropAt                      time.Time
	LastInsertFailureAt                  time.Time
	LastInsertBatchSize                  int64
	LastInsertErrorClass                 string
	discarded                            int64
}

func (l WriterLoss) Dropped() int64 {
	return l.QueueDropped + l.BoundDropped + l.SetAside + l.discarded
}

const PayloadStoragePass = "pass.payload-storage"

// PayloadStorageWrite timestamps a coordinator payload-storage root in the local writer; dispatch and return are those
// of the latest insert that carried it.
type PayloadStorageWrite struct {
	TraceID          string
	CompletedUs      int64
	EnqueueUs        int64
	DequeueUs        int64
	DispatchUs       int64
	ReturnUs         int64
	InsertErrorClass string
	seq              int64
	settled          bool
}

// ErrSending: a saved group whose insert is not confirmed holds rows that nothing may change yet.
var ErrSending = errors.New("telemetry store: a group is still being sent")

var errStoreClosed = errors.New("telemetry store: not open in this process")

// Writer brings finished spans to ClickHouse through a store on disk. Add puts them in memory and never waits; one
// goroutine moves them to the store, another sends from it, so a hanging insert holds up neither. After Fails failed
// attempts in a row OnDown runs once; the next stored group runs OnUp and writes one telemetry.recovered check span with
// the count lost meanwhile. OnUp also runs for the first stored group of a process: the one before may have ended down.
type Writer struct {
	CH          *ClickHouse
	Path        string      // the store's file
	DiskLow     func() bool // free space of the store's disk is below its floor
	Every       time.Duration
	Rows, Fails int
	OnDown      func()
	OnUp        func(lost int64)

	ch       chan *Span
	done     chan struct{}
	notes    chan struct{}
	wake     chan struct{}
	opened   chan struct{}
	store    atomic.Pointer[spool]
	sendMu   sync.Mutex // held for one attempt, from reading its group to settling it
	maxBytes int64
	retry    time.Duration // the first pause after a failure; it doubles up to 30 times this

	queueDropped, queueDropAt atomic.Int64 // drops at the full channel; time in Unix ms
	queueSaved                int64        // of those, counted in the store (writer goroutine)
	discarded                 atomic.Int64

	mu         sync.Mutex
	loss       WriterLoss
	downDrop   int64
	failed     int
	down, up   bool // up: a group was stored since the process started
	closeStale bool
	recoveries []int64
	blockedAt  time.Time // the store takes no writes since then
	blocked    error

	payloadWritesMu sync.Mutex
	payloadWrites   [64]PayloadStorageWrite
	payloadWriteSeq uint64
}

// Dropped is the count of spans lost, over restarts.
func (w *Writer) Dropped() int64 { return w.Loss().Dropped() }

// Loss is the present count of lost spans by cause.
func (w *Writer) Loss() WriterLoss {
	w.mu.Lock()
	l := w.loss
	w.mu.Unlock()
	l.QueueDropped, l.discarded = w.queueDropped.Load(), w.discarded.Load()
	if at := w.queueDropAt.Load(); at > 0 {
		l.LastQueueDropAt = time.UnixMilli(at)
	}
	if l.LastQueueDropAt.After(l.LastAt) {
		l.LastAt = l.LastQueueDropAt
	}
	return l
}

// Waiting is what the store holds for ClickHouse; an error when this process does not hold the store.
func (w *Writer) Waiting() (Waiting, error) {
	s := w.store.Load()
	w.mu.Lock()
	at, blocked := w.blockedAt, w.blocked
	w.mu.Unlock()
	if s == nil {
		return Waiting{}, errors.Join(errStoreClosed, blocked)
	}
	out, err := s.waiting()
	if out.Blocked = blocked; blocked != nil && (out.Oldest.IsZero() || at.Before(out.Oldest)) {
		out.Oldest = at
	}
	return out, err
}

// wrote notes the outcome of a write to the store. Spans that could not be written wait in memory or on their host.
func (w *Writer) wrote(err error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.blocked = err; err == nil {
		w.blockedAt = time.Time{}
	} else if w.blockedAt.IsZero() {
		w.blockedAt = time.Now()
	}
	return err
}

// AddBatch stores a host's rows under its key before it returns; a key stored before is accepted and changes nothing.
func (w *Writer) AddBatch(key string, rows int, body []byte) error {
	s := w.store.Load()
	if s == nil {
		return errStoreClosed
	}
	_, err := s.add(key, int64(rows), body, 0, 0)
	w.wakeSender()
	return w.wrote(err)
}

// Remove deletes the rows of executions from the store. ErrSending: a group sent before may still hold some, so a
// delete in ClickHouse would miss them; the caller comes again later.
func (w *Writer) Remove(ctx context.Context, executions []string) error {
	s := w.store.Load()
	if s == nil {
		return errStoreClosed
	}
	ids := map[string]bool{}
	for _, id := range executions {
		ids[id] = true
	}
	w.sendMu.Lock() // the attempt under way settles first, and no group forms meanwhile
	defer w.sendMu.Unlock()
	if saved, err := s.hasPart(); err != nil {
		return err
	} else if saved {
		return ErrSending
	}
	return s.remove(ctx, ids)
}

// PayloadStorageWrites copies the bounded insert history, oldest first, without the roots no insert carried yet.
func (w *Writer) PayloadStorageWrites() []PayloadStorageWrite {
	w.payloadWritesMu.Lock()
	defer w.payloadWritesMu.Unlock()
	n := min(w.payloadWriteSeq, uint64(len(w.payloadWrites)))
	out := make([]PayloadStorageWrite, 0, n)
	for i := w.payloadWriteSeq - n; i < w.payloadWriteSeq; i++ {
		if p := w.payloadWrites[i%uint64(len(w.payloadWrites))]; p.DispatchUs != 0 {
			out = append(out, p)
		}
	}
	return out
}

// Wait blocks until the writer stopped after its ctx ended (its last flush done), at most d.
func (w *Writer) Wait(d time.Duration) {
	if w.done == nil {
		return
	}
	select {
	case <-w.done:
	case <-time.After(d):
	}
}

// Discard counts n spans dropped without a store (telemetry off).
func (w *Writer) Discard(n int) {
	w.discarded.Add(int64(n))
	w.mu.Lock()
	w.loss.LastAt = time.Now()
	w.mu.Unlock()
}

// Add queues a span; never blocks.
func (w *Writer) Add(s *Span) {
	if s.Name == PayloadStoragePass && s.Kind == KindPass && s.Service == "coordinator" && s.ParentSpanID == "" {
		s.writerEnqueueUs = time.Now().UnixMicro()
	}
	select {
	case w.ch <- s:
	default:
		w.queueDropped.Add(1)
		w.queueDropAt.Store(time.Now().UnixMilli())
	}
}

func markWriterDequeue(s *Span) *Span {
	if s.writerEnqueueUs != 0 {
		s.writerDequeueUs = time.Now().UnixMicro()
	}
	return s
}

// Run starts the writer; it stops when ctx ends.
func (w *Writer) Run(ctx context.Context) {
	if w.Every == 0 {
		w.Every = time.Second
	}
	if w.Rows == 0 {
		w.Rows = 1000
	}
	if w.Fails == 0 {
		w.Fails = 3
	}
	if w.maxBytes == 0 {
		w.maxBytes = spoolMaxBytes
	}
	if w.retry == 0 {
		w.retry = time.Second
	}
	w.ch, w.done = make(chan *Span, 10*w.Rows), make(chan struct{})
	w.notes, w.wake, w.opened = make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	go func() { // OnDown and OnUp in order, off the sender goroutine
		notifiedDown := false
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-w.notes:
			}
			notifiedDown = w.notifyInsertProblem(notifiedDown)
		}
	}()
	var both sync.WaitGroup
	both.Go(func() { w.write(ctx) })
	both.Go(func() { w.send(ctx) })
	go func() {
		both.Wait()
		if s := w.store.Load(); s != nil {
			s.db.Close()
		}
		close(w.done)
	}()
}

// write moves spans from the channel to the store. A batch the store refuses stays here and is tried again; the channel
// fills behind it, then drops and counts.
func (w *Writer) write(ctx context.Context) {
	t := time.NewTicker(w.Every)
	defer t.Stop()
	var batch []*Span
	said := ""
	try := func(f func() error) bool {
		err := f()
		if err != nil && err.Error() != said {
			said = err.Error()
			log.Printf("telemetry store: %v", err)
		}
		return err == nil
	}
	flush := func() {
		if w.store.Load() == nil && !try(func() error { return w.wrote(w.open()) }) {
			return
		}
		if len(batch) > 0 && try(func() error { return w.wrote(w.save(batch)) }) {
			batch = nil
		}
	}
	for {
		in := w.ch
		if len(batch) >= w.Rows {
			in = nil
		}
		select {
		case <-ctx.Done():
			for len(w.ch) > 0 {
				batch = append(batch, markWriterDequeue(<-w.ch))
			}
			if flush(); len(batch) > 0 {
				log.Printf("telemetry store: %d spans lost at the stop", len(batch))
			}
			return
		case s := <-in:
			if batch = append(batch, markWriterDequeue(s)); len(batch) >= w.Rows {
				flush()
			}
		case <-t.C:
			if flush(); w.store.Load() != nil {
				try(w.enforce)
			}
		}
	}
}

// open takes the store when no other process holds it.
func (w *Writer) open() error {
	s, err := openSpool(w.Path)
	if err != nil {
		return err
	}
	n, last, err := s.lost()
	if err != nil {
		s.db.Close()
		return err
	}
	w.queueSaved = n[lostQueue]
	w.queueDropped.Add(n[lostQueue])
	w.queueDropAt.CompareAndSwap(0, last[lostQueue])
	w.mu.Lock()
	w.loss.BoundDropped, w.loss.SetAside = n[lostBound], n[lostAside]
	if at := max(last[lostBound], last[lostAside]); at > 0 {
		w.loss.LastAt = time.UnixMilli(at)
	}
	w.mu.Unlock()
	w.store.Store(s)
	close(w.opened)
	return nil
}

func (w *Writer) save(batch []*Span) error {
	var b bytes.Buffer
	var payloadRoots []*Span
	for _, s := range batch {
		js, _ := json.Marshal(s)
		b.Write(js)
		b.WriteByte('\n')
		if s.writerEnqueueUs != 0 {
			payloadRoots = append(payloadRoots, s)
		}
	}
	if len(payloadRoots) > 0 { // the sender records its insert only after the roots are listed
		w.payloadWritesMu.Lock()
		defer w.payloadWritesMu.Unlock()
	}
	dropped := w.queueDropped.Load()
	seq, err := w.store.Load().add("", int64(len(batch)), b.Bytes(), dropped-w.queueSaved, w.queueDropAt.Load())
	if err != nil {
		return err
	}
	w.queueSaved = dropped
	for _, s := range payloadRoots {
		w.payloadWrites[w.payloadWriteSeq%uint64(len(w.payloadWrites))] = PayloadStorageWrite{
			TraceID: s.TraceID, CompletedUs: s.begin.Add(time.Duration(s.DurationNs)).UnixMicro(),
			EnqueueUs: s.writerEnqueueUs, DequeueUs: s.writerDequeueUs, seq: seq,
		}
		w.payloadWriteSeq++
	}
	w.wakeSender()
	return nil
}

// enforce removes the oldest waiting rows while the store is at a bound. Free disk space counts only while sending fails:
// otherwise the rows leave by themselves, and the space is somebody else's. It works for one tick at most, so the channel
// drains in between.
func (w *Writer) enforce() error {
	s := w.store.Load()
	for end := time.Now().Add(w.Every); ; {
		used, free, err := s.size()
		if err != nil {
			return err
		}
		w.mu.Lock()
		down := w.down
		w.mu.Unlock()
		if used <= w.maxBytes && !(down && w.DiskLow != nil && w.DiskLow()) {
			if free > spoolVacuumStep {
				return s.release()
			}
			return nil
		}
		if free > 0 { // the space of rows already gone comes first
			if err := s.release(); err != nil || time.Now().After(end) {
				return err
			}
			continue
		}
		lost, err := s.evict()
		if lost > 0 {
			w.mu.Lock()
			w.loss.BoundDropped, w.loss.LastAt = w.loss.BoundDropped+lost, time.Now()
			w.mu.Unlock()
		}
		if err != nil || lost == 0 || time.Now().After(end) {
			return err
		}
	}
}

func (w *Writer) wakeSender() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// send inserts what the store holds, oldest first, one group at a time.
func (w *Writer) send(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-w.opened:
	}
	migrated, delay := false, time.Duration(0)
	for ctx.Err() == nil {
		if !migrated {
			err := w.CH.Migrate(ctx)
			if migrated = err == nil; err != nil {
				w.observe(ctx, 0, err)
			}
		}
		more, ok := false, false
		if migrated {
			more, ok = w.sendOne(ctx)
		}
		var pause <-chan time.Time
		switch {
		case !ok:
			delay = min(max(2*delay, w.retry), 30*w.retry)
			pause = time.After(delay/2 + rand.N(delay/2)) // half of it random: jitter
		case more:
			delay = 0
			continue
		default:
			delay = 0
		}
		wake := w.wake
		if pause != nil {
			wake = nil
		}
		select {
		case <-ctx.Done():
		case <-pause:
		case <-wake:
		}
	}
}

// sendOne makes one attempt. No transaction is open during the insert; ok false: the same group goes again after a pause.
func (w *Writer) sendOne(ctx context.Context) (more, ok bool) {
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	s := w.store.Load()
	p, err := s.next(int64(10 * w.Rows))
	if err != nil {
		w.observe(ctx, 0, err) // a damaged file stops the sending like ClickHouse does
		return false, false
	}
	if p == nil {
		return false, true
	}
	dispatchUs := time.Now().UnixMicro()
	err = w.CH.Insert(ctx, "span", p.body, p.id)
	if ctx.Err() != nil {
		return false, false // stopping: the group stays saved and goes again after the start
	}
	w.recordPayloadStorageWrites(p.until, dispatchUs, time.Now().UnixMicro(), err)
	refused := isRowError(err)
	if refused {
		w.noteFailure(p.rows, err)
		err = s.refused(p, err)
	} else if err == nil {
		err = s.sent(p) // if this fails the stored group goes again; its id makes the repeat harmless
	}
	if err != nil {
		w.observe(ctx, p.rows, err)
		return false, false
	}
	if !refused {
		w.observe(ctx, p.rows, nil)
	} else if p.rows == 1 {
		w.mu.Lock()
		w.loss.SetAside, w.loss.LastAt = w.loss.SetAside+1, time.Now()
		w.mu.Unlock()
	}
	return true, true
}

func (w *Writer) noteFailure(rows int64, err error) {
	log.Printf("telemetry: %d spans did not reach ClickHouse: %v", rows, err)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loss.LastInsertFailureAt, w.loss.LastInsertBatchSize, w.loss.LastInsertErrorClass = time.Now().UTC(), rows, insertErrorClass(err)
}

// observe follows the outcome of the attempts in order: the failures in a row, the outage and its end.
func (w *Writer) observe(ctx context.Context, rows int64, err error) {
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		w.noteFailure(rows, err)
	}
	dropped := w.Dropped()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		if w.failed == 0 {
			w.downDrop = dropped
		}
		if w.failed++; w.failed >= w.Fails && !w.down {
			w.down = true
			w.wakeInsertProblem()
		}
		return
	}
	w.failed = 0
	if w.down {
		w.down = false
		lost := dropped - w.downDrop
		w.recoveries = append(w.recoveries, lost)
		_, s := Start(ctx, "telemetry.recovered", KindCheck)
		u := uint64(lost)
		s.Items = &u
		s.End(nil)
		w.wakeInsertProblem()
	} else if !w.up {
		w.closeStale = true
		w.wakeInsertProblem()
	}
	w.up = true
}

// Report recovered outages in order, even when the Problem worker was busy.
func (w *Writer) notifyInsertProblem(notifiedDown bool) bool {
	w.mu.Lock()
	down, recoveries, closeStale := w.down, w.recoveries, w.closeStale
	w.recoveries, w.closeStale = nil, false
	w.mu.Unlock()
	if closeStale && w.OnUp != nil {
		w.OnUp(0)
	}
	for _, lost := range recoveries {
		if !notifiedDown && w.OnDown != nil {
			w.OnDown()
		}
		if w.OnUp != nil {
			w.OnUp(lost)
		}
		notifiedDown = false
	}
	if down && !notifiedDown && w.OnDown != nil {
		w.OnDown()
	}
	return down
}

// One pending wake is enough to reconcile the latest state. Problem writes cannot hold an insert caller.
func (w *Writer) wakeInsertProblem() {
	select {
	case w.notes <- struct{}{}:
	default:
	}
}

// recordPayloadStorageWrites puts the outcome of an insert on the roots of the batches up to seq until.
func (w *Writer) recordPayloadStorageWrites(until, dispatchUs, returnUs int64, err error) {
	var errorClass string
	if err != nil {
		errorClass = insertErrorClass(err)
	}
	w.payloadWritesMu.Lock()
	defer w.payloadWritesMu.Unlock()
	for i := range w.payloadWrites {
		if p := &w.payloadWrites[i]; p.TraceID != "" && p.seq <= until && !p.settled {
			p.DispatchUs, p.ReturnUs, p.InsertErrorClass, p.settled = dispatchUs, returnUs, errorClass, err == nil
		}
	}
}
