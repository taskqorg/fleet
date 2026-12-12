package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: a per-person write grant (owner decision 2026-12-11, docs/designs/fleet-project-access.md#people-on-a-grant-and-writes):
// only the people a write grant names see sql_execute on the outside agent hub and can call it; a write grant that names
// nobody serves nobody while read grants that name nobody keep serving the roster; the owner alone adds and removes
// people, each change in the grant's history; removing the person, expiry and revoke take effect on the next call; every
// write call's tool_run carries person, agent connection, session, project, connection, statement and row count; Fleet
// runs and personal tokens never reach a write grant. Risk: a write grant reachable by someone it does not name, or a
// revoke that leaves a write path open.
func TestAccessWriteGrantPeople(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	allow := true
	e.opInto(t, "project_create", map[string]any{"id": "wg", "requestId": "req-wg",
		"content": map[string]any{"settings": map[string]any{"id": "wg", "name": "CS", "data": "personal", "outsideAgents": allow, "contextFiles": []string{}}, "contextFiles": []any{}}},
		e.ownerHeaders(), &map[string]any{})
	simon, bob := "simon@trial.test", "bob@trial.test"
	for _, email := range []string{simon, bob} {
		var r contract.PeopleUpdateReply
		e.opInto(t, "people_update", map[string]any{"email": email, "baseVersion": "", "name": email, "roles": []string{"operator"}, "projects": []string{"wg"}}, e.ownerHeaders(), &r)
	}
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at) VALUES ('pds20', '10.0.0.20', 'ssh-ed25519 AAAA', now());
		INSERT INTO api_connection (id, name, provider, holder, payload) VALUES
		 ('connection:cs-postgres', 'cs-postgres', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["wg"]},"intake":"all","tools":["sql_schema","sql_query"]}'),
		 ('connection:cs-write', 'cs-write', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["wg"]},"intake":"all","tools":["sql_execute","sql_schema","sql_query"]}');
		INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload) VALUES
		 ('gr', 'wg', 'pds20', 'postgres', 'read', 'gr', 'owner@trial.test', 'ready', '{"connection":"cs-postgres","scope":{"database":"cyprusbz","tables":["*"]}}'),
		 ('gw', 'wg', 'pds20', 'postgres', 'write', 'gw', 'owner@trial.test', 'ready',
		  '{"connection":"cs-write","scope":{"database":"cyprusbz","tables":["*"],"exclude":["sessions"],"readOnly":["email_sends"],"columns":[{"table":"app_users","update":["banned_until"],"hide":["password_hash"]}],"actorSettings":["app.actor_email"]}}');`)

	person := func(email string) *Person {
		t.Helper()
		p, err := e.app.resolveAccess(e.ctx, email)
		if err != nil || p == nil {
			t.Fatalf("resolve %s: %v", email, err)
		}
		return p
	}
	projects := func(email string) agentHubProject {
		t.Helper()
		var out []agentHubProject
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { out, err = agentHubAllowedProjects(q, person(email)); return }); err != nil {
			t.Fatal(err)
		}
		for _, p := range out {
			if p.ID == "wg" {
				return p
			}
		}
		t.Fatalf("%s: no project wg in %+v", email, out)
		return agentHubProject{}
	}
	tools := func(email string) []string {
		t.Helper()
		list, err := e.app.agentHubToolsList(e.ctx, person(email))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tl := range list {
			names = append(names, tl.Name)
		}
		return names
	}
	if p := projects(simon); !slices.Equal(p.Databases, []string{"cs-postgres"}) || len(p.WriteDatabases) != 0 || slices.Contains(tools(simon), "sql_execute") {
		t.Fatalf("a write grant naming nobody served simon: %+v", p)
	}

	// Only the owner changes people; an unknown person is refused; the change is the grant's history.
	if status, body := e.callJSON(t, "POST", "/api/ops/access_grant_people", doc{"grant": "gw", "add": []string{simon}},
		map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": simon}); status != 403 {
		t.Fatalf("simon added himself: %d %v", status, body)
	}
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_grant_people", doc{"grant": "gw", "add": []string{"stranger@else.test"}}, e.ownerHeaders()); status != 400 {
		t.Fatalf("a person off the roster was added: %d", status)
	}
	var view contract.AccessGrantView
	e.opInto(t, "access_grant_people", doc{"grant": "gw", "add": []string{" Simon@Trial.test "}}, e.ownerHeaders(), &view)
	if !slices.Equal(view.People, []string{simon}) || !strings.Contains(strings.Join(view.Recipe, "\n"), "People: "+simon) {
		t.Fatalf("people after add: %+v", view)
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target = 'access-grant:gw' AND field = 'people' AND project_id = 'wg'`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("people change history rows: %d %v", audits, err)
	}

	if p := projects(simon); !slices.Equal(p.WriteDatabases, []string{"cs-write"}) || !slices.Contains(tools(simon), "sql_execute") {
		t.Fatalf("simon lacks his write grant: %+v %v", p, tools(simon))
	}
	if p := projects(bob); len(p.WriteDatabases) != 0 || slices.Contains(tools(bob), "sql_execute") || !slices.Equal(p.Databases, []string{"cs-postgres"}) {
		t.Fatalf("bob sees simon's write grant or lost the read grant: %+v", p)
	}
	// The hub's gateway token for simon reaches the write connection, bob's does not; Fleet runs and personal tokens never do.
	lifecycleSQL(t, e, `INSERT INTO run_token (id, sha256, personal, directed_by, project_id, payload) VALUES
		('rt-hub', 'h-hub', 'agent-conn:conn-simon', 'simon@trial.test', NULL, '{"connections":[]}'),
		('rt-mac', 'h-mac', 'mac', 'owner@trial.test', NULL, '{"connections":["cs-postgres","cs-write"]}'),
		('rt-run', 'h-run', NULL, 'simon@trial.test', 'wg', '{"connections":["cs-postgres","cs-write"]}')`)
	var simonConns, bobConns, expanded []string
	var snap contract.GatewaySnapshot
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		conns, err := apiConnectionAll(q)
		if err != nil {
			return err
		}
		simonConns, bobConns = agentHubGatewayConnections(q, simon, conns), agentHubGatewayConnections(q, bob, conns)
		if expanded, err = accessExpand(q, mintRun{ProjectID: new("wg")}, []string{accessGrantAll}); err != nil {
			return err
		}
		snap, err = connSnapshot(q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(simonConns, "cs-write") || slices.Contains(bobConns, "cs-write") || !slices.Contains(bobConns, "cs-postgres") {
		t.Fatalf("hub gateway connections: simon %v, bob %v", simonConns, bobConns)
	}
	if slices.Contains(expanded, "cs-write") || !slices.Contains(expanded, "cs-postgres") {
		t.Fatalf("a Fleet run's project-access reaches the write grant: %v", expanded)
	}
	for _, tok := range snap.Tokens {
		want := tok.Sha256 == "h-hub"
		if tok.Sha256 != "h-hub" && tok.Sha256 != "h-mac" && tok.Sha256 != "h-run" {
			continue
		}
		if slices.Contains(tok.Connections, "cs-write") != want || !slices.Contains(tok.Connections, "cs-postgres") {
			t.Errorf("snapshot token %s connections %v", tok.Sha256, tok.Connections)
		}
	}

	// sql_execute through a stand-in gateway: simon's call goes out and is recorded; bob's never leaves the hub.
	var gwCalls atomic.Int32
	lostReceiptID := make(chan string, 1)
	executeCtx, cancelBeforeReceipt := context.WithCancel(e.ctx)
	defer cancelBeforeReceipt()
	sql := "UPDATE events SET name = 'x' WHERE id = 7 RETURNING id /* " + strings.Repeat("a", 8100) + " */"
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/call/cs-write/sql_execute" || !strings.Contains(string(body), "UPDATE events") {
			t.Errorf("gateway call %s %s", r.URL.Path, body)
		}
		nonce := r.Header.Get(contract.GatewayWriteNonceHeader)
		if len(nonce) != 32 {
			t.Error("missing preassigned write nonce")
		}
		id := contract.GatewayWriteCallID(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), nonce)
		if gwCalls.Add(1) == 1 {
			cancelBeforeReceipt() // The client disconnects while the gateway can still return its receipt.
		} else {
			lostReceiptID <- id // The gateway has the audit ID even when its receipt is lost.
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("X-Fleet-Call-Id", id)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jsonBytes(doc{"columns": []string{"id"}, "rows": [][]string{{strings.Repeat("7", agentHubMaxReplyBytes)}},
			"rowCount": 1, "rowsAffected": 1, "committed": true}))
	}))
	t.Cleanup(gateway.Close)
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	hub := e.app.hub()
	hub.mu.Lock()
	hub.runTokens["conn-simon"], hub.runTokens["conn-bob"] = "tok-simon", "tok-bob"
	hub.mu.Unlock()
	execute := func(email, conn string) hubCallResult {
		t.Helper()
		auth := &hubAuthContext{person: person(email), connID: conn, label: "laptop", clientClaim: "claude-code"}
		res, rpcErr := e.app.agentHubToolCall(executeCtx, nil, auth, "mcp-"+conn, "sql_execute",
			jsonBytes(doc{"projectId": "wg", "sql": sql}))
		if rpcErr != nil {
			t.Fatalf("rpc error: %+v", rpcErr)
		}
		return res
	}
	if res := execute(simon, "conn-simon"); res.IsError || !json.Valid([]byte(res.Content[0].Text)) ||
		len(res.Content[0].Text) > agentHubMaxReplyBytes || !strings.Contains(res.Content[0].Text, `"rowsAffected":1`) ||
		!strings.Contains(res.Content[0].Text, `"committed":true`) || !strings.Contains(res.Content[0].Text, `"truncated":true`) || gwCalls.Load() != 1 {
		t.Fatalf("simon's write: %+v (gateway calls %d)", res, gwCalls.Load())
	}
	executeCtx = e.ctx
	var data callData
	var directed, project string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data, directed_by, project_id FROM execution WHERE kind = 'tool_run' AND data->>'tool' = 'sql_execute' AND data->>'agentConnectionId' = 'conn-simon'`).Scan(&data, &directed, &project); err != nil {
		t.Fatal(err)
	}
	if directed != simon || project != "wg" || deref(data.McpSessionID) != "mcp-conn-simon" || data.Connection != "cs-write" ||
		!strings.Contains(deref(data.Detail), sql) || !strings.Contains(deref(data.Detail), "rows: 1") || !strings.Contains(deref(data.Detail), "call: write-") {
		t.Fatalf("write audit row: %s %s %+v detail %q", directed, project, data, deref(data.Detail))
	}
	if res := execute(bob, "conn-bob"); !res.IsError || gwCalls.Load() != 1 {
		t.Fatalf("bob's write was not refused at the hub: %+v", res)
	}

	// Removing simon takes effect on the next call.
	e.opInto(t, "access_grant_people", doc{"grant": "gw", "remove": []string{simon}}, e.ownerHeaders(), &view)
	if res := execute(simon, "conn-simon"); !res.IsError || gwCalls.Load() != 1 || slices.Contains(tools(simon), "sql_execute") {
		t.Fatalf("simon still writes after removal: %+v", res)
	}
	// Expiry: a grant past expires_at disappears at once.
	e.opInto(t, "access_grant_people", doc{"grant": "gw", "add": []string{simon}}, e.ownerHeaders(), &view)
	lifecycleSQL(t, e, `UPDATE access_grant SET expires_at = $1 WHERE id = 'gw'`, time.Now().Add(-time.Second))
	if p := projects(simon); len(p.WriteDatabases) != 0 {
		t.Fatalf("an expired write grant is offered: %+v", p)
	}
	lifecycleSQL(t, e, `UPDATE access_grant SET expires_at = NULL WHERE id = 'gw'`)
	if res := execute(simon, "conn-simon"); !res.IsError || gwCalls.Load() != 2 || !strings.Contains(res.Content[0].Text, "outcome is unknown") {
		t.Fatalf("simon's write after re-adding should reach the gateway once and lose its receipt: %+v", res)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM execution WHERE kind = 'tool_run' AND data->>'tool' = 'sql_execute' AND data->>'outcome' = 'unknown'`).Scan(&data); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(deref(data.Detail), "call: "+<-lostReceiptID+"; rows: unknown") {
		t.Fatalf("lost receipt audit row: %q", deref(data.Detail))
	}
	// Revoke: the next call is refused.
	var revoked contract.AccessGrantView
	e.opInto(t, "access_grant_revoke", doc{"grant": "gw"}, e.ownerHeaders(), &revoked)
	if res := execute(simon, "conn-simon"); !res.IsError || gwCalls.Load() != 2 {
		t.Fatalf("simon writes after revoke: %+v", res)
	}
	// A read grant that names people serves only them.
	lifecycleSQL(t, e, `UPDATE access_grant SET payload = payload || '{"people":["simon@trial.test"]}' WHERE id = 'gr'`)
	if p := projects(bob); len(p.Databases) != 0 {
		t.Fatalf("bob reads a read grant naming only simon: %+v", p)
	}
	// Removing its last person would open the read grant to the roster: refused.
	if status, body := e.callJSON(t, "POST", "/api/ops/access_grant_people", doc{"grant": "gr", "remove": []string{simon}}, e.ownerHeaders()); status != 409 {
		t.Fatalf("the last person left a read grant: %d %v", status, body)
	}
}

// Requirement: access_grant_ask validates the deny-list scope and the people it names: write-only rules on a read grant,
// the removed readOnly list, a table named twice, a bad actor setting and a person off the roster are refused; a valid
// write ask's card states the people and the column rules, and fleet-provision accepts the tables argument Fleet
// derives. Two grants that would share a group role must mirror the same application role minus the same Closed set.
func TestAccessWriteGrantAsk(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	e.opInto(t, "project_create", map[string]any{"id": "wg", "requestId": "req-wg",
		"content": map[string]any{"settings": map[string]any{"id": "wg", "name": "CS", "contextFiles": []string{}}, "contextFiles": []any{}}},
		e.ownerHeaders(), &map[string]any{})
	var r contract.PeopleUpdateReply
	e.opInto(t, "people_update", map[string]any{"email": "simon@trial.test", "baseVersion": "", "name": "Simon", "roles": []string{"operator"}, "projects": []string{"wg"}}, e.ownerHeaders(), &r)
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at) VALUES ('pds20', '10.0.0.20', 'ssh-ed25519 AAAA', now())`)
	scope := map[string]any{"database": "cyprusbz", "tables": []string{"*"}, "exclude": []string{"sessions", "auth_tokens"},
		"columns":       []any{map[string]any{"table": "app_users", "update": []string{"email_confirmed_at", "banned_until"}, "hide": []string{"password_hash"}}},
		"actorSettings": []string{"app.actor_email", "app.actor"}}
	ask := func(level string, scope map[string]any, people []string) (int, map[string]any) {
		return e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": "wg", "requestId": "w-" + level + "-" + strings.Join(people, ""), "server": "pds20",
			"kind": "postgres", "level": level, "scope": scope, "reason": "Simon's agent edits events", "people": people}, e.ownerHeaders())
	}
	if status, body := ask("read", scope, nil); status != 400 {
		t.Fatalf("write rules on a read grant: %d %v", status, body)
	}
	bad := map[string]any{}
	for k, v := range scope {
		bad[k] = v
	}
	bad["readOnly"] = []string{"email_sends"}
	if status, body := ask("write", bad, nil); status != 400 || !strings.Contains(fmtJSON(body), "readOnly was removed") {
		t.Fatalf("the removed readOnly list: %d %v", status, body)
	}
	bad["readOnly"] = []string{}
	if status, body := ask("write", bad, nil); status != 400 || !strings.Contains(fmtJSON(body), "readOnly was removed") {
		t.Fatalf("an explicit empty readOnly list: %d %v", status, body)
	}
	bad["readOnly"] = nil
	if status, body := ask("write", bad, nil); status != 400 || !strings.Contains(fmtJSON(body), "readOnly was removed") {
		t.Fatalf("an explicit null readOnly field: %d %v", status, body)
	}
	delete(bad, "readOnly")
	bad["exclude"] = []string{"sessions", "sessions"}
	if status, _ := ask("write", bad, nil); status != 400 {
		t.Fatalf("a table excluded twice: %d", status)
	}
	bad["exclude"], bad["actorSettings"] = []string{"sessions"}, []string{"statement_timeout"}
	if status, _ := ask("write", bad, nil); status != 400 {
		t.Fatalf("a server setting as actor setting: %d", status)
	}
	if status, _ := ask("write", scope, []string{"nobody@else.test"}); status != 400 {
		t.Fatalf("a person off the roster: %d", status)
	}
	status, body := ask("write", scope, []string{"simon@trial.test"})
	if status != 200 {
		t.Fatalf("valid write ask: %d %v", status, body)
	}
	recipe, _ := json.Marshal(body["recipe"])
	for _, want := range []string{"People: simon@trial.test", "app_users: no INSERT or DELETE; UPDATE only (email_confirmed_at, banned_until); SELECT on every column but password_hash",
		"except sessions, auth_tokens", "sql_execute through the outside agent hub only", "app.actor_email, app.actor"} {
		if !strings.Contains(string(recipe), want) {
			t.Errorf("card lacks %q: %s", want, recipe)
		}
	}
	var g contract.AccessScope
	raw, _ := json.Marshal(body["scope"])
	_ = json.Unmarshal(raw, &g)
	got := accessPGTables(g)
	if got != "*,-sessions,-auth_tokens,%app_users:email_confirmed_at:banned_until:!password_hash" {
		t.Fatalf("tables argument %q", got)
	}
	fleetProvisionTablesOK(t, got)

	// Mirror grants of one project database and level share a group role: the same mirror is accepted, another refused.
	mirror := map[string]any{"database": "cyprusbz", "tables": []string{"*"}, "appRole": "cyprusbz_app", "exclude": []string{"sessions", "auth_tokens"},
		"columns": []any{map[string]any{"table": "app_users", "hide": []string{"password_hash"}}}}
	status, body = e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": "wg", "requestId": "m-1", "server": "pds20",
		"kind": "postgres", "level": "write", "scope": mirror, "reason": "Simon's agent edits events", "people": []string{"simon@trial.test"}}, e.ownerHeaders())
	if status != 200 || !strings.Contains(fmtJSON(body["recipe"]), "Read and change: what the application role cyprusbz_app may do") {
		t.Fatalf("mirror ask: %d %v", status, body)
	}
	firstQuestion := body["questionId"]
	same := map[string]any{}
	for k, v := range mirror {
		same[k] = v
	}
	same["exclude"] = []string{"sessions"}
	status, pending := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": "wg", "requestId": "m-pending", "server": "pds20",
		"kind": "postgres", "level": "write", "scope": same, "reason": "Requested before the first approval"}, e.ownerHeaders())
	if status != 200 {
		t.Fatalf("pending mirror ask: %d %v", status, pending)
	}
	e.opInto(t, "question_answer", doc{"questionId": firstQuestion, "answer": approvalYes}, e.ownerHeaders(), &contract.QuestionAnswerReply{})
	if status, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": pending["questionId"], "answer": approvalYes},
		e.ownerHeaders()); status != 409 || !strings.Contains(fmtJSON(body), "fleet_wg_cyprusbz_write") {
		t.Fatalf("approval of conflicting pending mirror: %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE access_grant SET state = 'ready' WHERE request_id = 'm-1'`)
	same["exclude"] = []string{"auth_tokens", "sessions"}
	if status, body := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": "wg", "requestId": "m-2", "server": "pds20",
		"kind": "postgres", "level": "write", "scope": same, "reason": "Bob's agent too"}, e.ownerHeaders()); status != 200 {
		t.Fatalf("the same mirror for another person: %d %v", status, body)
	}
	same["exclude"] = []string{"sessions"}
	if status, body := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": "wg", "requestId": "m-3", "server": "pds20",
		"kind": "postgres", "level": "write", "scope": same, "reason": "Bob's agent too"}, e.ownerHeaders()); status != 409 || !strings.Contains(fmtJSON(body), "fleet_wg_cyprusbz_write") {
		t.Fatalf("a different Closed set on the shared group role: %d %v", status, body)
	}
	if status, _ := e.callJSON(t, "POST", "/api/ops/access_grant_ask", doc{"projectId": "wg", "requestId": "m-4", "server": "pds20",
		"kind": "postgres", "level": "read", "scope": same, "reason": "Reads"}, e.ownerHeaders()); status != 200 {
		t.Fatalf("a read mirror has its own group role: %d", status)
	}
}

func fmtJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
