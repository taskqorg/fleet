package main

import (
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

const (
	damBrowserOrigin = "https://dam.invalid"
	damBrowserToken  = `invented-dam-"token\fixture`
)

// Host readiness reports a failed lookup and recovers on the next probe when
// the coordinator returns a credential that verifies the site-agents identity.
func TestProjectBrowserProductionRetrievalRecovery(t *testing.T) {
	dir := t.TempDir()
	usePrivateBrowserTestNode(t, dir)
	module := filepath.Join(dir, "fixture.cjs")
	noErr(t, os.WriteFile(module, []byte(browserProductionFixture), 0o700))
	t.Setenv("FLEET_BROWSER_BINDINGS", "")
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)

	var requests atomic.Int32
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request contract.BrowserAccessRequest
		if r.Method != http.MethodPost || r.URL.Path != contract.RouteBrowserAccess.Path ||
			r.Header.Get("Authorization") != "Bearer invented-host-token" ||
			json.NewDecoder(r.Body).Decode(&request) != nil || request.ProjectId != contract.ProductionBrowserProject {
			t.Error("unexpected browser credential request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if requests.Add(1) == 1 {
			w.Header().Set("Location", "/access-login?state=invented-private-detail")
			w.WriteHeader(http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(enc(contract.BrowserAccessReply{
			ClientId: "invented-fleet-id", ClientSecret: "invented-fleet-secret",
		})))
	}))
	defer coordinator.Close()

	host := &executor{url: coordinator.URL, token: "invented-host-token"}
	if ready, detail := host.probeProductionBrowser(); ready || detail != "Production browser credential could not be retrieved" {
		t.Fatalf("redirect readiness = %t, %q", ready, detail)
	}
	if ready, detail := host.probeProductionBrowser(); !ready || detail != "" {
		t.Fatalf("recovered readiness = %t, %q", ready, detail)
	}
	if requests.Load() != 2 {
		t.Fatal("expected one credential request per probe")
	}
}

func damBrowserGrant(credential string) M {
	return M{
		"origin": damBrowserOrigin, "accessFile": credential,
		"headers":        M{"X-DAM-Verification-Token": "DAM_VERIFICATION_TOKEN", "X-DAM-Aux": "DAM_AUX_TOKEN"},
		"readinessProbe": M{"path": "/site/verification", "method": "GET", "status": 200},
	}
}

// Requirement: a generic production grant needs an exact HTTPS origin, a complete probe,
// and a private credential reference. Risk: partial or mis-scoped grants fall back to access.
func TestProjectBrowserProductionGrant(t *testing.T) {
	d := t.TempDir()
	credential := filepath.Join(d, "dam.env")
	noErr(t, os.WriteFile(credential, []byte("DAM_VERIFICATION_TOKEN=invented-value\nDAM_AUX_TOKEN=invented-other\n"), 0o600))
	binding := filepath.Join(d, "browser-bindings.json")
	t.Setenv("FLEET_BROWSER_BINDINGS", binding)
	check := func(raw M) error {
		t.Helper()
		noErr(t, os.WriteFile(binding, []byte(enc(M{"dam": M{"production": raw}})), 0o600))
		_, local, err := localBrowserAccess("dam")
		if !local {
			t.Fatal("configured production treated as absent")
		}
		return err
	}
	linked := filepath.Join(d, "linked.env")
	noErr(t, os.Symlink(credential, linked))
	public := filepath.Join(d, "public.env")
	noErr(t, os.WriteFile(public, nil, 0o644))
	noErr(t, os.Chmod(public, 0o644))
	readOnly := filepath.Join(d, "readonly.env")
	noErr(t, os.WriteFile(readOnly, nil, 0o400))
	if err := check(damBrowserGrant(credential)); err != nil {
		t.Fatal(err)
	}
	for _, probe := range []M{
		{"path": "/ready", "method": "HEAD", "status": 204},
		{"path": "/ready", "method": "GET", "identityField": "service", "expectedIdentity": "dam-agents"},
	} {
		grant := damBrowserGrant(credential)
		grant["readinessProbe"] = probe
		noErr(t, check(grant))
	}
	for _, change := range []struct {
		name, key string
		value     any
	}{
		{"insecure origin", "origin", "http://revilio.com"},
		{"Fleet origin", "origin", contract.ProductionBrowserOrigin},
		{"path on origin", "origin", damBrowserOrigin + "/"},
		{"origin query", "origin", damBrowserOrigin + "?"},
		{"origin fragment", "origin", damBrowserOrigin + "#"},
		{"user info", "origin", "https://user@revilio.com"},
		{"noncanonical port", "origin", damBrowserOrigin + ":443"},
		{"oversized port", "origin", damBrowserOrigin + ":65536"},
		{"relative credentials", "accessFile", "dam.env"},
		{"public credentials", "accessFile", public},
		{"read-only generic credentials", "accessFile", readOnly},
		{"symlink credentials", "accessFile", linked},
		{"directory credentials", "accessFile", d},
		{"missing credentials", "accessFile", filepath.Join(d, "missing.env")},
		{"missing headers", "headers", nil},
		{"duplicate headers", "headers", M{"X-DAM-Token": "TOKEN", "x-dam-token": "OTHER"}},
		{"invalid header name", "headers", M{"X-DAM:Token": "TOKEN"}},
		{"invalid env name", "headers", M{"X-DAM-Token": "TOKEN=value"}},
		{"cookie header", "headers", M{"Cookie": "TOKEN"}},
		{"host header", "headers", M{"Host": "TOKEN"}},
		{"missing probe", "readinessProbe", nil},
		{"network path", "readinessProbe", M{"path": "//foreign.invalid", "method": "GET", "status": 200}},
		{"backslash path", "readinessProbe", M{"path": `/\foreign.invalid`, "method": "GET", "status": 200}},
		{"forbidden method", "readinessProbe", M{"path": "/ready", "method": "TRACE", "status": 200}},
		{"invalid status", "readinessProbe", M{"path": "/ready", "method": "GET", "status": 700}},
		{"missing identity expectation", "readinessProbe", M{"path": "/ready", "method": "GET", "status": 200, "identityField": "identity"}},
	} {
		t.Run(change.name, func(t *testing.T) {
			grant := damBrowserGrant(credential)
			grant[change.key] = change.value
			if err := check(grant); err == nil {
				t.Fatal("invalid grant accepted")
			}
		})
	}
}

// Requirement: generic readiness is independent of page navigation and CSP.
// The fixture exercises request options, status and identity checks, and verifies
// legacy Fleet readiness plus MCP origin fencing and redaction.
func TestProjectBrowserProductionAdapter(t *testing.T) {
	d := t.TempDir()
	t.Setenv("TMPDIR", d)
	usePrivateBrowserTestNode(t, d)
	binding := filepath.Join(d, "browser-bindings.json")
	credential := filepath.Join(d, "authority.env")
	module := filepath.Join(d, "fixture.cjs")
	t.Setenv("FLEET_BROWSER_BINDINGS", binding)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	noErr(t, os.WriteFile(credential, []byte("export DAM_VERIFICATION_TOKEN='"+damBrowserToken+"'\n"+
		"DAM_AUX_TOKEN=invented-dam-secondary\nCF_ACCESS_CLIENT_ID=invented-fleet-id\nCF_ACCESS_CLIENT_SECRET=invented-fleet-secret\n"), 0o600))
	noErr(t, os.WriteFile(module, []byte(browserProductionFixture), 0o700))
	preview := "http://127.0.0.1:4173"
	for _, variant := range []struct {
		project string
		grant   M
	}{
		{"fleet", M{"origin": "https://fleet.ufobe.com", "accessFile": credential}},
		{"dam", damBrowserGrant(credential)},
	} {
		t.Run(variant.project, func(t *testing.T) {
			noErr(t, os.WriteFile(binding, []byte(enc(M{variant.project: M{
				"previewOrigins": []string{preview}, "production": variant.grant,
			}})), 0o600))
			if !slices.Contains(executorStores(), credential) {
				t.Fatal("browser credential reference is missing from the upload denylist")
			}
			payload := M{"projectId": variant.project}
			access := contract.BrowserAccessReply{ClientId: "invented-fleet-id", ClientSecret: "invented-fleet-secret"}
			var cfg M
			if variant.project == "dam" {
				host := &executor{} // The host-local grant requires no coordinator connection.
				var authority *browserAuthority
				var err error
				cfg, authority, err = host.prepareBrowser(payload, d)
				noErr(t, err)
				if authority == nil {
					t.Fatal("host-local grant did not prepare production")
				}
				access = authority.Access
			} else {
				fleet, err := newBrowserAuthority(payload, access)
				noErr(t, err)
				cfg = fleet.Config
			}
			if strings.Contains(enc(cfg), credential) || strings.Contains(enc(cfg), "invented-") {
				t.Fatal("credential reference or value exposed in browser config")
			}
			cfg["timeoutMs"] = 1000
			command := func(check bool) *exec.Cmd {
				t.Helper()
				pipe, err := browserPipe(access)
				noErr(t, err)
				t.Cleanup(func() { pipe.Close() })
				c := browserCommand(cfg, d, check)
				c.ExtraFiles = []*os.File{pipe}
				return c
			}
			c := command(true)
			if out, err := c.CombinedOutput(); err != nil || len(out) != 0 {
				t.Fatalf("readiness = %v, output length = %d", err, len(out))
			}
			if variant.project != "dam" {
				return
			}

			c = command(false)
			input := []string{
				enc(M{"id": 1, "method": "tools/call", "params": M{"name": "navigate", "arguments": M{"url": damBrowserOrigin, "includeText": true}}}),
				enc(M{"id": 2, "method": "tools/call", "params": M{"name": "navigate", "arguments": M{"url": damBrowserOrigin + ".evil.invalid"}}}),
				enc(M{"id": 3, "method": "tools/call", "params": M{"name": "navigate", "arguments": M{"url": damBrowserOrigin + "/protocol-loss"}}}),
			}
			c.Stdin = strings.NewReader(strings.Join(input, "\n"))
			out, err := c.CombinedOutput()
			noErr(t, err)
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if len(lines) != len(input) {
				t.Fatalf("expected %d MCP replies, got %d", len(input), len(lines))
			}
			reply, ok := decM(lines[0])["result"].(M)
			if !ok {
				t.Fatal("production navigation did not return a result")
			}
			content, ok := reply["content"].([]any)
			if !ok || len(content) != 1 {
				t.Fatal("production navigation did not return text")
			}
			result, _ := content[0].(M)
			text, _ := str(result["text"])
			decoded := decM(text)
			if decoded["title"] != "[redacted]" || decoded["text"] != "[redacted] [redacted] [redacted]" ||
				decM(lines[1])["error"] == nil || decM(lines[2])["error"] == nil || strings.Contains(string(out), "invented-") {
				t.Fatal("origin denial, fail-closed transport loss, or MCP secret redaction failed")
			}

			original := access.Production.ReadinessProbe
			code := func(value int64) *int64 { return &value }
			identity := func(value string) *string { return &value }
			for _, tc := range []struct {
				name  string
				probe contract.BrowserProductionProbe
				ready bool
			}{
				{"wrong status on text", contract.BrowserProductionProbe{Path: "/site/verification", Method: "GET", Status: code(201)}, false},
				{"exact status outside 2xx", contract.BrowserProductionProbe{Path: "/health", Method: "HEAD", Status: code(403)}, true},
				{"identity only", contract.BrowserProductionProbe{Path: "/api/ready", Method: "POST", IdentityField: identity("identity"), ExpectedIdentity: identity("dam-agents")}, true},
				{"identity alone requires 2xx", contract.BrowserProductionProbe{Path: "/api/forbidden", Method: "POST", IdentityField: identity("identity"), ExpectedIdentity: identity("dam-agents")}, false},
				{"identity rejects auth failure", contract.BrowserProductionProbe{Path: "/api/forbidden", Method: "POST", Status: code(403), IdentityField: identity("identity"), ExpectedIdentity: identity("dam-agents")}, false},
				{"identity and status", contract.BrowserProductionProbe{Path: "/api/ready", Method: "POST", Status: code(201), IdentityField: identity("identity"), ExpectedIdentity: identity("dam-agents")}, true},
				{"wrong identity", contract.BrowserProductionProbe{Path: "/api/ready", Method: "POST", Status: code(201), IdentityField: identity("identity"), ExpectedIdentity: identity("wrong")}, false},
				{"redirect", contract.BrowserProductionProbe{Path: "/redirect", Method: "GET", Status: code(302)}, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					access.Production.ReadinessProbe = tc.probe
					out, err := command(true).CombinedOutput()
					if (err == nil) != tc.ready || len(out) != 0 {
						t.Fatalf("readiness = %v, output length = %d, want ready = %v", err, len(out), tc.ready)
					}
				})
			}
			access.Production.ReadinessProbe = original

			// Credential rotation is verified again on each preparation.
			rotated := filepath.Join(d, "rotated.env")
			noErr(t, os.Rename(credential, rotated))
			noErr(t, os.Symlink(rotated, credential))
			if _, local, err := localBrowserAccess("dam"); !local || err == nil {
				t.Fatal("rotated symlink was accepted")
			}
			noErr(t, os.Remove(credential))
			noErr(t, os.WriteFile(credential, []byte("DAM_AUX_TOKEN=invented-dam-secondary\n"), 0o600))
			if _, local, err := localBrowserAccess("dam"); !local || err == nil {
				t.Fatal("missing credential was accepted")
			}

			// With no local binding, the executor asks for the bound project's managed authority.
			t.Setenv("FLEET_BROWSER_BINDINGS", "")
			coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request contract.BrowserAccessRequest
				if r.URL.Path != contract.RouteBrowserAccess.Path ||
					json.NewDecoder(r.Body).Decode(&request) != nil || request.ProjectId != "dam" {
					t.Error("browser access did not request the bound project")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(enc(access)))
			}))
			defer coordinator.Close()
			host := &executor{url: coordinator.URL}
			managedCfg, managed, err := host.prepareBrowser(payload, d)
			if err != nil || managed == nil || enc(managedCfg["production"]) != enc(M{"origin": damBrowserOrigin}) {
				t.Fatalf("managed DAM production preparation failed: %v", err)
			}
		})
	}
	matches, err := filepath.Glob(filepath.Join(d, "fleet-browser-*"))
	noErr(t, err)
	if len(matches) > 0 {
		t.Fatal("browser profile survived a closed or failed operation")
	}
}

// CI's shared tool cache can be group-writable. The probe requires a private
// launcher, which delegates to the installed Node in these fixtures.
func usePrivateBrowserTestNode(t *testing.T, dir string) {
	t.Helper()
	node, err := exec.LookPath("node")
	noErr(t, err)
	quotedNode := "'" + strings.ReplaceAll(node, "'", "'\\''") + "'"
	noErr(t, os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\nexec "+quotedNode+" \"$@\"\n"), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Managed probes run in a separate world on the exact granted origin. Provider
// status and identity failures retain a fixed reason without response content.
func TestProjectBrowserManagedSiteProbe(t *testing.T) {
	d := t.TempDir()
	t.Setenv("TMPDIR", d)
	node, err := exec.LookPath("node")
	noErr(t, err)
	module := filepath.Join(d, "fixture.cjs")
	noErr(t, os.WriteFile(module, []byte(browserProductionFixture), 0o700))
	cfg := M{"module": module, "executable": module, "previewOrigins": []string{"http://127.0.0.1:4173"},
		"production": M{"origin": damBrowserOrigin, "managed": true}, "timeoutMs": 5000}
	access := contract.BrowserAccessReply{Managed: new(true), Production: &contract.BrowserProductionAccess{
		Origin: damBrowserOrigin, Headers: []contract.BrowserSecretHeader{
			{Name: "X-DAM-Verification-Token", Value: damBrowserToken}, {Name: "X-DAM-Aux", Value: "invented-dam-secondary"},
		},
		ReadinessProbe: contract.BrowserProductionProbe{Method: "GET", Path: "/api/ready", Status: new(int64(200)),
			IdentityField: new("identity"), ExpectedIdentity: new("dam-agents")},
	}}
	authority := &browserAuthority{Config: cfg, Node: node, Access: access}
	for _, tc := range []struct{ flag, want string }{
		{"", "verified"}, {"badIdentity", "identity_mismatch"}, {"badStatus", "unexpected_status"}, {"authRejected", "auth_rejected"},
	} {
		if tc.flag != "" {
			cfg[tc.flag] = true
		}
		got := managedSiteProbeReason(browserProbe(cfg, d, authority))
		delete(cfg, tc.flag)
		if got != tc.want {
			t.Fatalf("probe result %q, want %q", got, tc.want)
		}
	}
	t.Run("only successfully loaded target pages are reported", func(t *testing.T) {
		marker := filepath.Join(d, "calls")
		cfg["checkGeneration"] = true
		cfg["generationCheckMs"] = 60000
		cfg["callMarker"] = marker
		defer delete(cfg, "callMarker")
		pipe, err := browserPipe(access)
		noErr(t, err)
		defer pipe.Close()
		cmd := browserCommand(cfg, d, false)
		cmd.Env = append(cmd.Env, "FLEET_MCP_OWNER="+filepath.Join(d, "owner.sock"))
		cmd.ExtraFiles = []*os.File{pipe}
		requests := []string{}
		for i, url := range []string{damBrowserOrigin + "/admin/orders", damBrowserOrigin + "/missing",
			damBrowserOrigin + "/broken", damBrowserOrigin + "/admin/orders"} {
			requests = append(requests, enc(M{"id": i + 1, "method": "tools/call",
				"params": M{"name": "navigate", "arguments": M{"url": url}}}))
		}
		cmd.Stdin = strings.NewReader(strings.Join(requests, "\n"))
		out, err := cmd.CombinedOutput()
		noErr(t, err)
		if replies := strings.Split(strings.TrimSpace(string(out)), "\n"); len(replies) != 4 {
			t.Fatalf("replies = %d: %s", len(replies), out)
		}
		calls, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if string(calls) != "/admin/orders\n" {
			t.Fatalf("reported pages = %q, want only the 200 page once", calls)
		}
	})
	t.Run("preview survives revoked production authority", func(t *testing.T) {
		const preview = "http://127.0.0.1:4173"
		cfg["checkGeneration"] = true
		cfg["generationCheckMs"] = 60000
		cfg["revokeAfterProductionNavigation"] = true
		pipe, err := browserPipe(access)
		noErr(t, err)
		defer pipe.Close()
		cmd := browserCommand(cfg, d, false)
		cmd.ExtraFiles = []*os.File{pipe}
		requests := []string{}
		for i, url := range []string{damBrowserOrigin, preview, damBrowserOrigin} {
			requests = append(requests, enc(M{"id": i + 1, "method": "tools/call",
				"params": M{"name": "navigate", "arguments": M{"url": url}}}))
		}
		cmd.Stdin = strings.NewReader(strings.Join(requests, "\n"))
		out, err := cmd.CombinedOutput()
		noErr(t, err)
		replies := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(replies) != 3 || decM(replies[0])["result"] == nil ||
			decM(replies[1])["result"] == nil || decM(replies[2])["error"] == nil {
			t.Fatal("expected production success, independent preview success, and revoked production refusal")
		}
	})
}

// Use the real guardian, managed adapter and owner socket. The fixture replaces
// Chromium and the remote site so the regression runs without either service.
func TestProjectBrowserManagedGenerationFence(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp") // Keep the Unix owner socket path short.
	dir := t.TempDir()
	node, err := exec.LookPath("node")
	noErr(t, err)
	module := filepath.Join(dir, "fixture.cjs")
	noErr(t, os.WriteFile(module, []byte(browserProductionFixture), 0o700))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
	navigation := filepath.Join(dir, "navigation")

	const generation = "current"
	var revoked atomic.Bool
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request contract.BrowserAccessRequest
		if r.Method != http.MethodPost || r.URL.Path != contract.RouteBrowserAccess.Path ||
			json.NewDecoder(r.Body).Decode(&request) != nil || str0(request.Generation) != generation {
			t.Error("unexpected browser fence request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got := generation
		if revoked.Load() {
			got = "revoked"
		}
		if err := json.NewEncoder(w).Encode(contract.BrowserAccessReply{Managed: new(true), Generation: &got}); err != nil {
			t.Error(err)
		}
	}))
	defer coordinator.Close()

	owner, _ := testMCPOwner(t)
	cfg := M{
		"module": module, "executable": module, "ownedExecutor": exe(), "timeoutMs": 5000,
		"production": M{"origin": damBrowserOrigin, "managed": true}, "navigationMarker": navigation,
	}
	owner.mu.Lock()
	owner.browser = &browserAuthority{
		Config: cfg, Node: node,
		Access: contract.BrowserAccessReply{Managed: new(true), Production: &contract.BrowserProductionAccess{
			Origin: damBrowserOrigin, Headers: []contract.BrowserSecretHeader{
				{Name: "X-DAM-Verification-Token", Value: damBrowserToken},
				{Name: "X-DAM-Aux", Value: "invented-dam-secondary"},
			},
		}},
		Fence: &siteBrowserFence{Coordinator: coordinator.URL, Request: contract.BrowserAccessRequest{
			Managed: new(true), ProjectId: "dam", TargetId: new("dev-next"), Generation: new(generation),
		}},
	}
	owner.mu.Unlock()
	input, send, err := os.Pipe()
	noErr(t, err)
	receive, output, err := os.Pipe()
	noErr(t, err)
	defer receive.Close()
	spec := projectBrowserServer(cfg, true)
	done := make(chan error, 1)
	go func() {
		defer output.Close()
		done <- mcpStdio(owner.socket, spec, input, output, dir, "")
	}()
	defer func() {
		send.Close()
		noErr(t, <-done)
	}()

	encoder, decoder := json.NewEncoder(send), json.NewDecoder(receive)
	call := func(id int, name string, args M) M {
		t.Helper()
		noErr(t, receive.SetReadDeadline(time.Now().Add(10*time.Second)))
		noErr(t, encoder.Encode(M{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": M{"name": name, "arguments": args}}))
		var reply M
		noErr(t, decoder.Decode(&reply))
		return reply
	}
	url := damBrowserOrigin + "/api/health"
	args := M{"url": url}
	success := call(1, "navigate", args)
	if success["result"] == nil {
		t.Fatalf("current generation failed to open: %v", success)
	}
	if reply := call(2, "close", M{}); reply["result"] == nil {
		t.Fatalf("browser failed to close: %v", reply)
	}
	revoked.Store(true)
	failure := call(3, "navigate", args)
	if reason := jStr(failure, "error", "message"); !strings.Contains(reason, "[authority-changed]") {
		t.Fatalf("revoked generation failed with an unexpected reply: %v", failure)
	}
	calls, err := os.ReadFile(navigation)
	noErr(t, err)
	if string(calls) != url+"\n" {
		t.Fatalf("expected one authenticated navigation, got %q", calls)
	}
}

// Capture follows the active origin in the same browser and tags the PNG for storage.
func TestProjectBrowserSiteCapture(t *testing.T) {
	dir := t.TempDir()
	module := filepath.Join(dir, "fixture.cjs")
	noErr(t, os.WriteFile(module, []byte(browserProductionFixture), 0o600))
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
	t.Setenv("FLEET_BROWSER_BINDINGS", "")
	for _, tc := range []struct {
		project, origin, target string
		wantCapture             bool
	}{
		{"cs", "https://dev-next.cyprus.bz", "dev-next", true},
		{"cs", "https://dev-next.cyprus.bz", "dev-admin", false},
		{"cs", "https://dev-next.cyprus.bz", "", false},
		{"cs", "https://cyprus.bz", "dev-next", false},
		{"cs", "https://cyprus.bz", "production", false},
		{"other", "https://dev-next.cyprus.bz", "dev-next", false},
	} {
		cfg, err := browserConfig(M{"projectId": tc.project}, tc.origin, tc.target)
		noErr(t, err)
		if capture := jIsTrue(jObj(cfg, "production"), "capture"); capture != tc.wantCapture {
			t.Errorf("%s %s %q: grant capture = %t, want %t", tc.project, tc.origin, tc.target, capture, tc.wantCapture)
		}
	}
	const origin = "https://dev-next.cyprus.bz"
	const other = "https://other.invalid"
	cfg, err := browserConfig(M{"projectId": "cs"}, origin, contract.CyprusCaptureTargetID)
	noErr(t, err)
	captureDir := t.TempDir()
	cfg["captureDir"], cfg["siteCaptureFixture"] = captureDir, true
	pipe, err := browserPipe(M{"production": M{"origin": origin,
		"headers":        []M{{"name": "X-DAM-Verification-Token", "value": damBrowserToken}, {"name": "X-DAM-Aux", "value": "invented-dam-secondary"}},
		"readinessProbe": M{"path": "/api/ready", "method": "GET", "status": 200}}})
	noErr(t, err)
	defer pipe.Close()
	cmd := browserCommand(cfg, dir, false)
	cmd.ExtraFiles = []*os.File{pipe}
	// Production binds one HTTPS origin today. Add a second granted origin only
	// in this adapter fixture to exercise scope changes within the same context.
	cmd.Args[2] += "\nallowed.add(" + enc(other) + ");"
	var calls strings.Builder
	encoder := json.NewEncoder(&calls)
	for i, call := range []struct {
		name string
		args M
	}{
		{"navigate", M{"url": other}},
		{"screenshot", M{}},
		{"navigate", M{"url": origin}},
		{"screenshot", M{}},
		{"navigate", M{"url": other}},
		{"screenshot", M{}},
		{"close", M{}},
	} {
		noErr(t, encoder.Encode(M{"id": i + 1, "method": "tools/call", "params": M{"name": call.name, "arguments": call.args}}))
	}
	cmd.Stdin = strings.NewReader(calls.String())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("adapter failed: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 replies, got %s", out)
	}
	for i, line := range lines {
		reply := decM(line)
		if i == 1 || i == 5 {
			if !strings.Contains(jStr(reply, "error", "message"), "[capture-denied]") {
				t.Fatalf("other origin screenshot was not denied: %s", line)
			}
		} else if reply["error"] != nil {
			t.Fatalf("call %d failed: %s", i+1, line)
		}
	}
	content := jArr(jObj(decM(lines[3]), "result"), "content")
	result := decM(jStr(content[0], "text"))
	path := jStr(result, "path")
	tagged, err := isSiteScreenshot(path)
	noErr(t, err)
	if !jIsTrue(result, "possiblePersonalData") || !tagged {
		t.Fatalf("site screenshot missing personal data classification: %v", result)
	}
	file, err := os.Open(path)
	noErr(t, err)
	defer file.Close()
	img, err := png.Decode(file)
	noErr(t, err)
	if img.Bounds().Dx() != 1 || img.Bounds().Dy() != 1 {
		t.Fatalf("unexpected screenshot dimensions: %v", img.Bounds())
	}
	files, err := os.ReadDir(captureDir)
	noErr(t, err)
	if len(files) != 1 {
		t.Fatalf("expected only the opted-in screenshot, got %d capture directories", len(files))
	}
}

// Browser diagnostics must classify terminal events without exposing request data
// or propagating a correlation header to anything except a same-origin read.
func TestProjectBrowserRequestOutcomes(t *testing.T) {
	const origin = contract.ProductionBrowserOrigin
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	module := filepath.Join(dir, "fixture.cjs")
	noErr(t, os.WriteFile(module, []byte(browserProductionFixture+browserRequestOutcomeFixture), 0o600))
	cfg := M{"module": module, "executable": module, "production": M{"origin": origin}, "timeoutMs": 5000,
		"requestOutcomeTraceOrigin": origin,
		"requestOutcomeOps":         map[string]bool{"system_versions": true, "sessions_list": true, "questions_list": true, "person_settings_set": false}}
	pipe, err := browserPipe(M{"clientId": "invented-fleet-id", "clientSecret": "invented-fleet-secret"})
	noErr(t, err)
	defer pipe.Close()
	cmd := browserCommand(cfg, dir, false)
	cmd.ExtraFiles = []*os.File{pipe}
	cmd.Stdin = strings.NewReader(`
{"id":1,"method":"tools/call","params":{"name":"request_outcomes","arguments":{"action":"start","origin":"https://outside.invalid"}}}
{"id":2,"method":"tools/call","params":{"name":"request_outcomes","arguments":{"action":"start","origin":"https://fleet.ufobe.com"}}}
{"id":3,"method":"tools/call","params":{"name":"navigate","arguments":{"url":"https://fleet.ufobe.com"}}}
{"id":4,"method":"tools/call","params":{"name":"request_outcomes","arguments":{"action":"read"}}}
{"id":5,"method":"tools/call","params":{"name":"request_outcomes","arguments":{"action":"read"}}}
{"id":6,"method":"tools/call","params":{"name":"close"}}
{"id":7,"method":"tools/call","params":{"name":"request_outcomes","arguments":{"action":"read"}}}
`)
	out, err := cmd.CombinedOutput()
	noErr(t, err)
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 7 || decM(lines[0])["error"] == nil || decM(lines[6])["error"] == nil {
		t.Fatal("expected the out-of-scope start and the read after close to be refused")
	}
	read := func(line string) M {
		t.Helper()
		result := jObj(decM(line), "result")
		content := jArr(result, "content")
		if len(content) != 1 {
			t.Fatalf("request outcomes reply missing: %s", line)
		}
		return decM(jStr(content[0], "text"))
	}
	diagnostic := read(lines[3])
	requests := jArr(diagnostic, "requests")
	if len(requests) != 7 || len(jArr(read(lines[4]), "requests")) != 0 ||
		strings.Contains(lines[3], "invented-") || strings.Contains(lines[3], "https://") {
		t.Fatalf("invalid capture or drain: %s", lines[3])
	}
	want := []string{"response", "cancelled", "error", "response", "response", "response", "response"}
	names := []string{"document_navigation", "questions_list", "sessions_list", "person_settings_set", "system_versions", "system_versions", "system_versions"}
	idFormat := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for i, request := range requests {
		if jStr(request, "operation") != names[i] || jStr(request, "outcome") != want[i] ||
			!idFormat.MatchString(jStr(request, "requestId")) || jAt(request, "navigationStartedAtMs") != json.Number("1000000") ||
			jAt(request, "durationMs") != json.Number("5") {
			t.Fatalf("unexpected sanitized request at index %d: %v", i, request)
		}
	}
	if jAt(requests[4], "status") != json.Number("200") ||
		!strings.Contains(lines[2], "00-"+jStr(requests[4], "requestId")+"-") {
		t.Fatal("coordinator trace ID did not match the recorded read")
	}
	if jStr(requests[1], "traceId") != "11111111111111111111111111111111" ||
		jStr(requests[3], "traceId") != "33333333333333333333333333333333" ||
		jStr(requests[0], "traceId") != "" || jStr(requests[2], "traceId") != "" ||
		jStr(requests[5], "traceId") != "44444444444444444444444444444444" ||
		jStr(requests[6], "traceId") != "" || jStr(requests[5], "requestId") == jStr(requests[6], "requestId") ||
		strings.Contains(lines[3], "aaaaaaaaaaaaaaaa") {
		t.Fatalf("request outcome lost a valid trace ID or retained other header fields: %s", lines[3])
	}
}

const browserRequestOutcomeFixture = `
const event = (method, params, sessionId='fixture') => socket.deliver({method:'Network.'+method,sessionId,params});
page.goto = async url => {
  const start = (requestId,path,type,method,frameId='fixture-frame',traceparent,redirectResponse) => event('requestWillBeSent',{
    requestId, frameId, type, wallTime:1000, timestamp:redirectResponse ? 500.005 : 500, documentURL:url, redirectResponse,
    request:{url:origin+path,method,headers:{Cookie:cookie,...(traceparent ? {Traceparent:traceparent} : {})},postData:token}
  });
  const ok = (requestId, timestamp=500.005) => {
    event('responseReceived',{requestId,response:{status:200,headers:{Cookie:cookie}}});
    event('loadingFinished',{requestId,timestamp});
  };
  start('navigation','/invented-path','Document','GET');
  ok('navigation');
  start('cancel','/api/ops/questions_list?secret='+token,'Fetch','POST','fixture-frame','00-'+ '1'.repeat(32)+'-'+ 'a'.repeat(16)+'-01');
  event('loadingFailed',{requestId:'cancel',timestamp:500.005,canceled:true,errorText:token});
  start('error','/api/ops/sessions_list','XHR','POST','fixture-frame','00-'+ '2'.repeat(32)+'-'+ '0'.repeat(16)+'-01');
  event('loadingFailed',{requestId:'error',timestamp:500.005,errorText:token});
  start('frame','/api/ops/system_versions','Fetch','POST','other-frame');
  ok('frame');
  const pause = async (name,networkId,site='same-origin',redirectedRequestId) => {
    const requestId = 'pause-'+networkId;
    const answered = new Promise(resolve => intercepted.set(requestId,resolve));
    socket.deliver({method:'Fetch.requestPaused',sessionId:'fixture',params:{
      requestId,networkId,redirectedRequestId,frameId:'fixture-frame',resourceType:'Fetch',
      request:{url:origin+'/api/ops/'+name,method:'POST',headers:{'Sec-Fetch-Site':site}}
    }});
    return (await answered).params.headers.find(h=>h.name==='traceparent')?.value;
  };
  start('write','/api/ops/person_settings_set','Fetch','POST','fixture-frame','00-'+ '3'.repeat(32)+'-'+ 'a'.repeat(16)+'-01');
  assert.equal(await pause('person_settings_set','write'),undefined);
  ok('write');
  assert.equal(await pause('system_versions','cross-site','cross-site'),undefined);
  assert.equal(await pause('system_versions','redirect','same-origin','prior-interception'),undefined);
  const trace = await pause('system_versions','read'); // Fetch arrives before Network.
  start('read','/api/ops/system_versions','Fetch','POST');
  ok('read');
  const appTrace = '00-' + '4'.repeat(32) + '-' + 'a'.repeat(16) + '-01';
  start('redirected','/api/ops/system_versions','Fetch','POST','fixture-frame',appTrace);
  start('redirected','/api/ops/system_versions','Fetch','POST','fixture-frame',appTrace,{status:307});
  ok('redirected',500.010);
  assert.match(trace,/^00-[a-f0-9]{32}-[a-f0-9]{16}-01$/);
  page.title = async () => trace;
};
`

const browserProductionFixture = `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const {EventEmitter} = require('node:events');
const cfg = JSON.parse(process.argv[1]);
const origin = cfg.production.origin;
assert.equal(process.argv.some(arg => arg.includes('invented-')), false);
assert.equal(Object.values(process.env).some(value => value.includes('invented-')), false);
const legacy = origin === 'https://fleet.ufobe.com';
const token = 'invented-dam-"token\\fixture';
const auxToken = 'invented-dam-secondary';
const cookie = 'invented-browser-cookie';
const expected = legacy
  ? {'cf-access-client-id':'invented-fleet-id','cf-access-client-secret':'invented-fleet-secret'}
  : {'x-dam-verification-token':token, 'x-dam-aux':auxToken};
let socket;
let pageURL = origin + '/';
let generationChecks = 0;
if (cfg.revokeAfterProductionNavigation || cfg.callMarker) {
  require('node:net').createConnection = () => {
    const connection = new EventEmitter();
    connection.setTimeout = () => {};
    connection.write = line => {
      const message = JSON.parse(line);
      if (message.action === 'browser-call') {
        // The owner records the loaded page; it is not a generation check.
        if (cfg.callMarker) fs.appendFileSync(cfg.callMarker, message.path+'\n');
        connection.emit('data', JSON.stringify({recorded: true}));
      } else {
        connection.emit('data', JSON.stringify({registered: !cfg.revokeAfterProductionNavigation || ++generationChecks <= 3}));
      }
      connection.emit('close');
    };
    queueMicrotask(() => connection.emit('connect'));
    return connection;
  };
}
let visitedHome = false;
let requestID = 0;
const intercepted = new Map();
class Socket extends EventEmitter {
  static OPEN = 1;
  constructor() {
    super();
    socket = this;
    this.readyState = Socket.OPEN;
    queueMicrotask(() => this.emit('open'));
  }
  addEventListener(name, listener) { this.on(name, listener); }
  close() { assert.notEqual(this.readyState, Socket.OPEN); }
  disconnect() { this.readyState = 3; this.emit('close'); }
  deliver(message) { this.emit('message', {data:JSON.stringify(message)}); }
  send(raw) {
    const {id, sessionId, method, params} = JSON.parse(raw);
    queueMicrotask(async () => {
      if (method === 'Page.getFrameTree') {
        this.deliver({id,result:{frameTree:{frame:{id:'fixture-frame'}}}});
        return;
      }
      if (method === 'Page.createIsolatedWorld') {
        assert.equal(params.frameId,'fixture-frame');
        this.deliver({id,result:{executionContextId:42}});
        return;
      }
      if (method === 'Runtime.evaluate') {
        assert.equal(params.contextId,42);
        setProbeGlobals();
        const value = await eval(params.expression);
        this.deliver({id,result:{result:{value}}});
        return;
      }
      this.deliver({id, result:{}});
      if (method === 'Target.setAutoAttach' && !sessionId) this.deliver({
        method:'Target.attachedToTarget', params:{sessionId:'fixture',targetInfo:{type:'page',targetId:'page'}}
      });
      if (['Fetch.continueRequest','Fetch.failRequest','Fetch.continueResponse'].includes(method))
        intercepted.get(params.requestId)({method, params});
    });
  }
}
global.WebSocket = Socket;
if (!legacy && !cfg.production.managed) global.fetch = async (url, options) => {
  assert.equal(visitedHome, false, 'generic readiness does not visit the home page');
  assert.equal(url.origin, origin);
  assert.equal(options.redirect, 'error');
  assert.equal(options.cache, 'no-store');
  const headers = Object.fromEntries(new Headers(options.headers));
  if (url.pathname === '/api/ready' || url.pathname === '/api/forbidden') {
    assert.equal(options.method, 'POST');
    assert.equal(options.body, '{}');
    assert.equal(headers['content-type'], 'application/json');
    delete headers['content-type'];
  } else {
    assert.equal(options.method, url.pathname === '/health' ? 'HEAD' : 'GET');
    assert.equal(options.body, undefined);
  }
  assert.deepEqual(headers, expected);
  switch (url.pathname) {
    case '/site/verification':
      return {url:url.href, status:200, ok:true, body:new Response('dam-agents').body};
    case '/health':
      return {url:url.href, status:403, ok:false, body:null};
    case '/api/ready':
      return {url:url.href, status:201, ok:true, json:async()=>({identity:'dam-agents'}), body:null};
    case '/api/forbidden':
      return {url:url.href, status:403, ok:false, json:async()=>({identity:'dam-agents'}), body:null};
    case '/redirect':
      throw new TypeError('redirect disallowed');
    default:
      assert.fail('unexpected readiness path');
  }
};
async function request(url, headers={}, redirectedRequestId) {
  const requestId = String(++requestID);
  const response = new Promise(resolve => intercepted.set(requestId, resolve));
  socket.deliver({method:'Fetch.requestPaused',sessionId:'fixture',params:{
    requestId, redirectedRequestId, request:{url, headers}
  }});
  const {method,params} = await response;
  intercepted.delete(requestId);
  const values = Object.fromEntries((params.headers || []).map(({name,value})=>[name.toLowerCase(),value]));
  return {requestId,method,values};
}
async function authenticated(url, headers) {
  const {requestId,method,values} = await request(url, headers);
  assert.equal(method, 'Fetch.continueRequest');
  assert.deepEqual(values, expected);
  return requestId;
}
require('node:child_process').spawn = (_exe,args) => {
  const directory = args.find(x=>x.startsWith('--user-data-dir=')).slice('--user-data-dir='.length);
  fs.writeFileSync(path.join(directory,'DevToolsActivePort'),'1\n/devtools/browser/11111111-2222-4333-8444-555555555555');
  const child = new EventEmitter();
  child.exitCode = null;
  child.kill = () => {
    child.exitCode = 0;
    queueMicrotask(() => {
      child.emit('exit',0);
      setImmediate(() => socket.disconnect());
    });
  };
  return child;
};
const page = {
  url: () => pageURL,
  setContent: async () => {},
  title: async () => process.argv[2] === 'check' ? 'Fleet readiness' : token,
  locator: () => ({innerText:async()=>token+' '+auxToken+' '+cookie}),
  on: () => {},
  off: () => {},
  screenshot: async () => Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGNgYGAAAAAEAAH2FzhVAAAAAElFTkSuQmCC', 'base64'),
  goto: async url => {
    if (cfg.siteCaptureFixture) {
      const hop = await request(url);
      assert.equal(hop.method, 'Fetch.continueRequest');
      assert.deepEqual(hop.values, url === origin ? expected : {});
      pageURL = url;
      return;
    }
    if (cfg.navigationMarker) {
      await authenticated(url);
      fs.appendFileSync(cfg.navigationMarker, url+'\n');
      pageURL = url;
      return;
    }
    if (cfg.callMarker) {
      await authenticated(url);
      pageURL = url;
      const status = url.endsWith('/missing') ? 404 : url.endsWith('/broken') ? 500 : 200;
      return {ok: () => status < 300, status: () => status};
    }
    if (cfg.revokeAfterProductionNavigation) {
      pageURL = url;
      if (url === origin) await authenticated(url);
      else {
        assert.equal(url, cfg.previewOrigins[0]);
        const preview = await request(url);
        assert.equal(preview.method, 'Fetch.continueRequest');
        assert.deepEqual(preview.values, {});
      }
      return;
    }
    if (url === origin+'/protocol-loss') {
      socket.disconnect();
      return;
    }
    assert.equal(url, origin);
    const requestId = await authenticated(url, legacy
      ? {'cf-access-CLIENT-id':'stale'}
      : {'x-DAM-verification-token':'stale'});
    if (process.argv[2] === 'check') {
      visitedHome = true;
      if (!legacy && !cfg.production.managed) {
        return {status:()=>403, headers:()=>({'content-security-policy':"connect-src 'none'"})};
      }
      return;
    }
    const denied = [origin.replace('https:', 'http:'), origin+':444', origin+'.evil.invalid', 'blob:'+origin+'/fixture'];
    for (const target of denied) {
      const hop = await request(target, expected, requestId);
      assert.equal(hop.method, 'Fetch.failRequest');
      assert.deepEqual(hop.values, {});
    }
    const preview = await request(cfg.previewOrigins[0], {
      'x-DAM-verification-token':token, 'X-DAM-Aux':auxToken, 'X-Reflected':token, Cookie:token,
      Accept:'text/html'
    }, requestId);
    assert.equal(preview.method,'Fetch.continueRequest');
    assert.deepEqual(preview.values, {accept:'text/html'});
    const response = new Promise(resolve => intercepted.set(requestId, resolve));
    socket.deliver({method:'Fetch.requestPaused',sessionId:'fixture',params:{
      requestId,request:{url},responseStatusCode:200,responseHeaders:[
        {name:'X-DAM-Verification-Token',value:token},
        {name:'Set-Cookie',value:'verification='+auxToken+'; Secure'},
        {name:'Set-Cookie',value:'session='+cookie+'; Secure'},
        {name:'Content-Type',value:'text/html'}
      ]
    }});
    const stripped = await response;
    intercepted.delete(requestId);
    assert.equal(stripped.method,'Fetch.continueResponse');
    assert.deepEqual(stripped.params.responseHeaders,[
      {name:'Set-Cookie',value:'session='+cookie+'; Secure'},{name:'Content-Type',value:'text/html'}
    ]);
  },
  evaluate: async (fn,args) => {
    assert.ok(legacy, "the generic fixture home page has connect-src 'none'");
    assert.equal(Boolean(cfg.production.managed),false);
    setProbeGlobals();
    return fn(args);
  }
};
function setProbeGlobals() {
    global.location = {origin};
    global.fetch = async (url,options) => {
      assert.equal(url.href, origin+(legacy?'/api/ops/me':'/api/ready'));
      assert.equal(options.method, legacy?'POST':'GET');
      assert.equal(options.mode, legacy?undefined:'same-origin');
      assert.equal(options.redirect, legacy?undefined:'error');
      if (legacy) assert.deepEqual(options.body, '{}');
      await authenticated(url.href);
      const status = cfg.authRejected ? 403 : cfg.badStatus ? 201 : 200;
      return {url:url.href, status, ok:true,
        json:async()=>legacy?{email:'site-agents'}:{identity:cfg.badIdentity?'wrong':'dam-agents'}};
    };
}
const context = {pages:()=>[page],cookies:async()=>[{value:cookie}],routeWebSocket:async()=>{},close:async()=>{}};
module.exports = {chromium:{connectOverCDP:async()=>({contexts:()=>[context]})}};
`
