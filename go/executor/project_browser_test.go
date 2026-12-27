package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
)

const (
	browserTestOrigin  = "https://dam.invalid"
	browserTestPreview = "http://127.0.0.1:4173"
	browserTestToken   = `invented-dam-"token\fixture`
)

// Own test O10: a project's browser opens only the granted sites, and neither a credential nor private page content of
// a production site leaves it.
func TestProjectBrowser(t *testing.T) {
	t.Run("grant", browserNeedsProjectGrant)
	t.Run("production", browserKeepsCredentials)
	t.Run("private production", browserHidesPrivatePages)
	t.Run("revoked", browserStopsAfterRevocation)
	t.Run("did not start", browserThatDidNotStartSaysSo)
	t.Run("site pass", sitePassFollowsNoRedirect)
	if os.Getenv("FLEET_BROWSER_SMOKE_EXECUTABLE") != "" {
		t.Run("Linux browser smoke", browserInteractionSmoke)
	}
}

// The request's own timer ends a start that hangs: that is a launch failure, never a slow page.
func browserThatDidNotStartSaysSo(t *testing.T) {
	// A Chromium that publishes its DevTools endpoint and never accepts the connection, as a nested sandbox leaves it.
	dir := browserFixture(t, "module.exports={chromium:{connectOverCDP:()=>new Promise(()=>{})}};", enc(M{"site": M{"previewOrigins": []string{browserTestPreview}}}))
	chromium := filepath.Join(dir, "chromium")
	noErr(t, os.WriteFile(chromium, []byte("#!/bin/sh\nfor a; do case $a in --user-data-dir=*) printf '9\\n/devtools/browser/00000000-0000-0000-0000-000000000000' > \"${a#*=}/DevToolsActivePort\";; esac; done\nexec sleep 30\n"), 0o700))
	cfg, err := browserConfig(M{"projectId": "site"}, "", "")
	noErr(t, err)
	cfg["executable"], cfg["timeoutMs"] = chromium, 1000
	c := browserCommand(cfg, dir, false)
	c.Stdin = strings.NewReader(enc(M{"id": 1, "method": "tools/call", "params": M{"name": "navigate", "arguments": M{"url": browserTestPreview}}}))
	out, err := c.Output()
	noErr(t, err)
	want := "Browser operation failed [launch-failed]. The browser did not start; no page was reached. Check project-browser host readiness before opening the page again. Cause: CDP connect failed."
	if got := jStr(decM(strings.TrimSpace(string(out))), "error", "message"); got != want {
		t.Errorf("reply: %s", got)
	}
	for _, probe := range []struct {
		marker string
		want   error
	}{
		{"probe_timeout", context.DeadlineExceeded},
		{"identity_mismatch", browserProbeError("identity_mismatch")},
	} {
		cmd := exec.Command("/bin/sh", "-c", `printf '%s\n' "$1"; exit 1`, "probe", probe.marker)
		if err := browserProbeCommand(t.Context(), cmd, true); !errors.Is(err, probe.want) {
			t.Errorf("probe %s returned %v, want %v", probe.marker, err, probe.want)
		}
	}

}

func browserFixture(t *testing.T, script, bindings string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	module := mustWriteCleanup(t, filepath.Join(dir, "fixture.cjs"), script)
	t.Setenv("FLEET_BROWSER_BINDINGS", mustWriteCleanup(t, filepath.Join(dir, "bindings.json"), bindings))
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
	return dir
}

type browserStep struct {
	name string
	args M
	want string // the reply text; empty: refused
}

// browserReplies runs the steps in one browser and compares each reply.
func browserReplies(t *testing.T, cfg M, dir string, access M, steps []browserStep) {
	t.Helper()
	var requests []string
	for i, step := range steps {
		requests = append(requests, enc(M{"id": i + 1, "method": "tools/call", "params": M{"name": step.name, "arguments": step.args}}))
	}
	c := browserCommand(cfg, dir, false)
	if access != nil {
		pipe, err := browserPipe(access)
		noErr(t, err)
		defer pipe.Close()
		c.ExtraFiles = []*os.File{pipe}
	}
	c.Stdin = strings.NewReader(strings.Join(requests, "\n"))
	out, err := c.CombinedOutput()
	if strings.Contains(string(out), "invented-") {
		t.Error("a credential or private page content left the browser")
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || len(lines) != len(steps) {
		t.Fatalf("%d replies, want %d: %v", len(lines), len(steps), err)
	}
	for i, step := range steps {
		reply := decM(lines[i])
		if step.want == "" {
			if reply["error"] == nil || reply["result"] != nil {
				t.Errorf("step %d, %s %v: not refused", i+1, step.name, step.args)
			}
			continue
		}
		if content := jArr(reply, "result", "content"); len(content) != 1 || jStr(content[0], "text") != step.want {
			t.Errorf("step %d, %s %v: %s", i+1, step.name, step.args, lines[i])
		}
	}
}

func browserNeedsProjectGrant(t *testing.T) {
	// A launch would leave a file.
	dir := browserFixture(t, `
require('node:child_process').spawn=()=>{
  require('node:fs').writeFileSync(JSON.parse(process.argv[1]).marker,'spawned');
  throw Error('unexpected launch');
};
module.exports={chromium:{}};
`, enc(M{"": M{"previewOrigins": []string{browserTestPreview}}, "project": M{"previewOrigins": []string{browserTestPreview}}}))
	cfg, err := browserConfig(M{"projectId": "project"}, "", "")
	noErr(t, err)
	for name, payload := range map[string]M{
		"another project": {"projectId": "other", "project": M{"id": "project"}},
		"no identity":     {"project": M{"id": "project"}},
		"empty identity":  {"projectId": "", "project": M{"id": "project"}},
	} {
		if _, err := browserConfig(payload, "", ""); err == nil {
			t.Errorf("%s got the browser of the project", name)
		}
	}
	if _, err := browserConfig(M{"projectId": "other"}, contract.ProductionBrowserOrigin, ""); err == nil {
		t.Error("another project got the production of Fleet")
	}
	// The host reports the grant of the projects that ask for it, so the coordinator sends no run it must refuse.
	targets := []contract.HostReadinessTarget{{Project: "project", Browser: new(true)}, {Project: "other", Browser: new(true)}, {Project: "other", Browser: new(true)}, {Project: "plain"}}
	cache, first := &hostReadinessCache{}, time.Now()
	for _, now := range []time.Time{first, first.Add(time.Minute)} {
		reported := ""
		for _, e := range cache.observeAll(now, dir, nil, nil, targets) {
			if e.Check == contract.ReadinessCheckBrowserGrant {
				reported += fmt.Sprintf("%s %s since the first read %v; ", *e.Project, e.State, *e.Since == first.UnixMilli())
			}
		}
		if reported != "project passed since the first read true; other failed since the first read true; " {
			t.Errorf("the host reports the browser grants %q", reported)
		}
	}
	marker := filepath.Join(dir, "spawned")
	cfg["marker"] = marker
	browserReplies(t, cfg, dir, nil, []browserStep{
		{"navigate", M{"url": "http://127.0.0.1:9999/admin"}, ""},
		{"screenshot", M{}, ""},
		{"zoom", M{"percent": 125}, `{"status":"unsupported","reason":"page-zoom-runtime-unqualified"}`},
		{"zoom", M{"percent": 150}, ""},
	})
	if exists(marker) {
		t.Error("a refused call started the browser")
	}
}

// This smoke uses the normal adapter and its launcher. CI gives it a real Chromium
// binary and Playwright in a network namespace that has only its own loopback.
func browserInteractionSmoke(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	executable := os.Getenv("FLEET_BROWSER_SMOKE_EXECUTABLE")
	var outsideRequests atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outsideRequests.Add(1)
	}))
	defer outside.Close()
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, outside.URL, http.StatusFound)
			return
		}
		if r.URL.Path == "/tasks/T-FLT-993" {
			// Fleet normalizes the legacy task link during document startup.
			_, _ = fmt.Fprint(w, `<!doctype html><title>Task</title><script>history.replaceState(null, '', '/projects/tasks/T-FLT-993')</script>`)
			return
		}
		_, _ = fmt.Fprintf(w, `<!doctype html><title>Browser smoke</title>
<div style="height:3000px">
  <div id="pane" style="height:120px;overflow:auto;position:fixed;top:0;width:400px">
    <div class="dv-grid" style="height:400px">
      <div class="dv-fields dv-cols">Stage</div>
      <div class="dv-stage">PR checks
        <div class="dv-graph" style="position:relative;height:44px">
          <canvas style="width:100%%;height:100%%"></canvas>
          <i class="dv-point" style="position:absolute;left:40px;top:15px;width:7px;height:7px;background:black"
            onpointerup="this.dataset.observed = event.pointerType + ':' + event.isTrusted"></i>
        </div>
      </div>
      <div class="dv-stage"><button id="queue" popovertarget="card">Queue</button></div>
    </div>
  </div>
  <div id="card" class="chart-details" popover="auto" role="dialog" aria-label="Queue">
    <strong>Queue</strong>
    <div class="dv-inspect">
      <a href="/tasks/T-FLT-993" target="_blank" rel="noopener noreferrer">Task</a>
      <a id="outside" href="%s" target="_blank" rel="noopener noreferrer">PR</a>
    </div>
  </div>
</div>`, outside.URL)
	}))
	defer fixture.Close()
	cfg := M{"module": os.Getenv("FLEET_BROWSER_SMOKE_PLAYWRIGHT"), "executable": executable,
		"previewOrigins": []string{fixture.URL}, "timeoutMs": 6000}
	navigate := func(path string) browserStep {
		return browserStep{"navigate", M{"url": fixture.URL + path}, fmt.Sprintf(`{"result":null,"url":%q,"title":"Browser smoke"}`, fixture.URL+path)}
	}
	evaluate := func(expression, value string) browserStep {
		return browserStep{"evaluate", M{"expression": expression}, fmt.Sprintf(`{"result":%s,"url":%q,"title":"Browser smoke"}`, value, fixture.URL+"/")}
	}
	emulate := browserStep{"emulate", M{"viewport": "desktop", "colorScheme": "light"}, `{"width":1440,"height":900,"colorScheme":"light","deviceScaleFactor":1}`}
	closeBrowser := browserStep{"close", M{}, "Browser closed"}
	const marker = `.dv-grid > .dv-stage:nth-of-type(2) .dv-graph > .dv-point:nth-child(2)`
	const task = `.chart-details a[href="/tasks/T-FLT-993"]`
	focus := `[document.activeElement.getAttribute('href'), document.hasFocus(), scrollY, document.querySelector('#pane').scrollTop, document.querySelector('#card:popover-open')?.getAttribute('aria-label')]`
	const focused = `["/tasks/T-FLT-993",true,321,77,"Queue"]`
	browserReplies(t, cfg, dir, nil, []browserStep{
		emulate, navigate("/"),
		{"tap", M{"selector": marker}, fmt.Sprintf(`{"result":{"pointerdown":{"pointerType":"touch","isTrusted":true},"pointerup":{"pointerType":"touch","isTrusted":true}},"url":%q,"title":"Browser smoke"}`, fixture.URL+"/")},
		evaluate(`document.querySelector('.dv-point').dataset.observed`, `"touch:true"`),
		{"click", M{"selector": "#queue"}, fmt.Sprintf(`{"result":null,"url":%q,"title":"Browser smoke"}`, fixture.URL+"/")},
		{"open_tab", M{"selector": "#outside"}, ""},
		evaluate(`(() => { document.querySelector(`+enc(task)+`).focus(); window.scrollTo(0,321); document.querySelector('#pane').scrollTop=77; return `+focus+`; })()`, focused),
		{"open_tab", M{"selector": task}, fmt.Sprintf(`{"url":%q,"focused":true}`, fixture.URL+"/projects/tasks/T-FLT-993")},
		{"open_tab", M{"selector": task}, ""},
		{"return_tab", M{}, fmt.Sprintf(`{"url":%q,"focused":true}`, fixture.URL+"/")},
		evaluate(focus, focused),
		{"zoom", M{"percent": 200}, `{"status":"unsupported","reason":"page-zoom-runtime-unqualified"}`},
		evaluate(focus, focused),
		{"return_tab", M{}, ""},
		{"navigate", M{"url": fixture.URL + "/redirect"}, ""},
		closeBrowser,
	})
	if n := outsideRequests.Load(); n != 0 {
		t.Fatalf("the ungranted origin received %d requests", n)
	}
	if os.Getenv("FLEET_BROWSER_SMOKE_ZOOM") == "1" {
		cfg["qualifyPageZoom"] = true
		zoom := func(percent int) browserStep {
			return browserStep{"zoom", M{"percent": percent}, fmt.Sprintf(`{"status":"configured","percent":%d}`, percent)}
		}
		metrics := func(percent int) browserStep {
			return evaluate(`[innerWidth, innerHeight, Math.round(devicePixelRatio * 100), visualViewport.scale]`,
				fmt.Sprintf("[%d,%d,%d,1]", 144000/percent, 90000/percent, percent))
		}
		browserReplies(t, cfg, dir, nil, []browserStep{
			zoom(100), emulate, navigate("/"), metrics(100), closeBrowser,
			zoom(125), emulate, navigate("/"), metrics(125),
			{"zoom", M{"percent": 100}, ""}, metrics(125),
			{"navigate", M{"url": fixture.URL + "/redirect"}, ""}, closeBrowser,
			zoom(200), emulate, navigate("/"), metrics(200), closeBrowser,
			emulate, navigate("/"), metrics(100), closeBrowser,
			zoom(200), zoom(100), emulate, navigate("/"), metrics(100), closeBrowser,
		})
		if n := outsideRequests.Load(); n != 0 {
			t.Fatalf("the ungranted origin received %d requests during zoom qualification", n)
		}
		t.Log("managed zoom measured 100%, 125%, 200%, default reset after close, and explicit 100% reset")
	}
	if profiles, err := filepath.Glob(filepath.Join(dir, "fleet-browser-*")); err != nil || len(profiles) != 0 {
		t.Fatalf("browser profiles remain after close: %v, %v", profiles, err)
	}
}

func browserKeepsCredentials(t *testing.T) {
	dir := browserFixture(t, browserSiteFixture+browserInteractionFixture, enc(M{"site": M{"previewOrigins": []string{browserTestPreview}}}))
	cfg, err := browserConfig(M{"projectId": "site"}, browserTestOrigin, "")
	noErr(t, err)
	cfg["timeoutMs"] = 3000
	browserReplies(t, cfg, dir, browserTestAccess(browserTestOrigin), []browserStep{
		{"navigate", M{"url": browserTestOrigin, "includeText": true},
			`{"result":null,"url":"https://dam.invalid/","title":"[redacted]","text":"[redacted] [redacted] [redacted]"}`},
		{"navigate", M{"url": browserTestOrigin + ".evil.invalid"}, ""},
		{"open_tab", M{"selector": "#outside"}, ""},
		{"return_tab", M{}, ""},
		{"open_tab", M{"selector": "#card"}, `{"url":"https://dam.invalid/canonical-card","focused":true}`},
		{"navigate", M{"url": browserTestPreview}, ""},
		{"open_tab", M{"selector": "#card"}, ""},
		{"return_tab", M{}, `{"url":"https://dam.invalid/","focused":true}`},
		{"tap", M{"selector": "#card"},
			`{"result":{"pointerdown":{"pointerType":"touch","isTrusted":true},"pointerup":{"pointerType":"touch","isTrusted":true}},"url":"https://dam.invalid/","title":"[redacted]"}`},
		{"tap", M{"selector": "#card", "force": true}, ""},
		{"close", M{}, "Browser closed"},
		{"navigate", M{"url": browserTestOrigin}, `{"result":null,"url":"https://dam.invalid/","title":"[redacted]"}`},
		{"navigate", M{"url": browserTestOrigin + "/protocol-loss"}, ""},
	})
}

func browserTestAccess(origin string) M {
	return M{"production": M{"origin": origin,
		"headers":        []M{{"name": "X-DAM-Verification-Token", "value": browserTestToken}, {"name": "X-DAM-Aux", "value": "invented-dam-secondary"}},
		"readinessProbe": M{"path": "/site/verification", "method": "GET", "status": 200}}}
}

// DAM pages hold personal data: only named checks answer, never page content.
func browserHidesPrivatePages(t *testing.T) {
	const dam = "https://revilio.com"
	dir := browserFixture(t, browserSiteFixture+browserPrivateFixture, enc(M{"dam": M{"previewOrigins": []string{browserTestPreview}}}))
	cfg, err := browserConfig(M{"projectId": "dam"}, dam, "")
	noErr(t, err)
	cfg["timeoutMs"], cfg["captureDir"] = 3000, dir
	const loaded = `{"loaded":true}`
	open := browserStep{"navigate", M{"url": dam + "/model/list"}, loaded}
	steps := []browserStep{open, {"assert", M{"check": "modelsHeading"}, `{"visible":true}`}}
	for _, refused := range []browserStep{
		{"read", M{}, ""},
		{"evaluate", M{"expression": "document.documentElement.outerHTML"}, ""},
		{"screenshot", M{}, ""},
		{"click", M{"selector": "a"}, ""},
		{"fill", M{"selector": "input", "value": "invented"}, ""},
		{"assert", M{"check": "modelsHeading", "selector": "body"}, ""},
		{"assert", M{"check": "documentText"}, ""},
	} {
		steps = append(steps, open, refused)
	}
	for _, url := range []string{
		dam + "/uploads/invented.jpg", dam + "/project/missing?id=101&verification_producer_id=201&format=csv", dam + "/video/view?id=101&id=102",
		dam + "/%6dodel/list", dam + "/uploads/%2e%2e/model/list", dam + ".invalid/model/list",
	} {
		steps = append(steps, browserStep{"navigate", M{"url": url}, ""})
	}
	browserReplies(t, cfg, dir, browserTestAccess(dam), steps)
	if captures, err := filepath.Glob(filepath.Join(dir, "browser-capture-*")); err != nil || len(captures) != 0 {
		t.Errorf("a screenshot of a private page was stored: %v, %v", captures, err)
	}
}

// The browser asks the run's owner before it opens a managed production site, and the owner asks the coordinator.
func browserStopsAfterRevocation(t *testing.T) {
	generation, status := "current", http.StatusOK
	capture := true
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		noErr(t, json.NewEncoder(w).Encode(contract.BrowserAccessReply{Managed: new(true), Generation: &generation, Capture: &capture}))
	}))
	defer coordinator.Close()
	origin := contract.ProductionBrowserOrigin
	dir := browserFixture(t, browserSiteFixture+`
page.goto = async url => {
  sends(await paused(url), expected);
  sends(await paused(origin+'/api/ops/me', {}, {}, 'POST'), expected);
  refuses(await paused(origin+'/api/ops/session_start', {}, {}, 'POST'));
  refuses(await paused(origin+'/api/tools', {}, {}, 'POST'));
  refuses(await paused(origin+'.invalid/live'));
  refuses(await paused(cfg.previewOrigins[0]));
};
page.screenshot = async () => Buffer.from('89504e470d0a1a0a0000000d494844520000000100000001080600000000000000','hex');
global.fetch = async (url, options) => {
  assert.equal(url.href, origin+'/site/verification');
  assert.equal(options.redirect, 'error');
  assert.equal(options.headers.get('x-dam-verification-token'), token);
  return {url:url.href, status:cfg.expiredProviderToken ? 403 : 200, json:async()=>({email:'site-agents'})};
};
`, enc(M{"fleet": M{"previewOrigins": []string{browserTestPreview}}}))
	payload := M{"projectId": contract.ProductionBrowserProject}
	cfg, err := browserConfig(payload, origin, contract.ProductionBrowserTarget)
	noErr(t, err)
	if cfg["production"].(M)["capture"] != nil {
		t.Fatal("target identity alone enabled Fleet production capture")
	}
	access := browserTestAccess(origin)
	production := access["production"].(M)
	production["readinessProbe"].(M)["identityField"] = "email"
	production["readinessProbe"].(M)["expectedIdentity"] = contract.ProductionBrowserIdentity
	// The runner's installed Node can belong to another user. Give the mocked
	// runtime an executable owned by this test and keep the real Node interpreter.
	node, err := exec.LookPath("node")
	noErr(t, err)
	node, err = filepath.Abs(node)
	noErr(t, err)
	nodeShim := filepath.Join(dir, "node")
	noErr(t, os.WriteFile(nodeShim, []byte("#!/bin/sh\nexec "+shQuote(node)+" \"$@\"\n"), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", nodeShim)
	grant := typed[contract.BrowserAccessReply](json.RawMessage(enc(M{
		"production": production, "managed": true, "capture": true, "generation": generation, "targetId": contract.ProductionBrowserTarget,
	})))
	readOnlyGrant := grant
	readOnlyGrant.Capture = new(false)
	readOnly, err := newBrowserAuthority(payload, readOnlyGrant)
	noErr(t, err)
	browserReplies(t, readOnly.Config, dir, access, []browserStep{
		// The page fixture also checks that read-only POST /me works and write POSTs are blocked.
		{"navigate", M{"url": origin}, `{"result":null,"url":"https://fleet.ufobe.com/","title":"[redacted]"}`},
		{"screenshot", M{}, ""},
	})
	authority, err := newBrowserAuthority(payload, grant)
	noErr(t, err)
	for _, other := range []contract.BrowserAccessReply{
		{Capture: new(true), ClientId: "invented-id", ClientSecret: "invented-secret"},
		{Capture: grant.Capture, Managed: grant.Managed, Generation: grant.Generation, Production: grant.Production, TargetId: new("other")},
	} {
		if _, err := newBrowserAuthority(payload, other); err == nil {
			t.Error("received capture access without the exact managed grant")
		}
	}
	cfg = authority.Config
	cfg["captureDir"] = dir
	cfg["timeoutMs"], cfg["checkGeneration"], cfg["generationCheckMs"], cfg["ownedExecutor"] = 3000, true, 60_000, exe()

	// This process stands for the run, its guardian and its browser.
	pid := os.Getpid()
	id, err := identity(pid)
	noErr(t, err)
	owner := &mcpOwner{local: &workerMCPStore{root: pid, rootID: id}, onBrowserCall: func(string) bool { return true },
		browser: &browserAuthority{Config: cfg, Node: exe(), Fence: &siteBrowserFence{Coordinator: coordinator.URL, Capture: true, Request: contract.BrowserAccessRequest{
			Managed: new(true), ProjectId: contract.ProductionBrowserProject, TargetId: new(contract.ProductionBrowserTarget), Generation: new("current")}}},
		generations: map[string]*mcpGeneration{"g": {guardian: pid, guardianID: id,
			targets: map[string]mcpTarget{"fleet-browser-chromium": {path: cfg["executable"].(string)}}}}}
	root, err := os.MkdirTemp("/tmp", "fleet-browser-") // short: a socket path is limited to about 100 bytes
	noErr(t, err)
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "owner.sock")
	listener, err := net.Listen("unix", socket)
	noErr(t, err)
	defer listener.Close()
	noErr(t, os.Chmod(socket, 0o600)) // as the owner makes it: the generation check connects only to such a socket
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			if raw, err := decodeObject(json.NewDecoder(c)); err == nil {
				_, _, _, err = owner.generationRequest(nil, pid, raw)
				json.NewEncoder(c).Encode(M{"registered": err == nil})
			}
			c.Close()
		}
	}()
	t.Setenv("FLEET_MCP_OWNER", socket)
	t.Setenv("FLEET_MCP_GENERATION", "g")
	check := func(name, reply string) {
		t.Helper()
		for _, action := range []string{"browser-authority", "browser-generation", "browser-call"} {
			if _, _, _, err := owner.generationRequest(nil, pid, M{"action": action, "generation": "g", "path": "/"}); (err == nil) != (reply != "") {
				t.Errorf("%s, %s: %v", name, action, err)
			}
		}
		browserReplies(t, cfg, dir, access, []browserStep{{"navigate", M{"url": origin}, reply}})
	}
	loaded := `{"result":null,"url":"https://fleet.ufobe.com/","title":"[redacted]"}`
	check("current grant", loaded)
	for _, expired := range []bool{false, true} {
		cfg["expiredProviderToken"] = expired
		cmd := browserCommand(cfg, dir, false)
		pipe, err := browserPipe(access)
		noErr(t, err)
		cmd.ExtraFiles = []*os.File{pipe}
		cmd.Stdin = strings.NewReader(
			enc(M{"id": 1, "method": "tools/call", "params": M{"name": "navigate", "arguments": M{"url": origin + "/live"}}}) + "\n" +
				enc(M{"id": 2, "method": "tools/call", "params": M{"name": "screenshot", "arguments": M{}}}))
		out, err := cmd.CombinedOutput()
		pipe.Close()
		noErr(t, err)
		if strings.Contains(string(out), "possiblePersonalData") == expired {
			t.Fatalf("unexpected capture receipt with provider token expired=%v: %s", expired, out)
		}
	}
	pictures, err := filepath.Glob(filepath.Join(dir, "browser-capture-*", "*.png"))
	noErr(t, err)
	if len(pictures) != 1 {
		t.Fatalf("expected one capture, got %v", pictures)
	}
	marked, err := isSiteScreenshot(pictures[0])
	noErr(t, err)
	if !marked {
		t.Error("PNG lost its sensitive classification")
	}
	capture = false
	check("capture revoked without a generation change", "")
	capture = true
	generation = "next"
	check("replaced grant", "")
	generation, status = "current", http.StatusForbidden
	check("revoked grant", "")
}

// browserSiteFixture replaces Chromium and the site: it checks which requests carry the credentials.
const browserSiteFixture = `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const {EventEmitter} = require('node:events');
const cfg = JSON.parse(process.argv[1]);
const origin = cfg.production.origin;
assert.equal(process.argv.some(arg => arg.includes('invented-')), false);
assert.equal(Object.values(process.env).some(value => value.includes('invented-')), false);
const token = 'invented-dam-"token\\fixture';
const auxToken = 'invented-dam-secondary';
const cookie = 'invented-browser-cookie';
const expected = {'x-dam-verification-token':token, 'x-dam-aux':auxToken};
let socket;
let requestID = 0;
let lateTabReply;
let createFixtureTab;
const intercepted = new Map();
const closedTargets = new Set();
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
    if (sessionId==='extra' && params.requestId==='in-flight') {
      lateTabReply={id,error:{code:-32001,message:'Session with given id not found.'}};
      return;
    }
    queueMicrotask(() => {
      this.deliver({id, result: method === 'Page.getFrameTree' ? {frameTree:{frame:{id:'top'}}} :
        method === 'Target.createTarget' ? {targetId:'extra'} : {}});
      if (method === 'Target.createTarget') createFixtureTab();
      if (method === 'Target.setAutoAttach' && !sessionId) this.deliver({
        method:'Target.attachedToTarget', params:{sessionId:'fixture',targetInfo:{type:'page',targetId:'page'}}
      });
      if (method === 'Target.closeTarget') closedTargets.add(params.targetId);
      if (['Fetch.continueRequest','Fetch.failRequest','Fetch.continueResponse'].includes(method))
        intercepted.get(params.requestId)({method, params});
    });
  }
}
global.WebSocket = Socket;
// paused sends one request or response of the page to the browser's policy and returns the decision.
async function paused(url, params = {}, headers = {}, method = 'GET', sessionId = 'fixture') {
  const requestId = String(++requestID);
  const decision = new Promise(resolve => intercepted.set(requestId, resolve));
  socket.deliver({method:'Fetch.requestPaused',sessionId,params:{requestId, frameId:'top', request:{url,method,headers}, ...params}});
  const reply = await decision;
  intercepted.delete(requestId);
  return {requestId, method:reply.method, params:reply.params,
    headers:Object.fromEntries((reply.params.headers || []).map(({name,value})=>[name.toLowerCase(),value]))};
}
const sends = (reply, headers) => {
  assert.equal(reply.method, 'Fetch.continueRequest');
  assert.deepEqual(reply.headers, headers);
};
const refuses = reply => assert.equal(reply.method, 'Fetch.failRequest');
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
  url: () => origin + '/',
  setContent: async () => {},
  title: async () => token,
  locator: () => ({innerText:async()=>token+' '+auxToken+' '+cookie}),
  on: () => {},
  off: () => {},
  goto: async url => {
    if (url === origin+'/protocol-loss') {
      socket.disconnect();
      return;
    }
    assert.equal(url, origin);
    const opened = await paused(url, {}, {'x-DAM-verification-token':'stale'});
    sends(opened, expected);
    const redirected = {redirectedRequestId:opened.requestId};
    for (const target of [origin.replace('https:', 'http:'), origin+':444', origin+'.evil.invalid', 'blob:'+origin+'/fixture'])
      refuses(await paused(target, redirected, expected));
    sends(await paused(cfg.previewOrigins[0], redirected, {'x-DAM-verification-token':token, 'X-Reflected':token, Cookie:token, Accept:'text/html'}),
      {accept:'text/html'});
    const answered = await paused(url, {responseStatusCode:200, responseHeaders:[
      {name:'X-DAM-Verification-Token',value:token}, {name:'Set-Cookie',value:'verification='+auxToken+'; Secure'}, {name:'Content-Type',value:'text/html'}]});
    assert.deepEqual(answered.params.responseHeaders, [{name:'Content-Type',value:'text/html'}]);
  },
};
const context = {pages:()=>[page],cookies:async()=>[{value:cookie}],routeWebSocket:async()=>{},close:async()=>{}};
module.exports = {chromium:{connectOverCDP:async()=>({contexts:()=>[context]})}};
`

// The adapter fixture checks dispatch, scope and cleanup. Chromium event trust and foreground focus need live evidence.
const browserInteractionFixture = `
let resolveTab, activePage=page, extraClosed=0, touchEnabled=false;
const extraPage={
  url:()=>origin+'/canonical-card',
  goto:async url=>{
    assert.equal(url,origin+'/card');
    refuses(await paused(origin+'/other',{resourceType:'Document'}, {},'GET','extra'));
    sends(await paused(url,{resourceType:'Document'}, {},'GET','extra'),expected);
    refuses(await paused(cfg.previewOrigins[0],{},expected,'GET','extra'));
    assert.deepEqual([...closedTargets],['unsolicited']);
    socket.deliver({method:'Fetch.requestPaused',sessionId:'extra',params:{
      requestId:'in-flight',request:{url:origin+'/poll'},responseStatusCode:200,
    }});
    return {ok:()=>true,url:()=>url};
  },
  on:()=>{},
  bringToFront:async()=>{activePage=extraPage;},
  evaluate:async()=>activePage===extraPage,
  close:async()=>{
    assert.ok(lateTabReply);
    socket.deliver(lateTabReply);
    socket.deliver({method:'Target.detachedFromTarget',params:{sessionId:'extra'}});
    extraClosed++;
  },
};
page.bringToFront=async()=>{activePage=page;};
page.evaluate=async (_,selector)=>{
  if (!selector) return activePage===page && extraClosed===1;
  return selector==='#outside'?cfg.previewOrigins[0]:origin+'/card';
};
const select=page.locator;
page.locator=selector=>({
  ...select(selector),
  click:async options=>{
    assert.equal(selector,'css=#card');
    assert.equal(options.trial,true);
  },
  boundingBox:async()=>({x:4,y:6,width:12,height:18}),
});
context.waitForEvent=()=>new Promise(resolve=>{resolveTab=resolve;});
createFixtureTab=()=>{
  socket.deliver({method:'Target.attachedToTarget',params:{
    sessionId:'extra',targetInfo:{type:'page',targetId:'extra'},
  }});
  socket.deliver({method:'Target.attachedToTarget',params:{
    sessionId:'unsolicited',targetInfo:{type:'page',targetId:'unsolicited',openerId:'page'},
  }});
  resolveTab(extraPage);
};
let touchEvents=[];
context.newCDPSession=async current=>({
  detach:async()=>assert.equal(touchEnabled,false),
  send:async (method,params)=>{
    if (current===extraPage) {
      assert.equal(method,'Target.getTargetInfo');
      return {targetInfo:{targetId:'extra'}};
    }
    if (method==='Page.getFrameTree') return {frameTree:{frame:{id:'top'}}};
    if (method==='Page.createIsolatedWorld') return {executionContextId:15};
    if (method==='Runtime.evaluate') {
      assert.equal(params.contextId,15);
      if (params.expression!=='finishFleetTap()') return {result:{value:true}};
      assert.deepEqual(touchEvents,['touchStart','touchEnd']);
      return {result:{value:{pointerdown:{pointerType:'touch',isTrusted:true},pointerup:{pointerType:'touch',isTrusted:true}}}};
    }
    if (method==='Emulation.setTouchEmulationEnabled') {
      touchEnabled=params.enabled;
      return {};
    }
    assert.equal(method,'Input.dispatchTouchEvent');
    assert.equal(touchEnabled,true);
    assert.deepEqual(params.touchPoints,params.type==='touchStart'?[{x:10,y:15}]:[]);
    touchEvents.push(params.type);
  },
});
`

const browserPrivateFixture = `
const html = (url, extra = []) => paused(url, {resourceType:'Document', responseStatusCode:200,
  responseHeaders:[{name:'Content-Type',value:'text/html'}, ...extra]});
let exercised, currentURL = 'about:blank';
page.url = () => currentURL;
page.goto = async url => {
  sends(await paused(url, {resourceType:'Document'}, {'X-DAM-Aux':auxToken, Cookie:cookie, Referer:origin+'/invented-private'}), expected);
  assert.equal((await html(url)).method, 'Fetch.continueResponse');
  if (!exercised) {
    const model = origin+'/model/list';
    for (const [target,resourceType] of [
      [origin+'/media/invented.mp4','Media'], [origin+'/i.php?f=invented','Image'], [origin+'/video/documents-zip?id=101','Document'],
      [model,'XHR'], ['https://other.invalid/model/list','Document'],
    ]) refuses(await paused(target, {resourceType}));
    refuses(await paused(model, {resourceType:'Document'}, {}, 'POST'));
    refuses(await html(model, [{name:'Content-Disposition',value:'attachment'}]));
    for (const to of ['/media/invented.mp4', '//other.invalid/', 'data:text/html,invented'])
      refuses(await paused(model, {resourceType:'Document', responseStatusCode:302, responseHeaders:[{name:'Location',value:to}]}));
    exercised = true;
  }
  currentURL = url;
  return {ok:()=>true};
};
page.title = async () => 'invented-private-title';
page.evaluate = async () => 'invented-private-dom';
page.locator = () => ({innerText:async()=>'invented-private-body'});
page.getByRole = () => ({isVisible:async()=>true});
`
