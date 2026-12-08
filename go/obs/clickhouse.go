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
	"net/http"
	"net/url"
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

// Insert writes JSONEachRow rows into table; token makes a retried batch idempotent (insert_deduplication_token).
func (c *ClickHouse) Insert(ctx context.Context, table string, rows []byte, token string) error {
	p := url.Values{}
	if token != "" {
		p.Set("insert_deduplication_token", token)
	}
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
	p := url.Values{}
	for k, v := range params {
		p.Set("param_"+k, v)
	}
	body, err := c.do(ctx, sql+" FORMAT JSONEachRow", p, nil)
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
		return nil, &clickHouseResponseError{statusCode: resp.StatusCode, detail: strings.TrimSpace(string(b[:min(len(b), 300)]))}
	}
	return b, nil
}

type clickHouseResponseError struct {
	statusCode int
	detail     string
}

func (e *clickHouseResponseError) Error() string {
	return fmt.Sprintf("clickhouse: %d %s", e.statusCode, e.detail)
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

// WriterLoss is a process-local snapshot. A zero timestamp means that cause has not occurred.
type WriterLoss struct {
	QueueDropped         int64
	InsertDropped        int64
	LastQueueDropAt      time.Time
	LastInsertFailureAt  time.Time
	LastInsertBatchSize  int64
	LastInsertErrorClass string
	discarded            int64
}

func (l WriterLoss) Dropped() int64 { return l.QueueDropped + l.InsertDropped + l.discarded }

const PayloadStoragePass = "pass.payload-storage"

// PayloadStorageWrite timestamps a coordinator payload-storage root in the local writer.
type PayloadStorageWrite struct {
	TraceID          string
	CompletedUs      int64
	EnqueueUs        int64
	DequeueUs        int64
	DispatchUs       int64
	ReturnUs         int64
	InsertErrorClass string
}

// Writer feeds finished spans to ClickHouse from one goroutine: a full channel or a failed insert drops and counts,
// a request never waits. After Fails failed flushes in a row OnDown runs once; the next good flush runs OnUp with the
// count dropped meanwhile and writes one telemetry.recovered check span.
type Writer struct {
	CH          *ClickHouse
	Every       time.Duration
	Rows, Fails int
	OnDown      func()
	OnUp        func(dropped int64)
	ch          chan *Span
	done        chan struct{}
	notes       chan struct{}
	loss        atomic.Pointer[WriterLoss]
	discarded   atomic.Int64

	insertMu    sync.Mutex
	downDrop    int64
	failed      int
	down        bool
	pendingDown bool
	recovered   int64

	payloadWritesMu sync.Mutex
	payloadWrites   [64]PayloadStorageWrite
	payloadWriteSeq uint64
}

// Dropped is the count of spans dropped since start.
func (w *Writer) Dropped() int64 { return w.Loss().Dropped() }

// Loss returns the cause breakdown and the compatible total from the same snapshot.
func (w *Writer) Loss() WriterLoss {
	var snapshot WriterLoss
	if current := w.loss.Load(); current != nil {
		snapshot = *current
	}
	snapshot.discarded = w.discarded.Load()
	return snapshot
}

// PayloadStorageWrites copies the bounded insert history, oldest first.
func (w *Writer) PayloadStorageWrites() []PayloadStorageWrite {
	w.payloadWritesMu.Lock()
	defer w.payloadWritesMu.Unlock()
	n := min(w.payloadWriteSeq, uint64(len(w.payloadWrites)))
	out := make([]PayloadStorageWrite, 0, n)
	for i := w.payloadWriteSeq - n; i < w.payloadWriteSeq; i++ {
		out = append(out, w.payloadWrites[i%uint64(len(w.payloadWrites))])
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
func (w *Writer) Discard(n int) { w.discarded.Add(int64(n)) }

// Add queues a span; never blocks.
func (w *Writer) Add(s *Span) {
	if s.Name == PayloadStoragePass && s.Kind == KindPass && s.Service == "coordinator" && s.ParentSpanID == "" {
		s.writerEnqueueUs = time.Now().UnixMicro()
	}
	select {
	case w.ch <- s:
	default:
		w.recordLoss(1, "")
	}
}

func markWriterDequeue(s *Span) *Span {
	if s.writerEnqueueUs != 0 {
		s.writerDequeueUs = time.Now().UnixMicro()
	}
	return s
}

// Publish the count and event metadata together without making producers wait for the writer or any I/O.
func (w *Writer) recordLoss(n int64, errorClass string) {
	next := new(WriterLoss)
	for {
		previous := w.loss.Load()
		if previous != nil {
			*next = *previous
		}
		at := time.Now().UTC()
		if errorClass == "" {
			next.QueueDropped += n
			next.LastQueueDropAt = at
		} else {
			next.InsertDropped += n
			next.LastInsertFailureAt = at
			next.LastInsertBatchSize = n
			next.LastInsertErrorClass = errorClass
		}
		if w.loss.CompareAndSwap(previous, next) {
			return
		}
	}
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
	w.ch, w.done, w.notes = make(chan *Span, 10*w.Rows), make(chan struct{}), make(chan struct{}, 1)
	go func() { // OnDown and OnUp in order, off the writer goroutine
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
	go func() {
		defer close(w.done)
		t := time.NewTicker(w.Every)
		defer t.Stop()
		var batch []*Span
		for {
			select {
			case <-ctx.Done():
				// Shutdown: the batch and whatever is queued get one last flush.
				for len(w.ch) > 0 && len(batch) < 10*w.Rows {
					batch = append(batch, markWriterDequeue(<-w.ch))
				}
				if len(batch) > 0 {
					w.flush(context.WithoutCancel(ctx), batch)
				}
				return
			case s := <-w.ch:
				if batch = append(batch, markWriterDequeue(s)); len(batch) >= w.Rows {
					w.flush(ctx, batch)
					batch = nil
				}
			case <-t.C:
				if len(batch) > 0 {
					w.flush(ctx, batch)
					batch = nil
				}
			}
		}
	}()
}

func (w *Writer) flush(ctx context.Context, batch []*Span) {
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
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var dispatchUs int64
	if len(payloadRoots) > 0 {
		dispatchUs = time.Now().UnixMicro()
	}
	err := w.CH.Insert(c, "span", b.Bytes(), "")
	if len(payloadRoots) > 0 {
		w.recordPayloadStorageWrites(payloadRoots, dispatchUs, time.Now().UnixMicro(), err)
	}
	w.ObserveInsert(ctx, len(batch), err)
}

// ObserveInsert accounts for both local flushes and host batch inserts in completion order.
func (w *Writer) ObserveInsert(ctx context.Context, count int, err error) {
	w.insertMu.Lock()
	defer w.insertMu.Unlock()
	if err != nil {
		if w.failed == 0 {
			w.downDrop = w.Dropped()
		}
		w.recordLoss(int64(count), insertErrorClass(err))
		if w.failed++; w.failed >= w.Fails && !w.down {
			w.down, w.pendingDown = true, true
			w.wakeInsertProblem()
		}
		return
	}
	w.failed = 0
	if w.down {
		w.down = false
		w.recovered = w.Dropped() - w.downDrop
		_, s := Start(ctx, "telemetry.recovered", KindCheck)
		u := uint64(w.recovered)
		s.Items = &u
		s.End(nil)
		w.wakeInsertProblem()
	}
}

// Retain a threshold crossing until the Problem worker observes it, even after recovery.
func (w *Writer) notifyInsertProblem(notifiedDown bool) bool {
	w.insertMu.Lock()
	down, crossed, recovered := w.down, w.pendingDown, w.recovered
	w.pendingDown = false
	w.insertMu.Unlock()
	if !notifiedDown && (crossed || down) {
		if w.OnDown != nil {
			w.OnDown()
		}
		notifiedDown = true
	}
	if notifiedDown && !down {
		if w.OnUp != nil {
			w.OnUp(recovered)
		}
		notifiedDown = false
	}
	return notifiedDown
}

// One pending wake is enough to reconcile the latest state. Problem writes cannot hold an insert caller.
func (w *Writer) wakeInsertProblem() {
	select {
	case w.notes <- struct{}{}:
	default:
	}
}

func (w *Writer) recordPayloadStorageWrites(roots []*Span, dispatchUs, returnUs int64, err error) {
	var errorClass string
	if err != nil {
		errorClass = insertErrorClass(err)
	}
	w.payloadWritesMu.Lock()
	defer w.payloadWritesMu.Unlock()
	for _, s := range roots {
		w.payloadWrites[w.payloadWriteSeq%uint64(len(w.payloadWrites))] = PayloadStorageWrite{
			TraceID: s.TraceID, CompletedUs: s.begin.Add(time.Duration(s.DurationNs)).UnixMicro(),
			EnqueueUs: s.writerEnqueueUs, DequeueUs: s.writerDequeueUs,
			DispatchUs: dispatchUs, ReturnUs: returnUs, InsertErrorClass: errorClass,
		}
		w.payloadWriteSeq++
	}
}
