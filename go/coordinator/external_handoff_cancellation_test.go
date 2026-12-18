package main

import (
	"context"
	"fleet/contract"
	"fleet/coordinator/db"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestManualRefreshCancellationStoresNegative(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	h := e.ownerHeaders()
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, h, &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"fleet"}}}, h, &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, h, &ignored)
	const head = "0123456789abcdef0123456789abcdef01234567"
	mode := "ok"
	var cancel context.CancelFunc
	raceTask := ""
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "blocked" {
			entered <- struct{}{}
			<-release
		}
		if mode == "cancel" {
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if mode == "unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if mode == "revoked" {
			e.app.publishPeople(map[string]*Person{})
		}
		if mode == "generation" {
			_, _ = e.ownerStore.pool.Exec(e.ctx, `UPDATE external_handoff SET generation=generation+1 WHERE task_id=$1`, raceTask)
		}

		got := head
		if mode == "moved" {
			got = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		}
		w.Header().Set("X-Fleet-Call-Id", "handoff-refresh")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, got)
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	task, session, run := newID(), newID(), newID()
	raceTask = task
	_ = entered
	_ = release
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting','fleet',$2)", task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)", session, task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet',$4)", run, task, session, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
	var result contract.TaskExternalHandoffReply
	e.opInto(t, "task_external_handoff", doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "auto-refresh-fixture"}, h, &result)
	lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '50 seconds' WHERE task_id=$1`, task)
	ctx, stop := context.WithCancel(e.ctx)
	cancel = stop
	defer stop()
	mode = "cancel"
	request := httptest.NewRequest("POST", "/", nil).WithContext(ctx)
	q := &Request{app: e.app, r: request, person: e.app.people.Load().person(testOwnerEmail)}
	_, err := refreshExternalHandoff(q, &contract.TaskExternalHandoffRefreshRequest{ProjectId: "fleet", TaskId: task, ExecutionId: run, RequestId: "cancel-fixture", ExpectedGeneration: 1, ExpectedHead: head})
	if err == nil {
		t.Fatal("cancelled read unexpectedly succeeded")
	}
	var invalid bool
	var generation int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT refresh_invalid,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&invalid, &generation); err != nil {
		t.Fatal(err)
	}
	if !invalid || generation != 1 {
		t.Fatalf("cancelled read invalid=%v generation=%d", invalid, generation)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		row, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		covered, err := externalHandoffCoversStall(q, row, run, time.Now().UTC())
		if err != nil {
			return err
		}
		if covered {
			t.Fatal("cancelled refresh still covers a later decision")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var prior db.ExternalHandoff
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		var err error
		prior, err = q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: "fleet", TaskID: task})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE external_handoff SET generation=generation+1,refresh_invalid=false WHERE task_id=$1`, task)
	// Both manual failure branches call this same cleanup helper. A cancelled
	// late completion must never damage a newer generation.
	if err := recordFailedManualHandoffObservation(ctx, e.app, prior, prior.RefreshAttempt); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT refresh_invalid,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&invalid, &generation); err != nil {
		t.Fatal(err)
	}
	if invalid || generation != 2 {
		t.Fatalf("new generation damaged: invalid=%v generation=%d", invalid, generation)
	}
}
