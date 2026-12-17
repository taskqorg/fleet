package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: an operation answers its marked phases in Server-Timing (names and milliseconds only), so a slow read
// on the deployed site is broken down from curl or the browser. Risk: the header goes missing, or a phase is unmarked.
func TestServerTimingPhases(t *testing.T) {
	e := openTestCoordinator(t, false)
	req, _ := http.NewRequestWithContext(e.ctx, "POST", e.server.URL+"/api/ops/access_status", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.ownerHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("access_status %d", resp.StatusCode)
	}
	st := resp.Header.Get("Server-Timing")
	for _, want := range []string{"profiles;dur=", "readings;dur=", "subscriptions;dur=", "lastcalls;dur=", "connections;dur=", "total;dur="} {
		if !strings.Contains(st, want) {
			t.Fatalf("Server-Timing %q lacks %s", st, want)
		}
	}
}

// Requirement (T-FLT-1180): a paginated, scoped history_view call answers its stages in Server-Timing and records them
// as spans of the request's one trace, without filters, ids or values, so telemetry_trace attributes a slow call
// afterwards; the page itself is unchanged. Risk: the stages exist only in the header, the pages split on different
// traces, a span carries request data, or a stage that did not run is reported.
func TestHistoryViewStagesOnRequestTrace(t *testing.T) {
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	t.Cleanup(func() { obs.SetSink(nil) })
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	now := time.Now().UTC()
	exec(`INSERT INTO session (id, created_at, updated_at) VALUES ('ht-s', $1, $1)`, now)
	exec(`INSERT INTO execution (id, kind, state, session_id, harness, started_at, data, observation, config_ref)
	 VALUES ('ht-run', 'agent_run', 'running', 'ht-s', 'codex', $1, '{}', 'confirmed', '{}')`, now)
	exec(`UPDATE execution SET state = 'failed', ended_at = $1 WHERE id = 'ht-run'`, now.Add(time.Second))
	exec(`INSERT INTO question (id, kind, session_id, text, asked_at) VALUES ('ht-q', 'agent_question', 'ht-s', 'probe-text', $1)`, now.Add(2*time.Second))
	exec(`UPDATE question SET state = 'answered', answer = 'probe-answer', answered_by = $1, answered_at = $2 WHERE id = 'ht-q'`, testOwnerEmail, now.Add(3*time.Second))

	handler := obs.Handler(e.app.routes(), spanName) // the production wrapper: one server span per request
	call := func(body doc) (out contract.HistoryViewReply) {
		t.Helper()
		spans = nil
		req := httptest.NewRequest(http.MethodPost, "/api/ops/history_view", bytes.NewReader(jsonBytes(body)))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range e.ownerHeaders() {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("history_view %d: %s", rec.Code, rec.Body)
		}
		return out
	}
	first := call(doc{"sessionId": "ht-s", "limit": 1})
	if len(first.Entries) != 1 || first.NextCursor == nil || first.ScopeTitle == nil {
		t.Fatalf("first page %+v: want one entry, a cursor and the scope title", first)
	}
	firstSpans := spans
	second := call(doc{"sessionId": "ht-s", "limit": 1, "before": *first.NextCursor})
	if len(second.Entries) != 1 || second.Entries[0].Seq >= first.Entries[0].Seq || second.ScopeTitle != nil {
		t.Fatalf("second page %+v after %+v", second, first)
	}

	stages := func(all []*obs.Span) (names []string, trace string) {
		var server *obs.Span
		for _, s := range all {
			if s.Kind == obs.KindServer && strings.Contains(s.Name, "history_view") {
				server = s
			}
		}
		if server == nil {
			t.Fatalf("no server span of the request among %d spans", len(all))
		}
		for _, s := range all {
			if !strings.HasPrefix(s.Name, "history_view.") {
				continue
			}
			if s.TraceID != server.TraceID {
				t.Errorf("span %s on trace %s, request on %s", s.Name, s.TraceID, server.TraceID)
			}
			if s.Outcome != obs.OK {
				t.Errorf("span %s outcome %s", s.Name, s.Outcome)
			}
			for k, v := range s.Attrs {
				t.Errorf("span %s carries %s=%s; stages carry no attributes", s.Name, k, v)
			}
			for _, leak := range []string{"ht-s", "probe-text", "probe-answer"} {
				if strings.Contains(s.Name, leak) {
					t.Errorf("span name %q carries request data", s.Name)
				}
			}
			names = append(names, s.Name)
		}
		return names, server.TraceID
	}
	names, _ := stages(firstSpans)
	for _, want := range []string{"history_view.scope_title", "history_view.page"} {
		if !slices.Contains(names, want) {
			t.Errorf("first page stages %v lack %s", names, want)
		}
	}
	names, _ = stages(spans)
	if !slices.Contains(names, "history_view.page") || slices.Contains(names, "history_view.scope_title") {
		t.Errorf("second page stages %v: want the page query and no scope title", names)
	}
	// The failed run's title is resolved only where the page holds a run: that stage runs here, on the same trace.
	if full := call(doc{"sessionId": "ht-s"}); len(full.Entries) != 3 {
		t.Fatalf("full page %+v, want 3 entries", full)
	}
	if names, _ = stages(spans); !slices.Contains(names, "history_view.run_titles") {
		t.Errorf("full page stages %v lack history_view.run_titles", names)
	}
}

// Requirement: history_view answers its phases in Server-Timing, names and milliseconds only, never the request's
// filters or entries. Risk: a slow History page cannot be broken down, or the header leaks input data.
func TestHistoryViewServerTiming(t *testing.T) {
	e := openTestCoordinator(t, false)
	const secret = "timing-leak-probe"
	body := []byte(`{"taskId":"` + secret + `"}`)
	req, _ := http.NewRequestWithContext(e.ctx, "POST", e.server.URL+"/api/ops/history_view", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range e.ownerHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("history_view %d", resp.StatusCode)
	}
	st := resp.Header.Get("Server-Timing")
	for _, want := range []string{"scope_title;dur=", "page;dur=", "fold;dur=", "total;dur="} {
		if !strings.Contains(st, want) {
			t.Fatalf("Server-Timing %q lacks %s", st, want)
		}
	}
	if strings.Contains(st, secret) {
		t.Fatalf("Server-Timing carries input data: %q", st)
	}
}
