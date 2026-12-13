package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: connection details stay with full access (docs/designs/fleet-project-access.md, "Who reads connection
// details"). access_grants answers anyone else only the grants they may use, never a revoked one, with kind, level,
// scope, state and whether the probe passed, and only those grants' servers by id; an outside agent connection gets the
// same form whoever its person is. Risk: an operator with one read grant, or that operator's outside agent, reads
// server addresses, SSH host keys, the jump server, OS and database user names, the recipe, credential fingerprints,
// other people's grants or the database names of other projects' servers.
func TestAccessGrantsConnectionDetails(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	const project, other = "grant-fixture", "grant-other"
	const operator, architect, colleague = "grant-operator@trial.test", "grant-architect@trial.test", "grant-colleague@trial.test"
	for _, id := range []string{project, other} {
		e.opInto(t, "project_create", doc{"id": id, "requestId": "create-" + id,
			"content": doc{"settings": doc{"id": id, "name": id, "contextFiles": []string{}}, "contextFiles": []doc{}}}, e.ownerHeaders(), &doc{})
	}
	for email, roles := range map[string][]string{operator: {"operator"}, architect: {"operator", "architect"}, colleague: {"operator"}} {
		e.opInto(t, "people_update", doc{"email": email, "name": email, "roles": roles, "projects": []string{project}, "baseVersion": ""},
			e.ownerHeaders(), &contract.PeopleUpdateReply{})
	}
	// Invented fixture values (documentation address ranges); none is a real server, key or fingerprint.
	const jumpAddress, serverAddress, otherAddress = "192.0.2.1:2201", "192.0.2.9", "198.51.100.20"
	const jumpKey, serverKey = "ssh-ed25519 AAAAinventedjumpkey", "ssh-ed25519 AAAAinventedserverkey"
	const fingerprint, probeStep, probeError, grantError = "SHA256:inventedfingerprint", "invented-step as role fleet_grant", "invented probe error", "invented grant error"
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at, payload) VALUES ('fx-jump', $1, $2, now(), '{}')`, jumpAddress, jumpKey)
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, via, host_key, enrolled_at, payload) VALUES ('fx-db', $1, 'fx-jump', $2, now(), $3)`,
		serverAddress, serverKey, `{"checked": {"at": 5, "ok": true, "version": "7", "steps": ["invented server step"], "databases": ["postgres:otherdb"]}}`)
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at, payload) VALUES ('fx-other', $1, $2, now(), '{}')`, otherAddress, serverKey)
	grant := func(id, projectID, server, level, state, payload string) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, credential, payload)
			VALUES ($1, $2, $3, 'postgres', $4, $5, $1, $6, $7, $8)`, id, projectID, server, level, state, colleague, fingerprint, payload)
	}
	scope := `"scope": {"database": "appdb", "tables": ["orders"]}, "reason": "invented reason"`
	grant("fx-read", project, "fx-db", "read", "ready", `{`+scope+`, "probe": {"at": 9, "ok": true, "steps": ["`+probeStep+`"], "error": "`+probeError+`"}, "error": "`+grantError+`"}`)
	grant("fx-write", project, "fx-db", "write", "ready", `{`+scope+`, "people": ["`+colleague+`"]}`)
	grant("fx-revoked", project, "fx-db", "read", "revoked", `{`+scope+`}`)
	grant("fx-expired", project, "fx-db", "read", "ready", `{`+scope+`}`)
	lifecycleSQL(t, e, `UPDATE access_grant SET expires_at = now() - interval '1 hour' WHERE id = 'fx-expired'`)
	grant("fx-other", other, "fx-other", "read", "ready", `{`+scope+`}`)

	as := func(email string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}
	}
	secrets := []string{"192.0.2.", "198.51.100.", "2201", "AAAAinvented", fingerprint, "fx-jump", "fleet-grant-fixture", "fleet_grant", "OS user", "CREATE", "GRANT SELECT",
		probeStep, probeError, grantError, "invented server step", "otherdb", "invented reason", colleague, "fx-write", "fx-revoked", "fx-other", "fx-expired"}
	redacted := func(who, raw string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(raw, s) {
				t.Fatalf("%s reads %q in access_grants: %s", who, s, raw)
			}
		}
		var r contract.AccessGrantsReply
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		if len(r.Grants) != 1 || len(r.Servers) != 1 {
			t.Fatalf("%s reads %d grants and %d servers, want its one grant and that grant's server: %s", who, len(r.Grants), len(r.Servers), raw)
		}
		g, s := r.Grants[0], r.Servers[0]
		if g.Id != "fx-read" || g.Kind != "postgres" || g.Level != "read" || g.State != "ready" || deref(g.Scope.Database) != "appdb" ||
			!slices.Equal(g.Scope.Tables, []string{"orders"}) || g.Probe == nil || !g.Probe.Ok || g.Probe.At != 9 || !isTrue(g.Redacted) ||
			g.Source == nil || !g.Source.Project {
			t.Fatalf("%s: the usable grant lost what its user needs: %s", who, raw)
		}
		if s.Id != "fx-db" || s.Address != nil || s.HostKey != nil || s.Via != nil || s.Enroll != nil || s.EnrolledAt == nil ||
			s.Checked == nil || !s.Checked.Ok || !isTrue(s.Redacted) {
			t.Fatalf("%s: server view %s", who, raw)
		}
	}
	for _, email := range []string{operator, architect} {
		_, reply := e.callJSON(t, "POST", "/api/ops/access_grants", doc{"projectId": project}, as(email))
		redacted(email, string(jsonBytes(reply)))
		_, reply = e.callJSON(t, "POST", "/api/ops/access_grants", doc{}, as(email))
		redacted(email+" (every project)", string(jsonBytes(reply)))
	}

	// A full-access caller still reads every grant and server with the details.
	var full contract.AccessGrantsReply
	e.opInto(t, "access_grants", doc{}, e.ownerHeaders(), &full)
	servers := map[string]contract.AccessServerView{}
	for _, s := range full.Servers {
		servers[s.Id] = s
	}
	grants := map[string]contract.AccessGrantView{}
	for _, g := range full.Grants {
		grants[g.Id] = g
	}
	if s := servers["fx-db"]; deref(s.Address) != serverAddress || deref(s.HostKey) != serverKey || deref(s.Via) != "fx-jump" || s.Redacted != nil ||
		s.Checked == nil || !slices.Equal(s.Checked.Databases, []string{"postgres:otherdb"}) || deref(servers["fx-jump"].Address) != jumpAddress ||
		deref(servers["fx-other"].Address) != otherAddress {
		t.Fatalf("owner's servers: %+v", full.Servers)
	}
	for _, id := range []string{"fx-read", "fx-write", "fx-revoked", "fx-other"} {
		if _, ok := grants[id]; !ok {
			t.Fatalf("owner does not read grant %s: %+v", id, full.Grants)
		}
	}
	if g := grants["fx-read"]; g.Redacted != nil || deref(g.User) != "fleet-grant-fixture" || deref(g.Credential) != fingerprint || deref(g.AskedBy) != colleague ||
		deref(g.Reason) != "invented reason" || deref(g.Error) != grantError || g.Probe == nil || !slices.Equal(g.Probe.Steps, []string{probeStep}) ||
		!strings.Contains(strings.Join(g.Recipe, "\n"), "On fx-jump: user fleet-jump may forward") {
		t.Fatalf("owner's grant lost its details: %+v", g)
	}

	// Outside agent connections: the operator's, and the owner's too (the hub narrows every person to one project).
	lifecycleSQL(t, e, `INSERT INTO oauth_client (client_id, client_name, redirect_uris) VALUES ('fx-client', 'Test client', ARRAY['http://127.0.0.1/callback'])`)
	for i, person := range []string{operator, testOwnerEmail} {
		n := string(rune('a' + i))
		token, connection := "invented-outside-token-"+n, "fx-connection-"+n
		lifecycleSQL(t, e, `INSERT INTO agent_connection (id, person_email, label, client_id, client_claim, run_token_id)
			VALUES ($1, $2, 'Test', 'fx-client', $3, $4)`, connection, person, "test client "+n, "invented-run-token-"+n)
		lifecycleSQL(t, e, `INSERT INTO oauth_token (id, sha256, kind, agent_connection_id, client_id, person_email, expires_at)
			VALUES ($1, $2, 'access', $3, 'fx-client', $4, now() + interval '1 hour')`, "fx-access-"+n, secretHash(token), connection, person)
		headers := map[string]string{"Authorization": "Bearer " + token, "Mcp-Session-Id": e.app.hub().createSession(connection)}
		code, reply := e.callJSON(t, "POST", "/mcp", doc{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": doc{"name": "access_grants", "arguments": doc{"projectId": project}}}, headers)
		var result hubCallResult
		jsonRoundTrip(reply["result"], &result)
		if code != 200 || len(result.Content) != 1 || result.IsError {
			t.Fatalf("outside agent of %s: access_grants: %d %v", person, code, reply)
		}
		redacted("outside agent of "+person, result.Content[0].Text)
	}

	// A grant or server the caller may not use is not checked, and says nothing about itself.
	for _, c := range []struct {
		op   string
		body doc
	}{{"access_grant_check", doc{"grant": "fx-write"}}, {"access_grant_check", doc{"grant": "fx-expired"}},
		{"access_server_check", doc{"id": "fx-other"}}} {
		if code, reply := e.callJSON(t, "POST", "/api/ops/"+c.op, c.body, as(operator)); code != 404 {
			t.Fatalf("%s %v by an operator without a grant: %d %v", c.op, c.body, code, reply)
		}
	}

	// A person who is not shown the server list may omit it in a grant ask; with several servers Fleet cannot choose.
	if code, reply := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "fx-ask", "kind": "postgres", "level": "read",
		"scope": doc{"database": "appdb", "tables": []string{"orders"}}, "reason": "invented"}, as(operator)); code != 409 {
		t.Fatalf("ask without a server among several: %d %v", code, reply)
	}

	// The replies of the grant and server operations a person may call carry the same form.
	read := accessGrant{}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { read, _, err = accessGrantGet(q, "fx-read"); return }); err != nil {
		t.Fatal(err)
	}
	person := &Person{Email: operator, Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}}}
	server := &accessServer{}
	server.ID, server.Address, server.Via, server.HostKey = "fx-db", serverAddress, new("fx-jump"), new(serverKey)
	server.Checked = &contract.AccessCheckResult{At: 5, Ok: true, Version: new("7"), Databases: []string{"postgres:otherdb"}}
	for who, q := range map[string]*Request{"operator": {person: person}, "owner's outside agent": {person: &Person{Email: testOwnerEmail, Owner: true}, hubProject: project}} {
		raw := string(jsonBytes(accessGrantView(q, read, "fx-jump"))) + string(jsonBytes(server.view(q)))
		for _, s := range secrets {
			if strings.Contains(raw, s) {
				t.Fatalf("%s reads %q in an operation reply: %s", who, s, raw)
			}
		}
	}
	if v := server.view(&Request{person: &Person{Email: testOwnerEmail, Owner: true}}); deref(v.Address) != serverAddress || deref(v.HostKey) != serverKey || v.Redacted != nil {
		t.Fatalf("owner's server view: %+v", v)
	}
}
