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

// GitHub reads go on when the hourly installation token ends, and no App credential shows in a reply or the spool.
func githubAppReads(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	value := githubapp.Prefix + "123:456:" + base64.StdEncoding.EncodeToString(pemKey)
	const pullPath = "/repos/taskqorg/example/pulls/3"
	var mints, reads, rejected atomic.Int32
	var mintDown, tooWide atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/app/installations/456/access_tokens" {
			if r.Method != http.MethodPost || !validFixtureAppJWT(auth, &key.PublicKey) {
				t.Error("the installation exchange did not use the App's signed JWT")
			}
			n := mints.Add(1)
			if mintDown.Load() {
				http.Error(w, auth, http.StatusServiceUnavailable) // the JWT must stay out of replies and spool
				return
			}
			var narrow struct {
				Repositories []string
				Permissions  map[string]string
			}
			if json.NewDecoder(r.Body).Decode(&narrow); len(narrow.Repositories) > 0 { // repo_read_token
				if len(narrow.Permissions) != 1 || narrow.Permissions["contents"] != "read" {
					t.Errorf("asked for %v", narrow.Permissions)
				}
				w.WriteHeader(map[bool]int{true: http.StatusCreated, false: http.StatusUnprocessableEntity}[narrow.Repositories[0] == "example"])
				reply := githubAppToken{Value: "invented-repository-token", ExpiresAt: time.Now().Add(time.Hour), Permissions: map[string]string{"contents": "read", "metadata": "read"}}
				if tooWide.Load() {
					reply.Permissions["actions"] = "read"
				}
				reply.Repositories = append(reply.Repositories, struct {
					FullName string `json:"full_name"`
				}{"taskqorg/example"})
				json.NewEncoder(w).Encode(reply)
				return
			}
			permissions := map[string]string{"metadata": "read", "contents": "read", "pull_requests": "read", "checks": "read", "actions": "read", "statuses": "read"}
			if tooWide.Load() {
				permissions["contents"] = "write"
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(githubAppToken{Value: fmt.Sprintf("invented-installation-%d", n), ExpiresAt: time.Now().Add(time.Hour), Permissions: permissions})
			return
		}
		reads.Add(1)
		if n := mints.Load(); r.URL.Path != pullPath || auth != fmt.Sprintf("invented-installation-%d", n) {
			t.Errorf("read of %s did not use the current installation token", r.URL.Path)
		} else if n <= rejected.Load() {
			w.WriteHeader(http.StatusUnauthorized)
		}
		json.NewEncoder(w).Encode(map[string]string{"title": "Example pull request", "echo": auth})
	}))
	defer provider.Close()

	dir := t.TempDir()
	cfg := &config{Snapshot: filepath.Join(dir, "snapshot.json"), KeysDir: filepath.Join(dir, "connections"),
		StateDir: filepath.Join(dir, "state"), requestTimeout: 5 * time.Second}
	const connectionName = "github-taskqorg"
	keyDir, appID := filepath.Join(cfg.KeysDir, connectionName), fp(value)
	sealed, err := githubapp.Seal(dir, appID, value)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(keyDir, 0o700)
	if err := os.WriteFile(filepath.Join(keyDir, appID), []byte(sealed), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := &fixture{t: t, dir: dir, config: cfg}
	fixture.write(contract.GatewaySnapshot{
		Schema: 2, GeneratedMs: nowMs(),
		Providers: map[string]contract.GatewayProvider{"github": {BaseUrl: provider.URL, Tools: map[string]contract.GatewayTool{
			"pull_get":        {Method: http.MethodGet, Path: pullPath, Idempotent: true},
			"repo_read_token": {Method: http.MethodGet, Path: "/repos/{owner}/{repo}", Idempotent: true, CoordinatorRequires: new("pull_get"), ServiceActor: new("coordinator")}}}},
		Connections: map[string]contract.GatewayConnection{connectionName: {Provider: "github", Tools: []string{"pull_get"}, Intake: "all",
			Keys: []contract.GatewayKey{{Id: appID, Kind: ptr(githubapp.Kind), State: "active"}}}},
		Tokens: []contract.GatewayRunToken{{Sha256: sha(testToken), ExecutionId: "invented-run", Connections: []string{connectionName}},
			{Sha256: sha("invented-coordinator"), ExecutionId: "github-read:1", ProjectId: "invented", SystemActor: new("coordinator"), Connections: []string{connectionName}}},
	})
	g, err := newGateway(cfg)
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantError string, wantMints, wantReads int32) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/call/"+connectionName+"/pull_get", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		expect(t, []any{w.Header().Get("X-Fleet-Error"), mints.Load(), reads.Load()}, []any{wantError, wantMints, wantReads}, "cause, token exchanges, reads")
		lines, spool := fixture.spool()
		for _, secret := range []string{"invented-installation-", sealed, "eyJhbGciOiJSUzI1Ni"} {
			if strings.Contains(spool+w.Body.String(), secret) {
				t.Error("credential appeared in the gateway response or spool")
			}
		}
		if wantError == "" && !strings.Contains(w.Body.String(), "Example pull request") {
			t.Errorf("the read returned %s", w.Body)
		}
		if wantError != "" && field(lines[len(lines)-1], "keyProblem", "status") == nil && field(lines[len(lines)-1], "keyProblem", "key") == nil {
			t.Error("a stopped App key opened no Problem")
		}
	}
	// The coordinator alone gets a token, it reads one repository of the owner asked for, and it stays out of the spool.
	repository := func(bearer, owner, repo, wantError string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/call/"+connectionName+"/repo_read_token", strings.NewReader(`{"owner":"`+owner+`","repo":"`+repo+`"}`))
		req.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		expect(t, []any{w.Header().Get("X-Fleet-Error"), strings.Contains(w.Body.String(), "invented-repository-token")}, []any{wantError, wantError == ""}, "cause, token answered")
		if lines, spool := fixture.spool(); strings.Contains(spool, "invented-repository-token") || field(lines[len(lines)-1], "keyProblem", "key") != nil {
			t.Error("the spool holds the token, or a refused repository counts against the App key")
		}
	}
	repository("invented-coordinator", "taskqorg", "example", "")
	repository(testToken, "taskqorg", "example", "unknown-tool")
	repository("invented-coordinator", "taskqorg", "uncovered", "not-granted")
	repository("invented-coordinator", "elsewhere", "example", "github-app-permission-mismatch")
	tooWide.Store(true)
	repository("invented-coordinator", "taskqorg", "example", "github-app-permission-mismatch")
	tooWide.Store(false)
	mintDown.Store(true)
	repository("invented-coordinator", "taskqorg", "example", "provider-unreachable") // the host tries again; the key is not at fault
	mintDown.Store(false)
	mints.Store(0)
	check("", 1, 1)
	check("", 1, 2)
	rejected.Store(1) // the installation token ended
	check("", 2, 4)
	rejected.Store(3)
	check("github-app-token-rejected", 3, 6)
	tooWide.Store(true)
	check("github-app-permission-mismatch", 4, 6)
	mintDown.Store(true)
	check("github-app-mint-failed", 5, 6)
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
