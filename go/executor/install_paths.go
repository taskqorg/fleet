package main

// The trusted install paths of this host (docs/designs/fleet-code-mode.md#trusted-install-paths): what runs as the
// executor user outside every agent sandbox (the release folders, the `current` link the unit starts, the service unit
// files, the executor's env and config, the update-watch state). An agent that could write one would run its own binary
// unsandboxed on the next restart or update, so every launch surface refuses writes to them. The updater itself runs
// outside the sandboxes and still writes them.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"fleet/obs"
)

// installSet is the trusted install paths of this host: the one list every launch surface consumes. Paths are
// canonical (symlinks resolved), so no surface filters or matches them by spelling; Alias names the first path as
// written that was reached through a symlink, which the Linux guard cannot protect (a link is no mount point).
type installSet struct {
	Paths []string `json:"paths"`
	Alias string   `json:"alias,omitempty"`
}

// installGuard is the set the executor computed once and fixed in the worker spec and the Code Mode spec: those
// processes run without the executor's home and environment, so they never derive it themselves.
var installGuard *installSet

// installSetNow is installGuard, else the set derived from this process's home and data folder (the executor).
// It is the only place the list is computed: ~/releases (releases, `current`, `previous`, the updater, the payload
// caches) and the releases folder this binary runs from; the service units (macOS LaunchAgents, systemd user units,
// drop-ins and the update path unit); ~/.config/fleet (executor.env, host secret); <data dir>/update (update.json,
// update-state.json, the lock); <data dir>/shell-guard (Claude's shell prefix and profile, which the shells they
// guard must not rewrite). Folders that do not exist yet are named too.
func installSetNow() installSet {
	if installGuard != nil {
		return *installGuard
	}
	return computeInstallSet()
}

// computeInstallSet derives the set from this process's home, data folder and binary. The executor takes it once at
// start (installGuard), so every launch, its worker and its code server consume one snapshot.
func computeInstallSet() installSet {
	home := os.Getenv("FLEET_USER_HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return installSet{}
	}
	list := []string{filepath.Join(home, "releases"), filepath.Join(home, ".config", "fleet")}
	if runtime.GOOS == "darwin" {
		list = append(list, filepath.Join(home, "Library", "LaunchAgents"))
	} else {
		list = append(list, filepath.Join(home, ".config", "systemd", "user"))
	}
	for _, d := range []string{dataDirIn(home), envOr("FLEET_DATA_DIR", dataDirIn(home))} {
		list = append(list, filepath.Join(d, "update"), filepath.Join(d, "shell-guard"))
	}
	if root := filepath.Dir(filepath.Dir(selfPath)); filepath.Base(root) == "releases" {
		list = append(list, root)
	}
	var set installSet
	for _, p := range list {
		c := canonPath(p)
		if c != filepath.Clean(p) && set.Alias == "" {
			set.Alias = p + " (is " + c + ")"
		}
		if !slices.Contains(set.Paths, c) {
			set.Paths = append(set.Paths, c)
		}
	}
	return set
}

// installPaths are the canonical trusted paths.
func installPaths() []string { return installSetNow().Paths }

// errNoInstallSet refuses a launch whose install set is empty (an empty or absent spec set, a home that cannot be
// resolved): every guard built from it would protect nothing.
var errNoInstallSet = errors.New("the trusted install paths are unknown (empty set), so they cannot be guarded")

// requireInstallSet is the check every surface that consumes the set runs before it launches anything: an empty set
// refuses the launch rather than starting an unguarded one.
func requireInstallSet() error {
	if len(installSetNow().Paths) == 0 {
		return errNoInstallSet
	}
	return nil
}

// takeInstallSet fixes the set a spec carries (worker, Code Mode server) as this process's set, refusing an absent or
// empty one.
func takeInstallSet(set *installSet) error {
	if set == nil || len(set.Paths) == 0 {
		installGuard = &installSet{}
		return errNoInstallSet
	}
	installGuard = set
	return nil
}

// canonPath is p with its symlinks resolved; the part that does not exist yet follows the folder that does.
func canonPath(p string) string {
	p = filepath.Clean(p)
	for q, rest := p, ""; ; q = filepath.Dir(q) {
		if r, err := filepath.EvalSymlinks(q); err == nil {
			return filepath.Join(r, rest)
		}
		if q == filepath.Dir(q) {
			return p
		}
		rest = filepath.Join(filepath.Base(q), rest)
	}
}

// installWriteDeny is the sandbox-exec rule text that refuses every write, rename and unlink under the install paths
// and on each folder above them (renaming `~/.config` moves the unit folder away), after every allow.
func installWriteDeny() string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, p := range installPaths() {
		b.WriteString(`(deny file-write* (subpath "` + sbplQuote(p) + `"))`)
		for q := filepath.Dir(p); !seen[q]; q = filepath.Dir(q) {
			seen[q] = true
			b.WriteString(`(deny file-write* (literal "` + sbplQuote(q) + `"))`)
			if q == filepath.Dir(q) {
				break
			}
		}
	}
	return b.String()
}

// claudeInstallRules are Claude's Edit deny rules (Write too) for each install path and everything in it, in any case
// on macOS.
func claudeInstallRules() []string {
	var deny []string
	for _, p := range installPaths() {
		rel := strings.TrimPrefix(p, "/")
		pats := []string{gitignoreEscape(rel)}
		if runtime.GOOS == "darwin" {
			pats = append(pats, gitignoreAnyCase(rel))
		}
		for _, pat := range pats {
			for _, rule := range []string{"Edit(//" + pat + ")", "Edit(//" + pat + "/**)"} {
				if !slices.Contains(deny, rule) {
					deny = append(deny, rule)
				}
			}
		}
	}
	return deny
}

// ensureInstallPaths makes each install folder that is missing, so a bind or a profile covers it before a shell could
// create it (the executor and the code server run outside the shells). A folder it cannot make is an error: no shell
// starts with a trusted path unguarded.
func ensureInstallPaths() error {
	for _, p := range installPaths() {
		if _, err := os.Lstat(p); err != nil {
			mode := os.FileMode(0o755)
			if b := filepath.Base(p); b == "update" || b == "shell-guard" || b == "fleet" {
				mode = 0o700
			}
			if err := os.MkdirAll(p, mode); err != nil {
				return err
			}
		}
	}
	return nil
}

// bwrapGuardOK is whether bwrap starts here (user namespaces allowed): Linux's only shell guard.
var bwrapGuardOK = sync.OnceValue(bwrapReady)

func bwrapReady() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	bwrap, err := bwrapPath()
	return err == nil && bwrapStarts(bwrap) == nil
}

// bwrapPlaces are the only paths a Linux guard starts bwrap from; PATH is not read. A test replaces them.
var bwrapPlaces = []string{"/usr/bin/bwrap", "/bin/bwrap", "/usr/local/bin/bwrap"}

// bwrapPath is the one fixed path of bwrap for every Linux guard: the first of bwrapPlaces that is there and that
// this process's user cannot write, nor any folder above it.
func bwrapPath() (string, error) {
	for _, p := range bwrapPlaces {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		st, err := os.Stat(real)
		if err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 && !userCanWrite(p) && !userCanWrite(real) {
			return real, nil
		}
	}
	return "", errors.New("bwrap is missing from the system folders")
}

// antigravityBwrap is where a host may keep Antigravity's own copy of bwrap (docs/designs/fleet-code-mode.md#trusted-install-paths).
const antigravityBwrap = "/usr/local/lib/tight/antigravity-bwrap"

// isBwrapCopy is whether p is a copy of bwrap that the administrator installed for this user alone: a regular file of
// root with mode 0750 that this user can read and not replace, and the same bytes as bwrap, so a copy that missed an
// update of the system's bwrap is not used.
func isBwrapCopy(p, bwrap string) bool {
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || owner(st) != 0 || st.Mode().Perm() != 0o750 || userCanWrite(p) {
		return false
	}
	own, err := os.ReadFile(p)
	system, sysErr := os.ReadFile(bwrap)
	return err == nil && sysErr == nil && bytes.Equal(own, system)
}

// userCanWrite is whether this process's user owns or can write p or a folder above it. Ownership is compared with
// this user, not with root: inside a bwrap, root's files show another owner.
func userCanWrite(p string) bool {
	for ; ; p = filepath.Dir(p) {
		st, err := os.Stat(p)
		if err != nil || owner(st) == os.Geteuid() || unix.Access(p, unix.W_OK) == nil {
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

// verifiedInstallPaths is the set a Linux guard binds, checked at bind time and never repaired here (the executor made
// the folders): it fails when the set holds an alias, when a path now resolves elsewhere (it became a link after the
// set was taken), or when a path is absent. A shell is refused rather than started with a path unguarded.
func verifiedInstallPaths() ([]string, error) {
	set := installSetNow()
	if len(set.Paths) == 0 {
		return nil, errNoInstallSet
	}
	if set.Alias != "" {
		return nil, errors.New("the trusted install path " + set.Alias + " is reached through a symlink, which a bind cannot guard")
	}
	for _, p := range set.Paths {
		if c := canonPath(p); c != p {
			return nil, errors.New("the trusted install path " + p + " now resolves to " + c)
		}
		if _, err := os.Lstat(p); err != nil {
			return nil, errors.New("the trusted install path is absent: " + err.Error())
		}
	}
	return set.Paths, nil
}

// bwrapGuardArgs is bwrap's argument list for a shell that sees the whole host but cannot write the install paths and
// the extra files: read-only binds over them. A bind makes a path a mount point, so it cannot be renamed or replaced.
// Each folder above one is bound over itself first (still writable), so it is a mount point too: renaming `~/.config`
// fails with EBUSY. It fails closed: a path reached through a symlink (no mount point, a shell could swap it), one that
// is absent and cannot be made, or one that is not there at bind time refuses the launch.
func bwrapGuardArgs(extra ...string) ([]string, error) {
	paths, err := verifiedInstallPaths()
	if err != nil {
		return nil, err
	}
	var seen, above []string
	for _, p := range append(slices.Clone(paths), extra...) {
		if p == "" {
			continue // no spec: no exception to protect
		}
		q := canonPath(p)
		if slices.Contains(seen, q) {
			continue
		}
		if _, err := os.Lstat(q); err != nil {
			if slices.Contains(paths, p) {
				return nil, err
			}
			continue
		}
		seen = append(seen, q)
		for d := filepath.Dir(q); d != "/" && d != "." && !slices.Contains(above, d); d = filepath.Dir(d) {
			above = append(above, d)
		}
	}
	slices.SortFunc(above, func(a, b string) int { return len(a) - len(b) })
	// --dev-bind: a plain --bind remounts the root nodev, so /dev/null and every other device refuse to open (EACCES)
	// and no shell runs (docs/designs/fleet-code-mode.md#trusted-install-paths).
	args := []string{"--dev-bind", "/", "/"}
	for _, d := range above {
		if !slices.Contains(seen, d) {
			args = append(args, "--bind", d, d)
		}
	}
	for _, q := range seen {
		args = append(args, "--ro-bind", q, q)
	}
	return append(args, "--die-with-parent"), nil
}

// shellGuardCLI is the Linux Claude shell prefix's last step: `shell-guard <set file> <executable> <spec> <command...>`.
// It takes the install set the executor wrote, checks it now (verifiedInstallPaths: no alias, no path that became a
// link or vanished, nothing recreated) and runs the command under bwrap's read-only binds, or refuses with status 126.
func shellGuardCLI(args []string) error {
	if len(args) < 4 {
		return errors.New("usage: shell-guard <set file> <executable> <spec> <command...>")
	}
	var set installSet
	b, err := os.ReadFile(args[0])
	if err == nil {
		err = json.Unmarshal(b, &set)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Bash refused: the install set cannot be read:", err)
		os.Exit(126)
	}
	installGuard = &set
	guard, err := bwrapGuardArgs(args[1], args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "Bash refused:", err)
		os.Exit(126)
	}
	bwrap, err := bwrapPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Bash refused: bwrap is missing")
		os.Exit(126)
	}
	if err := syscall.Exec(bwrap, append(append([]string{"bwrap"}, guard...), args[3:]...), os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "Bash refused: bwrap cannot start:", err)
		os.Exit(126)
	}
	return nil
}

// reachesInstall is whether target is the install folder root or lies in it, by file identity: every existing folder on
// the way to target is compared with root (os.SameFile), so no spelling (letter case, Unicode form, `..`) names root
// without being seen.
func reachesInstall(target, root string) bool {
	want, err := os.Stat(root)
	if err != nil {
		return under(target, root) // absent: nothing can be reached through it
	}
	for q := filepath.Clean(target); ; q = filepath.Dir(q) {
		if st, err := os.Stat(q); err == nil && os.SameFile(st, want) {
			return true
		}
		if q == filepath.Dir(q) {
			return false
		}
	}
}

// bwrapStarts runs a command in this bwrap, at every launch, never cached; the error is the end of bwrap's own message
// on one line. The command has a full path: a worker's PATH holds only the pinned host tools (useManagedTools).
func bwrapStarts(bwrap string) error {
	out, err := obs.Command(bwrap, "--dev-bind", "/", "/", "/bin/true").CombinedOutput()
	if err == nil {
		return nil
	}
	if said := []rune(strings.Join(strings.Fields(string(out)), " ")); len(said) > 0 {
		return errors.New(string(said[max(0, len(said)-200):]))
	}
	return err
}

// guardHarnessCommand runs an ACP harness process (Antigravity, `acp`) under the Linux install-path guard: the same
// read-only binds as the Claude shell prefix, in front of its own executable. What the agent's terminal sandbox or its
// unsandboxed commands (Antigravity `auto` may run one it judges safe) then write cannot reach the install paths. It
// fails closed: no install set, a path that became a link or vanished, or no `bwrap` refuses the launch. macOS has no
// such wrap: a seatbelt profile cannot nest inside Antigravity's own sandbox, a known gap in the design page.
// Antigravity starts through its own copy of bwrap where the host has one (isBwrapCopy); a copy that does not start
// refuses the launch.
func guardHarnessCommand(cmd *exec.Cmd) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	guard, err := bwrapGuardArgs()
	if err != nil {
		return err
	}
	bwrap, err := bwrapPath()
	if err != nil {
		return errors.New("bwrap is missing, so the trusted install paths cannot be guarded")
	}
	target := cmd.Path
	if !filepath.IsAbs(target) {
		if target, err = exec.LookPath(target); err != nil {
			return err
		}
	}
	if filepath.Base(target) == "antigravity" && isBwrapCopy(antigravityBwrap, bwrap) {
		bwrap = antigravityBwrap
	}
	// bwrap can exist and still exit before it starts the agent (user namespaces denied): refuse here, before the
	// worker's start reply, never as an agent that died after it.
	if err := bwrapStarts(bwrap); err != nil {
		return fmt.Errorf("bwrap cannot start, so the trusted install paths cannot be guarded: %w", err)
	}
	args := append([]string{"bwrap"}, guard...)
	cmd.Args = append(append(args, target), cmd.Args[1:]...)
	cmd.Path = bwrap
	return nil
}
