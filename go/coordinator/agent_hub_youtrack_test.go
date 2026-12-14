package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// A named YouTrack grant controls discovery and dispatch, with provider project
// confinement and history attribution even on a long-lived MCP session.
func TestAgentHubYoutrackGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	owner := e.ownerHeaders()
	const email = "outside-youtrack@trial.test"
	const project = "yt-outside"
	const issueKey = "FIX-12"

	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "YouTrack fixture", "contextFiles": []string{}}, "contextFiles": []doc{}}}, owner, &doc{})
	e.opInto(t, "people_update", doc{"email": email, "baseVersion": "", "name": "Fixture agent owner", "roles": []string{"operator"}, "projects": []string{project}}, owner, &doc{})
	setTools := func(tools []string) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "all",
				Tools: tools, Access: connAccess{Projects: []string{project}}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	allTools := toolNames(youtrackConnection)
	setTools(allTools)

	issue := ytTestIssue(ytTestFirst, ytTestProject, ytTestReviewer, time.Now().Add(-time.Minute).UnixMilli())
	issue.Key = issueKey
	provider := &ytTestProvider{issues: map[string]youtrackIssue{
		ytTestFirst:       issue,
		ytTestRemoteOther: {ID: ytTestRemoteOther, Key: "OTHER-1", Project: youtrackRef{ID: "0-99"}},
	}}
	oldOpen := youtrackOpen
	t.Cleanup(func() { youtrackOpen = oldOpen })
	var posts int
	commentAppEnabled := false
	invalidComments := false
	youtrackOpen = func(_ context.Context, _ *App, pid string) (youtrackCall, func(), error) {
		if pid != project {
			t.Fatalf("Opened YouTrack for %s", pid)
		}
		return func(ctx context.Context, tool string, args any) contract.CallLine {
			var output any
			switch tool {
			case "outside_issues_search":
				if q := args.(hubYoutrackProviderArgs).Query; !strings.HasPrefix(q, "project: {FLT}") {
					t.Fatalf("Search query %q", q)
				}
				output = []youtrackIssue{provider.issues[ytTestFirst], provider.issues[ytTestRemoteOther]}
			case "outside_comment_ready":
				if !commentAppEnabled {
					return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 404, ErrorCode: new("http-404")}
				}
				output = doc{"ready": true}
			case "handoff_permissions":
				output = []doc{
					{"permission": doc{"key": "k1", "name": "Update Project"}, "global": true},
					{"permission": doc{"key": "k2", "name": "Update App Content"}, "global": true},
					{"permission": doc{"key": "k3", "name": "Create Issue"}, "global": true},
					{"permission": doc{"key": "k4", "name": "Update Issue"}, "global": true},
				}
			case "outside_app":
				output = doc{"id": "9-1", "version": "1.0.0"}
			case "handoff_project_apps":
				output = []doc{{"id": "9-2", "app": doc{"id": "9-1"}}}
			case "handoff_app_settings":
				spec := args.(youtrackSettingsArgs)
				if spec.Project != ytTestProject || spec.Configuration != "9-2" || !spec.Enabled {
					t.Fatalf("Wrong comment app activation: %+v", spec)
				}
				commentAppEnabled = true
				output = doc{"isActive": true}
			case "outside_issue_comments":
				if invalidComments {
					output = nil // JSON null: Fleet rejects it as an invalid response
					break
				}
				output = []doc{
					{"id": "4-12", "text": "verification", "issue": doc{"project": doc{"id": ytTestProject}}},
					{"id": "4-13", "text": "outside project", "issue": doc{"project": doc{"id": "0-99"}}},
				}
			case "outside_comment_add":
				params := args.(hubYoutrackProviderArgs)
				if params.BoundProject != ytTestProject || params.Issue != issueKey {
					t.Fatalf("Wrong comment target: %v", params)
				}
				if !strings.Contains(params.Text, "via Fleet") || !strings.Contains(params.Text, email) {
					t.Fatalf("Comment lacks attribution: %q", params.Text)
				}
				posts++
				output = doc{"id": "4-12", "text": params.Text}
			case "outside_issue_get", "outside_issue_create", "outside_issue_update":
				params := args.(hubYoutrackProviderArgs)
				if params.BoundProject != ytTestProject || tool != "outside_issue_create" && params.Issue != ytTestFirst {
					t.Fatalf("Wrong provider target: %s %v", tool, params)
				}
				output = provider.issues[ytTestFirst]
			default:
				return provider.call(ctx, tool, args)
			}
			return contract.CallLine{CallId: "fixture-call", Outcome: contract.CallOutcomeOk, Status: 200, Output: jsonBytes(output)}
		}, func() {}, nil
	}

	binding := newID()
	e.opInto(t, "youtrack_project_connect", contract.YoutrackProjectConnectRequest{BindingId: binding,
		ProjectId: project, YoutrackProjectId: ytTestProject, IssueIds: []string{ytTestFirst},
		ReviewerUserId: new(ytTestReviewer), ReviewerPerson: testOwnerEmail, WebhookTokenSha256: sha256hex([]byte(ytTestSecret)), ZeroPii: true},
		owner, &doc{})

	person, err := e.app.resolveAccess(e.ctx, email)
	if err != nil || person == nil {
		t.Fatalf("resolve: %v", err)
	}
	tools := func(p *Person) []string {
		t.Helper()
		list, err := e.app.agentHubToolsList(e.ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, tool := range list {
			if strings.HasPrefix(tool.Name, "youtrack_") {
				names = append(names, tool.Name)
			}
		}
		return names
	}
	ask := func(level string) contract.AccessGrantView {
		t.Helper()
		var grant contract.AccessGrantView
		e.opInto(t, "access_grant_ask", doc{"projectId": project, "requestId": level, "kind": "youtrack",
			"level": level, "people": []string{email}, "reason": "Verify outside-agent YouTrack access"}, owner, &grant)
		return grant
	}
	approve := func(g contract.AccessGrantView) {
		t.Helper()
		if g.QuestionId == nil {
			t.Fatalf("No approval for %+v", g)
		}
		e.opInto(t, "question_answer", doc{"questionId": *g.QuestionId, "answer": approvalYes}, owner, &doc{})
		if got := tools(person); len(got) != 0 {
			t.Fatalf("Tools before the grant is verified: %v", got)
		}
		if err := kitOf(e.app).passQueue(e.ctx, kitQueueNamed("access-work")); err != nil {
			t.Fatal(err)
		}
	}
	revoke := func(g contract.AccessGrantView) {
		t.Helper()
		var view contract.AccessGrantView
		e.opInto(t, "access_grant_revoke", doc{"grant": g.Id}, owner, &view)
		if view.State != "revoked" {
			t.Fatalf("Revoke state: %s", view.State)
		}
	}
	read := ask("read")
	if got := tools(person); len(got) != 0 {
		t.Fatalf("Pending grant advertised %v", got)
	}
	approve(read)
	if got := tools(person); !slices.Equal(got, []string{"youtrack_issues_search", "youtrack_issue_get", "youtrack_issue_comments"}) {
		t.Fatalf("Read tools: %v", got)
	}
	revoke(read)
	comment := ask("comment")
	approve(comment)
	if got := tools(person); len(got) != 4 || !slices.Contains(got, "youtrack_comment_add") {
		t.Fatalf("Comment tools: %v", got)
	}
	other, err := e.app.resolveAccess(e.ctx, testOwnerEmail)
	if err != nil || len(tools(other)) != 0 {
		t.Fatalf("Unnamed owner discovered YouTrack tools: %v", err)
	}

	var grants contract.AccessGrantsReply
	e.opInto(t, "access_grants", doc{"projectId": project}, owner, &grants)
	if !slices.ContainsFunc(grants.Grants, func(g contract.AccessGrantRead) bool {
		return g.Id == comment.Id && g.State == "ready" && g.Server == "" && deref(g.Connection) == youtrackConnection
	}) {
		t.Fatalf("Access grants did not list the active YouTrack grant: %+v", grants)
	}
	lifecycleSQL(t, e, `INSERT INTO oauth_client (client_id, client_name, redirect_uris)
		VALUES ('yt-client', 'fixture', ARRAY['http://localhost/callback']);
		INSERT INTO agent_connection (id, person_email, label, client_id, client_claim, run_token_id)
		VALUES ('yt-agent', 'outside-youtrack@trial.test', 'fixture', 'yt-client', 'fixture', 'fixture-token')`)
	auth := &hubAuthContext{person: person, connID: "yt-agent"}
	call := func(tool string, args doc, succeeds bool) string {
		t.Helper()
		args["projectId"] = project
		raw, _ := json.Marshal(args) // not jsonBytes: the wire keeps \u0000 as sent by a caller
		result, rpcErr := e.app.agentHubToolCall(e.ctx, nil, auth, "mcp-yt-test", "youtrack_"+tool, raw)
		if rpcErr != nil || result.IsError == succeeds {
			t.Fatalf("%s: %+v, %v", tool, result, rpcErr)
		}
		return result.Content[0].Text
	}

	call("issue_create", doc{"summary": "Comment cannot create"}, false)
	if reply := call("issues_search", doc{"query": "project: OTHER"}, true); strings.Contains(reply, "OTHER-1") || !strings.Contains(reply, issueKey) {
		t.Fatalf("Search scope: %s", reply)
	}
	if reply := call("issues_search", doc{"query": "issue id: " + issueKey}, true); strings.Contains(reply, "OTHER-1") || !strings.Contains(reply, issueKey) {
		t.Fatalf("Text search: %s", reply)
	}
	call("issue_get", doc{"issue": issueKey}, true)
	call("comment_add", doc{"issue": ytTestRemoteOther, "text": "Refuse by immutable ID"}, false)
	call("comment_add", doc{"issue": "OTHER-1", "text": "Refuse by readable key"}, false)
	call("comment_add", doc{"issue": issueKey, "text": "verification"}, true)
	if reply := call("issue_comments", doc{"issue": issueKey}, true); strings.Contains(reply, "outside project") || !strings.Contains(reply, "verification") {
		t.Fatalf("Comment scope: %s", reply)
	}
	if posts != 1 {
		t.Fatalf("Provider accepted %d comments", posts)
	}
	var history json.RawMessage
	err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM execution
		WHERE kind = 'tool_run' AND project_id = $1 AND directed_by = $2 AND state = 'succeeded'
		  AND data->>'tool' = 'youtrack_comment_add'`, project, email).Scan(&history)
	var record callData
	if err != nil || json.Unmarshal(history, &record) != nil || deref(record.AgentConnectionID) != "yt-agent" || deref(record.McpSessionID) != "mcp-yt-test" {
		t.Fatalf("Comment attribution: %s, %v", history, err)
	}
	if deref(record.Detail) != issueKey {
		t.Fatalf("History lacks the issue: %s", history)
	}
	if !strings.Contains(hubYoutrackAttribution(person), person.Email+") via Fleet") {
		t.Fatalf("Attribution: %q", hubYoutrackAttribution(person))
	}
	var activityDetail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT detail->>'detail' FROM activity
		WHERE project_id = $1 AND detail->>'tool' = 'youtrack_comment_add' AND outcome = 'ok' LIMIT 1`, project).Scan(&activityDetail); err != nil || activityDetail != issueKey {
		t.Fatalf("Activity detail %q: %v", activityDetail, err)
	}
	var own contract.MyAccessReply
	headers := map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}
	e.opInto(t, "my_access", doc{"projectId": project}, headers, &own)
	if len(own.Projects) != 1 || len(own.Projects[0].Grants) != 1 || own.Projects[0].Grants[0].Id != comment.Id {
		t.Fatalf("Effective access: %+v", own)
	}

	// The recorded query is exactly as received, NUL removed, on every path.
	recorded := func(detail string) int {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution
			WHERE kind = 'tool_run' AND directed_by = $1 AND data->>'detail' = $2`, email, detail).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	long := strings.Repeat("long query ", 30) + "end"
	for _, c := range []struct {
		name, query, want string
		extra             doc
		succeeds          bool
	}{
		{"whitespace kept", "  status: Open  ", "query:   status: Open  ", nil, true},
		{"replacement char", "a\ufffd b", "query: a\ufffd b", nil, true},
		{"long", long, "query: " + long, nil, true},
		{"NUL removed", "a\x00b", "query: ab", nil, true},
		{"unknown argument", " unknown arg ", "query:  unknown arg ", doc{"bogus": 1}, false},
	} {
		args := doc{"query": c.query}
		for k, v := range c.extra {
			args[k] = v
		}
		call("issues_search", args, c.succeeds)
		if recorded(c.want) != 1 {
			t.Errorf("%s: recorded %d times, want %q once", c.name, recorded(c.want), c.want)
		}
	}
	call("issue_get", doc{"issue": " ref as received\x00 "}, false)
	if recorded(" ref as received ") != 1 {
		t.Error("issue reference not recorded as received")
	}
	// A refusal after the issue resolves still records the reference as sent.
	call("comment_add", doc{"issue": ytTestFirst, "text": ""}, false)
	if recorded(ytTestFirst) != 1 {
		t.Error("refused comment did not record the issue as received")
	}
	invalidComments = true
	call("issue_comments", doc{"issue": ytTestFirst}, false)
	invalidComments = false
	if recorded(ytTestFirst) != 2 {
		t.Error("invalid comments response replaced the issue as sent")
	}
	call("issue_get", doc{"issue": ""}, false)
	if recorded("") < 1 {
		t.Error("empty issue not recorded as empty")
	}

	revoke(comment)
	if got := tools(person); len(got) != 0 {
		t.Fatalf("Revoked tool list: %v", got)
	}
	call("comment_add", doc{"issue": issueKey, "text": "Revoked"}, false)
	call("issues_search", doc{"query": " after revoke "}, false)
	if recorded("query:  after revoke ") != 1 {
		t.Error("refused search after revoke did not record the query")
	}

	withoutUpdate := slices.DeleteFunc(slices.Clone(allTools), func(name string) bool { return name == "issue_update" })
	setTools(withoutUpdate)
	status, _ := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "write-unavailable", "kind": "youtrack",
		"level": "write", "people": []string{email}, "reason": "Missing update capability"}, owner)
	if status != 400 {
		t.Fatalf("Write grant accepted without issue_update: %d", status)
	}
	setTools(allTools)
	write := ask("write")
	approve(write)
	if got := tools(person); len(got) != 6 {
		t.Fatalf("Write tool list: %v", got)
	}
	call("issue_create", doc{"summary": "Fixture", "project": doc{"id": "0-99"}}, false)
	call("issue_create", doc{"summary": "Fixture"}, true)
	call("issue_update", doc{"issue": issueKey, "description": ""}, true)
	setTools(withoutUpdate)
	if got := tools(person); len(got) != 0 {
		t.Fatalf("Incomplete write grant advertised %v", got)
	}
	setTools(allTools)
	lifecycleSQL(t, e, `UPDATE youtrack_binding SET remote_project_id = '0-99' WHERE project_id = 'yt-outside'`)
	if got := tools(person); len(got) != 0 {
		t.Fatalf("A rebound grant advertised %v", got)
	}
	call("issue_update", doc{"issue": "OTHER-1", "summary": "Refuse after rebound"}, false)
}
