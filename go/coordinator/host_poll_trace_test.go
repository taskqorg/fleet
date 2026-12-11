package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"fleet/obs"
)

type failingFlushWriter struct {
	rec     *httptest.ResponseRecorder
	flushed bool
	err     error
}

func (w *failingFlushWriter) Header() http.Header         { return w.rec.Header() }
func (w *failingFlushWriter) Write(p []byte) (int, error) { return w.rec.Write(p) }
func (w *failingFlushWriter) WriteHeader(code int)        { w.rec.WriteHeader(code) }
func (w *failingFlushWriter) FlushError() error {
	w.flushed = true
	return w.err
}

// Requirement: POST /api/hosts/poll records bounded coordinator stage attribution and
// dispatch-generation join metadata on the existing server span, and pass.dispatch records
// its generation bounds so a timed-out poll joins directly to its waiting stage or pass.
// Risk: repeated 5s poll timeouts stop at the HTTP 499 boundary with no stage or generation proof.
func TestPollStageAndDispatchGenerationTelemetry(t *testing.T) {
	var mu sync.Mutex
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) {
		mu.Lock()
		spans = append(spans, s)
		mu.Unlock()
	})
	t.Cleanup(func() { obs.SetSink(nil) })

	takeSpans := func() []*obs.Span {
		mu.Lock()
		out := append([]*obs.Span(nil), spans...)
		spans = nil
		mu.Unlock()
		return out
	}
	waitPollSpan := func(t *testing.T, wantOutcome string) *obs.Span {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			for i := len(spans) - 1; i >= 0; i-- {
				s := spans[i]
				if s.Kind == obs.KindServer && s.Name == "POST /api/hosts/poll" && s.Outcome == wantOutcome {
					mu.Unlock()
					return s
				}
			}
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("did not observe POST /api/hosts/poll server span with outcome %q", wantOutcome)
		return nil
	}

	t.Run("cancelled in dispatch_wait", func(t *testing.T) {
		env := openTestCoordinator(t, false)
		srv := httptest.NewServer(obs.Handler(env.app.routes(), spanName))
		t.Cleanup(srv.Close)

		secret := env.registerHost(t, "owner-mac")
		env.app.dispatchLoopStarted.Store(true)
		env.app.dispatchMu.Lock()
		env.app.dispatchReqGen = 7
		env.app.dispatchDoneGen = 5
		env.app.dispatchMu.Unlock()
		takeSpans()

		reqCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		body, _ := json.Marshal(doc{"platform": "darwin", "version": "1.0.0"})
		req, err := http.NewRequestWithContext(reqCtx, "POST", srv.URL+"/api/hosts/poll", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Fatalf("expected client timeout while dispatch generation is held, got HTTP %d", resp.StatusCode)
		}

		s := waitPollSpan(t, obs.Cancelled)
		if got := s.Attrs["http.response.status_code"]; got != "499" {
			t.Fatalf("status = %q, want 499 (attrs=%v)", got, s.Attrs)
		}
		if got := s.Attrs["fleet.poll.host_id"]; got != "owner-mac" {
			t.Fatalf("host_id = %q, want owner-mac", got)
		}
		if got := s.Attrs["fleet.poll.wait_mode"]; got != "no_wait" {
			t.Fatalf("wait_mode = %q, want no_wait", got)
		}
		if got := s.Attrs["fleet.poll.wait_ms"]; got != "0" {
			t.Fatalf("wait_ms = %q, want 0", got)
		}
		if got := s.Attrs["fleet.poll.stage"]; got != "dispatch_wait" {
			t.Fatalf("stage = %q, want dispatch_wait (attrs=%v)", got, s.Attrs)
		}
		if got := s.Attrs["fleet.poll.dispatch_flush_gen"]; got != "8" {
			t.Fatalf("dispatch_flush_gen = %q, want 8", got)
		}
		if got := s.Attrs["fleet.poll.dispatch_target_gen"]; got != "8" {
			t.Fatalf("dispatch_target_gen = %q, want 8", got)
		}
		if got := s.Attrs["fleet.poll.dispatch_done_before_gen"]; got != "5" {
			t.Fatalf("dispatch_done_before_gen = %q, want 5", got)
		}
		if got := s.Attrs["fleet.poll.dispatch_done_after_gen"]; got != "5" {
			t.Fatalf("dispatch_done_after_gen = %q, want 5", got)
		}
		if s.Attrs["fleet.poll.dispatch_wait_us"] == "" {
			t.Fatalf("missing dispatch_wait_us in attrs=%v", s.Attrs)
		}
		if got := s.Attrs["fleet.poll.observe_flush"]; got != "true" {
			t.Fatalf("observe_flush = %q, want true", got)
		}
		for _, k := range []string{
			"fleet.poll.observe_write_admission_us",
			"fleet.poll.observe_write_lock_us",
			"fleet.poll.observe_write_work_us",
			"fleet.poll.observe_write_settlement_us",
		} {
			if s.Attrs[k] == "" {
				t.Fatalf("missing %s in attrs=%v", k, s.Attrs)
			}
		}
		if _, exists := s.Attrs["fleet.poll.commands_read_us"]; exists {
			t.Fatalf("commands_read_us should be omitted when unreached: %v", s.Attrs)
		}
	})

	t.Run("cancelled on host lock in observe_write", func(t *testing.T) {
		env := openTestCoordinator(t, false)
		srv := httptest.NewServer(obs.Handler(env.app.routes(), spanName))
		t.Cleanup(srv.Close)

		secret := env.registerHost(t, "owner-mac")
		takeSpans()

		lockHeld := make(chan struct{})
		releaseLock := make(chan struct{})
		lockDone := make(chan error, 1)
		go func() {
			lockDone <- env.app.store.Write(env.ctx, nil, []string{"host:owner-mac"}, func(q *Request) error {
				close(lockHeld)
				<-releaseLock
				return nil
			})
		}()
		<-lockHeld
		defer func() {
			close(releaseLock)
			if err := <-lockDone; err != nil {
				t.Errorf("lock holder: %v", err)
			}
		}()

		reqCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		body, _ := json.Marshal(doc{"platform": "darwin", "version": "1.0.0"})
		req, err := http.NewRequestWithContext(reqCtx, "POST", srv.URL+"/api/hosts/poll", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Fatalf("expected client timeout while host lock is held, got HTTP %d", resp.StatusCode)
		}

		s := waitPollSpan(t, obs.Cancelled)
		if got := s.Attrs["fleet.poll.stage"]; got != "observe_write" {
			t.Fatalf("stage = %q, want observe_write (attrs=%v)", got, s.Attrs)
		}
		lockUs, err := strconv.ParseInt(s.Attrs["fleet.poll.observe_write_lock_us"], 10, 64)
		if err != nil || lockUs <= 0 {
			t.Fatalf("observe_write_lock_us = %q (err=%v), want > 0", s.Attrs["fleet.poll.observe_write_lock_us"], err)
		}
	})

	t.Run("joins completed poll to pass.dispatch and tracks long_poll_wait", func(t *testing.T) {
		env := openTestCoordinator(t, true)
		srv := httptest.NewServer(obs.Handler(env.app.routes(), spanName))
		t.Cleanup(srv.Close)

		secret := env.registerHost(t, "owner-mac")
		takeSpans()

		body, _ := json.Marshal(doc{"platform": "darwin", "version": "1.0.0"})
		req, err := http.NewRequestWithContext(env.ctx, "POST", srv.URL+"/api/hosts/poll", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("no-wait poll: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("no-wait poll HTTP %d, want 200", resp.StatusCode)
		}
		if resp.ContentLength <= 0 || len(resp.TransferEncoding) > 0 {
			t.Fatalf("expected fixed-length HTTP/1.1 poll reply, got ContentLength=%d TransferEncoding=%v", resp.ContentLength, resp.TransferEncoding)
		}

		pollSpan := waitPollSpan(t, obs.OK)
		if got := pollSpan.Attrs["fleet.poll.stage"]; got != "done" {
			t.Fatalf("stage = %q, want done (attrs=%v)", got, pollSpan.Attrs)
		}
		targetGen, err := strconv.ParseUint(pollSpan.Attrs["fleet.poll.dispatch_target_gen"], 10, 64)
		if err != nil || targetGen == 0 {
			t.Fatalf("dispatch_target_gen = %q (err=%v), want > 0", pollSpan.Attrs["fleet.poll.dispatch_target_gen"], err)
		}
		doneAfter, err := strconv.ParseUint(pollSpan.Attrs["fleet.poll.dispatch_done_after_gen"], 10, 64)
		if err != nil || doneAfter < targetGen {
			t.Fatalf("dispatch_done_after_gen = %q, want >= %d", pollSpan.Attrs["fleet.poll.dispatch_done_after_gen"], targetGen)
		}
		for _, k := range []string{
			"fleet.poll.commands_read_us",
			"fleet.poll.commands_read_admission_us",
			"fleet.poll.commands_read_work_us",
		} {
			if pollSpan.Attrs[k] == "" {
				t.Fatalf("missing %s in attrs=%v", k, pollSpan.Attrs)
			}
		}

		var joinedDispatch bool
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !joinedDispatch {
			mu.Lock()
			for _, s := range spans {
				if s.Kind == obs.KindPass && s.Name == "pass.dispatch" {
					passDoneAfter, err := strconv.ParseUint(s.Attrs["fleet.dispatch.done_after_gen"], 10, 64)
					if err == nil && passDoneAfter >= targetGen &&
						s.Attrs["fleet.dispatch.target_gen"] != "" &&
						s.Attrs["fleet.dispatch.done_before_gen"] != "" &&
						s.Attrs["fleet.dispatch.woken"] != "" &&
						s.Attrs["fleet.dispatch.explicit"] != "" {
						joinedDispatch = true
						break
					}
				}
			}
			mu.Unlock()
			if !joinedDispatch {
				time.Sleep(10 * time.Millisecond)
			}
		}
		if !joinedDispatch {
			t.Fatalf("expected a pass.dispatch span with generation attributes covering target_gen %d", targetGen)
		}
		takeSpans()

		// Long-poll cancelled during long_poll_wait.
		lpCtx, lpCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer lpCancel()
		lpReq, err := http.NewRequestWithContext(lpCtx, "POST", srv.URL+"/api/hosts/poll?wait=5s", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		lpReq.Header.Set("Content-Type", "application/json")
		lpReq.Header.Set("Authorization", "Bearer "+secret)
		if resp, err := http.DefaultClient.Do(lpReq); err == nil {
			resp.Body.Close()
			t.Fatalf("expected long-poll timeout, got HTTP %d", resp.StatusCode)
		}
		lpSpan := waitPollSpan(t, obs.Cancelled)
		if got := lpSpan.Attrs["fleet.poll.wait_mode"]; got != "long_poll" {
			t.Fatalf("wait_mode = %q, want long_poll", got)
		}
		if got := lpSpan.Attrs["fleet.poll.wait_ms"]; got != "5000" {
			t.Fatalf("wait_ms = %q, want 5000", got)
		}
		if got := lpSpan.Attrs["fleet.poll.stage"]; got != "long_poll_wait" {
			t.Fatalf("stage = %q, want long_poll_wait (attrs=%v)", got, lpSpan.Attrs)
		}
		if got := lpSpan.Attrs["fleet.poll.long_poll_cycles"]; got != "1" {
			t.Fatalf("long_poll_cycles = %q, want 1", got)
		}
	})

	t.Run("records auth stage before handler and preserves observe_lock on post-cancel unlock", func(t *testing.T) {
		env := openTestCoordinator(t, false)
		srv := httptest.NewServer(obs.Handler(env.app.routes(), spanName))
		t.Cleanup(srv.Close)

		secret := env.registerHost(t, "owner-mac")
		takeSpans()

		// Unauthorized poll fails in auth before pollObserved runs.
		body, _ := json.Marshal(doc{"platform": "darwin", "version": "1.0.0"})
		req, err := http.NewRequestWithContext(env.ctx, "POST", srv.URL+"/api/hosts/poll", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("unauth poll: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("unauth poll HTTP %d, want 401", resp.StatusCode)
		}
		authSpan := waitPollSpan(t, obs.Refused)
		if got := authSpan.Attrs["fleet.poll.stage"]; got != "auth" {
			t.Fatalf("auth stage = %q, want auth (attrs=%v)", got, authSpan.Attrs)
		}
		if got := authSpan.Attrs["fleet.poll.wait_mode"]; got != "no_wait" {
			t.Fatalf("auth wait_mode = %q, want no_wait", got)
		}
		takeSpans()

		// Hold per-host observationMu until after client times out; verify stage stays observe_lock.
		entry := env.app.hostWakeEntryFor("owner-mac")
		entry.observationMu.Lock()
		reqCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		lockReq, err := http.NewRequestWithContext(reqCtx, "POST", srv.URL+"/api/hosts/poll", bytes.NewReader(body))
		if err != nil {
			entry.observationMu.Unlock()
			t.Fatal(err)
		}
		lockReq.Header.Set("Content-Type", "application/json")
		lockReq.Header.Set("Authorization", "Bearer "+secret)
		if resp, err := http.DefaultClient.Do(lockReq); err == nil {
			resp.Body.Close()
			entry.observationMu.Unlock()
			t.Fatalf("expected timeout while observationMu is held, got HTTP %d", resp.StatusCode)
		}
		// Give the handler a moment to see cancellation, then release the mutex so post-cancel code runs.
		time.Sleep(20 * time.Millisecond)
		entry.observationMu.Unlock()

		lockSpan := waitPollSpan(t, obs.Cancelled)
		if got := lockSpan.Attrs["fleet.poll.stage"]; got != "observe_lock" {
			t.Fatalf("stage = %q, want observe_lock (attrs=%v)", got, lockSpan.Attrs)
		}
		lockUs, err := strconv.ParseInt(lockSpan.Attrs["fleet.poll.observe_lock_us"], 10, 64)
		if err != nil || lockUs <= 0 {
			t.Fatalf("observe_lock_us = %q (err=%v), want > 0", lockSpan.Attrs["fleet.poll.observe_lock_us"], err)
		}
		takeSpans()

		// A flush failure during response write keeps stage at write_reply instead of done.
		fw := &failingFlushWriter{rec: httptest.NewRecorder(), err: errors.New("broken pipe")}
		h := obs.Handler(env.app.routes(), spanName)
		flushReq := httptest.NewRequest("POST", "/api/hosts/poll", bytes.NewReader(body))
		flushReq.Header.Set("Content-Type", "application/json")
		flushReq.Header.Set("Authorization", "Bearer "+secret)
		h.ServeHTTP(fw, flushReq)
		if !fw.flushed {
			t.Fatal("expected poll response write to flush before recording done")
		}
		flushSpan := waitPollSpan(t, obs.OK)
		if got := flushSpan.Attrs["fleet.poll.stage"]; got != "write_reply" {
			t.Fatalf("stage after flush error = %q, want write_reply (attrs=%v)", got, flushSpan.Attrs)
		}
		if flushSpan.Attrs["fleet.poll.stage_us"] == "" {
			t.Fatalf("missing stage_us after flush error (attrs=%v)", flushSpan.Attrs)
		}
	})
}
