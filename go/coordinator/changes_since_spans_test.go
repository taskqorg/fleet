package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// A slow phase shows as its own span; server time outside phase spans is the surrounding handling.
func TestObservePhaseSpan(t *testing.T) {
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	t.Cleanup(func() { obs.SetSink(nil) })
	ctx, root := obs.Start(context.Background(), "root", obs.KindServer)
	if err := observePhase(ctx, "changes_since.read", func(context.Context) error { time.Sleep(60 * time.Millisecond); return nil }); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("fixture")
	if err := observePhase(ctx, "changes_since.head", func(context.Context) error { return boom }); err != boom {
		t.Fatal("phase must return the error unchanged")
	}
	setHTTPSpanAttr(ctx, "fleet.changes_since.mode", "head")
	root.End(nil)
	if len(spans) != 3 {
		t.Fatalf("want 2 phase spans and the root, got %d", len(spans))
	}
	read, head := spans[0], spans[1]
	if read.Name != "changes_since.read" || read.ParentSpanID != root.SpanID || read.Kind != obs.KindInternal ||
		read.Outcome != obs.OK || read.DurationNs < uint64(60*time.Millisecond) {
		t.Fatalf("slow phase span: %+v", read)
	}
	if head.Outcome == obs.OK || root.Attrs["fleet.changes_since.mode"] != "head" || len(root.Attrs) != 1 {
		t.Fatalf("error phase or attrs: %+v %+v", head, root.Attrs)
	}
}

// Head and incremental reads each emit their own phase span, parented to the request's server span.
func TestChangesSinceTraceSpans(t *testing.T) {
	e := openTestCoordinator(t, false)
	member := e.ownerHeaders()
	var spans []*obs.Span
	var mu sync.Mutex
	obs.SetSink(func(s *obs.Span) { mu.Lock(); spans = append(spans, s); mu.Unlock() })
	t.Cleanup(func() { obs.SetSink(nil) })
	handler := obs.Handler(e.app.routes(), spanName)
	call := func(body doc) contract.ChangesSinceReply {
		req := httptest.NewRequest(http.MethodPost, "/api/ops/changes_since", bytes.NewReader(jsonBytes(body)))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range member {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var out contract.ChangesSinceReply
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("changes_since %d: %s", rec.Code, rec.Body)
		}
		return out
	}
	head := call(doc{})
	call(doc{"cursor": head.Cursor})
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []struct{ phase, mode string }{{"changes_since.head", "head"}, {"changes_since.read", "incremental"}} {
		found := false
		for _, p := range spans {
			if p.Name != want.phase {
				continue
			}
			for _, s := range spans {
				if s.SpanID == p.ParentSpanID && s.Kind == obs.KindServer && s.Attrs["fleet.changes_since.mode"] == want.mode {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("no %s span under a server span with mode %s", want.phase, want.mode)
		}
	}
}
