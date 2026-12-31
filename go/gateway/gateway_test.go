package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

	"fleet/contract"
)

const testToken = "invented-run-token"

func fp(k string) string { return sha(k)[:12] }

// The usage of a real interaction of 24 December 2026, and the catalogue's fields for it.
const interactionUsage = `{"total_tokens":9,"total_input_tokens":8,"input_tokens_by_modality":[{"modality":"text","tokens":8}],"total_cached_tokens":0,"total_output_tokens":1,"total_tool_use_tokens":0,"total_thought_tokens":0}`

var interactionFields = contract.GatewayUsageFields{Input: "usage.total_input_tokens", Output: "usage.total_output_tokens", CacheRead: ptr("usage.total_cached_tokens"), Reasoning: ptr("usage.total_thought_tokens"),
	InputExtra: ptr("usage.total_tool_use_tokens"), Model: "model", Agent: ptr("agent"), InputKinds: ptr("usage.input_tokens_by_modality"), OutputKinds: ptr("usage.output_tokens_by_modality"),
	CacheReadKinds: ptr("usage.cached_tokens_by_modality"), InputHasCacheRead: ptr(true)}

type seenCall struct{ key, body string }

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
		p.seen = append(p.seen, seenCall{key, string(body)})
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
			io.WriteString(w, `{"key":{"usage":40},"resets_at":7}`)
		} else if strings.HasPrefix(r.URL.Path, "/tasks/") {
			io.WriteString(w, `{"id":"invented-job","object":"interaction","status":"completed","model":"gemini-3.5-flash-lite","usage":`+interactionUsage+`}`)
		} else {
			io.WriteString(w, `{"results":[{"title":"invented"}],"usage":{"credits":2.5},"id":"invented-job","object":"interaction","status":"requires_action","steps":[{"type":"function_call","name":"invented"}]}`)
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
		"providers": map[string]any{"tavily": map[string]any{"baseUrl": url, "usage": map[string]any{"path": "/usage", "field": "key.usage", "cycle": "resets_at"}, "tools": map[string]any{
			"web_search": map[string]any{"method": "POST", "path": "/search", "unit": "credits", "idempotent": true, "inject": map[string]any{"include_usage": true}, "headers": map[string]any{"X-Opt-In": "true"}},
			"submit":     map[string]any{"method": "POST", "path": "/submit", "unit": "credits", "usageWhen": map[string]any{"field": "status", "equals": "completed"}, "job": map[string]any{"id": "id", "read": "status", "keepHours": 1}, "idempotent": false},
			"status":     map[string]any{"method": "GET", "path": "/tasks/{jobId}", "unit": "credits", "usageOnce": "jobId", "usageFields": interactionFields, "usageWhen": map[string]any{"field": "status", "equals": "completed", "or": []string{"requires_action"}}, "idempotent": true}}}},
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
	f.replace(data)
}

// replace swaps the snapshot file by rename, as the coordinator does: a write in place can be read half done.
func (f *fixture) replace(data []byte) {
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

// Own test O1: a token, a grant or a provider key gives no more than the owner wrote, and a bad snapshot stops nothing.
func TestAccess(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"read statement", readStatements},
		{"write statement", writeStatements},
		{"read-only transaction", readOnlyTransaction},
		{"unknown column", unknownColumn},
		{"token, key and snapshot", tokenKeyAndSnapshot},
		{"path value", pathValues},
		{"GitHub compare refs", githubCompareRefs},
		{"GitHub Actions artifacts", githubActionsArtifacts},
		{"loopback only", loopbackOnly},
		{"key split across reads", keySplitAcrossReads},
		{"key in an upload", keyInUpload},
		{"download without the key", downloadWithoutKey},
		{"GitHub App token", githubAppReads},
		{"browser identity", browserIdentity},
		{"project errors", projectErrors},
		{"project site", projectSite},
		{"coordinator-only connection", coordinatorOnlyConnection},
		{"forge hygiene", forgeHygieneCalls},
		{"GitLab merge settings", gitLabMergeSettings},
		{"site operation", siteOperations},
		{"server commands", serverCommands},
		{"file reads", fileReads},
	} {
		t.Run(c.name, c.run)
	}
}

// Own test O2: a paid or changing call whose outcome is open is reported unknown and is never sent again.
func TestNoRepeat(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"database commit", commitOutcome},
		{"provider cut", providerCut},
		{"Meshy pre-cutover", meshyPreflightKeepsLegacyCallsAndUsesExistingGrant},
		{"Meshy v2", meshyV2Calls},
		{"redirect", redirectedCall},
		{"caller left", callerLeft},
		{"upload", uploadOutcome},
		{"resumed upload", resumedUpload},
	} {
		t.Run(c.name, c.run)
	}
}

func tokenKeyAndSnapshot(t *testing.T) {
	upstream := newProvider(t, func(string) int { return 200 })
	gw := newFixture(t, upstream.url, "invented-key-a")
	served := func(tool, tok, body, refusal, what string) {
		t.Helper()
		status, _, got := gw.raw("POST", "/v1/call/"+tool, "Bearer "+tok, body)
		if refusal == "" && status != 200 || refusal != "" && got["error"] != refusal {
			t.Fatalf("%s: %d %v, want %q", what, status, got, refusal)
		}
	}
	served("tavily/web_search", testToken, `{"query":"q","api_key":"mine"}`, "", "a granted call")
	sent := upstream.calls()[0]
	if sent.key != "invented-key-a" || strings.Contains(sent.body, "mine") || !strings.Contains(sent.body, `"include_usage":true`) {
		t.Fatalf("the caller chose the key, or the tool's own fields are lost: %+v", sent)
	}
	lines, spool := gw.spool()
	expect(t, []any{len(lines), lines[0]["executionId"], lines[0]["outcome"], field(lines[0], "usage", "amount")}, []any{1, "exec-1", "ok", 2.5}, "record")
	if strings.Contains(spool, "invented-key-a") {
		t.Fatal("key value in the spool")
	}
	served("tavily/web_search", "fresh-token", "{}", "unauthenticated", "an unknown token")
	served("tavily/status", testToken, `{"jobId":"../x"}`, "bad-request", "a crafted id")
	served("other/web_search", testToken, "{}", "not-granted", "another connection")
	// The reread on an unknown token finds one that was written between two adoption ticks.
	keys, tokens := []keyState{{"invented-key-a", "active"}}, []string{testToken, "fresh-token"}
	gw.write(testSnapshot(gw.url, keys, tokens, "all"))
	served("tavily/web_search", "fresh-token", "{}", "", "a new run's first call")
	gw.replace([]byte("not json"))
	gw.adopt(func(h map[string]any) bool { return field(h, "snapshot", "rejected") == 1.0 })
	served("tavily/web_search", testToken, "{}", "", "a bad snapshot")
	gw.halt()
	gw.start() // starts from the retained copy
	served("tavily/web_search", testToken, "{}", "", "a restart on a bad snapshot")
	// The call that starts a job carries the job's key without an amount; the read of its end carries both.
	served("tavily/submit", testToken, "{}", "", "a job")
	served("tavily/status", testToken, `{"jobId":"invented-job"}`, "", "the job's end")
	lines, _ = gw.spool()
	submit, read := lines[len(lines)-2], lines[len(lines)-1]
	expect(t, []any{submit["usageKey"], submit["usage"], read["usageKey"], field(read, "usage", "amount")},
		[]any{"tavily:invented-job", nil, "tavily:invented-job", 9}, "a job")
	expect(t, []any{submit["model"], read["model"], read["tokens"]}, []any{nil, "gemini-3.5-flash-lite",
		map[string]any{"input": 8, "output": 1, "cacheRead": 0, "reasoning": 0, "kinds": map[string]any{"text_input_tokens": 8}}}, "the model and the tokens of a job's end")
	// A kind has its own rate: thinking is text, a list that does not fit its total is left out. An agent stands in for a model
	// that the reply does not name, and so does the request's model where the catalogue says so.
	images := contract.GatewayUsageFields{Input: "usage.input_tokens", Output: "usage.output_tokens", Model: "model", ModelInRequest: ptr(true), InputKinds: ptr("usage.input_tokens_details")}
	written := contract.GatewayUsageFields{Input: "usage.input_tokens", Output: "usage.output_tokens", Model: "model", ModelInRequest: ptr(true), InputHasCacheRead: ptr(true),
		CacheRead: ptr("usage.input_tokens_details.cached_tokens"), CacheWrite: ptr("usage.input_tokens_details.cache_write_tokens")}
	for _, c := range []struct {
		fields       contract.GatewayUsageFields
		reply, model string
		input, out   int64
		kinds        map[string]int64
	}{
		{interactionFields, `{"model":"m","usage":{"total_input_tokens":10,"total_cached_tokens":4,"input_tokens_by_modality":[{"modality":"text","tokens":10}],"total_output_tokens":70,"total_thought_tokens":5,"output_tokens_by_modality":[{"modality":"video","tokens":60},{"modality":"text","tokens":10}]}}`,
			"m", 6, 75, map[string]int64{"text_input_tokens": 6, "text_cache_read_tokens": 4, "video_output_tokens": 60, "text_output_tokens": 15}},
		{interactionFields, `{"agent":"deep-research","usage":{"total_input_tokens":1,"total_output_tokens":2,"output_tokens_by_modality":[{"modality":"text","tokens":3}]}}`, "deep-research", 1, 2, nil},
		{images, `{"usage":{"input_tokens":5,"output_tokens":9,"input_tokens_details":{"text_tokens":2,"image_tokens":3}}}`, "asked", 5, 9, map[string]int64{"text_input_tokens": 2, "image_input_tokens": 3}},
		{written, `{"usage":{"input_tokens":50,"output_tokens":9,"input_tokens_details":{"cached_tokens":7,"cache_write_tokens":40}}}`, "asked", 3, 9, nil},
	} {
		tokens, model, ok := tokensAt([]byte(c.reply), []byte(`{"model":"asked"}`), &c.fields)
		if !ok || model != c.model || tokens.Input != c.input || tokens.Output != c.out || !maps.Equal(tokens.Kinds, c.kinds) {
			t.Errorf("%s: %q, %+v", c.reply, model, tokens)
		}
	}
	paused := testSnapshot(gw.url, keys, tokens, "paused")
	field(paused, "connections", "tavily").(map[string]any)["tools"] = []string{"web_search"}
	gw.write(paused)
	gw.adoptWritten()
	served("tavily/web_search", testToken, "{}", "intake-paused", "a paused connection")
	served("tavily/submit", testToken, "{}", "unknown-tool", "a tool that the connection does not grant")
	limited := testSnapshot(gw.url, keys, tokens, "all")
	limited["tokens"].([]map[string]any)[0]["refusedTools"] = []string{"submit"}
	gw.write(limited)
	gw.adoptWritten()
	served("tavily/submit", testToken, "{}", "not-granted", "a tool refused to a bot's run")
	served("tavily/web_search", testToken, "{}", "", "another tool of that run")
	gw.write(testSnapshot(gw.url, keys, tokens, "blocked"))
	gw.adoptWritten()
	served("tavily/web_search", testToken, "{}", "budget-reached", "a reached budget")
	expect(t, len(upstream.calls()), 7, "provider requests")
	_, _, usage := gw.raw("GET", "/v1/usage", "Bearer usage-token", "")
	expect(t, []any{field(usage["keys"].([]any)[0], "usage"), field(usage["keys"].([]any)[0], "cycle")}, []any{40, 7}, "the provider's usage and its billing cycle")
	// least_used ranks by the provider's number; a new number has the calls counted before it.
	os.WriteFile(filepath.Join(gw.dir, "keys/tavily", fp("invented-key-b")), []byte("invented-key-b\n"), 0o600)
	for _, used := range [][2]int{{0, 3}, {1, 2}} {
		ranked := testSnapshot(gw.url, []keyState{{"invented-key-a", "active"}, {"invented-key-b", "active"}}, tokens, "all")
		connection := field(ranked, "connections", "tavily").(map[string]any)
		connection["keyPolicy"] = map[string]any{"strategy": "least_used"}
		for i, k := range connection["keys"].([]map[string]any) {
			k["usage"] = used[i]
		}
		gw.write(ranked)
		gw.adoptWritten()
		for range 2 - used[0] {
			served("tavily/web_search", testToken, "{}", "", "the least used key")
			seen := upstream.calls()
			expect(t, seen[len(seen)-1].key, "invented-key-a", "the least used key")
		}
	}
}

// Caddy forwards /v1/call/* alone; a listener on another address exposes /v1/usage.
func loopbackOnly(t *testing.T) {
	if l, err := listen("0.0.0.0:0"); err == nil {
		l.Close()
		t.Fatal("bound a non-loopback address")
	}
}

func providerCut(t *testing.T) {
	upstream := newProvider(t, func(k string) int {
		if k == "invented-key-a" {
			return 0
		}
		return 200
	})
	gw := newFixture(t, upstream.url, "invented-key-a", "invented-key-b")
	status, _, body := gw.call("submit", testToken)
	expect(t, []any{status, body["error"]}, []any{502, "provider-unreachable"}, "submit")
	expect(t, lastLine(t, gw)["outcome"], "unknown", "outcome")
	expect(t, len(upstream.calls()), 1, "a non-idempotent call is never sent again")
	if s, _, _ := gw.call("web_search", testToken); s != 200 {
		t.Fatalf("a repeatable call did not use the second key: %d", s)
	}
}

func meshyV2Calls(t *testing.T) {
	type observed struct{ method, path, body string }
	calls := make(chan observed, 12)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls <- observed{r.Method, r.URL.RequestURI(), string(raw)}
		switch r.URL.Path {
		case "/openapi/v2/balance":
			io.WriteString(w, `{"balance":100,"monthly_resets_at":1798761600000}`)
		case "/openapi/v2/tasks":
			io.WriteString(w, `{"data":[{"id":"abcd","type":"image-to-3d","status":"SUCCEEDED","consumed_credits":30}],"has_more":false}`)
		case "/openapi/v2/tasks/abcd":
			io.WriteString(w, `{"id":"abcd","type":"image-to-3d","status":"SUCCEEDED","consumed_credits":30,"input":null,"output":{"model_urls":{"glb":"https://fixture.invalid/model.glb"}}}`)
		case "/openapi/v2/tasks/dead":
			io.WriteString(w, `{"id":"dead","type":"image-to-3d","status":"SUCCEEDED","consumed_credits":null,"input":null,"output":null}`)
		case "/openapi/v2/tasks/cafe":
			io.WriteString(w, `{"id":"cafe","type":"rig","status":"SUCCEEDED","consumed_credits":5,"output":{"rigged_character_glb_url":"https://fixture.invalid/rig.glb"}}`)
		default:
			switch stringAt(raw, "image_url") {
			case "https://fixture.invalid/uncertain.png":
				w.WriteHeader(503)
				io.WriteString(w, `{"type":"server_error"}`)
			case "https://fixture.invalid/missing-id.png":
				w.WriteHeader(202)
				io.WriteString(w, `{"type":"image-to-3d","status":"PENDING"}`)
			default:
				w.WriteHeader(202)
				io.WriteString(w, `{"id":"abcd","type":"image-to-3d","status":"PENDING","consumed_credits":30,"output":null}`)
			}
		}
	}))
	defer upstream.Close()
	const a, b = "invented-key-a", "invented-key-b"
	gw := newFixture(t, upstream.URL, a, b)
	snapshot := testSnapshot(upstream.URL, []keyState{{a, "active"}, {b, "active"}}, []string{testToken}, "all")
	providers := snapshot["providers"].(map[string]any)
	connections := snapshot["connections"].(map[string]any)
	providers["meshy"] = map[string]any{"baseUrl": upstream.URL, "tools": map[string]any{
		"balance": map[string]any{"method": "GET", "path": "/openapi/v2/balance", "unit": "calls", "idempotent": true},
		"recent_tasks": map[string]any{"method": "GET", "path": "/openapi/v2/tasks?type=image-to-3d&page_size=20&sort_by=-created_at",
			"unit": "credits", "idempotent": true},
		"image_to_3d": map[string]any{"method": "POST", "path": contract.MeshyV2GatewayPrefix + "/openapi/v2/image-to-3d", "unit": "credits", "usageField": "consumed_credits",
			"pathPatterns": map[string]string{contract.MeshyV2GatewayField: "^$"},
			"usageWhen":    map[string]any{"field": "status", "equals": "SUCCEEDED"}, "job": map[string]any{"id": "id", "read": "job_status", "keepHours": 72}, "idempotent": false},
		"job_status": map[string]any{"method": "GET", "path": contract.MeshyV2GatewayPrefix + "/openapi/v2/tasks/{jobId}", "unit": "credits", "idempotent": true,
			"pathPatterns": map[string]string{contract.MeshyV2GatewayField: "^$", "jobId": "^[0-9a-f-]+$"},
			"usageOnce":    "jobId", "usageField": "consumed_credits", "usageWhen": map[string]any{"field": "status", "equals": "SUCCEEDED"}},
	}}
	connections["tavily"] = map[string]any{"provider": "meshy", "tools": []string{"image_to_3d", "job_status", "balance", "recent_tasks"}, "intake": "all",
		"keys": field(connections, "tavily", "keys"), "keyPolicy": map[string]any{"failoverStatuses": []int{503}}}
	gw.write(snapshot)
	gw.adoptWritten()
	call := func(tool, request string) (int, map[string]any) {
		status, _, out := gw.raw("POST", "/v1/call/tavily/"+tool, "Bearer "+testToken, request)
		return status, out
	}
	status, out := call("image_to_3d", `{"image_url":"https://fixture.invalid/front.png","alpha_thumbnail":true}`)
	expect(t, []any{status, out["id"]}, []any{202, "abcd"}, "Meshy create")
	submit := <-calls
	expect(t, []any{submit.method, submit.path, stringAt([]byte(submit.body), "ai_model"), stringAt([]byte(submit.body), "texture_model")},
		[]any{"POST", "/openapi/v2/image-to-3d", "meshy-7.5", "meshy-7"}, "Meshy v2 defaults")
	var sent map[string]any
	_ = json.Unmarshal([]byte(submit.body), &sent)
	expect(t, sent["target_formats"], []any{"glb", "obj", "fbx", "stl", "usdz"}, "Meshy v1 output formats")
	if _, present := sent["alpha_thumbnail"]; present {
		t.Fatal("the legacy thumbnail flag reached the v2 endpoint")
	}
	for _, id := range []string{"abcd", "abcd", "dead"} {
		status, out = call("job_status", fmt.Sprintf(`{"jobId":%q}`, id))
		expect(t, []any{status, out["id"]}, []any{200, id}, "Meshy task read")
		read := <-calls
		expect(t, []any{read.method, read.path}, []any{"GET", "/openapi/v2/tasks/" + id}, "Meshy task request")
	}
	lines, _ := gw.spool()
	expect(t, []any{lines[0]["usageKey"], lines[0]["usage"], lines[1]["usageKey"], field(lines[1], "usage", "amount"),
		lines[2]["usageKey"], lines[3]["usage"]},
		[]any{"tavily:abcd", nil, "tavily:abcd", 30, "tavily:abcd", nil}, "Meshy spool dedupe identity and null charge")
	status, out = call("job_status", `{"jobId":"cafe"}`)
	expect(t, []any{status, out["error"], (<-calls).method, lastLine(t, gw)["usage"]},
		[]any{404, "provider-job-type", "GET", nil}, "a typed read returns no data or credits for a different task type")
	status, out = call("recent_tasks", "{}")
	listed, _ := out["data"].([]any)
	expect(t, []any{status, out["has_more"], len(listed), (<-calls).path, lastLine(t, gw)["usage"]},
		[]any{200, false, 1, "/openapi/v2/tasks?type=image-to-3d&page_size=20&sort_by=-created_at", nil}, "typed list")
	status, out = call("balance", "{}")
	expect(t, []any{status, out["balance"], (<-calls).path}, []any{200, 100, "/openapi/v2/balance"}, "balance")
	status, out = call("image_to_3d", `{"image_url":"https://fixture.invalid/missing-id.png"}`)
	expect(t, []any{status, out["error"], lastLine(t, gw)["outcome"]}, []any{502, "provider-job-unconfirmed", "unknown"}, "Meshy create without a task ID")
	status, _ = call("image_to_3d", `{"image_url":"https://fixture.invalid/uncertain.png"}`)
	expect(t, []any{status, lastLine(t, gw)["outcome"], len(calls)}, []any{503, "unknown", 2}, "unclear Meshy writes send once despite failover")
}

// Go's client follows a 307 with the same method and body, so a redirected POST would be charged a second time.
func redirectedCall(t *testing.T) {
	second := newProvider(t, func(string) int { return 200 })
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.url+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(first.Close)
	gw := newFixture(t, first.URL, "invented-key-a")
	status, _, body := gw.call("submit", testToken)
	expect(t, []any{status, body["error"]}, []any{502, "provider-redirect"}, "redirected submit")
	expect(t, len(second.calls()), 0, "redirect target calls")
	expect(t, lastLine(t, gw)["outcome"], "unknown", "outcome")
}

// A caller that gives up releases its provider request, and no second paid key is tried for it.
func callerLeft(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.ReadAll(r.Body) // the server notices a closed connection only after the body is read
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	gw := newFixture(t, server.URL, "invented-key-a", "invented-key-b")
	request, _ := http.NewRequestWithContext(ctx, "POST", "http://"+gw.address+"/v1/call/tavily/web_search", strings.NewReader(`{"query":"q"}`))
	request.Header.Set("Authorization", "Bearer "+testToken)
	if _, err := http.DefaultClient.Do(request); err == nil {
		t.Fatal("caller was answered")
	}
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if lines, _ := gw.spool(); len(lines) == 1 && lines[0]["outcome"] != nil { // a line still being written reads as null
			expect(t, []any{lines[0]["outcome"], lines[0]["errorCode"], calls.Load()}, []any{"unknown", "caller-cancelled", 1}, "cancelled call")
			return
		}
	}
	t.Fatal("no spool line")
}

func uploadOutcome(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		answer func(http.ResponseWriter)
	}{
		{"cut", 502, func(w http.ResponseWriter) { conn, _, _ := w.(http.Hijacker).Hijack(); conn.Close() }},
		{"provider 500", 500, func(w http.ResponseWriter) { http.Error(w, "failed after receiving upload", 500) }},
	} {
		gw, p := newFileFixture(t, nil)
		p.onUpload = func(w http.ResponseWriter, read func()) { read(); c.answer(w) }
		data := []byte("invented")
		status, _, _, err := gw.upload(bytes.NewReader(data), int64(len(data)), shaHex(data), map[string]any{"issue": "TGT-12", "name": "a.txt"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		uploads, _ := p.seen()
		expect(t, []any{status, lastLine(t, gw)["outcome"], len(uploads)}, []any{c.status, "unknown", 1}, c.name)
	}
}

// The lookup carries the key; the file fetch carries none and goes only to a path on the provider's own host.
func downloadWithoutKey(t *testing.T) {
	gw, p := newFileFixture(t, nil)
	fetch := func(wantStatus int, wantError, what string) []byte {
		t.Helper()
		request, _ := http.NewRequest("POST", "http://"+gw.address+"/v1/call/tavily/fetch", strings.NewReader(`{"issue":"TGT-12","attachment":"85-1"}`))
		request.Header.Set("Authorization", "Bearer "+testToken)
		request.Header.Set("Accept", "application/octet-stream")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		expect(t, []any{response.StatusCode, response.Header.Get("X-Fleet-Error")}, []any{wantStatus, wantError}, what)
		return data
	}
	if data := fetch(200, "", "download"); !bytes.Equal(data, blobBytes) {
		t.Fatalf("download: %d bytes", len(data))
	}
	for _, link := range []string{"http://other/x", "//other/x", "blob/85-1"} {
		p.link = link
		fetch(502, "provider-body", link)
	}
	p.link, p.blobStatus = "/blob/85-1", 302
	fetch(502, "provider-redirect", "redirect")
	_, fetches := p.seen()
	expect(t, []any{fetches, p.other.Load()}, []any{[]string{"", ""}, 0}, "authorization of file fetches, requests elsewhere")
}

func testProviderCatalogue(t *testing.T) map[string]map[string]any {
	t.Helper()
	src, err := os.ReadFile("../coordinator/providers.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, _ := strings.Cut(string(src), "const providersJSON = `")
	text, _, _ = strings.Cut(text, "`")
	var catalogue map[string]map[string]any
	if err := json.Unmarshal([]byte(text), &catalogue); err != nil {
		t.Fatal(err)
	}
	return catalogue
}

func forgeHygieneCalls(t *testing.T) {
	catalogue := testProviderCatalogue(t)
	const key = "invented-forge-administrator-key"
	for _, c := range []struct {
		provider, method, readPath, writePath, selector, changes, identity string
	}{
		{contract.GitHubHygiene, "PATCH", "/repos/invented/repository", "/repositories/12", `"owner":"invented","repo":"repository"`,
			`"delete_branch_on_merge":true`, `"full_name":"invented/repository"`},
		{contract.GitLabHygiene, "PUT", "/api/v4/projects/invented%2Fgroup%2Frepository", "/api/v4/projects/12", `"project":"invented/group/repository"`,
			`"only_allow_merge_if_pipeline_succeeds":true,"remove_source_branch_after_merge":true`, `"path_with_namespace":"invented/group/repository"`},
	} {
		t.Run(c.provider, func(t *testing.T) {
			var gets, writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("missing dedicated provider credential")
				}
				if r.Method == "GET" {
					if r.URL.EscapedPath() != c.readPath {
						t.Errorf("unexpected read path: %s", r.URL.EscapedPath())
					}
					gets.Add(1)
					io.WriteString(w, `{"id":12,`+c.identity+`,`+c.changes+`,"runners_token":"invented-secret"}`)
					return
				}
				writes.Add(1)
				body, _ := io.ReadAll(r.Body)
				if r.Method != c.method || r.URL.EscapedPath() != c.writePath || string(body) != "{"+c.changes+"}" {
					t.Errorf("unexpected write: %s %s %s", r.Method, r.URL.EscapedPath(), body)
				}
				io.WriteString(w, `{"runners_token":"invented-secret"}`)
			}))
			t.Cleanup(server.Close)
			f := newFixture(t, server.URL, "invented-unused-fixture-key")
			entry := catalogue[c.provider]
			entry["baseUrl"] = server.URL
			f.write(map[string]any{
				"schema": 2, "generated_ms": 1,
				"providers": map[string]any{c.provider: entry},
				"connections": map[string]any{c.provider: map[string]any{"provider": c.provider, "intake": "all",
					"tools": []string{contract.HygieneRead, contract.HygieneEnable},
					"keys":  []map[string]string{{"id": fp(key), "state": "active"}}}},
				"tokens": []map[string]any{
					{"sha256": sha(testToken), "executionId": "worker", "directedBy": "owner@example.invalid", "projectId": "invented", "connections": []string{c.provider}},
					{"sha256": sha("invented-service-run"), "executionId": c.provider + "-read:fixture", "systemActor": "coordinator", "projectId": "invented", "connections": []string{c.provider}},
				},
				"usageTokenSha256": sha("usage-token"),
			})
			keyDir := filepath.Join(f.dir, "keys", c.provider)
			if err := os.MkdirAll(keyDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(keyDir, fp(key)), []byte(key+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.adoptWritten()

			call := func(tool, token, args string, want int) map[string]any {
				t.Helper()
				status, _, reply := f.raw("POST", "/v1/call/"+c.provider+"/"+tool, "Bearer "+token, args)
				if status != want {
					t.Fatalf("%s: HTTP %d, want %d", tool, status, want)
				}
				return reply
			}
			read := "{" + c.selector + "}"
			write := `{"repository_id":12,` + c.changes + "}"
			const service = "invented-service-run"
			call(contract.HygieneRead, testToken, read, 404)
			call(contract.HygieneEnable, testToken, write, 404)
			call(contract.HygieneEnable, service, `{"repository_id":12,`+c.changes+`,"visibility":"public"}`, 400)
			call(contract.HygieneEnable, service, strings.Replace(write, "true", "false", 1), 400)
			call(contract.HygieneEnable, service, "{"+c.selector+","+c.changes+"}", 400)
			reply := call(contract.HygieneRead, service, read, 200)
			if reply["id"] != float64(12) || reply["runners_token"] != nil {
				t.Fatal("forge readback omitted identity or exposed an unrelated field")
			}
			call(contract.HygieneEnable, service, write, 200)
			if gets.Load() != 1 || writes.Load() != 1 {
				t.Fatalf("provider received %d reads and %d writes, expected one each", gets.Load(), writes.Load())
			}
		})
	}
}

func gitLabMergeSettings(t *testing.T) {
	const operation = "project_settings_update"
	const key = "invented-gitlab-key"
	const changes = `"allow_merge_on_skipped_pipeline":false,"only_allow_merge_if_pipeline_succeeds":true,"remove_source_branch_after_merge":true`
	paths := []string{"/api/v4/projects/12", "/api/v4/projects/invented%2Fgroup%2Frepository"}
	var writes, endReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.RequestURI() == "/api/v4/personal_access_tokens/self" && r.Header.Get("Authorization") == "Bearer "+key {
			if endReads.Add(1) == 1 {
				w.WriteHeader(503)
			}
			io.WriteString(w, `{"id":4,"name":"invented name","scopes":["api"],"expires_at":"2027-01-20"}`)
			return
		}
		i := int(writes.Add(1)) - 1
		body, _ := io.ReadAll(r.Body)
		if i >= len(paths) || r.Method != http.MethodPut || r.URL.RequestURI() != paths[i] ||
			r.Header.Get("Authorization") != "Bearer "+key || string(body) != "{"+changes+"}" {
			t.Errorf("unexpected GitLab request: %s %s %s", r.Method, r.URL.RequestURI(), body)
		}
		io.WriteString(w, `{"id":12,"runners_token":"invented-secret"}`)
	}))
	t.Cleanup(server.Close)
	f := newFixture(t, server.URL, key)
	entry := testProviderCatalogue(t)["gitlab"]
	entry["baseUrl"] = server.URL
	snapshot := testSnapshot(server.URL, []keyState{{key, "active"}}, []string{testToken}, "all")
	snapshot["providers"] = map[string]any{"gitlab": entry}
	connection := snapshot["connections"].(map[string]any)["tavily"].(map[string]any)
	connection["provider"] = "gitlab"
	connection["tools"] = []string{"projects_search"}
	f.write(snapshot)
	f.adoptWritten()

	call := func(body string, want int) {
		t.Helper()
		status, _, reply := f.raw("POST", "/v1/call/tavily/"+operation, "Bearer "+testToken, body)
		if status != want || want == 400 && reply["error"] != "bad-request" || want == 200 && len(reply) != 0 {
			t.Fatalf("settings update %s: HTTP %d %v, want HTTP %d without runner token", body, status, reply, want)
		}
	}
	call(`{"project_id":12,`+changes+"}", 404)
	connection["tools"] = []string{operation}
	f.write(snapshot)
	f.adoptWritten()

	for _, args := range []string{
		`{"project_id":12,"visibility":"public",` + changes + "}",
		`{"project_id":12,"api_key":"invented-other-key",` + changes + "}",
		`{"project_id":12,"allow_merge_on_skipped_pipeline":"false"}`,
		`{"project_id":12,"remove_source_branch_after_merge":null}`,
		`{"project_id":12}`,
		"{" + changes + "}",
		`{"project_id":"invented/repository",` + changes + "}",
		`{"project_id":"invented%2F..%2Frepository",` + changes + "}",
		`{"project_id":"invented%252Frepository",` + changes + "}",
		`{"project_id":"invented%00%2Frepository",` + changes + "}",
		`{"project_id":"12?visibility=public",` + changes + "}",
	} {
		call(args, 400)
	}
	call(`{"project_id":12,`+changes+"}", 200)
	call(`{"project_id":"invented%2Fgroup%2Frepository",`+changes+"}", 200)
	expect(t, writes.Load(), 2, "provider writes")
	// The key's end day is read once a day; a failed read is repeated at the next report.
	for _, want := range []map[string]any{{"unknown": "usage HTTP 503"}, {"expiresAt": "2027-01-20"}, {"expiresAt": "2027-01-20"}} {
		want["connection"], want["key"], want["usage"] = "tavily", fp(key), nil
		_, _, report := f.raw("GET", "/v1/usage", "Bearer usage-token", "")
		expect(t, report["ends"], []any{want}, "the key's end day")
		expect(t, report["keys"], []any{}, "no usage reading of a GitLab key")
	}
	expect(t, endReads.Load(), 2, "reads of the end day")
}

// A run reads only the Bugsink project that its Fleet project names.
func projectErrors(t *testing.T) {
	catalogue := testProviderCatalogue(t)
	const issue, event = "0f8fad5b-d9cb-469f-a165-70867728950e", "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	var first atomic.Value
	first.Store("other")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/api/canonical/0/projects/":
			fmt.Fprintf(w, `{"results":[{"id":3,"name":%q}],"next":"https://fixture.invalid/api/canonical/0/projects/?cursor=next"}`, first.Load())
		case "/api/canonical/0/projects/?cursor=next":
			io.WriteString(w, `{"results":[{"id":7,"name":"mapped"}],"next":null}`)
		case "/api/canonical/0/issues/?project=7&state=all&sort=last_seen&order=desc":
			io.WriteString(w, `{"results":[{"project":7,"title":"mapped issue"}]}`)
		case "/api/canonical/0/issues/" + issue + "/":
			io.WriteString(w, `{"project":7,"title":"mapped issue"}`)
		case "/api/canonical/0/events/" + event + "/":
			io.WriteString(w, `{"project":3,"data":"out of scope"}`)
		default:
			t.Errorf("unexpected provider call: %s", r.URL.RequestURI())
			http.NotFound(w, r)
		}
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
	const unmapped = "invented-unmapped-token"
	snap["tokens"] = []map[string]any{
		{"sha256": sha(testToken), "executionId": "exec-1", "projectId": "fleet", "connections": []string{}, "bugsinkProjects": []string{"mapped"}},
		{"sha256": sha(unmapped), "executionId": "exec-2", "projectId": "other", "connections": []string{}},
	}
	gw.write(snap)
	gw.adoptWritten()
	for _, c := range []struct {
		token, tool, body string
		status            int
	}{
		{testToken, "projects", `{}`, 200},
		{testToken, "issues", `{"project":7,"state":"all"}`, 200},
		{testToken, "issues", `{"project":"3","state":"all"}`, 403},
		{testToken, "issue_get", `{"issue":"` + issue + `"}`, 200},
		{testToken, "event_get", `{"event":"` + event + `"}`, 403},
		{testToken, "event_stacktrace", `{"event":"` + event + `"}`, 403},
		{testToken, "issue_get", `{"issue":"../projects"}`, 400},
		{unmapped, "projects", `{}`, 403},
	} {
		status, _, response := gw.raw("POST", "/v1/call/bugsink/"+c.tool, "Bearer "+c.token, c.body)
		if status != c.status {
			t.Fatalf("%s %s: %d %v, want %d", c.tool, c.body, status, response, c.status)
		}
		if c.tool == "projects" && status == 200 {
			expect(t, response["results"], []any{map[string]any{"id": 7, "name": "mapped"}}, "project list")
		}
	}
	first.Store("mapped")
	if status, _, _ := gw.raw("POST", "/v1/call/bugsink/issue_get", "Bearer "+testToken, `{"issue":"`+issue+`"}`); status != 403 {
		t.Fatalf("a name that two Bugsink projects share: %d", status)
	}
}

// A crafted id must not reach another provider route with Fleet's key.
func pathValues(t *testing.T) {
	model := "^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$"
	tl := tool{Path: "/models/{model}", PathPatterns: map[string]string{"model": model}}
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
}

type artifactRoundTrip func(*http.Request) (*http.Response, error)

func (send artifactRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return send(r) }

func githubActionsArtifacts(t *testing.T) {
	const (
		key      = "invented-actions-key"
		run      = "/repos/octo-org/octo-docs/actions/runs/2332938/artifacts?per_page=100"
		download = "/repos/octo-org/octo-docs/actions/artifacts/11/zip"
		signed   = "https://productionresultssa0.blob.core.windows.net/artifact?sig=invented"
		listArgs = `{"owner":"octo-org","repo":"octo-docs","run_id":"2332938"}`
		zipArgs  = `{"owner":"octo-org","repo":"octo-docs","artifact_id":"11"}`
	)
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, "invented artifact"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := &config{Snapshot: filepath.Join(dir, "snapshot.json"), KeysDir: filepath.Join(dir, "keys"),
		StateDir: filepath.Join(dir, "state"), requestTimeout: time.Second}
	f := &fixture{t: t, dir: dir, config: cfg}
	granted := []string{"run_artifacts", "artifact_download"}
	f.write(map[string]any{
		"schema": 2, "generated_ms": 1,
		"providers": map[string]any{"github": testProviderCatalogue(t)["github"]},
		"connections": map[string]connection{
			"github": {Provider: "github", Intake: "all", Tools: granted,
				Keys:   []contract.GatewayKey{{Id: fp(key), State: "active"}},
				Limits: &contract.GatewayLimits{ReplyBytes: ptr(int64(archive.Len()))}},
			"github-list-only": {Provider: "github", Intake: "all", Tools: []string{"run_artifacts"},
				Keys: []contract.GatewayKey{{Id: fp(key), State: "active"}}},
		},
		"tokens": []contract.GatewayRunToken{
			{Sha256: sha(testToken), ExecutionId: "artifact-reader", Connections: []string{"github", "github-list-only"}},
			{Sha256: sha("invented-ungranted"), ExecutionId: "other-run"},
		},
	})
	keyDir := filepath.Join(cfg.KeysDir, "github")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, fp(key)), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := newGateway(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, tool, token, args     string
		api, storage, want          int
		location, mediaType, output string
		length                      int64
		connection                  string
	}{
		{name: "list", tool: "run_artifacts", args: listArgs, api: 200, want: 200},
		{name: "no connection grant", token: "invented-ungranted", want: 403},
		{name: "no tool grant", connection: "github-list-only", want: 404},
		{name: "invalid artifact ID", args: strings.Replace(zipArgs, "11", "../11", 1), want: 400},
		{name: "expired", api: 410, want: 410},
		{name: "unexpected API success", api: 200, want: 502},
		{name: "ZIP bytes", api: 302, location: signed, storage: 200, mediaType: "application/zip", want: 200},
		{name: "octet-stream ZIP", api: 302, location: signed, storage: 200, mediaType: "application/octet-stream", want: 200},
		{name: "missing redirect", api: 302, want: 502},
		{name: "untrusted host", api: 302, location: "https://arbitrary.blob.core.windows.net/file", want: 502},
		{name: "suffix lookalike", api: 302, location: "https://productionresultssa0.blob.core.windows.net.example.invalid/file", want: 502},
		{name: "non-HTTPS storage", api: 302, location: strings.Replace(signed, "https:", "http:", 1), want: 502},
		{name: "user info", api: 302, location: strings.Replace(signed, "https://", "https://invented@", 1), want: 502},
		{name: "nonstandard port", api: 302, location: strings.Replace(signed, ".net/", ".net:444/", 1), want: 502},
		{name: "second redirect", api: 302, location: signed, storage: 302, want: 502},
		{name: "storage unauthorized", api: 302, location: signed, storage: 401, want: 502},
		{name: "wrong type", api: 302, location: signed, storage: 200, mediaType: "text/html", want: 502},
		{name: "invalid ZIP", api: 302, location: signed, storage: 200, mediaType: "application/zip", output: "<html>", want: 502},
		{name: "over reported limit", api: 302, location: signed, storage: 200, mediaType: "application/zip", length: int64(archive.Len() + 1), want: 413},
		{name: "over streamed limit", api: 302, location: signed, storage: 200, mediaType: "application/zip", length: -1, output: archive.String() + "x", want: 413},
	} {
		t.Run(c.name, func(t *testing.T) {
			toolName, args, token := c.tool, c.args, c.token
			if toolName == "" {
				toolName = "artifact_download"
			}
			if args == "" {
				args = zipArgs
			}
			if token == "" {
				token = testToken
			}
			var apiCalls, storageCalls int
			g.client.Transport = artifactRoundTrip(func(r *http.Request) (*http.Response, error) {
				response := &http.Response{Header: make(http.Header), ContentLength: -1}
				var output string
				switch r.URL.Hostname() {
				case "api.github.com":
					apiCalls++
					wantPath := download
					if toolName == "run_artifacts" {
						wantPath = run
						// The field names and IDs are from GitHub's documented run-artifacts reply.
						output = `{"total_count":1,"artifacts":[{"id":11,"name":"Rails","size_in_bytes":556,"expired":false,"workflow_run":{"id":2332938}}]}`
					}
					if r.Method != http.MethodGet || r.URL.RequestURI() != wantPath || r.Header.Get("Authorization") != "Bearer "+key {
						t.Error("incorrect GitHub request")
					}
					response.StatusCode = c.api
					response.Header.Set("Location", c.location)
				default:
					storageCalls++
					if r.Method != http.MethodGet || r.URL.String() != signed || r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
						t.Error("unexpected storage request or forwarded headers")
					}
					response.StatusCode = c.storage
					response.Header.Set("Location", "https://other.actions.githubusercontent.com/next")
					response.Header.Set("Content-Type", c.mediaType)
					response.ContentLength = c.length
					output = c.output
					if output == "" {
						output = archive.String()
					}
				}
				if response.StatusCode == 0 {
					t.Error("request reached an unexpected upstream")
					response.StatusCode = 400
				}
				response.Body = io.NopCloser(strings.NewReader(output))
				return response, nil
			})
			connectionName := c.connection
			if connectionName == "" {
				connectionName = "github"
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/call/"+connectionName+"/"+toolName, strings.NewReader(args))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, req)
			if w.Code != c.want || (apiCalls == 1) != (c.api != 0) || (storageCalls == 1) != (c.storage != 0) || apiCalls > 1 || storageCalls > 1 {
				t.Fatalf("status %d, want %d, API calls %d, storage calls %d, reply %s", w.Code, c.want, apiCalls, storageCalls, w.Body)
			}
			if strings.Contains(w.Body.String(), "sig=invented") || strings.Contains(w.Body.String(), key) {
				t.Fatal("reply contains credential material")
			}
			if w.Code == http.StatusOK && toolName == "run_artifacts" && !strings.Contains(w.Body.String(), `"id":11`) {
				t.Fatal("listing did not return the artifact metadata")
			}
			if w.Code == http.StatusOK && toolName == "artifact_download" {
				var got struct {
					ZIP    []byte `json:"zip"`
					Bytes  int    `json:"bytes"`
					SHA256 string `json:"sha256"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !bytes.Equal(got.ZIP, archive.Bytes()) ||
					got.Bytes != archive.Len() || got.SHA256 != sha(archive.String()) {
					t.Fatalf("ZIP, size or digest did not match the provider reply: %v", err)
				}
			}
		})
	}
}

func githubCompareRefs(t *testing.T) {
	entry := testProviderCatalogue(t)["github"]["tools"].(map[string]any)["compare_commits"]
	data, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var compare tool
	if err := json.Unmarshal(data, &compare); err != nil {
		t.Fatal(err)
	}
	// Refs from the Fleet checkout used to verify this change.
	const (
		tag           = "v1.261226.59"
		tagSHA        = "7a33bce75c7c8352db05fe2c083177ff3816e91f"
		mainSHA       = "700c307e2497ac92f76b6daf2b9b5d125102062a"
		branch        = "fleet/3e187f25-5720-4cd4-aa02-0c5f5f946ff7"
		escapedBranch = "fleet%2F3e187f25-5720-4cd4-aa02-0c5f5f946ff7"
	)
	for _, c := range []struct {
		base, head, comparison, rejectedField string
	}{
		{tag, "main", tag + "...main", ""},
		{tag, branch, tag + "..." + escapedBranch, ""},
		{branch, tag, escapedBranch + "..." + tag, ""},
		{tagSHA, mainSHA, tagSHA + "..." + mainSHA, ""},
		{"refs/../main", "main", "", "base"},
		{tag, "main...other", "", "head"},
		{tag, "fleet%2Fbranch", "", "head"},
		{tag, "main?per_page=100", "", "head"},
	} {
		args, err := json.Marshal(map[string]string{"owner": "taskqorg", "repo": "fleet", "base": c.base, "head": c.head})
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(args, &body); err != nil {
			t.Fatal(err)
		}
		path, err := fillPath(compare, body)
		if c.rejectedField != "" {
			if err == nil || path != "" || !strings.Contains(err.Error(), fmt.Sprintf("invalid path argument %q", c.rejectedField)) {
				t.Errorf("%q vs %q: path %q, error %v, want refusal for %s", c.base, c.head, path, err, c.rejectedField)
			}
			continue
		}
		if want := "/repos/taskqorg/fleet/compare/" + c.comparison + "?per_page=1"; err != nil || path != want {
			t.Errorf("%q vs %q: path %q, error %v, want %q", c.base, c.head, path, err, want)
		}
	}
}

type fileProvider struct {
	url        string
	lock       sync.Mutex
	uploads    []string // SHA-256 of each file read
	fetches    []string // Authorization of each file fetch
	other      atomic.Int32
	link       string // the file address in the lookup reply
	blobStatus int
	onUpload   func(w http.ResponseWriter, read func()) // read() reads the multipart
}

var blobBytes = []byte(strings.Repeat("invented file bytes ", 50))

func newFileProvider(t *testing.T) *fileProvider {
	p := &fileProvider{link: "/blob/85-1?sign=invented", blobStatus: 200}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/attachments"):
			read := func() {
				hash := sha256.New()
				if reader, err := r.MultipartReader(); err == nil {
					if part, err := reader.NextPart(); err == nil {
						io.Copy(hash, part)
					}
				}
				p.lock.Lock()
				p.uploads = append(p.uploads, hex.EncodeToString(hash.Sum(nil)))
				p.lock.Unlock()
			}
			if p.onUpload != nil {
				p.onUpload(w, read)
				return
			}
			read()
			io.WriteString(w, `[{"id":"85-1","name":"stored","size":1,"mimeType":"image/png"}]`)
		case strings.Contains(r.URL.Path, "/meta/"):
			if r.Header.Get("Authorization") != "Bearer invented-key-a" {
				t.Error("the lookup lacked the key")
			}
			json.NewEncoder(w).Encode(map[string]any{"id": "85-1", "name": "a.png", "size": len(blobBytes), "mimeType": "image/png", "url": p.link})
		case r.URL.Path == "/blob/85-1":
			p.lock.Lock()
			p.fetches = append(p.fetches, r.Header.Get("Authorization"))
			p.lock.Unlock()
			w.Header().Set("Location", "/elsewhere")
			w.Header().Set("Content-Length", strconv.Itoa(len(blobBytes)))
			w.WriteHeader(p.blobStatus)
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

func (p *fileProvider) seen() (uploads, fetches []string) {
	p.lock.Lock()
	defer p.lock.Unlock()
	return append([]string(nil), p.uploads...), append([]string(nil), p.fetches...)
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

func lastLine(t *testing.T, gw *fixture) map[string]any {
	t.Helper()
	lines, _ := gw.spool()
	if len(lines) == 0 {
		t.Fatal("no spool line")
	}
	return lines[len(lines)-1]
}

// Requirement: §9 key scan finds a value wherever the reads split it, also over several short reads.
// Risk: a value cut by a read boundary, or spread over reads shorter than itself, passes the scan.
func keySplitAcrossReads(t *testing.T) {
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
