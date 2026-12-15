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

// The worker and the code server run without the executor's home and environment: they consume the set the executor
// computed once and carried in their spec, and derive nothing.
func TestSpecBoundaryWithEmptyEnv(t *testing.T) {
	home, _ := installFixture(t)
	dir := t.TempDir()
	set := installSetNow()
	if set.Alias != "" || !slices.Contains(set.Paths, filepath.Join(home, "releases")) {
		t.Fatalf("set %+v", set)
	}
	t.Setenv("FLEET_USER_HOME", "")
	t.Setenv("FLEET_DATA_DIR", "")
	t.Setenv("HOME", "")
	defer func() { installGuard = nil }()
	if got := installSetNow(); len(got.Paths) != 0 {
		t.Fatalf("an empty environment derived %v", got)
	}
	var ws workerSpec
	if err := json.Unmarshal([]byte(enc(M{"guard": set})), &ws); err != nil || ws.Guard == nil || !slices.Equal(ws.Guard.Paths, set.Paths) {
		t.Fatalf("worker spec guard: %+v %v", ws.Guard, err)
	}
	installGuard = ws.Guard // what the worker does with its spec
	var cs codeSpec
	if err := json.Unmarshal([]byte(enc(M{"guard": set})), &cs); err != nil || cs.Guard == nil || !slices.Equal(cs.Guard.Paths, set.Paths) {
		t.Fatalf("code spec guard: %+v %v", cs.Guard, err)
	}
	installGuard = cs.Guard // what the code server does with its spec
	if !slices.Equal(installPaths(), set.Paths) || !strings.Contains(installWriteDeny(), filepath.Join(home, "releases")) ||
		!strings.Contains(strings.Join(claudeInstallRules(), "\n"), strings.TrimPrefix(filepath.Join(home, ".config", "fleet"), "/")) {
		t.Errorf("a surface did not use the spec's list")
	}
	for _, root := range []string{filepath.Join(home, "releases", "v1", ".git"), home} { // Codex's writable Git roots
		if _, err := codexLaunchProfile(newCmd("/bin/echo", dir), dir, "p", M{}, []any{root}); err == nil || !strings.Contains(err.Error(), "trusted install paths") {
			t.Errorf("git root %s: %v", root, err)
		}
	}
	if runtime.GOOS == "linux" {
		args, err := bwrapGuardArgs()
		if err != nil || !slices.Contains(args, filepath.Join(home, "releases")) {
			t.Errorf("bwrap guard from the spec: %v %v", args, err)
		}
	}
}

// Symlinks: the list is canonical, so every surface names the real folders; the Linux bind cannot guard a path reached
// through a link (no mount point, a shell could swap the link), so it refuses the launch.
func TestInstallPathsThroughSymlinksAreCanonicalAndRefusedOnLinux(t *testing.T) {
	for name, alias := range map[string]func(home string){
		"ancestor": func(home string) { // ~/.config is a link
			real := home + "/.config-real"
			os.Rename(home+"/.config", real)
			os.Symlink(real, home+"/.config")
		},
		"data dir": func(home string) { // FLEET_DATA_DIR is a link to the real data folder
			real := dataDirIn(home)
			link := filepath.Join(filepath.Dir(home), "data-link")
			os.Symlink(real, link)
			t.Setenv("FLEET_DATA_DIR", link)
		},
	} {
		t.Run(name, func(t *testing.T) {
			home, _ := installFixture(t)
			alias(home)
			set := installSetNow()
			if set.Alias == "" {
				t.Fatalf("alias not seen: %+v", set)
			}
			for _, p := range set.Paths {
				if canonPath(p) != p {
					t.Errorf("%s is not canonical", p)
				}
			}
			want := filepath.Join(home, ".config-real", "fleet")
			if name == "data dir" {
				want = filepath.Join(dataDirIn(home), "update")
			}
			if !slices.Contains(set.Paths, want) || !strings.Contains(installWriteDeny(), `(subpath "`+want+`")`) {
				t.Errorf("canonical %s missing: %v", want, set.Paths)
			}
			if runtime.GOOS == "linux" {
				if _, err := bwrapGuardArgs(); err == nil || !strings.Contains(err.Error(), "symlink") {
					t.Errorf("bwrap guard accepted the alias: %v", err)
				}
			}
		})
	}
}
