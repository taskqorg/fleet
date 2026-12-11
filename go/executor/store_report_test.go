package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: the startup probe performs a SigV4-authenticated S3 HEAD on the bucket,
// returning false on non-2xx or unauthenticated answers rather than accepting any HTTP response.
func TestStoreBucketReachableRequiresAuthenticatedHead(t *testing.T) {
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

	if !storeBucketReachable(cfg) {
		t.Fatal("expected reachable for 200 signed HEAD")
	}
	mu.Lock()
	if lastMethod != "HEAD" || lastPath != "/fleet" || !strings.HasPrefix(lastAuth, "AWS4-HMAC-SHA256 Credential=GK1/") || lastDate == "" || lastSHA != s3EmptySHA256 {
		t.Fatalf("unexpected probe request: method=%q path=%q auth=%q date=%q sha=%q", lastMethod, lastPath, lastAuth, lastDate, lastSHA)
	}
	mu.Unlock()

	for _, code := range []int32{403, 404, 500, 503} {
		status.Store(code)
		if storeBucketReachable(cfg) {
			t.Fatalf("expected signed HEAD probe to reject HTTP %d", code)
		}
	}
	reports, _ := storeReport(cfg)
	if !reports[0].Reachable {
		t.Fatal("ordinary poll must retain process reachability on an HTTP response")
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

	reports := make(chan contract.StoreReportRequest, 16)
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
		reports <- req
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(coord.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	root := t.TempDir()
	db, err := openJournal(filepath.Join(root, "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Hold the journal's sole connection so the real startup reconcile
	// cannot finish until the test releases it.
	db.SetMaxOpenConns(1)
	hold, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	e := &executor{
		root:     root,
		db:       db,
		url:      coord.URL,
		token:    "test-token",
		host:     "pds18-native",
		storeCfg: cfg,
		stopCtx:  ctx,
	}

	// The ordinary loop remains blocked across more than one simulated
	// unseen window. Wait on actual reports rather than sleeping.
	type reconcileResult struct {
		stop context.CancelFunc
		err  error
	}
	done := make(chan reconcileResult, 1)
	go func() {
		stop, err := e.reconcileWithStoreReports(ctx, 40*time.Millisecond)
		done <- reconcileResult{stop, err}
	}()
	start := time.Now()
	for i := 0; i < 5 || time.Since(start) <= 120*time.Millisecond; i++ {
		select {
		case r := <-reports:
			if r.HostId != "pds18-native" || len(r.Stores) != 1 || r.Stores[0].Id != "pds18" || !r.Stores[0].Reachable {
				t.Fatalf("report[%d] = %+v", i, r)
			}
		case <-ctx.Done():
			t.Fatal("reports stopped during the simulated reconcile window")
		case r := <-done:
			r.stop()
			t.Fatalf("reconcile returned while its journal was held: %v", r.err)
		}
	}
	if err := hold.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		r.stop()
		if r.err != nil {
			t.Fatal(r.err)
		}
	case <-ctx.Done():
		t.Fatal("reconcile did not finish after releasing the journal")
	}

	coordStatus.Store(404)
	old := make(chan struct{})
	go func() {
		defer close(old)
		e.reportStoresUntil(ctx, 40*time.Millisecond)
	}()
	select {
	case <-old:
	case <-ctx.Done():
		t.Fatal("reportStoresUntil did not stop on 404")
	}
}

// A tunnel transport failure applies to other tunnel attempts on that store;
// the reader's own verified loopback copy still gets the first GET.
func TestArtifactDownloadLoopbackBypassesTunnelBackoff(t *testing.T) {
	var tunnelCalls, localCalls atomic.Int32
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tunnelCalls.Add(1)
		w.WriteHeader(503)
	}))
	defer tunnel.Close()
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		localCalls.Add(1)
		_, _ = w.Write([]byte("invented artifact bytes"))
	}))
	defer local.Close()
	client := newTransferClient("", "", "artifact-reader", nil)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	const store = "test-loopback-backoff"
	t.Cleanup(func() {
		artifactTunnelBackoff.Lock()
		delete(artifactTunnelBackoff.until, store)
		artifactTunnelBackoff.Unlock()
	})
	req := contract.HostArtifactGetRequest{}
	candidates := []contract.ArtifactDownloadCandidate{{StoreId: store, Url: tunnel.URL}}
	if body, f := client.getArtifactCopies(ctx, "", candidates, req, int64(len("invented artifact bytes"))); f == nil {
		body.Close()
		t.Fatal("tunnel unexpectedly served the artifact")
	}
	candidates = []contract.ArtifactDownloadCandidate{
		{StoreId: store, Url: local.URL, Loopback: true},
		{StoreId: "test-other-copy", Url: tunnel.URL},
	}
	body, f := client.getArtifactCopies(ctx, "", candidates, req, int64(len("invented artifact bytes")))
	if f != nil {
		t.Fatal(f)
	}
	data, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(data) != "invented artifact bytes" || tunnelCalls.Load() != 1 || localCalls.Load() != 1 {
		t.Fatalf("local read: bytes=%q tunnel=%d local=%d err=%v", data, tunnelCalls.Load(), localCalls.Load(), err)
	}
}

func TestArtifactDownloadFallsBackAndReportsOnlyCompleteReads(t *testing.T) {
	const payload = "invented artifact bytes"
	var observations atomic.Int32
	var secondCopyRequests atomic.Int32
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == contract.RouteArtifactsReadObserved.Path {
			observations.Add(1)
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer coordinator.Close()
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/partial":
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = io.WriteString(w, "X")
		case "/second":
			secondCopyRequests.Add(1)
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", "bytes 1-"+strconv.Itoa(len(payload)-1)+"/"+strconv.Itoa(len(payload)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, payload[1:])
			} else {
				_, _ = io.WriteString(w, payload)
			}
		case "/unterminated":
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, payload)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/empty":
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(200)
		case "/transport":
			w.WriteHeader(503)
		case "/missing":
			w.WriteHeader(404)
		case "/expired":
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>Request has expired</Message></Error>")
		case "/short":
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, payload[:1])
		default:
			_, _ = io.WriteString(w, payload)
		}
	}))
	defer store.Close()
	client := newTransferClient(coordinator.URL, "invented", "reader", nil)
	req := contract.HostArtifactGetRequest{HostId: "reader", ArtifactId: "invented-artifact"}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	candidate := func(path string) contract.ArtifactDownloadCandidate {
		return contract.ArtifactDownloadCandidate{StoreId: "artifact-test" + path, Url: store.URL + path}
	}
	fetch := func(paths ...string) (io.ReadCloser, *failure) {
		var copies []contract.ArtifactDownloadCandidate
		for _, p := range paths {
			copies = append(copies, candidate(p))
		}
		return client.getArtifactCopies(ctx, "", copies, req, int64(len(payload)))
	}
	for i := 0; i < 2; i++ {
		if body, f := fetch("/transport", "/missing"); f == nil || !f.retry {
			if body != nil {
				body.Close()
			}
			t.Fatalf("transport failure became permanent on attempt %d: %v", i, f)
		}
	}

	body, f := fetch("/short")
	if f != nil {
		t.Fatal(f)
	}
	_, err := io.ReadAll(body)
	body.Close()
	if err != errArtifactSize || observations.Load() != 0 {
		t.Fatalf("truncated read: err=%v observations=%d", err, observations.Load())
	}

	body, f = fetch("/missing", "/healthy")
	if f != nil {
		t.Fatal(f)
	}
	got, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(got) != payload || observations.Load() != 1 {
		t.Fatalf("fallback read: bytes=%q observations=%d err=%v", got, observations.Load(), err)
	}

	body, f = fetch("/partial", "/second")
	if f != nil {
		t.Fatal(f)
	}
	got, err = io.ReadAll(body)
	body.Close()
	if err == nil || string(got) != "X" || secondCopyRequests.Load() != 0 || observations.Load() != 1 {
		t.Fatalf("incomplete prefix: bytes=%q second requests=%d observations=%d err=%v", got, secondCopyRequests.Load(), observations.Load(), err)
	}

	body, f = fetch("/unterminated")
	if f != nil {
		t.Fatal(f)
	}
	body.(*artifactDownload).idle = 25 * time.Millisecond
	got, err = io.ReadAll(body)
	body.Close()
	if !errors.Is(err, context.DeadlineExceeded) || string(got) != payload || observations.Load() != 1 {
		t.Fatalf("unterminated chunked read: bytes=%q observations=%d err=%v", got, observations.Load(), err)
	}

	empty := candidate("/empty")
	body, f = client.getArtifactCopies(ctx, "", []contract.ArtifactDownloadCandidate{empty}, req, int64(len(payload)))
	if f == nil || f.storeTransport || tunnelBackingOff(empty.StoreId) {
		if body != nil {
			body.Close()
		}
		t.Fatalf("empty body set store-wide backoff: %v", f)
	}
	other := candidate("/healthy")
	other.StoreId = empty.StoreId
	body, f = client.getArtifactCopies(ctx, "", []contract.ArtifactDownloadCandidate{other}, req, int64(len(payload)))
	if f != nil {
		t.Fatal(f)
	}
	got, err = io.ReadAll(body)
	body.Close()
	if err != nil || string(got) != payload || observations.Load() != 2 {
		t.Fatalf("same store next object: bytes=%q observations=%d err=%v", got, observations.Load(), err)
	}

	expired := candidate("/expired")
	fresh := candidate("/healthy")
	fresh.StoreId = expired.StoreId
	body, f = client.getArtifactCopies(ctx, "", []contract.ArtifactDownloadCandidate{expired, fresh}, req, int64(len(payload)))
	if f != nil {
		t.Fatalf("expired URL poisoned the next object on the same store: %v", f)
	}
	got, err = io.ReadAll(body)
	body.Close()
	if err != nil || string(got) != payload || tunnelBackingOff(expired.StoreId) {
		t.Fatalf("expired signature affected the store: bytes=%q err=%v", got, err)
	}

	expired.Url += "?X-Amz-Date=20000101T000000Z&X-Amz-Expires=60"
	size := uint64(len(payload))
	_, f = runJob(client, nil, "expired", "copy", transferJob{
		Spool: t.TempDir(), Size: &size, Source: transferSource{Candidates: []contract.ArtifactDownloadCandidate{expired}},
	})
	if f == nil || f.retry || f.storeTransport {
		t.Fatalf("expired journaled URL must end the copy command: %v", f)
	}

	body, f = client.getArtifactCopies(ctx, store.URL+"/healthy", nil, req, 0)
	if body != nil {
		body.Close()
	}
	if f == nil || f.storeTransport {
		t.Fatalf("a legacy URL returned nonempty data for a declared zero-byte copy: %v", f)
	}
}

func TestArtifactVerificationBoundsStalledFraming(t *testing.T) {
	const payload = "invented staged artifact"
	sent := make(chan struct{})
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("unfinished framing reached the verification receipt")
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, payload)
		w.(http.Flusher).Flush()
		close(sent)
		<-r.Context().Done()
	}))
	defer store.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	client := newTransferClient(store.URL, "invented", "reader", nil)
	_, f := verifyArtifact(ctx, client, "invented", "invented", store.URL, nil, int64(len(payload)))
	if f == nil || !f.retry {
		t.Fatalf("verification of an unterminated response did not return a retryable error: %v", f)
	}
	select {
	case <-sent:
	default:
		t.Fatal("store did not send the declared bytes before the deadline")
	}
}
