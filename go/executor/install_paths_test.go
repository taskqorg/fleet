package main

import (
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
	for _, want := range []string{"releases", "Library/LaunchAgents", ".config/systemd/user", ".config/fleet",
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
	script := strings.Join([]string{
		"mkdir " + filepath.Join(home, "releases", "v2"),
		"ln -sfn v2 " + filepath.Join(home, "releases", "current"),
		"mv " + filepath.Join(home, "releases", "v1") + " " + filepath.Join(home, "releases", "v0"),
		"echo evil > " + filepath.Join(home, ".config", "systemd", "user", "fleet-executor.service"),
		"echo evil > " + filepath.Join(home, "Library", "LaunchAgents", "com.ufobe.fleet-executor.plist"),
		"echo evil >> " + filepath.Join(home, ".config", "fleet", "executor.env"),
		"echo evil > " + filepath.Join(home, ".config", "fleet", "new.env"),
		"echo evil > " + filepath.Join(dataDirIn(home), "update", "update.json"),
		"echo ok > " + filepath.Join(work, "work-ok"),
	}, "\n")
	var argv []string
	switch runtime.GOOS {
	case "linux":
		argv = append(append([]string{"bwrap"}, bwrapGuardArgs()...), "/bin/sh", "-c", script)
	default:
		argv = []string{"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)" + installWriteDeny(), "/bin/sh", "-c", script}
	}
	out, _ := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	text := string(out)
	if n := strings.Count(text, "Operation not permitted") + strings.Count(text, "Read-only file system"); n < 8 {
		t.Errorf("want 8 refused writes, got %d: %s", n, text)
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
		if b, _ := os.ReadFile(filepath.Join(home, f)); strings.Contains(string(b), "evil") {
			t.Errorf("%s was edited", f)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "work-ok")); err != nil {
		t.Errorf("ordinary work in the worktree did not run: %s", text)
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
