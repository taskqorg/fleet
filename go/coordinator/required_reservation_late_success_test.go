package main

import (
	"bytes"
	"fleet/contract"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReservationLateSuccessClearsDiagnostic(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	host, sid := "promote-race-"+newID(), "promote-store-"+newID()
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
	_, _, run := seedWriterTask(t, e, "promotion race", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	optional := false
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "candidate.bundle", MediaType: "application/octet-stream", Sha256: strings.Repeat("d", 64), Size: 10, Required: &optional}
	call := func(path string, body any) int {
		r := httptest.NewRequest("POST", path, bytes.NewReader(jsonBytes(body)))
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		e.app.routes().ServeHTTP(w, r)
		return w.Code
	}
	first := make(chan int, 1)
	go func() { first <- call(contract.RouteArtifactsReserve.Path, req) }()
	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reserve did not reach store")
	}
	lifecycleSQL(t, e, `UPDATE required_reservation_intent SET initiation_started_at=now()-interval '31 minutes' WHERE artifact_id=$1`, id)
	if code := call(contract.RouteArtifactsReserve.Path, req); code != 409 {
		t.Fatalf("overdue retry status=%d", code)
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "problem:artifact-reservation:"+id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("open diagnostic=%d err=%v", count, err)
	}
	release()
	select {
	case code := <-first:
		if code != 200 {
			t.Fatalf("first reserve status=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reserve blocked")
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "problem:artifact-reservation:"+id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("diagnostic remains open=%d err=%v", count, err)
	}
	if code := call(contract.RouteArtifactsReserve.Path, req); code != 200 {
		t.Fatalf("retry after success status=%d", code)
	}
	server.mu.Lock()
	uploads := server.uploads
	server.mu.Unlock()
	if uploads != 1 {
		t.Fatalf("uploads=%d", uploads)
	}
}

func TestReservationAuditWithoutRetryThenLateSuccess(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	host, sid := "promote-race-"+newID(), "promote-store-"+newID()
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
	_, _, run := seedWriterTask(t, e, "promotion race", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	optional := false
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "candidate.bundle", MediaType: "application/octet-stream", Sha256: strings.Repeat("d", 64), Size: 10, Required: &optional}
	call := func(path string, body any) int {
		r := httptest.NewRequest("POST", path, bytes.NewReader(jsonBytes(body)))
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		e.app.routes().ServeHTTP(w, r)
		return w.Code
	}
	first := make(chan int, 1)
	go func() { first <- call(contract.RouteArtifactsReserve.Path, req) }()
	select {
	case <-server.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reserve did not reach store")
	}
	lifecycleSQL(t, e, `UPDATE required_reservation_intent SET initiation_started_at=now()-interval '31 minutes' WHERE artifact_id=$1`, id)
	for i := 0; i < 2; i++ {
		if err := auditReservationStalls(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "problem:artifact-reservation:"+id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("open diagnostic=%d err=%v", count, err)
	}
	release()
	select {
	case code := <-first:
		if code != 200 {
			t.Fatalf("first reserve status=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reserve blocked")
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, "problem:artifact-reservation:"+id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("diagnostic remains open=%d err=%v", count, err)
	}
	if code := call(contract.RouteArtifactsReserve.Path, req); code != 200 {
		t.Fatalf("retry after success status=%d", code)
	}
	server.mu.Lock()
	uploads := server.uploads
	server.mu.Unlock()
	if uploads != 1 {
		t.Fatalf("uploads=%d", uploads)
	}
}
