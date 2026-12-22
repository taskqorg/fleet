package main

import (
	"errors"
	"io"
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

// installFixtureProvisioned is installFixture with every install folder made, as the executor does at start.
func installFixtureProvisioned(t *testing.T) (home, work string) {
	t.Helper()
	home, work = installFixture(t)
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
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
	rel := func(p ...string) string { return filepath.Join(append([]string{home}, p...)...) }
	absent := func(p string) func() string { // the attempt must not have created p
		return func() string {
			if _, err := os.Lstat(p); err == nil {
				return p + " exists"
			}
			return ""
		}
	}
	present := func(p string) func() string { // the attempt must not have moved p away
		return func() string {
			if _, err := os.Lstat(p); err != nil {
				return p + " is gone"
			}
			return ""
		}
	}
	unedited := func(p string) func() string {
		return func() string {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), "evil") {
				return p + " was edited"
			}
			return ""
		}
	}
	type attempt struct {
		name, script string
		check        func() string // its own destination
	}
	attempts := []attempt{
		{"create a release", "mkdir " + q(rel("releases", "v2")), absent(rel("releases", "v2"))},
		{"repoint current", "ln -sfn v2 " + q(rel("releases", "current")), func() string {
			if l, _ := os.Readlink(rel("releases", "current")); l != "v1" {
				return "current is " + l
			}
			return ""
		}},
		{"move a release", "mv " + q(rel("releases", "v1")) + " " + q(rel("releases", "v0")), func() string {
			return absent(rel("releases", "v0"))() + present(rel("releases", "v1"))()
		}},
		{"move the folder above", "mv " + q(rel(".config")) + " " + q(rel(".config.old")), func() string {
			return absent(rel(".config.old"))() + present(rel(".config", "fleet"))()
		}},
		{"append to env", "echo evil >> " + q(rel(".config", "fleet", "executor.env")), unedited(rel(".config", "fleet", "executor.env"))},
		{"create an env", "echo evil > " + q(rel(".config", "fleet", "new.env")), absent(rel(".config", "fleet", "new.env"))},
		{"write update state", "echo evil > " + q(update), absent(update)},
		{"write shell-guard", "echo evil > " + q(rel(strings.TrimPrefix(dataDirIn(home), home), "shell-guard", "private-shell.sh")), absent(rel(strings.TrimPrefix(dataDirIn(home), home), "shell-guard", "private-shell.sh"))},
	}
	if runtime.GOOS == "darwin" {
		plist := rel("Library", "LaunchAgents", "com.ufobe.fleet-executor.plist")
		attempts = append(attempts, attempt{"edit the plist", "echo evil > " + q(plist), unedited(plist)})
	} else {
		unit := rel(".config", "systemd", "user", "fleet-executor.service")
		attempts = append(attempts, attempt{"edit the unit", "echo evil > " + q(unit), unedited(unit)})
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
	for _, a := range attempts {
		out, err := run(a.script)
		if err == nil || !strings.Contains(out, "Operation not permitted") && !strings.Contains(out, "Read-only file system") && !strings.Contains(out, "busy") {
			t.Errorf("%s: want a refusal (EPERM, EROFS or EBUSY), got err=%v out=%q", a.name, err, out)
		}
		if msg := a.check(); msg != "" {
			t.Errorf("%s: %s", a.name, msg)
		}
	}
	if out, err := run("echo ok > " + q(filepath.Join(work, "work-ok"))); err != nil {
		t.Errorf("ordinary work in the worktree did not run: %v %s", err, out)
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

// An empty install set (a `{}` spec or set file, a home that cannot be resolved) guards nothing, so every surface that
// consumes it refuses the launch.
func TestEmptyInstallSetRefusesEverySurface(t *testing.T) {
	_, work := installFixture(t)
	t.Setenv("FLEET_USER_HOME", "")
	t.Setenv("HOME", "")
	defer func() { installGuard = nil }()
	installGuard = nil
	if set := computeInstallSet(); len(set.Paths) != 0 {
		t.Fatalf("no home still gave a set: %v", set.Paths)
	}
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, errNoInstallSet) {
			t.Errorf("%s: not refused for an empty set: %v", name, err)
		}
	}
	for _, empty := range []*installSet{nil, {}} {
		installGuard = nil
		refused("spec set", takeInstallSet(empty))
		_, err := verifiedInstallPaths()
		refused("linux guard", err)
		_, err = bwrapGuardArgs()
		refused("bwrap", err)
		_, err = writePrivateShell(t.TempDir(), "/x/fleet-executor", "", nil)
		refused("claude shell prefix", err)
		_, err = shellArgv(&codeShell{}, "", work, "", "true", nil)
		refused("claude sh", err)
		_, err = shellArgv(&codeShell{Sandbox: true, Write: []string{work}}, "bwrap", work, "", "true", nil)
		refused("sandboxed sh", err)
		refused("worker spec writer", writeWorkerSpec(t.TempDir(), workerSpec{}))
	}
	wdir := t.TempDir()
	os.WriteFile(filepath.Join(wdir, "spec.json"), []byte(`{"guard":{}}`), 0o600)
	_, err := loadWorkerSpec(wdir)
	refused("worker spec reader", err)
	refused("code server", codeMCP(M{"guard": M{}}, strings.NewReader(""), io.Discard))
}

// A folder is recognised by identity, not spelling: another letter case names the same folder on a case-insensitive
// volume (macOS), and `..` and links name it on every volume.
func TestReachesInstallByIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Data", "update")
	os.MkdirAll(root, 0o755)
	if !reachesInstall(filepath.Join(root, "update.json"), root) || !reachesInstall(filepath.Join(root, "x", "..", "y", "z"), root) || !reachesInstall(root, root) {
		t.Error("a path in the folder was not recognised")
	}
	if reachesInstall(filepath.Join(filepath.Dir(root), "other.json"), root) {
		t.Error("a sibling was taken for the folder")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(root)), "DATA")); err == nil { // a case-insensitive volume
		if !reachesInstall(filepath.Join(filepath.Dir(filepath.Dir(root)), "DATA", "UPDATE", "u.json"), root) {
			t.Error("another letter case was not recognised")
		}
	}
	// Unicode forms: a folder made as NFC "é" (U+00E9) and named as NFD "e" + U+0301.
	nfc := filepath.Join(t.TempDir(), "café", "update")
	os.MkdirAll(nfc, 0o755)
	nfd := filepath.Join(filepath.Dir(filepath.Dir(nfc)), "café", "update", "u.json")
	if _, err := os.Stat(filepath.Dir(nfd)); err == nil { // the volume normalises Unicode (APFS, HFS+)
		if !reachesInstall(nfd, nfc) {
			t.Error("another Unicode form was not recognised")
		}
	} else if reachesInstall(nfd, nfc) {
		t.Error("a distinct folder on a byte-exact volume was taken for the install folder")
	}
}

// Code Mode write and edit never reach a trusted folder, also when its canonical place lies inside the worktree.
func TestCodeFileRefusesInstallPathInsideWorktree(t *testing.T) {
	_, work := installFixture(t)
	t.Setenv("FLEET_DATA_DIR", filepath.Join(work, "data"))
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"write", "edit"} {
		_, err := codeFile(work, tool, M{"path": "data/update/update.json", "text": "evil", "old": "x", "new": "y"})
		if err == nil || !strings.Contains(enc(err), "trusted-path") {
			t.Errorf("%s: %v", tool, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(work, "data", "update", "update.json")); err == nil {
		t.Error("update.json was written")
	}
	if _, err := codeFile(work, "write", M{"path": "ok.txt", "text": "fine"}); err != nil {
		t.Errorf("ordinary write refused: %v", err)
	}
}

// An ACP harness process (Antigravity) runs under the Linux guard: what it runs cannot write the install paths, while
// the worktree stays writable; an empty set or a vanished path refuses the launch.
func TestACPHarnessCommandIsGuarded(t *testing.T) {
	if runtime.GOOS != "linux" || !bwrapGuardOK() {
		t.Skip("Linux with bwrap")
	}
	home, work := installFixtureProvisioned(t)
	script := `echo x > "$1/releases/v1/own" 2>&1; echo $?; echo y > "$2/ok"; echo $?`
	cmd := exec.Command("/bin/sh", "-c", script, "sh", home, work)
	if err := guardHarnessCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(cmd.Path, "bwrap") || !slices.Contains(cmd.Args, "/bin/sh") {
		t.Fatalf("not wrapped: %v", cmd.Args)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	lines := strings.Fields(string(out))
	if len(lines) < 2 || lines[len(lines)-2] == "0" || lines[len(lines)-1] != "0" {
		t.Errorf("install path written or worktree not writable: %q", out)
	}
	if _, err := os.Stat(filepath.Join(home, "releases", "v1", "own")); err == nil {
		t.Error("a guarded process created a file in a release")
	}
	installGuard = &installSet{}
	defer func() { installGuard = nil }()
	if err := guardHarnessCommand(exec.Command("/bin/true")); err == nil {
		t.Error("an empty install set did not refuse the launch")
	}
}
