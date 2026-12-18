package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// This exercises only stable caller-supplied IDs. It does not establish a
// complete inventory or connect the intent to task acceptance.
func TestRequiredReservationRouteBeforeAndAfterIO(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "p3985-intent-route-host"
	const storeID = "p3985-intent-route-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	var calls, puts atomic.Int64
	var present atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method {
		case "HEAD":
			if !present.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case "PUT":
			puts.Add(1)
			present.Store(true)
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	task, _, run := seedWriterTask(t, e, "intent route", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, storeID, host, srv.URL)
	id := newID()
	yes := true
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "empty.txt", MediaType: "text/plain", Sha256: emptySHA256, Size: 0, Required: &yes}
	send := func() int {
		code, _ := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, map[string]string{"Authorization": "Bearer " + secret})
		return code
	}
	read := func() (int, int) {
		var intents, arts int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM required_reservation_intent WHERE artifact_id=$1),(SELECT count(*) FROM artifact WHERE id=$1)`, id).Scan(&intents, &arts); err != nil {
			t.Fatal(err)
		}
		return intents, arts
	}
	req.Sha256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if code := send(); code != http.StatusBadRequest || calls.Load() != 0 {
		t.Fatalf("invalid empty hash status=%d calls=%d", code, calls.Load())
	}
	if intents, arts := read(); intents != 0 || arts != 0 {
		t.Fatalf("invalid request intent=%d artifacts=%d", intents, arts)
	}
	req.Sha256 = emptySHA256
	if code := send(); code == 200 || calls.Load() != 0 {
		t.Fatalf("before network status=%d calls=%d", code, calls.Load())
	}
	if intents, arts := read(); intents != 1 || arts != 0 {
		t.Fatalf("before network intent=%d artifacts=%d", intents, arts)
	}
	if err := os.WriteFile(filepath.Join(storeSecretsDir, storeID+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if code := send(); code == 200 || puts.Load() != 1 || !present.Load() {
		t.Fatalf("after PUT status=%d puts=%d present=%v", code, puts.Load(), present.Load())
	}
	if intents, arts := read(); intents != 1 || arts != 0 {
		t.Fatalf("after unknown PUT intent=%d artifacts=%d", intents, arts)
	}
	before := calls.Load()
	if code := send(); code != http.StatusServiceUnavailable {
		t.Fatalf("unknown outcome retry status=%d", code)
	}
	if calls.Load() != before {
		t.Fatal("unknown outcome retried network")
	}
	var active bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT initiating FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&active); err != nil || !active {
		t.Fatalf("unknown claim=%v err=%v", active, err)
	}
	_ = task

}

func TestRequiredReservationWithoutClientIDDoesNotMergeAttempts(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "p3985-noid-host"
	const storeID = "p3985-noid-store"
	secret := e.registerHost(t, host)
	oldDir, oldLoc := storeSecretsDir, defaultLocations
	storeSecretsDir = t.TempDir()
	defaultLocations = []string{host}
	t.Cleanup(func() { storeSecretsDir = oldDir; defaultLocations = oldLoc })
	var present atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "HEAD":
			if !present.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", "0")
		case "PUT":
			present.Store(true)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	_, _, run := seedWriterTask(t, e, "intent without client id", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, storeID, host, srv.URL)
	yes := true
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, Name: "empty.txt", MediaType: "text/plain", Sha256: emptySHA256, Size: 0, Required: &yes}
	send := func() (int, map[string]any) {
		return e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, map[string]string{"Authorization": "Bearer " + secret})
	}
	for i := 0; i < 2; i++ {
		if code, _ := send(); code == 200 {
			t.Fatal("missing credentials unexpectedly succeeded")
		}
	}
	var pending, confirmed int
	check := func() {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE state='pending'), count(*) FILTER (WHERE state='confirmed') FROM required_reservation_intent WHERE execution_id=$1`, run).Scan(&pending, &confirmed); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if pending != 2 || confirmed != 0 {
		t.Fatalf("two indistinguishable failed attempts: pending=%d confirmed=%d", pending, confirmed)
	}
	if err := os.WriteFile(filepath.Join(storeSecretsDir, storeID+".key"), []byte(`{"accessKeyId":"k","secretAccessKey":"s"}`), 0600); err != nil {
		t.Fatal(err)
	}
	code, body := send()
	if code != 200 {
		t.Fatalf("third reserve status=%d body=%v", code, body)
	}
	id, ok := body["artifactId"].(string)
	if !ok || id == "" {
		t.Fatalf("missing server generated id: %v", body)
	}
	check()
	if pending != 2 || confirmed != 1 {
		t.Fatalf("success must not resolve other attempts: pending=%d confirmed=%d", pending, confirmed)
	}
	req.ArtifactId = &id
	if code, _ := send(); code != 200 {
		t.Fatalf("explicit same ID replay status=%d", code)
	}
	check()
	if pending != 2 || confirmed != 1 {
		t.Fatalf("explicit replay changed receipts: pending=%d confirmed=%d", pending, confirmed)
	}
	req.Sha256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if code, _ := send(); code != http.StatusConflict {
		t.Fatalf("changed identity replay status=%d", code)
	}
	// A verifier racing another initiator must not release that initiator's
	// claim. This synthetic state isolates the guarded update.
	lifecycleSQL(t, e, `UPDATE required_reservation_intent SET state='pending',initiating=true WHERE artifact_id=$1`, id)
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		n, err := q.db().RequiredReservationIntentConfirm(q.ctx(), db.RequiredReservationIntentConfirmParams{ArtifactID: id, OwnClaim: false})
		if err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("verifier released active claim")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var active bool
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT initiating,state FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&active, &state); err != nil || !active || state != "pending" {
		t.Fatalf("verifier changed claim=%v state=%s err=%v", active, state, err)
	}
}
