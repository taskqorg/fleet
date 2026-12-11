package main

import (
	"context"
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
	"fleet/coordinator/db"
)

// Requirement: artifact reads go by evidence — a store marked unreachable whose S3 answers
// still serves artifact_get and refreshes store.observed_at; a dead store backs off per store.
// Risk: an executor update or brief report gap marks a healthy store unreachable and cuts all reads.
func TestArtifactGetReadsUnreachableStoreByEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	const payload = "hello from garage"
	var headCalls atomic.Int32
	var failS3 atomic.Bool
	var hookMu sync.Mutex
	var headStarted chan struct{}
	var headRelease chan struct{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "HEAD" {
			headCalls.Add(1)
			hookMu.Lock()
			started, release := headStarted, headRelease
			hookMu.Unlock()
			if started != nil {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
		}
		if failS3.Load() {
			w.WriteHeader(503)
			return
		}
		switch r.Method {
		case "HEAD":
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(200)
		case "GET":
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write([]byte(payload))
		default:
			w.WriteHeader(405)
		}
	}))
	t.Cleanup(srv.Close)

	keys := t.TempDir()
	oldKeys := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = oldKeys })
	if err := os.WriteFile(filepath.Join(keys, "s-evidence.key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s3cache.Delete("s-evidence")
	storeProbeSucceeded("s-evidence")
	t.Cleanup(func() {
		s3cache.Delete("s-evidence")
		storeProbeSucceeded("s-evidence")
	})

	_ = e.registerHost(t, "h-evidence")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	oldObserved := time.Now().Add(-10 * time.Minute)
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state, observed_at) VALUES ('s-evidence', 'h-evidence', 'fleet', $1, 'unreachable', $2)`, srv.URL, oldObserved)
	hash := strings.Repeat("cd", 32)
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, state)
		VALUES ('a-evidence', 'hello-world', 'prod', $1, $2, 'text/plain', 'note.txt', 'stored')`, hash, len(payload))
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, verified_at)
		VALUES ('a-evidence', 's-evidence', 'hello-world', 'verified', now())`)

	// 1. artifact_get succeeds via evidence probe and marks availability available.
	var view contract.ArtifactView
	err := e.app.store.Read(e.ctx, &Request{app: e.app, person: &Person{Owner: true}}, func(q *Request) error {
		var err error
		view, err = artifactView(withTx(q), q.app, "a-evidence", "")
		return err
	})
	if err != nil {
		t.Fatalf("artifactView: %v", err)
	}
	if view.Availability != "available" || view.Url == nil {
		t.Fatalf("expected available view, got availability=%q url=%v", view.Availability, view.Url)
	}

	// 2. Reading content returns the payload and refreshes store.state + store.observed_at.
	got, err := artifactBytes(e.ctx, e.app, "a-evidence", 1024)
	if err != nil {
		t.Fatalf("artifactBytes: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("content = %q, want %q", string(got), payload)
	}
	var state string
	var observedAt time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, observed_at FROM store WHERE id='s-evidence'`).Scan(&state, &observedAt); err != nil {
		t.Fatal(err)
	}
	if state != "reachable" {
		t.Fatalf("store state = %q, want reachable", state)
	}
	if !observedAt.After(oldObserved) {
		t.Fatalf("observed_at was not refreshed: %v <= %v", observedAt, oldObserved)
	}

	// 3. Per-store backoff prevents hammering a dead unreachable store.
	failS3.Store(true)
	exec(`UPDATE store SET state = 'unreachable' WHERE id = 's-evidence'`)
	before := headCalls.Load()
	if _, err := artifactBytes(e.ctx, e.app, "a-evidence", 1024); err == nil {
		t.Fatal("expected error from dead unreachable store")
	}
	afterFirst := headCalls.Load()
	if afterFirst != before+1 {
		t.Fatalf("expected 1 probe HEAD, got %d", afterFirst-before)
	}
	if _, err := artifactBytes(e.ctx, e.app, "a-evidence", 1024); err == nil {
		t.Fatal("expected error during backoff")
	}
	if headCalls.Load() != afterFirst {
		t.Fatalf("expected backoff to skip second probe, got %d extra HEADs", headCalls.Load()-afterFirst)
	}

	// 4. In-flight caller cancellation during probe must not poison backoff for other readers.
	failS3.Store(false)
	storeProbeSucceeded("s-evidence")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	hookMu.Lock()
	headStarted, headRelease = started, release
	hookMu.Unlock()
	canceledCtx, cancel := context.WithCancel(e.ctx)
	errCh := make(chan error, 1)
	go func() {
		_, err := artifactBytes(canceledCtx, e.app, "a-evidence", 1024)
		errCh <- err
	}()
	<-started
	cancel()
	close(release)
	if err := <-errCh; err == nil {
		t.Fatal("expected error for in-flight canceled caller")
	}
	hookMu.Lock()
	headStarted, headRelease = nil, nil
	hookMu.Unlock()
	if !storeProbeAllowed("s-evidence", time.Now()) {
		t.Fatal("in-flight canceled caller poisoned store backoff")
	}
	if got2, err := artifactBytes(e.ctx, e.app, "a-evidence", 1024); err != nil || string(got2) != payload {
		t.Fatalf("read after in-flight canceled caller = %q, %v", string(got2), err)
	}

	// 5. Stale reachable store failing GET falls back to healthy store marked unreachable.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	t.Cleanup(deadSrv.Close)
	if err := os.WriteFile(filepath.Join(keys, "s-dead.key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s3cache.Delete("s-dead")
	storeProbeSucceeded("s-dead")
	t.Cleanup(func() {
		s3cache.Delete("s-dead")
		storeProbeSucceeded("s-dead")
	})
	_ = e.registerHost(t, "h-dead")
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state, observed_at) VALUES ('s-dead', 'h-dead', 'fleet', $1, 'reachable', now())`, deadSrv.URL)
	exec(`UPDATE store SET state = 'unreachable' WHERE id = 's-evidence'`)
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, verified_at) VALUES ('a-evidence', 's-dead', 'hello-world', 'verified', now())`)
	if got3, err := artifactBytes(e.ctx, e.app, "a-evidence", 1024); err != nil || string(got3) != payload {
		t.Fatalf("fallback from stale reachable store = %q, %v", string(got3), err)
	}
}

// Requirement: /api/hosts/stores/report refreshes store.observed_at independently of ordinary polls
// so a store stays reachable across a sweep window longer than storeUnseenMS.
func TestStoreReportKeepsStoreReachableAcrossSweep(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldUnseen := storeUnseenMS
	storeUnseenMS = 120
	t.Cleanup(func() { storeUnseenMS = oldUnseen })

	secret := e.registerHost(t, "h-report")
	if _, err := e.ownerStore.pool.Exec(e.ctx,
		`INSERT INTO store (id, host_id, bucket, endpoint, state, observed_at) VALUES ('s-report', 'h-report', 'fleet', 'http://127.0.0.1:1', 'reachable', now())`); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		code, reply := e.callJSON(t, "POST", contract.RouteStoresReport.Path, contract.StoreReportRequest{
			HostId: "h-report",
			Stores: []contract.StoreReport{{Id: "s-report", Reachable: true}},
		}, map[string]string{"Authorization": "Bearer " + secret})
		if code != 200 {
			t.Fatalf("stores/report = %d %v", code, reply)
		}
		var swept []db.ArtStoresSweepRow
		if err := artWrite(e.ctx, e.app, func(d *db.Queries) error {
			var err error
			swept, err = storesSweepUnreachable(e.ctx, d, storeUnseenMS)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(swept) != 0 {
			t.Fatalf("store was swept unreachable while reports kept arriving: %+v", swept)
		}
		time.Sleep(40 * time.Millisecond)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM store WHERE id='s-report'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "reachable" {
		t.Fatalf("store state = %q, want reachable", state)
	}
}

// Requirement: absence-store is never absorbed by absence-host, includes the sole-copy artifact count,
// and opens a visible critical Problem when sole copies exist.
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
	if sev := ruleProblemSeverity(found.Rule, found.Value, contract.HostDiskCapacity{}); sev != contract.ProblemSeverityCritical {
		t.Fatalf("severity = %q, want critical", sev)
	}

	if err := rulesPass(context.Background(), e.app); err != nil {
		t.Fatalf("rulesPass: %v", err)
	}
	var pText, pSeverity, pState string
	if err := e.ownerStore.pool.QueryRow(e.ctx,
		`SELECT text, severity, state FROM problem WHERE cause='problem:store:s-sole:offline'`).Scan(&pText, &pSeverity, &pState); err != nil {
		t.Fatalf("query problem: %v", err)
	}
	if pState != "open" || pSeverity != "critical" || !strings.Contains(pText, "2 sole-copy artifacts") {
		t.Fatalf("problem = state:%q severity:%q text:%q", pState, pSeverity, pText)
	}
}
