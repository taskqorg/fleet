package main

import (
	"errors"
	"strings"
	"testing"

	"fleet/contract"
)

// siteProofProject: a project with automatic acceptance and one declared site target (site.example).
func siteProofProject(t *testing.T, e *testCoordEnv, project string) {
	t.Helper()
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{"settings": doc{"id": project, "name": project,
		"contextFiles": []string{"rules.md"}, "roles": doc{"worker": "coding-worker"}, "execution": doc{"tools": []string{"browser"}},
		"integration":     doc{"mode": "pr", "autoMerge": true, "autoAccept": true},
		"repos":           []doc{{"remote": "https://github.com/example/site-proof-fixture.git"}},
		"agentSiteAccess": doc{"mode": "web", "targets": []doc{siteTestTarget()}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Fixture."}}}}, e.ownerHeaders(), &doc{})
}

// siteProofTask: a task with one succeeded run and a stored result in project. A site check names a page of the
// declared target and needs the browser; the run holds no browser-session proof.
func siteProofTask(t *testing.T, e *testCoordEnv, project, id string, siteCheck bool) (run string) {
	t.Helper()
	session, run := id+"-session", id+"-run"
	lifecycleTask(t, e, id, session, run, "succeeded")
	brief, requirements := "Fix the invented label.", `{"visualImpact":"nonvisual"}`
	if siteCheck {
		brief, requirements = "Open /admin/orders on site.example in the browser and confirm the table.",
			`{"visualImpact":"nonvisual","requiredCapabilities":["browser"]}`
	}
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,expected_outcome=$3,completion_requirements=$4 WHERE id=$1`, id, project, brief, requirements)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"succeeded","summary":"Invented result"}}' WHERE id=$1`, run, project)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,task_id,execution_id,scope,content_hash,size,media_type,name,state)
		VALUES($1,$2,$3,$4,'prod',$5,6,'text/plain','result.txt','stored')`, id+"-report", project, id, run, sha256hex([]byte("result")))
	return run
}

func siteProofAccepted(t *testing.T, e *testCoordEnv, id string) bool {
	t.Helper()
	var accepted bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT accepted_at IS NOT NULL FROM task WHERE id=$1`, id).Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	return accepted
}

// Requirement (T-FLT-1131): every automatic acceptance of a task that needs a site check refuses without the
// run's browser-session proof, and the task waits for a person; a person can still accept it, and a task that
// needs no site check keeps its automatic acceptance.
func TestSiteCheckAutomaticAcceptanceNeedsProof(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "site-proof"
	siteProofProject(t, e, project)
	write := func(fn func(q *Request) error) error { return e.app.store.Write(e.ctx, nil, []string{GLOBAL}, fn) }

	t.Run("acceptTaskResult refuses the automatic actors with 409", func(t *testing.T) {
		run := siteProofTask(t, e, project, "sp-accept", true)
		for _, by := range []string{"fleet", deliveryActor} {
			err := write(func(q *Request) error {
				return acceptTaskResult(q, "sp-accept", by, nil, acceptanceBasis{executionID: run, policy: "project automatic acceptance"})
			})
			var refusal *HTTPError
			if !errors.As(err, &refusal) || refusal.Code != 409 || !strings.Contains(refusal.Error(), "browser-session proof") {
				t.Fatalf("%s accepted a site check without proof: %v", by, err)
			}
		}
		if siteProofAccepted(t, e, "sp-accept") {
			t.Fatal("task accepted without proof")
		}
		inTx(t, e, func(q *Request) error {
			return acceptTaskResult(q, "sp-accept", testOwnerEmail, nil, acceptanceBasis{executionID: run, policy: "person"})
		})
		if !siteProofAccepted(t, e, "sp-accept") {
			t.Fatal("a person could not accept the site check")
		}
	})

	t.Run("requestAcceptanceWithDelivery asks a person", func(t *testing.T) {
		siteProofTask(t, e, project, "sp-request", true)
		siteProofTask(t, e, project, "sp-request-plain", false)
		var question string
		inTx(t, e, func(q *Request) error {
			var err error
			question, err = requestAcceptanceWithDelivery(q, acceptTask{ID: "sp-request", Title: "sp-request", ProjectID: ptr(project), AutoAccept: true},
				nil, nil, "fleet", nil)
			return err
		})
		if question == "" || siteProofAccepted(t, e, "sp-request") {
			t.Fatalf("site check accepted without proof (result %q)", question)
		}
		var task contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": "sp-request"}, e.ownerHeaders(), &task)
		if task.DeliveredResult == nil || deref(task.DeliveredResult.ExecutionId) != "sp-request-run" {
			t.Fatalf("no delivered result for a person: %+v", task.DeliveredResult)
		}
		inTx(t, e, func(q *Request) error {
			_, err := requestAcceptanceWithDelivery(q, acceptTask{ID: "sp-request-plain", Title: "sp-request-plain", ProjectID: ptr(project), AutoAccept: true},
				nil, nil, "fleet", nil)
			return err
		})
		if !siteProofAccepted(t, e, "sp-request-plain") {
			t.Fatal("a task without a site check lost its automatic acceptance")
		}
	})
}
