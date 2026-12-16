package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

type deliveryCITransport func(*http.Request) (*http.Response, error)

func (f deliveryCITransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDeliveryJobExcerptRequiresCoordinatorGrantAndRedactsSignedTrace(t *testing.T) {
	source, err := os.ReadFile("../coordinator/providers.go")
	if err != nil {
		t.Fatal(err)
	}
	_, literal, _ := strings.Cut(string(source), "const providersJSON = `")
	literal, _, _ = strings.Cut(literal, "`")
	var providers map[string]contract.GatewayProvider
	if err := json.Unmarshal([]byte(literal), &providers); err != nil {
		t.Fatal(err)
	}

	const key = "invented-ci-gateway-credential"
	const coordinator = "invented-coordinator-ci-token"
	head, branch := strings.Repeat("a", 40), "fleet/invented"
	dir := t.TempDir()
	cfg := &config{Snapshot: filepath.Join(dir, "snapshot.json"), KeysDir: filepath.Join(dir, "keys"),
		StateDir: filepath.Join(dir, "state"), requestTimeout: 5 * time.Second}
	keyDir := filepath.Join(cfg.KeysDir, "github")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, fp(key)), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := contract.GatewaySnapshot{Schema: 2, GeneratedMs: nowMs(),
		Providers: map[string]contract.GatewayProvider{"github": providers["github"]},
		Connections: map[string]contract.GatewayConnection{"github": {Provider: "github", Intake: "all",
			Tools: []string{"run_jobs"}, Keys: []contract.GatewayKey{{Id: fp(key), State: "active"}}}},
		Tokens: []contract.GatewayRunToken{
			{Sha256: sha(coordinator), ExecutionId: "invented-coordinator", ProjectId: "invented", SystemActor: ptr("coordinator"), Connections: []string{"github"}},
			{Sha256: sha(testToken), ExecutionId: "invented-worker", ProjectId: "invented", Connections: []string{"github"}},
		}}
	f := fixture{t: t, dir: dir, config: cfg}
	f.write(snapshot)
	g, err := newGateway(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var logReads int
	g.client.Transport = deliveryCITransport(func(req *http.Request) (*http.Response, error) {
		const base = "https://api.github.com/repos/invented/application"
		const runURL = base + "/actions/runs/12"
		var data string
		resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
		if req.URL.Host == "api.github.com" && req.Header.Get("Authorization") != "Bearer "+key {
			t.Error("forge read did not use the granted credential")
		}
		switch req.URL.String() {
		case base + "/actions/jobs/7":
			data = `{"id":7,"name":"unit","run_id":12,"run_url":"` + runURL + `","head_sha":"` + head + `","status":"completed","conclusion":"failure"}`
		case runURL:
			data = `{"id":12,"head_sha":"` + head + `","head_branch":"` + branch + `","head_repository":{"full_name":"invented/application"}}`
		case base + "/branches/fleet%2Finvented":
			data = `{"name":"` + branch + `","commit":{"sha":"` + head + `"}}`
		case base + "/actions/jobs/7/logs":
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", "https://invented.actions.githubusercontent.com/log")
		case "https://invented.actions.githubusercontent.com/log":
			logReads++
			if req.Header.Get("Authorization") != "" || req.Header.Get("Private-Token") != "" {
				t.Error("a forge credential reached signed storage")
			}
			data = "error: invented regression " + key + "\n"
		default:
			t.Error("unexpected CI diagnostics provider route")
			resp.StatusCode = http.StatusNotFound
		}
		resp.Body = io.NopCloser(strings.NewReader(data))
		return resp, nil
	})
	call := func(token, requestHead string) *httptest.ResponseRecorder {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"owner": "invented", "repo": "application", "host": "github.com",
			"branch": branch, "head": requestHead, "job_id": "7"})
		r := httptest.NewRequest(http.MethodPost, "/v1/call/github/delivery_job_excerpt", strings.NewReader(string(data)))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	if w := call(testToken, head); w.Code == http.StatusOK || logReads != 0 {
		t.Fatalf("ordinary worker invoked a coordinator-only tool: HTTP %d", w.Code)
	}
	if w := call(coordinator, strings.Repeat("b", 40)); w.Code == http.StatusOK || logReads != 0 {
		t.Fatalf("wrong-head job read a log: HTTP %d", w.Code)
	}
	w := call(coordinator, head)
	var got contract.PublishingCILogsReply
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || logReads != 1 ||
		got.HeadSha != head || got.JobId != 7 || !strings.Contains(got.Excerpt, "error: invented regression [REDACTED]") || strings.Contains(w.Body.String(), key) {
		t.Fatalf("expected one verified, redacted job response, HTTP %d, log reads %d", w.Code, logReads)
	}
}
