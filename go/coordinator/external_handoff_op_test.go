package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

func TestExternalHandoffBeginReplayAndAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	h := e.ownerHeaders()
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, h, &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"fleet"}}}, h, &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, h, &ignored)
	const head = "0123456789abcdef0123456789abcdef01234567"
	var calls atomic.Int32
	var moved atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Fleet-Call-Id", "handoff-begin")
		w.Header().Set("Content-Type", "application/json")
		gatewayHead := head
		if moved.Load() {
			gatewayHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		}
		fmt.Fprintf(w, `{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, gatewayHead)
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	task, session, run := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting','fleet',$2)", task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)", session, task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet',$4)", run, task, session, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
	body := doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "handoff-test-1"}
	var result contract.TaskExternalHandoffReply
	e.opInto(t, "task_external_handoff", body, h, &result)
	if result.Generation != 1 || calls.Load() != 1 {
		t.Fatalf("first %+v calls %d", result, calls.Load())
	}
	e.opInto(t, "task_external_handoff", body, h, &result)
	if result.Generation != 1 || calls.Load() != 1 {
		t.Fatalf("replay %+v calls %d", result, calls.Load())
	}
	conflict := doc{"projectId": "fleet", "taskId": task, "executionId": newID(), "requestId": "handoff-test-1"}
	status, _ := e.callJSON(t, "POST", "/api/ops/task_external_handoff", conflict, h)
	if status != http.StatusConflict || calls.Load() != 1 {
		t.Fatalf("conflict status %d calls %d", status, calls.Load())
	}
	// A changed external head invalidates coverage until a fresh compare-and-swap.
	newHead := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	moved.Store(true)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','status','fleet',$2,jsonb_build_object('provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$3::text,'state','open'))`, newID(), testOwnerEmail, newHead)
	err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		tk, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		covered, err := externalHandoffCoversStall(q, tk, run, time.Now().UTC())
		if err != nil {
			return err
		}
		if covered {
			t.Fatal("new head did not invalidate coverage")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	refresh := doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "refresh-1", "expectedGeneration": 1, "expectedHead": head}
	var refreshed contract.TaskExternalHandoffRefreshReply
	e.opInto(t, "task_external_handoff_refresh", refresh, h, &refreshed)
	if refreshed.Generation != 2 || calls.Load() != 2 {
		t.Fatalf("refresh %+v calls %d", refreshed, calls.Load())
	}
	err = e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		tk, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		covered, err := externalHandoffCoversStall(q, tk, run, time.Now().UTC())
		if err != nil {
			return err
		}
		if !covered {
			t.Fatal("fresh confirmed head did not restore coverage")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "task_external_handoff_refresh", refresh, h, &refreshed)
	if refreshed.Generation != 2 || calls.Load() != 2 {
		t.Fatalf("refresh replay %+v calls %d", refreshed, calls.Load())
	}
	staleRefresh := doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "refresh-stale", "expectedGeneration": 1, "expectedHead": head}
	status, _ = e.callJSON(t, "POST", "/api/ops/task_external_handoff_refresh", staleRefresh, h)
	if status != http.StatusConflict {
		t.Fatalf("stale refresh status %d", status)
	}
	endBody := doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "end-1", "expectedGeneration": 2}
	var end contract.TaskExternalHandoffEndReply
	e.opInto(t, "task_external_handoff_end", endBody, h, &end)
	if end.Generation != 3 {
		t.Fatalf("end %+v", end)
	}
	e.opInto(t, "task_external_handoff_end", endBody, h, &end)
	if end.Generation != 3 {
		t.Fatalf("end replay %+v", end)
	}
	staleEnd := doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "end-2", "expectedGeneration": 1}
	status, _ = e.callJSON(t, "POST", "/api/ops/task_external_handoff_end", staleEnd, h)
	if status != http.StatusConflict {
		t.Fatalf("stale end status %d", status)
	}
	newRun := newID()
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet',$4)", newRun, task, session, testOwnerEmail)
	next := doc{"projectId": "fleet", "taskId": task, "executionId": newRun, "requestId": "handoff-test-2", "previousExecutionId": run, "expectedGeneration": 3}
	e.opInto(t, "task_external_handoff", next, h, &result)
	if result.Generation != 4 || calls.Load() != 3 {
		t.Fatalf("next %+v calls %d", result, calls.Load())
	}
	e.opInto(t, "task_external_handoff", body, h, &result)
	if result.Generation != 1 || calls.Load() != 3 {
		t.Fatalf("old replay %+v calls %d", result, calls.Load())
	}
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='external-handoff'`, "task:"+task).Scan(&count); err != nil || count != 4 {
		t.Fatalf("audit %d %v", count, err)
	}
}

func TestExternalHandoffRevokedDuringProviderRead(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	h := e.ownerHeaders()
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, h, &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"fleet"}}}, h, &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, h, &ignored)
	const head = "0123456789abcdef0123456789abcdef01234567"
	var calls atomic.Int32
	var moved atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		e.app.publishPeople(map[string]*Person{}) // remove the authenticated owner while provider read is in flight
		w.Header().Set("X-Fleet-Call-Id", "handoff-begin")
		w.Header().Set("Content-Type", "application/json")
		gatewayHead := head
		if moved.Load() {
			gatewayHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		}
		fmt.Fprintf(w, `{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, gatewayHead)
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	task, session, run := newID(), newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting','fleet',$2)", task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)", session, task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet',$4)", run, task, session, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
	body := doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "handoff-test-1"}
	status, _ := e.callJSON(t, "POST", "/api/ops/task_external_handoff", body, h)
	if status != http.StatusForbidden {
		t.Fatalf("revoked owner committed after provider read: status %d", status)
	}
}
