package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: a write refused with permission denied (owner decision 2026-12-12, docs/designs/fleet-project-access.md
// #people-on-a-grant-and-writes): on a Closed object the agent is told it is closed on purpose and nothing else runs;
// on any other object the hub mirrors the application role again and retries the statement once, and a retry that
// works is the call's answer, recorded with both gateway calls; a refusal that remains opens one Problem for the
// grant and object and tells the agent, naming the object, that the setup gap was reported. Risk: a setup gap that only
// the agent's chat hears about (failure 1 of 2026-12-11), or a Closed table worked around by retries.
func TestAccessMirrorSelfHeal(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	e.opInto(t, "project_create", map[string]any{"id": "wg", "requestId": "req-wg",
		"content": map[string]any{"settings": map[string]any{"id": "wg", "name": "CS", "outsideAgents": true, "contextFiles": []string{}}, "contextFiles": []any{}}},
		e.ownerHeaders(), &map[string]any{})
	simon := "simon@trial.test"
	var pr contract.PeopleUpdateReply
	e.opInto(t, "people_update", map[string]any{"email": simon, "baseVersion": "", "name": "Simon", "roles": []string{"operator"}, "projects": []string{"wg"}}, e.ownerHeaders(), &pr)
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at) VALUES ('pds20', '10.0.0.20', 'ssh-ed25519 AAAA', now());
		INSERT INTO api_connection (id, name, provider, holder, payload) VALUES
		 ('connection:cs-write', 'cs-write', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["wg"]},"intake":"all","tools":["sql_execute","sql_schema","sql_query"]}');
		INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload) VALUES
		 ('gw', 'wg', 'pds20', 'postgres', 'write', 'gw', 'owner@trial.test', 'ready',
		  '{"connection":"cs-write","people":["simon@trial.test"],"scope":{"database":"cyprusbz","tables":["*"],"appRole":"cyprusbz_app","exclude":["sessions"],"columns":[{"table":"app_users","hide":["password_hash"]}]}}');`)

	var mirrors atomic.Int32
	checkClosed := accessCheckClosed
	t.Cleanup(func() { accessCheckClosed = checkClosed })
	accessCheckClosed = func(_ context.Context, _ accessGrant, _ []accessHop, name string) (bool, error) {
		return name == "session_report" || name == "sessions_id_seq" || name == "sessions_child", nil
	}
	mirror := accessMirrorNow
	t.Cleanup(func() { accessMirrorNow = mirror })
	accessMirrorNow = func(_ context.Context, g accessGrant, hops []accessHop) (string, error) {
		if g.ID != "gw" || len(hops) != 1 || hops[0].ID != "pds20" || accessGroupRole(g) != "fleet_wg_cyprusbz_write" {
			t.Errorf("mirror of %s through %+v", g.ID, hops)
		}
		mirrors.Add(1)
		return "drift grant EXECUTE on routine public.i18n_source_hash(text)\nmirror fleet_wg_cyprusbz_write of cyprusbz_app: 3 privileges, 1 granted, 0 revoked", nil
	}
	var calls atomic.Int32
	var answers []string // the gateway's answer to each call: "ok" or the object a permission denied names
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
			return
		}
		_, _ = io.ReadAll(r.Body)
		n := int(calls.Add(1)) - 1
		id := contract.GatewayWriteCallID(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), r.Header.Get(contract.GatewayWriteNonceHeader))
		w.Header().Set("X-Fleet-Call-Id", id)
		w.Header().Set("Content-Type", "application/json")
		if n >= len(answers) || answers[n] == "ok" {
			_, _ = w.Write(jsonBytes(doc{"columns": []string{}, "rows": [][]string{}, "rowCount": 0, "rowsAffected": 1, "committed": true}))
			return
		}
		w.WriteHeader(400)
		_, _ = w.Write(jsonBytes(doc{"error": "query-refused", "reason": "ERROR: permission denied for " + answers[n] + " (SQLSTATE 42501)"}))
	}))
	t.Cleanup(gateway.Close)
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	hub := e.app.hub()
	hub.mu.Lock()
	hub.runTokens["conn-simon"] = "tok-simon"
	hub.mu.Unlock()
	p, err := e.app.resolveAccess(e.ctx, simon)
	if err != nil || p == nil {
		t.Fatal(err)
	}
	execute := func(sql string, answer ...string) hubCallResult {
		t.Helper()
		accessMirrorLast.Lock()
		clear(accessMirrorLast.at)
		accessMirrorLast.Unlock()
		answers = answer
		calls.Store(0)
		mirrors.Store(0)
		res, rpcErr := e.app.agentHubToolCall(e.ctx, nil, &hubAuthContext{person: p, connID: "conn-simon", label: "laptop", clientClaim: "claude-code"},
			"mcp-1", "sql_execute", jsonBytes(doc{"projectId": "wg", "sql": sql}))
		if rpcErr != nil {
			t.Fatalf("rpc error: %+v", rpcErr)
		}
		return res
	}

	// Closed: answered as such, no mirror, no retry, no Problem.
	if res := execute("DELETE FROM sessions", "table sessions"); !res.IsError || !strings.Contains(res.Content[0].Text, "Closed on purpose (sign-in secrets): table sessions") ||
		calls.Load() != 1 || mirrors.Load() != 0 {
		t.Fatalf("closed table: %+v calls %d mirrors %d", res, calls.Load(), mirrors.Load())
	}
	if res := execute("SELECT password_hash FROM app_users", "table app_users"); !res.IsError || !strings.Contains(res.Content[0].Text, "Closed on purpose") || mirrors.Load() != 0 {
		t.Fatalf("hidden column: %+v", res)
	}
	if res := execute("UPDATE app_users AS u SET email = e.email FROM emails AS e WHERE password_hash IS NULL", "table app_users"); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "Closed on purpose") || calls.Load() != 1 || mirrors.Load() != 0 {
		t.Fatalf("unqualified hidden column in a joined update: %+v", res)
	}
	if res := execute("UPDATE app_users AS u SET email = (SELECT u.password_hash)", "table app_users"); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "Closed on purpose") || calls.Load() != 1 || mirrors.Load() != 0 {
		t.Fatalf("qualified hidden column in a correlated query: %+v", res)
	}
	if res := execute("UPDATE app_users AS u SET email = (SELECT password_hash)", "table app_users"); !res.IsError ||
		!strings.Contains(res.Content[0].Text, "Closed on purpose") || calls.Load() != 1 || mirrors.Load() != 0 {
		t.Fatalf("unqualified hidden column in a correlated query: %+v", res)
	}
	for _, object := range []string{"view session_report", "sequence sessions_id_seq", "table sessions_child"} {
		if res := execute("UPDATE events SET name = 'x' WHERE id = 7", object); !res.IsError ||
			!strings.Contains(res.Content[0].Text, "Closed on purpose (sign-in secrets): "+object) || calls.Load() != 1 || mirrors.Load() != 0 {
			t.Fatalf("derived Closed object %s: %+v calls %d mirrors %d", object, res, calls.Load(), mirrors.Load())
		}
	}
	if res := execute("UPDATE app_users AS u SET email = u.email", "table app_users", "ok"); res.IsError || calls.Load() != 2 || mirrors.Load() != 1 {
		t.Fatalf("open column on a partially Closed table: %+v calls %d mirrors %d", res, calls.Load(), mirrors.Load())
	}
	if res := execute("UPDATE app_users AS u SET email = (SELECT password_hash FROM delivery_emails LIMIT 1)", "table app_users", "ok"); res.IsError ||
		calls.Load() != 2 || mirrors.Load() != 1 {
		t.Fatalf("a same-named column in a separate query block: %+v calls %d mirrors %d", res, calls.Load(), mirrors.Load())
	}
	// Self-heal: the mirror fixes it and the retry is the answer.
	if res := execute("UPDATE events SET name = 'x' WHERE id = 7", "table i18n_audit_log", "ok"); res.IsError || calls.Load() != 2 || mirrors.Load() != 1 ||
		!strings.Contains(res.Content[0].Text, `"committed":true`) {
		t.Fatalf("self-heal: %+v calls %d mirrors %d", res, calls.Load(), mirrors.Load())
	}
	var detail string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'detail' FROM execution WHERE kind = 'tool_run' AND data->>'tool' = 'sql_execute' AND data->>'outcome' = 'ok' AND data->>'detail' LIKE '%UPDATE events%'`).Scan(&detail); err != nil ||
		!strings.Contains(detail, "self-heal: call write-") || !strings.Contains(detail, "drift grant EXECUTE on routine public.i18n_source_hash(text) | mirror") || !strings.Contains(detail, "UPDATE events") {
		t.Fatalf("self-heal audit: %q %v", detail, err)
	}
	// A gap the mirror does not fix: one Problem for the grant and object, and the agent is told.
	for range 2 {
		res := execute("UPDATE events SET name = 'y' WHERE id = 7", "function i18n_source_hash", "function i18n_source_hash")
		if !res.IsError || calls.Load() != 2 || mirrors.Load() != 1 || !strings.Contains(res.Content[0].Text, "Setup gap: permission denied for function i18n_source_hash") ||
			!strings.Contains(res.Content[0].Text, "reported to the owner as Problem ") {
			t.Fatalf("setup gap: %+v calls %d mirrors %d", res, calls.Load(), mirrors.Load())
		}
	}
	// A repeated refusal within the limit goes to the Problem without root work on the server.
	accessMirrorLast.Lock()
	accessMirrorLast.at["gw"] = time.Now()
	accessMirrorLast.Unlock()
	answers = []string{"function i18n_source_hash"}
	calls.Store(0)
	mirrors.Store(0)
	res, rpcErr := e.app.agentHubToolCall(e.ctx, nil, &hubAuthContext{person: p, connID: "conn-simon", label: "laptop", clientClaim: "claude-code"},
		"mcp-1", "sql_execute", jsonBytes(doc{"projectId": "wg", "sql": "UPDATE events SET name = 'z'"}))
	if rpcErr != nil || !res.IsError || calls.Load() != 1 || mirrors.Load() != 0 || !strings.Contains(res.Content[0].Text, "mirrored again moments ago") {
		t.Fatalf("rate limit: %+v calls %d mirrors %d", res, calls.Load(), mirrors.Load())
	}
	var problems int
	var text, project string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), max(text), max(project_id) FROM problem WHERE data->>'cause' = 'problem:access-setup-gap:gw:function:i18n_source_hash' AND state <> 'closed'`).Scan(&problems, &text, &project); err != nil ||
		problems != 1 || project != "wg" || !strings.Contains(text, "cyprusbz_app") || !strings.Contains(text, "cs-write") {
		t.Fatalf("setup gap problems: %d %q %q %v", problems, text, project, err)
	}
}
