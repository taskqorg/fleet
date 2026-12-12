package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fleet/contract"
)

// The host gets a retryable timeout even if authorization or a dependency
// inside the route is still blocked after the request deadline.
func TestAgentToolResponseDeadlineCoversBlockedHandler(t *testing.T) {
	unblock := make(chan struct{})
	defer close(unblock)
	handler := agentToolResponseDeadline(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-unblock
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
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
	var body contract.OpError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusGatewayTimeout ||
		body.Message != contract.AgentToolDeliveryTimeout {
		t.Fatalf("deadline response = %d %q, decode error %v", rec.Code, rec.Body.String(), err)
	}
}
