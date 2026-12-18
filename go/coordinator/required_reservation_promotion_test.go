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

func TestReservationIntentPromotesWithDeclaration(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "promotion-host"
	secret := e.registerHost(t, host)
	task, _, run := seedWriterTask(t, e, "promotion", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, run, host)
	id := newID()
	in := requiredReservationIntent{ArtifactID: id, ExecutionID: run, ProjectID: "fleet", Name: "candidate.bundle", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original"}
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, in); return err }); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,execution_id,task_id,name,scope,state,role,required,content_hash,media_type,size) VALUES($1,'fleet',$2,$3,'candidate.bundle','prod','pending','original',false,$4,'application/octet-stream',12)`, id, run, task, in.Hash)
	code, body := e.callJSON(t, "POST", contract.RouteArtifactsDeclare.Path, contract.ArtifactDeclareRequest{HostId: host, ExecutionId: run, Name: in.Name}, map[string]string{"Authorization": "Bearer " + secret})
	if code != 200 {
		t.Fatalf("declare status=%d body=%v", code, body)
	}
	in.Required = true
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		found, same, err := matchRequiredReservationIntent(q, in)
		if err != nil {
			return err
		}
		if !found || !same {
			t.Errorf("declaration did not atomically promote intent")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReservationPromotionDuringStoreAndRetry(t *testing.T) {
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
	if code := call(contract.RouteArtifactsDeclare.Path, contract.ArtifactDeclareRequest{HostId: host, ExecutionId: run, Name: req.Name}); code != 200 {
		t.Fatalf("declaration status=%d", code)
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
	var required, intentRequired bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT a.required,(i.identity->>'required')::boolean FROM artifact a JOIN required_reservation_intent i ON i.artifact_id=a.id WHERE a.id=$1`, id).Scan(&required, &intentRequired); err != nil || !required || !intentRequired {
		t.Fatalf("promotion artifact=%v intent=%v err=%v", required, intentRequired, err)
	}
	if code := call(contract.RouteArtifactsReserve.Path, req); code != 200 {
		t.Fatalf("same request retry after promotion status=%d", code)
	}
	server.mu.Lock()
	uploads := server.uploads
	server.mu.Unlock()
	if uploads != 1 {
		t.Fatalf("uploads=%d", uploads)
	}
}
