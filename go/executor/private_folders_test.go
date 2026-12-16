package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestPrivateFoldersCoverOwnerFolders(t *testing.T) {
	got := privateFoldersFor("/Users/o")
	for _, want := range []string{"/Users/o/Desktop", "/Users/o/Documents", "/Users/o/Downloads", "/Users/o/Pictures",
		"/Users/o/Music", "/Users/o/Movies", "/Users/o/Library/Photos", "/Volumes", "/home", "/net"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %s in %q", want, got)
		}
	}
}

func TestGitignoreEscapeEveryMetacharacter(t *testing.T) {
	for in, want := range map[string]string{
		`/Users/a[b]`: `/Users/a\[b\]`, `/Users/a*`: `/Users/a\*`, `/Users/a?`: `/Users/a\?`, `/Users/a\b`: `/Users/a\\b`,
		`/Users/a!b`: `/Users/a\!b`, `/Users/a#b`: `/Users/a\#b`, `/Users/plain`: `/Users/plain`,
		` /Users/x `: `\ /Users/x\ `, `/Users/a b`: `/Users/a b`, `/Users/[*?\!#]`: `/Users/\[\*\?\\\!\#\]`,
	} {
		if got := gitignoreEscape(in); got != want {
			t.Errorf("gitignoreEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClaudePrivateSettingsDenyReadAndEdit(t *testing.T) {
	var s struct {
		Permissions struct{ Deny []string } `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(claudePrivateSettings(privateFoldersFor("/Users/o[1]#"), "/x/runs/e 1.code.json")), &s); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`Read(//Users/o\[1\]\#/Documents/**)`, `Edit(//Users/o\[1\]\#/Desktop/**)`, `Read(//Volumes/**)`,
		`Read(//Users/o\[1\]\#/Documents)`,                                                 // the folder itself, not only what is in it
		`Read(//[uU][sS][eE][rR][sS]/[oO]\[1\]\#/[dD][oO][cC][uU][mM][eE][nN][tT][sS]/**)`, // any case
		`Read(//System/Volumes/Data/Users/o\[1\]\#/Documents/**)`,                          // the firmlink path
		`Edit(//[sS][yY][sS][tT][eE][mM]/[vV][oO][lL][uU][mM][eE][sS]/[dD][aA][tT][aA]/[uU][sS][eE][rR][sS]/[oO]\[1\]\#/[mM][oO][vV][iI][eE][sS])`,
		`Edit(//x/runs/e 1.code.json)`, // the Code Mode spec stays unwritable
	} {
		if !slices.Contains(s.Permissions.Deny, want) {
			t.Errorf("missing %s", want)
		}
	}
	if slices.Contains(s.Permissions.Deny, "Read(//System/Volumes/Data/Volumes/**)") {
		t.Error("/Volumes has no firmlink form")
	}
	if got := gitignoreAnyCase(" a1#"); got != `\ [aA]1\#` {
		t.Errorf("gitignoreAnyCase = %q", got)
	}
}

func TestPrivateDenyReachesEverySandboxProfile(t *testing.T) {
	folders := []string{"/Users/o/Documents", `/Users/o/a"b`}
	deny := privateDenyProfile(folders)
	if !strings.Contains(deny, `(deny file-read* file-write* (subpath "/Users/o/Documents"))`) || !strings.Contains(deny, `a\"b`) {
		t.Errorf("deny profile %q", deny)
	}
	sh := darwinShellProfileDeny([]string{"/w"}, nil, nil, nil, true, folders)
	if !strings.HasSuffix(sh, deny+installWriteDeny()) { // last rule wins: nothing allows the folders or install paths after the deny
		t.Errorf("shell profile does not end with the deny: %q", sh)
	}
	if got := darwinShellProfileDeny(nil, nil, nil, nil, false, nil); strings.Contains(got, "deny file-read* file-write*") {
		t.Errorf("no folders, still a deny: %q", got)
	}
}

func TestWorkerRulesForbidHomeWideSearchForEveryHarness(t *testing.T) {
	for _, h := range []string{"claude", "codex", "antigravity"} {
		runtime, _ := prepareInstructions(h, M{"agentConfig": M{"instructions": "base"}}, "", attemptContext{}, nil)
		text := profileInstructions(runtime["agentConfig"])
		for _, want := range []string{"find /", "find ~", "directly", "missing"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s instructions lack %q", h, want)
			}
		}
	}
}

// Requirement: the Claude shell prefix parses, and only this run's Code Mode launch (its exact spec) runs outside the
// sandbox; any other spec path, chained command or other server runs inside it.
func TestPrivateShellScriptParsesAndRoutesCommands(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "it's.sb")
	spec := filepath.Join(dir, "runs dir", "e1.code.json")
	for _, executor := range []string{"/bin/fleet-exec", "/Users/o/Fleet Agent/bin/fleet exec", `/odd/$x"y`} {
		for _, sp := range []string{spec, "", `/a/it's "x".json`} {
			script := filepath.Join(dir, "shell.sh")
			text := privateShellScript(profile, executor, sp, "/usr/bin/sandbox-exec")
			if err := os.WriteFile(script, []byte(text), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, sh := range [][]string{{"/bin/sh", "-n"}, {"/bin/bash", "--posix", "-n"}} {
				if out, err := exec.Command(sh[0], append(sh[1:], script)...).CombinedOutput(); err != nil {
					t.Errorf("%v rejects the script for %q %q: %v %s\n%s", sh, executor, sp, err, out, text)
				}
			}
			if !strings.Contains(text, "-f '"+filepath.Join(dir, `it'\''s.sb`)+"'") {
				t.Errorf("script lacks the profile:\n%s", text)
			}
			if sp == "" && strings.Contains(text, "mcp code") {
				t.Errorf("no spec, still an exception:\n%s", text)
			}
		}
	}
	// Run the real script with a sandbox-exec stand-in that prints a marker instead of running the command.
	fake := filepath.Join(dir, "sandbox-exec")
	os.WriteFile(fake, []byte("#!/bin/sh\necho wrapped\n"), 0o700)
	bin := filepath.Join(dir, "Fleet Agent")
	os.MkdirAll(bin, 0o755)
	mcp := filepath.Join(bin, "fleet exec")
	os.WriteFile(mcp, []byte("#!/bin/sh\necho unwrapped\n"), 0o700)
	script := filepath.Join(dir, "route.sh")
	os.WriteFile(script, []byte(privateShellScript(profile, mcp, spec, fake)), 0o700)
	other := filepath.Join(dir, "home", "Documents", "s.txt")
	esc := func(v string) string { return strings.ReplaceAll(v, " ", `\ `) }
	for command, want := range map[string]string{
		"'" + mcp + "' mcp code '" + spec + "'":         "unwrapped",
		"\"" + mcp + "\" mcp code \"" + spec + "\"":     "unwrapped",
		esc(mcp) + " mcp code " + esc(spec):             "unwrapped",
		"'" + mcp + "' mcp code '" + other + "'":        "wrapped", // any other spec runs sandboxed
		"'" + mcp + "' mcp code " + other:               "wrapped",
		"'" + mcp + "' mcp code '" + spec + "x'":        "wrapped",
		"'" + mcp + "' mcp code '" + spec + "' extra":   "wrapped",
		"'" + mcp + "' mcp code '" + spec + "'; cat x":  "wrapped",
		"'" + mcp + "' mcp code '" + spec + "'\ncat x":  "wrapped",
		"'" + mcp + "' mcp code $(cat x)":               "wrapped",
		"'" + mcp + "' mcp connection github":           "wrapped",
		"echo hi '" + mcp + "' mcp code '" + spec + "'": "wrapped",
		" '" + mcp + "' mcp code '" + spec + "'":        "wrapped",
		"ls":                                            "wrapped",
	} {
		out, _ := exec.Command(script, command).Output()
		if strings.TrimSpace(string(out)) != want {
			t.Errorf("%q routed %q, want %q", command, out, want)
		}
	}
	os.WriteFile(script, []byte(privateShellScript(profile, mcp, "", fake)), 0o700)
	if out, _ := exec.Command(script, "'"+mcp+"' mcp code '"+spec+"'").Output(); strings.TrimSpace(string(out)) != "wrapped" {
		t.Errorf("without a spec the launch ran outside: %q", out)
	}
}

func TestExceptionWriteDenyNamesExecutableSpecAndEveryParent(t *testing.T) {
	got := exceptionWriteDeny("/nonexistent-rel/releases/v1/fleet-executor", "/nonexistent-fleet/runs/e.code.json")
	for _, p := range []string{"/nonexistent-fleet/runs/e.code.json", "/nonexistent-fleet/runs", "/nonexistent-fleet", "/",
		"/nonexistent-rel/releases/v1/fleet-executor", "/nonexistent-rel/releases/v1", "/nonexistent-rel/releases", "/nonexistent-rel"} {
		if !strings.Contains(got, `(deny file-write* (literal "`+p+`"))`) {
			t.Errorf("missing %s in %s", p, got)
		}
	}
	if exceptionWriteDeny("/x/fleet-executor", "") != "" {
		t.Error("a deny without a spec, where there is no exception")
	}
	// A link on the way is named both as written and resolved.
	dir := t.TempDir()
	real := filepath.Join(dir, "releases", "v1")
	os.MkdirAll(real, 0o755)
	os.WriteFile(filepath.Join(real, "fleet-executor"), nil, 0o755)
	os.Symlink(real, filepath.Join(dir, "current"))
	got = exceptionWriteDeny(filepath.Join(dir, "current", "fleet-executor"), filepath.Join(dir, "s.json"))
	resolved, _ := filepath.EvalSymlinks(filepath.Join(real, "fleet-executor"))
	for _, p := range []string{filepath.Join(dir, "current"), filepath.Join(dir, "current", "fleet-executor"), resolved, filepath.Dir(resolved)} {
		if !strings.Contains(got, `(literal "`+p+`")`) {
			t.Errorf("missing %s", p)
		}
	}
}

func TestCodexPrivateFoldersReplaceLegacySelectors(t *testing.T) {
	old := codexPrivate
	codexPrivate = func() []string { return []string{"/Users/o/Documents"} }
	defer func() { codexPrivate = old }()
	for name, profile := range map[string]string{
		"write":    `{"model":"m","text":"t"}`,
		"roots":    `{"model":"m","writableRoots":["/c"],"text":"t"}`,
		"readonly": `{"model":"m","readOnly":true,"text":"t"}`,
		"full":     `{"model":"m","agentConfig":{"settings":{"sandbox":false}},"text":"t"}`,
	} {
		s := &codexSession{root: "/w", profile: j(profile), nextID: 100}
		r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`))
		if jAt(r[1], "params", "sandbox") != nil {
			t.Errorf("%s: thread start still sends the sandbox selector", name)
		}
		if jAt(r[1], "params", "config", "sandbox_mode") == nil || jAt(r[1], "params", "config", "default_permissions") != "fleet-private" ||
			jAt(r[1], "params", "config", "permissions", "fleet-private", "filesystem", "/Users/o/Documents") != "none" {
			t.Errorf("%s: thread config lacks mode or profile: %v", name, r[1])
		}
		if jAt(s.turnRequest(), "params", "sandboxPolicy") != nil {
			t.Errorf("%s: turn still sends sandboxPolicy", name)
		}
	}
}

func TestHostPathsUnderListsHomesAndVisibleChildren(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"home/u/proj", "home/u/.cache", "home/u/Documents", "home/v"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := filepath.Join(root, "home")
	got := hostPathsUnder([]string{h, filepath.Join(root, "missing")}, []string{filepath.Join(h, "u", "Documents")})
	want := []string{"/", filepath.Join(h, "u"), filepath.Join(h, "u", ".cache"), filepath.Join(h, "u", "proj"), filepath.Join(h, "v")}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestCodexPrivatePermissionsKeepModeGrants(t *testing.T) {
	folders := []string{"/Users/o/Documents"}
	table := func(mode string, writable []string, network bool) (M, M) {
		p := codexPrivatePermissions(folders, mode, "/w", writable, network)["fleet-private"].(M)
		return p["filesystem"].(M), p["network"].(M)
	}
	fs, net := table("workspace-write", []string{"/c"}, true)
	if fs["/"] != "read" || fs["/w"] != "write" || fs["/c"] != "write" || fs["/Users/o/Documents"] != "none" || net["enabled"] != true {
		t.Errorf("workspace-write: %v %v", fs, net)
	}
	if fs, net = table("workspace-write", nil, false); net["enabled"] != false || fs["/w"] != "write" {
		t.Errorf("workspace-write without network: %v %v", fs, net)
	}
	fs, net = table("read-only", []string{"/c"}, false)
	if fs["/"] != "read" || fs["/w"] != nil || fs["/c"] != nil || fs["/Users/o/Documents"] != "none" || net["enabled"] != false {
		t.Errorf("read-only: %v %v", fs, net)
	}
	fs, net = table("danger-full-access", nil, false)
	if fs["/"] != "write" || fs["/Users/o/Documents"] != "none" || net["enabled"] != true {
		t.Errorf("full access: %v %v", fs, net)
	}
}

func TestHostPathsUnderMarksUnreadableAsUnobserved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	root := t.TempDir()
	parent, home := filepath.Join(root, "Users"), filepath.Join(root, "home", "u")
	for _, d := range []string{parent, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.Chmod(parent, 0)
	os.Chmod(home, 0)
	defer os.Chmod(parent, 0o755)
	defer os.Chmod(home, 0o755)
	got := hostPathsUnder([]string{filepath.Join(root, "home"), parent}, nil)
	want := []string{"/", home, home + "/*", parent + "/*"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// legacyCodexSelectors pins the platform without private folders (Linux, Windows), where Codex gets the legacy sandbox
// selector and turn policy; macOS replaces both with the private-folder profile (TestCodexPrivateFoldersReplaceLegacySelectors).
func legacyCodexSelectors(t *testing.T) {
	old := codexPrivate
	codexPrivate = func() []string { return nil }
	t.Cleanup(func() { codexPrivate = old })
}

// Requirement: Claude's launch binds the prefix to the run's spec, makes the spec read-only, and a later launch of the
// same run can still rewrite it.
// Requirement: Claude's launch binds the prefix to the run's executable and spec, makes the spec read-only and keeps
// both unwritable, and a later launch of the same run can still rewrite the spec. Stand-in folders, any platform.
func TestClaudePrivateCodeSpecBindsLaunch(t *testing.T) {
	if runtime.GOOS == "linux" && !bwrapGuardOK() {
		t.Skip("without bwrap the Linux prefix only refuses; see TestLinuxGuardRefusesAtEveryShellLaunch")
	}
	dir := t.TempDir()
	spec := filepath.Join(dir, "runs", "e1.code.json")
	if err := writeCodeSpec(spec, "{}"); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "releases", "v1", "fleet-executor")
	servers := M{"code": M{"command": exe, "args": []any{"mcp", "code", spec}}}
	folders := privateFoldersFor(filepath.Join(dir, "home"))
	wrapper, err := writePrivateShell(dir, exe, "", folders)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("claude", "--settings", claudePrivateSettings(folders))
	c.Env = []string{"CLAUDE_CODE_SHELL_PREFIX=" + wrapper}
	if err := claudeBindCodeSpec(c, servers, folders); err != nil {
		t.Fatal(err)
	}
	text, _ := os.ReadFile(wrapper)
	profile, _ := os.ReadFile(filepath.Join(dir, "private-folders.sb"))
	for _, want := range []string{"'" + exe + " mcp code " + spec + "'"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("prefix lacks %s:\n%s", want, text)
		}
	}
	for _, p := range []string{spec, exe, filepath.Dir(exe), filepath.Dir(spec)} {
		if !strings.Contains(string(profile), `(deny file-write* (literal "`+p+`"))`) {
			t.Errorf("profile leaves %s writable", p)
		}
	}
	if !strings.Contains(c.Args[2], `Edit(//`+strings.TrimPrefix(exe, "/")+`)`) || !strings.Contains(c.Args[2], "e1.code.json") {
		t.Errorf("Edit rules do not protect the executable and spec: %s", c.Args[2])
	}
	if st, err := os.Stat(spec); err != nil || st.Mode().Perm() != 0o400 {
		t.Errorf("spec mode %v %v", st.Mode(), err)
	}
	if err := writeCodeSpec(spec, "{}"); err != nil {
		t.Errorf("a later launch could not rewrite the read-only spec: %v", err)
	}
	// No shell prefix (a host with no shell guard): nothing is bound.
	c = exec.Command("claude")
	if err := claudeBindCodeSpec(c, servers, nil); err != nil || len(c.Args) != 1 {
		t.Errorf("bound without folders: %v %q", err, c.Args)
	}
}
