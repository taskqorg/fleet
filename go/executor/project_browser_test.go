package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"fleet/phaseadmission"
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
	t.Run("full screenshot", browserFullScreenshot)
	t.Run("site pass", sitePassFollowsNoRedirect)
	if os.Getenv("FLEET_BROWSER_SMOKE_REPLAY") != "" {
		t.Run("Linux zoom replay", browserZoomReplaySmoke)
		return
	}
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
	cfg, err := browserConfig(M{"projectId": "site"}, "")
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
	cfg, err := browserConfig(M{"projectId": "project"}, "")
	noErr(t, err)
	for name, payload := range map[string]M{
		"another project": {"projectId": "other", "project": M{"id": "project"}},
		"no identity":     {"project": M{"id": "project"}},
		"empty identity":  {"projectId": "", "project": M{"id": "project"}},
	} {
		if _, err := browserConfig(payload, ""); err == nil {
			t.Errorf("%s got the browser of the project", name)
		}
	}
	if _, err := browserConfig(M{"projectId": "other"}, contract.ProductionBrowserOrigin); err == nil {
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
	// Exercise the local grant consumer before this smoke starts the real
	// adapter. The HTTP fixture supplies coordinator directives only.
	request := contract.HeavyCommandRequest{
		ExecutionId:  new("fixture-browser-run"),
		Continuation: new("fixture-browser-command"),
		Ticket:       &contract.HeavyCommandTicket{RequestId: "fixture-browser", Generation: 2},
		Demands:      []contract.HeavyCommandDemand{{HostId: "fixture-host", Bytes: 1}},
	}
	var calls atomic.Int32
	grantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got contract.HeavyCommandRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil ||
			r.URL.Path != contract.RouteHeavyCommand.Path || got.Ticket == nil ||
			*got.Ticket != *request.Ticket || got.HostId != "fixture-host" ||
			str0(got.ExecutionId) != *request.ExecutionId {
			http.Error(w, "incorrect fixture admission binding", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := contract.HeavyCommandReply{Enabled: true, Continuation: request.Continuation, Work: []contract.HeavyCommandWork{}}
		switch {
		case calls.Add(1) == 1 && got.Action == "submit":
			reply.State = new(string(phaseadmission.Waiting))
		case got.Action == "status":
			profiles, err := filepath.Glob(filepath.Join(dir, "fleet-browser-*"))
			if err != nil || len(profiles) != 0 {
				http.Error(w, "browser profile before grant", http.StatusConflict)
				return
			}
			reply.State = new(string(phaseadmission.Granted))
			reply.Work = []contract.HeavyCommandWork{
				{Action: "start", Demand: request.Demands[0], Ticket: contract.HeavyCommandTicket{RequestId: "fixture-browser", Generation: 1, Round: 4}},
				{Action: "start", Demand: request.Demands[0], Ticket: contract.HeavyCommandTicket{RequestId: "fixture-browser", Generation: 2, Round: 5}},
			}
		default:
			http.Error(w, "incorrect fixture admission action", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer grantServer.Close()
	client := heavyCommandClient{host: "fixture-host",
		transport: newTransferClient(grantServer.URL, "invented-fixture-token", "fixture-host", nil)}
	ticket, err := client.localGrant(t.Context(), request)
	noErr(t, err)
	if ticket == nil || ticket.ID != "fixture-browser" || ticket.Generation != 2 || ticket.Round != 5 {
		t.Fatalf("incorrect browser launch ticket: %+v", ticket)
	}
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
		// A selector that matches nothing is refused, and the page stays open for the next step.
		{"click", M{"selector": `#queue:text-is("Host")`}, ""},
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
	browserFullScreenshotSmoke(t, executable, os.Getenv("FLEET_BROWSER_SMOKE_PLAYWRIGHT"))
}

// Page zoom on a granted read-only verification target through the installed unit: 100, 125, 200 and 100 again, with
// the grant's header, no write, no other origin, and an end of the browser when the grant goes.
func browserLiveZoomSmoke(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	var writes, outsideRequests atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { outsideRequests.Add(1) }))
	defer outside.Close()
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-DAM-Verification-Token") != browserTestToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><meta name="viewport" content="width=device-width"><title>live</title><body>live</body>`))
	}))
	defer fixture.Close()
	noErr(t, os.MkdirAll(filepath.Join(dir, "captures"), 0o700))
	grant := filepath.Join(dir, "granted")
	noErr(t, os.WriteFile(grant, nil, 0o600))
	owner := filepath.Join(dir, "owner")
	noErr(t, os.WriteFile(owner, []byte("#!/bin/sh\ntest -e '"+grant+"'\n"), 0o700))
	cfg := M{"module": os.Getenv("FLEET_BROWSER_SMOKE_PLAYWRIGHT"), "executable": os.Getenv("FLEET_BROWSER_SMOKE_EXECUTABLE"),
		"previewOrigins": []string{browserTestPreview}, "captureDir": filepath.Join(dir, "captures"), "timeoutMs": 60000,
		"zoomReplaySocket": envOr("FLEET_ZOOM_REPLAY_SOCKET", zoomReplaySocketPath), "ownedExecutor": owner,
		"checkGeneration": true, "generationCheckMs": 60000, "requestOutcomeOps": M{},
		"production": M{"origin": fixture.URL, "managed": true, "fleetReadOnly": true, "capture": true}}
	evaluate := func(expression, want string) browserStep {
		return browserStep{"evaluate", M{"expression": expression},
			fmt.Sprintf(`{"result":%s,"url":"%s/live","title":"live"}`, want, fixture.URL)}
	}
	configured := func(percent int) browserStep {
		return browserStep{"zoom", M{"percent": percent}, fmt.Sprintf(`{"status":"configured","percent":%d,"origin":%q}`, percent, fixture.URL)}
	}
	page := browserStep{"navigate", M{"url": fixture.URL + "/live"}, fmt.Sprintf(`{"result":null,"url":"%s/live","title":"live"}`, fixture.URL)}
	blocked := func(url, method string) browserStep {
		return evaluate(fmt.Sprintf(`fetch(%q,{method:%q}).then(()=>'sent',()=>'blocked')`, url, method), `"blocked"`)
	}
	var steps []browserStep
	for _, percent := range []int{100, 125, 200, 100} {
		steps = append(steps,
			configured(percent),
			browserStep{"navigate", M{"url": browserTestPreview}, ""},
			page,
			// The window itself, with no viewport override.
			evaluate(`[innerWidth, Math.round(devicePixelRatio * 100), visualViewport.scale]`,
				fmt.Sprintf("[%d,%d,1]", 144000/percent, percent)),
			blocked("/write", "POST"), blocked(outside.URL, "GET"),
			browserStep{"close", M{}, "Browser closed"})
	}
	browserReplies(t, cfg, dir, browserTestAccess(fixture.URL), steps)
	// A grant that is gone ends the open browser: the next call reaches nothing.
	c := browserCommand(cfg, dir, false)
	pipe, err := browserPipe(browserTestAccess(fixture.URL))
	noErr(t, err)
	defer pipe.Close()
	c.ExtraFiles = []*os.File{pipe}
	in, err := c.StdinPipe()
	noErr(t, err)
	out, err := c.StdoutPipe()
	noErr(t, err)
	noErr(t, c.Start())
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	replies := bufio.NewReader(out)
	call := func(name string, args M) M {
		_, err := io.WriteString(in, enc(M{"id": 1, "method": "tools/call", "params": M{"name": name, "arguments": args}})+"\n")
		noErr(t, err)
		line, err := replies.ReadString('\n')
		noErr(t, err)
		return decM(strings.TrimSpace(line))
	}
	call("zoom", M{"percent": 200})
	// A viewport set before the page belongs to the zoomed browser and keeps the zoom.
	call("emulate", M{"viewport": "desktop", "colorScheme": "dark"})
	call("navigate", M{"url": fixture.URL + "/live"})
	const measure = `[innerWidth, innerHeight, devicePixelRatio].join()`
	if got := jStr(decM(jStr(jArr(call("evaluate", M{"expression": measure}), "result", "content")[0], "text")), "result"); got != "720,450,2" {
		t.Fatalf("200%% with a viewport: %s", got)
	}
	noErr(t, os.Remove(grant))
	if reply := call("read", M{}); !strings.Contains(jStr(reply, "error", "message"), "[authority-changed]") {
		t.Errorf("revoked grant: %s", enc(reply))
	}
	noErr(t, in.Close())
	noErr(t, c.Wait())
	if writes.Load() != 0 || outsideRequests.Load() != 0 {
		t.Errorf("writes %d, requests to another origin %d", writes.Load(), outsideRequests.Load())
	}
	cfg["zoomReplaySocket"] = filepath.Join(dir, "absent.sock")
	browserReplies(t, cfg, dir, browserTestAccess(fixture.URL), []browserStep{
		configured(200),
		{"navigate", M{"url": fixture.URL + "/live"}, ""},
	})
	delete(cfg, "zoomReplaySocket")
	browserReplies(t, cfg, dir, browserTestAccess(fixture.URL), []browserStep{
		{"zoom", M{"percent": 200}, `{"status":"unsupported","reason":"page-zoom-runtime-unqualified"}`},
	})
	if profiles, err := filepath.Glob(filepath.Join(dir, "fleet-browser-*")); err != nil || len(profiles) != 0 {
		t.Fatalf("browser profiles remain: %v, %v", profiles, err)
	}
}

// The installed replay unit, reached through the tool as a run reaches it.
func browserZoomReplaySmoke(t *testing.T) {
	t.Run("live", browserLiveZoomSmoke)
	if candidate := os.Getenv("FLEET_BROWSER_SMOKE_ADMISSION"); candidate != "" {
		t.Run("admitted", func(t *testing.T) { browserZoomAdmissionSmoke(t, candidate) })
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	captureDir := filepath.Join(dir, "captures")
	noErr(t, os.MkdirAll(captureDir, 0o700))
	for _, name := range []string{"original", "head"} {
		build := filepath.Join(dir, name)
		noErr(t, os.MkdirAll(build, 0o700))
		noErr(t, os.WriteFile(filepath.Join(build, "index.html"), []byte(`<!doctype html><meta name="viewport" content="width=device-width"><body style="margin:0"><main></main><script>
fetch('/api/name',{method:'POST',body:'{}'}).then(r=>r.json()).then(v=>{document.querySelector('main').textContent=v.name})</script>`), 0o600))
		noErr(t, os.WriteFile(filepath.Join(build, "replay.json"),
			[]byte(`{"replies":[{"path":"/api/name","request":{},"body":{"name":"`+name+`"}}]}`), 0o600))
	}
	outside := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(outside, "index.html"), []byte("outside"), 0o600))
	linked := filepath.Join(dir, "linked")
	noErr(t, os.MkdirAll(linked, 0o700))
	noErr(t, os.Symlink(filepath.Join(outside, "index.html"), filepath.Join(linked, "index.html")))
	cfg := M{"module": os.Getenv("FLEET_BROWSER_SMOKE_PLAYWRIGHT"), "executable": os.Getenv("FLEET_BROWSER_SMOKE_EXECUTABLE"),
		"previewOrigins": []string{browserTestPreview}, "captureDir": captureDir, "timeoutMs": 60000,
		"zoomReplaySocket": envOr("FLEET_ZOOM_REPLAY_SOCKET", zoomReplaySocketPath)}
	call := func(args M) M {
		c := browserCommand(cfg, dir, false)
		c.Stdin = strings.NewReader(enc(M{"id": 1, "method": "tools/call", "params": M{"name": "zoom_replay", "arguments": args}}) + "\n")
		out, err := c.Output()
		noErr(t, err)
		content := jArr(decM(strings.TrimSpace(string(out))), "result", "content")
		if len(content) != 1 {
			t.Fatalf("zoom_replay: %s", out)
		}
		return decM(jStr(content[0], "text"))
	}
	for _, refused := range []string{outside, linked} {
		if reply := call(M{"builds": []string{refused}}); reply["status"] != "refused" {
			t.Errorf("%s was not refused: %s", refused, enc(reply))
		}
	}
	reply := call(M{"builds": []string{filepath.Join(dir, "original"), filepath.Join(dir, "head")}, "waitFor": "main:not(:empty)"})
	t.Log(enc(reply))
	builds := jArr(reply, "builds")
	if reply["status"] != "replayed" || len(builds) != 2 {
		t.Fatalf("no replay: %s", enc(reply))
	}
	for _, build := range builds {
		frames := jArr(build, "frames")
		if jStr(build, "reset") != "verified" || len(frames) != 4 || len(jArr(build, "misses")) != 0 {
			t.Fatalf("build: %s", enc(build))
		}
		for i, percent := range []int{100, 125, 200, 100} {
			got := enc([]any{jAt(frames[i], "cssWidth"), jAt(frames[i], "cssHeight"), jAt(frames[i], "devicePixelRatio"),
				jAt(frames[i], "visualViewportScale"), jAt(frames[i], "width"), jAt(frames[i], "height")})
			if want := enc([]any{144000 / percent, 90000 / percent, float64(percent) / 100, 1, 1440, 900}); got != want {
				t.Errorf("%d%%: %s, want %s", percent, got, want)
			}
		}
	}
}

func browserFullScreenshotSmoke(t *testing.T, executable, playwright string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	captureDir := filepath.Join(dir, "captures")
	noErr(t, os.MkdirAll(captureDir, 0o700))
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/doc-long":
			_, _ = fmt.Fprint(w, `<!doctype html><title>Long Doc</title><style>body{margin:0}#top{height:1400px;background:#eef}</style><div id="top">Top</div>`)
		case "/app-page":
			_, _ = fmt.Fprint(w, `<!doctype html><title>App</title><style>body{margin:0;overflow:hidden}.shell{display:flex;height:100vh}.rail{width:200px;background:#222}main{flex:1;display:flex;flex-direction:column;min-width:0}header{height:40px;background:#333}.work-route{flex:1;min-height:0;overflow:auto}.work-route[inert]{display:none}#chart{height:2000px;background:#eef}#last{height:30px;background:#fee}</style><div class="shell"><aside class="rail">Menu</aside><main><header><button id="focus-anchor">Live</button></header><div class="work-route" inert></div><div class="work-route"><div id="chart">Chart</div><div id="last">Last row</div></div></main></div>`)
		case "/mockup-like":
			_, _ = fmt.Fprint(w, `<!doctype html><title>Mockup</title><style>body{margin:0}.shell{display:flex;height:600px}.rail{width:200px;background:#222}.work-route{flex:1;overflow-y:auto;height:600px;position:relative}.sticky-bar{position:sticky;top:0;height:48px;background:#333;z-index:2}#delivery-durations{height:320px;margin:20px;background:#fafafa}</style><div class="shell"><aside class="rail">Nav</aside><main class="work-route"><div class="sticky-bar">Live</div><div style="height:700px">Spacer</div><section id="delivery-durations"><h2>Delivery durations</h2><div>Chart</div></section></main></div>`)
		default:
			_, _ = fmt.Fprint(w, `<!doctype html><title>Live-like</title><style>
body{margin:0;overflow:hidden}
.shell{display:flex;height:600px}
.rail{width:200px;background:#111;color:#fff}
.work-route{flex:1;overflow-y:auto;height:600px;position:relative}
.sticky-bar{position:sticky;top:0;height:48px;background:#222;color:#fff;z-index:5}
#simple-card{height:80px;margin:12px;background:#ddd}
#delivery-durations{height:320px;margin:20px;background:#eee}
#virtual-list{height:160px;margin:20px;background:#e8f4e8}
#occluded-block{height:160px;margin:20px;background:#f4e8e8}
#fixed-overlay{position:fixed;left:240px;top:100px;width:400px;height:140px;background:rgba(0,0,0,.6);z-index:20}
#tall-block{height:8000px;margin:20px;background:#eef}
#unstable-block{height:900px;margin:20px;background:#fef}
</style>
<div class="shell">
  <aside class="rail">Rail</aside>
  <main class="work-route">
    <div class="sticky-bar"><button id="focus-anchor">Anchor</button></div>
    <div id="simple-card">Simple</div>
    <div class="dup-block">One</div>
    <div class="dup-block">Two</div>
    <div style="height:700px">Above fold filler</div>
    <section id="delivery-durations"><h2>Delivery durations</h2><div>Visible chart</div></section>
    <div id="virtual-list" role="grid" aria-rowcount="200"><div role="row" aria-rowindex="1">Row 1</div><div role="row" aria-rowindex="2">Row 2</div></div>
    <div id="occluded-block">Occluded target</div>
    <div id="unstable-block">Unstable target</div>
    <div id="tall-block">Tall target</div>
  </main>
</div>
<div id="fixed-overlay" hidden>Modal</div>
<script>
const wr = document.querySelector('.work-route');
const ub = document.querySelector('#unstable-block');
wr.addEventListener('scroll', () => {
  if (window.__growUnstable && wr.scrollTop > 1800) { ub.style.height = '1300px'; }
});
</script>`)
		}
	}))
	defer fixture.Close()

	cfg := M{"module": playwright, "executable": executable,
		"previewOrigins": []string{fixture.URL}, "captureDir": captureDir, "timeoutMs": 15000}
	runSteps := func(steps []M) []M {
		var lines []string
		for i, s := range steps {
			lines = append(lines, enc(M{"id": i + 1, "method": "tools/call", "params": s}))
		}
		c := browserCommand(cfg, dir, false)
		c.Stdin = strings.NewReader(strings.Join(lines, "\n"))
		out, err := c.CombinedOutput()
		noErr(t, err)
		raw := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(raw) != len(steps) {
			t.Fatalf("got %d replies, want %d: %s", len(raw), len(steps), out)
		}
		res := make([]M, len(raw))
		for i, line := range raw {
			res[i] = decM(line)
		}
		return res
	}
	payload := func(reply M) M {
		t.Helper()
		if reply["error"] != nil {
			t.Fatalf("unexpected error: %v", reply["error"])
		}
		return decM(jStr(jArr(reply, "result", "content")[0], "text"))
	}
	replies := runSteps([]M{
		{"name": "emulate", "arguments": M{"viewport": "desktop", "colorScheme": "light"}},
		{"name": "navigate", "arguments": M{"url": fixture.URL + "/"}},
		// 2: legacy viewport {}
		{"name": "screenshot", "arguments": M{}},
		// 3: legacy simple element {selector}
		{"name": "screenshot", "arguments": M{"selector": "#simple-card"}},
		// 4: set initial scroll and focus right before full capture
		{"name": "evaluate", "arguments": M{"expression": `(() => { const wr = document.querySelector('.work-route'); wr.scrollTop = 77; document.querySelector('#focus-anchor').focus(); return [wr.scrollTop, document.activeElement.id]; })()`}},
		// 5: full block below fold under sticky bar
		{"name": "screenshot", "arguments": M{"selector": "#delivery-durations", "full": true}},
		// 6: verify scroll and focus restored
		{"name": "evaluate", "arguments": M{"expression": `[Math.round(document.querySelector('.work-route').scrollTop), document.activeElement.id]`}},
		// 7: negative non-unique selector refused before dispatch
		{"name": "screenshot", "arguments": M{"selector": ".dup-block", "full": true}},
		// 8: document full:true on inner-scrollport page -> partial inner-scrollport
		{"name": "screenshot", "arguments": M{"full": true}},
		// 9: virtualized block -> partial virtualized
		{"name": "screenshot", "arguments": M{"selector": "#virtual-list", "full": true}},
		// 10: tall block -> partial frame-limit (12 frames)
		{"name": "screenshot", "arguments": M{"selector": "#tall-block", "full": true}},
		// 11: show fixed overlay and capture occluded block -> partial occluded
		{"name": "evaluate", "arguments": M{"expression": `document.querySelector('#fixed-overlay').hidden = false`}},
		{"name": "screenshot", "arguments": M{"selector": "#occluded-block", "full": true}},
		{"name": "evaluate", "arguments": M{"expression": `document.querySelector('#fixed-overlay').hidden = true`}},
		// 14: unstable geometry on scroll -> partial unstable-geometry
		{"name": "evaluate", "arguments": M{"expression": `window.__growUnstable = true`}},
		{"name": "screenshot", "arguments": M{"selector": "#unstable-block", "full": true}},
		{"name": "evaluate", "arguments": M{"expression": `window.__growUnstable = false`}},
		// 17: mockup route — same block selector and long .work-route scrollport
		{"name": "navigate", "arguments": M{"url": fixture.URL + "/mockup-like"}},
		{"name": "screenshot", "arguments": M{"selector": "#delivery-durations", "full": true}},
		{"name": "screenshot", "arguments": M{"selector": ".work-route", "full": true}},
		// 20: normal scrolling document
		{"name": "navigate", "arguments": M{"url": fixture.URL + "/doc-long"}},
		{"name": "screenshot", "arguments": M{"full": true}},
		// 22: the rail's resize handle as on Live (empty box with an empty ::after), 2px over the block and inside the scrollport
		{"name": "navigate", "arguments": M{"url": fixture.URL + "/mockup-like"}},
		{"name": "evaluate", "arguments": M{"expression": `(() => {
			document.head.insertAdjacentHTML('beforeend', '<style>.grab{position:absolute;left:214px;top:0;width:8px;height:600px;z-index:4}.grab::after{content:"";position:absolute;top:0;bottom:0;right:0;width:4px}.painted::after{background:red}</style>');
			document.body.insertAdjacentHTML('beforeend', '<div class="grab"></div>');
			document.querySelector('.sticky-bar').innerHTML = '<button id="focus-anchor">Live</button>';
			document.querySelector('#focus-anchor').focus();
			document.querySelector('.work-route').scrollTop = 77;
		})()`}},
		{"name": "screenshot", "arguments": M{"selector": ".work-route", "full": true}},
		{"name": "screenshot", "arguments": M{"selector": "#delivery-durations", "full": true}},
		{"name": "evaluate", "arguments": M{"expression": `[Math.round(document.querySelector('.work-route').scrollTop), document.activeElement.id]`}},
		// 27: the same box, visibly painted -> still an overlay
		{"name": "evaluate", "arguments": M{"expression": `document.querySelector('.grab').classList.add('painted')`}},
		{"name": "screenshot", "arguments": M{"selector": ".work-route", "full": true}},
		{"name": "screenshot", "arguments": M{"selector": "#delivery-durations", "full": true}},
		// 30: one native PNG of an app page that scrolls inside one container
		{"name": "navigate", "arguments": M{"url": fixture.URL + "/app-page"}},
		{"name": "evaluate", "arguments": M{"expression": `(() => { document.querySelector('#focus-anchor').focus(); document.querySelector('.work-route:not([inert])').scrollTop = 77; })()`}},
		{"name": "screenshot", "arguments": M{"singlePage": true, "scrollport": ".work-route:not([inert])"}},
		{"name": "evaluate", "arguments": M{"expression": `[innerWidth, innerHeight, document.querySelector('.work-route:not([inert])').scrollTop, document.activeElement.id]`}},
		// 34: content that grows with the window never fits -> no picture, window restored
		{"name": "evaluate", "arguments": M{"expression": `document.querySelector('#chart').style.height = '150vh'`}},
		{"name": "screenshot", "arguments": M{"singlePage": true, "scrollport": ".work-route:not([inert])"}},
		{"name": "evaluate", "arguments": M{"expression": `[innerWidth, innerHeight]`}},
		// 37: a second scroll area stays cut -> one picture, not claimed whole
		{"name": "evaluate", "arguments": M{"expression": `(() => { document.querySelector('#chart').style.height = '900px'; document.querySelector('.rail').innerHTML = '<div style="height:100px;overflow:auto"><div style="height:400px">Menu</div></div>'; })()`}},
		{"name": "screenshot", "arguments": M{"singlePage": true, "scrollport": ".work-route:not([inert])"}},
		{"name": "close", "arguments": M{}},
	})
	numInt := func(v any) int {
		switch n := v.(type) {
		case json.Number:
			i, _ := n.Int64()
			return int(i)
		case float64:
			return int(n)
		}
		return -1
	}
	// Legacy {}
	if p := payload(replies[2]); jStr(p, "path") == "" || numInt(p["width"]) != 1440 {
		t.Fatalf("legacy viewport capture: %v", p)
	}
	// Legacy {selector}
	if p := payload(replies[3]); jStr(p, "path") == "" || numInt(p["height"]) != 80 {
		t.Fatalf("legacy selector capture: %v", p)
	}
	// Full block below fold under sticky bar
	block := payload(replies[5])
	if jStr(block, "mode") != "block" || jStr(block, "status") != "complete" || block["complete"] != true {
		t.Fatalf("block capture not complete: %v", block)
	}
	bFrames := jArr(block, "frames")
	if len(bFrames) != 1 || numInt(bFrames[0].(M)["height"]) != 320 || numInt(bFrames[0].(M)["clip"].(M)["y"]) < 48 {
		t.Fatalf("block frame clipped or wrong geometry: %v", bFrames)
	}
	if !exists(jStr(bFrames[0], "path")) {
		t.Fatalf("block PNG missing: %v", bFrames[0])
	}
	// Scroll and focus restored
	if got := jStr(jArr(replies[6], "result", "content")[0], "text"); !strings.Contains(got, `[77,"focus-anchor"]`) {
		t.Fatalf("scroll/focus not restored: %s", got)
	}
	// Non-unique selector refused
	if replies[7]["error"] == nil {
		t.Fatalf("duplicate selector was not refused: %v", replies[7])
	}
	// Inner scrollport detected on document full:true
	if docInner := payload(replies[8]); jStr(docInner, "status") != "partial" || jStr(docInner, "reason") != "inner-scrollport" {
		t.Fatalf("expected partial inner-scrollport: %v", docInner)
	}
	// Virtualized
	if virt := payload(replies[9]); jStr(virt, "status") != "partial" || jStr(virt, "reason") != "virtualized" {
		t.Fatalf("expected partial virtualized: %v", virt)
	}
	// Frame limit
	if tall := payload(replies[10]); jStr(tall, "status") != "partial" || jStr(tall, "reason") != "frame-limit" || len(jArr(tall, "frames")) != 12 {
		t.Fatalf("expected partial frame-limit with 12 frames: %v", tall)
	}
	// Occluded
	if occ := payload(replies[12]); jStr(occ, "status") != "partial" || jStr(occ, "reason") != "occluded" {
		t.Fatalf("expected partial occluded: %v", occ)
	}
	// Unstable geometry
	if unst := payload(replies[15]); jStr(unst, "status") != "partial" || jStr(unst, "reason") != "unstable-geometry" {
		t.Fatalf("expected partial unstable-geometry: %v", unst)
	}
	// Mockup same block matches height
	if mockBlock := payload(replies[18]); jStr(mockBlock, "status") != "complete" || numInt(jArr(mockBlock, "frames")[0].(M)["height"]) != 320 {
		t.Fatalf("mockup block mismatch: %v", mockBlock)
	}
	// Long .work-route scrollport sequence
	sp := payload(replies[19])
	spFrames := jArr(sp, "frames")
	if jStr(sp, "mode") != "scrollport" || jStr(sp, "status") != "complete" || len(spFrames) < 2 {
		t.Fatalf("scrollport capture unexpected: %v", sp)
	}
	for i, raw := range spFrames {
		f := raw.(M)
		if numInt(f["index"]) != i || numInt(f["clip"].(M)["x"]) < 200 || !exists(jStr(f, "path")) {
			t.Fatalf("scrollport frame %d invalid: %v", i, f)
		}
		if i > 0 && numInt(f["overlapPx"]) <= 0 {
			t.Fatalf("scrollport frame %d missing overlap: %v", i, f)
		}
	}
	// Normal scrolling document
	if docLong := payload(replies[21]); jStr(docLong, "mode") != "document" || jStr(docLong, "status") != "complete" || numInt(jArr(docLong, "frames")[0].(M)["height"]) != 1400 {
		t.Fatalf("long document fullPage unexpected: %v", docLong)
	}
	for _, i := range []int{24, 25} {
		if p := payload(replies[i]); jStr(p, "status") != "complete" || numInt(p["scrollport"].(M)["topInset"]) != 48 {
			t.Fatalf("transparent grab area reported as an overlay: %v", p)
		}
	}
	if got := jStr(jArr(replies[26], "result", "content")[0], "text"); !strings.Contains(got, `[77,"focus-anchor"]`) {
		t.Fatalf("scroll/focus not restored beside the grab area: %s", got)
	}
	for _, i := range []int{28, 29} {
		if p := payload(replies[i]); jStr(p, "status") != "partial" || jStr(p, "reason") != "occluded" {
			t.Fatalf("painted overlay not reported: %v", p)
		}
	}
	// Single page: the window grows by what the container had left to scroll, then everything goes back.
	one := payload(replies[32])
	if jStr(one, "status") != "complete" || len(jArr(one, "frames")) != 1 ||
		numInt(one["viewport"].(M)["original"].(M)["height"]) >= 2070 {
		t.Fatalf("single page capture: %v", one)
	}
	captured := one["viewport"].(M)["captured"].(M)
	frame := jArr(one, "frames")[0].(M)
	if numInt(captured["height"]) != 2030+40 || numInt(frame["height"]) != 2030+40 || numInt(frame["width"]) != numInt(captured["width"]) {
		t.Fatalf("single page does not hold the whole content: %v", one)
	}
	for _, key := range []string{"viewport", "scroll", "focus"} {
		if one["restored"].(M)[key] != true {
			t.Fatalf("single page did not restore %s: %v", key, one)
		}
	}
	size := one["viewport"].(M)["original"].(M)
	restoredAt := fmt.Sprintf(`[%d,%d,77,"focus-anchor"]`, numInt(size["width"]), numInt(size["height"]))
	if got := jStr(jArr(replies[33], "result", "content")[0], "text"); !strings.Contains(got, restoredAt) {
		t.Fatalf("page after single page capture: %s, want %s", got, restoredAt)
	}
	if grows := payload(replies[35]); jStr(grows, "status") != "impossible" || len(jArr(grows, "frames")) != 0 ||
		grows["restored"].(M)["viewport"] != true {
		t.Fatalf("content that grows with the window: %v", grows)
	}
	if got := jStr(jArr(replies[36], "result", "content")[0], "text"); !strings.Contains(got, fmt.Sprintf(`[%d,%d]`, numInt(size["width"]), numInt(size["height"]))) {
		t.Fatalf("window not restored after an impossible capture: %s", got)
	}
	if nested := payload(replies[38]); jStr(nested, "status") != "partial" || jStr(nested, "reason") != "nested-scroll" {
		t.Fatalf("a second scroll area was not reported: %v", nested)
	}
}

func browserFullScreenshot(t *testing.T) {
	pngBytes := "89504e470d0a1a0a0000000d49484452000000c800000064080600000000000000"
	dir := browserFixture(t, browserSiteFixture+`
let scrollY = 50, portTop = 40, navOnFrame2 = false, captureCount = 0;
const navListeners = new Set();
page.on = (ev, fn) => { if (ev === 'framenavigated') navListeners.add(fn); };
page.off = (ev, fn) => { if (ev === 'framenavigated') navListeners.delete(fn); };
page.mainFrame = () => 'main';
page.url = () => cfg.previewOrigins[0] + '/live';
page.goto = async url => { page.url = () => url; return {ok:()=>true}; };
page.screenshot = async opts => {
  captureCount++;
  if (navOnFrame2 && captureCount === 2) {
    for (const fn of navListeners) fn('main');
  }
  return Buffer.from('`+pngBytes+`','hex');
};
page.locator = sel => ({
  count: async () => sel === '.dup' ? 2 : 1,
  elementHandle: async () => ({ dispose: async () => {} }),
  screenshot: async () => Buffer.from('`+pngBytes+`','hex'),
  innerText: async () => 'ok',
});
page.evaluateHandle = async () => ({ dispose: async () => {} });
page.evaluate = async (fn, arg) => {
  const src = String(fn);
  if (src.includes('requestAnimationFrame')) return;
  if (src.includes('focusOk')) { portTop = arg[2].portTop; return {scroll:true, focus:true}; }
  if (src.includes('selfPort')) return {mode:'scrollport', selfPort:true};
  if (src.includes('portTop:portEl')) return {winX:0, winY:scrollY, portTop:portTop, portLeft:0};
  if (src.includes('portEl.scrollTop = y')) { portTop = arg[1]; return; }
  if (src.includes('elementsFromPoint')) return false;
  if (src.includes('innerScrollport')) {
    return {
      vw:1440, vh:900, isDoc:false,
      portRect:{left:200, top:0, right:1440, bottom:600, width:1240, height:600},
      targetRect:{left:200, top:0, right:1440, bottom:600, width:1240, height:600},
      topInset:48, bottomInset:0,
      scrollTop:portTop, scrollLeft:0, scrollHeight:1100, clientHeight:600, scrollWidth:1240, clientWidth:1240,
      maxScrollTop:500, targetScrollWidth:1240, targetScrollHeight:1100,
      virtualized:false, innerScrollport:false,
    };
  }
  if (src.includes('__navOnFrame2')) { navOnFrame2 = true; captureCount = 0; return true; }
  return null;
};
`, enc(M{"site": M{"previewOrigins": []string{browserTestPreview}}}))
	cfg, err := browserConfig(M{"projectId": "site"}, browserTestOrigin)
	noErr(t, err)
	cfg["captureDir"] = dir
	cfg["captureMatrix"] = true
	cfg["timeoutMs"] = 3000
	run := func(steps []M) []M {
		var lines []string
		for i, s := range steps {
			lines = append(lines, enc(M{"id": i + 1, "method": "tools/call", "params": s}))
		}
		c := browserCommand(cfg, dir, false)
		pipe, err := browserPipe(browserTestAccess(browserTestOrigin))
		noErr(t, err)
		defer pipe.Close()
		c.ExtraFiles = []*os.File{pipe}
		c.Stdin = strings.NewReader(strings.Join(lines, "\n"))
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("browser command failed: %v\n%s", err, out)
		}
		raw := strings.Split(strings.TrimSpace(string(out)), "\n")
		res := make([]M, len(raw))
		for i, line := range raw {
			res[i] = decM(line)
		}
		return res
	}
	replies := run([]M{
		{"name": "navigate", "arguments": M{"url": browserTestPreview + "/live"}},
		// Invalid arguments refused before dispatch
		{"name": "screenshot", "arguments": M{"full": "yes"}},
		{"name": "screenshot", "arguments": M{"selector": ""}},
		{"name": "screenshot", "arguments": M{"full": true, "extra": 1}},
		// capture_matrix refuses full:true
		{"name": "capture_matrix", "arguments": M{
			"candidateSha": strings.Repeat("a", 40),
			"dataSha256":   strings.Repeat("b", 64),
			"frames": []M{{
				"url": browserTestPreview + "/live", "viewport": "desktop", "colorScheme": "dark",
				"assertExpr": "true", "capture": M{"selector": ".work-route", "full": true},
			}},
		}},
		// Duplicate selector refused before dispatch
		{"name": "screenshot", "arguments": M{"selector": ".dup", "full": true}},
		// Scrollport full:true succeeds with 2 ordered overlapping frames and restored scroll/focus
		{"name": "screenshot", "arguments": M{"selector": ".work-route", "full": true}},
		// Mid-capture navigation aborts and fails closed
		{"name": "evaluate", "arguments": M{"expression": "__navOnFrame2"}},
		{"name": "screenshot", "arguments": M{"selector": ".work-route", "full": true}},
	})
	for _, idx := range []int{1, 2, 3, 4, 5} {
		if replies[idx]["error"] == nil {
			t.Errorf("step %d should have been refused: %v", idx, replies[idx])
		}
	}
	if replies[6]["error"] != nil {
		t.Fatalf("full scrollport failed: %v", replies[6]["error"])
	}
	got := decM(jStr(jArr(replies[6], "result", "content")[0], "text"))
	frames := jArr(got, "frames")
	if jStr(got, "status") != "complete" || got["complete"] != true || len(frames) != 3 {
		t.Fatalf("unexpected full scrollport reply: %v", got)
	}
	if rest := got["restored"].(M); rest["scroll"] != true || rest["focus"] != true {
		t.Fatalf("expected restored scroll and focus: %v", rest)
	}
	numInt := func(v any) int {
		if n, ok := v.(json.Number); ok {
			i, _ := n.Int64()
			return int(i)
		}
		return -1
	}
	if numInt(frames[1].(M)["overlapPx"]) <= 0 || numInt(frames[2].(M)["overlapPx"]) <= 0 {
		t.Fatalf("expected positive overlap on frames 1..2: %v", frames)
	}
	if replies[8]["error"] == nil {
		t.Fatalf("mid-capture navigation should have failed: %v", replies[8])
	}
	// Protected opted-in site: every frame of a multi-frame full capture gets the sensitive PNG marker.
	cfg["production"].(M)["capture"] = true
	siteReplies := run([]M{
		{"name": "navigate", "arguments": M{"url": browserTestOrigin + "/live"}},
		{"name": "screenshot", "arguments": M{"selector": ".work-route", "full": true}},
	})
	if siteReplies[1]["error"] != nil {
		t.Fatalf("protected site full capture failed: %v", siteReplies[1]["error"])
	}
	siteGot := decM(jStr(jArr(siteReplies[1], "result", "content")[0], "text"))
	siteFrames := jArr(siteGot, "frames")
	if len(siteFrames) != 3 {
		t.Fatalf("expected 3 protected frames, got %v", siteFrames)
	}
	for i, raw := range siteFrames {
		f := raw.(M)
		if f["possiblePersonalData"] != true {
			t.Fatalf("frame %d missing possiblePersonalData: %v", i, f)
		}
		marked, err := isSiteScreenshot(jStr(f, "path"))
		noErr(t, err)
		if !marked {
			t.Fatalf("frame %d PNG missing protected marker", i)
		}
	}
}

func browserKeepsCredentials(t *testing.T) {
	dir := browserFixture(t, browserSiteFixture+browserInteractionFixture, enc(M{"site": M{"previewOrigins": []string{browserTestPreview}}}))
	cfg, err := browserConfig(M{"projectId": "site"}, browserTestOrigin)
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
	cfg, err := browserConfig(M{"projectId": "dam"}, dam)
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
	cfg, err := browserConfig(payload, origin)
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
