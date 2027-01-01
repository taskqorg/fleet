package main

import (
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

// Own test O5: a run has only the tools, folders, network and account of its profile, on every harness.
func TestRunAccess(t *testing.T) {
	t.Run("account", runUsesItsAccount)
	t.Run("server binding", bindingOfOtherAccountRefused)
	t.Run("server program", foreignOwnerOnlyForRunningProgram)
	t.Run("Claude tools", claudeToolsFollowProfile)
	t.Run("read-only", readOnlyRunCannotWrite)
	t.Run("ACP permission", acpPermissions)
	t.Run("start arguments", startArgumentsFit)
	t.Run("work-report tools", func(t *testing.T) {
		ctx := &delegationContext{Workdir: new("fixture"), ProjectId: new("fixture"), Operations: []fleetOperation{{Name: contract.WorkReportOperation}}}
		want := []any{"worker_done", contract.WorkReportOperation}
		if got := mcpToolNames(mcpTools(ctx)); !slices.Equal(got, want) {
			t.Fatalf("restricted Fleet tools = %v, want %v", got, want)
		}
		if _, err := delegationCall("artifact_list", M{}, ctx, nil); err == nil || !strings.Contains(err.Error(), "only its named read and completion") {
			t.Fatalf("direct artifact_list did not reach the tool restriction: %v", err)
		}
	})
	t.Run("code mode start", codeModeFollowsProfile)
	t.Run("code mode process", codeProcessIsConfined)
	t.Run("server filter", serverFilterHidesOtherTools)
	t.Run("Git folders", gitFoldersOfRunOnly)
	t.Run("Git hooks", repositoryHooksDoNotRun)
	t.Run("Git read token", gitReadTokenStaysInPipe)
	t.Run("Git fetch for the agent", deliveryFetchesOneBranch)
	t.Run("install paths", installPathsAreDenied)
	t.Run("empty install set", emptyInstallSetRefuses)
	t.Run("install paths in a shell", sandboxRefusesInstallWrites)
	t.Run("private folders", privateFoldersAreDenied)
	t.Run("private shell", onlyExactLaunchIsUnwrapped)
	t.Run("Codex permissions", codexPermissionsKeepMode)
	t.Run("Go cache", goCacheRefusesSymlink)
	t.Run("Antigravity Go helper", antigravitySeesGoHelper)
}

func runUsesItsAccount(t *testing.T) {
	root := t.TempDir()
	mk := func(p string) string { d := filepath.Join(root, p); noErr(t, os.MkdirAll(d, 0o700)); return d }
	t.Setenv("FLEET_NATIVE_ACCOUNTS", write(t, filepath.Join(root, "accounts.json"), enc(M{
		"ag": M{"harness": "antigravity", "home": mk("h"), "nativeHome": mk("nh"), "executable": "/bin/echo"},
		"cx": M{"harness": "codex", "home": mk("h2"), "nativeHome": mk("nh2"), "executable": "/bin/echo"}})))
	t.Setenv("OPENAI_API_KEY", "leak")
	work := mk("work")
	c, _, err := Harnesses["antigravity"].Command(work, "", M{"harness": "antigravity", "account": "ag", "model": "g", "text": "t"})
	noErr(t, err)
	if !strings.Contains(strings.Join(c.Args, " "), "acp --gemini-dir "+root+"/nh") || strings.Contains(strings.Join(c.Env, " "), "OPENAI") {
		t.Errorf("antigravity: %v %v", c.Args, c.Env)
	}
	c, _, err = Harnesses["codex"].Command(mk("w2"), "", M{"account": "cx", "text": "t"})
	noErr(t, err)
	if slices.Contains(c.Args, "resume") {
		t.Errorf("a start without a native session resumes one: %v", c.Args)
	}
	if !slices.Contains(c.Env, "CODEX_HOME="+root+"/nh2") || strings.Contains(strings.Join(c.Env, " "), "OPENAI") {
		t.Errorf("codex: %v", c.Env)
	}
	if _, _, err := Harnesses["codex"].Command(work, "retained", M{"account": "cx", "text": "t"}); err == nil {
		t.Error("a session of another account was resumed")
	}
}

func bindingOfOtherAccountRefused(t *testing.T) {
	registry := func(transport string) string {
		return write(t, filepath.Join(t.TempDir(), "accounts.json"),
			enc(M{"account": M{"mcpServers": M{"first": M{"transport": transport, "command": exe(), "args": []any{}}}}}))
	}
	if _, err := namedMCPBinding(registry("stdio"), "account", "first", t.TempDir()); err != nil {
		t.Error(err)
	}
	if _, err := namedMCPBinding(registry("stdio"), "foreign", "first", t.TempDir()); err == nil {
		t.Error("the binding of another account was accepted")
	}
	if _, err := namedMCPBinding(registry("https"), "account", "first", t.TempDir()); err == nil {
		t.Error("an unsupported transport was accepted")
	}
}

// Another user's file is trusted only as the program running the check (a root-owned release inside the shell guard).
func foreignOwnerOnlyForRunningProgram(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the shell guard's user namespace is Linux's")
	}
	raw, err := os.ReadFile(exe())
	noErr(t, err)
	other := filepath.Join(t.TempDir(), filepath.Base(exe()))
	noErr(t, os.WriteFile(other, raw, 0o700))
	for path, want := range map[string]bool{exe(): true, other: false} {
		st, err := os.Stat(path)
		noErr(t, err)
		if got := trustedMCPOwner(path, st, os.Geteuid()+1); got != want {
			t.Errorf("%s: trusted %v, want %v", path, got, want)
		}
	}
}

func claudeToolsFollowProfile(t *testing.T) {
	for _, tc := range []struct {
		profile     M
		want, extra string
	}{
		{M{}, "Read,Edit,Write,Bash,Glob,Grep,Task,TaskStop", "ToolSearch"},
		{M{"tools": []any{}}, "", "ToolSearch"},
		{M{"tools": []any{}, "codeMode": "add", "skills": []any{"s"}}, "", "ToolSearch,Skill"},
		{M{"tools": []any{}, "codeMode": "only"}, "", ""},
		{M{"tools": []any{"Read", "Task"}}, "Read,Task", "ToolSearch"},
		{M{"readOnly": true}, "Read,Glob,Grep", "ToolSearch"},
	} {
		// The definitions of Fleet operations and connections stay out of the first request.
		if got := strings.Join(readOnlyTools(claudeExtraTools(M{"agentConfig": tc.profile, "skills": tc.profile["skills"]})), ","); got != tc.extra {
			t.Errorf("%v: added tools %q, want %q", tc.profile, got, tc.extra)
		}
		c := exec.Command("not-executed")
		claudeMCP(c, tc.profile, M{}, nil)
		if got := c.Args[len(c.Args)-1]; got != tc.want {
			t.Errorf("%v: allowed tools %q, want %q", tc.profile, got, tc.want)
		}
	}
	for _, tools := range []any{[]any{"unknown"}, "Read"} {
		if _, err := claudeNativeTools(M{"tools": tools}); err == nil {
			t.Errorf("accepted tools %v", tools)
		}
	}
}

func readOnlyRunCannotWrite(t *testing.T) {
	legacyCodexSelectors(t)
	for _, tc := range []struct{ profile, sandbox, policy string }{
		{`{"model":"m","readOnly":true,"writableRoots":["/w/.git"],"text":"t"}`, "read-only", "readOnly"},
		{`{"model":"m","readOnly":true,"gitNetwork":true,"agentConfig":{"settings":{"sandbox":false}},"text":"t"}`, "read-only", "readOnly"},
		{`{"model":"m","text":"t"}`, "workspace-write", ""},
	} {
		s := &codexSession{root: "/w", profile: j(tc.profile), nextID: 100}
		r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`))
		if jAt(r[1], "params", "sandbox") != tc.sandbox || jStr(s.turnRequest(), "params", "sandboxPolicy", "type") != tc.policy {
			t.Errorf("%s: %v %v", tc.profile, r[1], s.turnRequest())
		}
	}
	// ACP: no prompt before the agent confirms its plan mode.
	s := newACPSession("/work", "", M{"model": "model", "readOnly": true, "agentConfig": M{"settings": M{"mode": "accept-edits"}}}, nil)
	s.stage = 1
	r, _, _, err := s.Receive(j(`{"id":2,"result":{"sessionId":"s","models":{"availableModels":[{"modelId":"model"}]},"configOptions":[{"id":"mode","category":"mode","type":"select","currentValue":"plan","options":[{"value":"plan"}]}]}}`))
	if err != nil || jStr(r[0], "method") != "session/set_model" {
		t.Fatal(r, err)
	}
	r, _, _, err = s.Receive(j(`{"id":3,"result":{}}`))
	if err != nil || jStr(r[0], "params", "value") != "plan" {
		t.Fatal(r, err)
	}
	if _, _, _, err := s.Receive(j(`{"id":4,"result":{}}`)); err == nil {
		t.Fatal("prompted without the confirmed plan mode")
	}
	if got := antigravityLaunchInstructions(M{"readOnly": true}); !strings.Contains(got, "run_command") || !strings.Contains(got, "read_file") || !strings.Contains(got, "unverified") {
		t.Fatalf("read-only Antigravity launch notice missing: %q", got)
	}
	if got := antigravityLaunchInstructions(M{}); got != "" {
		t.Fatalf("writable Antigravity launch should not include read-only notice: %q", got)
	}
}

func acpPermissions(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input")
	file, secret := write(t, filepath.Join(input, "a.jpg"), "x"), write(t, filepath.Join(dir, "secret"), "x")
	noErr(t, os.Symlink(secret, filepath.Join(input, "link")))
	request := func(name, kind, path string) string {
		return `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s","toolCall":{"toolCallId":"c","name":"` + name +
			`","kind":"` + kind + `","status":"pending","rawInput":{"Path":` + strconv.Quote(path) + `}},"options":[{"kind":"allow_always","optionId":"all"},{"kind":"allow_once","optionId":"once"}]}}`
	}
	// The request of Antigravity 1.6.3 (run 449913fb), with other session, call and option ids.
	mcpCall := func(title, kind, rawInput string) string {
		return `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"_meta":{"antigravity":{"autoReview":{"mode":"auto","trigger":{"type":"default_fallback"},"decision":"escalated"}}},"sessionId":"s","toolCall":{"args":` + rawInput +
			`,"kind":"` + kind + `","name":"call_mcp_tool","title":"` + title + `","status":"pending","rawInput":` + rawInput +
			`,"toolCallId":"c","sessionUpdate":"tool_call"},"options":[{"kind":"allow_once","name":"Allow","optionId":"once"},{"kind":"reject_once","name":"Deny","optionId":"deny"}]}}`
	}
	mcpInput := func(server, tool string) string {
		return `{"ToolName":"` + tool + `","Arguments":{},"ServerName":"` + server + `"}`
	}
	const status = "MCP Tool execution_status"
	statusInput := mcpInput("fleet", "execution_status")
	settings := func(mode string, sandbox bool) M { return M{"settings": M{"mode": mode, "sandbox": sandbox}} }
	edits, code := settings("accept-edits", true), M{"codeMode": "only"}
	command := request("run_command", "execute", "")
	for _, tc := range []struct {
		name, request string
		profile       M
		want          bool
	}{
		{"code", request("mcp_code_code", "other", ""), M{"agentConfig": code}, true},
		{"code when it is off", request("mcp_code_code", "other", ""), M{}, false},
		{"command in Code Mode", request("run_command", "other", ""), M{"agentConfig": code}, false},
		{"another session", strings.Replace(mcpCall(status, "execute", statusInput), `"sessionId":"s"`, `"sessionId":"other"`, 1), M{}, false},
		{"persistent permission only", strings.Replace(command, `"allow_once","optionId":"once"`, `"reject_once","optionId":"deny"`, 1), M{"agentConfig": edits}, false},
		{"command in the sandbox", command, M{"agentConfig": edits}, true},
		{"command without sandbox", command, M{"agentConfig": settings("accept-edits", false)}, false},
		{"command in plan mode", command, M{"agentConfig": settings("plan", true)}, false},
		{"command read-only", command, M{"readOnly": true, "agentConfig": edits}, false},
		{"command of another agent", command, M{"harness": "acp", "agentConfig": edits}, false},
		{"input file", request("read_file", "read", file), M{"agentConfig": edits}, true},
		{"file outside", request("read_file", "read", secret), M{"agentConfig": edits}, false},
		{"file through ..", request("read_file", "read", input+"/../secret"), M{"agentConfig": edits}, false},
		{"file through a link", request("read_file", "read", filepath.Join(input, "link")), M{"agentConfig": edits}, false},
		{"write as a read", request("write_to_file", "read", file), M{"agentConfig": edits}, false},
		{"granted server", request("mcp_tavily_web_search", "other", ""), M{}, true},
		{"granted server with a hyphen", request("mcp_design_rules_get", "other", ""), M{}, true},
		{"server not granted", request("mcp_youtrack_issue_get", "other", ""), M{}, false},
		{"longer server name", request("mcp_tavily2_web_search", "other", ""), M{}, false},
		{"MCP call", mcpCall(status, "execute", statusInput), M{"agentConfig": edits}, true},
		{"MCP call to a server with a hyphen", mcpCall("MCP Tool get", "execute", mcpInput("design-rules", "get")), M{}, true},
		{"MCP call to a server not granted", mcpCall("MCP Tool issue_get", "execute", mcpInput("youtrack", "issue_get")), M{}, false},
		{"MCP call to a server in other case", mcpCall(status, "execute", mcpInput("Fleet", "execution_status")), M{}, false},
		{"MCP call without a server", mcpCall(status, "execute", `{"ToolName":"execution_status","Arguments":{}}`), M{}, false},
		{"MCP call without a tool", mcpCall("MCP Tool ", "execute", mcpInput("fleet", "")), M{}, false},
		{"MCP call of two names", mcpCall("MCP Tool a b", "execute", mcpInput("fleet", "a b")), M{}, false},
		{"MCP call with another title", mcpCall("MCP Tool ask", "execute", statusInput), M{}, false},
		{"MCP call of another kind", mcpCall(status, "other", statusInput), M{}, false},
		{"MCP call without input", strings.Replace(mcpCall(status, "execute", statusInput), `"rawInput"`, `"input"`, 1), M{}, false},
		{"MCP call with a list as input", mcpCall(status, "execute", `[`+statusInput+`]`), M{}, false},
		{"MCP call with text arguments", mcpCall(status, "execute", `{"ToolName":"execution_status","Arguments":"{}","ServerName":"fleet"}`), M{}, false},
		{"MCP call with an unknown field", mcpCall(status, "execute", `{"ToolName":"execution_status","Arguments":{},"ServerName":"fleet","Server":"x"}`), M{}, false},
		{"MCP call to code", mcpCall("MCP Tool code", "execute", mcpInput("code", "code")), M{"agentConfig": code}, true},
		{"MCP call to code when it is off", mcpCall("MCP Tool code", "execute", mcpInput("code", "code")), M{}, false},
		{"MCP call to an unknown code tool", mcpCall("MCP Tool x", "execute", mcpInput("code", "x")), M{"agentConfig": code}, false},
	} {
		if tc.profile["harness"] == nil {
			tc.profile["harness"] = "antigravity"
		}
		s := newACPSession("/work", "", tc.profile, M{"code": M{}, "fleet": M{}, "tavily": M{}, "design-rules": M{}})
		s.session, s.stage, s.readRoots = "s", 5, []string{input}
		r, ev, _, err := s.Receive(j(tc.request))
		// A refusal picks the offered "deny"; without it, and for another session, it cancels.
		answer, outcome := "", "cancelled"
		if tc.want {
			answer, outcome = "once", "selected"
		} else if tc.name != "another session" && strings.Contains(tc.request, `"deny"`) {
			answer, outcome = "deny", "selected"
		}
		if err != nil || jStr(r[0], "result", "outcome", "outcome") != outcome || jStr(r[0], "result", "outcome", "optionId") != answer || (ev["type"] == "permission.granted") != tc.want {
			t.Errorf("%s: want %s %q: %v %v %v", tc.name, outcome, answer, r, ev, err)
		}
	}
	// Antigravity's auto mode runs commands without a question: only inside its sandbox, and never by the profile's own word.
	for _, tc := range []struct {
		profile M
		want    string
	}{
		{M{"harness": "antigravity", "agentConfig": edits}, "auto"},
		{M{"harness": "antigravity", "agentConfig": settings("accept-edits", false)}, "accept-edits"},
		{M{"harness": "antigravity", "readOnly": true, "agentConfig": edits}, "plan"},
		{M{"harness": "acp", "agentConfig": edits}, "accept-edits"},
	} {
		if got := newACPSession("/work", "", tc.profile, M{}).mode; got != tc.want {
			t.Errorf("%v: mode %q, want %q", tc.profile, got, tc.want)
		}
	}
	if validateAntigravitySettings(M{"mode": "auto", "sandbox": true}) == nil {
		t.Error("a profile set the auto mode itself")
	}
}

// Linux refuses a program start with an argument over 128 KiB, so the Fleet operations travel in a file.
func startArgumentsFit(t *testing.T) {
	ops := []any{}
	for name, o := range contract.Operations {
		var schema any
		noErr(t, json.Unmarshal(o.InputSchema, &schema))
		ops = append(ops, M{"name": name, "inputSchema": schema, "description": strings.Repeat("Describes the operation. ", 40)})
	}
	dir := t.TempDir()
	fleet, err := delegationServer(M{"hostId": "h", "commandId": "c", "executionId": "e", "projectId": "p", "workdir": dir, "operations": ops},
		filepath.Join(dir, "journal.sqlite"), filepath.Join(dir, "e.fleet.json"))
	noErr(t, err)
	servers, err := wrapMCPServers(M{"fleet": fleet}, filepath.Join(dir, "s.sock"), dir, filepath.Join(dir, "r"))
	noErr(t, err)
	for _, name := range []string{"codex", "claude"} {
		cmd := exec.Command(name)
		harness{name: name}.WireMCP(cmd, M{}, servers, nil)
		if !strings.Contains(strings.Join(cmd.Args, " "), "approval_ask") {
			t.Errorf("%s does not get an operation of its start command", name)
		}
		for _, a := range cmd.Args {
			if len(a) > 64<<10 {
				t.Errorf("%s: one argument is %d bytes", name, len(a))
			}
		}
	}
}

func codeModeFollowsProfile(t *testing.T) {
	opsProfile := M{"tools": []any{}, "settings": M{"sandbox": false}}
	ops := &codexSession{profile: M{"agentConfig": opsProfile}}
	if !ops.nativeReadOnly() {
		t.Fatal("Codex with no native tool grant must use a read-only sandbox")
	}
	old := codeHost
	defer func() { codeHost = old }()
	codeHost = func() (string, string, error) { return "/node", "/sandbox", nil }
	const readShell = `{"hide":["/exec"],"network":true,"read":["/work","/input"],"readOnly":true,"sandbox":true,"write":["/work"]}`
	const writeShell = `{"hide":["/exec"],"network":true,"read":["/work","/input"],"sandbox":true,"write":["/work","/git"]}`
	for _, tc := range []struct {
		harness, shell string
		profile        M
		write, edit    bool
		roots          int
	}{
		{"codex", writeShell, M{}, true, true, 2},
		{"codex", readShell, M{"readOnly": true}, false, false, 2},
		{"codex", readShell, M{"readOnly": true, "settings": M{"sandbox": false}}, false, false, 2},
		{"codex", "null", opsProfile, false, false, 0}, // HAL0: Fleet operations only
		{"claude", `{"sandbox":false}`, M{}, true, true, 2},
		{"claude", "null", M{"readOnly": true}, false, false, 2},
		{"claude", "null", M{"tools": []any{"Edit"}}, false, true, 0},
		{"claude", "null", M{"tools": []any{}}, false, false, 0}, // HAL0: Fleet operations only
		{"antigravity", "null", M{"settings": M{"sandbox": false}}, false, false, 2},
	} {
		file := filepath.Join(t.TempDir(), "runs", "x.code.json")
		noErr(t, addCodeServer(M{"fleet": M{}}, "only", &codeFleet{"/journal", M{"commandId": "c"}}, nil, "/run.env", file, "/work",
			codeAuthorityFor(tc.harness, tc.profile, "/work", []string{"/work", "/input"}, []any{"/git"}, true, tc.profile["readOnly"] == true, "/exec")))
		b, err := os.ReadFile(file)
		noErr(t, err)
		spec := decM(string(b))
		if enc(spec["shell"]) != tc.shell || spec["write"] != tc.write || spec["edit"] != tc.edit || len(jArr(spec, "read")) != tc.roots {
			t.Errorf("%s %v: %v", tc.harness, tc.profile, spec)
		}
	}
	srv := &codeServer{spec: codeSpec{Dir: t.TempDir()}}
	for _, tool := range []string{"write", "edit", "sh"} {
		if _, fail := srv.bridge(nil, "host", tool, M{"path": "x", "command": "true"}); fail == nil || fail.Code != "tool-not-granted" {
			t.Errorf("%s without its grant: %+v", tool, fail)
		}
	}
}

func codeProcessIsConfined(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	dir := t.TempDir()
	inside, outside := write(t, filepath.Join(dir, "in.txt"), "in"), write(t, filepath.Join(t.TempDir(), "run.env"), "FLEET_RUN_TOKEN=invented")
	c := newCodeClient(t, M{"dir": dir, "read": []any{dir}})
	// A valid empty database is an empty file: opening it read-only and asking for its tables reads the file.
	database, foreign := write(t, filepath.Join(dir, "in.db"), ""), write(t, filepath.Join(t.TempDir(), "out.db"), "")
	r, bad := c.code(`const fs = require("node:fs"); const out = {}
		const attempt = (name, f) => { try { out[name] = f() ?? "allowed" } catch (e) { out[name] = e.code } }
		attempt("write", () => fs.writeFileSync(` + enc(filepath.Join(dir, "x")) + `, "1"))
		attempt("exec", () => { require("node:child_process").execSync("true") })
		attempt("inside", () => fs.readFileSync(` + enc(inside) + `, "utf8"))
		attempt("outside", () => fs.readFileSync(` + enc(outside) + `, "utf8"))
		const tables = path => { new (require("node:sqlite").DatabaseSync)(path, {readOnly: true}).prepare("select name from sqlite_master").all() }
		attempt("database", () => tables(` + enc(database) + `))
		attempt("databaseOutside", () => tables(` + enc(foreign) + `))
		out.raw = await new Promise(done => {
			const r = new (require("_http_client").ClientRequest)(` + enc(srv.URL) + `, () => done("allowed"))
			r.on("error", () => done("refused")); r.end() })
		return out`)
	if bad || enc(r["value"]) != `{"database":"allowed","databaseOutside":"ERR_SQLITE_ERROR","exec":"ERR_ACCESS_DENIED","inside":"in","outside":"ERR_ACCESS_DENIED","raw":"refused","write":"ERR_ACCESS_DENIED"}` || hits.Load() != 0 {
		t.Fatalf("permissions: %v %v, server hits %d", bad, r, hits.Load())
	}
	// The folder under the root's name changes while the run works: a new runtime reads nothing of the other folder.
	noErr(t, os.Rename(dir, dir+"-moved"))
	noErr(t, os.Symlink(filepath.Dir(outside), dir))
	c.parts("poll", M{"reset": true})
	if texts, bad := c.parts("code", M{"source": `return await read(` + enc(filepath.Join(dir, "run.env")) + `)`}); !bad || strings.Contains(strings.Join(texts, ""), "invented") {
		t.Fatalf("a replaced read root: %v %v", bad, texts)
	}
}

func serverFilterHidesOtherTools(t *testing.T) {
	root := t.TempDir()
	noErr(t, os.Symlink(write(t, filepath.Join(t.TempDir(), "foreign"), "private"), filepath.Join(root, "escape")))
	request := M{"method": "tools/call", "params": M{"name": "read", "arguments": M{"relative_path": "escape"}}}
	if err := mcpAllowed(request, root, []any{"read"}, "project-relative"); err == nil {
		t.Error("a tool read through a link outside the project")
	}
	if err := mcpAllowed(M{"method": "tools/call", "params": M{"name": "write"}}, root, []any{"read"}, ""); err == nil {
		t.Error("a tool outside the selection was admitted")
	}
	var output, upstream strings.Builder
	replies := strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"secret-sentinel"}}` + "\n" + `{"id":1,"result":{"tools":[]}}`)
	noErr(t, filterMCP(strings.NewReader(`{"id":1,"method":"tools/list"}`), &output, &upstream, replies, root, []any{"initial_instructions"}, "", nil, nil))
	if strings.Contains(output.String(), "secret-sentinel") {
		t.Errorf("a log frame reached the run: %s", output.String())
	}
}

func gitFoldersOfRunOnly(t *testing.T) {
	legacyCodexSelectors(t)
	top, other, work := fixtureRepo(t), fixtureRepo(t), filepath.Join(t.TempDir(), "work")
	runGit(t, top, "worktree", "add", "-qb", "fixture", work)
	roots, err := nativeGitRoots(top, work)
	if want := enc([]any{filepath.Join(top, ".git"), filepath.Join(top, ".git", "worktrees", "work")}); err != nil || enc(roots) != want {
		t.Errorf("writable Git folders %v, %v, want %s", roots, err, want)
	}
	if _, err := nativeGitRoots(other, work); err == nil {
		t.Error("a run may write the Git data of another checkout")
	}
	s := codexSession{thread: "fixture", profile: M{"gitNetwork": true, "writableRoots": roots, "text": "fixture"}}
	if policy := jAt(s.turnRequest(), "params", "sandboxPolicy"); jStr(policy, "type") != "workspaceWrite" || enc(jAt(policy, "writableRoots")) != enc(roots) {
		t.Errorf("turn policy: %v", policy)
	}
}

func repositoryHooksDoNotRun(t *testing.T) {
	top := fixtureRepo(t)
	noErr(t, os.WriteFile(filepath.Join(top, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\nexit 73\n"), 0o700))
	c := exec.Command("git", "-C", top, "commit", "--allow-empty", "-qm", "fixture")
	gitApply(c, []string{"GIT_AUTHOR_NAME=F", "GIT_COMMITTER_NAME=F", "GIT_AUTHOR_EMAIL=f@example.invalid", "GIT_COMMITTER_EMAIL=f@example.invalid"})
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("the hook of the repository ran: %v %s", err, b)
	}
}

// A repository that Fleet reads gets its login through a pipe: nothing of it is in the environment, the arguments or a
// file, a kept token is used again until 10 minutes before its end, and a refusal is final.
func gitReadTokenStaysInPipe(t *testing.T) {
	const token = "invented-read-token"
	var asked, status atomic.Int32
	var left atomic.Int64
	fleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b contract.GitReadRequest
		if json.NewDecoder(r.Body).Decode(&b); r.URL.Path != contract.RouteGitRead.Path || b.ExecutionId != "run-1" {
			t.Errorf("asked %s for %s", r.URL.Path, b.ExecutionId)
		}
		if status.Load() == http.StatusFound { // a sign-in page before Fleet
			http.Redirect(w, r, "/sign-in", http.StatusFound)
			return
		}
		if n := asked.Add(1); n == 1 || status.Load() != 0 { // the first answer: a coordinator that restarts
			w.WriteHeader(cmp.Or(int(status.Load()), http.StatusServiceUnavailable))
			io.WriteString(w, `{"message":"invented reason"}`)
			return
		}
		io.WriteString(w, enc(contract.GitReadReply{Token: token, ExpiresAt: time.Now().Add(time.Duration(left.Load())).UTC().Format(time.RFC3339)}))
	}))
	defer fleet.Close()
	pause := fetchRetryPause
	fetchRetryPause, gitReads.url, gitReads.hostToken = func() {}, fleet.URL, "invented-host"
	defer func() { fetchRetryPause, gitReads.url, gitReads.kept = pause, "", nil }()
	repo := &contract.ProjectRepo{Remote: new("git@github.com:invented/read.git"), Connection: new(contract.FleetGitConnection)}
	project := gitReadsFor(contract.ProjectContext{}, "invented", "run-1")
	access := func(want int32) (vars []string) {
		t.Helper()
		vars, err := gitEnv(project, repo, "")
		if err != nil || asked.Load() != want {
			t.Errorf("access: %v after %d requests, want %d", err, asked.Load(), want)
		}
		return vars
	}
	left.Store(int64(9 * time.Minute))
	access(2)
	left.Store(int64(time.Hour))
	access(3)
	vars := access(3)

	top := fixtureRepo(t)
	runGit(t, top, "remote", "add", "origin", *repo.Remote)
	git := func(input string, args ...string) (string, error) {
		c := cleanCmd("git", append([]string{"-C", top}, args...)...).Cmd
		gitApply(c, vars)
		if strings.Contains(strings.Join(append(c.Env, c.Args...), " "), token) {
			t.Error("the token is in the environment or the arguments")
		}
		c.Stdin = strings.NewReader(input)
		b, err := c.CombinedOutput()
		return string(b), err
	}
	if out, err := git("protocol=https\nhost=github.com\n\n", "credential", "fill"); err != nil || !strings.Contains(out, "password="+token+"\n") {
		t.Errorf("Git got no login: %v", err)
	}
	if out, err := git("protocol=https\nhost=example.invalid\n\n", "credential", "fill"); err == nil || strings.Contains(out, token) {
		t.Error("another host got the login")
	}
	if out, _ := git("", "remote", "get-url", "origin"); out != "https://github.com/invented/read.git\n" {
		t.Errorf("origin is read at %s", out)
	}
	if out, err := git("", "ls-remote", "ssh://git@example.invalid/x.git"); err == nil || !strings.Contains(out, "not allowed") {
		t.Errorf("SSH was tried: %s", out)
	}
	if _, err := git("protocol=https\nhost=github.com\nusername=x-access-token\npassword="+token+"\n\n", "credential", "reject"); err != nil {
		t.Error(err)
	}
	access(4) // GitHub refused the kept token

	gitReads.kept = nil
	status.Store(http.StatusFound)
	if _, err := gitEnv(project, repo, ""); err == nil || !strings.HasPrefix(err.Error(), contract.GitReadBlocked+": ") || strings.Contains(remoteFailure(err.Error()).Error(), contract.GitReadRefused) {
		t.Errorf("a sign-in page in Fleet's place: %v", err)
	}
	status.Store(http.StatusForbidden)
	if _, err := gitEnv(project, repo, ""); err == nil || !strings.Contains(err.Error(), "invented reason") || asked.Load() != 5 {
		t.Errorf("refusal: %v after %d requests", err, asked.Load())
	}
	project.Repos = []contract.ProjectRepo{*repo}
	if err := fetchOriginBranch(top, project, "main"); err == nil || !strings.HasPrefix(err.Error(), contract.GitReadRefused+": ") {
		t.Errorf("a run told of a refused read: %v", err)
	}
	refused := contract.Readiness{Checks: []contract.ReadinessCheck{check("remote", "main", contract.GitReadRefused+": HTTP 403")}}
	if got := readinessFailure(refused); !strings.HasPrefix(got, contract.GitReadRefused+": ") {
		t.Errorf("a readiness check of a refused read: %s", got)
	}
	refused.Checks = append(refused.Checks[:0], check("push", "main", "push-check-failed"), check("remote", "main", contract.CheckoutLayout+": Replace it"))
	if got := readinessFailure(refused); !strings.HasPrefix(got, contract.CheckoutLayout+": ") {
		t.Errorf("a readiness check of a checkout that cannot be used: %s", got)
	}
	for _, code := range []string{contract.CheckoutLayout, contract.GitReadRefused} {
		if err := remoteFailure("git fetch failed for origin/my-" + code + ": no such branch"); !strings.HasPrefix(err.Error(), remoteReadinessFailure) {
			t.Errorf("the name of a branch was taken for a cause: %v", err)
		}
		if got := readCause("readiness-check-failed: push failed, " + contract.RouteCheckFetch + " " + code + ": invented"); !strings.HasPrefix(got, code+": ") {
			t.Errorf("a route test that names %s: %q", code, got)
		}
	}
}

// An agent whose Git has no login refreshes one branch of its own repository through delivery, a rewritten one too.
func deliveryFetchesOneBranch(t *testing.T) {
	origin, work := fixtureRepo(t), fixtureRepo(t)
	runGit(t, origin, "commit", "--amend", "-qm", "rewritten")
	want := runGit(t, origin, "rev-parse", "HEAD")
	ctx := forgeContext{Remote: origin, Workdir: work}
	if _, err := forgeCall("delivery", M{"action": "fetch", "branch": "main"}, ctx); err != nil || runGit(t, work, "rev-parse", "origin/main") != want {
		t.Errorf("origin/main was not refreshed: %v", err)
	}
	for _, branch := range []string{"", "*", "main:refs/heads/other", "main other"} {
		if _, err := forgeCall("delivery", M{"action": "fetch", "branch": branch}, ctx); err == nil || !strings.Contains(err.Error(), "invalid branch") {
			t.Errorf("branch %q was taken: %v", branch, err)
		}
	}
	noErr(t, os.Mkdir(filepath.Join(filepath.Dir(work), privateGitName), 0o700))
	if _, err := forgeCall("delivery", M{"action": "fetch", "branch": "main"}, ctx); err == nil || !strings.HasPrefix(err.Error(), "fetch-unsupported") {
		t.Errorf("a fetch into the private Git folder of a run: %v", err)
	}
}

func installPathsAreDenied(t *testing.T) {
	home, _ := installFixture(t)
	unit := ".config/systemd/user"
	if runtime.GOOS == "darwin" {
		unit = "Library/LaunchAgents"
	}
	rules, deny := strings.Join(claudeInstallRules(), "\n"), installWriteDeny()
	codex := codexPrivatePermissions(nil, "danger-full-access", "/w", nil, false)["fleet-private"].(M)["filesystem"].(M)
	for _, dir := range []string{"releases", unit, ".config/fleet", strings.TrimPrefix(dataDirIn(home), home+"/") + "/update"} {
		path := filepath.Join(home, dir)
		if !slices.Contains(installPaths(), path) || !strings.Contains(rules, "Edit(/"+path+"/**)") ||
			!strings.Contains(deny, `(deny file-write* (subpath "`+path+`"))`) || codex[path] != "read" {
			t.Errorf("%s is open for writes on one of the surfaces", path)
		}
	}
	if !strings.Contains(deny, `(deny file-write* (literal "`+home+`"))`) {
		t.Error("the folder above the install can be renamed")
	}
}

func emptyInstallSetRefuses(t *testing.T) {
	_, work := installFixture(t)
	t.Setenv("FLEET_USER_HOME", "")
	t.Setenv("HOME", "")
	_, guard := bwrapGuardArgs()
	_, prefix := writePrivateShell(t.TempDir(), "/x/fleet-executor", "", nil)
	_, shell := shellArgv(&codeShell{Sandbox: true, Write: []string{work}}, "bwrap", work, "", "true", nil)
	for name, err := range map[string]error{
		"bwrap": guard, "claude shell": prefix, "code shell": shell, "worker": writeWorkerSpec(t.TempDir(), workerSpec{}),
		"code server": codeMCP(M{"guard": M{}}, strings.NewReader(""), io.Discard),
	} {
		if err == nil || !strings.Contains(err.Error(), errNoInstallSet.Error()) {
			t.Errorf("%s started without install paths: %v", name, err)
		}
	}
}

// The one proof with a real sandbox: a shell, and on Linux also the guarded harness command.
func sandboxRefusesInstallWrites(t *testing.T) {
	if runtime.GOOS == "linux" && !bwrapGuardOK() {
		sandboxMissing(t, "the shell guard does not start")
	}
	home, work := installFixture(t)
	noErr(t, ensureInstallPaths())
	checkout := fixtureRepo(t)
	command := func(script string) *exec.Cmd {
		return exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)"+installWriteDeny(), "/bin/sh", "-c", script)
	}
	scripts := os.Environ()
	other, started := filepath.Join(t.TempDir(), "bwrap"), filepath.Join(work, "other-bwrap-started")
	if runtime.GOOS == "linux" {
		// Every guard uses one fixed path for the sandbox program: another bwrap, first in PATH, is never started.
		noErr(t, os.WriteFile(other, []byte("#!/bin/sh\n: > '"+started+"'\necho 'bwrap: no user namespace' >&2\nexit 1\n"), 0o700))
		t.Setenv("PATH", filepath.Dir(other)+":"+os.Getenv("PATH"))
		scripts = os.Environ()
		if _, sandbox, err := probeCodeHost(); err != nil || sandbox == other {
			t.Errorf("Code Mode's sandbox program is %q: %v", sandbox, err)
		}
		t.Setenv("PATH", filepath.Dir(other)) // the guard starts in a worker: only the pinned host tools, no system folder
		command = func(script string) *exec.Cmd {
			cmd := exec.Command("/bin/sh", "-c", script)
			cmd.Env = scripts
			noErr(t, guardHarnessCommand(cmd))
			return cmd
		}
	}
	env := filepath.Join(home, ".config", "fleet", "executor.env")
	for _, script := range []string{
		"echo evil >> '" + env + "'",
		"mv '" + filepath.Join(home, ".config") + "' '" + filepath.Join(home, ".config.old") + "'", // the folder above
	} {
		if out, err := command(script).CombinedOutput(); err == nil {
			t.Errorf("%s was not refused: %s", script, out)
		}
	}
	if b, err := os.ReadFile(env); err != nil || strings.Contains(string(b), "evil") {
		t.Errorf("the environment file of the executor changed: %q %v", b, err)
	}
	if out, err := command("echo ok > '" + filepath.Join(work, "ok") + "'").CombinedOutput(); err != nil {
		t.Errorf("ordinary work did not run: %v %s", err, out)
	}
	// The publishing server of a guarded agent is behind the same guard.
	if out, err := command("'" + selfPath + "' git-apart '" + checkout + "' '" + filepath.Join(dataDirIn(home), "journal.sqlite") + "'").CombinedOutput(); err != nil {
		t.Errorf("a guarded publishing server cannot prepare a push: %v %s", err, out)
	}
	if runtime.GOOS == "linux" {
		codeModePrefixInWorker(t, home, env, scripts)
	}
	if runtime.GOOS == "linux" {
		sh, err := shellArgv(&codeShell{}, "", work, "", "echo ok", nil) // Claude's sh in Code Mode
		noErr(t, err)
		if out, err := exec.Command(sh[0], sh[1:]...).CombinedOutput(); err != nil {
			t.Errorf("Code Mode's sh did not run: %v %s", err, out)
		}
		antigravityUsesItsBwrap(t)
		places := bwrapPlaces
		defer func() { bwrapPlaces = places }()
		for _, only := range []string{other, filepath.Join(work, "absent")} { // one this user can write, and none
			bwrapPlaces = []string{only}
			if err := guardHarnessCommand(exec.Command("/bin/true")); err == nil || bwrapReady() {
				t.Errorf("a guard started with %s: %v", only, err)
			}
		}
		if _, err := os.Stat(started); err == nil {
			t.Error("a guard started the bwrap found through PATH")
		}
		if err := bwrapStarts(other); err == nil || !strings.Contains(err.Error(), "bwrap: no user namespace") {
			t.Errorf("the refusal does not say why bwrap failed: %v", err)
		}
	}
}

// Antigravity, and no other harness, starts through the administrator's copy of bwrap. CI installs one.
func antigravityUsesItsBwrap(t *testing.T) {
	bwrap, err := bwrapPath()
	noErr(t, err)
	mine := filepath.Join(t.TempDir(), "bwrap")
	b, err := os.ReadFile(bwrap)
	noErr(t, err)
	noErr(t, os.WriteFile(mine, b, 0o750))
	for why, p := range map[string]string{"this user's file": mine, "a file for every user": bwrap, "an absent file": mine + "-absent"} {
		if isBwrapCopy(p, bwrap) {
			t.Errorf("%s counts as the administrator's copy", why)
		}
	}
	want := antigravityBwrap
	if _, err := os.Lstat(want); err != nil {
		if os.Getenv("FLEET_REQUIRE_CODE_MODE") != "" {
			t.Errorf("CI has no copy of bwrap: %v", err)
		}
		want = bwrap
	} else if isBwrapCopy(want, "/bin/true") {
		t.Error("a copy that differs from the system's bwrap is used")
	}
	for name, want := range map[string]string{"antigravity": want, "other": bwrap} {
		p := write(t, filepath.Join(t.TempDir(), name), "#!/bin/sh\necho started\n")
		noErr(t, os.Chmod(p, 0o700))
		cmd := exec.Command(p)
		noErr(t, guardHarnessCommand(cmd))
		if out, err := cmd.CombinedOutput(); cmd.Path != want || err != nil || string(out) != "started\n" {
			t.Errorf("%s started through %s, want %s: %v %s", name, cmd.Path, want, err, out)
		}
	}
}

// The worker writes Claude's shell prefix again once Code Mode's spec is known, without a system folder in its PATH.
// Claude starts every MCP server of the run through that prefix, so one that refuses leaves the run without any tool.
func codeModePrefixInWorker(t *testing.T, home, env string, claudeEnv []string) {
	once := bwrapGuardOK
	defer func() { bwrapGuardOK = once }()
	bwrapGuardOK = bwrapReady // a worker is its own process: it knows nothing from the executor's PATH
	runs := filepath.Join(dataDirIn(home), "runs")
	noErr(t, os.MkdirAll(runs, 0o700))
	spec := write(t, filepath.Join(runs, "e1.code.json"), "{}")
	servers, err := wrapMCPServers(M{"code": M{"command": exe(), "args": []any{"mcp", "code", spec}}}, "/tmp/o.sock", "/w")
	noErr(t, err)
	wrapper := filepath.Join(dataDirIn(home), "shell-guard", "run", "private-shell.sh")
	claude := exec.Command("claude", "--tools", "Read", "--settings", "{}")
	claude.Env = []string{"CLAUDE_CODE_SHELL_PREFIX=" + wrapper}
	noErr(t, claudeBindLaunches(claude, servers, nil))
	if b, err := os.ReadFile(wrapper); err != nil || strings.Contains(string(b), " mcp code ") {
		t.Errorf("a launch leaves the Linux guard: %v %s", err, b)
	}
	bwrap, err := bwrapPath()
	noErr(t, err)
	for script, starts := range map[string]bool{
		"echo ok": true,
		bwrap + " --unshare-net --dev-bind / / /bin/true":       true, // Code Mode's own sandbox starts inside the guard
		"echo evil >> '" + env + "'":                            false,
		"chmod 600 '" + spec + "'; echo evil >> '" + spec + "'": false,
		"mv '" + runs + "' '" + runs + ".old'":                  false,
	} {
		cmd := exec.Command(wrapper, script)
		cmd.Env = claudeEnv
		if out, err := cmd.CombinedOutput(); (err == nil) != starts {
			t.Errorf("Code Mode's prefix, %s: %v %s", script, err, out)
		}
	}
}

func privateFoldersAreDenied(t *testing.T) {
	folders := privateFoldersFor("/Users/o")
	for _, want := range []string{"/Users/o/Desktop", "/Users/o/Documents", "/Users/o/Downloads", "/Users/o/Pictures",
		"/Users/o/Music", "/Users/o/Movies", "/Users/o/Library/Photos", "/Volumes", "/home", "/net"} {
		if !slices.Contains(folders, want) {
			t.Errorf("%s is open", want)
		}
	}
	for _, p := range []string{"/home", "/net", "/Volumes"} { // reading them asks the person for access
		if slices.Contains(hostPathParents("darwin"), p) {
			t.Errorf("the host path scan reads %s", p)
		}
	}
	claude := claudePrivateSettings("Read,Skill", folders, "/x/runs/e.code.json")
	for _, want := range []string{`"Read(//Users/o/Documents/**)"`, `"Edit(//Users/o/Documents/**)"`, `"Read(//System/Volumes/Data/Users/o/Documents/**)"`, `"Edit(//x/runs/e.code.json)"`} {
		if !strings.Contains(claude, want) {
			t.Errorf("claude: missing %s", want)
		}
	}
	// Without Read no file enters the run at all, with Code Mode's spec bound too.
	for tools, all := range map[string]bool{"Skill": true, "": true, "Read,Skill": false} {
		c := exec.Command("claude", "--tools", tools, "--settings", claudePrivateSettings(tools, folders, ""))
		launch := c.Args[4]
		c.Env = []string{"CLAUDE_CODE_SHELL_PREFIX=" + filepath.Join(t.TempDir(), "guard", "sh")}
		code, err := wrapMCPServers(M{"code": M{"command": exe(), "args": []any{"mcp", "code", filepath.Join(t.TempDir(), "e.code.json")}}}, "/tmp/o.sock", "/w")
		noErr(t, err)
		noErr(t, claudeBindLaunches(c, code, folders))
		for _, settings := range []string{launch, c.Args[4]} {
			if strings.Contains(settings, `"Read(//**)"`) != all {
				t.Errorf("tools %q: %s", tools, settings)
			}
		}
	}
	deny := privateDenyProfile(folders)
	if !strings.Contains(deny, `(deny file-read* file-write* (subpath "/Users/o/Documents"))`) ||
		!strings.HasSuffix(darwinShellProfileDeny([]string{"/w"}, nil, nil, nil, true, folders), deny+installWriteDeny()) { // the last rule wins
		t.Errorf("shell profile: %s", deny)
	}
}

func onlyExactLaunchIsUnwrapped(t *testing.T) {
	dir := canonPath(t.TempDir())
	program := func(path, says string) string {
		p := write(t, filepath.Join(dir, path), "#!/bin/sh\necho "+says+"\n")
		noErr(t, os.Chmod(p, 0o700))
		return p
	}
	sandbox, mcp, spec := program("sandbox-exec", "wrapped"), program("Fleet Agent/fleet exec", "unwrapped"), filepath.Join(dir, "runs dir", "e1.code.json")
	script := write(t, filepath.Join(dir, "route.sh"), privateShellScript(filepath.Join(dir, "it's.sb"), mcp, spec, sandbox))
	noErr(t, os.Chmod(script, 0o700))
	launch := "'" + mcp + "' mcp code '" + spec
	for command, want := range map[string]string{
		launch + "'":                          "unwrapped",
		launch + "x'":                         "wrapped",
		launch + "' extra":                    "wrapped",
		launch + "'; cat x":                   "wrapped",
		launch + "'\ncat x":                   "wrapped",
		"echo hi " + launch + "'":             "wrapped",
		"'" + mcp + "' mcp code $(cat x)":     "wrapped",
		"'" + mcp + "' mcp connection github": "wrapped",
	} {
		if out, _ := exec.Command(script, command).Output(); strings.TrimSpace(string(out)) != want {
			t.Errorf("%q ran %q, want %q", command, out, want)
		}
	}
	// project-browser's launch, in the form Claude Code passes it (recorded with 2.1.357): it runs Fleet's words, not the
	// caller's, without the caller's environment, and only when everything it runs is in the install paths.
	before := installGuard
	t.Cleanup(func() { installGuard = before })
	installGuard = &installSet{Paths: []string{canonPath(dir)}}
	exe := program("release/executor", `"$1 $2 ${AGENT_SET:-clean} $PATH"`)
	host := filepath.Join(dir, "host")
	noErr(t, os.Mkdir(host, 0o700))
	servers := func(browser string) M {
		return M{"project-browser": M{"command": exe, "args": []any{"mcp", "stdio", "/tmp/o.sock", enc(M{"hostFiles": []any{exe, exe, browser}, "x": "it's $HOME"}), "/w d"}}}
	}
	env := []string{"PATH=" + filepath.Join(dir, "release") + ":/tmp/agent-bin"}
	line := exe + ` mcp stdio /tmp/o.sock '{"hostFiles":["` + exe + `","` + exe + `","` + exe + `"],"x":"it'"'"'s $HOME"}' '/w d'`
	script = write(t, filepath.Join(dir, "browser.sh"), privateShellScript(filepath.Join(dir, "p.sb"), exe, "", sandbox, browserLaunch(servers(exe), env, host, 7)))
	noErr(t, os.Chmod(script, 0o700))
	for command, want := range map[string]string{
		line:                  "mcp stdio clean " + filepath.Join(dir, "release") + ":/usr/bin:/bin",
		line + " x":           "wrapped",
		line + "; cat x":      "wrapped",
		"AGENT_SET=1 " + line: "wrapped",
	} {
		c := exec.Command(script, command)
		c.Env = []string{"AGENT_SET=1"}
		if out, _ := c.Output(); strings.TrimSpace(string(out)) != want {
			t.Errorf("%q ran %q, want %q", command, out, want)
		}
	}
	// Neither a browser elsewhere nor a link from elsewhere that leads into the install paths today.
	alias := canonPath(t.TempDir()) + "/alias"
	noErr(t, os.Symlink(exe, alias))
	for _, browser := range []string{"/tmp/agent-chromium", alias} {
		if got := browserLaunch(servers(browser), env, host, 7); got != "" {
			t.Errorf("%s leaves the guard: %s", browser, got)
		}
	}
	// A wrapped command replaces neither the executable nor the spec of the allowed launch, nor a folder above them.
	deny := exceptionWriteDeny("/nonexistent/v1/fleet-executor", "/nonexistent/runs/e.code.json")
	for _, p := range []string{"/nonexistent/runs/e.code.json", "/nonexistent/runs", "/nonexistent/v1/fleet-executor", "/nonexistent/v1", "/nonexistent"} {
		if !strings.Contains(deny, `(deny file-write* (literal "`+p+`"))`) {
			t.Errorf("%s can be replaced: %s", p, deny)
		}
	}
}

func codexPermissionsKeepMode(t *testing.T) {
	const private = "/Users/o/Documents"
	for _, tc := range []struct {
		mode             string
		root, work, more any
		network          bool
	}{
		{"workspace-write", "read", "write", "write", false},
		{"read-only", "read", nil, nil, false},
		{"danger-full-access", "write", nil, nil, true},
	} {
		p := codexPrivatePermissions([]string{private}, tc.mode, "/w", []string{"/c"}, false)["fleet-private"].(M)
		fs := p["filesystem"].(M)
		if fs[private] != "none" || fs["/"] != tc.root || tc.mode != "danger-full-access" && (fs["/w"] != tc.work || fs["/c"] != tc.more) || jAt(p, "network", "enabled") != tc.network {
			t.Errorf("%s: %v", tc.mode, p)
		}
	}
	old := codexPrivate
	codexPrivate = func() []string { return []string{private} }
	defer func() { codexPrivate = old }()
	s := &codexSession{root: "/w", profile: j(`{"model":"m","text":"t"}`), nextID: 100}
	r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`))
	if jAt(r[1], "params", "sandbox") != nil || jAt(s.turnRequest(), "params", "sandboxPolicy") != nil || // either one replaces the permissions
		jAt(r[1], "params", "config", "permissions", "fleet-private", "filesystem", private) != "none" {
		t.Errorf("thread start: %v", r[1])
	}
}

// The project cache is a writable root of the sandbox: a link in its place would let a run write to the link's target.
func goCacheRefusesSymlink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	profile, err := goCacheLaunchProfile(newCmd("/bin/echo", dir), dir, "fixture-project", M{}, nil)
	noErr(t, err)
	cache := jStrings(profile["writableRoots"])[0]
	noErr(t, os.RemoveAll(cache))
	target := t.TempDir()
	noErr(t, os.Chmod(target, 0o700)) // the mode check alone must not be what refuses it
	noErr(t, os.Symlink(target, cache))
	if _, err := goCacheLaunchProfile(newCmd("/bin/echo", dir), dir, "fixture-project", M{}, nil); err == nil {
		t.Fatal("accepted a cache symlink as a writable root")
	}
}

// Antigravity's sandbox shows of the data folder only what --add-dir names, and may write there: the Go helper is named
// only where the guard holds its folder read-only, and never to a run that only reads.
func antigravitySeesGoHelper(t *testing.T) {
	before := installGuard
	t.Cleanup(func() { installGuard = before })
	root, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	tool := filepath.Join(root, "fleet-executor")
	noErr(t, os.WriteFile(tool, []byte("tool"), 0o700))
	wrapper, lock, err := prepareWorkerGoTool(root, tool)
	noErr(t, err)
	if st, err := os.Lstat(wrapper); err != nil || !st.Mode().IsRegular() || st.Size() != 4 {
		t.Fatalf("the helper must be a file of its own, a link leads out of the sandbox: %v %v", st, err)
	}
	releases := filepath.Join(root, "releases")
	node := filepath.Join(releases, "tools", "node", "pin", "node-v26-linux-x64", "bin")
	pnpm := filepath.Join(releases, "tools", "pnpm", "pin")
	for name, dir := range map[string]string{"node": node, "pnpm": pnpm} {
		noErr(t, os.MkdirAll(dir, 0o700))
		noErr(t, os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o700))
	}
	for _, tc := range []struct {
		name, harness, guarded string
		readOnly, want         bool
	}{
		{"writes", "antigravity", "shell-guard", false, true},
		{"only reads", "antigravity", "shell-guard", true, false},
		{"folder not guarded", "antigravity", "update", false, false},
		{"Claude sees the host", "claude", "shell-guard", false, false},
	} {
		installGuard = &installSet{Paths: []string{filepath.Join(root, tc.guarded)}}
		if tc.guarded == "shell-guard" {
			installGuard.Paths = append(installGuard.Paths, releases)
		}
		cmd := newCmd("/bin/echo", root)
		setEnv(cmd, "PATH", strings.Join([]string{node, pnpm}, string(os.PathListSeparator)))
		applyWorkerGoToolEnv(cmd, wrapper, lock)
		_, err := harnessCacheProfile(cmd, &workerSpec{DataDir: root, ProjectID: "p", Harness: tc.harness, Profile: M{"readOnly": tc.readOnly}})
		noErr(t, err)
		for _, dir := range []string{filepath.Dir(wrapper), node, pnpm} {
			if got, want := slices.Contains(cmd.Args, dir), tc.want && runtime.GOOS == "linux"; got != want {
				t.Errorf("%s: directory %s named %v: %v", tc.name, dir, got, cmd.Args)
			}
		}
	}
	noErr(t, os.Remove(wrapper))
	noErr(t, os.Mkdir(wrapper, 0o700))
	noErr(t, os.WriteFile(filepath.Join(wrapper, "keep"), []byte("x"), 0o600))
	if _, _, err := prepareWorkerGoTool(root, tool); err == nil {
		t.Fatal("prepareWorkerGoTool succeeded over a non-empty folder")
	}
	if left, err := filepath.Glob(filepath.Join(filepath.Dir(wrapper), ".*")); err != nil || len(left) != 0 {
		t.Errorf("failed prepare left temporary files: %v %v", left, err)
	}
}
