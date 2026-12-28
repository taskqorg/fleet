package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/sys/unix"

	"fleet/errtrack"
	"fleet/obs"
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
	_ = os.Remove(tmp)
	if err := os.Symlink(targetExe, tmp); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmp, wrapperPath); err != nil {
		_ = os.Remove(tmp)
		return "", "", err
	}
	return wrapperPath, lockPath, nil
}

func hasWhitespace(s string) bool {
	return strings.IndexFunc(s, unicode.IsSpace) >= 0
}

func goFlagsHasToolexec(goflags string) bool {
	for _, f := range strings.Fields(goflags) {
		if f == "-toolexec" || f == "--toolexec" || strings.HasPrefix(f, "-toolexec=") || strings.HasPrefix(f, "--toolexec=") {
			return true
		}
	}
	return false
}

func goFlagsToolexec(goflags string) string {
	for _, f := range strings.Fields(goflags) {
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

func applyWorkerGoToolEnv(cmd *exec.Cmd, wrapper, lock string) {
	if wrapper == "" || lock == "" || hasWhitespace(wrapper) || hasWhitespace(lock) {
		return
	}
	existing, _ := envLookup(cmd.Env, "GOFLAGS")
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
		if err := syscall.Exec(tool, args, os.Environ()); err != nil {
			return err
		}
		return nil
	}
	if !shouldLockGoTool(args) {
		return execDirect()
	}
	lockPath := os.Getenv(goToolLockEnv)
	if lockPath == "" {
		return execDirect()
	}
	fd, err := unix.Open(lockPath, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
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
	defer func() { _ = unix.Close(fd) }()

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	select {
	case sig := <-sigCh:
		_ = unix.Close(fd)
		exitWithSignal(sig)
	default:
	}

	cmd := obs.Command(tool, args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	errtrack.Go("go-toolexec.signal", func() {
		for {
			select {
			case sig := <-sigCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			case <-done:
				return
			}
		}
	})
	err = cmd.Wait()
	close(done)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			_ = unix.Close(fd)
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				exitWithSignal(ws.Signal())
			}
			os.Exit(exit.ExitCode())
		}
		return err
	}
	return nil
}

func exitWithSignal(sig os.Signal) {
	if s, ok := sig.(syscall.Signal); ok {
		signal.Reset(s)
		_ = syscall.Kill(os.Getpid(), s)
		os.Exit(128 + int(s))
	}
	os.Exit(1)
}
