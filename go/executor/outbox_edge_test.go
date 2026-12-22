package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fleet/contract"
)

// cutBodyServer answers status with the start of a JSON body and holds the rest until the request ends; flushed is
// closed once that start is sent.
func cutBodyServer(status int) (*httptest.Server, chan struct{}) {
	flushed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RouteBrowserAccess.Path {
			// The heartbeat can start an independent browser probe.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, `{"pad":"xx`)
		w.(http.Flusher).Flush()
		close(flushed)
		<-r.Context().Done() // the rest never comes
	}))
	return srv, flushed
}

// A heartbeat poll cancelled after its headers arrived (its exchange ended) leaves a cut JSON body: a transport retry,
// never an edge answer that is not JSON (17 Nov 2026: owner-mac logged one with nearly every exchange). A cut 503 keeps
// its status, so the flush still slows down.
func TestCutBodyIsRetryNotEdge(t *testing.T) {
	cut := func(t *testing.T, status int) answer {
		srv, _ := cutBodyServer(status)
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r, err := postJSONCtx(ctx, outboxClient, srv.URL, "t", M{})
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		return classify(r, err)
	}
	if a := cut(t, 200); a.kind != answerRetry || a.status != 0 || !strings.Contains(a.text, "200 answer cut after") {
		t.Fatalf("cut 200 body: %+v", a)
	} else if ok, perr := pollSignal(a); ok || perr != "network" {
		t.Fatalf("poll signal = %v %q", ok, perr)
	}
	if a := cut(t, 503); a.kind != answerRetry || a.status != 503 {
		t.Fatalf("cut 503 body: %+v", a)
	}
}
