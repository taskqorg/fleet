package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Requirement: the store host's verified report settles the copy and the artifact without the global write lane; only an
// execution waiting on artifacts still takes it (to finish). Risk: P-2874, the report waited ~14 s for the in-process
// GLOBAL queue (tx.queue-wait.global) behind another writer although it changed only the copy and the artifact.
func TestArtifactVerifiedSettlesWithoutGlobalLane(t *testing.T) {
	e := openTestCoordinator(t, false)
	store := &fakeS3{objects: map[string]int64{}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	keys := t.TempDir()
	old := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = old })
	if err := os.WriteFile(filepath.Join(keys, "s-lane.key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	storeSecret := e.registerHost(t, "h-store")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, state) VALUES ('s-lane', 'h-store', 'fleet', $1, 'reachable')`, srv.URL)
	exec(`INSERT INTO execution (id, kind, state, host_id, project_id, started_at, data, observation, config_ref)
		VALUES ('x-lane-run', 'host_job', 'running', 'h-store', 'hello-world', now(), '{}', 'confirmed', '{}')`)
	hash := strings.Repeat("ab", 32)
	reserve := func(id string) {
		exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state)
			VALUES ($1, 'hello-world', 'prod', $2, 10, 'text/plain', $1, 'x-lane-run', 'pending')`, id, hash)
		exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, staging_key, lease_expires_at)
			VALUES ($1, 's-lane', 'hello-world', 'pending', 'hello-world/prod/.pending/' || $1 || '.s-lane', now() + interval '1 hour')`, id)
		store.put("/fleet/hello-world/prod/.pending/"+id+".s-lane", 10)
	}
	verified := func(id string) chan doc {
		out := make(chan doc, 1)
		go func() {
			code, reply := e.callJSON(t, "POST", "/api/hosts/artifacts/verified",
				doc{"hostId": "h-store", "artifactId": id, "storeId": "s-lane", "sha256": hash, "stagingKey": "hello-world/prod/.pending/" + id + ".s-lane"},
				map[string]string{"Authorization": "Bearer " + storeSecret})
			reply["code"] = code
			out <- reply
		}()
		return out
	}
	artifactState := func(id string) (s string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM artifact WHERE id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	release, held := make(chan struct{}), make(chan struct{})
	go func() {
		e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { close(held); <-release; return nil })
	}()
	<-held
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	// A run that is not waiting: the report finishes while another writer holds GLOBAL.
	reserve("a-lane-run-0001")
	select {
	case r := <-verified("a-lane-run-0001"):
		if r["code"] != 200 || r["state"] != "stored" {
			t.Fatalf("verified = %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("verified report waited for the GLOBAL lane")
	}
	if s := artifactState("a-lane-run-0001"); s != "stored" {
		t.Fatalf("artifact %s, want stored", s)
	}

	// Host removal holds the store host's lock: the report waits for it, then finds the copy as removal left it.
	reserve("a-lane-host-0001")
	hostHeld, hostRelease := make(chan struct{}), make(chan struct{})
	go func() {
		e.app.store.Write(e.ctx, nil, []string{"host:h-store"}, func(*Request) error { close(hostHeld); <-hostRelease; return nil })
	}()
	<-hostHeld
	hostDone := verified("a-lane-host-0001")
	select {
	case r := <-hostDone:
		t.Fatalf("report settled while the store host's lock was held: %v", r)
	case <-time.After(500 * time.Millisecond):
	}
	close(hostRelease)
	if r := <-hostDone; r["code"] != 200 || r["state"] != "stored" {
		t.Fatalf("report after the host lock = %v", r)
	}

	// A run waiting on artifacts still settles under GLOBAL: the report answers once the lane is free.
	exec(`UPDATE execution SET state='waiting', wait_reason='artifacts', data='{"declaredArtifacts":[]}' WHERE id='x-lane-run'`)
	reserve("a-lane-wait-0001")
	done := verified("a-lane-wait-0001")
	select {
	case r := <-done:
		t.Fatalf("waiting run settled while GLOBAL was held: %v", r)
	case <-time.After(500 * time.Millisecond):
	}
	if s := artifactState("a-lane-wait-0001"); s != "stored" {
		t.Fatalf("waiting run's artifact %s, want stored before the settle", s)
	}
	close(release)
	if r := <-done; r["code"] != 200 || r["state"] != "stored" {
		t.Fatalf("waiting run verified = %v", r)
	}
}
