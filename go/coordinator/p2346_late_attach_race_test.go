package main

import (
	"errors"
	"fleet/contract"
	"strings"
	"testing"
	"time"
)

func TestP2346TasklessRegistrationSerializesAttribution(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	e.opInto(t, "project_create", doc{"id": "accept-race", "requestId": "accept-race", "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "fixture"}}, "settings": doc{"id": "accept-race", "name": "accept-race", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}}}, headers, &doc{})
	taskID, sessionID, runID := "race-task", "race-session", "race-run"
	lifecycleTask(t, e, taskID, sessionID, runID, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id='accept-race',completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `UPDATE session SET project_id='accept-race' WHERE id=$1`, sessionID)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='accept-race' WHERE id=$1`, runID)
	lifecycleSQL(t, e, `INSERT INTO artifact (id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES ('race-result','accept-race',$1,$2,'prod',$3,6,'text/plain','result.txt','stored')`, taskID, runID, sha256hex([]byte("result")))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id) VALUES ('late-run','agent_run','succeeded','accept-race',NULL,$1)`, sessionID)

	registered := make(chan error, 1)
	releaseRegistration := make(chan struct{})
	registrationDone := make(chan error, 1)
	intent := requiredReservationIntent{ArtifactID: "late-artifact", ExecutionID: "late-run", ProjectID: "accept-race", Name: "required.bin", Hash: strings.Repeat("c", 64), Size: 10, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: true}
	go func() {
		registrationDone <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			_, err := registerRequiredReservationIntent(q, intent)
			registered <- err
			if err != nil {
				return err
			}
			<-releaseRegistration
			return nil
		})
	}()
	if err := <-registered; err != nil {
		t.Fatal(err)
	}

	attached := make(chan error, 1)
	release := make(chan struct{})
	attachDone := make(chan error, 1)
	go func() {
		attachDone <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			raw, err := executionRawGet(q, "late-run")
			if err != nil {
				attached <- err
				return err
			}
			raw["deliveryId"] = jsonBytes(taskID)
			err = executionPutRawSettling(q, raw, false)
			attached <- err
			if err != nil {
				return err
			}
			<-release
			return nil
		})
	}()
	// The registration is still uncommitted: attribution waits on its row lock, never past it.
	waitForBlockedBackend(t, e)
	select {
	case err := <-attached:
		t.Fatalf("attribution returned before registration commit: %v", err)
	default:
	}
	close(releaseRegistration)
	if err := <-registrationDone; err != nil {
		t.Fatal(err)
	}
	if err := <-attached; err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person = &Person{Email: testOwnerEmail, Owner: true}
			q.agent = "execution:fixture-requester"
			_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": taskID, "artifactIds": []string{"race-result"}}), nil)
			return err
		})
	}()
	// The attachment is still uncommitted. Acceptance waits on its lock and must not commit past its fence.
	waitForBlockedBackend(t, e)
	select {
	case err := <-done:
		t.Fatalf("acceptance returned while attribution uncommitted: %v", err)
	default:
	}
	close(release)
	if err := <-attachDone; err != nil {
		t.Fatal(err)
	}

	err := <-done
	var task contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, headers, &task)
	var acceptanceRefusal *HTTPError
	if !errors.As(err, &acceptanceRefusal) || acceptanceRefusal.Code != 409 || task.State == "completed" {
		t.Fatalf("acceptance crossed pending intent: state=%s err=%v", task.State, err)
	}
	lifecycleSQL(t, e, `UPDATE task SET accepted_at=now() WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id) VALUES ('late-run-2','agent_run','succeeded','accept-race',NULL,$1)`, sessionID)
	err = e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		raw, err := executionRawGet(q, "late-run-2")
		if err != nil {
			return err
		}
		raw["deliveryId"] = jsonBytes(taskID)
		return executionPutRawSettling(q, raw, false)
	})
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 409 {
		t.Fatalf("late attachment after acceptance: %v", err)
	}

}

// waitForBlockedBackend returns once a session of the test database waits on a lock another session holds: the signal
// that a concurrent write reached the fence, in place of a fixed sleep.
func waitForBlockedBackend(t *testing.T, e *testCoordEnv) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var blocked int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid)) > 0`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no session waits on a lock: the concurrent write did not reach the fence")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
