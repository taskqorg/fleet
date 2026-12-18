package main

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestReservationReceiptFollowsTaskCleanup(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const host = "intent-cleanup-host"
	const sid = "intent-cleanup-store"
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
	task, session, run := seedWriterTask(t, e, "multipart cleanup", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state) VALUES($1,$2,'fleet',$3,'reachable')`, sid, host, srv.URL)
	id := newID()
	required := false
	hash := strings.Repeat("a", 64)
	req := contract.ArtifactReserveRequest{HostId: host, ExecutionId: run, ArtifactId: &id, Name: "optional.bin", MediaType: "application/octet-stream", Sha256: hash, Size: 10, Required: &required}
	auth := map[string]string{"Authorization": "Bearer " + secret}
	status := func() string {
		var s string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM required_reservation_intent WHERE artifact_id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	owner := e.ownerHeaders()
	archive := "/api/ops/session_archive"
	if code, body := e.callJSON(t, "POST", archive, doc{"sessionId": session}, owner); code != 200 {
		t.Fatalf("archive status=%d body=%v", code, body)
	}
	deletePath := "/api/ops/object_delete"
	deleteBody := doc{"kind": "task", "id": task, "preview": true}
	if code, body := e.callJSON(t, "POST", deletePath, deleteBody, owner); code != 200 {
		t.Fatalf("delete preview before reserve status=%d body=%v", code, body)
	}
	if code, b := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code != 200 || b["state"] != "pending" {
		t.Fatalf("reserve=%d %v", code, b)
	}
	if s := status(); s != "pending" {
		t.Fatalf("reserve intent=%s", s)
	}
	if code, body := e.callJSON(t, "POST", deletePath, deleteBody, owner); code != 409 {
		t.Fatalf("delete preview with pending receipt status=%d body=%v", code, body)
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
	report := contract.ArtifactVerifiedRequest{HostId: host, StoreId: sid, ArtifactId: id, Sha256: &hash, StagingKey: &staging}
	if code, body := e.callJSON(t, "POST", contract.RouteArtifactsVerified.Path, report, auth); code != 200 || body["state"] != "stored" {
		t.Fatalf("verify=%d %v", code, body)
	}
	if got := status(); got != "confirmed" {
		t.Fatalf("verified receipt=%s", got)
	}
	if code, body := e.callJSON(t, "POST", deletePath, deleteBody, owner); code != 200 {
		t.Fatalf("delete preview with confirmed receipt status=%d body=%v", code, body)
	}
	deleteBody["preview"] = false
	if code, body := e.callJSON(t, "POST", deletePath, deleteBody, owner); code != 200 || body["deleted"] != true {
		t.Fatalf("delete with confirmed receipt status=%d body=%v", code, body)
	}
	if got := status(); got != "confirmed" {
		t.Fatalf("soft delete discarded receipt, got %s", got)
	}

	// Model a different store request that ended without a confirmed outcome.
	unknownTask, unknownSession, unknownRun := seedWriterTask(t, e, "unknown receipt cleanup", "deliver")
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2,state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, unknownRun, host)
	server.mu.Lock()
	server.failCreate = true
	server.mu.Unlock()
	unknownID := newID()
	req.ExecutionId, req.ArtifactId = unknownRun, &unknownID
	if code, body := e.callJSON(t, "POST", contract.RouteArtifactsReserve.Path, req, auth); code < 400 {
		t.Fatalf("failed store request status=%d body=%v", code, body)
	}
	if code, body := e.callJSON(t, "POST", archive, doc{"sessionId": unknownSession}, owner); code != 200 {
		t.Fatalf("archive with unresolved receipt status=%d body=%v", code, body)
	}
	readDeleted := func(read func(*Request) error) error {
		return e.ownerStore.Read(e.ctx, nil, func(q *Request) error {
			if err := showDeleted(q); err != nil {
				return err
			}
			return read(q)
		})
	}
	assertUnknown := func() {
		t.Helper()
		var state string
		var initiating, archived bool
		err := readDeleted(func(q *Request) error {
			return q.tx.QueryRow(q.ctx(), `SELECT i.state, i.initiating, s.archived_at IS NOT NULL
				FROM required_reservation_intent i JOIN execution e ON e.id=i.execution_id JOIN session s ON s.id=e.session_id
				WHERE i.artifact_id=$1`, unknownID).Scan(&state, &initiating, &archived)
		})
		if err != nil || state != "pending" || !initiating || !archived {
			t.Fatalf("unknown receipt after archive or cleanup: state=%s initiating=%v archived=%v err=%v", state, initiating, archived, err)
		}
	}
	assertUnknown()
	deleteBody["id"] = unknownTask
	if code, body := e.callJSON(t, "POST", deletePath, deleteBody, owner); code != 409 || !strings.Contains(fmt.Sprint(body["message"]), "required_reservation_intent") {
		t.Fatalf("delete with active claim status=%d body=%v", code, body)
	}
	// Exercise purge on a historical tombstone whose unresolved receipt remains.
	if err := e.ownerStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := showDeleted(q); err != nil {
			return err
		}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE task SET tombstoned_at=now() WHERE id=$1`, unknownTask); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE execution SET tombstoned_at=now() WHERE id=$1`, unknownRun)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The direct legacy delete statements must still hit the database fence.
	for _, deleteRun := range []func(*Request) error{
		func(q *Request) error { return q.db().SystemReadsDelete(q.ctx(), []string{unknownRun}) },
		func(q *Request) error { return q.db().ToolCallBackfillDelete(q.ctx(), []string{unknownRun}) },
	} {
		err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			if err := showDeleted(q); err != nil {
				return err
			}
			return deleteRun(q)
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23503" || pgErr.ConstraintName != "required_reservation_intent_execution_id_fkey" {
			t.Fatalf("direct execution deletion bypassed receipt foreign key: %v", err)
		}
	}
	for _, preview := range []bool{true, false} {
		var reply contract.SystemPurgeReply
		e.opInto(t, "system_purge", doc{"preview": preview, "kinds": []string{"task"}}, owner, &reply)
		var confirmedReceipt, confirmedRun, confirmedTask bool
		err := readDeleted(func(q *Request) error {
			return q.tx.QueryRow(q.ctx(), `SELECT
				EXISTS (SELECT 1 FROM required_reservation_intent WHERE artifact_id=$1),
				EXISTS (SELECT 1 FROM execution WHERE id=$2),
				EXISTS (SELECT 1 FROM task WHERE id=$3)`, id, run, task).Scan(&confirmedReceipt, &confirmedRun, &confirmedTask)
		})
		if err != nil || confirmedReceipt != preview || confirmedRun != preview || confirmedTask != preview {
			t.Fatalf("purge preview=%v receipt=%v execution=%v task=%v err=%v reply=%+v", preview, confirmedReceipt, confirmedRun, confirmedTask, err, reply)
		}
		assertUnknown()
	}
}
