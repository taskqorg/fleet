package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/sys/unix"

	"fleet/harnessrelease"
)

const (
	goToolexecName            = "fleet-go-toolexec"
	goToolLockEnv             = "FLEET_GO_TOOL_LOCK"
	workerGoToolLockMaxBudget = uint64(8 << 30)
)

func goToolexecInvocation() bool {
	return len(os.Args) > 0 && filepath.Base(os.Args[0]) == goToolexecName
}

// initWorkerGoTool prepares the host-level Go compile/link lock and trusted -toolexec wrapper under
// <data dir>/shell-guard/go-tool when fleetwork.slice has a finite positive memory budget at or below 8 GiB.
func (e *executor) initWorkerGoTool(sliceBudget uint64) {
	if runtime.GOOS != "linux" || sliceBudget == 0 || sliceBudget > workerGoToolLockMaxBudget {
		return
	}
	wrapper, lock, err := prepareWorkerGoTool(e.root, exe())
	if err != nil {
		fmt.Fprintln(os.Stderr, "worker go-toolexec setup:", err)
		return
	}
	e.workerGoToolExec = wrapper
	e.workerGoToolLock = lock
}

func prepareWorkerGoTool(root, targetExe string) (wrapperPath, lockPath string, err error) {
	root, err = canon(root)
	if err != nil {
		return "", "", err
	}
	guardDir := filepath.Join(root, "shell-guard")
	toolDir := filepath.Join(guardDir, "go-tool")
	for _, dir := range []string{guardDir, toolDir} {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", "", err
		}
		st, err := os.Lstat(dir)
		if err != nil {
			return "", "", err
		}
		if !st.IsDir() || st.Mode().Perm()&0o022 != 0 || owner(st) != os.Geteuid() {
			return "", "", fmt.Errorf("go-tool directory %s must be a real private directory owned by the executor user", dir)
		}
	}
	lockPath = filepath.Join(toolDir, "go-tool.lock")
	wrapperPath = filepath.Join(toolDir, goToolexecName)
	if hasWhitespace(wrapperPath) || hasWhitespace(lockPath) {
		return "", "", errors.New("go-tool paths must not contain whitespace for GOFLAGS")
	}
	fd, err := unix.Open(lockPath, unix.O_RDONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o400)
	if err != nil {
		return "", "", err
	}
	_ = unix.Close(fd)
	st, err := os.Lstat(lockPath)
	if err != nil {
		return "", "", err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 || owner(st) != os.Geteuid() {
		return "", "", errors.New("go-tool lock must be a regular file owned by the executor user")
	}
	tmp := filepath.Join(toolDir, fmt.Sprintf(".%s-%d", goToolexecName, os.Getpid()))
	defer os.Remove(tmp)
	_ = os.Remove(tmp)
	// A copy, not a link: Antigravity's sandbox shows this folder and hides the release folder a link would lead to.
	program, err := os.ReadFile(targetExe)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(tmp, program, 0o555); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmp, wrapperPath); err != nil {
		return "", "", err
	}
	return wrapperPath, lockPath, nil
}

func hasWhitespace(s string) bool {
	return strings.IndexFunc(s, unicode.IsSpace) >= 0
}

// splitGoFlags matches Go's cmd/internal/quoted.Split: whitespace separates tokens, and a single or
// double quote starts a quoted argument only at the beginning of a token (quotes inside an unquoted
// token such as -ldflags=-X=main.version=O'Reilly are literal).
func splitGoFlags(s string) ([]string, bool) {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	var fields []string
	for i := 0; i < len(s); {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '\'' || s[i] == '"' {
			q := s[i]
			i++
			start := i
			for i < len(s) && s[i] != q {
				i++
			}
			if i >= len(s) {
				return nil, false
			}
			fields = append(fields, s[start:i])
			i++
			continue
		}
		start := i
		for i < len(s) && !isSpace(s[i]) {
			i++
		}
		fields = append(fields, s[start:i])
	}
	return fields, true
}

func goFlagsHasToolexec(goflags string) bool {
	fields, ok := splitGoFlags(goflags)
	if !ok {
		return true // malformed quotes: do not modify GOFLAGS
	}
	for _, f := range fields {
		if f == "-toolexec" || f == "--toolexec" || strings.HasPrefix(f, "-toolexec=") || strings.HasPrefix(f, "--toolexec=") {
			return true
		}
	}
	return false
}

func goFlagsToolexec(goflags string) string {
	fields, ok := splitGoFlags(goflags)
	if !ok {
		return ""
	}
	for _, f := range fields {
		if v, ok := strings.CutPrefix(f, "-toolexec="); ok && v != "" {
			return v
		}
		if v, ok := strings.CutPrefix(f, "--toolexec="); ok && v != "" {
			return v
		}
	}
	return ""
}

func mergeGoFlagsToolexec(goflags, wrapper string) (string, bool) {
	if wrapper == "" || hasWhitespace(wrapper) || goFlagsHasToolexec(goflags) {
		return goflags, false
	}
	flag := "-toolexec=" + wrapper
	trimmed := strings.TrimSpace(goflags)
	if trimmed == "" {
		return flag, true
	}
	return trimmed + " " + flag, true
}

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	var val string
	var found bool
	for _, entry := range env {
		if v, ok := strings.CutPrefix(entry, prefix); ok {
			val, found = v, true
		}
	}
	return val, found
}

// effectiveGoFlags returns non-empty GOFLAGS from env, otherwise from the effective GOENV file
// (matching Go's cfg.Getenv, where an empty GOFLAGS="" still falls back to GOENV).
func effectiveGoFlags(env []string) string {
	if v, ok := envLookup(env, "GOFLAGS"); ok && v != "" {
		return v
	}
	return goEnvFileFlags(env)
}

func goEnvFilePath(env []string) string {
	if v, ok := envLookup(env, "GOENV"); ok {
		if v == "off" {
			return ""
		}
		if v != "" {
			return v
		}
	}
	if xdg, ok := envLookup(env, "XDG_CONFIG_HOME"); ok && filepath.IsAbs(xdg) {
		return filepath.Join(xdg, "go", "env")
	}
	if home, ok := envLookup(env, "HOME"); ok && home != "" {
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support", "go", "env")
		}
		return filepath.Join(home, ".config", "go", "env")
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "go", "env")
	}
	return ""
}

func goEnvFileFlags(env []string) string {
	path := goEnvFilePath(env)
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var out string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "GOFLAGS="); ok {
			// Go reads GOENV values verbatim without stripping quotes, because GOFLAGS uses
			// quotes to group spaces inside a single flag (e.g. "-gcflags=all=-N -l").
			out = v
		}
	}
	return out
}

func applyWorkerGoToolEnv(cmd *exec.Cmd, wrapper, lock string) {
	if wrapper == "" || lock == "" || hasWhitespace(wrapper) || hasWhitespace(lock) {
		return
	}
	existing := effectiveGoFlags(cmd.Env)
	merged, changed := mergeGoFlagsToolexec(existing, wrapper)
	if !changed {
		return
	}
	setEnv(cmd, "GOFLAGS", merged)
	if _, ok := envLookup(cmd.Env, goToolLockEnv); !ok {
		setEnv(cmd, goToolLockEnv, lock)
	}
}

func passWorkerGoToolEnv(cmd *exec.Cmd) {
	wrapper := goFlagsToolexec(os.Getenv("GOFLAGS"))
	lock := os.Getenv(goToolLockEnv)
	if wrapper == "" || filepath.Base(wrapper) != goToolexecName || lock == "" {
		return
	}
	applyWorkerGoToolEnv(cmd, wrapper, lock)
}

func trustedGoToolBindPaths(wrapper, lock string) (string, string, bool) {
	if wrapper == "" || lock == "" || !filepath.IsAbs(wrapper) || !filepath.IsAbs(lock) || hasWhitespace(wrapper) || hasWhitespace(lock) {
		return "", "", false
	}
	if filepath.Base(wrapper) != goToolexecName || filepath.Dir(wrapper) != filepath.Dir(lock) {
		return "", "", false
	}
	if dirSt, err := os.Lstat(filepath.Dir(lock)); err != nil || !dirSt.IsDir() || dirSt.Mode().Perm()&0o022 != 0 || !trustedMCPOwner(filepath.Dir(lock), dirSt, os.Geteuid()) {
		return "", "", false
	}
	if _, err := trustedMCPExecutable(wrapper); err != nil {
		return "", "", false
	}
	st, err := os.Lstat(lock)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o022 != 0 || !trustedMCPOwner(lock, st, os.Geteuid()) {
		return "", "", false
	}
	return wrapper, lock, true
}

// addAntigravityGoTool exposes the Go helper and the managed Node and pnpm directories to the terminal sandbox.
// The capability probe uses the same arguments. --add-dir can grant writes, so require the Linux outer guard.
func addAntigravityGoTool(cmd *exec.Cmd) {
	if runtime.GOOS != "linux" {
		return
	}
	flags, _ := envLookup(cmd.Env, "GOFLAGS")
	lock, _ := envLookup(cmd.Env, goToolLockEnv)
	wrapper, _, ok := trustedGoToolBindPaths(goFlagsToolexec(flags), lock)
	if dir := filepath.Dir(wrapper); ok && slices.ContainsFunc(installPaths(), func(p string) bool { return under(dir, p) }) {
		cmd.Args = append(cmd.Args, "--add-dir", dir)
	}
	path, _ := envLookup(cmd.Env, "PATH")
	for _, name := range []string{"node", "pnpm"} {
		for _, dir := range filepath.SplitList(path) {
			executable := filepath.Join(dir, name)
			if antigravityReleaseTool(executable) {
				cmd.Args = append(cmd.Args, "--add-dir", filepath.Dir(executable))
				break
			}
		}
	}
}

// antigravityReleaseTool is shared by launch and Linux web-build readiness. Require a canonical tool path
// below its own release tree so PATH aliases cannot expose a different folder.
func antigravityReleaseTool(executable string) bool {
	if !filepath.IsAbs(executable) {
		return false
	}
	dir := filepath.Dir(executable)
	guarded := slices.ContainsFunc(installPaths(), func(root string) bool {
		toolRoot := filepath.Join(root, harnessrelease.Tools.Dir, filepath.Base(executable))
		return filepath.Base(root) == "releases" && dir != toolRoot && under(dir, toolRoot)
	})
	if !guarded || canonPath(executable) != executable {
		return false
	}
	_, err := exec.LookPath(executable)
	return err == nil
}

func shouldLockGoTool(args []string) bool {
	if len(args) == 0 {
		return false
	}
	base := filepath.Base(args[0])
	if base != "compile" && base != "link" {
		return false
	}
	for _, arg := range args[1:] {
		if arg == "-V" || strings.HasPrefix(arg, "-V=") {
			return false
		}
	}
	return true
}

func runGoToolexec(args []string) error {
	if len(args) == 0 {
		return errors.New("fleet-go-toolexec requires a Go tool command")
	}
	tool := args[0]
	execDirect := func() error {
		return syscall.Exec(tool, args, os.Environ())
	}
	if !shouldLockGoTool(args) {
		return execDirect()
	}
	lockPath := os.Getenv(goToolLockEnv)
	if lockPath == "" {
		return execDirect()
	}
	// Open without O_CLOEXEC so the open file description (and its flock) stays held across
	// syscall.Exec by the compile/link process itself until that tool exits or is killed.
	fd, err := unix.Open(lockPath, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return execDirect()
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return execDirect()
	}
	// Default signal disposition stays active while waiting for flock so SIGINT/SIGTERM cancels immediately.
	for {
		err = unix.Flock(fd, unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		return err
	}
	// Observation only: no demand, so nothing waits for memory (worker_go_phase_linux.go).
	err = runGoPhase(args, fd, 0, goPhaseLog(), workSliceReading, 0)
	_ = unix.Close(fd)
	return err
}
