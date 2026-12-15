package main

// The trusted install paths of this host (docs/designs/fleet-code-mode.md#trusted-install-paths): what runs as the
// executor user outside every agent sandbox (the release folders, the `current` link the unit starts, the service unit
// files, the executor's env and config, the update-watch state). An agent that could write one would run its own binary
// unsandboxed on the next restart or update, so every launch surface refuses writes to them. The updater itself runs
// outside the sandboxes and still writes them.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// installPaths are the trusted paths, each as written and as resolved: ~/releases (releases, `current`, `previous`,
// the updater and the pinned payload caches) and the releases folder this binary runs from, the service units (macOS
// LaunchAgents; systemd user units, drop-ins and the update path unit), ~/.config/fleet (executor.env, host secret)
// and <data dir>/update (update.json, update-state.json, the lock). Folders that do not exist yet are named too:
// the sandbox profiles and Claude's rules match a path that appears later, while the Linux bind needs an existing one.
func installPaths() []string {
	if len(installGuard) > 0 {
		return installGuard
	}
	home := os.Getenv("FLEET_USER_HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return nil
	}
	list := []string{filepath.Join(home, "releases"), filepath.Join(home, ".config", "fleet")}
	if runtime.GOOS == "darwin" {
		list = append(list, filepath.Join(home, "Library", "LaunchAgents"))
	} else {
		list = append(list, filepath.Join(home, ".config", "systemd", "user"))
	}
	data := envOr("FLEET_DATA_DIR", dataDirIn(home))
	for _, d := range []string{dataDirIn(home), data} {
		// update: the updater's state; shell-guard: the Claude shell prefix and its profile, which the shells they guard
		// must not rewrite.
		list = append(list, filepath.Join(d, "update"), filepath.Join(d, "shell-guard"))
	}
	if root := filepath.Dir(filepath.Dir(selfPath)); filepath.Base(root) == "releases" {
		list = append(list, root)
	}
	var out []string
	for _, p := range list {
		for _, q := range []string{p, resolvedPath(p)} {
			if !slices.Contains(out, q) {
				out = append(out, q)
			}
		}
	}
	return out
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

// installGuard is the list the executor fixed in the Code Mode spec: the code server runs with the harness's HOME and
// without the executor's environment, so it cannot derive the paths itself.
var installGuard []string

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
var bwrapGuardOK = sync.OnceValue(func() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	bwrap, err := exec.LookPath("bwrap")
	return err == nil && exec.Command(bwrap, "--bind", "/", "/", "true").Run() == nil
})

// bwrapGuardArgs is bwrap's argument list for a shell that sees the whole host but cannot write the install paths and
// the extra files (each as written and resolved): read-only binds over them. A bind makes a path a mount point, so it
// cannot be renamed or replaced. Each folder above one is bound over itself first (still writable), so it is a mount
// point too: renaming `~/.config` fails with EBUSY, and nothing resolves a guarded path through a replaced folder.
func bwrapGuardArgs(extra ...string) ([]string, error) {
	if err := ensureInstallPaths(); err != nil {
		return nil, err
	}
	for _, p := range installPaths() { // a symlink is no mount point: a shell could swap it, so none may be on the way
		for q := p; q != "/" && q != "."; q = filepath.Dir(q) {
			if st, err := os.Lstat(q); err == nil && st.Mode()&os.ModeSymlink != 0 {
				return nil, errors.New("the trusted install path " + p + " lies behind the symlink " + q)
			}
		}
	}
	var seen, above []string
	for i, p := range append(installPaths(), extra...) {
		for _, q := range []string{p, resolvedPath(p)} {
			if q == "" || slices.Contains(seen, q) {
				continue
			}
			if _, err := os.Lstat(q); err != nil {
				if i < len(installPaths()) {
					return nil, err // an install path that is not there: refuse, never run unguarded
				}
				continue
			}
			seen = append(seen, q)
			for d := filepath.Dir(q); d != "/" && d != "." && !slices.Contains(above, d); d = filepath.Dir(d) {
				above = append(above, d)
			}
		}
	}
	slices.SortFunc(above, func(a, b string) int { return len(a) - len(b) })
	args := []string{"--bind", "/", "/"}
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
