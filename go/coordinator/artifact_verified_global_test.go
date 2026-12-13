package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Requirement: the store host's verified report commits the reservation without the GLOBAL lane (P-2874: the report waited
// ~14 s in the GLOBAL queue for a copy and artifact write that touches only its own rows). With GLOBAL occupied the report
// still stores the artifact; a run that is not waiting on artifacts needs no execution settlement; a stale report after
// the staging key changed leaves the new reservation untouched.
func TestArtifactVerifiedCommitsWithGlobalOccupied(t *testing.T) {
	e := openTestCoordinator(t, false)
	store := &fakeS3{objects: map[string]int64{}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	keys := t.TempDir()
	old := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = old })
	if err := os.WriteFile(filepath.Join(keys, "s-vg.key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.registerHost(t, "h-up")
	storeSecret := e.registerHost(t, "h-store")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state) VALUES ('s-vg', 'h-store', 'fleet', $1, 'reachable')`, srv.URL)
	exec(`INSERT INTO execution (id, kind, state, host_id, project_id, started_at, data, observation, config_ref)
		VALUES ('x-vg', 'host_job', 'running', 'h-up', 'hello-world', now(), '{}', 'confirmed', '{}')`)
	hash := strings.Repeat("cd", 32)
	staging := "hello-world/prod/.pending/a-vg-0001.s-vg"
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state)
		VALUES ('a-vg-0001', 'hello-world', 'prod', $1, 10, 'text/plain', 'a-vg-0001', 'x-vg', 'pending')`, hash)
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, staging_key, lease_expires_at)
		VALUES ('a-vg-0001', 's-vg', 'hello-world', 'pending', $1, now() + interval '1 hour')`, staging)
	store.put("/fleet/"+staging, 10)
	report := func(key string) (int, doc) {
		return e.callJSON(t, "POST", "/api/hosts/artifacts/verified",
			doc{"hostId": "h-store", "artifactId": "a-vg-0001", "storeId": "s-vg", "sha256": hash, "stagingKey": key},
			map[string]string{"Authorization": "Bearer " + storeSecret})
	}
	// Stale: another staging key than the reservation's.
	if code, reply := report(staging + ".old"); code != 200 || reply["state"] != "unknown" {
		t.Fatalf("stale report = %d %v", code, reply)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM artifact_copy WHERE artifact_id='a-vg-0001'`).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("copy after stale report = %q %v", state, err)
	}

	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { close(held); <-release; return nil })
	}()
	<-held
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	reply := make(chan doc, 1)
	go func() {
		code, r := report(staging)
		if code != 200 {
			r = doc{"state": code}
		}
		reply <- r
	}()
	select {
	case r := <-reply:
		if r["state"] != "stored" {
			t.Fatalf("report with GLOBAL occupied = %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("verified report waited for the GLOBAL lane")
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.state FROM artifact_copy c JOIN artifact a ON a.id=c.artifact_id WHERE a.id='a-vg-0001' AND a.state='stored'`).Scan(&state); err != nil || state != "verified" {
		t.Fatalf("copy/artifact after report = %q %v", state, err)
	}
	if !store.has("/fleet/hello-world/prod/"+hash) || store.has("/fleet/"+staging) {
		t.Fatal("promotion or staging cleanup missing")
	}
	// Replay after the commit: idempotent.
	if code, r := report(staging); code != 200 || r["state"] != "verified" {
		t.Fatalf("replay = %d %v", code, r)
	}

	// A run waiting on this required artifact settles after the commit (the state is a column, not in the data).
	exec(`INSERT INTO execution (id, kind, state, host_id, project_id, started_at, data, observation, config_ref)
		VALUES ('x-vg-wait', 'host_job', 'waiting', 'h-up', 'hello-world', now(),
		'{"waitReason":"artifacts","declaredArtifacts":["a-vg-0002"]}', 'confirmed', '{}')`)
	hash2 := strings.Repeat("ef", 32)
	staging2 := "hello-world/prod/.pending/a-vg-0002.s-vg"
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state, required)
		VALUES ('a-vg-0002', 'hello-world', 'prod', $1, 10, 'text/plain', 'a-vg-0002', 'x-vg-wait', 'pending', true)`, hash2)
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, staging_key, lease_expires_at)
		VALUES ('a-vg-0002', 's-vg', 'hello-world', 'pending', $1, now() + interval '1 hour')`, staging2)
	store.put("/fleet/"+staging2, 10)
	if code, r := e.callJSON(t, "POST", "/api/hosts/artifacts/verified",
		doc{"hostId": "h-store", "artifactId": "a-vg-0002", "storeId": "s-vg", "sha256": hash2, "stagingKey": staging2},
		map[string]string{"Authorization": "Bearer " + storeSecret}); code != 200 || r["state"] != "stored" {
		t.Fatalf("waiting-run report = %d %v", code, r)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM execution WHERE id='x-vg-wait'`).Scan(&state); err != nil || state == "waiting" {
		t.Fatalf("waiting run after its artifact stored = %q %v", state, err)
	}
}
