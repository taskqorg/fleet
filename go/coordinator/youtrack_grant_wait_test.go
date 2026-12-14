package main

import (
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// The YouTrack grant state table (docs/designs/fleet-project-access.md#outside-agent-youtrack-access): asked,
// approved-waiting, active, failed. One check per row, and one 400 that lists two missing items.
func TestYoutrackGrantWaitsInsteadOfFailing(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	owner := e.ownerHeaders()
	const email, project = "wait-youtrack@trial.test", "yt-wait"
	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "YouTrack wait", "contextFiles": []string{}}, "contextFiles": []doc{}}}, owner, &doc{})
	e.opInto(t, "people_update", doc{"email": email, "baseVersion": "", "name": "Wait agent owner", "roles": []string{"operator"}, "projects": []string{project}}, owner, &doc{})
	setTools := func(tools []string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "all",
				Tools: tools, Access: connAccess{Projects: []string{project}}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	provider := &ytTestProvider{issues: map[string]youtrackIssue{ytTestFirst: ytTestIssue(ytTestFirst, ytTestProject, ytTestReviewer, nowMs())}, events: map[string][]youtrackActivity{}}
	oldOpen := youtrackOpen
	youtrackOpen = provider.open
	t.Cleanup(func() { youtrackOpen = oldOpen })
	all := append(toolNames(youtrackConnection), youtrackSetupTools...)
	without := func(names ...string) []string {
		return slices.DeleteFunc(slices.Clone(all), func(n string) bool { return slices.Contains(names, n) })
	}
	setTools(all)
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: newID(),
		ProjectId: project, YoutrackProjectId: ytTestProject, IssueIds: []string{ytTestFirst},
		ReviewerUserId: new(ytTestReviewer), ReviewerPerson: testOwnerEmail, WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true},
		owner, &doc{})
	askBody := func(id, level string) doc {
		return doc{"projectId": project, "requestId": id, "kind": "youtrack", "level": level, "people": []string{email}, "reason": "Wait"}
	}
	ask := func(id, level string) contract.AccessGrantView {
		t.Helper()
		var g contract.AccessGrantView
		e.opInto(t, "access_grant_ask", askBody(id, level), owner, &g)
		return g
	}
	pass := func() {
		t.Helper()
		if err := kitOf(e.app).passQueue(e.ctx, kitQueueNamed("access-work")); err != nil {
			t.Fatal(err)
		}
	}
	check := func(g contract.AccessGrantView) contract.AccessGrantView {
		t.Helper()
		var v contract.AccessGrantView
		e.opInto(t, "access_grant_check", doc{"grant": g.Id}, owner, &v)
		return v
	}
	approve := func(g contract.AccessGrantView) {
		t.Helper()
		e.opInto(t, "question_answer", doc{"questionId": *g.QuestionId, "answer": approvalYes}, owner, &doc{})
	}

	// One 400 lists every missing item and its fix.
	setTools(without("issue_update", "project_app_attach"))
	status, raw := e.callJSON(t, "POST", "/api/ops/access_grant_ask", askBody("two-missing", "write"), owner)
	body := jsonBytes(raw)
	if status != 400 || !strings.Contains(string(body), "issue_update") || !strings.Contains(string(body), "project_app_attach") || strings.Count(string(body), "fix:") < 2 {
		t.Fatalf("Ask with two missing tools: %d %s", status, body)
	}

	// A connection that is itself unusable still lists its missing tools in the same 400.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "",
			Tools: without("issue_update", "project_app_attach"), Access: connAccess{Projects: []string{project}}})
	}); err != nil {
		t.Fatal(err)
	}
	status, raw = e.callJSON(t, "POST", "/api/ops/access_grant_ask", askBody("three-missing", "write"), owner)
	if body = jsonBytes(raw); status != 400 || !strings.Contains(string(body), "not allowed") || !strings.Contains(string(body), "issue_update") || !strings.Contains(string(body), "project_app_attach") {
		t.Fatalf("Ask with unusable connection: %d %s", status, body)
	}

	// asked: preconditions hold, the card waits for approval.
	setTools(all)
	read := ask("read", "read")
	if read.State != "asked" || read.QuestionId == nil {
		t.Fatalf("Asked row: %+v", read)
	}

	// approved-waiting: a tool vanishes after the ask; approval stands, the grant waits with the missing item named.
	setTools(without("issue_comments"))
	approve(read)
	pass()
	v := check(read)
	if v.State != "provisioning" || v.Error == nil || !strings.Contains(*v.Error, "issue_comments") {
		t.Fatalf("Waiting row: %s %v", v.State, deref(v.Error))
	}

	// active: fixed, the check activates it with no second approval.
	setTools(all)
	pass()
	if v := check(read); v.State != "ready" {
		t.Fatalf("Active row: %s", v.State)
	}

	// approved-waiting at comment level (setup tool missing), then failed once the binding is gone: no retry fixes that.
	setTools(all)
	comment := ask("comment", "comment")
	setTools(without("project_app_attach"))
	approve(comment)
	pass()
	if v := check(comment); v.State != "provisioning" || v.Error == nil || !strings.Contains(*v.Error, "project_app_attach") {
		t.Fatalf("Comment waiting row: %s %v", v.State, deref(v.Error))
	}
	lifecycleSQL(t, e, `UPDATE youtrack_binding SET remote_project_id = '0-99' WHERE project_id = $1`, project)
	pass()
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM access_grant WHERE id=$1`, comment.Id).Scan(&state); err != nil || state != "failed" {
		t.Fatalf("Failed row: %s %v", state, err)
	}
	if v := check(comment); v.Error == nil || !strings.Contains(*v.Error, "binding") { // the check retries a failed grant; the error stays until the next pass
		t.Fatalf("Failed row error: %v", deref(v.Error))
	}
}

// A setup 403 names every permission the connection user needs, Create Comment included.
func TestYoutrackAppError403NamesPermissions(t *testing.T) {
	err := youtrackAppError("attach the app", contract.CallLine{Status: 403}, "retry")
	for _, want := range []string{"Update Project", "Update App Content", "Create Comment"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("403 error %v lacks %q", err, want)
		}
	}
}
