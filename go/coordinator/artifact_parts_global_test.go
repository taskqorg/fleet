package main

import (
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Requirement: POST /api/hosts/artifacts/parts renews the active upload lease without waiting on the GLOBAL lane
// (P-3025: parts requests waited 8-13 s in tx.queue-wait.global), preserves host authorization, supported part bounds
// (1..10000, max 64) and presigned URLs, and fences lease updates to the exact live reservation so concurrent commit,
// retries, expiry and cleanup cannot be clobbered.
func TestArtifactPartsRenewsLeaseWithoutGlobal(t *testing.T) {
	e := openTestCoordinator(t, false)
	store := &fakeS3{objects: map[string]int64{}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	keys := t.TempDir()
	old := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = old })
	if err := os.WriteFile(filepath.Join(keys, "s-pg.key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	upSecret := e.registerHost(t, "h-up")
	storeSecret := e.registerHost(t, "h-store")
	otherSecret := e.registerHost(t, "h-other")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO store (id, host_id, bucket, endpoint, local_endpoint, state)
		VALUES ('s-pg', 'h-store', 'fleet', $1, 'http://127.0.0.1:19000', 'reachable')`, srv.URL)
	exec(`INSERT INTO execution (id, kind, state, host_id, project_id, started_at, data, observation, config_ref)
		VALUES ('x-pg', 'host_job', 'running', 'h-up', 'hello-world', now(), '{}', 'confirmed', '{}')`)
	hash := strings.Repeat("ab", 32)
	staging := "hello-world/prod/.pending/a-pg-0001.s-pg"
	uploadID := "up-pg-0001"
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state)
		VALUES ('a-pg-0001', 'hello-world', 'prod', $1, 10, 'text/plain', 'a-pg-0001', 'x-pg', 'pending')`, hash)
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, upload_id, staging_key, lease_expires_at)
		VALUES ('a-pg-0001', 's-pg', 'hello-world', 'pending', $1, $2, now() + interval '1 minute')`, uploadID, staging)

	leaseOf := func(id string) *time.Time {
		t.Helper()
		var ts *time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx,
			`SELECT lease_expires_at FROM artifact_copy WHERE artifact_id=$1 AND store_id='s-pg'`, id).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	partsCall := func(host, secret, id string, nums []int64) (int, doc) {
		return e.callJSON(t, "POST", "/api/hosts/artifacts/parts",
			doc{"hostId": host, "artifactId": id, "storeId": "s-pg", "partNumbers": nums},
			map[string]string{"Authorization": "Bearer " + secret})
	}

	// Host authorization: an unrelated host is rejected 403 and does not extend the lease.
	before := leaseOf("a-pg-0001")
	if code, r := partsCall("h-other", otherSecret, "a-pg-0001", []int64{1}); code != 403 {
		t.Fatalf("unauthorized host = %d %v, want 403", code, r)
	}
	if after := leaseOf("a-pg-0001"); !after.Equal(*before) {
		t.Fatalf("unauthorized host changed lease: %v -> %v", before, after)
	}

	// With GLOBAL occupied, parts succeeds, extends the lease, respects bounds (1..10000, cap 64), and presigns.
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { close(held); <-release; return nil })
	}()
	<-held
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unlock)

	nums := make([]int64, 0, 70)
	nums = append(nums, 0, -5, 10001)
	for i := int64(1); i <= 66; i++ {
		nums = append(nums, i)
	}
	type callRes struct {
		code int
		body doc
	}
	replyCh := make(chan callRes, 1)
	go func() {
		code, body := partsCall("h-up", upSecret, "a-pg-0001", nums)
		replyCh <- callRes{code, body}
	}()
	var res callRes
	select {
	case res = <-replyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("parts request waited for the GLOBAL lane")
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res.code != 200 || res.body["storeId"] != "s-pg" {
		t.Fatalf("parts with GLOBAL occupied = %d %v", res.code, res.body)
	}
	parts, _ := res.body["parts"].([]any)
	if len(parts) != 64 {
		t.Fatalf("parts len = %d, want 64", len(parts))
	}
	first, _ := parts[0].(map[string]any)
	if first["partNumber"] != float64(1) {
		t.Fatalf("first partNumber = %v, want 1", first["partNumber"])
	}
	u, err := url.Parse(first["url"].(string))
	if err != nil || !strings.HasSuffix(u.Path, "/fleet/"+staging) ||
		u.Query().Get("uploadId") != uploadID || u.Query().Get("partNumber") != "1" {
		t.Fatalf("unexpected presigned url: %v (%v)", first["url"], err)
	}
	if after := leaseOf("a-pg-0001"); after == nil || !after.After(before.Add(30*time.Minute)) {
		t.Fatalf("lease not extended: before=%v after=%v", before, after)
	}

	// Store host also succeeds on a copying reservation and receives loopback URLs.
	stagingCopy := "hello-world/prod/.pending/a-pg-copy.s-pg"
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state)
		VALUES ('a-pg-copy', 'hello-world', 'prod', $1, 10, 'text/plain', 'a-pg-copy', 'x-pg', 'stored')`, hash)
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, upload_id, staging_key, lease_expires_at)
		VALUES ('a-pg-copy', 's-pg', 'hello-world', 'copying', 'up-copy-1', $1, now() + interval '1 minute')`, stagingCopy)
	if code, body := partsCall("h-store", storeSecret, "a-pg-copy", []int64{2}); code != 200 {
		t.Fatalf("store host copying parts = %d %v", code, body)
	} else {
		cp, _ := body["parts"].([]any)
		p0, _ := cp[0].(map[string]any)
		if !strings.HasPrefix(p0["url"].(string), "http://127.0.0.1:19000/") {
			t.Fatalf("store host url = %v, want loopback endpoint", p0["url"])
		}
	}

	// Reservation fencing: mismatched uploadId or stagingKey returns 409 and leaves lease unchanged.
	curLease := leaseOf("a-pg-0001")
	if err := renewUploadLease(e.ctx, e.app, "a-pg-0001", "s-pg", "up-other", staging); err == nil {
		t.Fatal("mismatched uploadId succeeded")
	}
	if err := renewUploadLease(e.ctx, e.app, "a-pg-0001", "s-pg", uploadID, staging+".other"); err == nil {
		t.Fatal("mismatched stagingKey succeeded")
	}
	if after := leaseOf("a-pg-0001"); !after.Equal(*curLease) {
		t.Fatalf("mismatched renewal mutated lease: %v -> %v", curLease, after)
	}

	// Concurrency with commit: while a writer holds the artifact_copy row lock and clears upload_id (commit),
	// renewUploadLease waits on the row lock, sees upload_id cleared, returns 409, and preserves commit's lease.
	rowLocked, commitNow := make(chan struct{}), make(chan struct{})
	commitDone := make(chan error, 1)
	commitLease := time.Now().Add(45 * time.Minute).UTC().Truncate(time.Microsecond)
	go func() {
		commitDone <- e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			if _, err := q.tx.Exec(q.ctx(),
				`UPDATE artifact_copy SET upload_id=NULL, lease_expires_at=$1 WHERE artifact_id='a-pg-0001' AND store_id='s-pg'`,
				commitLease); err != nil {
				return err
			}
			close(rowLocked)
			<-commitNow
			return nil
		})
	}()
	<-rowLocked
	renewErrCh := make(chan error, 1)
	go func() {
		renewErrCh <- renewUploadLease(e.ctx, e.app, "a-pg-0001", "s-pg", uploadID, staging)
	}()
	close(commitNow)
	if err := <-commitDone; err != nil {
		t.Fatal(err)
	}
	var he *HTTPError
	if err := <-renewErrCh; err == nil || !asHTTP(err, &he) || he.Code != 409 {
		t.Fatalf("renew racing with commit = %v, want 409", err)
	}
	if after := leaseOf("a-pg-0001"); after == nil || !after.Equal(commitLease) {
		t.Fatalf("renew after commit overwrote lease: got %v, want %v", after, commitLease)
	}
	if code, body := partsCall("h-up", upSecret, "a-pg-0001", []int64{1}); code != 409 {
		t.Fatalf("parts after commit = %d %v, want 409", code, body)
	}

	// Expiry: once expireLeases fails an upload, renewal and parts return 409 and leave lease_expires_at NULL.
	exec(`INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, execution_id, state)
		VALUES ('a-pg-exp', 'hello-world', 'prod', $1, 10, 'text/plain', 'a-pg-exp', 'x-pg', 'pending')`, hash)
	exec(`INSERT INTO artifact_copy (artifact_id, store_id, project_id, state, upload_id, staging_key, lease_expires_at)
		VALUES ('a-pg-exp', 's-pg', 'hello-world', 'pending', 'up-exp-1', 'hello-world/prod/.pending/a-pg-exp.s-pg', now() - interval '1 minute')`)
	if err := expireLeases(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if err := renewUploadLease(e.ctx, e.app, "a-pg-exp", "s-pg", "up-exp-1", "hello-world/prod/.pending/a-pg-exp.s-pg"); err == nil {
		t.Fatal("expired copy renewal succeeded")
	}
	if after := leaseOf("a-pg-exp"); after != nil {
		t.Fatalf("expired copy lease = %v, want nil", after)
	}
	if code, body := partsCall("h-up", upSecret, "a-pg-exp", []int64{1}); code != 409 {
		t.Fatalf("parts on expired copy = %d %v, want 409", code, body)
	}

	// Cleanup/tombstone: tombstoning the artifact rejects lease renewal and parts without mutating lease.
	tombLease := leaseOf("a-pg-copy")
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), `SELECT set_config('fleet.deleted', 'on', true)`); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE artifact SET tombstoned_at=now() WHERE id='a-pg-copy'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := renewUploadLease(e.ctx, e.app, "a-pg-copy", "s-pg", "up-copy-1", stagingCopy); err == nil {
		t.Fatal("tombstoned artifact renewal succeeded")
	}
	if after := leaseOf("a-pg-copy"); !after.Equal(*tombLease) {
		t.Fatalf("tombstoned renewal mutated lease: %v -> %v", tombLease, after)
	}
	if code, body := partsCall("h-store", storeSecret, "a-pg-copy", []int64{1}); code != 404 {
		t.Fatalf("parts on tombstoned artifact = %d %v, want 404", code, body)
	}
}
