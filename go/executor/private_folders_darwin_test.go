//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// These tests run the real launch surfaces on macOS against a stand-in home (FLEET_USER_HOME in a temporary folder), so
// they never touch the owner's folders: a read of a private folder must fail with EPERM, other work must still run.

func privateFixture(t *testing.T) (home, secret, work string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, work = filepath.Join(base, "home"), filepath.Join(base, "work")
	for _, d := range []string{filepath.Join(home, "Documents"), work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret = filepath.Join(home, "Documents", "secret.txt")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_USER_HOME", home)
	return home, secret, work
}

func runDenied(t *testing.T, surface string, argv []string, dir string) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	out, _ := cmd.CombinedOutput()
	text := string(out)
	for _, line := range strings.Split(text, "\n") {
		if line == "secret" || line == "secret.txt" {
			t.Errorf("%s: read or listed the private folder: %s", surface, text)
		}
	}
	if strings.Count(text, "Operation not permitted") < 2 {
		t.Errorf("%s: want EPERM on the private folder, got %s", surface, text)
	}
	if !strings.Contains(text, "work-ok") {
		t.Errorf("%s: ordinary work did not run: %s", surface, text)
	}
}

// Requirement: Claude's native Bash runs through the shell prefix, under one sandbox-exec that refuses the folders.
func TestPrivateShellPrefixDeniesFoldersOnMac(t *testing.T) {
	_, secret, work := privateFixture(t)
	dir := t.TempDir()
	script, err := writePrivateShell(dir, "/nonexistent/fleet-executor", "", privateFolders())
	if err != nil {
		t.Fatal(err)
	}
	runDenied(t, "claude Bash", []string{script, "cat '" + secret + "'; ls '" + filepath.Dir(secret) + "'; touch x && echo work-ok"}, work)
}

// Requirement: Claude's Code Mode sh (no shell sandbox) and Codex's sandboxed sh both refuse the folders.
func TestCodeModeShellDeniesFoldersOnMac(t *testing.T) {
	_, secret, work := privateFixture(t)
	command := "cat '" + secret + "'; ls '" + filepath.Dir(secret) + "'; echo work-ok"
	for name, policy := range map[string]*codeShell{
		"claude sh": {Sandbox: false},
		"codex sh":  {Sandbox: true, Read: []string{"/"}, Write: []string{work}},
	} {
		argv, err := shellArgv(policy, "/usr/bin/sandbox-exec", work, t.TempDir(), command, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Count(strings.Join(argv, "\x00"), "sandbox-exec") != 1 {
			t.Errorf("%s: want exactly one sandbox-exec, got %q", name, argv)
		}
		runDenied(t, name, argv, work)
	}
}

// tomlValue renders a permission profile value as an inline TOML value for `codex -c`.
func tomlValue(v any) string {
	switch x := v.(type) {
	case M:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%q=%s", k, tomlValue(x[k])))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case string:
		return fmt.Sprintf("%q", x)
	case bool:
		return fmt.Sprint(x)
	}
	panic(fmt.Sprintf("tomlValue %T", v))
}

// Requirement: the permission profile Fleet gives a Codex thread is the one Codex enforces: the private folders refused,
// the mode's grants kept. It runs the installed Codex's own seatbelt with the same config keys the app-server receives.
func TestCodexPrivateProfileEnforcedOnMac(t *testing.T) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex is not installed")
	}
	_, secret, work := privateFixture(t)
	for _, tc := range []struct {
		mode      string
		writeWork bool
	}{{"workspace-write", true}, {"read-only", false}, {"danger-full-access", true}} {
		perms := codexPrivatePermissions(privateFolders(), tc.mode, work, nil, false)
		argv := []string{codex, "sandbox", "-c", `sandbox_mode="` + tc.mode + `"`, "-c", `default_permissions="fleet-private"`,
			"-c", "permissions=" + tomlValue(perms), "--", "/bin/sh", "-c",
			"cat '" + secret + "'; touch x && echo wrote; echo work-ok"}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "CODEX_HOME="+t.TempDir())
		out, _ := cmd.CombinedOutput()
		text := string(out)
		if strings.Contains(text, "secret\n") || !strings.Contains(text, "Operation not permitted") || !strings.Contains(text, "work-ok") {
			t.Errorf("%s: want EPERM on the private folder and the command to run: %s", tc.mode, text)
		}
		if strings.Contains(text, "wrote") != tc.writeWork {
			t.Errorf("%s: write to the working directory = %v, want %v: %s", tc.mode, !tc.writeWork, tc.writeWork, text)
		}
		os.Remove(filepath.Join(work, "x"))
	}
}

// Requirement: the Code Mode runtime profile refuses the folders even where Node's own permission model would allow the
// read (here Node runs without --permission, so only the sandbox stands between it and the folder).
func TestCodeRuntimeProfileDeniesFoldersOnMac(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if r, err := filepath.EvalSymlinks(node); err == nil {
		node = r
	}
	_, secret, work := privateFixture(t)
	js := `const fs=require("fs");for(const p of [process.argv[1],require("path").dirname(process.argv[1])]){try{fs.statSync(p).isDirectory()?fs.readdirSync(p):fs.readFileSync(p);console.log("secret")}catch(e){console.log(e.code==="EPERM"?"Operation not permitted":e.code)}}console.log("work-ok")`
	runDenied(t, "code runtime", []string{"/usr/bin/sandbox-exec", "-p", codeProfile(node), node, "-e", js, secret}, work)
}

// Requirement: with Code Mode, the shell prefix lets only this run's spec through, and no command can rewrite, move or
// replace that spec, so the exception never starts a server the agent configured.
func TestPrivateShellPrefixBindsCodeSpecOnMac(t *testing.T) {
	_, secret, work := privateFixture(t)
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	os.MkdirAll(runs, 0o700)
	spec := filepath.Join(runs, "e1.code.json")
	os.WriteFile(spec, []byte("{}"), 0o600)
	releases := filepath.Join(dir, "releases")
	os.MkdirAll(filepath.Join(releases, "v1"), 0o755)
	os.Symlink(filepath.Join(releases, "v1"), filepath.Join(releases, "current"))
	exe := filepath.Join(releases, "v1", "fleet-executor") // a stand-in that prints the file its spec argument names
	os.WriteFile(exe, []byte("#!/bin/sh\ncat \"$3\"\n"), 0o700)
	script, err := writePrivateShell(dir, exe, spec, privateFolders())
	if err != nil {
		t.Fatal(err)
	}
	run := func(command string) string {
		c := exec.Command(script, command)
		c.Dir = work
		out, _ := c.CombinedOutput()
		return string(out)
	}
	if out := run("'" + exe + "' mcp code '" + secret + "'"); strings.Contains(out, "secret\n") || !strings.Contains(out, "Operation not permitted") {
		t.Errorf("another spec path ran outside the sandbox: %s", out)
	}
	if out := run("'" + exe + "' mcp code '" + spec + "'"); strings.TrimSpace(out) != "{}" {
		t.Errorf("the run's own launch did not run: %s", out)
	}
	for _, attack := range []string{
		// The executable, its release folder, the releases root and the link to it.
		"printf '#!/bin/sh\\ncat /etc/hosts\\n' > '" + exe + "'", "rm -f '" + exe + "'", "mv '" + exe + "' '" + exe + ".old'",
		"cp /bin/sh '" + exe + "'", "mv '" + filepath.Join(releases, "v1") + "' '" + filepath.Join(releases, "v0") + "'",
		"mv '" + releases + "' '" + releases + ".old'", "rm -rf '" + filepath.Join(releases, "v1") + "'",
		"echo '{\"x\":1}' > '" + spec + "'", "rm -f '" + spec + "'", "mv '" + spec + "' '" + spec + ".old'",
		"mv '" + runs + "' '" + runs + ".old'", "ln -sf /etc/hosts '" + spec + "'",
	} {
		if out := run(attack + " && echo changed"); strings.Contains(out, "changed") || !strings.Contains(out, "Operation not permitted") {
			t.Errorf("%s: the spec could be changed: %s", attack, out)
		}
	}
	// A mode change is not a write: the content stays as Fleet wrote it.
	if out := run("chmod 600 '" + spec + "' && echo x >> '" + spec + "' && echo changed"); strings.Contains(out, "changed") {
		t.Errorf("the spec could be changed after chmod: %s", out)
	}
	if b, _ := os.ReadFile(exe); !strings.Contains(string(b), `cat "$3"`) {
		t.Errorf("executable replaced: %s", b)
	}
	if b, _ := os.ReadFile(spec); string(b) != "{}" {
		t.Errorf("spec changed: %s", b)
	}
	if out := run("touch '" + filepath.Join(runs, "other") + "' && echo ok"); !strings.Contains(out, "ok") {
		t.Errorf("a sibling of the spec became unwritable: %s", out)
	}
}
