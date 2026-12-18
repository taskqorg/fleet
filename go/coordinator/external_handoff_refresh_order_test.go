package main

import (
	"fleet/contract"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHandoffRefreshConcurrentResultOrder(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		firstOK, secondOK, newGeneration, firstFinishes bool
	}{{"old success new failure", true, false, false, false}, {"old failure new success", false, true, false, false}, {"new generation survives older results", true, false, true, false}, {"failure visible while newer success pending", false, true, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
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
			var armed atomic.Bool
			first, second := make(chan struct{}), make(chan struct{})
			entered := make(chan int, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1))
				if armed.Load() && n <= 2 {
					entered <- n
					if n == 1 {
						<-first
					} else {
						<-second
					}
					if n == 1 && !tc.firstOK || n == 2 && !tc.secondOK {
						w.WriteHeader(503)
						return
					}
				}
				w.Header().Set("X-Fleet-Call-Id", "order")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, head)
			}))
			defer srv.Close()
			t.Setenv("FLEET_GATEWAY_URL", srv.URL)
			task, session, run := newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,project_id,directed_by) VALUES($1,$1,'waiting','fleet',$2)`, task, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,'fleet',$3)`, session, task, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by) VALUES($1,'agent_run','succeeded','confirmed',$2,$3,'fleet',$4)`, run, task, session, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,project_id,actor,value) VALUES($1,'publishing:org/repo','publish_draft','fleet',$2,jsonb_build_object('sourceExecutionId',$3::text,'provider','github','host','github.com','repo','org/repo','number',23,'branch','fleet/branch','headSha',$4::text))`, newID(), testOwnerEmail, run, head)
			var result contract.TaskExternalHandoffReply
			e.opInto(t, "task_external_handoff", doc{"projectId": "fleet", "taskId": task, "executionId": run, "requestId": "order-fixture"}, h, &result)
			calls.Store(0)
			armed.Store(true)
			lifecycleSQL(t, e, `UPDATE external_handoff SET observed_at=now()-interval '50 seconds' WHERE task_id=$1`, task)
			done := make(chan error, 2)
			go func() { done <- refreshStallHandoff(e.ctx, e.app, task) }()
			if n := <-entered; n != 1 {
				t.Fatal(n)
			}
			go func() { done <- refreshStallHandoff(e.ctx, e.app, task) }()
			if n := <-entered; n != 2 {
				t.Fatal(n)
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
				if !covered {
					t.Fatal("in-flight refresh lost the existing 60-second coverage")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.newGeneration {
				lifecycleSQL(t, e, `UPDATE external_handoff SET generation=generation+1,refresh_invalid=false,observed_at=now() WHERE task_id=$1`, task)
			}
			if tc.firstFinishes {
				close(first)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				var invalid bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT refresh_invalid FROM external_handoff WHERE task_id=$1`, task).Scan(&invalid); err != nil || !invalid {
					t.Fatalf("earlier failure hidden while newer pending: %v %v", invalid, err)
				}
				close(second)
			} else {
				close(second)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				close(first)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var invalid bool
			var observed time.Time
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT refresh_invalid,observed_at FROM external_handoff WHERE task_id=$1`, task).Scan(&invalid, &observed); err != nil {
				t.Fatal(err)
			}
			if tc.newGeneration {
				if invalid || time.Since(observed) > 5*time.Second {
					t.Fatal("older result changed newer generation")
				}
				return
			}
			if invalid == tc.secondOK {
				t.Fatalf("invalid=%v secondOK=%v", invalid, tc.secondOK)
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
				if covered != tc.secondOK {
					t.Fatalf("coverage=%v want=%v", covered, tc.secondOK)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.secondOK && time.Since(observed) > 5*time.Second {
				t.Fatal("newer success not retained")
			}
			if !tc.secondOK && time.Since(observed) < 45*time.Second {
				t.Fatal("failure overwrote actual prior timestamp")
			}
		})
	}
}
