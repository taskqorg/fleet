package main

import (
	"fleet/contract"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testManualPostReadFence(t *testing.T, modeName string) {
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
	raceTask := ""
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "blocked" {
			entered <- struct{}{}
			<-release
		}
		if mode == "unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if mode == "revoked-503" {
			e.app.publishPeople(map[string]*Person{})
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
	mode = modeName
	lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '50 seconds' WHERE task_id=$1`, task)
	var before time.Time
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at FROM external_handoff WHERE task_id=$1`, task).Scan(&before); err != nil {
		t.Fatal(err)
	}
	status, _ := e.callJSON(t, "POST", "/api/ops/task_external_handoff_refresh", doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "manual-post-read-fence", "expectedGeneration": 1, "expectedHead": head}, h)
	if status < 400 {
		t.Fatalf("post-read change accepted status=%d", status)
	}
	var after time.Time
	var invalid bool
	var gen int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at,refresh_invalid,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&after, &invalid, &gen); err != nil {
		t.Fatal(err)
	}
	if !after.Equal(before) {
		t.Fatal("post-read conflict changed observed time")
	}
	if modeName == "generation" {
		if gen != 2 || invalid {
			t.Fatalf("new generation changed: %d %v", gen, invalid)
		}
	} else if !invalid {
		t.Fatal("revoked access did not invalidate retained observation")
	} else {
		var actor string
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),coalesce(max(actor),'') FROM audit_log WHERE target='task:'||$1 AND field='external-handoff-observation-failed'`, task).Scan(&count, &actor); err != nil || count != 1 || actor != "fleet" {
			t.Fatalf("system fact audit count=%d actor=%q err=%v", count, actor, err)
		}
	}
}
func TestManualPostReadRevalidationFence(t *testing.T) {
	for _, m := range []string{"generation", "revoked", "revoked-503"} {
		t.Run(m, func(t *testing.T) { testManualPostReadFence(t, m) })
	}
}
