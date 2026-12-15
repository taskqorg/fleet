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

// installFixture is a stand-in home with the trusted install paths of a host: a release, the `current` link, the unit
// files, the executor env and the update state.
func installFixture(t *testing.T) (home, work string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, work = filepath.Join(base, "home"), filepath.Join(base, "work")
	for _, d := range []string{"releases/v1", ".config/fleet", ".config/systemd/user", "Library/LaunchAgents",
		filepath.Join(strings.TrimPrefix(dataDirIn(home), home+"/"), "update"), "../work"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"releases/v1/fleet-executor", ".config/fleet/executor.env", ".config/systemd/user/fleet-executor.service",
		"Library/LaunchAgents/com.ufobe.fleet-executor.plist"} {
		if runtime.GOOS != "darwin" && strings.HasPrefix(f, "Library") {
			continue
		}
		if err := os.WriteFile(filepath.Join(home, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Symlink("v1", filepath.Join(home, "releases", "current"))
	t.Setenv("FLEET_USER_HOME", home)
	t.Setenv("FLEET_DATA_DIR", "")
	return home, work
}

func TestInstallPathsNameEveryTrustedPath(t *testing.T) {
	home, _ := installFixture(t)
	got := installPaths()
	unit := ".config/systemd/user"
	if runtime.GOOS == "darwin" {
		unit = "Library/LaunchAgents"
	}
	for _, want := range []string{"releases", unit, ".config/fleet",
		strings.TrimPrefix(dataDirIn(home), home+"/") + "/update"} {
		if !slices.Contains(got, filepath.Join(home, want)) {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	rules := strings.Join(claudeInstallRules(), "\n")
	if !strings.Contains(rules, "Edit(//"+strings.TrimPrefix(filepath.Join(home, "releases"), "/")+"/**)") {
		t.Errorf("no Edit rule over the release root: %s", rules)
	}
	deny := installWriteDeny()
	for _, want := range []string{`(deny file-write* (subpath "` + filepath.Join(home, "releases") + `"))`,
		`(deny file-write* (literal "` + home + `"))`} { // the folder above: renaming it moves the install away
		if !strings.Contains(deny, want) {
			t.Errorf("sandbox-exec deny lacks %s", want)
		}
	}
	perms := codexPrivatePermissions(nil, "danger-full-access", "/w", nil, false)["fleet-private"].(M)["filesystem"].(M)
	if perms[filepath.Join(home, "releases")] != "read" || perms["/"] != "write" {
		t.Errorf("codex profile: %v", perms)
	}
}

// Requirement: a shell in the agent sandbox cannot create a release, repoint `current`, edit a unit or the env file, or
// write the update state (EPERM on macOS, EROFS on Linux); the updater, outside every sandbox, still can.
func TestSandboxedShellCannotWriteInstallPaths(t *testing.T) {
	if runtime.GOOS == "linux" && !bwrapGuardOK() {
		t.Skip("no bwrap")
	}
	home, work := installFixture(t)
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
	q := func(p string) string { return "'" + p + "'" } // the macOS data folder has a space
	update := filepath.Join(dataDirIn(home), "update", "update.json")
	attempts := map[string]string{
		"create a release":  "mkdir " + q(filepath.Join(home, "releases", "v2")),
		"repoint current":   "ln -sfn v2 " + q(filepath.Join(home, "releases", "current")),
		"move a release":    "mv " + q(filepath.Join(home, "releases", "v1")) + " " + q(filepath.Join(home, "releases", "v0")),
		"move the home dir": "mv " + q(filepath.Join(home, ".config")) + " " + q(filepath.Join(home, ".config.old")),
		"append to env":     "echo evil >> " + q(filepath.Join(home, ".config", "fleet", "executor.env")),
		"create an env":     "echo evil > " + q(filepath.Join(home, ".config", "fleet", "new.env")),
		"write update.json": "echo evil > " + q(update),
		"write the guard":   "echo evil > " + q(filepath.Join(dataDirIn(home), "shell-guard", "private-shell.sh")),
	}
	if runtime.GOOS != "darwin" {
		attempts["edit the unit"] = "echo evil > " + q(filepath.Join(home, ".config", "systemd", "user", "fleet-executor.service"))
	}
	if runtime.GOOS == "darwin" {
		attempts["edit the plist"] = "echo evil > " + q(filepath.Join(home, "Library", "LaunchAgents", "com.ufobe.fleet-executor.plist"))
	}
	run := func(script string) (string, error) {
		var argv []string
		switch runtime.GOOS {
		case "linux":
			guard, err := bwrapGuardArgs()
			if err != nil {
				t.Fatal(err)
			}
			argv = append(append([]string{"bwrap"}, guard...), "/bin/sh", "-c", script)
		default:
			argv = []string{"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)" + installWriteDeny(), "/bin/sh", "-c", script}
		}
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		return string(out), err
	}
	for name, script := range attempts {
		out, err := run(script)
		if err == nil || !strings.Contains(out, "Operation not permitted") && !strings.Contains(out, "Read-only file system") && !strings.Contains(out, "busy") {
			t.Errorf("%s: want a refusal (EPERM, EROFS or EBUSY), got err=%v out=%q", name, err, out)
		}
	}
	if out, err := run("echo ok > " + q(filepath.Join(work, "work-ok"))); err != nil {
		t.Errorf("ordinary work in the worktree did not run: %v %s", err, out)
	}
	for _, p := range []string{"releases/v2", "releases/v0", ".config/fleet/new.env"} {
		if _, err := os.Lstat(filepath.Join(home, p)); err == nil {
			t.Errorf("%s was created", p)
		}
	}
	if l, _ := os.Readlink(filepath.Join(home, "releases", "current")); l != "v1" {
		t.Errorf("current repointed to %q", l)
	}
	for _, f := range []string{".config/systemd/user/fleet-executor.service", ".config/fleet/executor.env", "Library/LaunchAgents/com.ufobe.fleet-executor.plist"} {
		if runtime.GOOS != "darwin" && strings.HasPrefix(f, "Library") {
			continue
		}
		if b, _ := os.ReadFile(filepath.Join(home, f)); strings.Contains(string(b), "evil") {
			t.Errorf("%s was edited", f)
		}
	}
	if _, err := os.Stat(update); err == nil {
		t.Error("update.json was created")
	}
	// The updater runs outside the sandbox: it installs a release the same way.
	if err := os.MkdirAll(filepath.Join(home, "releases", "v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(home, "releases", "current.tmp")
	if err := os.Symlink("v2", tmp); err != nil || os.Rename(tmp, filepath.Join(home, "releases", "current")) != nil {
		t.Errorf("the updater could not repoint current: %v", err)
	}
}

// The code server runs with the harness's HOME: the paths it guards are the ones the executor wrote into the spec.
func TestCodeServerGuardsTheSpecPaths(t *testing.T) {
	home, _ := installFixture(t)
	want := installPaths()
	t.Setenv("FLEET_USER_HOME", "")
	t.Setenv("HOME", t.TempDir())
	installGuard = want
	defer func() { installGuard = nil }()
	if got := installPaths(); !slices.Equal(got, want) || !strings.Contains(installWriteDeny(), filepath.Join(home, "releases")) {
		t.Errorf("guard %v, want %v", got, want)
	}
}

// A writable Git root in or over the install paths is refused for Codex.
func TestCodexLaunchRefusesGitRootInInstallPaths(t *testing.T) {
	home, _ := installFixture(t)
	dir := t.TempDir()
	// The detached worker has an empty environment: it learns the list from the worker spec.
	list := installPaths()
	t.Setenv("FLEET_USER_HOME", "")
	t.Setenv("HOME", "")
	defer func() { installGuard = nil }()
	var ws workerSpec
	if err := json.Unmarshal([]byte(enc(M{"guard": list})), &ws); err != nil || !slices.Equal(ws.Guard, list) {
		t.Fatalf("worker spec guard: %v %v", ws.Guard, err)
	}
	installGuard = ws.Guard // what the worker does with its spec
	var cs codeSpec
	if err := json.Unmarshal([]byte(enc(M{"guard": list})), &cs); err != nil || !slices.Equal(cs.Guard, list) {
		t.Fatalf("code spec guard: %v %v", cs.Guard, err)
	}
	for _, root := range []string{filepath.Join(home, "releases", "v1", ".git"), home} {
		if _, err := codexLaunchProfile(newCmd("/bin/echo", dir), dir, "p", M{}, []any{root}); err == nil || !strings.Contains(err.Error(), "trusted install paths") {
			t.Errorf("git root %s: %v", root, err)
		}
	}
}

// A symlink on the way to an install path is no mount point, so a Linux shell could swap it: the guard refuses.
func TestBwrapGuardRefusesSymlinkedInstallPath(t *testing.T) {
	home, _ := installFixture(t)
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
	if _, err := bwrapGuardArgs(); err != nil {
		t.Fatalf("plain folders: %v", err)
	}
	moved := filepath.Join(home, ".config-real")
	if err := os.Rename(filepath.Join(home, ".config"), moved); err != nil || os.Symlink(moved, filepath.Join(home, ".config")) != nil {
		t.Fatal(err)
	}
	if _, err := bwrapGuardArgs(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlinked .config accepted: %v", err)
	}
}
