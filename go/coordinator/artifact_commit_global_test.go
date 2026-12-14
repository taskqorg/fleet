package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Requirement: the store host's own commit of a single-part upload renews only its copy's lease, so it runs under the
// reservation's execution, object and host locks and not the GLOBAL lane (P-3017: the commit waited ~12-17 s in GLOBAL
// for a one-row write). With GLOBAL occupied it still answers verifying with the verification; a replay is idempotent.
func TestArtifactCommitColocatedWithGlobalOccupied(t *testing.T) {
	e := openTestCoordinator(t, false)
	store := &fakeS3{objects: map[string]int64{}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	keys := t.TempDir()
	old := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = old })
	if err := os.WriteFile(filepath.Join(keys, "s-cg.key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := e.registerHost(t, "h-store")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state) VALUES ('s-cg', 'h-store', 'fleet', $1, 'reachable')`, srv.URL)
	exec(`INSERT INTO execution (id, kind, state, host_id, project_id, started_at, data, observation, config_ref)
		VALUES ('x-cg', 'host_job', 'running', 'h-store', 'hello-world', now(), '{}', 'confirmed', '{}')`)
	staging := "hello-world/prod/.pending/a-cg-0001.s-cg"
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state)
		VALUES ('a-cg-0001', 'hello-world', 'prod', $1, 10, 'text/plain', 'a-cg-0001', 'x-cg', 'pending')`, strings.Repeat("ab", 32))
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, staging_key, lease_expires_at)
		VALUES ('a-cg-0001', 's-cg', 'hello-world', 'pending', $1, now() + interval '1 second')`, staging)
	store.put("/fleet/"+staging, 10)

	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { close(held); <-release; return nil })
	}()
	<-held
	released := false
	unlock := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(unlock)
	commit := func() (int, doc) {
		return e.callJSON(t, "POST", "/api/hosts/artifacts/commit",
			doc{"hostId": "h-store", "artifactId": "a-cg-0001", "storeId": "s-cg", "parts": []any{}},
			map[string]string{"Authorization": "Bearer " + secret})
	}
	reply := make(chan doc, 1)
	go func() {
		code, r := commit()
		if code != 200 {
			r = doc{"state": code}
		}
		reply <- r
	}()
	select {
	case r := <-reply:
		if r["state"] != "verifying" || r["verify"] == nil {
			t.Fatalf("commit with GLOBAL occupied = %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("commit waited for the GLOBAL lane")
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var fresh bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT lease_expires_at > now() + interval '30 seconds' FROM artifact_copy WHERE artifact_id='a-cg-0001'`).Scan(&fresh); err != nil || !fresh {
		t.Fatalf("lease after commit renewed = %v %v", fresh, err)
	}
	if code, r := commit(); code != 200 || r["state"] != "verifying" {
		t.Fatalf("replay = %d %v", code, r)
	}
}
