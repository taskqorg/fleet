package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"fleet/contract"
	"fleet/mcpserve"
)

// A site grant (docs/designs/fleet-project-access.md#outside-agent-site-operations) is offered only to the people it names
// while it is ready and unexpired; site_call refuses an operation outside the grant, a person outside it and an expired
// grant before the gateway, and records each call with the person, operation, status and ids, never params or replies.
func TestAgentHubSiteGrant(t *testing.T) {
	t.Run("ordinary HTTP", func(t *testing.T) { checkAgentHubSiteGrant(t, false) })
	t.Run("site only", func(t *testing.T) { checkAgentHubSiteGrant(t, true) })
}

func checkAgentHubSiteGrant(t *testing.T, siteOnly bool) {
	t.Helper()
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	owner := e.ownerHeaders()
	const email = "outside-site@trial.test"
	const other = "outside-other@trial.test"
	const project = "site-outside"
	const target = "site-outside-http"

	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "Site fixture", "contextFiles": []string{}}, "contextFiles": []doc{}}}, owner, &doc{})
	for _, p := range []string{email, other} {
		e.opInto(t, "people_update", doc{"email": p, "baseVersion": "", "name": "Fixture " + p, "roles": []string{"operator"}, "projects": []string{project}}, owner, &doc{})
	}
	e.opInto(t, "connections_create", doc{"name": target, "provider": contract.ProjectHTTPProvider,
		"http": doc{"baseUrl": "https://site.example.test", "auth": "bearer", "allow": []doc{{"method": "GET", "path": "/api/admin/**"}}}}, owner, &doc{})
	if siteOnly {
		e.opInto(t, "connections_set_tools", contract.ConnectionsSetToolsRequest{
			Connection: target, Tools: []string{contract.ProjectHTTPSiteTool},
		}, owner, &doc{})
	}
	e.opInto(t, "connections_set_access", doc{"connection": target, "access": doc{"projects": []string{project}}}, owner, &doc{})

	var sent []siteCallArgs
	forcedCall := ""    // a call id the stub gateway answers with (the spool-first order below)
	lostAnswer := false // the hub loses the gateway's answer: unknown, no status
	oldOpen := siteOpen
	t.Cleanup(func() { siteOpen = oldOpen })
	siteOpen = func(_ context.Context, _ *App, conn, pid string) (siteCall, func(), error) {
		if conn != target || pid != project {
			t.Fatalf("Opened site %s for %s", conn, pid)
		}
		return func(_ context.Context, args siteCallArgs, nonce string) contract.CallLine {
			if len(nonce) != 32 {
				t.Fatalf("nonce %q", nonce)
			}
			sent = append(sent, args)
			if args.Operation == "notInCatalog" {
				return contract.CallLine{CallId: "write-unknown", Outcome: contract.CallOutcomeError, Status: 403, ErrorCode: new("site-operation-unknown"),
					Output: json.RawMessage(`{"error":"site-operation-unknown","reason":"the site catalog has no operation notInCatalog"}`)}
			}
			id := "write-" + nonce
			if forcedCall != "" {
				id = forcedCall
			}
			if lostAnswer {
				return contract.CallLine{CallId: id, Outcome: contract.CallOutcomeUnknown, ErrorCode: new("gateway-unavailable")}
			}
			return contract.CallLine{CallId: id, Outcome: contract.CallOutcomeOk, Status: 200,
				Output: json.RawMessage(`{"posts":[{"id":1,"text":"reply-not-recorded"}]}`)}
		}, func() {}, nil
	}

	person, err := e.app.resolveAccess(e.ctx, email)
	if err != nil || person == nil {
		t.Fatalf("resolve: %v", err)
	}
	outsider, err := e.app.resolveAccess(e.ctx, other)
	if err != nil || outsider == nil {
		t.Fatalf("resolve: %v", err)
	}
	offered := func(p *Person) bool {
		t.Helper()
		list, err := e.app.agentHubToolsList(e.ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(list, func(tool mcpserve.Tool) bool { return tool.Name == siteCallTool })
	}

	// The ask checks its scope and its target; the grant names people.
	for _, bad := range []doc{
		{"scope": doc{"target": target, "operations": []string{}}},
		{"scope": doc{"target": target, "operations": []string{"bad op"}}},
		{"scope": doc{"target": "missing-http", "operations": []string{"socialPosts"}}},
		{"scope": doc{"target": target, "operations": []string{"socialPosts"}, "database": "app"}},
		{"scope": doc{"target": target, "operations": []string{"socialPosts"}}, "people": []string{}},
		{"scope": doc{"target": target, "operations": []string{"socialPosts"}}, "server": "pds9"},
		{"scope": doc{"target": target, "operations": []string{"socialPosts"}}, "expiresAt": time.Now().Add(-time.Hour).UnixMilli()},
	} {
		ask := doc{"projectId": project, "requestId": "bad", "kind": "site", "level": "write", "people": []string{email}, "reason": "Fixture"}
		for k, v := range bad {
			ask[k] = v
		}
		if status, _ := e.callJSON(t, "POST", "/api/ops/access_grant_ask", ask, owner); status != 400 {
			t.Fatalf("ask %v = %d, want 400", bad, status)
		}
	}
	var grant contract.AccessGrantView
	e.opInto(t, "access_grant_ask", doc{"projectId": project, "requestId": "site-write", "kind": "site", "level": "write",
		"scope": doc{"target": target, "operations": []string{"socialPosts", "notInCatalog"}}, "people": []string{email},
		"expiresAt": time.Now().Add(time.Hour).UnixMilli(), "reason": "Simon posts through his agent"}, owner, &grant)
	if grant.State != "asked" || grant.Server != "" || deref(grant.Connection) != target || grant.ExpiresAt == nil ||
		!slices.ContainsFunc(grant.Recipe, func(line string) bool { return strings.Contains(line, "X-Fleet-Actor") }) {
		t.Fatalf("Asked site grant: %+v", grant)
	}
	if offered(person) {
		t.Fatal("An asked site grant was offered")
	}
	e.opInto(t, "question_answer", doc{"questionId": *grant.QuestionId, "answer": approvalYes}, owner, &doc{})
	if !offered(person) || offered(outsider) {
		t.Fatal("site_call must be offered to the named person only")
	}

	lifecycleSQL(t, e, `INSERT INTO oauth_client (client_id, client_name, redirect_uris)
		VALUES ('site-client', 'fixture', ARRAY['http://localhost/callback']);
		INSERT INTO agent_connection (id, person_email, label, client_id, client_claim, run_token_id)
		VALUES ('site-agent', 'outside-site@trial.test', 'fixture', 'site-client', 'fixture', 'fixture-token'),
		       ('site-other', 'outside-other@trial.test', 'fixture', 'site-client', 'fixture', 'fixture-token-2')`)
	call := func(p *Person, conn, operation string, succeeds bool) string {
		t.Helper()
		raw := jsonBytes(doc{"projectId": project, "operation": operation, "params": doc{"caption": "param-not-recorded"}})
		result, rpcErr := e.app.agentHubToolCall(e.ctx, nil, &hubAuthContext{person: p, connID: conn}, "mcp-site", siteCallTool, raw)
		if rpcErr != nil || result.IsError == succeeds {
			t.Fatalf("%s: %+v, %v", operation, result, rpcErr)
		}
		return result.Content[0].Text
	}
	errorCode := func(directedBy, operation string) string {
		t.Helper()
		var code string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->>'errorCode', '') FROM execution
			WHERE kind = 'tool_run' AND directed_by = $1 AND data->>'tool' = 'site_call' AND data->>'detail' LIKE '%operation: ' || $2 || '%'
			ORDER BY started_at DESC LIMIT 1`, directedBy, operation).Scan(&code); err != nil {
			t.Fatal(err)
		}
		return code
	}

	// Refusals before the gateway: an operation outside the grant, a person outside it.
	call(person, "site-agent", "trafficGa4", false)
	call(outsider, "site-other", "socialPosts", false)
	if len(sent) != 0 {
		t.Fatalf("Refused calls reached the gateway: %+v", sent)
	}
	if errorCode(email, "trafficGa4") != "site-operation-not-granted" || errorCode(other, "socialPosts") != "no-site-grant" {
		t.Fatal("Refusals were not recorded with their codes")
	}
	// The gateway's catalog refusal reaches the agent with its reason.
	if reply := call(person, "site-agent", "notInCatalog", false); !strings.Contains(reply, "site-operation-unknown") {
		t.Fatalf("Unknown operation reply: %s", reply)
	}
	if reply := call(person, "site-agent", "socialPosts", true); !strings.Contains(reply, "posts") {
		t.Fatalf("Granted operation reply: %s", reply)
	}
	last := sent[len(sent)-1]
	if last.Actor != email || last.Level != "write" || last.Operation != "socialPosts" || !strings.Contains(string(last.Params), "caption") {
		t.Fatalf("Gateway args: %+v", last)
	}

	// The audit record: person, agent connection, operation, status and ids; no params, no reply.
	var history json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM execution WHERE kind = 'tool_run' AND project_id = $1 AND directed_by = $2
		AND state = 'succeeded' AND data->>'tool' = 'site_call'`, project, email).Scan(&history); err != nil {
		t.Fatal(err)
	}
	var record callData
	if json.Unmarshal(history, &record) != nil || deref(record.AgentConnectionID) != "site-agent" || record.Connection != target || record.Status != 200 {
		t.Fatalf("Site call record: %s", history)
	}
	want := "grant: " + grant.Id + "; target: " + target + "; operation: socialPosts; call: write-"
	if !strings.HasPrefix(deref(record.Detail), want) || !strings.HasSuffix(deref(record.Detail), "; status: 200") {
		t.Fatalf("Site call detail %q, want prefix %q", deref(record.Detail), want)
	}
	if strings.Contains(string(history), "param-not-recorded") || strings.Contains(string(history), "reply-not-recorded") {
		t.Fatalf("The record kept a body: %s", history)
	}

	// One access table row per person and grant with the last call, in my_access and in the owner's access_grants.
	var own contract.MyAccessReply
	e.opInto(t, "my_access", doc{"projectId": project}, map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": email}, &own)
	if len(own.Table) != 1 || own.Table[0].GrantId != grant.Id || own.Table[0].Kind != "site" || own.Table[0].LastCallAt == nil ||
		own.Table[0].Scope != target+": socialPosts, notInCatalog" {
		t.Fatalf("my_access table: %+v", own.Table)
	}
	var all contract.AccessGrantsReply
	e.opInto(t, "access_grants", doc{"projectId": project}, owner, &all)
	if !slices.ContainsFunc(all.Table, func(r contract.AccessTableRow) bool {
		return r.Person == email && r.GrantId == grant.Id && r.LastCallAt != nil && deref(r.LastCallOutcome) == "succeeded"
	}) || slices.ContainsFunc(all.Table, func(r contract.AccessTableRow) bool { return r.Person == other }) {
		t.Fatalf("Owner access table: %+v", all.Table)
	}

	// A restart's connection repair opens no connection for a ready site grant: only the target stays.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, accessConnectionsRepair); err != nil {
		t.Fatal(err)
	}
	var conns []apiConnection
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		var err error
		conns, err = unscoped(q, func() ([]apiConnection, error) { return apiConnectionAll(q) })
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var siteConns []string
	for _, c := range conns {
		if c.Provider == accessProvider("site") || c.Provider == contract.ProjectHTTPProvider {
			siteConns = append(siteConns, c.Name+" "+c.Provider)
		}
	}
	if !slices.Equal(siteConns, []string{target + " " + contract.ProjectHTTPProvider}) {
		t.Fatalf("connections after a restart's repair: %v", siteConns)
	}

	// The owner's table shows effective access, as the hub serves it: a revoked target, lost project access or a viewer
	// role on this write grant drops the person's row; restoring access brings it back.
	ownerRow := func() bool {
		t.Helper()
		var all contract.AccessGrantsReply
		e.opInto(t, "access_grants", doc{"projectId": project}, owner, &all)
		return slices.ContainsFunc(all.Table, func(r contract.AccessTableRow) bool { return r.Person == email && r.GrantId == grant.Id })
	}
	setPerson := func(role string, projects []string) {
		t.Helper()
		var people contract.PeopleListReply
		e.opInto(t, "people_list", doc{"manage": true}, owner, &people)
		version := ""
		for _, row := range people.Roster {
			if row.Email == email {
				version = row.Version
			}
		}
		e.opInto(t, "people_update", doc{"email": email, "baseVersion": version, "name": "Fixture " + email, "roles": []string{role}, "projects": projects}, owner, &doc{})
	}
	for _, c := range []struct {
		name          string
		lose, restore func()
	}{
		{"revoked target", func() {
			e.opInto(t, "connections_set_access", doc{"connection": target, "access": doc{"projects": []string{}}}, owner, &doc{})
		}, func() {
			e.opInto(t, "connections_set_access", doc{"connection": target, "access": doc{"projects": []string{project}}}, owner, &doc{})
		}},
		{"lost project access", func() { setPerson("operator", []string{}) }, func() { setPerson("operator", []string{project}) }},
		{"viewer on a write grant", func() { setPerson("viewer", []string{project}) }, func() { setPerson("operator", []string{project}) }},
	} {
		if !ownerRow() {
			t.Fatalf("%s: the row was missing before", c.name)
		}
		c.lose()
		if ownerRow() {
			t.Fatalf("%s: the owner's access table still lists %s", c.name, email)
		}
		c.restore()
	}
	if !ownerRow() {
		t.Fatal("restored access lost the row")
	}

	// One execution per call: the gateway's spool line for the hub's call is parsed and correlated with the hub's
	// tool_run by call id; it adds no second execution but keeps the key accounting (a key problem is raised).
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'detail' FROM execution WHERE kind = 'tool_run' AND project_id = $1
		AND data->>'tool' = 'site_call' AND state = 'succeeded' ORDER BY started_at DESC LIMIT 1`, project).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	callID := strings.Split(strings.SplitAfter(detail, "call: ")[1], ";")[0]
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	var key connKey
	e.opInto(t, "connections_key_add", doc{"connection": target, "value": "invented-site-key"}, owner, &key)
	lifecycleSQL(t, e, `INSERT INTO run_token(id, project_id, payload) VALUES ('run-token:invented-site-coordinator', $1, '{"systemActor":"coordinator"}')`, project)
	dir := t.TempDir()
	t.Setenv("FLEET_GATEWAY_DIR", dir)
	spoolDir := filepath.Join(dir, "state", "spool")
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token := "invented-site-coordinator"
	spoolPath := filepath.Join(spoolDir, "9999-01-01.jsonl")
	ingest := func(ids ...string) {
		t.Helper()
		f, err := os.OpenFile(spoolPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			l := contract.CallLine{CallId: id, TokenSha256: &token, ExecutionId: ptr(project + "-read:fixture"), Tool: siteCallTool,
				Connection: target, Outcome: contract.CallOutcomeError, Status: 429, ErrorCode: new("rate-limited"), StartedAt: nowMs(),
				KeyFingerprint: &key.Fingerprint, KeyProblem: &contract.CallKeyProblem{Key: key.Fingerprint, Status: 429, Message: "Fixture site quota"},
				Detail: new("operation: socialPosts; POST /api/admin/social/posts; actor: " + email)}
			if strings.HasPrefix(id, "write-confirmed") {
				l.Outcome, l.Status, l.ErrorCode, l.KeyProblem = contract.CallOutcomeOk, 200, nil, nil
			}
			if _, err := f.Write(append(jsonBytes(l), '\n')); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := connIngestPass(e.ctx, e.app); err != nil {
			t.Fatalf("spool ingest: %v", err)
		}
	}
	// executions: the call's executions (one is wanted), and that one's author and agent connection.
	executions := func(id string) (n int, author, agentConn string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(directed_by), ''), coalesce(max(data->>'agentConnectionId'), '')
			FROM execution WHERE kind = 'tool_run' AND data->>'tool' = 'site_call' AND (id = 'call:' || $1 OR data->>'detail' LIKE '%call: ' || $1 || ';%')`,
			id).Scan(&n, &author, &agentConn); err != nil {
			t.Fatal(err)
		}
		return n, author, agentConn
	}
	// Hub first, then the gateway's line: one execution, the hub's; the line's key problem is still raised.
	ingest(callID)
	if n, author, conn := executions(callID); n != 1 || author != email || conn != "site-agent" {
		t.Fatalf("hub-first call %s: %d executions, author %q, agent connection %q", callID, n, author, conn)
	}
	var problem contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"cause": activeKeyProblemCause(key.Fingerprint)}, owner, &problem)
	if problem.Problem.State != "open" {
		t.Fatalf("the spool line's key accounting was lost: %+v", problem.Problem)
	}
	// The gateway's line first, then the hub's record: the hub takes over the one execution.
	const spoolFirst = "write-spool-first-0000000000000000"
	forcedCall = spoolFirst
	ingest(forcedCall)
	if n, author, conn := executions(forcedCall); n != 1 || author != email || conn != "" {
		t.Fatalf("spool-first line %s: %d executions, author %q, agent connection %q", forcedCall, n, author, conn)
	}
	call(person, "site-agent", "socialPosts", true)
	if n, author, conn := executions(forcedCall); n != 1 || author != email || conn != "site-agent" {
		t.Fatalf("spool-first call %s after the hub: %d executions, author %q, agent connection %q", forcedCall, n, author, conn)
	}
	forcedCall = ""
	// The hub crashed (or its audit rolled back) after the site ran the operation: the line alone is the durable record,
	// with its author; ingesting the whole spool again after a restart adds nothing.
	crashed := "write-hub-crashed-00000000000000000"
	ingest(crashed)
	delete(e.app.connSpool, spoolPath)
	if _, err := connIngestPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{callID, spoolFirst, crashed} {
		if n, author, _ := executions(id); n != 1 || author != email {
			t.Fatalf("after a retry, call %s: %d executions, author %q", id, n, author)
		}
	}

	// A lost answer: the gateway confirmed the operation, the hub saw unknown. In either import order, and after a
	// repeated import, the one record keeps the gateway's result with a consistent state, outcome, status and error.
	confirmed := func(id string) {
		t.Helper()
		var n int
		var state, outcome, status string
		var hasError, hasProblem bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), max(state::text), max(data->>'outcome'), max(data->>'status'),
			bool_or(data->>'errorCode' IS NOT NULL OR data ? 'errorClass'), bool_or(problem IS NOT NULL)
			FROM execution WHERE kind = 'tool_run' AND id = 'call:' || $1`, id).Scan(&n, &state, &outcome, &status, &hasError, &hasProblem); err != nil {
			t.Fatal(err)
		}
		if n != 1 || state != "succeeded" || outcome != "ok" || status != "200" || hasError || hasProblem {
			t.Fatalf("lost-answer call %s: %d records, state %s, outcome %s, status %s, error %v, problem %v", id, n, state, outcome, status, hasError, hasProblem)
		}
		if _, author, conn := executions(id); author != email || conn != "site-agent" {
			t.Fatalf("lost-answer call %s: author %q, agent connection %q", id, author, conn)
		}
		var detail string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'detail' FROM execution WHERE id = 'call:' || $1`, id).Scan(&detail); err != nil ||
			!strings.HasSuffix(detail, "; call: "+id+"; status: 200") {
			t.Fatalf("lost-answer call %s detail %q, %v", id, detail, err)
		}
	}
	// lastOutcome: the owner's access table's last-call outcome of the person on the grant.
	lastOutcome := func() string {
		t.Helper()
		var all contract.AccessGrantsReply
		e.opInto(t, "access_grants", doc{"projectId": project}, owner, &all)
		for _, r := range all.Table {
			if r.Person == email && r.GrantId == grant.Id {
				return deref(r.LastCallOutcome)
			}
		}
		return ""
	}
	lostAnswer = true
	forcedCall = "write-confirmed-hub-first-000000000"
	call(person, "site-agent", "socialPosts", false)
	ingest(forcedCall)
	confirmed(forcedCall)
	if got := lastOutcome(); got != "succeeded" {
		t.Fatalf("hub-first lost answer: last call outcome %q", got)
	}
	forcedCall = "write-confirmed-spool-first-0000000"
	ingest(forcedCall)
	call(person, "site-agent", "socialPosts", false)
	confirmed(forcedCall)
	if got := lastOutcome(); got != "succeeded" {
		t.Fatalf("spool-first lost answer: last call outcome %q", got)
	}
	lostAnswer, forcedCall = false, ""
	delete(e.app.connSpool, spoolPath)
	if _, err := connIngestPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	confirmed("write-confirmed-hub-first-000000000")
	confirmed("write-confirmed-spool-first-0000000")
	if got := lastOutcome(); got != "succeeded" {
		t.Fatalf("repeated import: last call outcome %q", got)
	}
	// Calls A and B end in the same millisecond; B (failed) is the last call. A's confirmed answer imported late settles
	// A's own detail and never B's outcome.
	lostAnswer, forcedCall = true, "write-confirmed-late-00000000000000"
	call(person, "site-agent", "socialPosts", false)
	lostAnswer, forcedCall = false, ""
	call(person, "site-agent", "notInCatalog", false)
	lifecycleSQL(t, e, `UPDATE access_grant_call SET at = (SELECT ended_at FROM execution WHERE id = 'call:write-confirmed-late-00000000000000')
		WHERE grant_id = $1 AND person = $2`, grant.Id, email)
	ingest("write-confirmed-late-00000000000000")
	confirmed("write-confirmed-late-00000000000000")
	if got := lastOutcome(); got != "failed" {
		t.Fatalf("a late import replaced the newer call's outcome: %q", got)
	}

	// An expired grant serves nothing.
	lifecycleSQL(t, e, `UPDATE access_grant SET expires_at = now() - interval '1 minute' WHERE id = $1`, grant.Id)
	if offered(person) {
		t.Fatal("An expired site grant was offered")
	}
	before := len(sent)
	call(person, "site-agent", "socialPosts", false)
	if len(sent) != before || errorCode(email, "socialPosts") != "no-site-grant" {
		t.Fatal("An expired site grant reached the gateway")
	}
}

type queryCounter struct{ n atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The owner's access table reads the hub's serving inputs once per project: a site grant to a group costs no query per
// member beyond resolving the member (as the grant's audience already does).
func TestAccessTableHubServingQueries(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	owner := e.ownerHeaders()
	const project = "site-queries"
	const target = "site-queries-http"
	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "Site queries", "contextFiles": []string{}}, "contextFiles": []doc{}}}, owner, &doc{})
	e.opInto(t, "connections_create", doc{"name": target, "provider": contract.ProjectHTTPProvider,
		"http": doc{"baseUrl": "https://site.example.test", "auth": "bearer", "allow": []doc{{"method": "GET", "path": "/api/admin/**"}}}}, owner, &doc{})
	e.opInto(t, "connections_set_access", doc{"connection": target, "access": doc{"projects": []string{project}}}, owner, &doc{})
	var group contract.PersonGroupSummary
	e.opInto(t, "person_group_change", doc{"action": "create", "name": "Site readers"}, owner, &group)
	var grant contract.AccessGrantView
	e.opInto(t, "access_grant_ask", doc{"projectId": project, "requestId": "site-read", "kind": "site", "level": "read",
		"scope": doc{"target": target, "operations": []string{"socialPosts"}}, "groups": []string{group.Id}, "reason": "Fixture"}, owner, &grant)
	e.opInto(t, "question_answer", doc{"questionId": *grant.QuestionId, "answer": approvalYes}, owner, &doc{})

	counter := &queryCounter{}
	store := e.appStore
	for _, ptr := range []**pgxpool.Pool{&store.readPool, &store.pool} {
		original := *ptr
		cfg := original.Config()
		cfg.ConnConfig.Tracer = counter
		pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		*ptr = pool
		t.Cleanup(func() { *ptr = original; pool.Close() })
	}
	members := 0
	measure := func(n int) int64 {
		t.Helper()
		for ; members < n; members++ {
			email := fmt.Sprintf("site-reader-%d@trial.test", members)
			e.opInto(t, "people_update", doc{"email": email, "baseVersion": "", "name": "Reader", "roles": []string{"operator"}, "projects": []string{project}}, owner, &doc{})
			e.opInto(t, "person_group_change", doc{"action": "addMember", "group": group.Id, "email": email}, owner, &doc{})
		}
		var all contract.AccessGrantsReply
		e.opInto(t, "access_grants", doc{"projectId": project}, owner, &all) // warm
		before := counter.n.Load()
		e.opInto(t, "access_grants", doc{"projectId": project}, owner, &all)
		if len(all.Table) != n {
			t.Fatalf("access table rows = %d, want %d", len(all.Table), n)
		}
		return counter.n.Load() - before
	}
	two, ten := measure(2), measure(10)
	perMember := (ten - two) / 8
	t.Logf("access_grants queries: group of 2 = %d, group of 10 = %d, per member = %d", two, ten, perMember)
	if perMember > 5 || (ten-two)%8 != 0 { // 5: resolving the member for the audience; hub serving adds none
		t.Fatalf("access_grants costs %d queries per group member (2: %d, 10: %d)", perMember, two, ten)
	}
}
