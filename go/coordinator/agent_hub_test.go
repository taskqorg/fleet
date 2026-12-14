package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/mcpserve"
	"fleet/obs"
)

// Requirement: Agent access hub slice 1 (T-FLT-797): OAuth 2.1 front door behind FLEET_AGENT_HUB_ORIGIN (off by
// default), MCP /mcp protocol (202 notifications, ping, Mcp-Session-Id, 405 GET, allowlisted tools), live
// project grants + H1 personal-data default-off / explicit outsideAgents opt-in, tool_run + activity attribution,
// refresh rotation + reuse revocation, immediate revocation on people_update / disconnect, and /api/* isolation.
// Risk: unauthorized project/data leak, stale access after revoke, broken MCP OAuth handshake, or /api/* bypass.
func TestAgentAccessHubSlice1(t *testing.T) {
	e := openTestCoordinator(t, false)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. Flag off by default -> 404 on all hub routes.
	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
		"/mcp",
	} {
		resp, err := client.Get(e.server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("flag off GET %s: got %d, want 404", path, resp.StatusCode)
		}
	}

	// Enable the hub flag and prepared project reads for this test coordinator.
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	prevReads := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = prevReads })

	// Create test projects:
	// - alpha: internal (outsideAgents unset -> allowed by default)
	// - secret-personal: data=personal, outsideAgents unset -> denied by default (H1)
	// - cs-personal: data=personal, outsideAgents=true -> allowed explicitly (H1)
	// - ungranted: internal, not granted to simon -> denied
	createProj := func(id, name, dataClass string, outsideAgents *bool) {
		t.Helper()
		settings := map[string]any{"id": id, "name": name, "data": dataClass, "contextFiles": []string{}}
		if outsideAgents != nil {
			settings["outsideAgents"] = *outsideAgents
		}
		var out map[string]any
		e.opInto(t, "project_create", map[string]any{
			"id":        id,
			"requestId": "req-" + id,
			"content":   map[string]any{"settings": settings, "contextFiles": []any{}},
		}, e.ownerHeaders(), &out)
	}
	allowTrue := true
	createProj("alpha", "Alpha", "internal", nil)
	createProj("secret-personal", "Secret Personal", "personal", nil)
	createProj("cs-personal", "CS Personal", "personal", &allowTrue)
	createProj("ungranted", "Ungranted", "internal", nil)

	// Link Telegram for the owner so token exchange exercises the owner notice outbox (kind = "text").
	var tgLink map[string]any
	e.opInto(t, "telegram_person_set", map[string]any{
		"email":          testOwnerEmail,
		"telegramUserId": 123456789,
		"username":       "owner",
		"language":       "en",
	}, e.ownerHeaders(), &tgLink)

	// Add Simon to the roster with grants for alpha, secret-personal, and cs-personal.
	simonEmail := "simon@trial.test"
	var addReply contract.PeopleUpdateReply
	e.opInto(t, "people_update", map[string]any{
		"email":       simonEmail,
		"baseVersion": "",
		"name":        "Simon",
		"roles":       []string{"operator"},
		"projects":    []string{"alpha", "secret-personal", "cs-personal"},
	}, e.ownerHeaders(), &addReply)

	// 2. OAuth discovery metadata.
	resp, err := client.Get(e.server.URL + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatalf("protected resource meta: %v", err)
	}
	var prMeta oauthProtectedResourceMeta
	_ = json.NewDecoder(resp.Body).Decode(&prMeta)
	resp.Body.Close()
	if resp.StatusCode != 200 || prMeta.Resource != "https://mcp.fleet.example/mcp" || len(prMeta.AuthorizationServers) != 1 || prMeta.AuthorizationServers[0] != "https://mcp.fleet.example" {
		t.Fatalf("unexpected protected resource meta (%d): %+v", resp.StatusCode, prMeta)
	}

	resp, err = client.Get(e.server.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("auth server meta: %v", err)
	}
	var asMeta oauthAuthServerMeta
	_ = json.NewDecoder(resp.Body).Decode(&asMeta)
	resp.Body.Close()
	if resp.StatusCode != 200 || asMeta.RegistrationEndpoint != "https://mcp.fleet.example/oauth/register" || !slices.Contains(asMeta.CodeChallengeMethodsSupported, "S256") {
		t.Fatalf("unexpected auth server meta (%d): %+v", resp.StatusCode, asMeta)
	}

	// 3. Dynamic Client Registration (RFC 7591).
	redirectURI := "http://127.0.0.1:54321/callback"
	regBody := jsonBytes(map[string]any{
		"client_name":                "Claude Code",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	resp, err = client.Post(e.server.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil {
		t.Fatalf("DCR: %v", err)
	}
	var reg oauthRegisterReply
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || reg.ClientID == "" {
		t.Fatalf("DCR failed (%d): %+v", resp.StatusCode, reg)
	}

	// 4. OAuth Authorize GET + POST (behind Cloudflare Access guard -> browserSecret + X-Fleet-Person).
	verifier := "test-pkce-verifier-with-more-than-43-characters-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"st-123"},
		"resource":              {"https://mcp.fleet.example/mcp"},
	}
	req, _ := http.NewRequest("GET", e.server.URL+"/oauth/authorize?"+authQuery.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+e.browserSecret)
	req.Header.Set("X-Fleet-Person", simonEmail)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /oauth/authorize: %v", err)
	}
	htmlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /oauth/authorize: got %d (%s)", resp.StatusCode, string(htmlBytes))
	}
	wantCSP := "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' http://127.0.0.1:54321"
	if got := resp.Header.Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("GET /oauth/authorize CSP = %q, want %q", got, wantCSP)
	}
	csrfMatch := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(htmlBytes)
	if len(csrfMatch) != 2 {
		t.Fatalf("missing csrf token in authorize form: %s", string(htmlBytes))
	}
	csrf := string(csrfMatch[1])

	form := url.Values{
		"csrf":                  {csrf},
		"response_type":         {"code"},
		"client_id":             {reg.ClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"st-123"},
		"resource":              {"https://mcp.fleet.example/mcp"},
		"label":                 {"Simon laptop"},
	}
	req, _ = http.NewRequest("POST", e.server.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+e.browserSecret)
	req.Header.Set("X-Fleet-Person", simonEmail)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("POST /oauth/authorize: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("POST /oauth/authorize: got %d, want 302", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("state") != "st-123" || loc.Query().Get("code") == "" {
		t.Fatalf("unexpected authorize redirect: %s", resp.Header.Get("Location"))
	}
	code := loc.Query().Get("code")

	// 5. Token exchange with PKCE S256.
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {reg.ClientID},
		"code_verifier": {verifier},
	}
	resp, err = client.PostForm(e.server.URL+"/oauth/token", tokForm)
	if err != nil {
		t.Fatalf("POST /oauth/token: %v", err)
	}
	var tok oauthTokenReply
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()
	if resp.StatusCode != 200 || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("token exchange failed (%d): %+v", resp.StatusCode, tok)
	}

	// Replaying the auth code must fail.
	resp, _ = client.PostForm(e.server.URL+"/oauth/token", tokForm)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("code replay: got %d, want 400", resp.StatusCode)
	}

	// 6. Security boundary: OAuth bearer token without Access JWT still gets 401 on /api/*.
	apiReq, _ := http.NewRequest("POST", e.server.URL+"/api/ops/me", strings.NewReader(`{}`))
	apiReq.Header.Set("Content-Type", "application/json")
	apiReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	resp, err = client.Do(apiReq)
	if err != nil {
		t.Fatalf("POST /api/ops/me with OAuth token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("OAuth bearer on /api/ops/me: got %d, want 401 or 403", resp.StatusCode)
	}

	// 7. MCP protocol checks on /mcp.
	// Unauthenticated /mcp -> 401 with WWW-Authenticate resource_metadata.
	resp, _ = client.Post(e.server.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("unauthenticated /mcp: got %d, WWW-Authenticate=%q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}

	// GET /mcp -> 405 Method Not Allowed.
	resp, _ = client.Get(e.server.URL + "/mcp")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp: got %d, want 405", resp.StatusCode)
	}

	mcpCall := func(accessToken, sessionID string, payload any) (*http.Response, []byte) {
		t.Helper()
		r, _ := http.NewRequest("POST", e.server.URL+"/mcp", bytes.NewReader(jsonBytes(payload)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+accessToken)
		if sessionID != "" {
			r.Header.Set("Mcp-Session-Id", sessionID)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}

	// initialize -> Mcp-Session-Id + H1 instruction.
	res, raw := mcpCall(tok.AccessToken, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": "claude-code", "version": "2.1.0"}},
	})
	sessionID := res.Header.Get("Mcp-Session-Id")
	if res.StatusCode != 200 || sessionID == "" || !strings.Contains(string(raw), agentHubServerInstruction) {
		t.Fatalf("initialize: status=%d session=%q body=%s", res.StatusCode, sessionID, string(raw))
	}

	// notifications/initialized -> 202 Accepted.
	res, _ = mcpCall(tok.AccessToken, sessionID, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("notifications/initialized: got %d, want 202", res.StatusCode)
	}

	// ping -> 200 OK.
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	if res.StatusCode != 200 || !strings.Contains(string(raw), `"result":{}`) {
		t.Fatalf("ping: status=%d body=%s", res.StatusCode, string(raw))
	}

	// tools/list reflects the current grants and the project opt-out.
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	if res.StatusCode != 200 {
		t.Fatalf("tools/list: status=%d body=%s", res.StatusCode, string(raw))
	}
	listText := string(raw)
	if !strings.Contains(listText, `"alpha"`) || !strings.Contains(listText, `"cs-personal"`) {
		t.Fatalf("tools/list missing expected granted projects: %s", listText)
	}
	if strings.Contains(listText, `"secret-personal"`) || strings.Contains(listText, `"ungranted"`) {
		t.Fatalf("tools/list leaked personal-default-off or ungranted project: %s", listText)
	}
	for _, forbidden := range []string{"people_update", "session_start", "message_send"} {
		if strings.Contains(listText, `"`+forbidden+`"`) {
			t.Fatalf("tools/list contains write tool %s", forbidden)
		}
	}

	// tools/call project_detail and sessions_list on cs-personal -> succeed and write attributed tool_run.
	var hubSpans []*obs.Span
	obs.SetSink(func(s *obs.Span) { hubSpans = append(hubSpans, s) })
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{"name": "project_detail", "arguments": map[string]any{"projectId": "cs-personal"}},
	})
	obs.SetSink(nil)
	if res.StatusCode != 200 || strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "CS Personal") {
		t.Fatalf("project_detail(cs-personal) failed: status=%d body=%s", res.StatusCode, string(raw))
	}
	// The call is attributed to bounded phases; no tool name, project or payload is an attribute.
	phases := map[string]map[string]string{}
	for _, sp := range hubSpans {
		if strings.HasPrefix(sp.Name, "mcp.") {
			phases[sp.Name] = sp.Attrs
		}
	}
	for _, name := range []string{"mcp.auth", "mcp.body", "mcp.rpc", "mcp.tool.dispatch", "mcp.tool.audit"} {
		if _, ok := phases[name]; !ok {
			t.Fatalf("missing phase span %s in %v", name, phases)
		}
	}
	if phases["mcp.rpc"]["fleet.mcp.method"] != "tools/call" || phases["mcp.tool.dispatch"]["fleet.mcp.tool_class"] != "read" {
		t.Fatalf("phase attributes: %v", phases)
	}
	for _, attrs := range phases {
		for _, v := range attrs {
			if strings.Contains(v, "project_detail") || strings.Contains(v, "cs-personal") {
				t.Fatalf("sensitive phase attribute %q", v)
			}
		}
	}
	if hubMethodLabel("x/secret") != "other" || hubMethodLabel("notifications/initialized") != "notification" || hubToolClass("sql_query", false) != "database" || hubToolClass("sql_unknown", false) != "unknown" {
		t.Fatal("labels are not bounded")
	}
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 41, "method": "tools/call",
		"params": map[string]any{"name": "sessions_list", "arguments": map[string]any{"projectId": "cs-personal"}},
	})
	if res.StatusCode != 200 || strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("sessions_list(cs-personal) failed: status=%d body=%s", res.StatusCode, string(raw))
	}

	// Cross-project object isolation & same-project point read:
	// - task_get on a task in cs-personal succeeds
	// - task_get on a task in secret-personal (outsideAgents off) via cs-personal is refused.
	var okTask struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", map[string]any{
		"projectId":       "cs-personal",
		"title":           "CS personal task",
		"expectedOutcome": "Readable via cs-personal",
		"requestId":       "req-cs-task-1",
	}, e.ownerHeaders(), &okTask)
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 411, "method": "tools/call",
		"params": map[string]any{"name": "task_get", "arguments": map[string]any{"projectId": "cs-personal", "taskId": okTask.ID}},
	})
	if res.StatusCode != 200 || strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "CS personal task") {
		t.Fatalf("same-project task_get failed: status=%d body=%s", res.StatusCode, string(raw))
	}

	var secretTask struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", map[string]any{
		"projectId":       "secret-personal",
		"title":           "Secret personal task",
		"expectedOutcome": "Must not leak via cs-personal",
		"requestId":       "req-secret-task-1",
	}, e.ownerHeaders(), &secretTask)
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 42, "method": "tools/call",
		"params": map[string]any{"name": "task_get", "arguments": map[string]any{"projectId": "cs-personal", "taskId": secretTask.ID}},
	})
	if res.StatusCode != 200 || !strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("cross-project task_get should be refused: status=%d body=%s", res.StatusCode, string(raw))
	}

	// session_get same-project success, cross-project refusal, and moved-conversation history isolation.
	var csSess, secretSess struct {
		SessionID string `json:"sessionId"`
	}
	e.opInto(t, "session_start", map[string]any{
		"projectId": "cs-personal", "profileId": "coding-worker", "requestId": "req-cs-sess-1", "text": "Allowed cs-personal message",
	}, e.ownerHeaders(), &csSess)
	e.opInto(t, "session_start", map[string]any{
		"projectId": "secret-personal", "profileId": "coding-worker", "requestId": "req-secret-sess-1", "text": "Confidential secret-personal message",
	}, e.ownerHeaders(), &secretSess)

	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 421, "method": "tools/call",
		"params": map[string]any{"name": "session_get", "arguments": map[string]any{"projectId": "cs-personal", "sessionId": csSess.SessionID}},
	})
	if res.StatusCode != 200 || strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "Allowed cs-personal message") {
		t.Fatalf("same-project session_get failed: status=%d body=%s", res.StatusCode, string(raw))
	}
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 422, "method": "tools/call",
		"params": map[string]any{"name": "session_get", "arguments": map[string]any{"projectId": "cs-personal", "sessionId": secretSess.SessionID}},
	})
	if res.StatusCode != 200 || !strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("cross-project session_get should be refused: status=%d body=%s", res.StatusCode, string(raw))
	}
	// Add an agent_question in secret-personal addressed directly to simon, move secretSess to cs-personal,
	// and add a cs-personal agent_question so the regression proves the filter keeps current-project questions
	// while stripping prior-project addressed_to questions.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO question (id, kind, state, text, project_id, session_id, asked_by, addressed_to, data)
		VALUES ('q-secret-moved-1', 'agent_question', 'open', 'Confidential secret-personal question', 'secret-personal', $1, $2, $3, '{}'::jsonb)
	`, secretSess.SessionID, testOwnerEmail, simonEmail); err != nil {
		t.Fatalf("insert prior-project question: %v", err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `UPDATE session SET project_id = 'cs-personal' WHERE id = $1`, secretSess.SessionID); err != nil {
		t.Fatalf("move session to cs-personal: %v", err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `
		INSERT INTO question (id, kind, state, text, project_id, session_id, asked_by, addressed_to, data)
		VALUES ('q-cs-moved-1', 'agent_question', 'open', 'Allowed cs-personal question', 'cs-personal', $1, $2, $3, '{}'::jsonb)
	`, secretSess.SessionID, testOwnerEmail, simonEmail); err != nil {
		t.Fatalf("insert current-project question: %v", err)
	}
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 423, "method": "tools/call",
		"params": map[string]any{"name": "session_get", "arguments": map[string]any{"projectId": "cs-personal", "sessionId": secretSess.SessionID}},
	})
	if res.StatusCode != 200 || strings.Contains(string(raw), `"error":`) || strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("moved session_get on allowed current project failed: status=%d body=%s", res.StatusCode, string(raw))
	}
	if !strings.Contains(string(raw), "Allowed cs-personal question") {
		t.Fatalf("moved session_get missing current-project question: %s", string(raw))
	}
	if strings.Contains(string(raw), "Confidential secret-personal message") || strings.Contains(string(raw), "Confidential secret-personal question") {
		t.Fatalf("moved session_get leaked prior disallowed project history or question: %s", string(raw))
	}

	// MCP session binding and Origin validation (POST and GET).
	badOriginReq, _ := http.NewRequest("POST", e.server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":43,"method":"ping"}`))
	badOriginReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	badOriginReq.Header.Set("Origin", "https://evil.example")
	badOriginResp, _ := client.Do(badOriginReq)
	badOriginResp.Body.Close()
	if badOriginResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed Origin on POST /mcp: got %d, want 403", badOriginResp.StatusCode)
	}
	badGetOriginReq, _ := http.NewRequest("GET", e.server.URL+"/mcp", nil)
	badGetOriginReq.Header.Set("Origin", "https://evil.example")
	badGetOriginResp, _ := client.Do(badGetOriginReq)
	badGetOriginResp.Body.Close()
	if badGetOriginResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed Origin on GET /mcp: got %d, want 403", badGetOriginResp.StatusCode)
	}
	res, _ = mcpCall(tok.AccessToken, "", map[string]any{"jsonrpc": "2.0", "id": 431, "method": "ping"})
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing Mcp-Session-Id on non-initialize POST /mcp: got %d, want 400", res.StatusCode)
	}
	res, _ = mcpCall(tok.AccessToken, "ms_unknown_session", map[string]any{"jsonrpc": "2.0", "id": 44, "method": "ping"})
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown Mcp-Session-Id: got %d, want 404", res.StatusCode)
	}

	// tools/call project_detail on secret-personal and ungranted -> refused (isError: true).
	for _, denied := range []string{"secret-personal", "ungranted"} {
		res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
			"jsonrpc": "2.0", "id": 5, "method": "tools/call",
			"params": map[string]any{"name": "project_detail", "arguments": map[string]any{"projectId": denied}},
		})
		if res.StatusCode != 200 || !strings.Contains(string(raw), `"isError":true`) {
			t.Fatalf("project_detail(%s) should be refused: status=%d body=%s", denied, res.StatusCode, string(raw))
		}
	}

	// 8. Verify attribution: agent_connections_list (person's card) AND history_view (project's log).
	var listReply contract.AgentConnectionsListReply
	e.opInto(t, "agent_connections_list", map[string]any{"email": simonEmail, "includeRecentCalls": true}, e.ownerHeaders(), &listReply)
	if len(listReply.Connections) != 1 || listReply.Connections[0].Label != "Simon laptop" || listReply.Connections[0].ClientClaim != "claude-code 2.1.0" {
		t.Fatalf("unexpected connections: %+v", listReply.Connections)
	}
	if len(listReply.RecentCalls) == 0 || listReply.RecentCalls[0].AgentConnectionId != listReply.Connections[0].Id ||
		deref(listReply.RecentCalls[0].McpSessionId) != sessionID || deref(listReply.RecentCalls[0].ClientClaim) != "claude-code 2.1.0" {
		t.Fatalf("unexpected recent calls: %+v", listReply.RecentCalls)
	}
	var hist contract.HistoryViewReply
	e.opInto(t, "history_view", map[string]any{"projectIds": []string{"cs-personal"}}, e.ownerHeaders(), &hist)
	foundInLog := false
	for _, entry := range hist.Entries {
		if entry.Actor != nil && *entry.Actor == simonEmail && strings.Contains(entry.Title, "project_detail") {
			foundInLog = true
			break
		}
	}
	if !foundInLog {
		t.Fatalf("hub tool_run not found in project history_view: %+v", hist.Entries)
	}

	// T-FLT-965: the same read handlers serve the person and the hub, with a single outside-enabled project.
	readNames := []string{"home_view", "problems_list", "problem_get", "work_stalls_view",
		"analytics_live_indices", "analytics_work_report", "balance_summary", "delivery_status"}
	checkSummaryTools := func(offered []mcpserve.Tool, projects []string, owner bool) {
		t.Helper()
		byName := make(map[string]mcpserve.Tool, len(offered))
		for _, tool := range offered {
			if _, duplicate := byName[tool.Name]; duplicate {
				t.Errorf("tools/list advertised %s twice", tool.Name)
			}
			byName[tool.Name] = tool
		}
		for _, name := range readNames {
			tool, ok := byName[name]
			if !ok {
				t.Errorf("missing summary tool %s", name)
				continue
			}
			prop := recOf(recOf(recOf(tool.InputSchema)["properties"])["projectId"])
			var got []string
			if err := json.Unmarshal(prop["enum"], &got); err != nil || !slices.Equal(got, projects) {
				t.Errorf("%s advertises project scope %v, want %v", name, got, projects)
			}
		}
		if _, ok := byName["daily_summary_view"]; ok != owner {
			t.Errorf("daily_summary_view listed=%t, want %t", ok, owner)
		}
	}
	var offered struct{ Result hubToolsListResult }
	if err := json.Unmarshal([]byte(listText), &offered); err != nil {
		t.Fatal(err)
	}
	checkSummaryTools(offered.Result.Tools, []string{"alpha", "cs-personal"}, false)
	owner, err := e.app.resolveAccess(e.ctx, testOwnerEmail)
	if err != nil {
		t.Fatal(err)
	}
	ownerTools, err := e.app.agentHubToolsList(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ownerTools, func(tool mcpserve.Tool) bool { return tool.Name == "daily_summary_view" }) {
		t.Fatal("owner connection is missing daily_summary_view")
	}
	lifecycleSQL(t, e, `INSERT INTO problem (id, cause, project_id, text) VALUES
		('hub-visible', 'hub-visible', 'cs-personal', 'Visible hub problem'),
		('hub-hidden', 'hub-hidden', 'secret-personal', 'Confidential hub problem')`)
	simon, err := e.app.resolveAccess(e.ctx, simonEmail)
	if err != nil {
		t.Fatal(err)
	}
	summaryAuth := &hubAuthContext{person: simon, connID: listReply.Connections[0].Id}
	summaryCall := func(name string, args doc, denied bool) doc {
		t.Helper()
		reply, rpcErr := e.app.agentHubToolCall(e.ctx, httptest.NewRequest(http.MethodPost, "/mcp", nil),
			summaryAuth, sessionID, name, jsonBytes(args))
		if rpcErr != nil || reply.IsError != denied || len(reply.Content) != 1 {
			t.Fatalf("%s: reply=%+v rpc error=%+v, want tool error=%t", name, reply, rpcErr, denied)
		}
		if denied {
			return nil
		}
		var got doc
		if err := json.Unmarshal([]byte(reply.Content[0].Text), &got); err != nil {
			t.Fatalf("%s: invalid summary JSON: %v", name, err)
		}
		return got
	}
	end := time.Now().UTC().Truncate(time.Hour)
	personHeaders := e.ownerHeaders()
	personHeaders["X-Fleet-Person"] = simonEmail
	for _, call := range []struct {
		name      string
		hub, own  doc
		shapeOnly bool
	}{
		{"home_view", doc{"projectId": "alpha"}, doc{"projectIds": []string{"alpha"}}, false},
		{"problems_list", doc{}, doc{"projectId": "cs-personal"}, false},
		{"problem_get", doc{"id": "hub-visible"}, doc{"id": "hub-visible"}, false},
		{"work_stalls_view", doc{}, doc{"projectIds": []string{"cs-personal"}}, false},
		{"analytics_live_indices", doc{}, doc{"projectId": "cs-personal", "triad": true}, false},
		{"analytics_work_report", doc{"to": end.Format(time.RFC3339)}, doc{"to": end.Format(time.RFC3339)}, true},
		{"balance_summary", doc{}, doc{}, true},
		{"delivery_status", doc{}, doc{"projectIds": []string{"cs-personal"}}, false},
	} {
		if call.hub["projectId"] == nil {
			call.hub["projectId"] = "cs-personal"
		}
		readStarted := float64(nowMs())
		got := summaryCall(call.name, call.hub, false)
		if call.name == "analytics_live_indices" {
			var live contract.AnalyticsLiveIndicesReply
			if err := json.Unmarshal(jsonBytes(got), &live); err != nil || len(live.Flow) != 24 || live.LeadMilestones == nil || live.RecentAgentWorkAt == nil || live.RecentAgentWorkMs == nil {
				t.Fatalf("default live indices must return a complete day including the time-to-result fields, got %d hours, decode error %v",
					len(live.Flow), err)
			}
			call.own["window"] = doc{"from": live.From, "to": live.To}
		}
		var own doc
		e.opInto(t, call.name, call.own, personHeaders, &own)
		if call.shapeOnly {
			if len(got) != len(own) {
				t.Fatalf("%s: hub keys differ from the person's read", call.name)
			}
			for key := range own {
				if _, ok := got[key]; !ok {
					t.Errorf("%s: hub lacks reply key %s", call.name, key)
				}
			}
			if call.name == "analytics_work_report" {
				var report contract.AnalyticsWorkReportReply
				if err := json.Unmarshal(jsonBytes(got), &report); err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(report.Waste.QuestionChurn.ByKind, func(row contract.WorkReportQuestionKind) bool {
					return row.Kind == "agent_question" && row.OpenNow == 1
				}) {
					t.Errorf("work report must count only the addressed question in the selected project, got %+v", report.Waste.QuestionChurn.ByKind)
				}
			}
		} else {
			for key, value := range got {
				if call.name == "analytics_live_indices" && key == "recentAgentWorkAt" {
					hubAt, hubOK := value.(float64)
					personAt, personOK := own[key].(float64)
					if !hubOK || !personOK || hubAt < readStarted || personAt < hubAt || personAt > float64(nowMs()) {
						t.Errorf("recent agent work should be timestamped during each read: hub %v, own %v", value, own[key])
					}
					continue
				}
				if !reflect.DeepEqual(value, own[key]) {
					t.Errorf("%s.%s differs: hub %v, own %v", call.name, key, value, own[key])
				}
			}
		}
	}
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, session_id, addressed_to, asked_at)
		VALUES ('hub-home-secret', 'secret', 'open', 'Confidential key request', 'cs-personal', $1, $2, '2000-01-01T00:00:00Z')`,
		secretSess.SessionID, simonEmail)
	home := summaryCall("home_view", doc{"projectId": "cs-personal"}, false)
	var scopedHome contract.HomeViewReply
	if err := json.Unmarshal(jsonBytes(home), &scopedHome); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jsonBytes(home)), "Confidential") || !slices.ContainsFunc(scopedHome.Sessions, func(session contract.SessionRow) bool {
		return session.Id == secretSess.SessionID && session.OpenQuestions == 1 && session.Executions == 0 &&
			session.WaitingSince != nil && !strings.HasPrefix(*session.WaitingSince, "2000-01-01")
	}) || scopedHome.Problems == nil || scopedHome.Problems.Open != 1 {
		t.Fatal("Home exposed prior-project data or included a key request in the session summary")
	}
	summaryCall("home_view", doc{"projectId": "ungranted"}, true)
	summaryCall("problems_list", doc{"projectId": "secret-personal"}, true)
	summaryCall("problem_get", doc{"projectId": "cs-personal", "id": "hub-hidden"}, true)
	summaryCall("daily_summary_view", doc{"projectId": "cs-personal"}, true)
	var recorded int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE kind='tool_run'
		AND directed_by=$1 AND project_id='cs-personal' AND data->>'tool'='analytics_live_indices'`, simonEmail).Scan(&recorded); err != nil || recorded != 1 {
		t.Fatalf("expected one attributed live indices tool_run, got %d, query error %v", recorded, err)
	}
	// The owner shares the same boundary even though a native call has full roster authority.
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, addressed_to, options, data) VALUES
		('hub-owner-visible', 'operator_decision', 'open', 'Visible owner action', 'cs-personal', $1, $2, '{"ownerActionReason":"Promotion"}'),
		('hub-owner-hidden', 'operator_decision', 'open', 'Confidential owner action', 'secret-personal', $1, $2, '{"ownerActionReason":"Promotion"}'),
		('hub-owner-secret', 'secret', 'open', 'Confidential key request', 'cs-personal', $1, '{}'::jsonb, '{}'::jsonb)`,
		testOwnerEmail, jsonBytes(doc{"ownerAction": doc{"kind": "promote_visual_impact", "visualImpact": "visual"}}))
	ownerRead, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest(http.MethodPost, "/mcp", nil),
		&hubAuthContext{person: owner}, "daily_summary_view", json.RawMessage(`{"projectId":"cs-personal"}`))
	if err != nil {
		t.Fatalf("owner daily summary: %v", err)
	}
	ownerSummary := ownerRead.result.(contract.DailySummaryViewReply)
	if len(ownerSummary.OwnerActions) != 1 || ownerSummary.OwnerActions[0].Text != "Visible owner action" {
		t.Fatalf("owner daily summary should include only the scoped owner action, got %+v", ownerSummary.OwnerActions)
	}

	// 9. Live grant update without reconnecting: remove alpha, add ungranted.
	var peopleList contract.PeopleListReply
	e.opInto(t, "people_list", map[string]any{"manage": true}, e.ownerHeaders(), &peopleList)
	var simonVer string
	for _, row := range peopleList.Roster {
		if row.Email == simonEmail {
			simonVer = row.Version
		}
	}
	e.opInto(t, "people_update", map[string]any{
		"email":       simonEmail,
		"baseVersion": simonVer,
		"name":        "Simon",
		"roles":       []string{"viewer"},
		"projects":    []string{"cs-personal", "ungranted"},
	}, e.ownerHeaders(), &addReply)

	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{"jsonrpc": "2.0", "id": 6, "method": "tools/list"})
	listText = string(raw)
	if strings.Contains(listText, `"alpha"`) || !strings.Contains(listText, `"ungranted"`) {
		t.Fatalf("tools/list did not reflect live grant change: %s", listText)
	}
	if err := json.Unmarshal(raw, &offered); err != nil {
		t.Fatal(err)
	}
	checkSummaryTools(offered.Result.Tools, []string{"cs-personal", "ungranted"}, false)
	res, raw = mcpCall(tok.AccessToken, sessionID, doc{"jsonrpc": "2.0", "id": 61, "method": "tools/call",
		"params": doc{"name": "home_view", "arguments": doc{"projectId": "cs-personal"}}})
	if res.StatusCode != 200 || !strings.Contains(string(raw), "Visible hub problem") {
		t.Fatalf("viewer home_view: status=%d reply=%s", res.StatusCode, raw)
	}
	res, raw = mcpCall(tok.AccessToken, sessionID, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "project_detail", "arguments": map[string]any{"projectId": "alpha"}},
	})
	if !strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("removed project alpha should be refused: %s", string(raw))
	}

	// 10. Refresh token rotation.
	resp, err = client.PostForm(e.server.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tok.RefreshToken},
		"client_id":     {reg.ClientID},
	})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	var rotated oauthTokenReply
	_ = json.NewDecoder(resp.Body).Decode(&rotated)
	resp.Body.Close()
	if resp.StatusCode != 200 || rotated.AccessToken == "" || rotated.RefreshToken == "" || rotated.RefreshToken == tok.RefreshToken {
		t.Fatalf("refresh rotation failed (%d): %+v", resp.StatusCode, rotated)
	}

	// 11. people_update revoke -> immediate 401 on /mcp and refresh refused.
	e.opInto(t, "people_list", map[string]any{"manage": true}, e.ownerHeaders(), &peopleList)
	for _, row := range peopleList.Roster {
		if row.Email == simonEmail {
			simonVer = row.Version
		}
	}
	e.opInto(t, "people_update", map[string]any{
		"email":       simonEmail,
		"baseVersion": simonVer,
		"revoke":      true,
	}, e.ownerHeaders(), &addReply)

	res, _ = mcpCall(rotated.AccessToken, sessionID, map[string]any{"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": doc{"name": "task_create", "arguments": doc{"projectId": "cs-personal", "title": "Revoked write"}},
	})
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after people_update revoke, /mcp returned %d, want 401", res.StatusCode)
	}
	resp, _ = client.PostForm(e.server.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rotated.RefreshToken},
		"client_id":     {reg.ClientID},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("after people_update revoke, refresh returned %d, want 400", resp.StatusCode)
	}

	// 12. DB concurrency cap check (2 allowed, 3rd refused).
	h := e.app.hub()
	if !h.acquireDB("c1") || !h.acquireDB("c1") {
		t.Fatalf("first 2 DB slots should be acquired")
	}
	if h.acquireDB("c1") {
		t.Fatalf("3rd concurrent DB call should be refused")
	}
	h.releaseDB("c1")
	if !h.acquireDB("c1") {
		t.Fatalf("slot should be available after release")
	}
	h.releaseDB("c1")
	h.releaseDB("c1")

	// 13. Failed attribution persistence must fail the JSON-RPC call with -32603 rather than returning an unattributed result.
	canceledCtx, cancelNow := context.WithCancel(e.ctx)
	cancelNow()
	_, rpcErr := e.app.agentHubToolCall(canceledCtx, &http.Request{}, &hubAuthContext{
		person:      &Person{Email: testOwnerEmail, Name: "Owner", Owner: true},
		connID:      "ac_canceled",
		label:       "Canceled",
		clientClaim: "test",
	}, "ms_canceled", "my_access", json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != -32603 {
		t.Fatalf("failed tool_run write should return JSON-RPC -32603, got %+v", rpcErr)
	}
}

// Requirement: refresh token reuse revokes the entire agent connection family, and agent_connection_disconnect /
// agent_connections_revoke_person immediately revoke OAuth access. Risk: stolen refresh token reuse or stuck access.
func TestAgentAccessHubDisconnectAndReuse(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	connect := func(label string) (string, oauthTokenReply) {
		t.Helper()
		redirectURI := "http://127.0.0.1:54322/cb"
		resp, err := client.Post(e.server.URL+"/oauth/register", "application/json", bytes.NewReader(jsonBytes(map[string]any{
			"client_name": "Claude Code", "redirect_uris": []string{redirectURI}, "token_endpoint_auth_method": "none",
		})))
		if err != nil {
			t.Fatalf("register: %v", err)
		}
		var reg oauthRegisterReply
		_ = json.NewDecoder(resp.Body).Decode(&reg)
		resp.Body.Close()

		verifier := "pkce-verifier-second-test-with-more-than-43-characters-987654"
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		q := url.Values{
			"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI},
			"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		}
		req, _ := http.NewRequest("GET", e.server.URL+"/oauth/authorize?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+e.browserSecret)
		req.Header.Set("X-Fleet-Person", testOwnerEmail)
		resp, _ = client.Do(req)
		htmlBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		csrf := string(regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(htmlBytes)[1])

		form := url.Values{
			"csrf": {csrf}, "response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI},
			"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "label": {label},
		}
		req, _ = http.NewRequest("POST", e.server.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+e.browserSecret)
		req.Header.Set("X-Fleet-Person", testOwnerEmail)
		resp, _ = client.Do(req)
		resp.Body.Close()
		loc, _ := url.Parse(resp.Header.Get("Location"))
		resp, _ = client.PostForm(e.server.URL+"/oauth/token", url.Values{
			"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
			"redirect_uri": {redirectURI}, "client_id": {reg.ClientID}, "code_verifier": {verifier},
		})
		var tok oauthTokenReply
		_ = json.NewDecoder(resp.Body).Decode(&tok)
		resp.Body.Close()
		return reg.ClientID, tok
	}

	// 1. Refresh reuse detection revokes the entire connection.
	cid1, tok1 := connect("Reuse test")
	resp, _ := client.PostForm(e.server.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {tok1.RefreshToken}, "client_id": {cid1},
	})
	var rot1 oauthTokenReply
	_ = json.NewDecoder(resp.Body).Decode(&rot1)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first refresh: %d", resp.StatusCode)
	}
	// Replaying old refresh token revokes the connection family.
	resp, _ = client.PostForm(e.server.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {tok1.RefreshToken}, "client_id": {cid1},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed refresh: %d, want 400", resp.StatusCode)
	}
	req, _ := http.NewRequest("POST", e.server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+rot1.AccessToken)
	resp, _ = client.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("rotated access token after reuse detection: %d, want 401", resp.StatusCode)
	}

	// 2. Project-scoped person self-revocation (agent_connection_disconnect and agent_connections_revoke_person)
	// plus DELETE /mcp session teardown.
	simonEmail := "simon-self@trial.test"
	var addReply contract.PeopleUpdateReply
	e.opInto(t, "people_update", map[string]any{
		"email": simonEmail, "baseVersion": "", "name": "Simon Self",
		"roles": []string{"operator"}, "projects": []string{"fleet"},
	}, e.ownerHeaders(), &addReply)
	simonHeaders := map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": simonEmail}

	connectAs := func(email, label string) oauthTokenReply {
		t.Helper()
		redirectURI := "http://127.0.0.1:54323/cb"
		resp, _ := client.Post(e.server.URL+"/oauth/register", "application/json", bytes.NewReader(jsonBytes(map[string]any{
			"client_name": "Claude Code", "redirect_uris": []string{redirectURI}, "token_endpoint_auth_method": "none",
		})))
		var reg oauthRegisterReply
		_ = json.NewDecoder(resp.Body).Decode(&reg)
		resp.Body.Close()
		verifier := "pkce-verifier-third-test-with-more-than-43-characters-abcdefg"
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		q := url.Values{"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
		req, _ := http.NewRequest("GET", e.server.URL+"/oauth/authorize?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+e.browserSecret)
		req.Header.Set("X-Fleet-Person", email)
		resp, _ = client.Do(req)
		htmlBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		csrf := string(regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(htmlBytes)[1])
		form := url.Values{"csrf": {csrf}, "response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "label": {label}}
		req, _ = http.NewRequest("POST", e.server.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+e.browserSecret)
		req.Header.Set("X-Fleet-Person", email)
		resp, _ = client.Do(req)
		resp.Body.Close()
		loc, _ := url.Parse(resp.Header.Get("Location"))
		resp, _ = client.PostForm(e.server.URL+"/oauth/token", url.Values{
			"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {redirectURI}, "client_id": {reg.ClientID}, "code_verifier": {verifier},
		})
		var tok oauthTokenReply
		_ = json.NewDecoder(resp.Body).Decode(&tok)
		resp.Body.Close()
		return tok
	}

	tok2 := connectAs(simonEmail, "Disconnect one")
	tok3 := connectAs(simonEmail, "Revoke all")

	// Initialize session on tok2, then DELETE /mcp and confirm session is gone.
	initReq, _ := http.NewRequest("POST", e.server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))
	initReq.Header.Set("Authorization", "Bearer "+tok2.AccessToken)
	initResp, _ := client.Do(initReq)
	sid2 := initResp.Header.Get("Mcp-Session-Id")
	initResp.Body.Close()
	delReq, _ := http.NewRequest(http.MethodDelete, e.server.URL+"/mcp", nil)
	delReq.Header.Set("Authorization", "Bearer "+tok2.AccessToken)
	delReq.Header.Set("Mcp-Session-Id", sid2)
	delResp, _ := client.Do(delReq)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /mcp: got %d, want 204", delResp.StatusCode)
	}
	afterDelReq, _ := http.NewRequest("POST", e.server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	afterDelReq.Header.Set("Authorization", "Bearer "+tok2.AccessToken)
	afterDelReq.Header.Set("Mcp-Session-Id", sid2)
	afterDelResp, _ := client.Do(afterDelReq)
	afterDelResp.Body.Close()
	if afterDelResp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /mcp after DELETE session: got %d, want 404", afterDelResp.StatusCode)
	}

	var listed contract.AgentConnectionsListReply
	e.opInto(t, "agent_connections_list", map[string]any{}, simonHeaders, &listed)
	if len(listed.Connections) != 2 {
		t.Fatalf("expected 2 active connections for simon, got %d", len(listed.Connections))
	}
	var disc contract.AgentConnectionDisconnectReply
	e.opInto(t, "agent_connection_disconnect", map[string]any{"id": listed.Connections[1].Id}, simonHeaders, &disc)
	if !disc.Revoked {
		t.Fatalf("self-disconnect failed: %+v", disc)
	}
	req, _ = http.NewRequest("POST", e.server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok2.AccessToken)
	resp, _ = client.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("disconnected token: %d, want 401", resp.StatusCode)
	}

	var revAll contract.AgentConnectionsRevokePersonReply
	e.opInto(t, "agent_connections_revoke_person", map[string]any{"email": simonEmail}, simonHeaders, &revAll)
	if revAll.Revoked != 1 {
		t.Fatalf("self-revoke person: got %d, want 1", revAll.Revoked)
	}
	req, _ = http.NewRequest("POST", e.server.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok3.AccessToken)
	resp, _ = client.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked-all token: %d, want 401", resp.StatusCode)
	}
}

// Requirement: OAuth consent page CSP form-action must allow 'self' plus the exact origin of the
// validated, registered redirect_uri so Chrome allows the 302 callback redirect after form POST.
// Risk: Chrome silently blocks the post-submit redirect to loopback or https client callbacks.
func TestAgentHubAuthorizeCSPFormAction(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	cases := []struct {
		name        string
		redirectURI string
		wantOrigin  string
	}{
		{
			name:        "loopback localhost with port",
			redirectURI: "http://localhost:54321/callback",
			wantOrigin:  "http://localhost:54321",
		},
		{
			name:        "loopback ipv4 with port",
			redirectURI: "http://127.0.0.1:54322/oauth/cb",
			wantOrigin:  "http://127.0.0.1:54322",
		},
		{
			name:        "https default port",
			redirectURI: "https://client.example/oauth/callback",
			wantOrigin:  "https://client.example",
		},
		{
			name:        "https explicit port",
			redirectURI: "https://client.example:8443/oauth/callback",
			wantOrigin:  "https://client.example:8443",
		},
		{
			name:        "https unicode host as punycode",
			redirectURI: "https://bücher.example/oauth/callback",
			wantOrigin:  "https://xn--bcher-kva.example",
		},
		{
			name:        "loopback ipv6 keeps self only",
			redirectURI: "http://[::1]:54323/callback",
			wantOrigin:  "",
		},
		{
			name:        "loopback ipv4-mapped ipv6 uses fallback",
			redirectURI: "http://[::ffff:127.0.0.1]:54324/callback",
			wantOrigin:  "",
		},
		{
			name:        "https shortened ipv4 uses fallback",
			redirectURI: "https://127.1/callback",
			wantOrigin:  "",
		},
	}

	// Wildcard hosts must never be accepted at registration or serialized into CSP form-action.
	if got := redirectURIOrigin("https://*.example.com/callback"); got != "" {
		t.Fatalf("redirectURIOrigin(wildcard) = %q, want empty", got)
	}
	wildResp, err := client.Post(e.server.URL+"/oauth/register", "application/json", bytes.NewReader(jsonBytes(map[string]any{
		"client_name":                "Wildcard Client",
		"redirect_uris":              []string{"https://*.example.com/callback"},
		"token_endpoint_auth_method": "none",
	})))
	if err != nil {
		t.Fatalf("wildcard DCR: %v", err)
	}
	wildResp.Body.Close()
	if wildResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wildcard DCR status = %d, want 400", wildResp.StatusCode)
	}

	uris := make([]string, 0, len(cases))
	for _, tc := range cases {
		uris = append(uris, tc.redirectURI)
	}
	resp, err := client.Post(e.server.URL+"/oauth/register", "application/json", bytes.NewReader(jsonBytes(map[string]any{
		"client_name":                "CSP Test Client",
		"redirect_uris":              uris,
		"token_endpoint_auth_method": "none",
	})))
	if err != nil {
		t.Fatalf("DCR: %v", err)
	}
	var reg oauthRegisterReply
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || reg.ClientID == "" {
		t.Fatalf("DCR failed (%d): %+v", resp.StatusCode, reg)
	}

	sum := sha256.Sum256([]byte("test-pkce-verifier-for-csp-header-check-0123456789"))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{
				"response_type":         {"code"},
				"client_id":             {reg.ClientID},
				"redirect_uri":          {tc.redirectURI},
				"code_challenge":        {challenge},
				"code_challenge_method": {"S256"},
				"state":                 {"st-csp"},
			}
			req, _ := http.NewRequest("GET", e.server.URL+"/oauth/authorize?"+q.Encode(), nil)
			req.Header.Set("Authorization", "Bearer "+e.browserSecret)
			req.Header.Set("X-Fleet-Person", testOwnerEmail)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("GET /oauth/authorize: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /oauth/authorize: got %d (%s)", resp.StatusCode, string(body))
			}
			wantCSP := "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'"
			if tc.wantOrigin != "" {
				wantCSP += " " + tc.wantOrigin
			}
			if got := resp.Header.Get("Content-Security-Policy"); got != wantCSP {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, wantCSP)
			}
			if tc.wantOrigin == "" {
				csrfMatch := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(body)
				if len(csrfMatch) != 2 {
					t.Fatalf("missing csrf token in authorize form")
				}
				form := url.Values{
					"csrf":                  {string(csrfMatch[1])},
					"response_type":         {"code"},
					"client_id":             {reg.ClientID},
					"redirect_uri":          {tc.redirectURI},
					"code_challenge":        {challenge},
					"code_challenge_method": {"S256"},
					"state":                 {"st-csp"},
					"label":                 {"IPv6 loopback"},
				}
				postReq, _ := http.NewRequest("POST", e.server.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
				postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				postReq.Header.Set("Authorization", "Bearer "+e.browserSecret)
				postReq.Header.Set("X-Fleet-Person", testOwnerEmail)
				postResp, err := client.Do(postReq)
				if err != nil {
					t.Fatalf("POST /oauth/authorize (ipv6): %v", err)
				}
				postBody, _ := io.ReadAll(postResp.Body)
				postResp.Body.Close()
				if postResp.StatusCode != http.StatusOK {
					t.Fatalf("POST /oauth/authorize (ipv6): got %d, want 200", postResp.StatusCode)
				}
				wantPrefix := `http-equiv="refresh" content="0;url=` + tc.redirectURI + `?code=fac_`
				if !strings.Contains(string(postBody), wantPrefix) || !strings.Contains(string(postBody), `state=st-csp`) {
					t.Fatalf("POST /oauth/authorize (fallback) missing meta refresh %q: %s", wantPrefix, string(postBody))
				}
			}
		})
	}
}

// Requirement: Agent hub artifact_get (T-FLT-819) returns metadata and contents (inline UTF-8 text or base64 binary,
// matching stored sha256, not truncated at the 64 KiB general reply cap), refuses artifacts over the size limit,
// refuses artifacts of non-granted projects or outsideAgents-off projects (both directly and cross-project), and
// records every call (success and refusal) as tool_run with person, agentConnectionId, mcpSessionId and clientClaim.
// Risk: outside agents cannot verify task evidence, bytes are corrupted/truncated, or cross-project artifacts leak.
func TestAgentAccessHubArtifactGet(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Local in-memory S3 store for artifact bytes.
	const host = "hub-art-host"
	e.registerHost(t, host)
	var objects sync.Map
	storeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			objects.Store(r.URL.Path, body)
		case http.MethodHead, http.MethodGet:
			v, ok := objects.Load(r.URL.Path)
			if !ok {
				http.NotFound(w, r)
				return
			}
			b := v.([]byte)
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(storeSrv.Close)
	oldSecrets, oldLocations := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{host}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = oldSecrets, oldLocations })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "hub-art-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO store (id, host_id, bucket, endpoint, state) VALUES ('hub-art-store', $1, 'fleet', $2, 'reachable')`, host, storeSrv.URL); err != nil {
		t.Fatalf("insert store: %v", err)
	}

	// Create projects: cs-ok (personal + outsideAgents=true), secret-off (personal, default off), ungranted (not granted).
	createProj := func(id, name, dataClass string, outsideAgents *bool) {
		t.Helper()
		settings := map[string]any{"id": id, "name": name, "data": dataClass, "contextFiles": []string{}}
		if outsideAgents != nil {
			settings["outsideAgents"] = *outsideAgents
		}
		var out map[string]any
		e.opInto(t, "project_create", map[string]any{
			"id": id, "requestId": "req-art-" + id,
			"content": map[string]any{"settings": settings, "contextFiles": []any{}},
		}, e.ownerHeaders(), &out)
	}
	allowTrue := true
	createProj("cs-ok", "CS OK", "personal", &allowTrue)
	createProj("secret-off", "Secret Off", "personal", nil)
	createProj("ungranted", "Ungranted", "internal", nil)

	simonEmail := "simon-art@trial.test"
	var addReply contract.PeopleUpdateReply
	e.opInto(t, "people_update", map[string]any{
		"email": simonEmail, "baseVersion": "", "name": "Simon Art",
		"roles": []string{"operator"}, "projects": []string{"cs-ok", "secret-off"},
	}, e.ownerHeaders(), &addReply)

	// Create tasks, executions, and stored artifacts in each project.
	seedArtifact := func(projectID, name, mediaType string, data []byte) (string, string, string, string) {
		t.Helper()
		var task struct {
			ID string `json:"id"`
		}
		e.opInto(t, "task_create", map[string]any{
			"projectId": projectID, "title": "Task " + name, "requestId": "req-t-" + projectID + "-" + name,
		}, e.ownerHeaders(), &task)
		execID := "exec-" + projectID + "-" + name
		if _, err := e.ownerStore.pool.Exec(e.ctx, `
			INSERT INTO execution (id, kind, state, host_id, project_id, task_id, started_at, data, observation, config_ref)
			VALUES ($1, 'agent_run', 'succeeded', $2, $3, $4, now(), '{}', 'confirmed', '{}')
		`, execID, host, projectID, task.ID); err != nil {
			t.Fatalf("insert execution: %v", err)
		}
		artID, hash, err := saveTaskObject(e.ctx, e.app, &projectID, &task.ID, "prod", execID, name, data, mediaType)
		if err != nil {
			t.Fatalf("saveTaskObject(%s): %v", name, err)
		}
		return artID, hash, task.ID, execID
	}

	// Text JSON artifact > 64 KiB (70 KiB) to verify no silent truncation at agentHubMaxReplyBytes.
	textPayload := []byte(`{"report":"` + strings.Repeat("evidence-line-0123456789\n", 2800) + `"}`)
	textArtID, textHash, textTaskID, textExecID := seedArtifact("cs-ok", "report.json", "application/json", textPayload)

	// Binary PNG artifact (non-UTF-8 bytes).
	binPayload := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xff, 0xfe, 0x00, 0x01, 0x80, 0x90}
	binArtID, binHash, _, _ := seedArtifact("cs-ok", "shot.png", "image/png", binPayload)

	// Valid UTF-8 text/plain artifact containing an embedded NUL byte (must fall back to base64 so JSON serialization preserves bytes).
	nulTextPayload := []byte("line1\x00line2")
	nulTextArtID, nulTextHash, _, _ := seedArtifact("cs-ok", "nul.txt", "text/plain", nulTextPayload)

	// Oversized artifact (> agentHubMaxArtifactBytes).
	bigPayload := bytes.Repeat([]byte("A"), agentHubMaxArtifactBytes+1)
	bigArtID, _, _, _ := seedArtifact("cs-ok", "too-big.txt", "text/plain", bigPayload)

	// Disallowed projects' artifacts.
	secretArtID, _, _, _ := seedArtifact("secret-off", "secret.txt", "text/plain", []byte("secret-off-bytes"))
	ungrantedArtID, _, _, _ := seedArtifact("ungranted", "ungranted.txt", "text/plain", []byte("ungranted-bytes"))

	// Look up R-code for textArtID.
	var textArtCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM artifact WHERE id = $1`, textArtID).Scan(&textArtCode); err != nil || textArtCode == "" {
		t.Fatalf("artifact code lookup: code=%q err=%v", textArtCode, err)
	}

	// OAuth connect as Simon.
	redirectURI := "http://127.0.0.1:54329/cb"
	resp, err := client.Post(e.server.URL+"/oauth/register", "application/json", bytes.NewReader(jsonBytes(map[string]any{
		"client_name": "Claude Code", "redirect_uris": []string{redirectURI}, "token_endpoint_auth_method": "none",
	})))
	if err != nil {
		t.Fatalf("DCR: %v", err)
	}
	var reg oauthRegisterReply
	_ = json.NewDecoder(resp.Body).Decode(&reg)
	resp.Body.Close()

	verifier := "pkce-verifier-artifact-test-with-more-than-43-characters-123456"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	q := url.Values{"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	req, _ := http.NewRequest("GET", e.server.URL+"/oauth/authorize?"+q.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+e.browserSecret)
	req.Header.Set("X-Fleet-Person", simonEmail)
	resp, _ = client.Do(req)
	htmlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf := string(regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindSubmatch(htmlBytes)[1])

	form := url.Values{"csrf": {csrf}, "response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirectURI}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "label": {"Simon CC"}}
	req, _ = http.NewRequest("POST", e.server.URL+"/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+e.browserSecret)
	req.Header.Set("X-Fleet-Person", simonEmail)
	resp, _ = client.Do(req)
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	resp, _ = client.PostForm(e.server.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {redirectURI}, "client_id": {reg.ClientID}, "code_verifier": {verifier},
	})
	var tok oauthTokenReply
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()

	mcpCall := func(sessionID string, payload any) (*http.Response, []byte) {
		t.Helper()
		rawBody, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal /mcp payload: %v", err)
		}
		r, _ := http.NewRequest("POST", e.server.URL+"/mcp", bytes.NewReader(rawBody))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		if sessionID != "" {
			r.Header.Set("Mcp-Session-Id", sessionID)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, b
	}

	// Initialize MCP session.
	res, _ := mcpCall("", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": "claude-code", "version": "2.2.0"}},
	})
	sessionID := res.Header.Get("Mcp-Session-Id")
	if res.StatusCode != 200 || sessionID == "" {
		t.Fatalf("initialize failed: status=%d session=%q", res.StatusCode, sessionID)
	}

	// tools/list advertises artifact_get.
	res, raw := mcpCall(sessionID, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if res.StatusCode != 200 || !strings.Contains(string(raw), `"artifact_get"`) {
		t.Fatalf("tools/list missing artifact_get: %s", string(raw))
	}

	callArtifact := func(id int, projectID, artifactID string) (hubCallResult, []byte) {
		t.Helper()
		r, b := mcpCall(sessionID, map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": "artifact_get", "arguments": map[string]any{"projectId": projectID, "artifactId": artifactID}},
		})
		if r.StatusCode != 200 {
			t.Fatalf("artifact_get(%s, %s) HTTP %d: %s", projectID, artifactID, r.StatusCode, string(b))
		}
		var env struct {
			Result hubCallResult `json:"result"`
			Error  *hubRPCError  `json:"error"`
		}
		if err := json.Unmarshal(b, &env); err != nil || env.Error != nil {
			t.Fatalf("artifact_get(%s, %s) RPC error: err=%v rpc=%+v body=%s", projectID, artifactID, err, env.Error, string(b))
		}
		return env.Result, b
	}

	// 1. Text artifact (> 64 KiB) by UUID: inline UTF-8, metadata present, sha256 matches exact bytes.
	gotText, _ := callArtifact(3, "cs-ok", textArtID)
	if gotText.IsError || len(gotText.Content) != 1 {
		t.Fatalf("text artifact_get failed: %+v", gotText)
	}
	var textReply hubArtifactGetReply
	if err := json.Unmarshal([]byte(gotText.Content[0].Text), &textReply); err != nil {
		t.Fatalf("decode text artifact reply: %v", err)
	}
	if textReply.ID != textArtID || textReply.ProjectID != "cs-ok" || textReply.Name != "report.json" ||
		textReply.MediaType != "application/json" || textReply.Size != int64(len(textPayload)) ||
		textReply.Sha256 != textHash || deref(textReply.TaskID) != textTaskID ||
		deref(textReply.ExecutionID) != textExecID || deref(textReply.Code) != textArtCode ||
		textReply.TaskCode == nil || textReply.Encoding != "utf-8" {
		t.Fatalf("unexpected text artifact metadata: %+v", textReply)
	}
	if gotHash := sha256hex([]byte(textReply.Content)); gotHash != textHash {
		t.Fatalf("text artifact sha256 mismatch: got %s, want %s", gotHash, textHash)
	}

	// 2. Lookup by R-code returns the same artifact and exact bytes.
	gotByCode, _ := callArtifact(4, "cs-ok", textArtCode)
	if gotByCode.IsError || len(gotByCode.Content) != 1 {
		t.Fatalf("R-code artifact_get failed: %+v", gotByCode)
	}
	var codeReply hubArtifactGetReply
	if err := json.Unmarshal([]byte(gotByCode.Content[0].Text), &codeReply); err != nil {
		t.Fatalf("decode R-code artifact reply: %v", err)
	}
	if codeReply.ID != textArtID || sha256hex([]byte(codeReply.Content)) != textHash {
		t.Fatalf("R-code artifact mismatch: id=%s sha256=%s", codeReply.ID, sha256hex([]byte(codeReply.Content)))
	}

	// 3. Binary artifact: base64 encoding, decoded sha256 equals stored sha256.
	gotBin, _ := callArtifact(5, "cs-ok", binArtID)
	if gotBin.IsError || len(gotBin.Content) != 1 {
		t.Fatalf("binary artifact_get failed: %+v", gotBin)
	}
	var binReply hubArtifactGetReply
	if err := json.Unmarshal([]byte(gotBin.Content[0].Text), &binReply); err != nil {
		t.Fatalf("decode binary artifact reply: %v", err)
	}
	if binReply.Encoding != "base64" || binReply.Sha256 != binHash {
		t.Fatalf("unexpected binary artifact reply: encoding=%s sha256=%s", binReply.Encoding, binReply.Sha256)
	}
	decoded, err := base64.StdEncoding.DecodeString(binReply.Content)
	if err != nil || sha256hex(decoded) != binHash {
		t.Fatalf("binary decode/sha256 mismatch: err=%v got=%s want=%s", err, sha256hex(decoded), binHash)
	}

	// 3b. Valid UTF-8 text/plain containing NUL: falls back to base64 and preserves exact bytes.
	gotNulText, _ := callArtifact(55, "cs-ok", nulTextArtID)
	if gotNulText.IsError || len(gotNulText.Content) != 1 {
		t.Fatalf("NUL text artifact_get failed: %+v", gotNulText)
	}
	var nulTextReply hubArtifactGetReply
	if err := json.Unmarshal([]byte(gotNulText.Content[0].Text), &nulTextReply); err != nil {
		t.Fatalf("decode NUL text artifact reply: %v", err)
	}
	if nulTextReply.Encoding != "base64" || nulTextReply.Sha256 != nulTextHash {
		t.Fatalf("unexpected NUL text artifact reply: encoding=%s sha256=%s", nulTextReply.Encoding, nulTextReply.Sha256)
	}
	nulDecoded, err := base64.StdEncoding.DecodeString(nulTextReply.Content)
	if err != nil || !bytes.Equal(nulDecoded, nulTextPayload) || sha256hex(nulDecoded) != nulTextHash {
		t.Fatalf("NUL text decode/sha256 mismatch: err=%v got=%x want=%x", err, nulDecoded, nulTextPayload)
	}

	// 4. Oversized artifact (> 1 MiB) is refused with a clear size limit error.
	gotBig, _ := callArtifact(6, "cs-ok", bigArtID)
	if !gotBig.IsError || len(gotBig.Content) != 1 || !strings.Contains(gotBig.Content[0].Text, "exceeding") {
		t.Fatalf("oversized artifact should be refused: %+v", gotBig)
	}

	// 5. Non-granted, nonexistent, malformed (including a NUL collision with cs-ok), and outsideAgents-off projects are refused.
	malformedProj := "cs-\x00ok"
	for i, tc := range []struct{ proj, art string }{
		{"ungranted", ungrantedArtID},
		{"no-such-project", ungrantedArtID},
		{malformedProj, ungrantedArtID},
		{"secret-off", secretArtID},
		{"cs-ok", ungrantedArtID},
		{"cs-ok", secretArtID},
	} {
		denied, _ := callArtifact(10+i, tc.proj, tc.art)
		if !denied.IsError {
			t.Fatalf("artifact_get(%q, %s) should be refused: %+v", tc.proj, tc.art, denied)
		}
		if len(denied.Content) > 0 && (strings.Contains(denied.Content[0].Text, "secret-off-bytes") || strings.Contains(denied.Content[0].Text, "ungranted-bytes")) {
			t.Fatalf("refused artifact_get leaked content: %+v", denied)
		}
	}

	// 6. Every call (success and refusal) is recorded as tool_run with person, agentConnectionId, mcpSessionId, clientClaim and project.
	var listReply contract.AgentConnectionsListReply
	e.opInto(t, "agent_connections_list", map[string]any{"email": simonEmail, "includeRecentCalls": true}, e.ownerHeaders(), &listReply)
	if len(listReply.Connections) != 1 {
		t.Fatalf("expected 1 connection, got %d", len(listReply.Connections))
	}
	connID := listReply.Connections[0].Id
	var okCount, errCount int
	errByProj := map[string]int{}
	for _, c := range listReply.RecentCalls {
		if c.Tool != "artifact_get" {
			continue
		}
		if deref(c.PersonEmail) != simonEmail || c.AgentConnectionId != connID || deref(c.McpSessionId) != sessionID || deref(c.ClientClaim) != "claude-code 2.2.0" {
			t.Fatalf("artifact_get tool_run attribution mismatch: %+v", c)
		}
		if c.Outcome == string(contract.CallOutcomeOk) {
			if deref(c.ProjectId) != "cs-ok" {
				t.Fatalf("ok artifact_get tool_run project mismatch: got %q, want cs-ok", deref(c.ProjectId))
			}
			okCount++
		} else {
			errByProj[deref(c.ProjectId)]++
			errCount++
		}
	}
	if okCount != 4 || errCount != 7 || errByProj["cs-ok"] != 3 || errByProj["ungranted"] != 1 || errByProj["no-such-project"] != 1 || errByProj["(malformed)"] != 1 || errByProj["secret-off"] != 1 {
		t.Fatalf("recorded artifact_get tool_run counts: ok=%d err=%d byProj=%v, want ok=4 err=7 cs-ok=3 ungranted=1 no-such-project=1 (malformed)=1 secret-off=1", okCount, errCount, errByProj)
	}

	// Caller-visible recent calls must include Simon's cs-ok calls while treating ungranted, nonexistent and malformed project refusals identically (all hidden).
	simonHeaders := map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": simonEmail}
	var simonList contract.AgentConnectionsListReply
	e.opInto(t, "agent_connections_list", map[string]any{"includeRecentCalls": true}, simonHeaders, &simonList)
	var simonCSOk int
	for _, c := range simonList.RecentCalls {
		if c.Tool != "artifact_get" {
			continue
		}
		if deref(c.ProjectId) == "cs-ok" {
			simonCSOk++
		}
		if deref(c.ProjectId) == "ungranted" || deref(c.ProjectId) == "no-such-project" || deref(c.ProjectId) == "(malformed)" || c.ProjectId == nil {
			t.Fatalf("caller-visible recent calls disclosed ungranted, nonexistent or malformed project refusal: %+v", c)
		}
	}
	if simonCSOk != 7 {
		t.Fatalf("caller-visible cs-ok artifact_get count = %d, want 7", simonCSOk)
	}
}

// Exercise the real MCP and browser dispatcher with an already-established OAuth fixture.
func TestAgentAccessHubFleetActions(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.app.agentHubOrigin = "https://mcp.fleet.example"
	const project = "fleet"
	const other = "hello-world"
	const person = "outside-operator@trial.test"
	const token = "invented-outside-operator-token"
	const connection = "test-outside-connection"
	e.opInto(t, "project_create", doc{"id": project, "requestId": "hub-action-project",
		"content": doc{"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{}}, "contextFiles": []doc{}}},
		e.ownerHeaders(), &doc{})
	var roster contract.PeopleUpdateReply
	setRole := func(role string) {
		t.Helper()
		version := ""
		if roster.Email != "" {
			var people contract.PeopleListReply
			e.opInto(t, "people_list", doc{"manage": true}, e.ownerHeaders(), &people)
			for _, row := range people.Roster {
				if row.Email == person {
					version = row.Version
					break
				}
			}
		}
		e.opInto(t, "people_update", doc{"email": person, "name": "Outside operator", "roles": []string{role},
			"projects": []string{project}, "baseVersion": version}, e.ownerHeaders(), &roster)
	}
	setRole("operator")
	lifecycleSQL(t, e, `INSERT INTO oauth_client (client_id, client_name, redirect_uris)
		VALUES ('test-client', 'Test client', ARRAY['http://127.0.0.1/callback'])`)
	lifecycleSQL(t, e, `INSERT INTO agent_connection (id, person_email, label, client_id, client_claim, run_token_id)
		VALUES ($1, $2, 'Test', 'test-client', 'test client 1', 'invented-run-token')`, connection, person)
	lifecycleSQL(t, e, `INSERT INTO oauth_token (id, sha256, kind, agent_connection_id, client_id, person_email, expires_at)
		VALUES ('test-access', $1, 'access', $2, 'test-client', $3, now() + interval '1 hour')`, secretHash(token), connection, person)
	session := e.app.hub().createSession(connection)
	headers := map[string]string{"Authorization": "Bearer " + token, "Mcp-Session-Id": session}
	list := func() []doc {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/mcp", doc{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, headers)
		var listed struct{ Tools []doc }
		jsonRoundTrip(reply["result"], &listed)
		if code != 200 || listed.Tools == nil {
			t.Fatalf("tools/list: %d %v", code, reply)
		}
		return listed.Tools
	}
	call := func(name string, args doc, wantError bool) string {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/mcp", doc{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": doc{"name": name, "arguments": args}}, headers)
		var result hubCallResult
		jsonRoundTrip(reply["result"], &result)
		if code != 200 || len(result.Content) != 1 || result.IsError != wantError {
			t.Fatalf("%s: %d %v", name, code, reply)
		}
		return result.Content[0].Text
	}
	checkList := func(viewer bool) {
		t.Helper()
		found := map[string]bool{}
		for _, tool := range list() {
			name, _ := tool["name"].(string)
			op, registered := contract.Operations[name]
			if registered && (op.Agent == "no" || op.Auth == "owner" || op.Auth == "system" || viewer && !op.Read) || viewer && name == "sql_execute" {
				t.Fatalf("unexpected tool %s for viewer=%v", name, viewer)
			}
			if _, ok := hubFleetOperation(name); ok {
				schema := jsonBytes(tool["inputSchema"])
				props := recOf(recOf(json.RawMessage(schema))["properties"])
				var projectProp hubSchemaProp
				if err := json.Unmarshal(props["projectId"], &projectProp); err != nil || !slices.Equal(projectProp.Enum, []string{project}) {
					t.Fatalf("%s project choices: %s", name, schema)
				}
				found[name] = true
			}
		}
		for _, name := range hubFleetOps {
			if want := !viewer || contract.Operations[name].Read; found[name] != want {
				t.Fatalf("tool %s present=%v, want %v", name, found[name], want)
			}
		}
	}
	checkList(false)
	create := doc{"projectId": project, "title": "Outside task", "held": false, "requestId": "outside-task",
		"completionRequirements": doc{"visualImpact": "nonvisual"}}
	var task contract.TaskDetail
	if err := json.Unmarshal([]byte(call("task_create", create, false)), &task); err != nil || task.Id == "" || task.HeldBy == nil || deref(task.CreatedBy) != person {
		t.Fatalf("held task with person actor: %+v, %v", task, err)
	}
	call("task_create", doc{"projectId": other, "title": "Ungrantable"}, true)
	call("task_accept", doc{"projectId": project, "taskId": task.Id}, true)
	call("people_set", doc{}, true)
	call("person_groups", doc{}, true)

	func() {
		// The task-action cases share this connection. Reset its test bucket
		// before and after exercising the group actions.
		resetRate := func() {
			hub := e.app.hub()
			hub.mu.Lock()
			delete(hub.buckets, connection)
			hub.mu.Unlock()
		}
		resetRate()
		defer resetRate()
		setRole("architect")
		defer setRole("operator")
		listed := list()
		for _, name := range []string{"person_groups", "person_group_change", "project_person_groups", "project_person_groups_change"} {
			i := slices.IndexFunc(listed, func(tool doc) bool { return tool["name"] == name })
			if i < 0 {
				t.Fatalf("tools/list omitted %s", name)
			}
			if strings.HasPrefix(name, "project_") {
				props := recOf(recOf(json.RawMessage(jsonBytes(listed[i]["inputSchema"])))["properties"])
				var prop hubSchemaProp
				if err := json.Unmarshal(props["projectId"], &prop); err != nil || !slices.Equal(prop.Enum, []string{project}) {
					t.Fatalf("%s project choices: %+v, %v", name, prop, err)
				}
			}
		}
		noProjects := hubFleetTools(&Person{Roles: []string{"architect"}}, nil)
		if len(noProjects) != 2 || slices.ContainsFunc(noProjects, func(tool mcpserve.Tool) bool {
			return strings.HasPrefix(tool.Name, "project_")
		}) {
			t.Fatalf("group tools without outside-enabled projects: %+v", noProjects)
		}
		var group contract.PersonGroupSummary
		if err := json.Unmarshal([]byte(call("person_group_change", doc{"action": "create", "name": "Outside architects"}, false)), &group); err != nil || group.Id == "" {
			t.Fatalf("create group: %+v, %v", group, err)
		}
		call("person_group_change", doc{"action": "rename", "group": group.Id, "name": "Fleet Architects"}, false)
		if message := call("person_group_change", doc{"action": "rename", "group": "missing", "name": "Fleet Architects"}, true); !strings.Contains(message, "Unknown person group") {
			t.Fatalf("rename of missing group returned %q", message)
		}
		call("person_group_change", doc{"action": "addMember", "group": group.Id, "email": person}, false)
		call("person_group_change", doc{"action": "addMember", "group": group.Id, "email": "outsider@trial.test"}, false)
		call("project_person_groups_change", doc{"projectId": other, "add": []string{group.Id}}, true)
		call("project_person_groups_change", doc{"projectId": project, "add": []string{group.Id}}, false)
		var groups contract.PersonGroupsReply
		if err := json.Unmarshal([]byte(call("person_groups", doc{}, false)), &groups); err != nil ||
			len(groups.Groups) != 1 || groups.Groups[0].Name != "Fleet Architects" ||
			len(groups.Groups[0].Members) != 2 || !slices.Equal(groups.Groups[0].Projects, []string{project}) {
			t.Fatalf("group readback: %+v, %v", groups, err)
		}
		var access struct{ EffectiveAccess []contract.MyAccessProject }
		if err := json.Unmarshal([]byte(call("my_access", doc{}, false)), &access); err != nil ||
			!slices.ContainsFunc(access.EffectiveAccess, func(entry contract.MyAccessProject) bool {
				return slices.ContainsFunc(entry.Membership.Groups, func(source contract.PersonGroupSummary) bool { return source.Id == group.Id })
			}) {
			t.Fatalf("member access readback: %+v, %v", access, err)
		}
		if got := call("project_person_groups", doc{"projectId": project}, false); !strings.Contains(got, group.Id) {
			t.Fatalf("project group readback: %s", got)
		}
		call("person_group_change", doc{"action": "delete", "group": group.Id}, true)

		// The same group becomes unmanageable when its membership could
		// confer access to a project outside the architect's grants.
		call("person_group_change", doc{"action": "removeMember", "group": group.Id, "email": person}, false)
		e.opInto(t, "project_person_groups_change", doc{"projectId": other, "add": []string{group.Id}}, e.ownerHeaders(), &doc{})
		call("person_group_change", doc{"action": "removeMember", "group": group.Id, "email": "outsider@trial.test"}, true)
		e.opInto(t, "project_person_groups_change", doc{"projectId": other, "remove": []string{group.Id}}, e.ownerHeaders(), &doc{})
		call("project_person_groups_change", doc{"projectId": project, "remove": []string{group.Id}}, false)
		call("person_group_change", doc{"action": "delete", "group": group.Id}, false)
		var audits int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND actor=$2 AND on_behalf_of=$3`,
			"person-group:"+group.Id, "agent-connection:"+connection, person).Scan(&audits); err != nil || audits != 8 {
			t.Fatalf("attributed group audits = %d, %v", audits, err)
		}
	}()

	var hidden contract.TaskDetail
	e.opInto(t, "task_create", doc{"projectId": other, "title": "Other project task", "held": true}, e.ownerHeaders(), &hidden)
	call("task_update", doc{"projectId": project, "taskId": hidden.Id, "action": "cancel"}, true)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, state, text, project_id, addressed_to, options)
		VALUES ('secret-question', 'secret', 'open', 'Secret request', 'fleet', $1, '{}'),
		       ('other-question', 'agent_question', 'open', 'Other question', 'hello-world', $1, '{}'),
		       ('owner-question', 'operator_decision', 'open', 'Owner choice', 'fleet', $1,
		       '{"ownerAction":{"kind":"promote_visual_impact","visualImpact":"visual"}}')`, person)
	for _, id := range []string{"secret-question", "other-question", "owner-question"} {
		call("question_answer", doc{"projectId": project, "questionId": id, "answer": "Decline"}, true)
	}
	questions := call("questions_list", doc{"projectId": project}, false)
	if strings.Contains(questions, "Secret request") || strings.Contains(questions, "Other question") || !strings.Contains(questions, "Owner choice") {
		t.Fatalf("question scope: %s", questions)
	}
	var history contract.HistoryViewReply
	if err := json.Unmarshal([]byte(call("history_view", doc{"projectId": project, "taskId": task.Id}, false)), &history); err != nil {
		t.Fatal(err)
	}
	found := slices.ContainsFunc(history.Entries, func(entry contract.HistoryEntry) bool {
		return entry.Title == "Outside agent · task_create" && deref(entry.Actor) == person &&
			deref(entry.TaskId) == task.Id && entry.Outcome == "ok" &&
			string(entry.Detail["agentConnectionId"]) == string(jsonBytes(connection)) &&
			string(entry.Detail["mcpSessionId"]) == string(jsonBytes(session)) &&
			string(entry.Detail["clientClaim"]) == `"test client 1"`
	})
	if !found {
		t.Fatalf("task History lacks attributed creation: %+v", history.Entries)
	}
	setRole("viewer")
	checkList(true)
	update := doc{"projectId": project, "taskId": task.Id, "action": "cancel"}
	call("task_update", update, true)
	setRole("operator")
	call("task_update", update, false)
	var disconnected contract.AgentConnectionDisconnectReply
	e.opInto(t, "agent_connection_disconnect", doc{"id": connection}, e.ownerHeaders(), &disconnected)
	code, _ := e.callJSON(t, "POST", "/mcp", doc{"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": doc{"name": "task_create", "arguments": create}}, headers)
	if code != http.StatusUnauthorized {
		t.Fatalf("first write after disconnect returned %d, want 401", code)
	}
}
