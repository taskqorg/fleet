package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"fleet/contract"
)

func TestPersonGroupAudience(t *testing.T) {
	group := contract.PersonGroupSummary{Id: "team", Name: "Team"}
	for _, test := range []struct {
		name        string
		people      []string
		groups      []contract.PersonGroupSummary
		allowed     bool
		direct, via bool
	}{
		{name: "direct", people: []string{"MEMBER@trial.test"}, allowed: true, direct: true},
		{name: "through a group", groups: []contract.PersonGroupSummary{group}, allowed: true, via: true},
		{name: "both", people: []string{"member@trial.test"}, groups: []contract.PersonGroupSummary{group}, allowed: true, direct: true, via: true},
		{name: "member removed"},
		{name: "group no longer exists", groups: []contract.PersonGroupSummary{{Id: "other", Name: "Team"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &Person{Email: "member@trial.test", Groups: test.groups, Grants: []personGrant{{Kind: "project", ID: "cs"}}}
			g := accessGrant{accessGrantPayload: accessGrantPayload{People: test.people, Groups: []string{group.Id}}}
			g.ProjectID, g.Level = "cs", "read"
			source := grantAccessSource(g, p)
			if grantAudienceAllows(g, p) != test.allowed || source.Direct != test.direct ||
				(len(source.Groups) != 0) != test.via || source.Project {
				t.Fatalf("effective source: %+v", source)
			}
		})
	}
}

// A removed member loses access on existing OAuth and gateway credentials. A
// separate direct grant still applies for newly authenticated connections.
func TestPersonGroupMembershipAndRevocation(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	const email = "outsider@trial.test"
	owner := e.ownerHeaders()
	member := map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}
	e.opInto(t, "project_create", doc{"id": "group-fixture", "requestId": "group-fixture",
		"content": doc{"settings": doc{"id": "group-fixture", "name": "Group fixture", "contextFiles": []string{}}, "contextFiles": []any{}}}, owner, &doc{})
	change := func(body doc) contract.PersonGroupChangeReply {
		t.Helper()
		var out contract.PersonGroupChangeReply
		e.opInto(t, "person_group_change", body, owner, &out)
		return out
	}
	group := change(doc{"action": "create", "name": "Team"})
	change(doc{"action": "addMember", "group": group.Id, "email": email})
	change(doc{"action": "addMember", "group": group.Id, "email": email})
	change(doc{"action": "rename", "group": group.Id, "name": "Operators"})
	e.opInto(t, "project_person_groups_change", doc{"projectId": "group-fixture", "add": []string{group.Id}}, owner, &doc{})
	if status, _ := e.callJSON(t, "POST", "/api/ops/person_groups", doc{}, member); status != 403 {
		t.Fatalf("member listed the owner’s groups, status %d", status)
	}
	lifecycleSQL(t, e, `INSERT INTO access_server (id,address,host_key) VALUES ('fixture','fixture.invalid','ssh-ed25519 AAAA');
		INSERT INTO api_connection (id,name,provider,holder,payload) VALUES
		('connection:fixture-db','fixture-db','project-postgres','owner@trial.test','{"access":{"projects":["group-fixture"]},"intake":"all","tools":["sql_execute"]}'),
		('connection:fixture-files','fixture-files','project-files','owner@trial.test','{"access":{"projects":["group-fixture"]},"intake":"all","tools":["files_list"]}'),
		('connection:fixture-connector','fixture-connector','youtrack','owner@trial.test','{"intake":"all","tools":["issues_search"]}');
		INSERT INTO access_grant (id,project_id,server_id,kind,level,request_id,asked_by,state,payload) VALUES
		('fixture-db','group-fixture','fixture','postgres','write','fixture-db','owner@trial.test','ready','{"connection":"fixture-db","scope":{"database":"fixture","tables":["*"],"exclude":["sessions"]}}'),
		('fixture-files','group-fixture','fixture','files','read','fixture-files','owner@trial.test','ready','{"connection":"fixture-files","scope":{"paths":["/fixture"]}}');`)
	for _, grant := range []string{"fixture-db", "fixture-files"} {
		var view contract.AccessGrantView
		e.opInto(t, "access_grant_people", doc{"grant": grant, "addGroups": []string{group.Id}}, owner, &view)
		if len(view.Effective) != 1 || view.Effective[0].Email != email || view.Effective[0].Source.Direct ||
			len(view.Effective[0].Source.Groups) != 1 || view.Effective[0].Source.Groups[0].Name != "Operators" {
			t.Fatalf("%s effective audience: %+v", grant, view.Effective)
		}
	}
	e.opInto(t, "connections_set_access", doc{"connection": "fixture-connector", "access": doc{"groups": []string{group.Id}}}, owner, &doc{})
	var mine contract.MyAccessReply
	e.opInto(t, "my_access", doc{"projectId": "group-fixture"}, member, &mine)
	if len(mine.Connectors) != 1 || len(mine.Connectors[0].Source.Groups) != 1 ||
		len(mine.Projects) != 1 || mine.Projects[0].Membership.Direct ||
		len(mine.Projects[0].Membership.Groups) != 1 || len(mine.Projects[0].Grants) != 2 {
		t.Fatalf("group member’s project access: %+v", mine)
	}
	if status, _ := e.callJSON(t, "POST", "/api/ops/person_group_change", doc{"action": "delete", "group": group.Id}, owner); status != 409 {
		t.Fatalf("deleted an assigned group, status %d", status)
	}

	var access contract.AccessGrantsReply
	e.opInto(t, "access_grants", doc{"projectId": "group-fixture"}, member, &access)
	if len(access.Grants) != 2 || len(access.Connectors) != 1 || len(access.Connectors[0].Source.Groups) != 1 {
		t.Fatalf("member's grant listing: %+v", access)
	}
	e.opInto(t, "access_grants", doc{"projectId": "group-fixture"}, owner, &access)
	if len(access.Connectors) != 1 || len(access.Connectors[0].Groups) != 1 {
		t.Fatalf("owner's group-only connector listing: %+v", access.Connectors)
	}
	// Staging must first read the grant under the resolved group project scope.
	// The file transport stands in only after it receives the eligible director.
	func() {
		previous := pipelineRefFetch
		defer func() { pipelineRefFetch = previous }()
		reached := errors.New("fixture gateway reached")
		pipelineRefFetch = func(_ context.Context, _ *App, project, director, _ string, _ contract.PipelineRunRef, _ string) (string, refFile, error) {
			if project != "group-fixture" || director != email {
				t.Fatalf("staging project or director: %s, %s", project, director)
			}
			return "", refFile{}, reached
		}
		_, _, err := pipelineRefStage(e.ctx, e.app, email, "group-fixture", pipelineInputRef{Path: "sample", Connection: "fixture-files", File: "/fixture/sample"})
		if err != reached {
			t.Fatalf("group-only director could not stage the referenced file: %v", err)
		}
	}()
	// A file-by-reference stage must mint under the director's current audience.
	token, release, err := readTokenForPerson(e.ctx, e.app, "fixture-files", "group-fixture", email)
	if err != nil || token == "" {
		t.Fatalf("staging token for permitted member: %v", err)
	}
	release()
	if _, _, err := readTokenForPerson(e.ctx, e.app, "fixture-files", "group-fixture", testOwnerEmail); err == nil {
		t.Fatal("a project owner's personal staging bypassed the named audience")
	}
	if err := readTokensEnd(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "connections_set_intake", doc{"connection": "fixture-db", "intake": "paused"}, owner, &doc{})
	p, err := e.app.resolveAccess(e.ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.app.dispatchHubTool(e.ctx, nil, &hubAuthContext{person: p}, "my_access", jsonBytes(doc{}))
	if err != nil {
		t.Fatal(err)
	}
	var outside struct {
		Effective []contract.MyAccessProject `json:"effectiveAccess"`
	}
	if err := lenientDecode(jsonBytes(out.result), &outside); err != nil {
		t.Fatal(err)
	}
	if len(outside.Effective) != 1 || len(outside.Effective[0].Grants) != 0 {
		t.Fatalf("paused connector still shown as usable outside access: %+v", outside)
	}
	e.opInto(t, "connections_set_intake", doc{"connection": "fixture-db", "intake": "all"}, owner, &doc{})

	const oauth = "fixture-oauth-bearer"
	const gatewaySHA = "fixture-hub-token"
	const runSHA = "fixture-run-token"
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	lifecycleSQL(t, e, `INSERT INTO oauth_client (client_id,client_name,redirect_uris) VALUES ('fixture-client','Fixture','{}');
		INSERT INTO agent_connection (id,person_email,label,client_id,client_claim,run_token_id)
		VALUES ('fixture-hub','outsider@trial.test','Fixture','fixture-client','Fixture','run-fixture-hub');
		INSERT INTO run_token (id,sha256,directed_by,personal,payload) VALUES
		('run-fixture-hub','fixture-hub-token','outsider@trial.test','agent-conn:fixture-hub','{"connections":[]}');
		INSERT INTO run_token (id,sha256,directed_by,project_id,payload)
		VALUES ('run-fixture-run','fixture-run-token','outsider@trial.test','group-fixture','{"connections":["fixture-files","fixture-connector"]}');`)
	lifecycleSQL(t, e, `INSERT INTO oauth_token (id,sha256,kind,agent_connection_id,client_id,person_email,expires_at)
		VALUES ('fixture-access',$1,'access','fixture-hub','fixture-client','outsider@trial.test', now()+interval '1 hour');`, sha256hex([]byte(oauth)))
	hub := e.app.hub()
	sid := hub.createSession("fixture-hub")
	snapshot := func(sha string) []string {
		t.Helper()
		var snap contract.GatewaySnapshot
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { snap, err = connSnapshot(q); return }); err != nil {
			t.Fatal(err)
		}
		for _, token := range snap.Tokens {
			if token.Sha256 == sha {
				return token.Connections
			}
		}
		return nil
	}
	if allowed := snapshot(gatewaySHA); !slices.Contains(allowed, "fixture-db") {
		t.Fatalf("group write grant absent from hub credentials: %v", allowed)
	}
	if allowed := snapshot(runSHA); !slices.Contains(allowed, "fixture-files") || !slices.Contains(allowed, "fixture-connector") {
		t.Fatalf("file or connector group grant absent from run credentials: %v", allowed)
	}
	change(doc{"action": "removeMember", "group": group.Id, "email": email})
	if hub.validSession(sid, "fixture-hub") || snapshot(gatewaySHA) != nil || snapshot(runSHA) != nil {
		t.Fatal("group removal left an active session or gateway credential")
	}
	if status, _ := e.callJSON(t, "POST", "/mcp", doc{"jsonrpc": "2.0", "id": 1, "method": "ping"},
		map[string]string{"Authorization": "Bearer " + oauth}); status != 401 {
		t.Fatalf("group removal left an OAuth credential active, status %d", status)
	}
	if status, _ := e.callJSON(t, "POST", "/api/ops/my_access", doc{"projectId": "group-fixture"}, member); status != 404 {
		t.Fatalf("former member can still inspect the project, status %d", status)
	}
	change(doc{"action": "addMember", "group": group.Id, "email": email})
	if snapshot(runSHA) != nil || snapshot(gatewaySHA) != nil {
		t.Fatal("re-adding a member restored a credential issued before revocation")
	}
	change(doc{"action": "removeMember", "group": group.Id, "email": email})
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_grant_people", doc{"grant": "fixture-files", "removeGroups": []string{group.Id}}, owner); status != 409 {
		t.Fatalf("removing an empty group opened a restricted read grant, status %d", status)
	}
	e.opInto(t, "access_grant_people", doc{"grant": "fixture-db", "removeGroups": []string{group.Id}}, owner, &doc{})
	e.opInto(t, "access_grant_people", doc{"grant": "fixture-files", "removeGroups": []string{group.Id}, "add": []string{testOwnerEmail}}, owner, &doc{})
	e.opInto(t, "project_person_groups_change", doc{"projectId": "group-fixture", "remove": []string{group.Id}}, owner, &doc{})
	e.opInto(t, "connections_set_access", doc{"connection": "fixture-connector", "access": doc{"groups": []string{}}}, owner, &doc{})
	change(doc{"action": "delete", "group": group.Id})
	var list contract.PersonGroupsReply
	e.opInto(t, "person_groups", doc{}, owner, &list)
	if len(list.Groups) != 0 {
		t.Fatalf("deleted group remains visible: %+v", list.Groups)
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND actor=$2`,
		"person-group:"+group.Id, testOwnerEmail).Scan(&audits); err != nil || audits != 9 {
		t.Fatalf("group audits: got %d, want 9 (%v)", audits, err)
	}
}
