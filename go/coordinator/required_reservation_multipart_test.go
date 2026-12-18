package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
)

// intentMultipartStore models only the S3 calls made by these route tests.
type intentMultipartStore struct {
	mu          sync.Mutex
	objects     map[string]int64
	uploads     int
	aborts      int
	barrier     chan struct{}
	entered     chan struct{}
	blockCreate bool
	failCreate  bool
}

func (s *intentMultipartStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	switch {
	case r.Method == "POST" && r.URL.Query().Has("uploads"):
		s.uploads++
		n := s.uploads
		barrier := s.barrier
		blocked := s.blockCreate
		if blocked && n == 1 {
			close(s.entered)
		}
		fail := s.failCreate
		s.mu.Unlock()
		if blocked {
			select {
			case <-barrier:
			case <-time.After(5 * time.Second):
			}
		}
		if fail {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>upload-%d</UploadId></InitiateMultipartUploadResult>", n)
	case r.Method == "POST" && r.URL.Query().Has("uploadId"):
		s.objects[r.URL.Path] = 10
		s.mu.Unlock()
		fmt.Fprint(w, "<CompleteMultipartUploadResult/>")
	case r.Method == "HEAD":
		n, ok := s.objects[r.URL.Path]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(n))
	case r.Method == "PUT":
		src, _ := url.PathUnescape(r.Header.Get("x-amz-copy-source"))
		n, ok := s.objects["/"+strings.TrimPrefix(src, "/")]
		if ok {
			s.objects[r.URL.Path] = n
		}
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, "<CopyObjectResult/>")
	case r.Method == "DELETE" && r.URL.Query().Has("uploadId"):
		s.aborts++
		s.mu.Unlock()
		w.WriteHeader(204)
	case r.Method == "DELETE":
		delete(s.objects, r.URL.Path)
		s.mu.Unlock()
		w.WriteHeader(204)
	default:
		s.mu.Unlock()
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestRequiredIntentMultipartVerifiedOnly(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "intent-multipart-host"
	const sid = "intent-multipart-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	server := &intentMultipartStore{objects: map[string]int64{}}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(storeSecretsDir, sid+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, run := seedWriterTask(t, e, "multipart intent", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	yes := true
	hash := strings.Repeat("a", 64)
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "required.bin", MediaType: "application/octet-stream", Sha256: hash, Size: 10, Required: &yes}
	auth := map[string]string{"Authorization": "Bearer " + secret}
	status := func() string {
		var s string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if code, b := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != 200 || b["state"] != "pending" {
		t.Fatalf("reserve=%d %v", code, b)
	}
	if s := status(); s != "pending" {
		t.Fatalf("reserve intent=%s", s)
	}
	storeID := sid
	commit := contract.ArtifactCommitRequest{HostId: host, ArtifactId: id, StoreId: &storeID, Parts: []contract.ArtifactPart{}}
	if code, b := e.callJSON(t, "POST", contract.RouteArtifactsCommit.Path, commit, auth); code != 200 || b["state"] != "verifying" {
		t.Fatalf("commit=%d %v", code, b)
	}
	if s := status(); s != "pending" {
		t.Fatalf("commit prematurely confirmed=%s", s)
	}
	var staging string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT staging_key FROM artifact_copy WHERE artifact_id=$1 AND store_id=$2`, id, sid).Scan(&staging); err != nil {
		t.Fatal(err)
	}
	stale := staging + ".stale"
	report := contract.ArtifactVerifiedRequest{HostId: host, StoreId: sid, ArtifactId: id, Sha256: &hash, StagingKey: &stale}
	if code, b := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, report, auth); code != 200 || b["state"] != "unknown" {
		t.Fatalf("stale=%d %v", code, b)
	}
	if s := status(); s != "pending" {
		t.Fatalf("stale report confirmed=%s", s)
	}
	report.StagingKey = &staging
	if code, b := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, report, auth); code != 200 || b["state"] != "stored" {
		t.Fatalf("verification=%d %v", code, b)
	}
	if s := status(); s != "confirmed" {
		t.Fatalf("verified intent=%s", s)
	}
	if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, report, auth); code != 200 {
		t.Fatalf("verification replay status=%d", code)
	}
	if s := status(); s != "confirmed" {
		t.Fatalf("verification replay intent=%s", s)
	}
}

// A stable ID admits one initiator without holding GLOBAL during network I/O.
func TestRequiredIntentMultipartConcurrentOneInitiator(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "intent-race-host"
	const sid = "intent-race-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	server := &intentMultipartStore{objects: map[string]int64{}, barrier: make(chan struct{}), entered: make(chan struct{}), blockCreate: true}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	var once sync.Once
	release := func() { once.Do(func() { close(server.barrier) }) }
	t.Cleanup(release)
	if err := os.WriteFile(filepath.Join(storeSecretsDir, sid+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, run := seedWriterTask(t, e, "multipart race", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	yes := true
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "required.bin", MediaType: "application/octet-stream", Sha256: strings.Repeat("b", 64), Size: 10, Required: &yes}
	call := func() int {
		r := httptest.NewRequest("POST", contract.RouteArtifactsReserve.Path, bytes.NewReader(jsonBytes(req)))
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		e.app.routes().ServeHTTP(w, r)
		return w.Code
	}
	first := make(chan int, 1)
	go func() { first <- call() }()
	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first did not reach network")
	}
	global := make(chan error, 1)
	go func() { global <- e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { return nil }) }()
	select {
	case err := <-global:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("network held GLOBAL")
	}
	if code := call(); code != http.StatusServiceUnavailable {
		t.Fatalf("concurrent reserve=%d want 503", code)
	}
	server.mu.Lock()
	uploads, aborts := server.uploads, server.aborts
	server.mu.Unlock()
	if uploads != 1 || aborts != 0 {
		t.Fatalf("while blocked uploads=%d aborts=%d", uploads, aborts)
	}
	release()
	select {
	case code := <-first:
		if code != 200 {
			t.Fatalf("first status=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first stalled")
	}
	var intents, arts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM required_reservation_intent WHERE artifact_id=$1),(SELECT count(*) FROM artifact WHERE id=$1)`, id).Scan(&intents, &arts); err != nil {
		t.Fatal(err)
	}
	if intents != 1 || arts != 1 {
		t.Fatalf("intents=%d artifacts=%d", intents, arts)
	}
	// Simulate a contender that read no artifact before the winner committed
	// but only acquired the claim afterward. It must not re-initiate.
	if err := claimReservationInitiation(e.ctx, e.app, id, true, nil); err == nil {
		t.Fatal("stale fresh-reservation claim succeeded")
	}
	// Likewise, an old recovery snapshot cannot restart the new copy.
	if err := claimReservationInitiation(e.ctx, e.app, id, false, nil); err == nil {
		t.Fatal("stale recovery claim succeeded")
	}
	var active bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT initiating FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&active); err != nil || active {
		t.Fatalf("stale claim did not roll back: active=%v err=%v", active, err)
	}
	if code := call(); code != 200 {
		t.Fatalf("existing reservation retry=%d", code)
	}
	server.mu.Lock()
	uploads = server.uploads
	server.mu.Unlock()
	if uploads != 1 {
		t.Fatalf("stale or existing retry initiated %d uploads", uploads)
	}
}

// A failed initiation is ambiguous even when HTTP says forbidden; never start
// another multipart or abort a possibly committed winner on a blind retry.
func TestRequiredIntentMultipartUnknownDoesNotRestart(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "intent-unknown-host"
	const sid = "intent-unknown-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	server := &intentMultipartStore{objects: map[string]int64{}, failCreate: true}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(storeSecretsDir, sid+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, run := seedWriterTask(t, e, "multipart unknown", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	yes := true
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "required.bin", MediaType: "application/octet-stream", Sha256: strings.Repeat("c", 64), Size: 10, Required: &yes}
	auth := map[string]string{"Authorization": "Bearer " + secret}
	if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code == 200 {
		t.Fatal("initiation unexpectedly succeeded")
	}
	if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != http.StatusServiceUnavailable {
		t.Fatalf("unknown retry status=%d", code)
	}
	server.mu.Lock()
	uploads, aborts := server.uploads, server.aborts
	server.mu.Unlock()
	var active bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT initiating FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&active); err != nil || !active {
		t.Fatalf("claim=%v err=%v", active, err)
	}
	if uploads != 1 || aborts != 0 {
		t.Fatalf("unknown outcome uploads=%d aborts=%d", uploads, aborts)
	}
}

func TestReservationMixedIdentityOneInitiator(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		firstRequired, secondRequired bool
		firstRole, secondRole         string
	}{
		{"required then optional", true, false, "original", "original"},
		{"optional then required", false, true, "original", "original"},
		{"original then thumbnail", false, false, "original", "thumbnail"},
		{"thumbnail then original", false, false, "thumbnail", "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			seedFleetReviewProject(t, e)
			host := "intent-mixed-" + newID()
			sid := "intent-store-" + newID()
			secret := e.registerHost(t, host)
			oldDir, oldLoc := storeSecretsDir, defaultLocations
			storeSecretsDir = t.TempDir()
			defaultLocations = []string{host}
			t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
			server := &intentMultipartStore{objects: map[string]int64{}, barrier: make(chan struct{}), entered: make(chan struct{}), blockCreate: true}
			srv := httptest.NewServer(server)
			t.Cleanup(srv.Close)
			var once sync.Once
			release := func() { once.Do(func() { close(server.barrier) }) }
			t.Cleanup(release)
			if err := os.WriteFile(filepath.Join(storeSecretsDir, sid+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
				t.Fatal(err)
			}
			_, _, run := seedWriterTask(t, e, "mixed identity", "deliver")
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
			lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
			id := newID()
			req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "required.bin", MediaType: "application/octet-stream", Sha256: strings.Repeat("d", 64), Size: 10, Required: &tc.firstRequired, Role: &tc.firstRole}
			call := func(b contract.ArtifactReserveRequest) int {
				r := httptest.NewRequest("POST", contract.RouteArtifactsReserve.Path, bytes.NewReader(jsonBytes(b)))
				r.Header.Set("Authorization", "Bearer "+secret)
				w := httptest.NewRecorder()
				e.app.routes().ServeHTTP(w, r)
				return w.Code
			}
			first := make(chan int, 1)
			go func() { first <- call(req) }()
			select {
			case <-server.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("first did not reach network")
			}
			contender := req
			contender.Required = &tc.secondRequired
			contender.Role = &tc.secondRole
			if code := call(contender); code != http.StatusConflict {
				t.Fatalf("mismatched contender=%d want 409", code)
			}
			server.mu.Lock()
			uploads := server.uploads
			server.mu.Unlock()
			if uploads != 1 {
				t.Fatalf("mismatched contender created %d uploads", uploads)
			}
			release()
			select {
			case code := <-first:
				if code != 200 {
					t.Fatalf("first status=%d", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("first stalled")
			}
			var required bool
			var role string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT required,role FROM artifact WHERE id=$1`, id).Scan(&required, &role); err != nil || required != tc.firstRequired || role != tc.firstRole {
				t.Fatalf("winner required=%v role=%s err=%v", required, role, err)
			}
			if code := call(req); code != 200 {
				t.Fatalf("winner exact retry=%d", code)
			}
		})
	}
}

func TestRequiredIntentUnknownEscalatesWithoutRetry(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "intent-unknown-host"
	const sid = "intent-unknown-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	server := &intentMultipartStore{objects: map[string]int64{}, failCreate: true}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(storeSecretsDir, sid+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, run := seedWriterTask(t, e, "multipart unknown", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	yes := true
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "required.bin", MediaType: "application/octet-stream", Sha256: strings.Repeat("c", 64), Size: 10, Required: &yes}
	auth := map[string]string{"Authorization": "Bearer " + secret}
	if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code == 200 {
		t.Fatal("initiation unexpectedly succeeded")
	}
	if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != http.StatusServiceUnavailable {
		t.Fatalf("unknown retry status=%d", code)
	}
	lifecycleSQL(t, e, `UPDATE required_reservation_intent SET initiation_started_at=now()-interval '31 minutes' WHERE artifact_id=$1`, id)
	for i := 0; i < 2; i++ {
		if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != http.StatusConflict {
			t.Fatalf("overdue retry %d status=%d", i, code)
		}
	}
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "problem:artifact-reservation:"+id).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("diagnostic problems=%d err=%v", problems, err)
	}
	server.mu.Lock()
	uploads, aborts := server.uploads, server.aborts
	server.mu.Unlock()
	var active bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT initiating FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&active); err != nil || !active {
		t.Fatalf("claim=%v err=%v", active, err)
	}
	if uploads != 1 || aborts != 0 {
		t.Fatalf("unknown outcome uploads=%d aborts=%d", uploads, aborts)
	}
}

func TestRequiredIntentStallAuditWithoutRetry(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "intent-unknown-host"
	const sid = "intent-unknown-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	server := &intentMultipartStore{objects: map[string]int64{}, failCreate: true}
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	if err := os.WriteFile(filepath.Join(storeSecretsDir, sid+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, run := seedWriterTask(t, e, "multipart unknown", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	yes := true
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "required.bin", MediaType: "application/octet-stream", Sha256: strings.Repeat("c", 64), Size: 10, Required: &yes}
	auth := map[string]string{"Authorization": "Bearer " + secret}
	if code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code == 200 {
		t.Fatal("initiation unexpectedly succeeded")
	}

	lifecycleSQL(t, e, `UPDATE required_reservation_intent SET initiation_started_at=now()-interval '31 minutes' WHERE artifact_id=$1`, id)
	for i := 0; i < 2; i++ {
		if err := auditReservationStalls(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	var problems int
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),coalesce(max(count),0) FROM problem WHERE cause=$1 AND state='open'`, "problem:artifact-reservation:"+id).Scan(&problems, &count); err != nil || problems != 1 || count != 1 {
		t.Fatalf("diagnostic problems=%d count=%d err=%v", problems, count, err)
	}
	server.mu.Lock()
	uploads, aborts := server.uploads, server.aborts
	server.mu.Unlock()
	var active bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT initiating FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&active); err != nil || !active {
		t.Fatalf("claim=%v err=%v", active, err)
	}
	if uploads != 1 || aborts != 0 {
		t.Fatalf("unknown outcome uploads=%d aborts=%d", uploads, aborts)
	}
}
