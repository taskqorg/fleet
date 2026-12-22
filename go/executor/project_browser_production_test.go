package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

func damBrowserGrant(credential string) M {
	return M{
		"origin": damBrowserOrigin, "accessFile": credential,
		"headers":        M{"X-DAM-Verification-Token": "DAM_VERIFICATION_TOKEN", "X-DAM-Aux": "DAM_AUX_TOKEN"},
		"readinessProbe": M{"path": "/site/verification", "method": "GET", "status": 200},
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
