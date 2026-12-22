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

// withoutHarnessGuard: the test exercises the ACP protocol, not the guard (TestACPHarnessCommandIsGuarded does), and
// must not need bwrap on the runner.
func withoutHarnessGuard(t *testing.T) {
	t.Helper()
	old := harnessGuard
	harnessGuard = func(*exec.Cmd) error { return nil }
	t.Cleanup(func() { harnessGuard = old })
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

// The worker and the code server run without the executor's home and environment: they consume the set the executor
// computed and carried in their spec, and derive nothing. The spec writers and readers are the production ones.
func TestSpecBoundaryWithEmptyEnv(t *testing.T) {
	home, _ := installFixture(t)
	dir := t.TempDir()
	set := installSetNow()
	if set.Alias != "" || !slices.Contains(set.Paths, filepath.Join(home, "releases")) {
		t.Fatalf("set %+v", set)
	}
	// Writers: the Code Mode spec (addCodeServer) and the worker spec (its JSON), from the executor's snapshot.
	old := codeHost
	defer func() { codeHost = old }()
	codeHost = func() (string, string, error) { return "/node", "/sandbox", nil }
	installGuard = &set
	defer func() { installGuard = nil }()
	specFile := filepath.Join(dir, "runs", "x.code.json")
	servers := M{"fleet": M{}}
	if err := addCodeServer(servers, "add", nil, []any{M{"name": "web", "tools": []any{M{"name": "search"}}}}, "", specFile, "/work",
		codeAuthorityFor("codex", M{}, "/work", []string{"/work"}, nil, false, false, "/exec")); err != nil {
		t.Fatal(err)
	}
	specJSON, _ := os.ReadFile(specFile)
	wdir := filepath.Join(dir, "worker")
	os.MkdirAll(wdir, 0o700)
	if err := writeWorkerSpec(wdir, workerSpec{Kind: "harness"}); err != nil { // the production writer adds the set
		t.Fatal(err)
	}
	// Empty environment, no snapshot: derives nothing.
	installGuard = nil
	t.Setenv("FLEET_USER_HOME", "")
	t.Setenv("FLEET_DATA_DIR", "")
	t.Setenv("HOME", "")
	if got := installSetNow(); len(got.Paths) != 0 {
		t.Fatalf("an empty environment derived %v", got)
	}
	// Readers: the worker adopts its spec's set; the code server (codeMCP, closed stdin) adopts its spec's.
	if _, err := loadWorkerSpec(wdir); err != nil { // the production reader: runWorker's first step
		t.Fatal(err)
	}
	if !slices.Equal(installPaths(), set.Paths) {
		t.Fatalf("worker: %v", installPaths())
	}
	installGuard = nil
	spec, _ := dec(string(specJSON))
	if err := codeMCP(spec, strings.NewReader(""), io.Discard); err != nil {
		t.Skip("code server did not start here: " + err.Error())
	}
	if !slices.Equal(installPaths(), set.Paths) {
		t.Fatalf("code server: %v", installPaths())
	}
	if !strings.Contains(installWriteDeny(), filepath.Join(home, "releases")) ||
		!strings.Contains(strings.Join(claudeInstallRules(), "\n"), strings.TrimPrefix(filepath.Join(home, ".config", "fleet"), "/")) {
		t.Errorf("a surface did not use the spec's list")
	}
	for _, root := range []string{filepath.Join(home, "releases", "v1", ".git"), home} { // Codex's writable Git roots
		if _, err := goCacheLaunchProfile(newCmd("/bin/echo", dir), dir, "p", M{}, []any{root}); err == nil || !strings.Contains(err.Error(), "trusted install paths") {
			t.Errorf("git root %s: %v", root, err)
		}
	}
	if runtime.GOOS == "linux" {
		args, err := bwrapGuardArgs()
		if err != nil || !slices.Contains(args, filepath.Join(home, "releases")) {
			t.Errorf("bwrap guard from the spec: %v %v", args, err)
		}
	}
	installGuard = nil
}

// Linux fails closed at every shell launch: an alias in the set, a path that became a link or vanished after the set
// was taken (and is not recreated here) refuses native Bash's and Code Mode's shells alike.
func TestLinuxGuardRefusesAtEveryShellLaunch(t *testing.T) {
	if runtime.GOOS != "linux" || !bwrapGuardOK() {
		t.Skip("Linux with bwrap")
	}
	home, work := installFixture(t)
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
	set := installSetNow()
	installGuard = &set
	defer func() { installGuard = nil }()
	launches := map[string]func() error{
		"bwrap guard": func() error { _, err := bwrapGuardArgs(); return err },
		"claude sh": func() error {
			_, err := shellArgv(&codeShell{}, "", work, "", "true", nil)
			return err
		},
		"sandboxed sh": func() error {
			_, err := shellArgv(&codeShell{Sandbox: true, Write: []string{work}}, "bwrap", work, "", "true", nil)
			return err
		},
	}
	for name, launch := range launches {
		if err := launch(); err != nil {
			t.Fatalf("%s refused a sound set: %v", name, err)
		}
	}
	gone := filepath.Join(dataDirIn(home), "update")
	os.RemoveAll(gone)
	for name, launch := range launches {
		if err := launch(); err == nil {
			t.Errorf("%s: a vanished install folder did not refuse the launch", name)
		}
	}
	if _, err := os.Lstat(gone); err == nil {
		t.Error("a shell launch recreated the install folder")
	}
	os.MkdirAll(gone, 0o700)
	moved := filepath.Join(home, ".config-real")
	os.Rename(filepath.Join(home, ".config"), moved)
	os.Symlink(moved, filepath.Join(home, ".config")) // became a link after the set was taken
	for name, launch := range launches {
		if err := launch(); err == nil {
			t.Errorf("%s: a path that became a link did not refuse the launch", name)
		}
	}
	installGuard = nil
	aliased := installSetNow() // the link is there from the start: the set carries the alias
	installGuard = &aliased
	if aliased.Alias == "" {
		t.Fatal("alias not seen")
	}
	for name, launch := range launches {
		if err := launch(); err == nil {
			t.Errorf("%s: an alias in the set did not refuse the launch", name)
		}
	}
}

// Claude's native Bash on Linux: the prefix re-checks the set on every command (never recreating a folder), so a path
// that became a link or vanished after the prefix was written refuses the command; without bwrap the prefix only refuses.
func TestLinuxNativePrefixChecksEveryCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux")
	}
	home, work := installFixture(t)
	dir := t.TempDir()
	runPrefix := func(wrapper string) (string, int) {
		cmd := exec.Command("/bin/sh", wrapper, "echo ran-ok")
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	t.Run("without bwrap", func(t *testing.T) {
		old := bwrapGuardOK
		bwrapGuardOK = func() bool { return false }
		defer func() { bwrapGuardOK = old }()
		wrapper, err := writePrivateShell(t.TempDir(), "/x/fleet-executor", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if out, code := runPrefix(wrapper); code != 126 || strings.Contains(out, "ran-ok") {
			t.Errorf("no-bwrap prefix ran or did not refuse: %d %q", code, out)
		}
	})
	if !bwrapGuardOK() {
		t.Skip("no bwrap")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := selfPath
	selfPath = exe // the test binary answers `shell-guard` (TestMain)
	defer func() { selfPath = old }()
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
	wrapper, err := writePrivateShell(dir, exe, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if out, code := runPrefix(wrapper); code != 0 || !strings.Contains(out, "ran-ok") {
		t.Fatalf("sound set: %d %q", code, out)
	}
	gone := filepath.Join(dataDirIn(home), "update")
	os.RemoveAll(gone)
	if out, code := runPrefix(wrapper); code != 126 || strings.Contains(out, "ran-ok") {
		t.Errorf("a vanished folder did not refuse: %d %q", code, out)
	}
	if _, err := os.Lstat(gone); err == nil {
		t.Error("the prefix recreated the install folder")
	}
	os.MkdirAll(gone, 0o700)
	moved := filepath.Join(home, ".config-real")
	os.Rename(filepath.Join(home, ".config"), moved)
	os.Symlink(moved, filepath.Join(home, ".config"))
	if out, code := runPrefix(wrapper); code != 126 || strings.Contains(out, "ran-ok") {
		t.Errorf("a path that became a link did not refuse: %d %q", code, out)
	}
	os.Remove(filepath.Join(home, ".config"))
	os.Rename(moved, filepath.Join(home, ".config"))
	setFile := filepath.Join(dir, "install-set.json")
	os.Remove(setFile)
	os.WriteFile(setFile, []byte("{}"), 0o400) // an empty set binds nothing: refused, never `--bind / /` alone
	if out, code := runPrefix(wrapper); code != 126 || strings.Contains(out, "ran-ok") {
		t.Errorf("an empty install set did not refuse: %d %q", code, out)
	}
}

// A sandboxed shell can make a link in the worktree that points into an install folder. Claude Code applies an Edit
// deny rule when either the requested path or the file it resolves to matches, and refuses a write into a symlinked
// directory (code.claude.com/docs/en/permissions#symlinks), so its Edit and Write through the link are refused if the
// rules name the resolved target: each install path in its canonical form.
func TestClaudeRulesNameTheTargetOfAWorktreeLink(t *testing.T) {
	home, work := installFixture(t)
	rules := claudeInstallRules()
	for _, p := range []string{filepath.Join(home, "releases"), filepath.Join(home, ".config", "fleet"), filepath.Join(dataDirIn(home), "update")} {
		link := filepath.Join(work, "alias-"+filepath.Base(p))
		if err := os.Symlink(p, link); err != nil {
			t.Fatal(err)
		}
		target, err := filepath.EvalSymlinks(filepath.Join(link, "x"))
		if err != nil {
			target, _ = filepath.EvalSymlinks(link)
			target = filepath.Join(target, "x")
		}
		want := "Edit(//" + gitignoreEscape(strings.TrimPrefix(filepath.Dir(target), "/")) + "/**)"
		if !slices.Contains(rules, want) {
			t.Errorf("no deny rule over the target %s of %s: want %s in %v", target, link, want, rules)
		}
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

// The Linux shell interpreter is never found through PATH.
func TestShellPathIsAbsolute(t *testing.T) {
	if p := shellPath(); !filepath.IsAbs(p) {
		t.Errorf("shell interpreter %q is not absolute", p)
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

// The guard leaves the devices and system folders a shell needs alone: the root is a device bind (a plain --bind mounts
// it nodev and every `> /dev/null` fails with EACCES), no bind and no deny rule names /, /dev, /proc, /sys or /tmp, and a
// guarded shell writes /dev/null and reads /dev/urandom.
func TestInstallGuardKeepsDevicesAndSystemPaths(t *testing.T) {
	installFixture(t)
	if err := ensureInstallPaths(); err != nil {
		t.Fatal(err)
	}
	system := []string{"/", "/dev", "/dev/null", "/dev/urandom", "/proc", "/sys", "/tmp"}
	for _, p := range installPaths() {
		for _, s := range system {
			if p == s || under(s, p) {
				t.Errorf("install path %s covers %s", p, s)
			}
		}
	}
	deny := installWriteDeny()
	for _, s := range system {
		if strings.Contains(deny, `(subpath "`+s+`")`) {
			t.Errorf("sandbox write deny covers %s: %s", s, deny)
		}
	}
	for _, rule := range claudeInstallRules() {
		for _, s := range system {
			if rule == "Edit(/"+s+")" || rule == "Edit(/"+s+"/**)" || rule == "Edit(//**)" {
				t.Errorf("Claude deny rule %s covers %s", rule, s)
			}
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	args, err := bwrapGuardArgs()
	if err != nil {
		t.Fatal(err)
	}
	if len(args) < 3 || args[0] != "--dev-bind" || args[1] != "/" || args[2] != "/" {
		t.Errorf("the guard root is not a device bind: %v", args)
	}
	for i := 3; i+2 < len(args); i++ {
		if args[i] == "--bind" || args[i] == "--ro-bind" {
			for _, s := range system {
				// A folder above an install path is bound over itself, still writable (the fixture's home is under /tmp).
				if s == "/tmp" && args[i] == "--bind" {
					continue
				}
				if args[i+2] == s || under(s, args[i+2]) {
					t.Errorf("%s %s covers %s", args[i], args[i+2], s)
				}
			}
			i += 2
		}
	}
	if !bwrapGuardOK() {
		t.Log("no working bwrap: live device check skipped")
		return
	}
	script := "echo x > /dev/null && head -c 1 /dev/urandom > /dev/null && : < /dev/null && echo ok"
	out, err := exec.Command("bwrap", append(append([]string{}, args...), "/bin/sh", "-c", script)...).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Errorf("a guarded shell cannot use /dev: %v %q", err, out)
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
