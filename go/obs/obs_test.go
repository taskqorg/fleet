package obs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestTraceparentRoundTrip(t *testing.T) {
	ctx, s := Start(context.Background(), "x", KindInternal)
	tr, sp, ok := ParseTraceparent(Traceparent(ctx))
	if !ok || tr != s.TraceID || sp != s.SpanID {
		t.Fatal(Traceparent(ctx))
	}
	for _, bad := range []string{"", "00-" + fmt.Sprintf("%032d", 0) + "-0000000000000001-01", "01-abc", "00-ABCDEF00000000000000000000000000-0000000000000001-01"} {
		if _, _, ok := ParseTraceparent(bad); ok {
			t.Fatal(bad)
		}
	}
	child, c := Start(WithRemote(context.Background(), Traceparent(ctx)), "y", KindServer)
	if c.TraceID != s.TraceID || c.ParentSpanID != s.SpanID || From(child) != c {
		t.Fatal("remote parent")
	}
}

func TestHTTPOutcome(t *testing.T) {
	for _, c := range []struct {
		status  int
		refused bool
		outcome string
		class   string
	}{{200, false, OK, ""}, {302, false, OK, ""}, {400, false, Refused, ""}, {401, false, Refused, ""}, {403, true, Refused, ""}, {403, false, Error, "http_4xx"},
		{409, true, Refused, ""}, {404, false, Refused, ""}, {429, false, Refused, ""}, {500, false, Error, "http_5xx"}} {
		if o, k := HTTPOutcome(c.status, c.refused); o != c.outcome || k != c.class {
			t.Fatal(c.status, o, k)
		}
	}
}

func TestSetAllowList(t *testing.T) {
	_, s := Start(context.Background(), "x", KindInternal)
	s.Set("http.route", "GET /a")
	s.Set("prompt", "secret text")
	s.Set("task.text", "x")
	s.Set("fleet.long", string(make([]byte, 1000)))
	if s.Attrs["prompt"] != "" || s.Attrs["missing.attrs"] != "2" || len(s.Attrs["fleet.long"]) != AttrMaxBytes || s.Attrs["http.route"] != "GET /a" {
		t.Fatal(s.Attrs)
	}
}

func TestWriterDropsWhenFull(t *testing.T) {
	// A full queue must turn away spans without reporting an insert failure.
	w := &Writer{ch: make(chan *Span, 1)}
	w.Add(&Span{})
	before := time.Now()
	w.Add(&Span{})
	w.Add(&Span{})
	loss := w.Loss()
	if loss.QueueDropped != 2 || loss.InsertDropped != 0 || !loss.LastInsertFailureAt.IsZero() ||
		loss.LastQueueDropAt.Before(before) || loss.LastQueueDropAt.After(time.Now()) || w.Dropped() != 2 {
		t.Fatalf("full queue: %+v", loss)
	}
	// A failed flush adds the whole batch to the same total and keeps the earlier queue evidence.
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invented private diagnostic text", http.StatusServiceUnavailable)
	}))
	defer ch.Close()
	w.CH, w.Fails = &ClickHouse{URL: ch.URL}, 3
	before = time.Now()
	w.flush(context.Background(), []*Span{{}, {}, {}})
	w.Discard(1)
	updated := w.Loss()
	if updated.QueueDropped != 2 || !updated.LastQueueDropAt.Equal(loss.LastQueueDropAt) ||
		updated.InsertDropped != 3 || updated.LastInsertBatchSize != 3 || updated.LastInsertErrorClass != "http_5xx" ||
		updated.LastInsertFailureAt.Before(before) || updated.LastInsertFailureAt.After(time.Now()) ||
		updated.Dropped() != 6 || w.Dropped() != 6 {
		t.Fatalf("failed insert and disabled discard: %+v", updated)
	}
}

// ClickHouse stopped: requests through Handler still succeed, the drop counter rises, OnDown runs, and recovery writes
// one telemetry.recovered span and runs OnUp.
func TestWriterDownAndUp(t *testing.T) {
	var mu sync.Mutex
	up := false
	var got []Span
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !up {
			http.Error(w, "down", 503)
			return
		}
		dec := json.NewDecoder(r.Body)
		for dec.More() {
			var s Span
			dec.Decode(&s)
			got = append(got, s)
		}
	}))
	defer ch.Close()
	down, recovered := make(chan bool, 1), make(chan int64, 1)
	w := &Writer{CH: &ClickHouse{URL: ch.URL}, Every: 5 * time.Millisecond, Rows: 1000, OnDown: func() { down <- true }, OnUp: func(n int64) { recovered <- n }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Run(ctx)
	SetSink(w.Add)
	defer SetSink(nil)
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }), func(*http.Request) string { return "GET /x" })
	srv := httptest.NewServer(h)
	defer srv.Close()
	for i := 0; i < 100; i++ {
		r, err := http.Get(srv.URL)
		if err != nil || r.StatusCode != 200 {
			t.Fatal(err)
		}
		r.Body.Close()
		if i%30 == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	select {
	case <-down:
	case <-time.After(2 * time.Second):
		t.Fatal("no OnDown")
	}
	time.Sleep(20 * time.Millisecond)
	if w.Dropped() < 100 {
		t.Fatal("dropped", w.Dropped())
	}
	mu.Lock()
	up = true
	mu.Unlock()
	_, s := Start(context.Background(), "after", KindInternal)
	s.End(nil)
	select {
	case n := <-recovered:
		if n < 100 {
			t.Fatal("recovered count", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no OnUp")
	}
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	names := map[string]int{}
	for _, s := range got {
		names[s.Name]++
	}
	if names["telemetry.recovered"] != 1 || names["after"] != 1 {
		t.Fatal(names)
	}
}

// Requirement: fleet-telemetry.md §1 "Client disconnect is cancelled", whatever status the handler wrote after it.
// Risk: 2026-11-25 a coordinator restart's reconnects aborted definition_list calls; their 500s raised a false error-spike.
func TestHandlerClientGoneIsCancelled(t *testing.T) {
	var got *Span
	SetSink(func(s *Span) { got = s })
	defer SetSink(nil)
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }), func(*http.Request) string { return "POST /x" })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/x", nil).WithContext(ctx))
	if got == nil || got.Outcome != Cancelled {
		t.Fatalf("span after client left = %+v, want outcome %q", got, Cancelled)
	}
}

type wrapped struct{ http.ResponseWriter }

func (w wrapped) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Requirement: a refusal is recorded as a refusal also when a writer wraps the Recorder (the operations' Server-Timing
// writer). Risk: every refused operation counts as an error in telemetry.
func TestMarkRefusedThroughWrapper(t *testing.T) {
	r := &Recorder{ResponseWriter: httptest.NewRecorder()}
	MarkRefused(wrapped{r})
	if !r.refused {
		t.Fatal("MarkRefused did not reach the Recorder under a wrapper")
	}
}

func TestWriterReportsOutageThatRecoveredBeforeNotification(t *testing.T) {
	var transitions []string
	w := &Writer{Fails: 3, OnDown: func() { transitions = append(transitions, "down") },
		OnUp: func(n int64) { transitions = append(transitions, fmt.Sprintf("up:%d", n)) }}
	ctx := context.Background()
	for range 3 {
		w.ObserveInsert(ctx, 2, fmt.Errorf("fixture outage"))
	}
	w.ObserveInsert(ctx, 1, nil)
	if stillDown := w.notifyInsertProblem(false); stillDown || fmt.Sprint(transitions) != "[down up:6]" {
		t.Fatalf("notifications = %v, down = %v", transitions, stillDown)
	}
	transitions = nil
	for range 3 {
		w.ObserveInsert(ctx, 1, fmt.Errorf("first outage"))
	}
	notifiedDown := w.notifyInsertProblem(false)
	w.ObserveInsert(ctx, 1, nil)
	for range 3 {
		w.ObserveInsert(ctx, 4, fmt.Errorf("second outage"))
	}
	w.ObserveInsert(ctx, 1, nil)
	if stillDown := w.notifyInsertProblem(notifiedDown); stillDown || fmt.Sprint(transitions) != "[down up:3 down up:12]" {
		t.Fatalf("notifications = %v, down = %v", transitions, stillDown)
	}
}
