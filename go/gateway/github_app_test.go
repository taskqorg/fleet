package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/githubapp"
)

// Exercise the admitted HTTP read, including encrypted key loading, GitHub's
// exchange boundary, 401 recovery, and the key Problem line consumed by Fleet.
func TestGitHubAppGatewayRead(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	value := githubapp.Prefix + "123:456:" + base64.StdEncoding.EncodeToString(pemKey)
	const personal = "invented-personal-token"
	const pullPath = "/repos/taskqorg/example/pulls/3"
	const runsPath = "/repos/taskqorg/example/actions/runs"
	const runnerPath = "/orgs/taskqorg/actions/runners"
	var mints, reads, reject atomic.Int32
	var mintMode atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch r.URL.Path {
		case "/app/installations/456/access_tokens":
			if r.Method != http.MethodPost || !validFixtureAppJWT(auth, &key.PublicKey) {
				t.Error("the installation exchange did not use the App's signed JWT")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			n := mints.Add(1)
			if mintMode.Load() == 2 {
				http.Error(w, auth, http.StatusServiceUnavailable) // the JWT must stay out of replies and spool
				return
			}
			permissions := map[string]string{
				"metadata": "read", "contents": "read", "pull_requests": "read",
				"checks": "read", "actions": "read", "statuses": "read",
			}
			if n > 1 { // GitHub grants the runner permission after the first mint.
				permissions["organization_self_hosted_runners"] = "read"
			}
			switch mintMode.Load() {
			case 1:
				permissions["contents"] = "write"
			case 3:
				delete(permissions, "actions")
			case 4:
				permissions["issues"] = "read"
			case 5:
				permissions["organization_self_hosted_runners"] = "write"
			}
			expires := time.Now().Add(time.Hour)
			if n == 2 {
				expires = time.Now().Add(time.Minute)
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(githubAppToken{Value: fmt.Sprintf("invented-installation-%d", n), ExpiresAt: expires, Permissions: permissions})
		case pullPath, runsPath, runnerPath:
			reads.Add(1)
			n := mints.Load()
			if r.Method != http.MethodGet || auth != fmt.Sprintf("invented-installation-%d", n) {
				t.Error("the read did not use the current installation token")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if stopped := reject.Load(); stopped == n || stopped == -1 {
				w.WriteHeader(http.StatusUnauthorized)
			} else if r.URL.Path == runnerPath {
				if n == 1 {
					http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
					return
				}
				fmt.Fprint(w, `{"total_count":1,"runners":[{"id":42,"name":"example-runner"}]}`)
				return
			} else if r.URL.Path == runsPath {
				fmt.Fprint(w, `{"workflow_runs":[{"id":41,"status":"in_progress"}]}`)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"title": "Example pull request", "echo": auth})
		default:
			t.Error("unexpected GitHub route")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()

	dir := t.TempDir()
	cfg := &config{Snapshot: filepath.Join(dir, "snapshot.json"), KeysDir: filepath.Join(dir, "connections"),
		StateDir: filepath.Join(dir, "state"), requestTimeout: 5 * time.Second}
	const connectionName = "github-taskqorg"
	keyDir := filepath.Join(cfg.KeysDir, connectionName)
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	appID := fp(value)
	sealed, err := githubapp.Seal(dir, appID, value)
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{appID: sealed, fp(personal): personal} {
		if err := os.WriteFile(filepath.Join(keyDir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	snap := contract.GatewaySnapshot{
		Schema: 2, GeneratedMs: nowMs(),
		Providers: map[string]contract.GatewayProvider{"github": {BaseUrl: provider.URL, Tools: map[string]contract.GatewayTool{
			"pull_get":         {Method: http.MethodGet, Path: pullPath, Idempotent: true},
			"runs_in_progress": {Method: http.MethodGet, Path: runsPath, Idempotent: true},
			"org_runners":      {Method: http.MethodGet, Path: runnerPath, Idempotent: true, ForbiddenIsCall: ptr(true)},
		}}},
		Connections: map[string]contract.GatewayConnection{connectionName: {
			Provider: "github", Tools: []string{"pull_get", "runs_in_progress", "org_runners"}, Intake: "all",
			Keys:      []contract.GatewayKey{{Id: fp(personal), State: "active"}, {Id: appID, Kind: ptr(githubapp.Kind), State: "active"}},
			KeyPolicy: &contract.GatewayKeyPolicy{FailoverStatuses: []int64{http.StatusForbidden}},
		}},
		Tokens: []contract.GatewayRunToken{{Sha256: sha(testToken), ExecutionId: "invented-run", Connections: []string{connectionName}}},
	}
	fixture := &fixture{t: t, dir: dir, config: cfg}
	fixture.write(snap)
	g, err := newGateway(cfg)
	if err != nil {
		t.Fatal(err)
	}

	check := func(tool string, wantCode int, wantError string, wantMints, wantReads int32) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/call/"+connectionName+"/"+tool, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != wantCode || w.Header().Get("X-Fleet-Error") != wantError || mints.Load() != wantMints || reads.Load() != wantReads {
			t.Fatalf("response HTTP %d cause %q, mints %d, reads %d, want HTTP %d cause %q, mints %d, reads %d",
				w.Code, w.Header().Get("X-Fleet-Error"), mints.Load(), reads.Load(), wantCode, wantError, wantMints, wantReads)
		}
		if wantCode == http.StatusOK {
			var wantBody string
			switch tool {
			case "pull_get":
				wantBody = `"title":"Example pull request"`
			case "runs_in_progress":
				wantBody = `"workflow_runs":[{"id":41,"status":"in_progress"}]`
			case "org_runners":
				wantBody = `"runners":[{"id":42,"name":"example-runner"}]`
			}
			if !strings.Contains(w.Body.String(), wantBody) {
				t.Errorf("the gateway did not return the requested %s data", tool)
			}
		}
		if wantCode == http.StatusForbidden && !strings.Contains(w.Body.String(), "Resource not accessible by integration") {
			t.Error("the gateway did not preserve the runner permission denial")
		}
		lines, spool := fixture.spool()
		if strings.Contains(spool+w.Body.String(), "invented-installation-") || strings.Contains(spool+w.Body.String(), sealed) ||
			strings.Contains(spool+w.Body.String(), "eyJhbGciOiJSUzI1Ni") {
			t.Error("credential appeared in the gateway response or spool")
		}
		line := lines[len(lines)-1]
		expect(t, line["keyFingerprint"], appID, "call used the App key")
		return line
	}

	check("pull_get", 200, "", 1, 1)
	line := check("org_runners", 403, "provider-403", 1, 2)
	expect(t, []any{line["outcome"], line["keyProblem"], line["disabled"]}, []any{"error", nil, nil}, "runner denial affects only the call")
	check("runs_in_progress", 200, "", 1, 3)
	reject.Store(1)
	line = check("pull_get", 200, "", 2, 5)
	expect(t, line["retriedAfterStatus"], 401, "401 refresh recorded")
	check("pull_get", 200, "", 3, 6) // token 2 is inside the early-refresh window

	reject.Store(-1)
	line = check("org_runners", 502, "github-app-token-rejected", 4, 8)
	expect(t, field(line, "keyProblem", "status"), 401, "second 401 makes an active key Problem")
	expect(t, line["disabled"], nil, "the long-lived credential remains active")
	expect(t, line["retriedAfterStatus"], 401, "only one read retry on 401")

	reject.Store(0)
	for idx, mode := range []int32{1, 3, 4, 5} {
		mintMode.Store(mode)
		line = check("pull_get", 502, "github-app-permission-mismatch", 5+int32(idx), 8)
		expect(t, field(line, "keyProblem", "key"), appID, "permission mismatch is visible")
	}
	mintMode.Store(2)
	line = check("pull_get", 502, "github-app-mint-failed", 9, 8)
	expect(t, field(line, "keyProblem", "status"), 503, "mint refusal is visible")
	mintMode.Store(0)
	check("org_runners", 200, "", 10, 9)
	check("pull_get", 200, "", 10, 10)
}

func validFixtureAppJWT(jwt string, key *rsa.PublicKey) bool {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return false
	}
	decode := base64.RawURLEncoding.DecodeString
	header, _ := decode(parts[0])
	claim, _ := decode(parts[1])
	signature, _ := decode(parts[2])
	var claims struct {
		Issuer string `json:"iss"`
		Iat    int64  `json:"iat"`
		Exp    int64  `json:"exp"`
	}
	now := time.Now().Unix()
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return strings.Contains(string(header), `"alg":"RS256"`) && json.Unmarshal(claim, &claims) == nil &&
		claims.Issuer == "123" && claims.Iat <= now && claims.Exp > now && claims.Exp <= now+600 &&
		rsa.VerifyPKCS1v15(key, crypto.SHA256, hash[:], signature) == nil
}
