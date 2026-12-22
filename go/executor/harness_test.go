package main

import (
	"encoding/json"
	"fleet/contract"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func j(s string) M {
	var v M
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		panic(s)
	}
	return v
}

func eq(t *testing.T, got any, want string) {
	t.Helper()
	var w any
	json.Unmarshal([]byte(want), &w)
	if enc(jClone(got)) != enc(jClone(w)) {
		t.Fatalf("got %s want %s", enc(got), want)
	}
}

// Risk: codex handshake order, resume identity, developer-role injection, approval refusal and steer correlation drift.
func TestCodexSession(t *testing.T) {
	for _, resume := range []string{"", "thread"} {
		s := &codexSession{root: "/w", resume: resume, profile: j(`{"model":"m","effort":"low","instructions":"dev","text":"task"}`), nextID: 100}
		r, _, _, _ := s.Receive(j(`{"id":1,"result":{"userAgent":"codex/9"}}`))
		want := map[bool]string{true: "thread/resume", false: "thread/start"}[resume != ""]
		if len(r) != 2 || r[1]["method"] != want || jAt(r[1], "params", "developerInstructions") != "dev" {
			t.Fatal(r)
		}
		if r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`)); len(r) != 0 {
			t.Fatal("repeated initialize answered")
		}
		next, ev, _, _ := s.Receive(j(`{"id":2,"result":{"thread":{"id":"thread"}}}`))
		if ev["harnessVersion"] != "codex/9" {
			t.Fatal(ev)
		}
		if resume != "" {
			if next[0]["method"] != "thread/inject_items" {
				t.Fatal(next)
			}
			if next, _, _, _ = s.Receive(j(`{"id":4,"result":{}}`)); next[0]["method"] != "turn/start" {
				t.Fatal(next)
			}
		}
		if s.Steer("x", "c") != nil {
			t.Fatal("steer before turn")
		}
		if project("codex", ev)["session"] != nil {
			t.Fatal("thread allocation published a reusable native identity")
		}
		_, started, _, err := s.Receive(j(`{"id":3,"result":{"turn":{"id":"turn"}}}`))
		if err != nil || project("codex", started)["session"] != "thread" {
			t.Fatalf("accepted turn did not publish the thread: %v, %v", started, err)
		}
		if r, _, _, _ := s.Receive(j(`{"id":42,"method":"item/commandExecution/requestApproval","params":{}}`)); !has(r[0], "error") {
			t.Fatal("approval granted")
		}
		f := s.Steer("more", "cmd")
		if jAt(f, "params", "expectedTurnId") != "turn" {
			t.Fatal(f)
		}
		_, ev, done, _ := s.Receive(M{"id": f["id"], "error": M{"code": -1}})
		if ev["type"] != "steer.result" || ev["ok"] != false || done {
			t.Fatal(ev)
		}
		_, ev, _, _ = s.Receive(j(`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"collabAgentToolCall","tool":"spawnAgent","receiverThreadIds":["c"],"agentsStates":{"c":{"status":"running"}}}}}`))
		if ch := ev["children"].([]any)[0]; jAt(ch, "parentThreadId") != "thread" || jAt(ch, "binding", "model") != "m" {
			t.Fatal(ev)
		}
		if _, _, done, _ := s.Receive(j(`{"method":"turn/completed","params":{"threadId":"foreign","turn":{"id":"turn","status":"completed"}}}`)); done {
			t.Fatal("foreign thread completed the turn")
		}
		if _, _, done, _ := s.Receive(j(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed"}}}`)); !done {
			t.Fatal("turn not completed")
		}
	}
	s := &codexSession{resume: "saved", profile: j(`{"model":"m"}`)}
	s.Receive(j(`{"id":1,"result":{}}`))
	if _, _, _, err := s.Receive(j(`{"id":2,"result":{"thread":{"id":"other"}}}`)); err == nil {
		t.Fatal("resume identity mismatch accepted")
	}
	_, ev, _, _ := s.Receive(j(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"primary":{"usedPercent":92,"windowDurationMins":10080,"resetsAt":1794400000}}}}`))
	eq(t, ev["readings"], `[{"period":"weekly","pct":92,"resetsAt":1794400000000}]`)
	eq(t, claudeLimitReading(j(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1794330000,"rateLimitType":"five_hour"}}`))["readings"],
		`[{"period":"5h","status":"allowed_warning","resetsAt":1794330000000}]`)
	eq(t, claudeLimitReading(j(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","utilization":0.29,"resetsAt":1794330000,"rateLimitType":"seven_day"}}`))["readings"],
		`[{"period":"weekly","pct":29,"resetsAt":1794330000000,"status":"allowed"}]`)
}

func TestCodexThreadRequiresAcceptedTurn(t *testing.T) {
	for _, notification := range []bool{false, true} {
		s := &codexSession{root: "/w", profile: M{"text": "new request"}}
		s.Receive(j(`{"id":1,"result":{}}`))
		_, allocated, _, _ := s.Receive(j(`{"id":2,"result":{"thread":{"id":"fresh"}}}`))
		if project("codex", allocated)["session"] != nil {
			t.Fatal("fresh thread was published before Codex accepted a turn")
		}
		if !notification {
			next, event, done, err := s.Receive(j(`{"id":3,"error":{"code":-32602,"data":{"input_error_code":"input_too_large"}}}`))
			if err == nil || len(next) != 0 || event != nil || done {
				t.Fatalf("rejected turn should retain a protocol error and send no further request: %v, %v, %v, %v", next, event, done, err)
			}
			continue
		}
		_, started, _, _ := s.Receive(j(`{"method":"turn/started","params":{"threadId":"fresh","turn":{"id":"turn"}}}`))
		if project("codex", started)["session"] != "fresh" {
			t.Fatal("turn/started notification did not publish the thread")
		}
		_, duplicate, _, _ := s.Receive(j(`{"id":3,"result":{"turn":{"id":"turn"}}}`))
		if duplicate != nil {
			t.Fatalf("the later reply published the turn twice: %v", duplicate)
		}
	}
}

// Risk: a registry launch runs with the wrong home, leaks executor env, or resumes under another account binding.
func TestRegistryCommand(t *testing.T) {
	root := t.TempDir()
	mk := func(p string) string { d := root + "/" + p; os.MkdirAll(d, 0o700); return d }
	work := mk("work")
	reg := root + "/accounts.json"
	accounts := M{"ag": M{"harness": "antigravity", "home": mk("h"), "nativeHome": mk("nh"), "executable": "/bin/echo"},
		"cx": M{"harness": "codex", "home": mk("h2"), "nativeHome": mk("nh2"), "executable": "/bin/echo"}}
	os.WriteFile(reg, []byte(enc(accounts)), 0o600)
	t.Setenv("FLEET_NATIVE_ACCOUNTS", reg)
	t.Setenv("OPENAI_API_KEY", "leak")
	c, in, err := Harnesses["antigravity"].Command(work, "", M{"harness": "antigravity", "account": "ag", "model": "g", "text": "t", "settings": M{"sandbox": false}})
	if err != nil || in != nil {
		t.Fatal(err)
	}
	args := strings.Join(c.Args, " ")
	if !strings.Contains(args, "acp --gemini-dir "+root+"/nh") || !strings.Contains(args, "--sandbox=false") || strings.Contains(strings.Join(c.Env, " "), "OPENAI") {
		t.Fatal(c.Args, c.Env)
	}
	if _, _, err := Harnesses["antigravity"].Command(work, "retained", M{"harness": "antigravity", "account": "ag", "model": "g", "text": "t"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Harnesses["codex"].Command(work, "retained", M{"account": "cx", "text": "t"}); err == nil {
		t.Fatal("resume under another account binding accepted")
	}
	c, _, err = Harnesses["codex"].Command(mk("w2"), "", M{"account": "cx", "text": "t"})
	if err != nil || c.Args[len(c.Args)-1] != "t" || !slices.Contains(c.Env, "CODEX_HOME="+root+"/nh2") {
		t.Fatal(err, c)
	}
	app := codexAppServer(c)
	if app.Args[1] != "app-server" || slices.Contains(app.Args, "t") || !slices.Contains(app.Args, "--disable") {
		t.Fatal(app.Args)
	}
	if slices.Contains(app.Args, "skills.enabled=false") || !slices.Contains(app.Args, "skills.include_instructions=false") || !slices.Contains(app.Args, "skip_host_skill_discovery") {
		t.Fatalf("unexpected Codex skill controls: %v", app.Args)
	}
	// Built-in image generation stays off unless the profile turns it on (imageGeneration, paid by the subscription).
	pair := func(args []string, flag string) bool {
		for i := range args[:len(args)-1] {
			if args[i] == flag && args[i+1] == "image_generation" {
				return true
			}
		}
		return false
	}
	if !pair(app.Args, "--disable") || pair(app.Args, "--enable") {
		t.Fatal("image generation on by default", app.Args)
	}
	c, _, err = Harnesses["codex"].Command(mk("w3"), "", M{"account": "cx", "text": "t", "agentConfig": M{"id": "img", "model": "m", "effort": "low", "instructions": "", "mcpServers": []any{}, "imageGeneration": true}})
	if err != nil {
		t.Fatal(err)
	}
	if app := codexAppServer(c); !pair(app.Args, "--enable") || pair(app.Args, "--disable") {
		t.Fatal("imageGeneration did not turn image generation on", app.Args)
	}
}

// Requirement: runtime-integration preserves native work and optional delegation; risk: Claude exposes tools but dontAsk denies them, or an explicit empty grant expands.
func TestClaudeNativeToolDelivery(t *testing.T) {
	for _, tc := range []struct {
		profile M
		want    string
		invalid bool
	}{
		{M{}, "Read,Edit,Write,Bash,Glob,Grep,Task,TaskStop", false},
		{M{"tools": []any{}}, "", false},
		{M{"tools": []any{"Read", "Task"}}, "Read,Task", false},
		{M{"tools": []any{"unknown"}}, "", true},
		{M{"tools": "Read"}, "", true},
	} {
		tools, err := claudeNativeTools(tc.profile)
		if (err != nil) != tc.invalid {
			t.Fatalf("%v: %v", tc.profile, err)
		}
		if tc.invalid {
			continue
		}
		if strings.Join(tools, ",") != tc.want {
			t.Fatal(tools)
		}
		c := exec.Command("not-executed")
		claudeMCP(c, tc.profile, M{}, nil)
		if c.Args[len(c.Args)-1] != tc.want {
			t.Fatalf("permission grant differs: %v", c.Args)
		}
	}
}

// Requirement: fleet-conversations.md "Start a conversation": a read-only preset starts the agent without write tools.
// Risk: a Discuss or Review conversation edits the repository.
func TestReadOnlyStart(t *testing.T) {
	legacyCodexSelectors(t)
	if got := strings.Join(readOnlyTools([]string{"Read", "Edit", "Write", "Bash", "Glob", "Grep", "Task", "TaskStop", "Skill"}), ","); got != "Read,Glob,Grep,Skill" {
		t.Fatal(got)
	}
	c := exec.Command("not-executed")
	claudeMCP(c, M{"readOnly": true}, M{}, nil)
	if c.Args[len(c.Args)-1] != "Read,Glob,Grep" {
		t.Fatalf("read-only grant: %v", c.Args)
	}
	s := &codexSession{root: "/w", profile: j(`{"model":"m","readOnly":true,"writableRoots":["/w/.git"],"text":"t"}`), nextID: 100}
	r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`))
	if jAt(r[1], "params", "sandbox") != "read-only" {
		t.Fatal(r[1])
	}
	if jAt(s.turnRequest(), "params", "sandboxPolicy", "type") != "readOnly" || jAt(s.turnRequest(), "params", "sandboxPolicy", "networkAccess") != false {
		t.Fatal(s.turnRequest())
	}
	// A read-only run with gitNetwork reaches the forge (git fetch, gh) and stays read-only, settings.sandbox false included.
	n := &codexSession{root: "/w", profile: j(`{"model":"m","readOnly":true,"gitNetwork":true,"agentConfig":{"settings":{"sandbox":false}},"text":"t"}`), nextID: 100}
	if r, _, _, _ := n.Receive(j(`{"id":1,"result":{}}`)); jAt(r[1], "params", "sandbox") != "read-only" {
		t.Fatal(r[1])
	}
	eq(t, jAt(n.turnRequest(), "params", "sandboxPolicy"), `{"networkAccess":true,"type":"readOnly"}`)
	// settings.sandbox false: a writable run has no Codex sandbox.
	u := &codexSession{root: "/w", profile: j(`{"model":"m","writableRoots":["/c"],"agentConfig":{"settings":{"sandbox":false}},"text":"t"}`), nextID: 100}
	if r, _, _, _ := u.Receive(j(`{"id":1,"result":{}}`)); jAt(r[1], "params", "sandbox") != "danger-full-access" {
		t.Fatal(r[1])
	}
	eq(t, jAt(u.turnRequest(), "params", "sandboxPolicy"), `{"type":"dangerFullAccess"}`)
	w := &codexSession{root: "/w", profile: j(`{"model":"m","text":"t"}`), nextID: 100}
	if r, _, _, _ := w.Receive(j(`{"id":1,"result":{}}`)); jAt(r[1], "params", "sandbox") != "workspace-write" {
		t.Fatal("a write start keeps the workspace sandbox", r[1])
	}
	if a := newACPSession("/w", "", M{"readOnly": true, "agentConfig": M{"settings": M{"mode": "accept-edits"}}}, nil); a.mode != "plan" {
		t.Fatal(a.mode)
	}
}

// Requirement: a codex or claude start launches on Linux, whose kernel refuses any one argument over 128 KiB
// (MAX_ARG_STRLEN). Risk (live 2026-11-17): the director's operation list with schemas, escaped through the MCP
// wrappers, outgrew it and every codex PM start on a Linux host failed at exec with no event.
func TestFleetMCPContextStaysOutOfArgv(t *testing.T) {
	ops := []any{}
	for n, o := range contract.Operations {
		var s any
		if err := json.Unmarshal(o.InputSchema, &s); err != nil {
			t.Fatal(n, err)
		}
		ops = append(ops, M{"name": n, "inputSchema": s, "description": strings.Repeat("Describes the operation. ", 40)})
	}
	dir := t.TempDir()
	ctx := M{"hostId": "h", "commandId": "c", "executionId": "e", "projectId": "p", "workdir": dir, "operations": ops}
	fleet, err := delegationServer(ctx, filepath.Join(dir, "journal.sqlite"), filepath.Join(dir, "e.fleet.json"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "e.fleet.json")); err != nil || len(b) < 100000 {
		t.Fatalf("the context file holds the operations: %d bytes, %v", len(b), err)
	}
	servers, err := wrapMCPServers(M{"fleet": fleet}, filepath.Join(dir, "s.sock"), dir, filepath.Join(dir, "r"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"codex", "claude"} {
		cmd := exec.Command(name)
		harness{name: name}.WireMCP(cmd, M{}, servers, nil)
		for _, a := range cmd.Args {
			if len(a) > 64<<10 {
				t.Fatalf("%s: one argument is %d bytes", name, len(a))
			}
		}
	}
}

// Requirement: legacy model changes still require a fresh acknowledgement of modern plan mode.
// Risk: the peer resets plan mode while applying the model, and Fleet admits a writable turn.
func TestACPLegacyModelConfirmsPlan(t *testing.T) {
	s := newACPSession("/work", "", M{"model": "model", "readOnly": true}, nil)
	s.stage = 1
	r, _, _, err := s.Receive(j(`{"id":2,"result":{"sessionId":"s","models":{"availableModels":[{"modelId":"model"}]},"configOptions":[{"id":"mode","category":"mode","type":"select","currentValue":"plan","options":[{"value":"plan"}]}]}}`))
	if err != nil || jStr(r[0], "method") != "session/set_model" {
		t.Fatal(r, err)
	}
	r, _, _, err = s.Receive(j(`{"id":3,"result":{}}`))
	if err != nil || jStr(r[0], "method") != "session/set_config_option" || jStr(r[0], "params", "value") != "plan" {
		t.Fatal(r, err)
	}
	if _, _, _, err := s.Receive(j(`{"id":4,"result":{}}`)); err == nil {
		t.Fatal("prompted without a fresh plan acknowledgement")
	}
	const plan = `"configOptions":[{"id":"mode","category":"mode","type":"select","currentValue":"plan"}]`
	if _, _, _, err := s.Receive(j(`{"id":4,"result":{` + plan + `,"models":{"currentModelId":"other"}}}`)); err == nil {
		t.Fatal("mode change silently changed the legacy model")
	}
	r, _, _, err = s.Receive(j(`{"id":4,"result":{` + plan + `}}`))
	if err != nil || jStr(r[0], "method") != "session/prompt" {
		t.Fatal(r, err)
	}

}

// Requirement: Antigravity can invoke the explicitly injected Code Mode MCP tools in its own turn.
// Risk: a broad ACP permission handler would also authorize native commands, unrelated tools or other sessions.
func TestACPCodePermission(t *testing.T) {
	const valid = `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"call-1","name":"mcp_code_code","kind":"other","status":"pending"},"options":[{"kind":"allow_always","optionId":"all"},{"kind":"allow_once","optionId":"once"}]}}`
	for _, tc := range []struct {
		name, harness, mode string
		server              bool
		request             string
		want                string
	}{
		{"code", "antigravity", "only", true, valid, "once"},
		{"poll", "antigravity", "add", true, strings.Replace(valid, "mcp_code_code", "mcp_code_poll", 1), "once"},
		{"different session", "antigravity", "only", true, strings.Replace(valid, `"sessionId":"s"`, `"sessionId":"other"`, 1), ""},
		{"native command", "antigravity", "only", true, strings.Replace(valid, "mcp_code_code", "run_command", 1), ""},
		{"filesystem", "antigravity", "only", true, strings.Replace(valid, "session/request_permission", "fs/read_text_file", 1), ""},
		{"persistent permission", "antigravity", "only", true, strings.Replace(valid, "allow_once", "reject_once", 1), ""},
		{"code unavailable", "antigravity", "only", false, valid, ""},
		{"code disabled", "antigravity", "", true, valid, ""},
		{"other ACP peer", "acp", "only", true, valid, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			servers := M{}
			if tc.server {
				servers["code"] = M{}
			}
			s := newACPSession("/work", "", M{"harness": tc.harness, "agentConfig": M{"codeMode": tc.mode}}, servers)
			s.session, s.stage = "s", 5
			r, ev, _, err := s.Receive(j(tc.request))
			if err != nil || jStr(r[0], "result", "outcome", "optionId") != tc.want ||
				(ev["type"] == "permission.granted") != (tc.want != "") {
				t.Fatal(r, ev, err)
			}
		})
	}
}

// Requirement: a sandboxed writable Antigravity turn asks for ACP mode auto, because Antigravity 1.5.x mounts the
// workspace read-only inside its terminal sandbox in accept-edits (T-FLT-1068, upstream #974 and #1305); without the
// sandbox the turn keeps accept-edits, and a read-only turn keeps plan.
// Risk: accept-edits under the sandbox leaves every worker unable to write its worktree; auto without the sandbox would
// let Antigravity run commands outside Fleet's permission gate with no isolation at all.
func TestACPSandboxedAntigravityMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile M
		want    string
	}{
		{"sandboxed accept-edits agentConfig", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, "auto"},
		{"sandboxed accept-edits top-level", M{"harness": "antigravity", "settings": M{"mode": "accept-edits", "sandbox": true}}, "auto"},
		{"sandbox false keeps accept-edits", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": false}}}, "accept-edits"},
		{"sandbox omitted keeps accept-edits", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits"}}}, "accept-edits"},
		{"readOnly keeps plan", M{"harness": "antigravity", "readOnly": true, "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, "plan"},
		{"plan stays plan", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "plan", "sandbox": true}}}, "plan"},
		{"other acp agent unchanged", M{"harness": "acp", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, "accept-edits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newACPSession("/work", "", tc.profile, M{})
			if s.mode != tc.want {
				t.Fatalf("mode %q, want %q", s.mode, tc.want)
			}
			s.session, s.legacyModeAvailable = "s", true
			if r, err := s.applyMode(acpResult{}); err != nil || jStr(r, "method") != "session/set_mode" || jStr(r, "params", "modeId") != tc.want {
				t.Fatal(r, err)
			}
		})
	}
}

// A profile cannot ask for ACP mode auto itself: it only follows from accept-edits with the sandbox on.
func TestAntigravitySettingsRefuseAutoMode(t *testing.T) {
	if validateAntigravitySettings(M{"mode": "auto", "sandbox": true}) == nil {
		t.Fatal("profile mode auto accepted")
	}
	if err := validateAntigravitySettings(M{"mode": "accept-edits", "sandbox": true}); err != nil {
		t.Fatal(err)
	}
}

// Requirement: sandboxed Antigravity sessions in accept-edits mode can execute commands via run_command (#640).
// Risk: refusing run_command prevents Antigravity workers from writing results, while granting it without sandbox=true or accept-edits mode allows unsandboxed or read-only shell execution.
func TestACPSandboxRunCommandPermission(t *testing.T) {
	const req = `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"call-1","name":"run_command","title":"mkdir -p output","kind":"execute","status":"pending"},"options":[{"kind":"allow_always","optionId":"all"},{"kind":"allow_once","optionId":"once"}]}}`
	for _, tc := range []struct {
		name    string
		profile M
		stage   int
		request string
		want    string
	}{
		{"sandboxed accept-edits agentConfig", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 5, req, "once"},
		{"sandboxed accept-edits top-level", M{"harness": "antigravity", "settings": M{"mode": "accept-edits", "sandbox": true}}, 5, req, "once"},
		{"sandbox false refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": false}}}, 5, req, ""},
		{"sandbox omitted refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits"}}}, 5, req, ""},
		{"plan mode refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "plan", "sandbox": true}}}, 5, req, ""},
		{"readOnly overrides accept-edits", M{"harness": "antigravity", "readOnly": true, "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 5, req, ""},
		{"non-antigravity acp refused", M{"harness": "acp", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 5, req, ""},
		{"wrong stage refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 3, req, ""},
		{"wrong session refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 5, strings.Replace(req, `"sessionId":"s"`, `"sessionId":"other"`, 1), ""},
		{"non-run_command execute refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 5, strings.Replace(req, `"run_command"`, `"send_command_input"`, 1), ""},
		{"non-execute kind refused", M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}, 5, strings.Replace(req, `"execute"`, `"edit"`, 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newACPSession("/work", "", tc.profile, M{})
			s.session, s.stage = "s", tc.stage
			r, ev, _, err := s.Receive(j(tc.request))
			if err != nil || jStr(r[0], "result", "outcome", "optionId") != tc.want ||
				(ev["type"] == "permission.granted") != (tc.want != "") {
				t.Fatal(r, ev, err)
			}
		})
	}
}

// Requirement: an Antigravity pipeline step reads its staged inputs in FLEET_INPUT_DIR, outside its workspace (DAM
// document recognition, T-DAM-1: every read_file of an example image was refused, so the agent answered nothing).
// Risk: refusing them leaves Antigravity blind to its inputs; granting any path, a ".." path or a link out of the input
// folder lets the agent read other runs' files and host secrets.
func TestACPReadInputPermission(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input")
	os.MkdirAll(filepath.Join(input, "example"), 0o755)
	os.WriteFile(filepath.Join(input, "example", "a.jpg"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret"), []byte("x"), 0o644)
	os.Symlink(filepath.Join(dir, "secret"), filepath.Join(input, "link"))
	req := func(path string) string {
		return `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"c","name":"read_file","kind":"read","status":"pending","rawInput":{"Path":` + strconv.Quote(path) + `}},"options":[{"kind":"allow_once","optionId":"once"},{"kind":"reject_once","optionId":"no"}]}}`
	}
	profile := M{"harness": "antigravity", "agentConfig": M{"settings": M{"mode": "accept-edits", "sandbox": true}}}
	for _, tc := range []struct {
		name, request string
		roots         []string
		want          string
	}{
		{"input file granted", req(filepath.Join(input, "example", "a.jpg")), []string{input}, "once"},
		{"no read roots refused", req(filepath.Join(input, "example", "a.jpg")), nil, ""},
		{"outside refused", req(filepath.Join(dir, "secret")), []string{input}, ""},
		{"dot-dot refused", req(filepath.Join(input, "..", "secret")), []string{input}, ""},
		{"link out refused", req(filepath.Join(input, "link")), []string{input}, ""},
		{"relative refused", req("example/a.jpg"), []string{input}, ""},
		{"missing refused", req(filepath.Join(input, "none.jpg")), []string{input}, ""},
		{"other tool refused", strings.Replace(req(filepath.Join(input, "example", "a.jpg")), `"read_file"`, `"write_to_file"`, 1), []string{input}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newACPSession("/work", "", profile, M{})
			s.session, s.stage, s.readRoots = "s", 5, tc.roots
			r, ev, _, err := s.Receive(j(tc.request))
			if err != nil || jStr(r[0], "result", "outcome", "optionId") != tc.want || (ev["type"] == "permission.granted") != (tc.want != "") {
				t.Fatal(r, ev, err)
			}
		})
	}
}

// Requirement: FLT-4 — Antigravity 1.5.10 sessions can invoke Fleet-injected MCP server tools (connections, fleet, design-rules, project-forge) via session/request_permission.
// Risk: refusing injected mcp_<server>_<tool> requests breaks all direct MCP and Fleet tools on antigravity 1.5.10, while a blanket kind=="other" allow or unsanitized prefix match would authorize uninjected MCP servers, disabled code servers, or native antigravity tools.
func TestACPInjectedMCPPermission(t *testing.T) {
	const req = `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"call-1","name":"mcp_tavily_web_search","kind":"other","status":"pending"},"options":[{"kind":"allow_always","optionId":"all"},{"kind":"allow_once","optionId":"once"}]}}`
	servers := M{
		"tavily":       M{},
		"fleet":        M{},
		"design-rules": M{},
		"custom.srv":   M{},
		"code":         M{},
	}
	for _, tc := range []struct {
		name    string
		harness string
		stage   int
		request string
		want    string
	}{
		{"injected connection mcp_tavily_web_search", "antigravity", 5, req, "once"},
		{"injected fleet mcp_fleet_execution_status", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_fleet_execution_status", 1), "once"},
		{"hyphenated server kept mcp_design-rules_get_design_rules", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_design-rules_get_design_rules", 1), "once"},
		{"hyphenated server sanitized mcp_design_rules_get_design_rules", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_design_rules_get_design_rules", 1), "once"},
		{"sanitized punctuation server mcp_custom_srv_ping", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_custom_srv_ping", 1), "once"},
		{"uninjected mcp server refused", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_youtrack_issue_get", 1), ""},
		{"prefix collision refused", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_tavily2_web_search", 1), ""},
		{"empty tool suffix refused", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_tavily_", 1), ""},
		{"disabled code server still refused", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "mcp_code_code", 1), ""},
		{"native tool with kind other refused", "antigravity", 5, strings.Replace(req, "mcp_tavily_web_search", "read_file", 1), ""},
		{"non-other kind refused", "antigravity", 5, strings.Replace(req, `"kind":"other"`, `"kind":"execute"`, 1), ""},
		{"non-antigravity acp refused", "acp", 5, req, ""},
		{"wrong stage refused", "antigravity", 3, req, ""},
		{"wrong session refused", "antigravity", 5, strings.Replace(req, `"sessionId":"s"`, `"sessionId":"other"`, 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newACPSession("/work", "", M{"harness": tc.harness}, servers)
			s.session, s.stage = "s", tc.stage
			r, ev, _, err := s.Receive(j(tc.request))
			if err != nil || jStr(r[0], "result", "outcome", "optionId") != tc.want ||
				(ev["type"] == "permission.granted") != (tc.want != "") {
				t.Fatal(r, ev, err)
			}
		})
	}
}
