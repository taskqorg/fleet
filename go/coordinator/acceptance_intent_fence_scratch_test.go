package main

import (
	"errors"
	"fleet/contract"
	"strings"
	"testing"
	"time"
)

func TestAcceptanceRejectsActiveRequiredIntent(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "accept-intent-fixture"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
	task, session, run := "accept-intent-task", "accept-intent-session", "accept-intent-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES('accept-intent-report',$1,$2,$3,'prod',$4,6,'text/plain','result.txt','stored')`, project, task, run, sha256hex([]byte("result")))
	intent := requiredReservationIntent{ArtifactID: newID(), ExecutionID: run, ProjectID: project, Name: "required.bin", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: true}
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, intent); return err }); err != nil {
		t.Fatal(err)
	}
	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		q.agent = "execution:fixture-requester"
		_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": task, "artifactIds": []string{"accept-intent-report"}}), nil)
		return err
	})
	var state string
	var accepted bool
	if readErr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,accepted_at IS NOT NULL FROM task WHERE id=$1`, task).Scan(&state, &accepted); readErr != nil {
		t.Fatal(readErr)
	}
	t.Logf("task readback state=%s accepted=%v request_error=%v", state, accepted, err)
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 409 || accepted {
		t.Fatalf("active required intent accepted: %v", err)
	}
}

func TestAcceptanceAndReservationRace(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "accept-intent-fixture"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
	task, session, run := "accept-intent-task", "accept-intent-session", "accept-intent-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES('accept-intent-report',$1,$2,$3,'prod',$4,6,'text/plain','result.txt','stored')`, project, task, run, sha256hex([]byte("result")))
	intent := requiredReservationIntent{ArtifactID: newID(), ExecutionID: run, ProjectID: project, Name: "required.bin", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: true}
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		results <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, intent); return err })
	}()
	go func() {
		<-start
		results <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person = &Person{Email: testOwnerEmail, Owner: true}
			q.agent = "execution:fixture-requester"
			_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": task, "artifactIds": []string{"accept-intent-report"}}), nil)
			return err
		})
	}()
	close(start)
	first, second := <-results, <-results
	for _, err := range []error{first, second} {
		var refusal *HTTPError
		if err != nil && (!errors.As(err, &refusal) || refusal.Code != 409) {
			t.Fatalf("unexpected race error: %v", err)
		}
	}
	if first != nil && second != nil {
		t.Fatalf("neither race mutation succeeded: %v / %v", first, second)
	}
	var accepted bool
	var pending int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.accepted_at IS NOT NULL,(SELECT count(*) FROM required_reservation_intent WHERE execution_id=$2 AND state='pending') FROM task t WHERE t.id=$1`, task, run).Scan(&accepted, &pending); err != nil {
		t.Fatal(err)
	}
	if accepted && pending != 0 {
		t.Fatalf("accepted with %d pending required intents", pending)
	}
}

func TestAcceptanceRejectsPromotedRequiredIntent(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "accept-intent-fixture"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
	task, session, run := "accept-intent-task", "accept-intent-session", "accept-intent-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES('accept-intent-report',$1,$2,$3,'prod',$4,6,'text/plain','result.txt','stored')`, project, task, run, sha256hex([]byte("result")))
	intent := requiredReservationIntent{ArtifactID: newID(), ExecutionID: run, ProjectID: project, Name: "required.bin", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: false}
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, intent); return err }); err != nil {
		t.Fatal(err)
	}

	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		_, err := artifactDeclare(q, &contract.ArtifactDeclareRequest{ExecutionId: run, Name: "required.bin"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		q.agent = "execution:fixture-requester"
		_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": task, "artifactIds": []string{"accept-intent-report"}}), nil)
		return err
	})
	var state string
	var accepted bool
	if readErr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,accepted_at IS NOT NULL FROM task WHERE id=$1`, task).Scan(&state, &accepted); readErr != nil {
		t.Fatal(readErr)
	}
	t.Logf("task readback state=%s accepted=%v request_error=%v", state, accepted, err)
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 409 || accepted {
		t.Fatalf("active required intent accepted: %v", err)
	}
}

func TestHistoricalPendingIntentDoesNotBlockNewResult(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "accept-intent-fixture"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
	task, session, run := "accept-intent-task", "accept-intent-session", "accept-intent-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES('accept-intent-report',$1,$2,$3,'prod',$4,6,'text/plain','result.txt','stored')`, project, task, run, sha256hex([]byte("result")))
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,session_id,ended_at) VALUES ('historical-run','agent_run','succeeded',$1,$2,$3,now()-interval '1 day')`, project, task, session)
	lifecycleSQL(t, e, `UPDATE execution SET seq=(SELECT max(seq)+1 FROM execution) WHERE id=$1`, run)
	intent := requiredReservationIntent{ArtifactID: newID(), ExecutionID: "historical-run", ProjectID: project, Name: "required.bin", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: true}
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, intent); return err }); err != nil {
		t.Fatal(err)
	}
	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		q.agent = "execution:fixture-requester"
		_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": task, "artifactIds": []string{"accept-intent-report"}}), nil)
		return err
	})
	var state string
	var accepted bool
	if readErr := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,accepted_at IS NOT NULL FROM task WHERE id=$1`, task).Scan(&state, &accepted); readErr != nil {
		t.Fatal(readErr)
	}
	t.Logf("task readback state=%s accepted=%v request_error=%v", state, accepted, err)
	if err != nil || !accepted {
		t.Fatalf("historical intent blocked current result state=%s accepted=%v err=%v", state, accepted, err)
	}
}

func TestPromotionAfterAcceptanceIsRefused(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "accept-intent-fixture"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
	task, session, run := "accept-intent-task", "accept-intent-session", "accept-intent-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES('accept-intent-report',$1,$2,$3,'prod',$4,6,'text/plain','result.txt','stored')`, project, task, run, sha256hex([]byte("result")))
	intent := requiredReservationIntent{ArtifactID: newID(), ExecutionID: run, ProjectID: project, Name: "required.bin", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: false}
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, intent); return err }); err != nil {
		t.Fatal(err)
	}

	err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person = &Person{Email: testOwnerEmail, Owner: true}
		q.agent = "execution:fixture-requester"
		_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": task, "artifactIds": []string{"accept-intent-report"}}), nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		_, err := artifactDeclare(q, &contract.ArtifactDeclareRequest{ExecutionId: run, Name: "required.bin"})
		return err
	})
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 409 {
		t.Fatalf("promotion after acceptance: %v", err)
	}
	var required bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (identity->>'required')::boolean FROM required_reservation_intent WHERE artifact_id=$1`, intent.ArtifactID).Scan(&required); err != nil || required {
		t.Fatalf("changed intent required=%v %v", required, err)
	}
}

func TestPromotionHostRouteSerializesAcceptance(t *testing.T) {
	e := openTestCoordinator(t, false)
	project := "accept-intent-fixture"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoMerge": true, "autoAccept": true}, "repos": []doc{{"remote": "https://github.com/example/acceptance-fixture.git"}}}, "contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
	task, session, run := "accept-intent-task", "accept-intent-session", "accept-intent-run"
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,completion_requirements='{"visualImpact":"nonvisual"}' WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state) VALUES('accept-intent-report',$1,$2,$3,'prod',$4,6,'text/plain','result.txt','stored')`, project, task, run, sha256hex([]byte("result")))
	intent := requiredReservationIntent{ArtifactID: newID(), ExecutionID: run, ProjectID: project, Name: "required.bin", Hash: strings.Repeat("a", 64), Size: 12, MediaType: "application/octet-stream", Scope: "prod", Role: "original", Required: false}
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error { _, err := registerRequiredReservationIntent(q, intent); return err }); err != nil {
		t.Fatal(err)
	}

	const host = "declare-race-host"
	secret := e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, run, host)
	lifecycleSQL(t, e, `CREATE FUNCTION promotion_test_gate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(823964); RETURN NEW; END $$; CREATE TRIGGER promotion_test_gate BEFORE UPDATE ON required_reservation_intent FOR EACH ROW EXECUTE FUNCTION promotion_test_gate()`)
	gate, err := e.ownerStore.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(e.ctx)
	if _, err = gate.Exec(e.ctx, `SELECT pg_advisory_xact_lock(823964)`); err != nil {
		t.Fatal(err)
	}
	declared := make(chan int, 1)
	go func() {
		code, _ := e.callJSON(t, "POST", contract.RouteArtifactsDeclare.Path, contract.ArtifactDeclareRequest{HostId: host, ExecutionId: run, Name: "required.bin"}, map[string]string{"Authorization": "Bearer " + secret})
		declared <- code
	}()
	deadline := time.Now().Add(5 * time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objid=823964 AND NOT granted`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			waiting = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !waiting {
		t.Fatal("declaration did not reach lock gate")
	}
	accepted := make(chan error, 1)
	go func() {
		accepted <- e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			q.person = &Person{Email: testOwnerEmail, Owner: true}
			q.agent = "execution:fixture-requester"
			_, err := e.app.runOp(q, "task_request_acceptance", jsonBytes(doc{"taskId": task, "artifactIds": []string{"accept-intent-report"}}), nil)
			return err
		})
	}()
	select {
	case err := <-accepted:
		t.Fatalf("acceptance returned before declaration commit: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := gate.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-declared; code != 200 {
		t.Fatalf("declare code %d", code)
	}
	err = <-accepted
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 409 {
		t.Fatalf("acceptance after promotion: %v", err)
	}
	var acceptedAt bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT accepted_at IS NOT NULL FROM task WHERE id=$1`, task).Scan(&acceptedAt); err != nil || acceptedAt {
		t.Fatalf("accepted=%v %v", acceptedAt, err)
	}
}
