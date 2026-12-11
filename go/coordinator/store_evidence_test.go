package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Protect the result routes from stale labels, poisoned store backoff and false
// sizes from proxies that omit Content-Length.
func TestArtifactGetReadsVerifiedObjectsByEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	const payload = "invented artifact bytes"
	headlessHash := strings.Repeat("aa", 32)
	missingHash := strings.Repeat("bb", 32)
	cancelHash := strings.Repeat("cc", 32)
	truncatedHash := strings.Repeat("dd", 32)
	invalidSizeHash := strings.Repeat("ee", 32)
	unterminatedHash := strings.Repeat("ff", 32)
	var cancelRequest, failedRequests atomic.Int32
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, missingHash) {
			w.WriteHeader(404)
			return
		}
		if strings.HasSuffix(r.URL.Path, cancelHash) && cancelRequest.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		if r.Method == "HEAD" {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			return
		}
		if r.Header.Get("Range") == "bytes=0-0" {
			total := strconv.Itoa(len(payload))
			if strings.HasSuffix(r.URL.Path, invalidSizeHash) {
				total = "-1"
			}
			w.Header().Set("Content-Range", "bytes 0-0/"+total)
			w.WriteHeader(206)
			_, _ = io.WriteString(w, payload[:1])
			return
		}
		if strings.HasSuffix(r.URL.Path, truncatedHash) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = io.WriteString(w, payload[:1])
			return
		}
		if strings.HasSuffix(r.URL.Path, unterminatedHash) {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, payload)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, payload)
	}))
	defer healthy.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failedRequests.Add(1)
		w.WriteHeader(503)
	}))
	defer dead.Close()

	keys := t.TempDir()
	oldKeys := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = oldKeys })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, store := range []struct{ id, endpoint, label string }{
		{"s-evidence", healthy.URL, "unreachable"},
		{"s-broken", dead.URL, "reachable"},
	} {
		host := "host-" + store.id
		e.registerHost(t, host)
		if err := os.WriteFile(filepath.Join(keys, store.id+".key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s3cache.Delete(store.id) })
		exec(`INSERT INTO store (id, host_id, bucket, endpoint, state, observed_at)
			VALUES ($1, $2, 'fleet', $3, $4, now() - interval '10 minutes')`, store.id, host, store.endpoint, store.label)
	}
	for _, row := range []struct{ id, hash string }{
		{"a-readable", headlessHash}, {"a-missing", missingHash}, {"a-cancel", cancelHash}, {"a-truncated", truncatedHash},
	} {
		exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, state)
			VALUES ($1, 'hello-world', 'prod', $2, $3, 'text/plain', 'invented.txt', 'stored')`, row.id, row.hash, len(payload))
		exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, verified_at)
			VALUES ($1, 's-evidence', 'hello-world', 'verified', now())`, row.id)
	}
	read := func(id string, status int, want string) {
		t.Helper()
		req, err := http.NewRequestWithContext(e.ctx, "GET", e.server.URL+"/api/results/"+id, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range e.ownerHeaders() {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status || !strings.Contains(string(body), want) {
			t.Fatalf("artifact %s: status=%d body=%q err=%v", id, res.StatusCode, body, err)
		}
	}

	status, view := e.callJSON(t, "POST", "/api/ops/artifact_get", map[string]string{"artifactId": "a-readable"}, e.ownerHeaders())
	if status != 200 || view["url"] != "/api/results/a-readable" {
		t.Fatalf("artifact_get on unreachable label: %d %v", status, view)
	}
	store, err := storeGet(e.ctx, e.app, "s-evidence")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := objectSizeProbe(e.ctx, e.app, store, "hello-world/prod/"+headlessHash); err != nil || n != int64(len(payload)) {
		t.Fatalf("size fallback = %d, %v", n, err)
	}
	if n, err := objectSizeProbe(e.ctx, e.app, store, "hello-world/prod/"+invalidSizeHash); err == nil || n == -1 {
		t.Fatalf("negative size could be mistaken for a missing object: %d, %v", n, err)
	}
	client, err := tunnel(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := promote(e.ctx, e.app, client, store, "in-use-staging", "hello-world/prod/"+headlessHash, int64(len(payload)+1)); !errors.Is(err, errArtifactReadSize) {
		t.Fatalf("wrong-sized destination was accepted for promotion: %v", err)
	}
	body, err := openArtifactBody(e.ctx, store, "hello-world/prod/"+unterminatedHash, int64(len(payload)), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	body.endTimeout = 25 * time.Millisecond
	got, err := io.ReadAll(body)
	body.Close()
	if !errors.Is(err, context.DeadlineExceeded) || string(got) != payload[:len(payload)-1] {
		t.Fatalf("unterminated chunked read: bytes=%q err=%v", got, err)
	}
	exec(`UPDATE store SET observed_at=now()-interval '10 minutes' WHERE id='s-evidence'`)
	if _, err := artifactBytes(e.ctx, e.app, "a-truncated", 1024); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated artifact read: %v", err)
	}
	var stale bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at < now()-interval '5 minutes' FROM store WHERE id='s-evidence'`).Scan(&stale); err != nil || !stale {
		t.Fatalf("truncated read refreshed the store: stale=%v err=%v", stale, err)
	}
	// A framing failure can back off a tunnel. Reset it to exercise the
	// independent missing-object and caller-cancellation cases below.
	artifactSources.Lock()
	delete(artifactSources.backoff, store.ID)
	artifactSources.Unlock()
	read("a-missing", 503, "no verified copy could be read")
	read("a-readable", 200, payload)
	var label string
	var fresh bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, observed_at > now() - interval '1 minute' FROM store WHERE id='s-evidence'`).Scan(&label, &fresh); err != nil || label != "unreachable" || !fresh {
		t.Fatalf("store observation: label=%q fresh=%v err=%v", label, fresh, err)
	}

	ctx, cancel := context.WithTimeout(e.ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := artifactBytes(ctx, e.app, "a-cancel", 1024); !errors.Is(err, context.DeadlineExceeded) || cancelRequest.Load() != 1 {
		t.Fatalf("in-flight deadline not propagated: requests=%d err=%v", cancelRequest.Load(), err)
	}
	read("a-cancel", 200, payload)

	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, verified_at)
		VALUES ('a-readable', 's-broken', 'hello-world', 'verified', now())`)
	read("a-readable", 200, payload)
	read("a-readable", 200, payload)
	if got := failedRequests.Load(); got != 1 {
		t.Fatalf("failed highest-ranked store should be tried once, got %d requests", got)
	}

	exec(`UPDATE store SET local_endpoint=$1 WHERE id='s-evidence'`, healthy.URL)
	hostView, err := artifactView(e.ctx, e.app, "a-readable", "host-s-evidence")
	if err != nil || hostView.Url == nil || len(hostView.DownloadCandidates) != 2 ||
		hostView.DownloadCandidates[0].StoreId != "s-evidence" || !hostView.DownloadCandidates[0].Loopback ||
		*hostView.Url != hostView.DownloadCandidates[0].Url {
		t.Fatalf("host view did not prefer loopback: candidates=%d err=%v", len(hostView.DownloadCandidates), err)
	}
	exec(`UPDATE store SET state='full' WHERE id='s-broken'`)
	exec(`UPDATE store SET state='reachable' WHERE id='s-evidence'`)
	legacyView, err := artifactView(e.ctx, e.app, "a-readable", "another-host")
	if err != nil || legacyView.Url == nil || len(legacyView.DownloadCandidates) != 2 ||
		legacyView.DownloadCandidates[0].StoreId != "s-evidence" || *legacyView.Url != legacyView.DownloadCandidates[0].Url {
		t.Fatalf("remote host did not prefer the reachable store: candidates=%d err=%v", len(legacyView.DownloadCandidates), err)
	}

}

// The executor test checks reporting cadence while startup is held. This
// tests that reports alone refresh the actual coordinator sweep input.
func TestStoreReportKeepsStoreReachableAcrossSweep(t *testing.T) {
	e := openTestCoordinator(t, false)
	secret := e.registerHost(t, "h-report")
	for i := 0; i < 3; i++ {
		if i == 0 {
			_, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO store (id, host_id, bucket, endpoint, state) VALUES
				('s-report', 'h-report', 'fleet', 'http://127.0.0.1:1', 'reachable'),
				('s-silent', 'h-report', 'fleet', 'http://127.0.0.1:2', 'reachable')`)
			if err != nil {
				t.Fatal(err)
			}
		}
		// Advance the modeled clock past the unseen interval between ordinary polls.
		if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE store SET observed_at=now() - interval '121 seconds'`); err != nil {
			t.Fatal(err)
		}
		code, reply := e.callJSON(t, "POST", contract.RouteStoresReport.Path, contract.StoreReportRequest{
			HostId: "h-report", Stores: []contract.StoreReport{{Id: "s-report", Reachable: true}},
		}, map[string]string{"Authorization": "Bearer " + secret})
		if code != 200 {
			t.Fatalf("stores/report = %d %v", code, reply)
		}
		if err := artWrite(e.ctx, e.app, func(d *db.Queries) error {
			return storesSweepUnreachable(e.ctx, d, storeUnseenMS)
		}); err != nil {
			t.Fatal(err)
		}
		report, err := storeGet(e.ctx, e.app, "s-report")
		if err != nil || report.State != "reachable" {
			t.Fatalf("reporting store after sweep: %+v, %v", report, err)
		}
		silent, err := storeGet(e.ctx, e.app, "s-silent")
		if err != nil || silent.State != "unreachable" {
			t.Fatalf("unreported store after sweep: %+v, %v", silent, err)
		}
	}
}
func TestAbsenceStoreProblemCountsSoleCopiesAndSurvivesSilentHost(t *testing.T) {
	e := openTestCoordinator(t, false)
	_ = e.registerHost(t, "h-sole")
	_ = e.registerHost(t, "h-other")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state, observed_at) VALUES ('s-sole', 'h-sole', 'fleet', 'http://127.0.0.1:1', 'unreachable', now() - interval '5 minutes')`)
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state, observed_at) VALUES ('s-other', 'h-other', 'fleet', 'http://127.0.0.1:2', 'reachable', now())`)
	for _, id := range []string{"a-sole-1", "a-sole-2", "a-replicated"} {
		exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, state)
			VALUES ($1, 'hello-world', 'prod', $2, 10, 'text/plain', $1, 'stored')`, id, strings.Repeat("ef", 32))
		exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, verified_at)
			VALUES ($1, 's-sole', 'hello-world', 'verified', now())`, id)
	}
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, verified_at)
		VALUES ('a-replicated', 's-other', 'hello-world', 'verified', now())`)

	findings, active, err := stateRules(e.ctx, e.app, map[string]bool{})
	if err != nil {
		t.Fatalf("stateRules: %v", err)
	}
	// Simulate concurrent absence-host on the same host.
	silentHost := contract.Finding{
		Rule: "absence-host", Subject: "h-sole", Cause: "problem:host:h-sole:silent",
		HostId: ptr("h-sole"), Exemplars: []string{},
	}
	grouped := groupFindings(append(findings, silentHost), active)
	var found *contract.Finding
	for i := range grouped {
		if grouped[i].Cause == "problem:store:s-sole:offline" {
			found = &grouped[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("absence-store finding missing from grouped findings: %+v", grouped)
	}
	if found.GroupCause != nil {
		t.Fatalf("absence-store was absorbed into %q", *found.GroupCause)
	}
	if found.Value != 2 {
		t.Fatalf("sole copy value = %v, want 2", found.Value)
	}
	if found.Text == nil || !strings.Contains(*found.Text, "2 sole-copy artifacts") {
		t.Fatalf("finding text = %v, want '2 sole-copy artifacts'", found.Text)
	}

	if err := rulesPass(context.Background(), e.app); err != nil {
		t.Fatalf("rulesPass: %v", err)
	}
	var visible contract.ProblemsListReply
	e.opInto(t, "problems_list", contract.ProblemsListRequest{}, e.ownerHeaders(), &visible)
	for _, problem := range visible.Problems {
		if problem.Cause == "problem:store:s-sole:offline" && strings.Contains(problem.Text, "2 sole-copy artifacts") {
			return
		}
	}
	t.Fatal("open store Problem with the sole-copy count is missing from problems_list")
}
