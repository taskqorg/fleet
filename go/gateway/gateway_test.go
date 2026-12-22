// Gateway behaviour through the real server and a scripted provider (fleet-connections.md §2-3), ported from
// the Rust gateway's integration tests. Risk covered: a token, key or snapshot rule that passes in isolation but fails in the
// running server, and a key value that leaks to the caller or the spool.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "invented-run-token"

func fp(k string) string { return sha(k)[:12] }

type seenCall struct{ key, body, optIn string }

type fakeProvider struct {
	url  string
	lock sync.Mutex
	seen []seenCall
}

func (p *fakeProvider) calls() []seenCall {
	p.lock.Lock()
	defer p.lock.Unlock()
	return append([]seenCall(nil), p.seen...)
}

// newProvider answers with script(key); status 0 cuts the connection without an answer.
func newProvider(t *testing.T, script func(key string) int) *fakeProvider {
	p := &fakeProvider{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		body, _ := io.ReadAll(r.Body)
		p.lock.Lock()
		p.seen = append(p.seen, seenCall{key, string(body), r.Header.Get("X-Opt-In")})
		p.lock.Unlock()
		status := script(key)
		if status == 0 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		if status == 429 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(status)
		if strings.HasPrefix(r.URL.Path, "/usage") {
			io.WriteString(w, `{"key":{"usage":40}}`)
		} else {
			io.WriteString(w, `{"results":[{"title":"invented"}],"usage":{"credits":2}}`)
		}
	}))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

type keyState struct{ key, state string }

func testSnapshot(url string, keys []keyState, tokens []string, intake string) map[string]any {
	var ks []map[string]any
	for _, k := range keys {
		ks = append(ks, map[string]any{"id": fp(k.key), "state": k.state})
	}
	var ts []map[string]any
	for _, tk := range tokens {
		ts = append(ts, map[string]any{"sha256": sha(tk), "executionId": "exec-1", "projectId": "p1", "connections": []string{"tavily"}})
	}
	blocked := []string{}
	if intake == "blocked" {
		intake, blocked = "all", []string{"project:p1"}
	}
	return map[string]any{"schema": 2, "generated_ms": 1,
		"providers": map[string]any{"tavily": map[string]any{"baseUrl": url, "usage": map[string]any{"path": "/usage", "field": "key.usage"}, "tools": map[string]any{
			"web_search": map[string]any{"method": "POST", "path": "/search", "unit": "credits", "idempotent": true, "inject": map[string]any{"include_usage": true}, "headers": map[string]any{"X-Opt-In": "true"}},
			"submit":     map[string]any{"method": "POST", "path": "/submit", "unit": "credits", "idempotent": false},
			"status":     map[string]any{"method": "GET", "path": "/tasks/{jobId}", "unit": "credits", "idempotent": true}}}},
		"connections": map[string]any{"tavily": map[string]any{"provider": "tavily", "tools": []string{"web_search", "submit", "status"}, "intake": intake, "keys": ks, "blocked": blocked}},
		"tokens":      ts, "usageTokenSha256": sha("usage-token")}
}

type fixture struct {
	t        *testing.T
	dir, url string
	revision string // of the last snapshot written
	config   *config
	address  string
	stop     chan struct{}
	done     chan error
}

func newFixture(t *testing.T, url string, keys ...string) *fixture {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "keys/tavily"), 0o700)
	var states []keyState
	for _, k := range keys {
		os.WriteFile(filepath.Join(dir, "keys/tavily", fp(k)), []byte(k+"\n"), 0o600)
		states = append(states, keyState{k, "active"})
	}
	f := &fixture{t: t, dir: dir, url: url, config: &config{Snapshot: filepath.Join(dir, "snapshot.json"), KeysDir: filepath.Join(dir, "keys"),
		StateDir: filepath.Join(dir, "state"), requestTimeout: 1500 * time.Millisecond, drainTimeout: 5 * time.Second, refreshEvery: 10 * time.Millisecond}}
	f.write(testSnapshot(url, states, []string{testToken}, "all"))
	f.start()
	t.Cleanup(func() {
		if f.stop != nil {
			f.halt()
		}
	})
	return f
}

func (f *fixture) write(v any) {
	data, _ := json.Marshal(v)
	f.revision = sha(string(data))[:12]
	os.WriteFile(filepath.Join(f.dir, "snapshot.tmp"), data, 0o600)
	os.Rename(filepath.Join(f.dir, "snapshot.tmp"), filepath.Join(f.dir, "snapshot.json"))
}

func (f *fixture) start() {
	listener, err := listen("127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	f.address, f.stop, f.done = listener.Addr().String(), make(chan struct{}), make(chan error, 1)
	go func() { f.done <- serve(f.config, listener, f.stop) }()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if response, err := http.Get("http://" + f.address + "/healthz"); err == nil {
			response.Body.Close()
			return
		}
	}
	f.t.Fatal("gateway did not answer")
}

func (f *fixture) halt() {
	// A spare client connection that never sent a request holds Shutdown for 5 s (net/http treats it as new, not idle).
	http.DefaultClient.CloseIdleConnections()
	close(f.stop)
	if err := <-f.done; err != nil {
		f.t.Fatal(err)
	}
	f.stop = nil
}

func (f *fixture) raw(method, path, auth, body string) (int, http.Header, map[string]any) {
	request, _ := http.NewRequest(method, "http://"+f.address+path, strings.NewReader(body))
	if auth != "" {
		request.Header.Set("Authorization", auth)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		f.t.Fatal(err)
	}
	defer response.Body.Close()
	var v map[string]any
	json.NewDecoder(response.Body).Decode(&v)
	return response.StatusCode, response.Header, v
}

func (f *fixture) call(toolName, tok string) (int, http.Header, map[string]any) {
	return f.raw("POST", "/v1/call/tavily/"+toolName, "Bearer "+tok, `{"query":"q","api_key":"mine"}`)
}

func (f *fixture) health() map[string]any { _, _, v := f.raw("GET", "/healthz", "", ""); return v }

func (f *fixture) spool() (lines []map[string]any, text string) {
	files, _ := filepath.Glob(filepath.Join(f.dir, "state/spool/*.jsonl"))
	for _, file := range files {
		data, _ := os.ReadFile(file)
		text += string(data)
		// Only complete lines: the gateway creates the day file before it writes the first line, so a read can see an
		// empty file or a line without its newline yet.
		complete := strings.Split(string(data), "\n")
		for _, l := range complete[:len(complete)-1] {
			var v map[string]any
			json.Unmarshal([]byte(l), &v)
			lines = append(lines, v)
		}
	}
	return lines, text
}

func field(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

func expect(t *testing.T, got, want any, what string) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Fatalf("%s: got %s, want %s", what, g, w)
	}
}

// adopt waits until the gateway reports the condition on /healthz, so a test never races the snapshot poll.
func (f *fixture) adopt(done func(health map[string]any) bool) {
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		if done(f.health()) {
			return
		}
	}
	f.t.Fatal("gateway did not adopt the snapshot")
}

// adoptWritten waits until the last written snapshot is the gateway's current one.
func (f *fixture) adoptWritten() {
	f.adopt(func(h map[string]any) bool { return field(h, "snapshot", "revision") == f.revision })
}

func TestRunTokenCallInjectsKeyAndSpoolsOneLine(t *testing.T) {
	upstream := newProvider(t, func(string) int { return 200 })
	gw := newFixture(t, upstream.url, "invented-key-a")
	status, head, body := gw.call("web_search", testToken)
	expect(t, status, 200, "status")
	expect(t, field(body, "usage", "credits"), 2, "usage")
	if head.Get("X-Fleet-Call-Id") == "" {
		t.Fatal("no call id")
	}
	sent := upstream.calls()[0]
	expect(t, sent.key, "invented-key-a", "key")
	var forwarded map[string]any
	json.Unmarshal([]byte(sent.body), &forwarded)
	expect(t, forwarded["include_usage"], true, "inject")
	expect(t, sent.optIn, "true", "headers")
	if _, ok := forwarded["api_key"]; ok {
		t.Fatal("the caller never selects a key")
	}
	lines, text := gw.spool()
	expect(t, len(lines), 1, "spool lines")
	expect(t, lines[0]["executionId"], "exec-1", "execution")
	expect(t, lines[0]["outcome"], "ok", "outcome")
	expect(t, lines[0]["keyFingerprint"], fp("invented-key-a"), "fingerprint")
	expect(t, lines[0]["usage"], map[string]any{"unit": "credits", "amount": 2}, "usage line")
	if strings.Contains(text, "invented-key-a") {
		t.Fatal("key value in the spool")
	}
}

func TestUnknownTokenRefusedAndFreshTokenWorksAtOnce(t *testing.T) {
	upstream := newProvider(t, func(string) int { return 200 })
	gw := newFixture(t, upstream.url, "invented-key-a")
	if s, _, _ := gw.call("web_search", "junk"); s != 401 {
		t.Fatal(s)
	}
	// Written between two adoption ticks: the reread on an unknown token finds it.
	gw.write(testSnapshot(gw.url, []keyState{{"invented-key-a", "active"}}, []string{testToken, "fresh-token"}, "all"))
	if s, _, _ := gw.call("web_search", "fresh-token"); s != 200 {
		t.Fatal(s)
	}
	lines, _ := gw.spool()
	expect(t, lines[0]["errorCode"], "unauthenticated", "error")
	expect(t, lines[0]["executionId"], nil, "execution")
}

func TestPathFieldFillsGetAndReachedBudgetRefuses(t *testing.T) {
	upstream := newProvider(t, func(string) int { return 200 })
	gw := newFixture(t, upstream.url, "invented-key-a")
	if s, _, _ := gw.raw("POST", "/v1/call/tavily/status", "Bearer "+testToken, `{"jobId":"task-7"}`); s != 200 {
		t.Fatal(s)
	}
	expect(t, upstream.calls()[0].body, "", "a GET sends no body")
	if s, _, _ := gw.raw("POST", "/v1/call/tavily/status", "Bearer "+testToken, `{"jobId":"../x"}`); s != 400 {
		t.Fatal(s)
	}
	gw.write(testSnapshot(gw.url, []keyState{{"invented-key-a", "active"}}, []string{testToken}, "blocked"))
	gw.adoptWritten()
	status, _, body := gw.call("web_search", testToken)
	expect(t, []any{status, body["error"]}, []any{403, "budget-reached"}, "budget")
}

func TestNoAnswerFailsOverOnlyForIdempotentTool(t *testing.T) {
	upstream := newProvider(t, func(k string) int {
		if k == "invented-key-a" {
			return 0
		}
		return 200
	})
	gw := newFixture(t, upstream.url, "invented-key-a", "invented-key-b")
	status, _, body := gw.call("submit", testToken)
	expect(t, []any{status, body["error"]}, []any{502, "provider-unreachable"}, "submit")
	lines, _ := gw.spool()
	expect(t, lines[0]["outcome"], "unknown", "outcome")
	expect(t, len(upstream.calls()), 1, "a non-idempotent call is never sent again")
	if s, _, _ := gw.call("web_search", testToken); s != 200 {
		t.Fatal(s)
	}
}

func TestInvalidSnapshotKeepsLastValidAndPausedIntakeRefuses(t *testing.T) {
	upstream := newProvider(t, func(string) int { return 200 })
	gw := newFixture(t, upstream.url, "invented-key-a")
	os.WriteFile(filepath.Join(gw.dir, "snapshot.json"), []byte("not json"), 0o600)
	gw.adopt(func(h map[string]any) bool { return field(h, "snapshot", "rejected") == 1.0 })
	if s, _, _ := gw.call("web_search", testToken); s != 200 {
		t.Fatal(s)
	}
	expect(t, field(gw.health(), "snapshot", "rejected"), 1, "rejected")
	gw.halt()
	gw.start() // starts from the retained copy
	if s, _, _ := gw.call("web_search", testToken); s != 200 {
		t.Fatal(s)
	}
	paused := testSnapshot(gw.url, []keyState{{"invented-key-a", "active"}}, []string{testToken}, "paused")
	paused["connections"].(map[string]any)["tavily"].(map[string]any)["tools"] = []string{"web_search"}
	gw.write(paused)
	gw.adoptWritten()
	_, _, body := gw.call("web_search", testToken)
	expect(t, body["error"], "intake-paused", "intake")
	_, _, body = gw.call("submit", testToken)
	expect(t, body["error"], "unknown-tool", "a provider tool the connection does not grant")
	_, _, body = gw.raw("POST", "/v1/call/other/web_search", "Bearer "+testToken, "{}")
	expect(t, body["error"], "not-granted", "grant")
	if _, err := os.Stat(filepath.Join(gw.dir, "state/snapshot.good.json")); err != nil {
		t.Fatal(err)
	}
}

// Requirement: the gateway binds only to loopback (Caddy forwards /v1/call/* alone). Risk: a config listen on 0.0.0.0 exposes /v1/usage.
func TestListenRefusesNonLoopback(t *testing.T) {
	if l, err := listen("0.0.0.0:0"); err == nil {
		l.Close()
		t.Fatal("bound a non-loopback address")
	}
}

// Requirement: a provider call is sent at most as the tool's replay rule allows (fleet-connections.md §2).
// Risk: Go's client follows a 307/308 with the same method and body, so a redirected POST is charged a second time.
func TestProviderRedirectIsNeverFollowed(t *testing.T) {
	second := newProvider(t, func(string) int { return 200 })
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.url+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)
	gw := newFixture(t, first.URL, "invented-key-a")
	status, _, body := gw.call("submit", testToken)
	expect(t, []any{status, body["error"]}, []any{502, "provider-redirect"}, "redirected submit")
	expect(t, len(second.calls()), 0, "redirect target calls")
	lines, _ := gw.spool()
	expect(t, lines[0]["outcome"], "unknown", "outcome")
}

// Requirement: a caller that gives up releases its provider request (fleet-connections.md §2).
// Risk: the provider request runs to the gateway timeout, and an idempotent tool fails over to another paid key;
// a request already sent must still be recorded with outcome unknown.
func TestCallerCancellationReachesProvider(t *testing.T) {
	released, stop := make(chan time.Duration, 4), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		begun := time.Now()
		io.ReadAll(r.Body) // the server notices a closed connection only after the body is read
		select {
		case <-r.Context().Done():
		case <-stop:
		}
		released <- time.Since(begun)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) }) // runs first: no provider handler outlives the test
	gw := newFixture(t, server.URL, "invented-key-a", "invented-key-b")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, "POST", "http://"+gw.address+"/v1/call/tavily/web_search", strings.NewReader(`{"query":"q"}`))
	request.Header.Set("Authorization", "Bearer "+testToken)
	if _, err := http.DefaultClient.Do(request); err == nil {
		t.Fatal("caller was answered")
	}
	select {
	case held := <-released:
		if held > time.Second {
			t.Fatalf("provider request held %v after the caller left", held)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("provider request not released; %d requests", calls.Load())
	}
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if lines, _ := gw.spool(); len(lines) == 1 && lines[0]["outcome"] != nil { // a line still being written reads as null
			expect(t, []any{lines[0]["outcome"], lines[0]["errorCode"]}, []any{"unknown", "caller-cancelled"}, "spooled cancel")
			expect(t, calls.Load(), int32(1), "provider requests")
			return
		}
	}
	t.Fatal("no spool line")
}

// Requirement: fleet-error-tracking.md, agent read access: each bugsink catalogue tool (coordinator providers.go) reaches
// the Bugsink API path it names with the key as bearer, and refuses ids that are not ids. Risk: a tool reads the wrong
// endpoint, or a crafted id walks to another API path with the read token.
func TestBugsinkCatalogue(t *testing.T) {
	src, err := os.ReadFile("../coordinator/providers.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	text = text[strings.Index(text, "const providersJSON = `")+len("const providersJSON = `"):]
	var catalogue map[string]map[string]any
	if err := json.Unmarshal([]byte(text[:strings.Index(text, "`")]), &catalogue); err != nil {
		t.Fatal(err)
	}
	type seen struct{ uri, auth, accept string }
	got := make(chan seen, 1)
	const issue = "0f8fad5b-d9cb-469f-a165-70867728950e"
	const event = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	var scoped, ambiguous atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scoped.Load() {
			switch r.URL.RequestURI() {
			case "/api/canonical/0/projects/":
				name := "other"
				if ambiguous.Load() {
					name = "mapped"
				}
				fmt.Fprintf(w, `{"results":[{"id":3,"name":%q}],"next":"https://fixture.invalid/api/canonical/0/projects/?cursor=next"}`, name)
			case "/api/canonical/0/projects/?cursor=next":
				io.WriteString(w, `{"results":[{"id":7,"name":"mapped"}],"next":null}`)
			case "/api/canonical/0/issues/?project=7&state=all&sort=last_seen&order=desc":
				io.WriteString(w, `{"results":[{"project":7,"title":"mapped issue"}]}`)
			case "/api/canonical/0/issues/" + issue + "/":
				io.WriteString(w, `{"project":7,"title":"mapped issue"}`)
			case "/api/canonical/0/events/" + event + "/":
				io.WriteString(w, `{"project":3,"data":"out of scope"}`)
			default:
				t.Errorf("unexpected scoped provider call: %s", r.URL.RequestURI())
				http.NotFound(w, r)
			}
			return
		}
		got <- seen{r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Accept")}
		if r.Header.Get("Accept") == "text/markdown" {
			w.Header().Set("Content-Type", "text/markdown")
			io.WriteString(w, "frames")
			return
		}
		io.WriteString(w, `{"results":[]}`)
	}))
	t.Cleanup(server.Close)
	bugsink := catalogue["bugsink"]
	bugsink["baseUrl"] = server.URL
	tools := []string{}
	for name := range bugsink["tools"].(map[string]any) {
		tools = append(tools, name)
	}
	gw := newFixture(t, server.URL, "invented-bugsink-key")
	os.MkdirAll(filepath.Join(gw.dir, "keys/bugsink"), 0o700)
	os.WriteFile(filepath.Join(gw.dir, "keys/bugsink", fp("invented-bugsink-key")), []byte("invented-bugsink-key\n"), 0o600)
	snap := testSnapshot(server.URL, []keyState{{"invented-bugsink-key", "active"}}, nil, "all")
	snap["providers"].(map[string]any)["bugsink"] = bugsink
	snap["connections"].(map[string]any)["bugsink"] = map[string]any{"provider": "bugsink", "tools": tools, "intake": "all",
		"keys": []map[string]any{{"id": fp("invented-bugsink-key"), "state": "active"}}, "blocked": []string{}}
	snap["tokens"] = []map[string]any{{"sha256": sha(testToken), "executionId": "exec-1", "projectId": "fleet", "connections": []string{"bugsink"}}}
	gw.write(snap)
	gw.adopt(func(h map[string]any) bool { return field(h, "snapshot", "revision") == gw.revision })

	for tool, c := range map[string]struct{ body, uri, accept string }{
		"projects":         {`{}`, "/api/canonical/0/projects/", "application/json"},
		"issues":           {`{"project":"3","state":"unresolved"}`, "/api/canonical/0/issues/?project=3&state=unresolved&sort=last_seen&order=desc", "application/json"},
		"issue_get":        {`{"issue":"` + issue + `"}`, "/api/canonical/0/issues/" + issue + "/", "application/json"},
		"issue_events":     {`{"issue":"` + issue + `"}`, "/api/canonical/0/events/?issue=" + issue + "&order=desc", "application/json"},
		"event_get":        {`{"event":"` + event + `"}`, "/api/canonical/0/events/" + event + "/", "application/json"},
		"event_stacktrace": {`{"event":"` + event + `"}`, "/api/canonical/0/events/" + event + "/stacktrace/", "text/markdown"},
	} {
		status, _, v := gw.raw("POST", "/v1/call/bugsink/"+tool, "Bearer "+testToken, c.body)
		if status != 200 || v == nil {
			t.Fatalf("%s: %d %v", tool, status, v)
		}
		s := <-got
		expect(t, s, seen{c.uri, "Bearer invented-bugsink-key", c.accept}, tool)
	}
	for tool, body := range map[string]string{"issue_get": `{"issue":"../projects"}`, "issues": `{"project":"3&x=1","state":"open"}`, "event_get": `{"event":"1"}`} {
		if status, _, _ := gw.raw("POST", "/v1/call/bugsink/"+tool, "Bearer "+testToken, body); status != 400 {
			t.Fatalf("%s %s: %d", tool, body, status)
		}
	}
	if len(tools) != 6 {
		t.Fatalf("bugsink tools: %v", tools)
	}
	// A local agent's server reads its spec here (fleet-connections.md §13): the bearer's connections with their tools.
	status, _, v := gw.raw("POST", tokenSpecsPath, "Bearer "+testToken, `{}`)
	specs, _ := json.Marshal(v)
	if status != 200 || !strings.Contains(string(specs), `"name":"bugsink"`) || !strings.Contains(string(specs), `"event_stacktrace"`) || !strings.Contains(string(specs), "inputSchema") {
		t.Fatalf("token specs: %d %s", status, specs)
	}
	if status, _, _ := gw.raw("POST", tokenSpecsPath, "Bearer not-a-token", `{}`); status != 401 {
		t.Fatalf("token specs without a live token: %d", status)
	}

	// A worker's scoped grant omits the raw connection name from its token.
	scoped.Store(true)
	snap["tokens"] = []map[string]any{
		{"sha256": sha(testToken), "executionId": "exec-1", "projectId": "fleet", "connections": []string{}, "bugsinkProjects": []string{"mapped"}},
		{"sha256": sha("invented-unmapped-token"), "executionId": "exec-2", "projectId": "other", "connections": []string{}},
	}
	gw.write(snap)
	gw.adopt(func(h map[string]any) bool { return field(h, "snapshot", "revision") == gw.revision })
	for _, c := range []struct {
		tool, body string
		status     int
	}{
		{"projects", `{}`, 200},
		{"issues", `{"project":"3","state":"all"}`, 403},
		{"issues", `{"project":7,"state":"all"}`, 200},
		{"issue_get", `{"issue":"` + issue + `"}`, 200},
		{"event_get", `{"event":"` + event + `"}`, 403},
		{"event_stacktrace", `{"event":"` + event + `"}`, 403},
	} {
		status, _, response := gw.raw("POST", "/v1/call/bugsink/"+c.tool, "Bearer "+testToken, c.body)
		if status != c.status {
			t.Fatalf("scoped %s: %d %v, want %d", c.tool, status, response, c.status)
		}
		if c.tool == "projects" {
			expect(t, response["results"], []any{map[string]any{"id": float64(7), "name": "mapped"}}, "scoped listing")
		}
	}
	status, _, response := gw.raw("POST", tokenSpecsPath, "Bearer invented-unmapped-token", `{}`)
	expect(t, []any{status, response["connections"]}, []any{200, []any{}}, "unmapped token specs")
	if status, _, _ := gw.raw("POST", "/v1/call/bugsink/projects", "Bearer invented-unmapped-token", `{}`); status != 403 {
		t.Fatalf("unmapped token read Bugsink: %d", status)
	}
	ambiguous.Store(true)
	status, _, response = gw.raw("POST", "/v1/call/bugsink/issue_get", "Bearer "+testToken, `{"issue":"`+issue+`"}`)
	expect(t, []any{status, response["error"], response["reason"]},
		[]any{403, "not-granted", "a mapped Bugsink project name matches multiple projects"}, "ambiguous mapping")
}

func TestPathPatternsAndUsageField(t *testing.T) {
	model := "^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$"
	field := "usageMetadata.totalTokenCount"
	tl := tool{Path: "/models/{model}", PathPatterns: map[string]string{"model": model}, UsageField: &field}
	for value, want := range map[string]bool{`"org/name-1.5"`: true, `"org/../x"`: false, `"name"`: false, `"a/b/c"`: false, `"./x"`: false} {
		body := map[string]json.RawMessage{"model": json.RawMessage(value)}
		path, err := fillPath(tl, body)
		ok := err == nil
		if ok != want || ok && (path != "/models/"+value[1:len(value)-1] || body["model"] != nil) {
			t.Fatalf("%s: path %q ok %v", value, path, ok)
		}
	}
	if _, err := fillPath(tool{Path: "/t/{jobId}"}, map[string]json.RawMessage{"jobId": json.RawMessage(`"a/b"`)}); err == nil {
		t.Fatal("an unpatterned field took a slash")
	}
	if n, ok := usageAt([]byte(`{"usageMetadata":{"totalTokenCount":42}}`), field); !ok || n != 42 {
		t.Fatalf("usage %d %v", n, ok)
	}
	if _, ok := usageAt([]byte(`{"usageMetadata":{}}`), field); ok {
		t.Fatal("missing usage read")
	}
}

type seenUpload struct {
	auth, contentType  string
	length, read       int64 // Content-Length and the bytes the provider read
	parts              int
	field, name, media string
	sha                string
}

type fileProvider struct {
	url     string
	lock    sync.Mutex
	uploads []seenUpload
	lookups []string // Authorization of each lookup
	fetches []string // Authorization of each blob fetch
	other   atomic.Int32
	// Overrides; nil keeps the default behaviour.
	meta     func() map[string]any                    // lookup reply
	blob     func(w http.ResponseWriter)              // the file at /blob
	onUpload func(w http.ResponseWriter, read func()) // the upload handler: read() reads the multipart
}

var blobBytes = []byte(strings.Repeat("invented file bytes ", 50))

func newFileProvider(t *testing.T) *fileProvider {
	p := &fileProvider{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/attachments"):
			u := seenUpload{auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"), length: r.ContentLength}
			read := func() {
				if reader, err := r.MultipartReader(); err == nil {
					for {
						part, err := reader.NextPart()
						if err != nil {
							break
						}
						hash := sha256.New()
						n, _ := io.Copy(hash, part)
						u.parts++
						u.field, u.name, u.media, u.sha, u.read = part.FormName(), part.FileName(), part.Header.Get("Content-Type"), hex.EncodeToString(hash.Sum(nil)), n
					}
				}
				p.lock.Lock()
				p.uploads = append(p.uploads, u)
				p.lock.Unlock()
			}
			if p.onUpload != nil {
				p.onUpload(w, read)
				return
			}
			read()
			io.WriteString(w, `[{"id":"85-1","name":"stored","size":1,"mimeType":"image/png"}]`)
		case strings.Contains(r.URL.Path, "/meta/"):
			p.lock.Lock()
			p.lookups = append(p.lookups, r.Header.Get("Authorization"))
			p.lock.Unlock()
			meta := map[string]any{"id": "85-1", "name": "экран 1.png", "size": len(blobBytes), "mimeType": "image/png", "url": "/blob/85-1?sign=invented"}
			if p.meta != nil {
				meta = p.meta()
			}
			json.NewEncoder(w).Encode(meta)
		case r.URL.Path == "/blob/85-1":
			p.lock.Lock()
			p.fetches = append(p.fetches, r.Header.Get("Authorization"))
			p.lock.Unlock()
			if p.blob != nil {
				p.blob(w)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.Write(blobBytes)
		default:
			p.other.Add(1)
			io.WriteString(w, "elsewhere")
		}
	}))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *fileProvider) seen() ([]seenUpload, []string, []string) {
	p.lock.Lock()
	defer p.lock.Unlock()
	return append([]seenUpload(nil), p.uploads...), append([]string(nil), p.lookups...), append([]string(nil), p.fetches...)
}

func newFileFixture(t *testing.T, limits map[string]any) (*fixture, *fileProvider) {
	p := newFileProvider(t)
	gw := newFixture(t, p.url, "invented-key-a")
	gw.write(fileSnapshot(p.url, limits, "all"))
	gw.adoptWritten()
	return gw, p
}

func fileSnapshot(url string, limits map[string]any, intake string) map[string]any {
	snap := testSnapshot(url, []keyState{{"invented-key-a", "active"}}, []string{testToken}, intake)
	tools := field(snap, "providers", "tavily", "tools").(map[string]any)
	tools["attach"] = map[string]any{"method": "POST", "path": "/files/{issue}/attachments?fields=id,name", "unit": "calls", "idempotent": false, "file": "upload", "forbiddenIsCall": true}
	tools["fetch"] = map[string]any{"method": "GET", "path": "/files/{issue}/meta/{attachment}", "unit": "calls", "idempotent": true, "file": "download",
		"pathPatterns": map[string]any{"attachment": "^[0-9]{1,9}-[0-9]{1,12}$"}, "fileFrom": map[string]any{"url": "url", "bytes": "size", "name": "name", "mediaType": "mimeType"}}
	conn := field(snap, "connections", "tavily").(map[string]any)
	conn["tools"] = append(conn["tools"].([]string), "attach", "fetch")
	if limits != nil {
		conn["limits"] = limits
	}
	return snap
}

func shaHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// upload posts body as a file; length -1 sends it chunked (no Content-Length).
func (f *fixture) upload(body io.Reader, length int64, sum string, args map[string]any, header map[string]string) (int, http.Header, map[string]any, error) {
	request, _ := http.NewRequest("POST", "http://"+f.address+"/v1/call/tavily/attach", body)
	request.ContentLength = length
	encoded, _ := json.Marshal(args)
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("X-Fleet-Args", base64.RawURLEncoding.EncodeToString(encoded))
	request.Header.Set("X-Fleet-Sha256", sum)
	for k, v := range header {
		request.Header.Set(k, v)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	var v map[string]any
	json.NewDecoder(response.Body).Decode(&v)
	return response.StatusCode, response.Header, v, nil
}

func (f *fixture) uploadBytes(data []byte, args map[string]any) (int, map[string]any) {
	status, _, v, err := f.upload(bytes.NewReader(data), int64(len(data)), shaHex(data), args, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return status, v
}

func (f *fixture) parts() []string {
	left, _ := filepath.Glob(filepath.Join(f.dir, "state/files/*.part"))
	return left
}

func (f *fixture) download(args string, accept bool) (*http.Response, error) {
	request, _ := http.NewRequest("POST", "http://"+f.address+"/v1/call/tavily/fetch", strings.NewReader(args))
	request.Header.Set("Authorization", "Bearer "+testToken)
	if accept {
		request.Header.Set("Accept", "application/octet-stream")
	}
	return http.DefaultClient.Do(request)
}

func lastLine(t *testing.T, gw *fixture) map[string]any {
	t.Helper()
	lines, _ := gw.spool()
	if len(lines) == 0 {
		t.Fatal("no spool line")
	}
	return lines[len(lines)-1]
}

// Requirement: §9 key scan: a file holding a key value the gateway holds, or the caller's own token, is refused,
// also when the value is split across two reads. Risk: the file tool becomes a way to post a key to YouTrack.
func TestUploadKeySplitAcrossReadsRefused(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	for _, secret := range []string{"invented-key-a", testToken} {
		data := append(append(bytes.Repeat([]byte("."), 32<<10-5), secret...), bytes.Repeat([]byte("."), 1000)...)
		reader, writer := io.Pipe()
		go func() {
			writer.Write(data[:32<<10]) // ends inside the value
			time.Sleep(100 * time.Millisecond)
			writer.Write(data[32<<10:])
			writer.Close()
		}()
		status, _, v, err := gw.upload(reader, int64(len(data)), shaHex(data), map[string]any{"issue": "TGT-12", "name": "log.txt"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		expect(t, []any{status, v["error"]}, []any{422, "secret-found"}, secret)
		if strings.Contains(fmt.Sprint(v), secret) {
			t.Fatal("the refusal names the value")
		}
	}
	// The name goes to the provider too.
	status, v := gw.uploadBytes([]byte("clean"), map[string]any{"issue": "TGT-12", "name": testToken + ".txt"})
	expect(t, []any{status, v["error"]}, []any{422, "secret-found"}, "a token in the name")
	if _, text := gw.spool(); strings.Contains(text, testToken) {
		t.Fatal("the caller's token in the spool")
	}
	uploads, _, _ := p.seen()
	expect(t, len(uploads), 0, "provider requests")
	expect(t, len(gw.parts()), 0, "staged files")
	if _, text := gw.spool(); strings.Contains(text, "invented-key-a") {
		t.Fatal("key value in the spool")
	}
}

// Requirement: §9: an upload is not idempotent; a provider that read the file and gave no answer leaves the outcome
// unknown, and the file is not sent again. Risk: a retry or failover creates a duplicate attachment.
func TestUploadProviderCutIsUnknown(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	p.onUpload = func(w http.ResponseWriter, read func()) {
		read()
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}
	status, v := gw.uploadBytes([]byte("invented"), map[string]any{"issue": "TGT-12", "name": "a.txt"})
	expect(t, []any{status, v["error"]}, []any{502, "provider-unreachable"}, "cut")
	expect(t, lastLine(t, gw)["outcome"], "unknown", "outcome")
	uploads, _, _ := p.seen()
	expect(t, len(uploads), 1, "provider requests")
}

// Requirement: a provider 5xx after a file POST leaves the outcome unknown.
// Risk: a retry creates a duplicate attachment.
func TestUploadProvider5xxIsUnknown(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	p.onUpload = func(w http.ResponseWriter, read func()) {
		read()
		http.Error(w, "failed after receiving upload", 500)
	}
	data := []byte("invented")
	status, _ := gw.uploadBytes(data, map[string]any{"issue": "TGT-12", "name": "a.txt"})
	expect(t, status, 500, "provider status")
	line := lastLine(t, gw)
	expect(t, []any{line["outcome"], field(line, "transfer", "sha256")}, []any{"unknown", shaHex(data)}, "upload outcome")
	uploads, _, _ := p.seen()
	expect(t, len(uploads), 1, "provider requests")
}

// Requirement: §9 download: the lookup carries the key; the file fetch from the signed URL carries none.
// Risk: the key leaves the gateway on a request it does not need, to a URL the provider's reply chose.
func TestDownloadFetchCarriesNoKey(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	response, err := gw.download(`{"issue":"TGT-12","attachment":"85-1"}`, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || !bytes.Equal(data, blobBytes) {
		t.Fatalf("download: %v %d bytes", err, len(data))
	}
	meta, _ := base64.RawURLEncoding.DecodeString(response.Header.Get("X-Fleet-File"))
	expect(t, string(meta), `{"bytes":1000,"mediaType":"image/png","name":"экран 1.png"}`, "file header")
	_, lookups, fetches := p.seen()
	expect(t, []any{lookups, fetches}, []any{[]string{"Bearer invented-key-a"}, []string{""}}, "authorization")
}

// Requirement: §9 download URL: only a path on the provider's own host is fetched. Risk: a lookup reply with an
// absolute or protocol-relative URL makes the gateway fetch from another host.
func TestDownloadAbsoluteURLRefused(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	for _, link := range []string{"http://other/x", "//other/x", "blob/85-1"} {
		p.meta = func() map[string]any {
			return map[string]any{"name": "a", "size": 3, "mimeType": "text/plain", "url": link}
		}
		response, err := gw.download(`{"issue":"TGT-12","attachment":"85-1"}`, true)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		expect(t, []any{response.StatusCode, response.Header.Get("X-Fleet-Error")}, []any{502, "provider-body"}, link)
	}
	_, _, fetches := p.seen()
	expect(t, []any{len(fetches), p.other.Load()}, []any{0, 0}, "fetches")
}

// Requirement: §9 download: a redirect of the file fetch is not followed. Risk: the provider (or a crafted signed
// URL) sends the gateway to another URL.
func TestDownloadRedirectNotFollowed(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	p.blob = func(w http.ResponseWriter) { w.Header().Set("Location", "/elsewhere"); w.WriteHeader(302) }
	response, err := gw.download(`{"issue":"TGT-12","attachment":"85-1"}`, true)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	expect(t, []any{response.StatusCode, response.Header.Get("X-Fleet-Error")}, []any{502, "provider-redirect"}, "redirect")
	expect(t, p.other.Load(), int32(0), "redirect target requests")
}

// Requirement: §9 key scan finds a value wherever the reads split it, also over several short reads.
// Risk: a value cut by a read boundary, or spread over reads shorter than itself, passes the scan.
func TestScannerFindsValueAcrossAnySplit(t *testing.T) {
	value := []byte("invented-key-value")
	data := append(append(bytes.Repeat([]byte("."), 40), value...), bytes.Repeat([]byte("."), 40)...)
	for size := 1; size <= len(data); size++ {
		for offset := 0; offset < size; offset++ {
			s := newScanner([][]byte{[]byte("other-pattern-longer-than-the-value"), value})
			found := s.write(data[:offset])
			for i := offset; i < len(data) && !found; i += size {
				found = s.write(data[i:min(i+size, len(data))])
			}
			if !found {
				t.Fatalf("missed with reads of %d after %d", size, offset)
			}
		}
	}
	if s := newScanner([][]byte{value}); s.write(data[:57]) || s.write(data[58:]) {
		t.Fatal("found a value with a byte missing")
	}
}
