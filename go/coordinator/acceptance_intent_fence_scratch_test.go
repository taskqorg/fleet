package main

import (
	"errors"
	"strings"
	"testing"
)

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
