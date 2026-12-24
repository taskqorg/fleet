package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// site_call (docs/designs/fleet-project-access.md#outside-agent-site-operations): only the coordinator's token reaches it;
// an unknown, owner-only or ungranted operation is refused before any operation request; the site gets the person and the
// level; the spool holds no params, replies or credential.
func siteOperations(t *testing.T) {
	const key = "invented-site-api-key"
	const connectionName = "cs-site"
	const actor = "simon@trial.test"
	const coordinatorToken = "coordinator-site-token"
	var operations atomic.Int64
	var seen struct{ actor, callID, query, body, path, level, run string }
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Accept") != "application/json" {
			t.Error("site request lacked the connection's credential or the JSON Accept")
		}
		if r.URL.Path == "/api/admin/catalog" {
			io.WriteString(w, `{"operations":[
				{"name":"trafficGa4","method":"GET","path":"/api/admin/traffic/{site}","access":"read","ownerOnly":false},
				{"name":"socialUpdate","method":"POST","path":"/api/admin/social/{id}","access":"write","ownerOnly":false},
				{"name":"usersDelete","method":"DELETE","path":"/api/admin/users","access":"write","ownerOnly":true},
				{"name":"postsPurge","method":"DELETE","path":"/api/admin/social/posts","access":"read","ownerOnly":false}]}`)
			return
		}
		operations.Add(1)
		data, _ := io.ReadAll(r.Body)
		seen.actor, seen.callID = r.Header.Get("X-Fleet-Actor"), r.Header.Get("X-Fleet-Call-Id")
		seen.query, seen.body, seen.path, seen.level = r.URL.RawQuery, string(data), r.Method+" "+r.URL.Path, r.Header.Get("X-Fleet-Grant-Level")
		seen.run = r.Header.Get("X-Fleet-Run")
		io.WriteString(w, `{"ok":true,"secretReply":"reply-body-not-recorded"}`)
	}))
	t.Cleanup(upstream.Close)
	f := &fixture{t: t, dir: t.TempDir()}
	c := &config{Snapshot: filepath.Join(f.dir, "snapshot.json"), KeysDir: filepath.Join(f.dir, "keys"),
		StateDir: filepath.Join(f.dir, "state"), requestTimeout: 3 * time.Second}
	if err := os.MkdirAll(filepath.Join(c.KeysDir, connectionName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.KeysDir, connectionName, fp(key)), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := contract.ProjectHTTPConfig{BaseUrl: upstream.URL, Auth: "bearer", Allow: []contract.ProjectHTTPRule{
		{Method: "GET", Path: "/api/admin/**"}, {Method: "POST", Path: "/api/admin/**"}, {Method: "DELETE", Path: "/api/admin/**"},
	}}
	s := contract.GatewaySnapshot{Schema: 2, GeneratedMs: 1,
		Providers: map[string]provider{contract.ProjectHTTPProvider: {
			BaseUrl: "https://project-http.invalid", Transport: new(contract.GatewayTransportHttp),
			Tools: map[string]tool{
				"http_request": {Path: "/", Unit: "calls"},
				"site_call":    {Path: "/api/admin/catalog", Unit: "calls", CoordinatorRequires: new("http_request"), ServiceActor: new("coordinator")},
			},
		}},
		Connections: map[string]connection{connectionName: {
			Provider: contract.ProjectHTTPProvider, Intake: "all", Tools: []string{"http_request"}, Http: &cfg,
			Keys: []contract.GatewayKey{{Id: fp(key), State: "active"}},
		}},
		Tokens: []contract.GatewayRunToken{
			{Sha256: sha(coordinatorToken), ExecutionId: "cs-site-read:x", ProjectId: "cs", SystemActor: new("coordinator"), Connections: []string{connectionName}},
			{Sha256: sha(testToken), ExecutionId: "exec-run", ProjectId: "cs", DirectedBy: actor, Connections: []string{connectionName}},
			{Sha256: sha("hub-token"), ExecutionId: "personal:x", ProjectId: "cs", DirectedBy: actor, AgentHub: new(true), Connections: []string{connectionName}},
		},
	}
	f.write(s)
	g, err := newGateway(c)
	if err != nil {
		t.Fatal(err)
	}
	g.client.Transport = upstream.Client().Transport
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	addr, _ := url.Parse(server.URL)
	f.address = addr.Host
	call := func(token, nonce, args string) contract.CallLine {
		t.Helper()
		target := contract.GatewayTarget{URL: server.URL, Token: token, Header: map[string]string{}}
		if nonce != "" {
			target.Header[contract.GatewayWriteNonceHeader] = nonce
		}
		return contract.GatewayCall(t.Context(), target, connectionName, "site_call", []byte(args))
	}
	refused := func(line contract.CallLine, status int64, code string) {
		t.Helper()
		if line.Status != status || deref(line.ErrorCode) != code {
			t.Fatalf("refusal = %d %s %s, want %d %s", line.Status, deref(line.ErrorCode), line.Output, status, code)
		}
	}

	// A Fleet run's own token never reaches site_call, even with the connection granted.
	refused(call(testToken, "", `{"operation":"trafficGa4","actor":"`+actor+`","level":"read"}`), 404, "unknown-tool")
	refused(call(coordinatorToken, "", `{"operation":"siteDrop","actor":"`+actor+`","level":"write"}`), 403, "site-operation-unknown")
	refused(call(coordinatorToken, "", `{"operation":"usersDelete","actor":"`+actor+`","level":"write"}`), 403, "site-operation-owner-only")
	// A write operation on a read grant, and a catalog entry marked read with a writing method, never send the operation.
	refused(call(coordinatorToken, "", `{"operation":"socialUpdate","actor":"`+actor+`","level":"read","params":{"id":"7"}}`), 403, "site-operation-not-granted")
	refused(call(coordinatorToken, "", `{"operation":"postsPurge","actor":"`+actor+`","level":"read"}`), 502, "site-catalog-invalid")
	refused(call(coordinatorToken, "", `{"operation":"postsPurge","actor":"`+actor+`","level":"write"}`), 502, "site-catalog-invalid")
	refused(call(coordinatorToken, "", `{"operation":"trafficGa4","actor":"`+actor+`","level":"read","url":"https://other.test"}`), 400, "bad-request")
	refused(call(coordinatorToken, "", `{"operation":"trafficGa4","actor":"`+actor+`","level":"read","params":{"site":"../x"}}`), 400, "bad-request")
	refused(call(coordinatorToken, "", `{"operation":"trafficGa4","actor":"`+actor+`","level":"read","run":"x; actor: other@trial.test"}`), 400, "bad-request")
	if operations.Load() != 0 {
		t.Fatal("a refused site_call reached an operation route")
	}

	const nonce = "0123456789abcdef0123456789abcdef"
	line := call(coordinatorToken, nonce, `{"operation":"trafficGa4","actor":"`+actor+`","level":"read","params":{"site":"cyprus","from":"2026-12-01","note":"param-not-recorded"}}`)
	if line.Outcome != contract.CallOutcomeOk || !strings.Contains(string(line.Output), `"ok":true`) {
		t.Fatalf("read operation: %+v", line)
	}
	wantID := contract.GatewayWriteCallID(coordinatorToken, nonce)
	if seen.actor != actor || seen.callID != wantID || line.CallId != wantID || seen.path != "GET /api/admin/traffic/cyprus" ||
		seen.query != "from=2026-12-01&note=param-not-recorded" || seen.level != "read" || seen.run != "" {
		t.Fatalf("site request headers or route: %+v, call %s", seen, line.CallId)
	}
	line = call(coordinatorToken, nonce[1:]+"0", `{"operation":"socialUpdate","actor":"`+actor+`","level":"write","run":"exec-run","params":{"id":"pathmark7731","caption":"param-not-recorded"}}`)
	if line.Outcome != contract.CallOutcomeOk || seen.path != "POST /api/admin/social/pathmark7731" || seen.body != `{"caption":"param-not-recorded"}` || seen.level != "write" || seen.run != "exec-run" {
		t.Fatalf("write operation: %+v, %+v", line, seen)
	}
	lines, spool := f.spool()
	last := lines[len(lines)-1]
	if last["callId"] != line.CallId || last["tool"] != "site_call" ||
		last["detail"] != "operation: socialUpdate; POST /api/admin/social/{id}; run: exec-run; actor: "+actor {
		t.Fatalf("site_call audit: %+v", last)
	}
	if strings.Contains(spool, "param-not-recorded") || strings.Contains(spool, "pathmark") || strings.Contains(spool, "reply-body-not-recorded") || strings.Contains(spool, key) {
		t.Fatal("the spool recorded a param, a reply body or the credential")
	}

	// The hub names its calls' ids on every tool; a run's own token never does, or it could hide a second call.
	for token, named := range map[string]bool{"hub-token": true, testToken: false} {
		line := contract.GatewayCall(t.Context(), contract.GatewayTarget{URL: server.URL, Token: token, Header: map[string]string{contract.GatewayWriteNonceHeader: nonce}},
			connectionName, "http_request", []byte(`{"method":"GET","path":"/private"}`))
		if line.CallId == "" || (line.CallId == contract.GatewayWriteCallID(token, nonce)) != named {
			t.Fatalf("%s: call id %q, named by the caller: want %v", token, line.CallId, named)
		}
	}

	// The connection's policy still governs every route.
	cfg.Allow = []contract.ProjectHTTPRule{{Method: "GET", Path: "/api/admin/catalog"}}
	f.write(s)
	g.refresh(true)
	refused(call(coordinatorToken, nonce, `{"operation":"trafficGa4","actor":"`+actor+`","level":"read","params":{"site":"cyprus"}}`), 403, "http-route-not-granted")
	if operations.Load() != 2 {
		t.Fatalf("operation requests = %d, want 2", operations.Load())
	}

	// A credential header that site_call also sets is refused before any request, so neither value replaces the other.
	cfg.Allow = []contract.ProjectHTTPRule{{Method: "GET", Path: "/api/admin/**"}}
	cfg.Auth, cfg.Header = "header", new("x-fleet-grant-level")
	f.write(s)
	g.refresh(true)
	refused(call(coordinatorToken, "", `{"operation":"trafficGa4","actor":"`+actor+`","level":"read","params":{"site":"cyprus"}}`), 503, "http-policy-unavailable")
	if operations.Load() != 2 {
		t.Fatal("a colliding credential header still sent a request")
	}
}
