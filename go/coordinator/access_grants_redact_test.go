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
	grant("fx-other", other, "fx-other", "read", "ready", `{`+scope+`}`)

	as := func(email string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}
	}
	secrets := []string{"192.0.2.", "198.51.100.", "2201", "AAAAinvented", fingerprint, "fx-jump", "fleet-grant-fixture", "fleet_grant", "OS user", "CREATE", "GRANT SELECT",
		probeStep, probeError, grantError, "invented server step", "otherdb", "invented reason", colleague, "fx-write", "fx-revoked", "fx-other"}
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

// Requirement: the ask path follows the same rules (docs/designs/fleet-project-access.md, "Who reads connection
// details"). A first ask without a server resolves the project's one server or names none the caller may not use; the
// asker's unchanged retry answers its grant's state; another person's use of the request id, a grant the caller may not
// use, a revoked one and an expired one disclose nothing and leave the card intact. Risk: a retry, a check or a conflict
// error is an oracle for grants, servers or addresses the caller may not read.
func TestAccessGrantAskAsker(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	const project, empty, bound = "ask-fixture", "ask-empty", "ask-bound"
	const asker, other = "ask-asker@trial.test", "ask-other@trial.test"
	for _, id := range []string{project, empty} {
		e.opInto(t, "project_create", doc{"id": id, "requestId": "create-" + id,
			"content": doc{"settings": doc{"id": id, "name": id, "contextFiles": []string{}}, "contextFiles": []doc{}}}, e.ownerHeaders(), &doc{})
	}
	var boundCreated doc
	e.opInto(t, "project_create", doc{"id": bound, "requestId": "create-" + bound, "content": doc{"settings": doc{"id": bound, "name": bound, "accessServer": "ask-spare",
		"contextFiles": []string{}}, "contextFiles": []doc{}}}, e.ownerHeaders(), &boundCreated)
	for _, email := range []string{asker, other} {
		e.opInto(t, "people_update", doc{"email": email, "name": email, "roles": []string{"operator"}, "projects": []string{project, empty, bound}, "baseVersion": ""},
			e.ownerHeaders(), &contract.PeopleUpdateReply{})
	}
	for _, id := range []string{"ask-db", "ask-spare"} { // invented documentation addresses
		lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at, payload) VALUES ($1, '192.0.2.77', 'ssh-ed25519 AAAAinventedaskkey', now(), '{}')`, id)
	}
	lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, payload)
		VALUES ('ask-expired', $1, 'ask-db', 'postgres', 'read', 'ready', 'ask-expired', $2, '{"scope": {"database": "appdb", "tables": ["old"]}}')`, project, other)
	lifecycleSQL(t, e, `UPDATE access_grant SET expires_at = now() - interval '1 hour' WHERE id = 'ask-expired'`)
	as := func(email string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}
	}
	ask := func(email, project, request string, tables ...string) (int, map[string]any) {
		return e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": request, "kind": "postgres", "level": "read",
			"scope": doc{"database": "appdb", "tables": tables}, "reason": "invented reason"}, as(email))
	}
	if code, reply := ask(asker, empty, "r-multi", "orders"); code != 409 || strings.Contains(string(jsonBytes(reply)), "ask-db") || strings.Contains(string(jsonBytes(reply)), "ask-spare") {
		t.Fatalf("first ask on a project with no server, several in Fleet: %d %v", code, reply)
	}
	if code, reply := ask(asker, bound, "r-bound", "orders"); code != 200 || reply["server"] != "ask-spare" {
		t.Fatalf("first ask on a project bound to its server by the owner: %d %v", code, reply)
	}
	code, reply := ask(asker, project, "r-one", "orders")
	if code != 200 || reply["server"] != "ask-db" || reply["state"] != "asked" || reply["redacted"] != true || reply["user"] != nil || reply["recipe"] != nil {
		t.Fatalf("first ask without a server: %d %v", code, reply)
	}
	id := reply["id"]
	if code, again := ask(asker, project, "r-one", "orders"); code != 200 || again["id"] != id {
		t.Fatalf("asker's unchanged retry: %d %v", code, again)
	}
	// The asker is not in the audience of its own pending read grant? A read grant serves the roster: it is, so the
	// details stay redacted; another person using the request id learns nothing and the card stays.
	code, reply = ask(other, project, "r-one", "payments")
	if body := string(jsonBytes(reply)); code != 409 || strings.Contains(body, id.(string)) || strings.Contains(body, "ask-db") {
		t.Fatalf("another person's use of the request id: %d %v", code, reply)
	}
	if code, again := ask(asker, project, "r-one", "orders"); code != 200 || again["state"] != "asked" || again["questionId"] != nil {
		t.Fatalf("card after the conflict: %d %v", code, again)
	}
	// A write grant naming nobody serves nobody, its asker included: the retry still answers its state, with no details.
	write := func(request string) (int, map[string]any) {
		return e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": request, "kind": "postgres", "level": "write",
			"scope": doc{"database": "appdb", "tables": []string{"orders"}}, "reason": "invented reason"}, as(asker))
	}
	code, reply = write("r-write")
	wid := reply["id"]
	if code != 200 || reply["server"] != "ask-db" {
		t.Fatalf("write ask: %d %v", code, reply)
	}
	if code, again := write("r-write"); code != 200 || again["id"] != wid || again["state"] != "asked" || again["redacted"] != true || again["connection"] != nil || again["probe"] != nil {
		t.Fatalf("retry of a grant its asker may not use: %d %v", code, again)
	}
	// The owner does not reach another person's request id either, and a retry survives its audience going away.
	if code, reply := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "r-one", "kind": "postgres", "level": "read",
		"scope": doc{"database": "appdb", "tables": []string{"payments"}}, "reason": "invented reason"}, e.ownerHeaders()); code != 409 || strings.Contains(string(jsonBytes(reply)), "ask-db") {
		t.Fatalf("owner's use of another person's request id: %d %v", code, reply)
	}
	lifecycleSQL(t, e, `UPDATE access_grant SET payload = jsonb_set(payload, '{people}', '["gone@trial.test"]') WHERE request_id = 'r-write'`)
	if code, again := write("r-write"); code != 200 || again["id"] != wid {
		t.Fatalf("retry after the audience changed: %d %v", code, again)
	}
	// Two servers of the project's own: the error names only servers of grants the caller may use, never expired or
	// out-of-audience grants (F10) or connection details.
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at, payload) VALUES ('ask-secret', '192.0.2.78', 'ssh-ed25519 AAAAinventedaskkey', now(), '{}')`)
	lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, payload, expires_at)
		VALUES ('ask-secret-exp', $1, 'ask-secret', 'postgres', 'read', 'ready', 'ask-secret-exp', $2, '{"scope": {"database": "appdb", "tables": ["t"]}}', now() - interval '1 hour')`, project, other)
	lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, payload)
		VALUES ('ask-secret-other', $1, 'ask-secret', 'postgres', 'write', 'ready', 'ask-secret-other', $2, $3)`, project, other, `{"scope": {"database": "appdb", "tables": ["t"]}, "people": ["`+other+`"]}`)
	lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, state, request_id, asked_by, payload)
		VALUES ('ask-second', $1, 'ask-spare', 'postgres', 'read', 'declined', 'ask-second', $2, '{"scope": {"database": "appdb", "tables": ["t"]}}')`, project, other)
	code, reply = ask(asker, project, "r-two", "orders")
	if body := string(jsonBytes(reply)); code != 409 || !strings.Contains(body, "ask-db") || strings.Contains(body, "ask-secret") || strings.Contains(body, "192.0.2") {
		t.Fatalf("ask naming no server on a project with two: %d %v", code, reply)
	}
	// Scope change on a pending grant whose jump server is gone must fail without withdrawing the old card (F11);
	// an unchanged retry still answers state.
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at, payload) VALUES ('ask-jump', '192.0.2.79', 'ssh-ed25519 AAAAinventedaskkey', now(), '{}')`)
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, via, host_key, enrolled_at, payload) VALUES ('ask-behind', '192.0.2.80', 'ask-jump', 'ssh-ed25519 AAAAinventedaskkey', now(), '{}')`)
	code, reply = e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "r-hop", "server": "ask-behind", "kind": "postgres", "level": "read",
		"scope": doc{"database": "appdb", "tables": []string{"orders"}}, "reason": "invented reason"}, e.ownerHeaders())
	if code != 200 || reply["questionId"] == nil {
		t.Fatalf("ask behind jump server: %d %v", code, reply)
	}
	hopQID := reply["questionId"].(string)
	// Also create a non-owner write ask (outside audience) on ask-behind before ask-jump is removed (F13).
	if code, r := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "r-hop-non-owner", "server": "ask-behind", "kind": "postgres", "level": "write",
		"scope": doc{"database": "appdb", "tables": []string{"orders"}}, "reason": "invented reason"}, as(asker)); code != 200 {
		t.Fatalf("non-owner write ask behind jump server: %d %v", code, r)
	}
	lifecycleSQL(t, e, `ALTER TABLE access_server DROP CONSTRAINT access_server_via_fkey`)
	lifecycleSQL(t, e, `DELETE FROM access_server WHERE id = 'ask-jump'`)
	if code, again := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "r-hop", "server": "ask-behind", "kind": "postgres", "level": "read",
		"scope": doc{"database": "appdb", "tables": []string{"orders"}}, "reason": "invented reason"}, e.ownerHeaders()); code != 200 || again["state"] != "asked" {
		t.Fatalf("unchanged retry after jump server removed: %d %v", code, again)
	}
	if code, bad := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "r-hop", "server": "ask-behind", "kind": "postgres", "level": "read",
		"scope": doc{"database": "appdb", "tables": []string{"payments"}}, "reason": "invented reason"}, e.ownerHeaders()); code == 200 {
		t.Fatalf("scope change with missing jump server should fail: %d %v", code, bad)
	}
	var hopCardState string
	if err := e.app.store.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id = $1`, hopQID).Scan(&hopCardState); err != nil || hopCardState != "open" {
		t.Fatalf("old approval card after failed scope change: state=%q err=%v", hopCardState, err)
	}
	// F13: non-owner changed-scope retry without server must not reveal server name or missing jump server.
	if code, bad := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": project, "requestId": "r-hop-non-owner", "kind": "postgres", "level": "write",
		"scope": doc{"database": "appdb", "tables": []string{"payments"}}, "reason": "invented reason"}, as(asker)); code != 403 && code != 409 || strings.Contains(string(jsonBytes(bad)), "ask-behind") || strings.Contains(strings.ToLower(string(jsonBytes(bad))), "jump") {
		t.Fatalf("non-owner changed-scope retry leaked hop details: %d %v", code, bad)
	}
	// F14: only full access may set, replace, or clear accessServer in project settings.
	if code, bad := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": "ask-op-create", "requestId": "create-ask-op",
		"content": doc{"settings": doc{"id": "ask-op-create", "name": "ask-op-create", "accessServer": "ask-db", "contextFiles": []string{}}, "contextFiles": []doc{}}}, as(asker)); code != 403 {
		t.Fatalf("operator project_create setting accessServer should be 403: %d %v", code, bad)
	}
	boundRev := boundCreated["revision"]
	if code, bad := e.callJSON(t, "POST", "/api/ops/project_update", doc{"projectId": bound, "requestId": "upd-bound-replace", "baseRevision": boundRev,
		"content": doc{"settings": doc{"id": bound, "name": bound, "accessServer": "ask-db", "contextFiles": []string{}}, "contextFiles": []doc{}}}, as(asker)); code != 403 {
		t.Fatalf("operator project_update replacing accessServer should be 403: %d %v", code, bad)
	}
	if code, bad := e.callJSON(t, "POST", "/api/ops/project_update", doc{"projectId": bound, "requestId": "upd-bound-clear", "baseRevision": boundRev,
		"content": doc{"settings": doc{"id": bound, "name": bound, "contextFiles": []string{}}, "contextFiles": []doc{}}}, as(asker)); code != 403 {
		t.Fatalf("operator project_update clearing accessServer should be 403: %d %v", code, bad)
	}
	if code, okReply := e.callJSON(t, "POST", "/api/ops/project_update", doc{"projectId": bound, "requestId": "upd-bound-keep", "baseRevision": boundRev,
		"content": doc{"settings": doc{"id": bound, "name": "ask-bound-renamed", "accessServer": "ask-spare", "contextFiles": []string{}}, "contextFiles": []doc{}}}, as(asker)); code != 200 {
		t.Fatalf("operator project_update keeping accessServer unchanged should succeed: %d %v", code, okReply)
	}
	// A non-owner's native execution ask puts its recipe card on the owner queue, not in the asking conversation (F12).
	var nativeQID string
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		q.person = &Person{Email: asker, Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: bound}}}
		q.agent = "execution:exec-non-owner-f12"
		res, err := accessGrantAsk(q, &contract.AccessGrantAskRequest{
			ProjectId: bound, RequestId: "r-native-non-owner", Kind: "postgres", Level: "read",
			Scope: contract.AccessScope{Database: new("appdb"), Tables: []string{"orders"}}, Reason: "invented reason",
		})
		if err != nil {
			return err
		}
		var qid *string
		if err := q.tx.QueryRow(q.ctx(), `SELECT question_id FROM access_grant WHERE id = $1`, res.Id).Scan(&qid); err != nil {
			return err
		}
		nativeQID = deref(qid)
		return nil
	}); err != nil {
		t.Fatalf("native non-owner ask: %v", err)
	}
	var qKind string
	var qSession, qExec *string
	if err := e.app.store.pool.QueryRow(e.ctx, `SELECT kind, session_id, execution_id FROM question WHERE id = $1`, nativeQID).Scan(&qKind, &qSession, &qExec); err != nil {
		t.Fatalf("read native non-owner card: %v", err)
	}
	if qKind != "operator_decision" || qSession != nil || qExec != nil {
		t.Fatalf("non-owner native ask card leaked to conversation: kind=%q session=%v exec=%v", qKind, qSession, qExec)
	}
	// An expired grant is not listed or checked.
	for _, path := range []string{"/api/ops/access_grant_check"} {
		if code, reply := e.callJSON(t, "POST", path, doc{"grant": "ask-expired"}, as(asker)); code != 404 || strings.Contains(string(jsonBytes(reply)), "ready") {
			t.Fatalf("check of an expired grant: %d %v", code, reply)
		}
	}
	var listed contract.AccessGrantsReply
	e.opInto(t, "access_grants", doc{"projectId": project}, as(asker), &listed)
	for _, g := range listed.Grants {
		if g.Id == "ask-expired" {
			t.Fatalf("expired grant listed: %+v", listed.Grants)
		}
	}
	// A server the caller has no usable grant on cannot be checked.
	if code, reply := e.callJSON(t, "POST", "/api/ops/access_server_check", doc{"id": "ask-spare"}, as(asker)); code != 404 && code != 403 {
		t.Fatalf("check of a server without a grant: %d %v", code, reply)
	}
}
