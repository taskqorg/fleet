package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: access_grants (docs/designs/fleet-project-access.md) shows a person only the grants of their projects,
// also without projectId (the access_grant row policy); answers the enroll command for a server to enroll to a
// full-access person only; and every grant or server write is a change (kinds access-grant, access-server) that reaches
// the people who see it (a grant's project; a server, everyone), so the Access screens reread at once. Risk: a grant leaks to another project's people, the ~18 KB root command reaches a
// person who may not enroll servers, or an approval answered in Needs you never reaches an open Access facet.
func TestAccessGrantsScopeEnrollAndChanges(t *testing.T) {
	e := openTestCoordinator(t, false)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	if _, err := accessKey("provisioner"); err != nil { // access_server_add makes it; the read only loads it
		t.Fatal(err)
	}
	exec(`INSERT INTO access_server (id, address, host_key, enrolled_at, payload) VALUES ('jump', '10.0.0.1', 'ssh-ed25519 AAAA', now(), $1)`,
		`{"checked": {"at": 1, "ok": true, "version": "`+fleetProvisionVersion(fleetProvisionScript)+`"}}`)
	exec(`INSERT INTO access_server (id, address, via) VALUES ('pds9', '10.0.0.9', 'jump')`)
	for _, g := range [][2]string{{"ag-1", "desiign"}, {"ag-2", "hello-world"}} {
		exec(`INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, payload)
		 VALUES ($1, $2, 'pds9', 'mysql', 'read', $1, 'agent:worker', '{"scope": {"database": "d", "tables": ["t"]}, "reason": "r"}')`, g[0], g[1])
	}
	as := func(email string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}
	}
	read := func(email string) contract.AccessGrantsReply {
		t.Helper()
		var r contract.AccessGrantsReply
		e.opInto(t, "access_grants", doc{}, as(email), &r)
		return r
	}
	enroll := func(r contract.AccessGrantsReply, id string) string {
		for _, s := range r.Servers {
			if s.Id == id {
				return deref(s.Enroll)
			}
		}
		t.Fatalf("no server %s in %+v", id, r.Servers)
		return ""
	}

	member := read("member@trial.test")
	if len(member.Grants) != 1 || member.Grants[0].Id != "ag-1" {
		t.Fatalf("member sees grants %+v, want only ag-1 (project desiign)", member.Grants)
	}
	if got := enroll(member, "pds9"); got != "" {
		t.Fatalf("member gets the enroll command (%d bytes)", len(got))
	}
	for _, email := range []string{testOwnerEmail, "agents@trial.test"} {
		r := read(email)
		if len(r.Grants) != 2 {
			t.Fatalf("%s sees %d grants, want 2", email, len(r.Grants))
		}
		if got := enroll(r, "pds9"); !strings.HasPrefix(got, "sudo sh -c ") || !strings.Contains(got, "fleet-provision install ") {
			t.Fatalf("%s: enroll for pds9 = %.80q", email, got)
		}
		if got := enroll(r, "jump"); got != "" {
			t.Fatalf("%s: an enrolled server carries the enroll command", email)
		}
	}

	// The member's change feed: the head first, then what the next writes bring.
	var head contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, as("member@trial.test"), &head)
	exec(`UPDATE access_grant SET state = 'provisioning' WHERE id = 'ag-1'`)
	exec(`UPDATE access_grant SET state = 'provisioning' WHERE id = 'ag-2'`)
	exec(`UPDATE access_server SET enrolled_at = now() WHERE id = 'pds9'`)
	var feed contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{"cursor": head.Cursor}, as("member@trial.test"), &feed)
	var seen []string
	for _, c := range feed.Changes {
		seen = append(seen, string(c.Kind)+":"+c.Id)
	}
	if got := strings.Join(seen, ","); got != "access-grant:ag-1,access-server:pds9" {
		t.Fatalf("member's feed %s, want its own project's grant and the server (a server belongs to no project)", got)
	}
	var kinds []string
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT kind || ':' || id || ':' || coalesce(project_id, '') FROM change WHERE kind IN ('access-grant', 'access-server') ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	rows.Close()
	want := "access-server:jump:,access-server:pds9:,access-grant:ag-1:desiign,access-grant:ag-2:hello-world,access-grant:ag-1:desiign,access-grant:ag-2:hello-world,access-server:pds9:"
	if got := strings.Join(kinds, ","); got != want {
		t.Fatalf("changes %s, want %s", got, want)
	}
	// The same write refreshes the list, effective access and the groups' usage.
	if got := strings.Join(contract.Touches("access-grant", "ag-1"), ","); got != "access_grants,my_access,person_groups" {
		t.Fatalf("an access-grant change touches %s, want access_grants,my_access,person_groups", got)
	}
}

// Requirement: every agent run asks for its project's access connections, also a session started before its profile
// listed project-access (sessions keep their profile snapshot); risk: the DAM agent's approved grant never reached it.
func TestRunConnectionsAddProjectAccess(t *testing.T) {
	if got := runConnections([]string{"youtrack"}); strings.Join(got, ",") != "youtrack,project-access" {
		t.Fatalf("old snapshot: %v", got)
	}
	if got := runConnections(nil); strings.Join(got, ",") != "project-access" {
		t.Fatalf("no connections: %v", got)
	}
	if got := runConnections([]string{"project-access", "tavily"}); strings.Join(got, ",") != "project-access,tavily" {
		t.Fatalf("already listed: %v", got)
	}
}

// Requirement: requesting "gitlab" in a profile's connections expands to active gitlab-provider connections
// allowed for the run's project (such as gradus-gitlab on dam), and refuses "gitlab" on projects without
// a grant (FLT-70).
func TestAccessExpandGitlabProvider(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	var ignore map[string]any
	e.opInto(t, "connections_create", map[string]any{"name": "gradus-gitlab", "provider": "gitlab"}, h, &ignore)
	e.opInto(t, "connections_set_access", map[string]any{
		"connection": "gradus-gitlab",
		"access":     map[string]any{"projects": []string{"dam"}},
	}, h, &ignore)

	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		dam := "dam"
		other := "fleet"
		granted, err := mintSpecs(q, mintRun{ProjectID: &dam}, []string{"gitlab", "project-access"})
		if err != nil {
			return err
		}
		if len(granted.Connections) != 1 || granted.Connections[0].Name != "gradus-gitlab" {
			t.Fatalf("dam connections = %+v, want gradus-gitlab", granted.Connections)
		}
		if len(granted.Refused) != 0 {
			t.Fatalf("dam refused = %v, want empty", granted.Refused)
		}
		var toolNames []string
		for _, tl := range granted.Connections[0].Tools {
			toolNames = append(toolNames, tl.Name)
		}
		for _, want := range []string{"mr_merge", "pipeline_run"} {
			if !strings.Contains(strings.Join(toolNames, ","), want) {
				t.Fatalf("gradus-gitlab missing %s in %v", want, toolNames)
			}
		}

		denied, err := mintSpecs(q, mintRun{ProjectID: &other}, []string{"gitlab"})
		if err != nil {
			return err
		}
		if len(denied.Connections) != 0 || strings.Join(denied.Refused, ",") != "gitlab" {
			t.Fatalf("fleet got %+v refused=%v, want refused=[gitlab]", denied.Connections, denied.Refused)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A retained worker profile can receive a newly implied Bugsink connection.
// The same grant admits bounded recovery and carries only the worker project's scope.
func TestWorkerBugsinkProfileExpansion(t *testing.T) {
	e := openTestCoordinator(t, false)
	const mapped, unmapped = "mapped-errors", "unmapped-errors"
	h := e.ownerHeaders()
	operator := e.ownerHeaders()
	operator["X-Fleet-Person"] = "outsider@trial.test"
	code, body := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": mapped, "requestId": "unapproved-mapping", "content": doc{
		"settings":     doc{"id": mapped, "name": mapped, "contextFiles": []string{"rules.md"}, "errors": doc{"bugsink": []string{"other-errors"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Bugsink fixture."}},
	}}, operator)
	if code != 403 || body["message"] != "Changing the Bugsink project mapping requires Fleet administration access" {
		t.Fatalf("operator could grant an external Bugsink project: %d %v", code, body)
	}
	var mappedRevision int64
	for _, project := range []string{mapped, unmapped} {
		settings := doc{"id": project, "name": project, "contextFiles": []string{"rules.md"}, "roles": doc{"worker": "coding-worker", "pm": "pm"}}
		if project == mapped {
			settings["errors"] = doc{"bugsink": []string{"fixture-errors"}}
		}
		var created projectWriteResult
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "Bugsink fixture."}},
		}}, h, &created)
		if project == mapped {
			mappedRevision = created.Revision
		}
	}
	e.opInto(t, "connections_create", doc{"name": "bugsink", "provider": "bugsink"}, h, &doc{})
	e.opInto(t, "connections_set_access", doc{"connection": "bugsink", "access": doc{"projects": []string{"*"}}}, h, &doc{})

	task, sid, prior := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, prior, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, task, mapped, awaitingRecovery)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"role":"worker","agentConfig":{"id":"coding-worker","harness":"codex","connections":["youtrack"]}}' WHERE id=$1`, sid, mapped)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,data='{"report":{"outcome":"failed","blockedConnection":{"connection":"bugsink","tool":"issue_get"}}}' WHERE id=$1`, prior, mapped)

	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		denied, err := mintSpecs(q, mintRun{ProjectID: new(unmapped), SessionRole: "worker"}, runConnections([]string{"bugsink"}))
		if err != nil {
			return err
		}
		if slices.Contains(denied.names, bugsinkConn) {
			t.Fatal("worker without errors.bugsink received Bugsink from its profile")
		}
		pm, err := mintSpecs(q, mintRun{ProjectID: new(unmapped), SessionProfile: "pm"}, runConnections([]string{"bugsink"}))
		if err != nil {
			return err
		}
		if !slices.Contains(pm.names, bugsinkConn) || len(pm.bugsinkProjects) != 0 {
			t.Fatal("an explicit PM profile was treated as a scoped worker")
		}
		m, err := mintGrantFor(q, mintRun{ProjectID: new(mapped), ExecutionID: &prior, SessionProfile: "coding-worker"}, runConnections([]string{"youtrack"}))
		if err != nil {
			return err
		}
		if m.Token == nil || !slices.ContainsFunc(m.Connections, func(c connSpec) bool { return c.Name == bugsinkConn }) {
			t.Fatal("mapped worker did not receive Bugsink tools")
		}
		snapshot, err := connSnapshot(q)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(snapshot.Tokens, func(tok contract.GatewayRunToken) bool { return tok.ExecutionId == prior })
		if i < 0 || !slices.Equal(snapshot.Tokens[i].BugsinkProjects, []string{"fixture-errors"}) ||
			slices.Contains(snapshot.Tokens[i].Connections, bugsinkConn) {
			t.Fatal("snapshot must carry the mapped scope without an unrestricted grant")
		}
		active, err := q.db().ExecutionTokenConnections(q.ctx(), prior)
		if err != nil {
			return err
		}
		if !slices.Contains(active, bugsinkConn) {
			t.Fatal("active-turn authorization missed the scoped connection")
		}
		return recordTaskStallSignal(q, task, time.Now(), true)
	}); err != nil {
		t.Fatal(err)
	}
	var retries int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1 AND id<>$2`, sid, prior).Scan(&retries); err != nil || retries != 1 {
		t.Fatalf("stall audit queued %d retries, want 1 (%v)", retries, err)
	}

	const director = "outsider@trial.test"
	lifecycleSQL(t, e, `INSERT INTO person_grant(email,object_kind,object_id) VALUES ($1,'project',$2)`, director, mapped)
	const host = "windows"
	e.registerHost(t, host)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now(),'{"capabilities":["steer"]}')
		ON CONFLICT (id) DO UPDATE SET payload=excluded.payload`, host)
	tasklessSession, tasklessRun := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by,payload)
		VALUES ($1,$2,$3,'{"role":"worker","agentConfig":{"id":"coding-worker","harness":"codex"}}')`, tasklessSession, mapped, director)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,host_id,directed_by,started_at)
		VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5,now())`, tasklessRun, tasklessSession, mapped, host, director)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := mintGrantFor(q, mintRun{ExecutionID: &tasklessRun, ProjectID: new(mapped), DirectedBy: new(director), SessionRole: "worker"}, runConnections(nil))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sendSteer := func(headers map[string]string, request, want string) string {
		t.Helper()
		e.opInto(t, "message_send", doc{"sessionId": tasklessSession, "requestId": request, "text": request, "delivery": "steer"}, headers, &doc{})
		var state, command string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text,COALESCE(steer_command_id,'') FROM queued_message
			WHERE session_id=$1 AND request_id=$2`, tasklessSession, request).Scan(&state, &command)
		if err != nil || state != want {
			t.Fatalf("taskless message %s = %q, want %q (%v)", request, state, want, err)
		}
		return command
	}
	wildcardOperator := e.ownerHeaders()
	wildcardOperator["X-Fleet-Person"] = "agents@trial.test"
	steerSenders := []map[string]string{operator, h, wildcardOperator}
	pendingSteers := make([]string, 0, len(steerSenders))
	for _, sender := range steerSenders {
		pendingSteers = append(pendingSteers, sendSteer(sender, "before-narrowing-"+sender["X-Fleet-Person"], "steering"))
	}
	checkDirection := func(want bool) {
		t.Helper()
		err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			person, err := resolvePersonLive(q, director)
			if err != nil {
				return err
			}
			allowed, err := mayDirectIssuedRun(q, person, agentExecution{ID: prior, DirectedBy: director, ProjectID: mapped})
			if err != nil {
				return err
			}
			if allowed != want {
				t.Errorf("retained turn direction = %t, want %t", allowed, want)
			}
			run, err := getExecution(q, tasklessRun)
			if err != nil {
				return err
			}
			for i, commandID := range pendingSteers {
				allowed, err = commandHandoutAuthority(q, pollCommandView{ID: commandID, Kind: "steer", HandedOut: new(false)}, run, "agent_run", time.Time{})
				if err != nil {
					return err
				}
				if allowed != want {
					t.Errorf("taskless steer handout for %s = %t, want %t", steerSenders[i]["X-Fleet-Person"], allowed, want)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkDirection(true)
	e.opInto(t, "project_update", doc{"projectId": mapped, "requestId": "narrow-bugsink", "baseRevision": mappedRevision, "content": doc{
		"settings":     doc{"id": mapped, "name": mapped, "contextFiles": []string{"rules.md"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Bugsink fixture."}},
	}}, h, &doc{})
	checkDirection(false)
	for _, sender := range steerSenders {
		sendSteer(sender, "after-narrowing-"+sender["X-Fleet-Person"], "queued")
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		run, err := executionMaybe(q, prior)
		if err != nil {
			return err
		}
		s, err := sessionByID(q, sid)
		if err != nil {
			return err
		}
		s.AgentConfig = jsonBytes(doc{"id": "coding-worker", "connections": []string{"bugsink"}})
		block, err := taskRecoveryConnectionBlock(q, task, run, &s)
		if err == nil && (block.profileOmission || !strings.Contains(block.reason, "The project has no scoped Bugsink grant.")) {
			t.Errorf("recovery should report the missing mapping even with no other grants: %+v", block)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
