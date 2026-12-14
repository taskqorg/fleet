package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// The YouTrack grant states of docs/designs/fleet-project-access.md (Outside-agent YouTrack access): asked refuses
// every known missing precondition at once; an approved grant waits on a fixable one and activates on a check;
// failed is left for causes retry cannot fix.
func TestYoutrackGrantWaitsInsteadOfFailing(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	owner := e.ownerHeaders()
	const email = "wait-youtrack@trial.test"
	const project = "yt-wait"
	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "YouTrack wait", "contextFiles": []string{}}, "contextFiles": []doc{}}}, owner, &doc{})
	e.opInto(t, "people_update", doc{"email": email, "baseVersion": "", "name": "Fixture", "roles": []string{"operator"}, "projects": []string{project}}, owner, &doc{})
	setTools := func(tools []string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "all",
				Tools: tools, Access: connAccess{Projects: []string{project}}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	allTools := append(toolNames(youtrackConnection), "project_apps", "project_app_attach")
	without := func(names ...string) []string {
		return slices.DeleteFunc(slices.Clone(allTools), func(n string) bool { return slices.Contains(names, n) })
	}

	setTools(allTools)
	updateRefused, appReady := true, false
	issue := ytTestIssue(ytTestFirst, ytTestProject, ytTestReviewer, time.Now().Add(-time.Minute).UnixMilli())
	provider := &ytTestProvider{issues: map[string]youtrackIssue{ytTestFirst: issue}}
	oldOpen, oldWarm := youtrackOpen, youtrackTokenWarm
	t.Cleanup(func() { youtrackOpen, youtrackTokenWarm = oldOpen, oldWarm })
	youtrackTokenWarm = func(string) bool { return true }
	youtrackOpen = func(context.Context, *App, string) (youtrackCall, func(), error) {
		return func(ctx context.Context, tool string, args any) contract.CallLine {
			ok := contract.CallLine{Outcome: contract.CallOutcomeOk, Status: 200}
			switch tool {
			case "outside_comment_ready":
				if appReady {
					ok.Output = jsonBytes(doc{"ready": true})
					return ok
				}
				return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 404, ErrorCode: new("http-404")}
			case "handoff_project_update":
				if updateRefused {
					return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 403}
				}
				return ok
			case "outside_app":
				ok.Output = jsonBytes(doc{"id": "9-1", "version": "1.0.0"})
			case "handoff_project_apps":
				ok.Output = jsonBytes([]doc{{"id": "9-2", "app": doc{"id": "9-1"}}})
			case "handoff_app_settings":
				appReady = true
			default:
				return provider.call(ctx, tool, args)
			}
			return ok
		}, func() {}, nil
	}
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: newID(),
		ProjectId: project, YoutrackProjectId: ytTestProject, IssueIds: []string{ytTestFirst},
		ReviewerUserId: new(ytTestReviewer), ReviewerPerson: testOwnerEmail, WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true},
		owner, &doc{})

	askBody := func(id string) doc {
		return doc{"projectId": project, "requestId": id, "kind": "youtrack", "level": "comment", "people": []string{email}, "reason": "wait"}
	}
	grantOf := func(id string) contract.AccessGrantView {
		t.Helper()
		var v contract.AccessGrantsReply
		e.opInto(t, "access_grants", doc{"projectId": project}, owner, &v)
		for _, g := range v.Grants {
			if g.Id == id {
				return g
			}
		}
		t.Fatalf("grant %s not listed", id)
		return contract.AccessGrantView{}
	}
	pass := func() {
		t.Helper()
		if err := kitOf(e.app).passQueue(e.ctx, kitQueueNamed("access-work")); err != nil {
			t.Fatal(err)
		}
	}

	// asked: two missing items at once, and no question opened.
	setTools(without("project_apps", "project_app_attach"))
	status, body := e.callJSON(t, "POST", "/api/ops/access_grant_ask", askBody("refused"), owner)
	if status != 400 || !strings.Contains(string(jsonBytes(body)), "project_apps") || !strings.Contains(string(jsonBytes(body)), "project_app_attach") {
		t.Fatalf("Ask with two missing tools: %d %s", status, body)
	}
	setTools(allTools)
	status, body = e.callJSON(t, "POST", "/api/ops/access_grant_ask", askBody("refused"), owner)
	if status != 400 || !strings.Contains(string(jsonBytes(body)), "Update Project and Update App Content") {
		t.Fatalf("Ask without the connection user's rights: %d %s", status, body)
	}
	var grants contract.AccessGrantsReply
	e.opInto(t, "access_grants", doc{"projectId": project}, owner, &grants)
	if len(grants.Grants) != 0 {
		t.Fatalf("A refused ask left grants: %+v", grants.Grants)
	}

	// asked: preconditions hold, the owner is asked.
	updateRefused = false
	var g contract.AccessGrantView
	e.opInto(t, "access_grant_ask", askBody("ok"), owner, &g)
	if g.State != "asked" || g.QuestionId == nil {
		t.Fatalf("Ask: %+v", g)
	}

	// approved-waiting: a tool lost since the ask; the approval stays, the grant names what is missing.
	setTools(without("comment_add"))
	e.opInto(t, "question_answer", doc{"questionId": *g.QuestionId, "answer": approvalYes}, owner, &doc{})
	pass()
	if w := grantOf(g.Id); w.State != "provisioning" || !strings.Contains(deref(w.Error), "comment_add") {
		t.Fatalf("Waiting grant: %+v", w)
	}
	// ... and stays waiting on a check while the tool is missing.
	e.opInto(t, "access_grant_check", doc{"grant": g.Id}, owner, &doc{})
	pass()
	if w := grantOf(g.Id); w.State != "provisioning" {
		t.Fatalf("Still missing: %+v", w)
	}

	// active: fixed, checked once, no second approval.
	setTools(allTools)
	e.opInto(t, "access_grant_check", doc{"grant": g.Id}, owner, &doc{})
	pass()
	if w := grantOf(g.Id); w.State != "ready" || deref(w.Error) != "" {
		t.Fatalf("Activated grant: %+v", w)
	}

	// failed: a cause retry cannot fix (the binding is gone) fails the approved grant.
	var f contract.AccessGrantView
	e.opInto(t, "access_grant_ask", askBody("second"), owner, &f)
	e.opInto(t, "question_answer", doc{"questionId": *f.QuestionId, "answer": approvalYes}, owner, &doc{})
	lifecycleSQL(t, e, `UPDATE youtrack_binding SET remote_project_id = '0-99' WHERE project_id = $1`, project)
	pass()
	if w := grantOf(f.Id); w.State != "failed" {
		t.Fatalf("Unfixable grant: %+v", w)
	}
}
