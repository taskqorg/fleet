package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
)

// T-FLT-1167: a task names the site target its runs use.
func TestTaskSiteTarget(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	admin, verify := siteTestTarget(), siteTestTarget()
	admin["id"], admin["scope"], admin["roles"] = "agents-admin", "operator", []string{"worker", "pm"}
	verify["id"], verify["roles"] = "verify", []string{"pm"}
	dev := siteTestTarget()
	dev["id"], dev["scope"], dev["origin"] = "dev-next", "operator", contract.CyprusCaptureOrigin
	other := siteTestTarget()
	other["id"], other["scope"], other["origin"] = "agents-other", "operator", "https://other.example"
	cs := siteTestBundle(doc{"mode": "web", "targets": []doc{admin, verify, dev, other}})
	cs["settings"].(doc)["id"], cs["settings"].(doc)["roles"] = "cs", doc{"worker": "coding-worker", "pm": "pm"}
	enabled := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = enabled })
	var detail contract.ProjectDetailReply
	e.opInto(t, "project_detail", doc{"projectId": "cs"}, owner, &detail)
	e.opInto(t, "project_update", doc{"projectId": "cs", "requestId": "site-cs", "baseRevision": detail.Revision, "content": cs}, owner, &projectWriteResult{})

	for _, tc := range []struct {
		target, cause string
		status        int
	}{
		{"agents-admin", "", http.StatusOK},
		{"agents-admn", "target_not_declared", http.StatusConflict},
		{"verify", "role_not_bound_to_target", http.StatusConflict},
	} {
		status, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "cs", "title": "Live data " + tc.target,
			"requestId": "task-" + tc.target, "siteTargetId": tc.target, "held": true}, owner)
		if text := fmt.Sprint(body); status != tc.status || !strings.Contains(text, tc.cause) {
			t.Errorf("create %q: got %d %s", tc.target, status, text)
		}
		if tc.status == http.StatusOK && !strings.Contains(fmt.Sprint(body), "siteTargetId:agents-admin") {
			t.Errorf("task view lacks the target: %v", body)
		}
	}

	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "cs", "title": "Plain", "requestId": "task-plain", "held": true}, owner, &task)
	if deref(task.SiteTargetId) != "" {
		t.Fatalf("plain task names %q", deref(task.SiteTargetId))
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task.Id, "siteTargetId": "verify"}, owner); status != http.StatusConflict {
		t.Errorf("update to a role-refused target: got %d %v", status, body)
	}
	e.opInto(t, "task_update", doc{"taskId": task.Id, "siteTargetId": "agents-admin"}, owner, &task)
	if deref(task.SiteTargetId) != "agents-admin" {
		t.Fatalf("update: target %q", deref(task.SiteTargetId))
	}

	// Every session started for the task, first start or recovery, takes the target; a reviewer does not.
	forRole := func(role string) (got string) {
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			got = taskSiteTargetFor(q, task.Id, "cs", role)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := forRole("worker"); got != "agents-admin" {
		t.Errorf("worker start: %q", got)
	}
	if got := forRole("reviewer"); got != "" {
		t.Errorf("reviewer start: %q", got)
	}
	// A target nested in completionRequirements is checked like the field; scalar requirements still take one.
	for _, cr := range []any{doc{"siteTargetId": "verify"}, doc{"siteTargetId": "nope"}} {
		if status, body := e.callJSON(t, "POST", "/api/ops/task_create", doc{"projectId": "cs", "title": "Nested", "held": true,
			"requestId": fmt.Sprint("nested-", cr), "completionRequirements": cr}, owner); status != http.StatusConflict {
			t.Errorf("nested %v: got %d %v", cr, status, body)
		}
	}
	var scalar contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": "cs", "title": "Scalar", "held": true, "requestId": "scalar",
		"completionRequirements": "free text"}, owner, &scalar)
	e.opInto(t, "task_update", doc{"taskId": scalar.Id, "siteTargetId": "agents-admin"}, owner, &scalar)
	if deref(scalar.SiteTargetId) != "agents-admin" {
		t.Errorf("scalar requirements: %q", deref(scalar.SiteTargetId))
	}
	// An open session of the task follows the task's target, and loses it when the task clears it.
	sid := newID()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return sessionPut(q, &agentSession{ID: sid, ProjectID: "cs", TaskID: task.Id, Role: "worker", DirectedBy: testOwnerEmail, Access: "write"})
	}); err != nil {
		t.Fatal(err)
	}
	sessionTarget := func() (got string) {
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			s, err := sessionByID(q, sid)
			got = s.SiteTargetID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	e.opInto(t, "task_update", doc{"taskId": task.Id, "siteTargetId": "agents-admin"}, owner, &task)
	if got := sessionTarget(); got != "agents-admin" {
		t.Errorf("session after set: %q", got)
	}
	// Decision 1B: a task never carries the capture target, and an explicit session target cannot differ from the task's.
	if status, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task.Id, "siteTargetId": "dev-next"}, owner); status != http.StatusConflict {
		t.Errorf("capture target on a task: got %d %v", status, body)
	}
	e.opInto(t, "task_release", doc{"taskId": task.Id}, owner, &contract.TaskDetail{})
	status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{"projectId": "cs", "taskId": task.Id, "role": "worker",
		"siteTargetId": "agents-other", "access": "write", "branch": true, "requestId": "conflict", "text": "Invented."}, owner)
	if text := fmt.Sprint(body); status != http.StatusConflict || !strings.Contains(text, "binds its runs to site target agents-admin") {
		t.Errorf("explicit target against the task's: got %d %s", status, text)
	}
	var cleared contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": task.Id, "siteTargetId": ""}, owner, &cleared)
	if got := forRole("worker"); got != "" || deref(cleared.SiteTargetId) != "" {
		t.Errorf("cleared: %q %q", got, deref(cleared.SiteTargetId))
	}
	if got := sessionTarget(); got != "" {
		t.Errorf("session after clear: %q", got)
	}
}

// A settings-only revision that adds a second eligible target must not move a run that took the default
// target to another target, which would revoke its browser binding mid-run (T-CBZ-214).
func TestSiteTargetForRunKeepsBindingAcrossSettingsRevision(t *testing.T) {
	e := openTestCoordinator(t, false)
	target := func(id string) doc {
		x := siteTestTarget()
		x["id"], x["scope"] = id, "operator"
		return x
	}
	settings := func(targets ...doc) doc {
		s := siteTestBundle(doc{"mode": "web", "targets": targets})["settings"].(doc)
		s["roles"] = doc{"worker": "coding-worker"}
		return s
	}
	frozen, live := settings(target("agents-admin")), settings(target("agents-admin"), target("agents-other"))
	e.opInto(t, "project_create", doc{"id": "site-test", "requestId": "site-create", "content": doc{"settings": frozen, "contextFiles": []doc{}}}, e.ownerHeaders(), &projectWriteResult{})
	runID, sessionID := newID(), newID()
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := sessionPut(q, &agentSession{ID: sessionID, ProjectID: "site-test", Role: "worker", DirectedBy: testOwnerEmail, Access: "write"}); err != nil {
			return err
		}
		return executionWrite(q, &agentExecution{ID: runID, SessionID: sessionID, ProjectID: "site-test", DirectedBy: testOwnerEmail,
			HostID: ptr("site-host"), State: "running", CreatedAt: nowMs(), Dispatch: &agentDispatch{Access: ptr("write")},
			AgentConfig:     jsonBytes(agentProfile{ID: "coding-worker", Harness: "codex"}),
			ProjectSnapshot: jsonBytes(projectSnapshot{Settings: jsonBytes(frozen)})})
	})
	if err != nil {
		t.Fatal(err)
	}
	err = e.app.store.Read(e.ctx, nil, func(q *Request) error {
		run, err := getExecution(q, runID)
		if err != nil {
			return err
		}
		got, _, reason := siteTargetForRun(q, "site-test", agentView[siteAccessProject](withResolvedRoles(q, agentView[rawObject](live))), run)
		if got == nil || got.Id != "agents-admin" {
			t.Errorf("revised project moved the run: target %v, reason %q", got, reason)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
