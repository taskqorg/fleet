package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
)

func TestPreviewBrowserCapabilityNeedsFreshLaunch(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node")
	}
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("FLEET_MCP_OWNER", "invented-owner")
	t.Setenv("FLEET_MCP_GENERATION", "invented-generation")
	binding := filepath.Join(dir, "bindings.json")
	noErr(t, os.WriteFile(binding, []byte("{}"), 0o600))
	t.Setenv("FLEET_BROWSER_BINDINGS", binding)
	module := filepath.Join(dir, "fixture.cjs")
	starts := filepath.Join(dir, "starts")
	release := filepath.Join(dir, "release")
	noErr(t, os.WriteFile(module, []byte(fmt.Sprintf(fakeLocalBrowserProbe, starts, release)), 0o600))
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	bad, good := filepath.Join(dir, "fake-fail"), filepath.Join(dir, "fake-pass")
	noErr(t, os.WriteFile(bad, nil, 0o600))
	noErr(t, os.WriteFile(good, nil, 0o600))
	t.Setenv("FLEET_BROWSER_EXECUTABLE", bad)
	host := &executor{}
	t.Cleanup(host.stopLocalBrowserProbe)
	advertised := func() bool {
		return contract.HasCapability(capabilities(host.browserCapabilityReady(false), nil), contract.ToolCapability("browser"))
	}
	completed := func() (bool, error) {
		host.browserLaunch.Lock()
		defer host.browserLaunch.Unlock()
		return host.browserLaunch.attempt == nil && !host.browserLaunch.last.IsZero(), host.browserLaunch.err
	}
	await := func(message string, ready func() bool) {
		t.Helper()
		until := time.Now().Add(3 * time.Second)
		for !ready() && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if !ready() {
			t.Fatal(message)
		}
	}
	count := func() int {
		bytes, err := os.ReadFile(starts)
		if err != nil {
			return 0
		}
		return strings.Count(string(bytes), "\n")
	}
	if advertised() {
		t.Fatal("files alone advertised browser capability")
	}
	await("fake child never started", func() bool { return count() == 1 })
	for range 5 {
		if advertised() {
			t.Fatal("pending child advertised browser capability")
		}
	}
	if count() != 1 {
		t.Fatal("pending local probe was duplicated")
	}
	noErr(t, os.WriteFile(release, nil, 0o600))
	await("broken fake child did not complete", func() bool { done, _ := completed(); return done })
	if _, err := completed(); err == nil || err.Error() != "browser-launch-failed: exit 3" || advertised() {
		t.Fatalf("unexpected failed launch evidence: %v", err)
	}
	if count() != 1 {
		t.Fatal("fresh failed evidence re-launched the browser")
	}
	t.Setenv("FLEET_BROWSER_EXECUTABLE", good)
	if advertised() {
		t.Fatal("earlier runtime evidence was reused for a different executable")
	}
	await("successful launch did not advertise browser", advertised)
	if !advertised() || count() != 2 {
		t.Fatal("fresh successful evidence did not reuse one launch")
	}
	host.browserLaunch.Lock()
	host.browserLaunch.last = time.Now().Add(-browserReadinessInterval - probeWait)
	host.browserLaunch.Unlock()
	if advertised() {
		t.Fatal("stale launch evidence advertised browser")
	}
	await("stale launch was not refreshed", advertised)
	if count() != 3 {
		t.Fatal("stale runtime did not refresh exactly once")
	}
	noErr(t, os.Remove(binding))
	if advertised() {
		t.Fatal("proof supplied a missing preview binding")
	}
	if !host.browserCapabilityReady(true) || count() != 3 {
		t.Fatal("established production probe was replaced with an extra launch")
	}
	noErr(t, os.WriteFile(binding, []byte("{}"), 0o600))
	noErr(t, os.WriteFile(module, []byte("process.exit(3);"), 0o600))
	if advertised() || host.localBrowserProofFresh() {
		t.Fatal("restoring the identical paths reused evidence predating the removal")
	}
	await("replaced fake child did not complete", func() bool { done, _ := completed(); return done })
	if _, err := completed(); err == nil || advertised() {
		t.Fatalf("broken replacement supplied evidence: %v", err)
	}
}

func TestPreviewBrowserCancelledCompletionCannotRenewProof(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempt := &localBrowserAttempt{done: make(chan struct{}), cancel: cancel}
	runtime := localBrowserRuntime{node: "old-node"}
	health := &localBrowserHealth{attempt: attempt, runtime: runtime}
	health.cancelSample()
	health.runtime = runtime // The same files return before the old probe reports success.
	health.finish(ctx, attempt, nil)
	<-attempt.done
	if health.ready() || !health.last.IsZero() || health.attempt != nil {
		t.Fatal("a successful result from the retired probe renewed readiness")
	}
}

func TestPreviewBrowserShutdownAndUpdateJoinProcess(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("requires node")
	}
	for _, update := range []bool{false, true} {
		name := "shutdown"
		if update {
			name = "update"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			module := filepath.Join(dir, "fixture.cjs")
			pids := filepath.Join(dir, "pids")
			binding := filepath.Join(dir, "bindings.json")
			noErr(t, os.WriteFile(binding, []byte("{}"), 0o600))
			t.Setenv("TMPDIR", dir)
			t.Setenv("FLEET_BROWSER_BINDINGS", binding)
			t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
			t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
			// Real Node processes share the supervised process group. No browser module or remote call runs.
			script := fmt.Sprintf(`
const child = require('node:child_process').spawn(process.execPath, ['-e', 'setInterval(() => {}, 1000)'], {stdio: 'ignore'});
child.once('spawn', () => require('node:fs').writeFileSync(%q, process.pid + ' ' + child.pid + '\n'));
setInterval(() => {}, 1000);
`, pids)
			noErr(t, os.WriteFile(module, []byte(script), 0o600))
			ctx, cancel := context.WithCancel(context.Background())
			host := &executor{stopCtx: ctx}
			t.Cleanup(cancel)
			t.Cleanup(host.stopLocalBrowserProbe)
			if host.browserCapabilityReady(false) {
				t.Fatal("unstarted probe advertised a capability")
			}
			var leader, descendant int
			until := time.Now().Add(3 * time.Second)
			for time.Now().Before(until) {
				data, _ := os.ReadFile(pids)
				if _, err := fmt.Sscan(string(data), &leader, &descendant); err == nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if leader <= 0 || descendant <= 0 {
				t.Fatal("fake process group did not start")
			}
			group, err := syscall.Getpgid(descendant)
			noErr(t, err)
			if group != leader {
				t.Fatalf("fake descendant group = %d, want its managed leader %d", group, leader)
			}
			host.browserLaunch.Lock()
			attempt := host.browserLaunch.attempt
			host.browserLaunch.Unlock()
			if attempt == nil {
				t.Fatal("fake probe exited early")
			}
			if !update {
				cancel() // Exercise normal parent-context cancellation before the stop/join hook.
				select {
				case <-attempt.done:
				case <-time.After(3 * time.Second):
					t.Fatal("context cancellation did not reap the child promptly")
				}
			}
			host.stopLocalBrowserProbe() // Same hook used just before executor replacement.
			if !errors.Is(syscall.Kill(leader, 0), syscall.ESRCH) {
				t.Fatal("the supervisor did not reap the leader")
			}
			// The OS may retain a dead orphan briefly while its new parent reaps it.
			for until = time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
				out, err := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(descendant)).Output()
				if err != nil {
					var status *exec.ExitError
					if !errors.As(err, &status) || status.ExitCode() != 1 {
						t.Fatalf("read fake descendant status: %v", err)
					}
					break
				}
				if strings.HasPrefix(strings.TrimSpace(string(out)), "Z") {
					break
				}
				if time.Now().After(until) {
					t.Fatal("a runnable descendant survived the cancelled probe")
				}
			}
			if host.localBrowserProofFresh() || host.browserCapabilityReady(false) || host.browserLaunch.attempt != nil {
				t.Fatal("retired host kept or scheduled browser evidence")
			}
			homes, err := filepath.Glob(filepath.Join(dir, "fleet-browser-runtime-check-*"))
			noErr(t, err)
			if len(homes) > 0 {
				t.Fatal("cancelled probe left an isolated home")
			}
		})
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
