package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHandoffActualGatewayUncachedAndProjectGrant(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	h := e.ownerHeaders()
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, h, &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{"fleet"}}}, h, &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-personal-token"}, h, &ignored)
	const head = "0123456789abcdef0123456789abcdef01234567"
	const old = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var calls atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/call/github/pull_get" {
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		n := calls.Add(1)
		w.Header().Set("X-Fleet-Call-Id", fmt.Sprintf("handoff-test-%d", n))
		if n == 3 {
			w.Header().Set("X-Fleet-Outcome", "error")
			w.Header().Set("X-Fleet-Error", "unknown-tool")
			w.WriteHeader(403)
			fmt.Fprint(w, `{}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, head)
	}))
	defer gw.Close()
	t.Setenv("FLEET_GATEWAY_URL", gw.URL)
	args := map[string]string{"owner": "org", "repo": "repo", "number": "23"}
	key, err := githubReadKey("pull_get", args)
	if err != nil {
		t.Fatal(err)
	}
	cacheKey := "key github fleet " + key
	githubMu.Lock()
	githubCache[cacheKey] = githubCached{at: time.Now(), body: []byte(`{"number":23,"state":"open","head":{"sha":"` + old + `","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`)}
	githubMu.Unlock()
	t.Cleanup(func() { githubMu.Lock(); delete(githubCache, cacheKey); githubMu.Unlock() })
	for i := 0; i < 2; i++ {
		got, err := observeHandoffGitHubPR(e.ctx, e.app, "fleet", "org", "repo", "fleet/branch", 23)
		if err != nil || got.Head != head || got.ObservedAt.IsZero() {
			t.Fatalf("read %d: %+v %v", i, got, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("expected two gateway reads, got %d", calls.Load())
	}
	got, err := observeHandoffGitHubPR(e.ctx, e.app, "other-project", "org", "repo", "fleet/branch", 23)
	if err == nil || got.Head != "" || calls.Load() != 2 {
		t.Fatalf("ungranted project: %+v %v, calls %d", got, err, calls.Load())
	}
	got, err = observeHandoffGitHubPR(e.ctx, e.app, "fleet", "org", "repo", "fleet/branch", 23)
	if err == nil || got.Head != "" || !strings.Contains(err.Error(), "not granted") || calls.Load() != 3 {
		t.Fatalf("gateway refusal: %+v %v, calls %d", got, err, calls.Load())
	}
}
