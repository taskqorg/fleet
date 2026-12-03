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

// Exercise the real JSON request and spool with a TLS upstream. A refused call
// must not reach the upstream, and every answer must already have an audit row.
func TestProjectHTTPGateway(t *testing.T) {
	const key = "invented-project-api-key"
	const previousKey = "123456789012" // invented numeric key to exercise Retry-After redaction
	const connectionName = "reports-http"
	const unrelatedName = "inventory-http"
	const unrelatedKey = "invented-other-project-api-key"
	var hits atomic.Int64
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/prefix/api/report":
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+key {
				t.Error("allowed GET lacked its Bearer authorization")
			}
			io.WriteString(w, `{"report":"ready","usage":{"calls":123}}`)
		case "/prefix/api/post":
			data, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || r.Header.Get("X-API-Key") != key || r.Header.Get("Authorization") != "" || string(data) != `{"count":2}` {
				t.Error("allowed POST lacked its configured header or JSON body")
			}
			w.WriteHeader(http.StatusNoContent)
		case "/prefix/api/echo":
			w.Header().Set("Retry-After", previousKey)
			w.Header().Set("X-Debug-Key", key)
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"echo":"\u003123456789012"}`)
		case "/prefix/api/unrelated":
			io.WriteString(w, `{"sample":"`+unrelatedKey+`"}`)
		case "/prefix/api/quota":
			w.WriteHeader(432)
			io.WriteString(w, `{"diagnostic":"provider-only-details"}`)
		case "/prefix/api/redirect":
			http.Redirect(w, r, "/outside", http.StatusTemporaryRedirect)
		default:
			t.Error("HTTP call escaped the configured routes")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	f := &fixture{t: t, dir: t.TempDir()}
	c := &config{Snapshot: filepath.Join(f.dir, "snapshot.json"), KeysDir: filepath.Join(f.dir, "keys"),
		StateDir: filepath.Join(f.dir, "state"), requestTimeout: 3 * time.Second}
	storeKeys := func(name string, values ...string) {
		t.Helper()
		keyDir := filepath.Join(c.KeysDir, name)
		if err := os.MkdirAll(keyDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if err := os.WriteFile(filepath.Join(keyDir, fp(value)), []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	storeKeys(connectionName, key, previousKey)
	storeKeys(unrelatedName, unrelatedKey)
	cfg := contract.ProjectHTTPConfig{BaseUrl: upstream.URL + "/prefix/", Auth: "bearer", Allow: []contract.ProjectHTTPRule{
		{Method: "GET", Path: "/api/**"}, {Method: "POST", Path: "/api/post"},
	}}
	s := contract.GatewaySnapshot{Schema: 2, GeneratedMs: 1,
		Providers: map[string]provider{contract.ProjectHTTPProvider: {
			BaseUrl: "https://project-http.invalid", Transport: new(contract.GatewayTransportHttp),
			Tools: map[string]tool{"http_request": {Path: "/", Unit: "calls"}},
		}},
		Connections: map[string]connection{connectionName: {
			Provider: contract.ProjectHTTPProvider, Intake: "all", Tools: []string{"http_request"}, Http: &cfg,
			Keys: []contract.GatewayKey{{Id: fp(key), State: "active"}, {Id: fp(previousKey), State: "draining"}},
		}, unrelatedName: {
			Provider: contract.ProjectHTTPProvider, Intake: "all", Tools: []string{"http_request"}, Http: &cfg,
			Keys: []contract.GatewayKey{{Id: fp(unrelatedKey), State: "active"}},
		}},
		Tokens: []contract.GatewayRunToken{
			{Sha256: sha(testToken), ExecutionId: "exec-reports", ProjectId: "reports", Connections: []string{connectionName}},
			{Sha256: sha("other-token"), ExecutionId: "exec-other", ProjectId: "other", Connections: []string{}},
		},
	}
	f.write(s)
	g, err := newGateway(c)
	if err != nil {
		t.Fatal(err)
	}
	g.client.Transport = upstream.Client().Transport // trust only the fixture's TLS certificate
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	addr, _ := url.Parse(server.URL)
	f.address = addr.Host
	path := "/v1/call/" + connectionName + "/http_request"
	call := func(token, args string, wantStatus int, wantError string) {
		t.Helper()
		code, h, got := f.raw("POST", path, "Bearer "+token, args)
		if code != wantStatus || h.Get("X-Fleet-Error") != wantError {
			t.Fatalf("call %s = %d %s %v, want %d %s", args, code, h.Get("X-Fleet-Error"), got, wantStatus, wantError)
		}
	}
	call("other-token", `{"method":"GET","path":"/api/report"}`, 403, "not-granted")
	for _, args := range []string{
		`{"method":"GET","path":"/api-old/report"}`, `{"method":"POST","path":"/api/report"}`,
	} {
		call(testToken, args, 403, "http-route-not-granted")
	}
	for _, args := range []string{
		`{"method":"GET","path":"//other.test/api/report"}`, `{"method":"GET","path":"https://other.test/api/report"}`,
		`{"method":"GET","path":"/api/../private"}`, `{"method":"GET","path":"/api/%252e%252e/private"}`,
		`{"method":"GET","path":"/api/a\\..\\private"}`, `{"method":"GET","path":"/api/..;/private"}`,
		`{"method":"GET","path":"/api/report?url=https://other.test"}`, `{"method":"GET","path":"/api/report","headers":{"Host":"other.test"}}`,
		`{"method":"GET","path":"/api/report","url":"https://other.test"}`, `{"method":"GET","path":"/api/report","body":null}`,
	} {
		call(testToken, args, 400, "bad-request")
	}
	if hits.Load() != 0 {
		t.Fatal("refused calls reached the provider")
	}

	call(testToken, `{"method":"GET","path":"/api/report"}`, 200, "")
	_, header, result := f.raw("POST", path, "Bearer "+testToken, `{"method":"GET","path":"/api/echo"}`)
	if result["redacted"] == nil || header.Get("Retry-After") != "" || header.Get("X-Debug-Key") != "" {
		t.Fatal("reflected credential escaped redaction")
	}
	lines, spool := f.spool()
	last := lines[len(lines)-1]
	if last["executionId"] != "exec-reports" || last["keyFingerprint"] != fp(key) ||
		last["errorCode"] != "provider-400" || last["callId"] != header.Get("X-Fleet-Call-Id") ||
		last["connection"] != connectionName || last["tool"] != "http_request" || last["detail"] != "GET" ||
		strings.Contains(spool, key) || strings.Contains(spool, previousKey) || lines[0]["errorCode"] != "not-granted" || lines[len(lines)-2]["usage"] != nil {
		t.Fatalf("unexpected audit for allowed and refused calls: %+v", last)
	}
	status, _, quota := f.raw("POST", path, "Bearer "+testToken, `{"method":"GET","path":"/api/quota"}`)
	lines, spool = f.spool()
	last = lines[len(lines)-1]
	if status != 432 || quota["diagnostic"] != "provider-only-details" ||
		last["errorCode"] != "provider-432" || field(last, "keyProblem", "status") != float64(432) ||
		strings.Contains(spool, "provider-only-details") {
		t.Fatalf("provider error visibility and safe audit: status %d, line %+v", status, last)
	}

	call(testToken, `{"method":"GET","path":"/api/redirect"}`, 502, "provider-redirect")

	// A response containing a caller-known sample must not reveal that the
	// same value is cached for a different connection.
	if _, ok := g.value(fp(unrelatedKey)); !ok {
		t.Fatal("the unrelated key fixture was not loaded")
	}
	status, _, unrelated := f.raw("POST", path, "Bearer "+testToken, `{"method":"GET","path":"/api/unrelated"}`)
	if status != 200 || unrelated["sample"] != unrelatedKey {
		t.Fatal("redaction exposed a match against a different connection")
	}
	s.Connections[connectionName].Keys[1].State = "retired"
	if err := os.Remove(filepath.Join(c.KeysDir, connectionName, fp(previousKey))); err != nil {
		t.Fatal(err)
	}
	f.write(s)
	g.refresh(true)
	_, header, result = f.raw("POST", path, "Bearer "+testToken, `{"method":"GET","path":"/api/echo"}`)
	if result["redacted"] == nil || header.Get("Retry-After") != "" {
		t.Fatal("cached credential escaped redaction after retirement")
	}

	cfg.Auth, cfg.Header = "header", new("X-API-Key")
	f.write(s)
	g.refresh(true)
	reply := contract.GatewayCall(t.Context(), contract.GatewayTarget{URL: server.URL, Token: testToken},
		connectionName, "http_request", []byte(`{"method":"POST","path":"/api/post","body":{"count":2}}`))
	if reply.Status != 204 || reply.Outcome != contract.CallOutcomeOk || string(reply.Output) != "null" {
		t.Fatalf("bodyless HTTP success: %+v", reply)
	}

	cfg.Allow = []contract.ProjectHTTPRule{}
	f.write(s)
	g.refresh(true)
	call(testToken, `{"method":"GET","path":"/api/report"}`, 403, "http-route-not-granted")
	cfg.BaseUrl = "http://api.example.test"
	f.write(s)
	g.refresh(true)
	call(testToken, `{"method":"GET","path":"/api/report"}`, 503, "http-policy-unavailable")
	if hits.Load() != 7 {
		t.Fatalf("upstream call count = %d, want 7", hits.Load())
	}
}
