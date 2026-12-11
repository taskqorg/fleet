package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: storeReachable performs a SigV4-authenticated S3 HEAD on the bucket,
// returning false on non-2xx or unauthenticated answers rather than accepting any HTTP response.
func TestStoreReachableRequiresAuthenticatedHead(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	var lastMethod, lastPath, lastAuth, lastDate, lastSHA string
	var mu sync.Mutex

	garage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastDate = r.Header.Get("X-Amz-Date")
		lastSHA = r.Header.Get("X-Amz-Content-Sha256")
		mu.Unlock()
		if r.Method != "HEAD" || r.URL.Path != "/fleet" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=GK1/") {
			w.WriteHeader(403)
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(garage.Close)

	keyFile := filepath.Join(t.TempDir(), "store.key")
	if err := os.WriteFile(keyFile, []byte(`{"accessKeyId":"GK1","secretAccessKey":"SECRET1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bucket := "fleet"
	cfg := &storeFile{
		Id:            "pds18",
		Bucket:        &bucket,
		LocalEndpoint: &garage.URL,
		KeyFile:       keyFile,
	}

	if !storeReachable(cfg) {
		t.Fatal("expected storeReachable=true for 200 signed HEAD")
	}
	mu.Lock()
	if lastMethod != "HEAD" || lastPath != "/fleet" || !strings.HasPrefix(lastAuth, "AWS4-HMAC-SHA256 Credential=GK1/") || lastDate == "" || lastSHA != s3EmptySHA256 {
		t.Fatalf("unexpected probe request: method=%q path=%q auth=%q date=%q sha=%q", lastMethod, lastPath, lastAuth, lastDate, lastSHA)
	}
	mu.Unlock()

	for _, code := range []int32{403, 404, 500, 503} {
		status.Store(code)
		if storeReachable(cfg) {
			t.Fatalf("expected storeReachable=false for HTTP %d", code)
		}
	}
}

// Requirement: while startup reconcile is blocked longer than storeUnseenMS, store reports keep arriving
// on /api/hosts/stores/report so the store stays reachable; an old coordinator returning 404 stops reports cleanly.
func TestStoreReportDuringBlockedReconcile(t *testing.T) {
	garage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" && r.URL.Path == "/fleet" && strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=GK1/") {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(403)
	}))
	t.Cleanup(garage.Close)

	keyFile := filepath.Join(t.TempDir(), "store.key")
	if err := os.WriteFile(keyFile, []byte(`{"accessKeyId":"GK1","secretAccessKey":"SECRET1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bucket := "fleet"
	cfg := &storeFile{
		Id:            "pds18",
		Bucket:        &bucket,
		LocalEndpoint: &garage.URL,
		KeyFile:       keyFile,
	}

	var mu sync.Mutex
	var reports []contract.StoreReportRequest
	var coordStatus atomic.Int32
	coordStatus.Store(200)

	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != contract.RouteStoresReport.Path {
			w.WriteHeader(404)
			return
		}
		if code := int(coordStatus.Load()); code != 200 {
			w.WriteHeader(code)
			return
		}
		var req contract.StoreReportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		reports = append(reports, req)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(coord.Close)

	oldEvery := storeReportEvery
	storeReportEvery = 40 * time.Millisecond
	t.Cleanup(func() { storeReportEvery = oldEvery })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e := &executor{
		url:      coord.URL,
		token:    "test-token",
		host:     "pds18-native",
		storeCfg: cfg,
		stopCtx:  ctx,
	}

	// Simulate reconcile blocked for 180ms (> 120ms simulated storeUnseenMS).
	reconciled := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.reportStoresUntil(ctx, reconciled)
	}()
	time.Sleep(180 * time.Millisecond)
	close(reconciled)
	<-done

	mu.Lock()
	got := append([]contract.StoreReportRequest(nil), reports...)
	mu.Unlock()
	if len(got) < 3 {
		t.Fatalf("expected >= 3 store reports during blocked reconcile, got %d", len(got))
	}
	for i, r := range got {
		if r.HostId != "pds18-native" || len(r.Stores) != 1 || r.Stores[0].Id != "pds18" || !r.Stores[0].Reachable {
			t.Fatalf("report[%d] = %+v", i, r)
		}
	}

	// Old coordinator answering 404: goroutine stops cleanly after first attempt without error.
	coordStatus.Store(404)
	reconciled2 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		e.reportStoresUntil(ctx, reconciled2)
	}()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		close(reconciled2)
		t.Fatal("reportStoresUntil did not stop on 404")
	}
}
