package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// The host gets a retryable timeout even if authorization or a dependency
// inside the route is still blocked after the request deadline.
func TestAgentToolResponseDeadlineCoversBlockedHandler(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)
	inner := make(chan *obs.Span, 1)
	handler := agentToolResponseDeadline(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		inner <- obs.From(r.Context())
		<-unblock
	}))
	parent, outer := obs.Start(context.Background(), "fixture HTTP route", obs.KindServer)
	ctx, cancel := context.WithTimeout(parent, 20*time.Millisecond)
	defer cancel()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		handler(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, contract.RouteAgentTools.Path, nil))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a blocked agent-tool handler held the HTTP response past its deadline")
	}
	select {
	case s := <-inner:
		if s == nil || s == outer || s.ParentSpanID != outer.SpanID {
			t.Fatal("the bounded handler must own a child span")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the bounded handler did not start")
	}
	var body contract.OpError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusGatewayTimeout ||
		body.Message != contract.AgentToolDeliveryTimeout {
		t.Fatalf("deadline response = %d %q, decode error %v", rec.Code, rec.Body.String(), err)
	}
}

func TestAgentToolDeadlineReplacesHandlerCancellation(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rec := httptest.NewRecorder()
	w := &agentToolDeadlineWriter{ResponseWriter: rec, ctx: ctx}
	w.Header().Set("Content-Encoding", "gzip")
	writeError(w, fail(499, "Request cancelled"))
	var body contract.OpError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusGatewayTimeout ||
		body.Message != contract.AgentToolDeliveryTimeout || rec.Result().Header.Get("Content-Encoding") != "" {
		t.Fatalf("cancelled handler response = %d %q, decode error %v", rec.Code, rec.Body.String(), err)
	}
}
