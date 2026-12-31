package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/phaseadmission"
)

func browserSceneAdmissionSmoke(t *testing.T, owner *mcpOwner, dir, captures string, grant func(<-chan string, ...func()) phaseadmission.Key, settle func(string, phaseadmission.Key, ...bool)) {
	t.Helper()
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", os.Getenv("FLEET_BROWSER_SMOKE_PLAYWRIGHT"))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", os.Getenv("FLEET_BROWSER_SMOKE_EXECUTABLE"))
	scene := &browserSceneScope{Checkout: dir, Execution: owner.execution}
	source := filepath.Join(scene.directory(), "fixture")
	noErr(t, os.MkdirAll(source, 0o700))
	recipe := `{"version":1,"path":"/fixture"}`
	digest := sha([]byte("fleet:preview-recipe:v1\x00" + recipe))
	html := []byte(`<!doctype html><body data-preview-recipe="` + digest + `"><main>scoped fixture scene</main></body>`)
	htmlSHA := sha(html)
	noErr(t, os.WriteFile(filepath.Join(source, "preview.html"), html, 0o600))
	noErr(t, os.WriteFile(filepath.Join(source, "recipe.json"), []byte(recipe[:len(recipe)-1]+fmt.Sprintf(`,"digest":%q,"html":%q}`, digest, htmlSHA)), 0o600))
	cfg := M{"module": os.Getenv("FLEET_PLAYWRIGHT_MODULE"), "executable": os.Getenv("FLEET_BROWSER_EXECUTABLE"),
		"ownedExecutor": exe(), "previewOrigins": []string{}, "privateScenes": true, "captureDir": captures}
	node, err := exec.LookPath("node")
	noErr(t, err)
	owner.mu.Lock()
	owner.browser = &browserAuthority{Node: node, Config: cfg, Scene: scene}
	owner.mu.Unlock()
	servers, err := wrapMCPServers(M{"project-browser": projectBrowserServer(cfg, true)}, owner.socket, dir)
	noErr(t, err)
	cmd := exec.Command(exe(), jStrings(jAt(servers, "project-browser", "args"))...)
	cmd.Dir, cmd.Stderr = dir, os.Stderr
	in, err := cmd.StdinPipe()
	noErr(t, err)
	out, err := cmd.StdoutPipe()
	noErr(t, err)
	noErr(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	result := bufio.NewReader(out)
	send := func(name string, args M) {
		_, err := fmt.Fprintln(in, enc(M{"id": 1, "method": "tools/call", "params": M{"name": name, "arguments": args}}))
		noErr(t, err)
	}
	read := func() M {
		line, err := result.ReadString('\n')
		noErr(t, err)
		return decM(line)
	}
	send("open_scene", M{"name": "fixture", "recipeDigest": digest, "htmlSha256": strings.Repeat("0", 64)})
	if read()["error"] == nil {
		t.Fatal("private scene accepted mismatched HTML")
	}
	send("open_scene", M{"name": "fixture", "recipeDigest": digest, "htmlSha256": htmlSHA})
	key := grant(nil)
	if reply := read(); reply["error"] != nil {
		t.Fatalf("private scene start: %v", reply["error"])
	}
	send("read", M{})
	if reply := read(); !strings.Contains(enc(reply), "scoped fixture scene") {
		t.Fatal("admitted scene document missing")
	}
	send("screenshot", M{})
	if reply := read(); !strings.Contains(enc(reply), ".png") {
		t.Fatalf("scene original missing: %v", reply["error"])
	}
	send("close", M{})
	if reply := read(); reply["error"] != nil {
		t.Fatalf("scene close: %v", reply["error"])
	}
	settle("private scene", key)

	send("open_scene", M{"name": "fixture", "recipeDigest": digest, "htmlSha256": htmlSHA})
	key = grant(nil)
	if reply := read(); reply["error"] != nil {
		t.Fatalf("private scene start before transport loss: %v", reply["error"])
	}
	noErr(t, cmd.Process.Kill())
	_ = cmd.Wait()
	settle("private scene after MCP transport loss", key)
}

func browserPassiveAdmissionSmoke(t *testing.T, dir string, binding *heavyLocalBinding, grant func(<-chan string, ...func()) phaseadmission.Key, settle func(string, phaseadmission.Key, ...bool), setAccess func(contract.BrowserAccessReply)) {
	t.Helper()
	t.Setenv("FLEET_HEAVY_COMMAND_JOURNAL", binding.Journal)
	t.Setenv("FLEET_HOST_SECRET_FILE", binding.SecretFile)
	t.Setenv("FLEET_HEAVY_CHROME_BYTES", fmt.Sprint(binding.ChromeBytes))
	t.Setenv("FLEET_DATA_DIR", dir)
	e := &executor{host: binding.Host, url: binding.URL, token: "invented-browser-fixture-not-a-secret",
		root: dir, stopCtx: t.Context(), workerSlicePath: binding.Slice, heavyJournalPath: binding.Journal}
	runtime := configuredLocalBrowser()
	if runtime.node == "" {
		t.Fatal("fixture Chromium runtime unavailable")
	}
	// Age an in-memory observation. The subsequent refresh is the real
	// background sampler with its normal browser and admission launch.
	e.browserLaunch.runtime = runtime
	e.browserLaunch.last = time.Now().Add(-browserReadinessInterval / 2)
	e.sampleLocalBrowser(runtime, true)
	e.browserLaunch.Lock()
	freshAttempt := e.browserLaunch.attempt
	e.browserLaunch.last = time.Now().Add(-browserReadinessInterval - time.Second)
	e.browserLaunch.Unlock()
	if freshAttempt != nil {
		t.Fatal("fresh browser proof unexpectedly refreshed")
	}
	e.sampleLocalBrowser(runtime, true)
	e.browserLaunch.Lock()
	attempt := e.browserLaunch.attempt
	e.browserLaunch.Unlock()
	if attempt == nil {
		t.Fatal("aged browser proof did not schedule refresh")
	}
	key := grant(nil)
	<-attempt.done
	_, reason := e.sampleLocalBrowser(runtime, false)
	if reason != "" {
		t.Fatalf("passive local refresh failed: %s", reason)
	}
	settle("passive local refresh", key)
	t.Log("refresh age injected; next proof came from real scoped Chromium and MCP")

	var identities atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/me" {
			identities.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"email":"invented-fixture"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<title>scoped browser identity fixture</title>")
	}))
	defer target.Close()
	// Trust only the concrete local fixture leaf key for this browser.
	// The regular production executable and policy are unchanged.
	spki := sha256.Sum256(target.Certificate().RawSubjectPublicKeyInfo)
	chrome := filepath.Join(dir, "fixture-chromium")
	quoted := strings.ReplaceAll(runtime.executable, "'", `'\''`)
	command := fmt.Sprintf("#!/bin/sh\nexec '%s' --ignore-certificate-errors-spki-list=%s \"$@\"\n", quoted, base64.StdEncoding.EncodeToString(spki[:]))
	noErr(t, os.WriteFile(chrome, []byte(command), 0o700))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", chrome)
	access := contract.BrowserAccessReply{Managed: new(true), TargetId: new("fixture"), Generation: new("generation-1"), IssuedAt: new(nowMs()),
		Production: &contract.BrowserProductionAccess{Origin: target.URL, Headers: []contract.BrowserSecretHeader{},
			ReadinessProbe: contract.BrowserProductionProbe{Path: "/me", Method: "GET", IdentityField: new("email"), ExpectedIdentity: new("invented-fixture")}}}
	setAccess(access)
	resolved, status := e.browserAccess(t.Context(), contract.ProductionBrowserProject)
	if status != http.StatusOK {
		t.Fatalf("passive production fixture authority response: status %d", status)
	}
	_, err := newBrowserAuthority(M{"projectId": contract.ProductionBrowserProject}, resolved)
	noErr(t, err)
	productionDone := make(chan string, 1)
	productionRuntime := configuredLocalBrowser()
	go func() {
		ready, detail, _ := e.probeProductionBrowser(t.Context(), productionRuntime)
		if (ready == nil || !*ready) && detail == "" {
			detail = "production probe not ready"
		}
		productionDone <- detail
	}()
	key = grant(productionDone)
	settle("passive production identity probe", key)
	key = grant(productionDone)
	if detail := <-productionDone; detail != "" || identities.Load() != 1 {
		t.Fatalf("passive production readiness failed: %s", detail)
	}
	settle("passive production MCP probe", key)

	ref := contract.BrowserTargetRef{ProjectId: "fixture", TargetId: "fixture"}
	siteDone := make(chan struct{})
	go func() { e.probeSiteTarget(ref); close(siteDone) }()
	key = grant(nil)
	<-siteDone
	settle("passive site identity probe", key)
	observation := e.siteHealth.proof[siteObservationKey{project: ref.ProjectId, target: ref.TargetId}]
	if observation.ReasonCode != "verified" || observation.Generation != "generation-1" || identities.Load() != 2 {
		t.Fatal("site readiness proof missing or incorrectly bound")
	}

	// Change the coordinator's generation after submit but before release
	// of the fixture's wait gate.
	siteDone = make(chan struct{})
	go func() { e.probeSiteTarget(ref); close(siteDone) }()
	key = grant(nil, func() {
		access.Generation = new("generation-2")
		setAccess(access)
	})
	<-siteDone
	settle("passive site generation changed during wait", key, true)
	if identities.Load() != 2 {
		t.Fatal("revoked generation reached the previous site")
	}
}
