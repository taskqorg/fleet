package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func pendingReadinessFixture(t *testing.T, broken bool) (string, string, string, M) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires local Node for the fake launch")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	checkout, registry := filepath.Join(dir, "checkout"), filepath.Join(dir, "accounts.json")
	noErr(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o700))
	noErr(t, os.WriteFile(registry, []byte(enc(M{"fixture-account": M{"harness": "codex", "readiness": "ready", "home": dir}})), 0o600))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	binding := filepath.Join(dir, "binding")
	noErr(t, os.WriteFile(binding, []byte("{}"), 0o600))
	t.Setenv("FLEET_BROWSER_BINDINGS", binding)
	module, starts, release := filepath.Join(dir, "fixture.cjs"), filepath.Join(dir, "starts"), filepath.Join(dir, "release")
	noErr(t, os.WriteFile(module, []byte(fmt.Sprintf(fakeLocalBrowserProbe, starts, release)), 0o600))
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	executable := filepath.Join(dir, "fake-pass")
	if broken {
		executable = filepath.Join(dir, "fake-fail")
	}
	noErr(t, os.WriteFile(executable, nil, 0o600))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", executable)
	cmd := M{"id": "ready-command", "executionId": "ready-execution", "kind": "readiness",
		"payload": M{"projectId": "fixture-project", "verifyBeforePlacement": true, "project": M{
			"agentSiteAccess": M{"mode": "web"}, "execution": M{"tools": []any{"browser"}}, "roles": M{"worker": "codex"},
			"environments": []any{M{"hostId": "h1", "checkoutPath": checkout}}}}}
	return filepath.Join(dir, "journal.sqlite"), starts, release, cmd
}

func openReadinessExecutor(t *testing.T, journal string) (*executor, func()) {
	t.Helper()
	db, err := openJournal(journal)
	noErr(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	host := &executor{db: db, ex: db, host: "h1", root: filepath.Dir(journal), stopCtx: ctx}
	done := false
	clean := func() {
		if !done {
			done = true
			cancel()
			host.stopReadinessWork()
			host.stopLocalBrowserProbe()
			noErr(t, db.Close())
		}
	}
	t.Cleanup(clean)
	return host, clean
}

func waitReadiness(t *testing.T, condition func() bool) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("readiness fixture did not reach its awaited state")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const fakeLocalBrowserProbe = `
const assert=require('node:assert/strict');
const fs=require('node:fs'), path=require('node:path'), events=require('node:events');
assert.equal(process.env.FLEET_MCP_OWNER,undefined);
assert.equal(process.env.FLEET_MCP_GENERATION,undefined);
assert.equal(JSON.parse(process.argv[1]).production,undefined);
const starts=%q, release=%q;
let socket;
class Socket {
  static OPEN=1;
  constructor(){socket=this;this.listeners={};this.readyState=Socket.OPEN;queueMicrotask(()=>this.emit('open',{}));}
  addEventListener(name,fn){(this.listeners[name]??=[]).push(fn);}
  emit(name,event){for(const fn of this.listeners[name]??[])fn(event);}
  close(){this.readyState=3;this.emit('close',{});}
  send(raw){
    const m=JSON.parse(raw);
    queueMicrotask(()=>this.emit('message',{data:JSON.stringify({id:m.id,result:{}})}));
    if(m.method==='Target.setAutoAttach'&&!m.sessionId){
      queueMicrotask(()=>this.emit('message',{data:JSON.stringify({method:'Target.attachedToTarget',params:{sessionId:'page-session',targetInfo:{type:'page',targetId:'page-target'}}})}));
    }
  }
}
global.WebSocket=Socket;
require('node:child_process').spawn=(exe,args)=>{
  fs.appendFileSync(starts,exe+'\n');
  const dir=args.find(x=>x.startsWith('--user-data-dir=')).slice('--user-data-dir='.length);
  const child=new events.EventEmitter();
  child.exitCode=null;
  child.kill=()=>{child.exitCode=0;queueMicrotask(()=>{child.emit('exit',0);socket?.close();});return true;};
  const wait=setInterval(()=>{
    if(!fs.existsSync(release))return;
    clearInterval(wait);
    if(exe.endsWith('fake-fail')){child.exitCode=3;child.emit('exit',3,null);return;}
    fs.writeFileSync(path.join(dir,'DevToolsActivePort'),'9222\n/devtools/browser/11111111-2222-4333-8444-555555555555');
  },5);
  return child;
};
const page={setContent:async()=>{},title:async()=>'Fleet readiness',evaluate:async()=>true,url:()=>'about:blank'};
const context={pages:()=>[page],routeWebSocket:async()=>{},close:async()=>{}};
module.exports={chromium:{connectOverCDP:async()=>({contexts:()=>[context]})}};
`
