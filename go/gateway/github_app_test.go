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
	"maps"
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
			permissions := maps.Clone(githubReadPermissions)
			if mintMode.Load() == 1 {
				permissions["contents"] = "write"
			} else if mintMode.Load() == 3 {
				delete(permissions, "actions")
			} else if mintMode.Load() == 4 {
				permissions["issues"] = "read"
			}
			expires := time.Now().Add(time.Hour)
			if n == 2 {
				expires = time.Now().Add(time.Minute)
			}
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(githubAppToken{Value: fmt.Sprintf("invented-installation-%d", n), ExpiresAt: expires, Permissions: permissions})
		case "/repos/taskqorg/example/pulls/3":
			reads.Add(1)
			n := mints.Load()
			if r.Method != http.MethodGet || auth != fmt.Sprintf("invented-installation-%d", n) {
				t.Error("the read did not use the current installation token")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if stopped := reject.Load(); stopped == n || stopped == -1 {
				w.WriteHeader(http.StatusUnauthorized)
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
			"pull_get": {Method: http.MethodGet, Path: "/repos/taskqorg/example/pulls/3", Idempotent: true},
		}}},
		Connections: map[string]contract.GatewayConnection{connectionName: {
			Provider: "github", Tools: []string{"pull_get"}, Intake: "all",
			Keys: []contract.GatewayKey{{Id: fp(personal), State: "active"}, {Id: appID, Kind: ptr(githubapp.Kind), State: "active"}},
		}},
		Tokens: []contract.GatewayRunToken{{Sha256: sha(testToken), ExecutionId: "invented-run", Connections: []string{connectionName}}},
	}
	fixture := &fixture{t: t, dir: dir, config: cfg}
	fixture.write(snap)
	g, err := newGateway(cfg)
	if err != nil {
		t.Fatal(err)
	}

	check := func(wantCode int, wantError string, wantMints, wantReads int32) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/call/"+connectionName+"/pull_get", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != wantCode || w.Header().Get("X-Fleet-Error") != wantError || mints.Load() != wantMints || reads.Load() != wantReads {
			t.Fatalf("response HTTP %d cause %q, mints %d, reads %d, want HTTP %d cause %q, mints %d, reads %d",
				w.Code, w.Header().Get("X-Fleet-Error"), mints.Load(), reads.Load(), wantCode, wantError, wantMints, wantReads)
		}
		if wantCode == http.StatusOK && !strings.Contains(w.Body.String(), `"title":"Example pull request"`) {
			t.Error("the gateway did not return the requested pull request")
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

	check(200, "", 1, 1)
	check(200, "", 1, 2)
	reject.Store(1)
	line := check(200, "", 2, 4)
	expect(t, line["retriedAfterStatus"], 401, "401 refresh recorded")
	check(200, "", 3, 5) // token 2 is inside the early-refresh window

	reject.Store(-1)
	line = check(502, "github-app-token-rejected", 4, 7)
	expect(t, field(line, "keyProblem", "status"), 401, "second 401 makes an active key Problem")
	expect(t, line["disabled"], nil, "the long-lived credential remains active")
	expect(t, line["retriedAfterStatus"], 401, "only one read retry on 401")

	reject.Store(0)
	for idx, mode := range []int32{1, 3, 4} {
		mintMode.Store(mode)
		line = check(502, "github-app-permission-mismatch", 5+int32(idx), 7)
		expect(t, field(line, "keyProblem", "key"), appID, "permission mismatch is visible")
	}
	mintMode.Store(2)
	line = check(502, "github-app-mint-failed", 8, 7)
	expect(t, field(line, "keyProblem", "status"), 503, "mint refusal is visible")
	mintMode.Store(0)
	check(200, "", 9, 8)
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
