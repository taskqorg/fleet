package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fleet/contract"
)

func TestAutoRefreshStallHandoff(t *testing.T) {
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
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting','fleet',$2)", task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)", session, task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet',$4)", run, task, session, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
	var result contract.TaskExternalHandoffReply
	e.opInto(t, "task_external_handoff", doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "auto-refresh-fixture"}, h, &result)
	mode = "blocked"
	lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '2 minutes' WHERE task_id=$1`, task)
	done := make(chan error, 6)
	for i := 0; i < 6; i++ {
		go func() { done <- refreshStallHandoff(e.ctx, e.app, task) }()
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("provider was not called")
	}
	for i := 0; i < 3; i++ {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatal("four calls did not start")
		}
	}
	select {
	case <-entered:
		close(release)
		t.Fatal("more than four calls in flight")
	case <-time.After(200 * time.Millisecond):
	}
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { return nil })
	}()
	select {
	case err := <-lockDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("provider read holds GLOBAL")
	}
	close(release)
	for i := 0; i < 6; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// Exercise a real matching recovery-expiry signal through the full audit on 503.
	mode = "unavailable"
	lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '2 minutes' WHERE task_id=$1`, task)
	lifecycleSQL(t, e, `UPDATE task SET wait_reason='awaiting recovery' WHERE id=$1`, task)
	lifecycleSQL(t, e, `INSERT INTO task_recovery(task_id,project_id,deadline,generation,turns,execution_id,progress,explicit_retry) VALUES($1,'fleet',now()-interval '5 minutes',1,1,$2,'{}',false)`, task, run)
	problem := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,project_id,cause,source,text,data,stall_since,stall_stage) SELECT $1,'fleet',$2,'task-recovery','expired',jsonb_build_object('taskId',$3::text,'executionId',$4::text,'stallKind','recovery_exhausted','reason','expired'),deadline,'owner' FROM task_recovery WHERE task_id=$3`, problem, taskRecoveryCause(task, recoveryExhaustedStall), task, run)
	if err := auditWorkStalls(e.ctx, e.app, time.Now()); err != nil {
		t.Fatal(err)
	}
	var qid *string
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,question_id FROM problem WHERE id=$1`, problem).Scan(&state, &qid); err != nil || state != "open" || qid == nil {
		t.Fatalf("503 audit: state=%s question=%v err=%v", state, qid, err)
	}
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, *qid)
	lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE id=$1`, problem)
	lifecycleSQL(t, e, `DELETE FROM task_recovery WHERE task_id=$1`, task)
	mode = "generation"
	lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '2 minutes' WHERE task_id=$1`, task)
	var priorObs time.Time
	var priorGen int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&priorObs, &priorGen); err != nil {
		t.Fatal(err)
	}
	if err := refreshStallHandoff(e.ctx, e.app, task); err != nil {
		t.Fatal(err)
	}
	var raceObs time.Time
	var raceGen int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&raceObs, &raceGen); err != nil {
		t.Fatal(err)
	}
	if raceGen != priorGen+1 || !raceObs.Equal(priorObs) {
		t.Fatalf("stale generation was refreshed: %d %d %v %v", priorGen, raceGen, priorObs, raceObs)
	}
	// Restore the valid first generation for subsequent independent cases.
	lifecycleSQL(t, e, `UPDATE external_handoff SET generation=$2 WHERE task_id=$1`, task, priorGen)
	for _, m := range []string{"ok", "unavailable", "moved", "revoked"} {
		t.Run(m, func(t *testing.T) {
			mode = m
			lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '2 minutes' WHERE task_id=$1`, task)
			var before time.Time
			var generation int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&before, &generation); err != nil {
				t.Fatal(err)
			}
			if err := refreshStallHandoff(e.ctx, e.app, task); err != nil {
				t.Fatal(err)
			}
			var after time.Time
			var newgen int64
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT observed_at,generation FROM external_handoff WHERE task_id=$1`, task).Scan(&after, &newgen); err != nil {
				t.Fatal(err)
			}
			if newgen != generation {
				t.Fatalf("generation %d => %d", generation, newgen)
			}
			if (m == "ok") != after.After(before) {
				t.Fatalf("mode %s before %s after %s", m, before, after)
			}
			if m == "unavailable" || m == "moved" || m == "revoked" {
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					taskRow, err := taskLoad(q, task)
					if err != nil {
						return err
					}
					covered, err := externalHandoffCoversStall(q, taskRow, run, time.Now().UTC())
					if err != nil {
						return err
					}
					if covered {
						t.Fatal("unconfirmed handoff covered a stall")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
