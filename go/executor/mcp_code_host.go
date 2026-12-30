package main

// Code mode host functions (docs/designs/fleet-code-mode.md, host functions): the code server's side of sh, write and
// edit, each checked against the execution's grant. read, glob and grep run in the runtime (code_runtime.js).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/errtrack"
	"fleet/executor/supervise"
	"fleet/obs"
	"fleet/phaseadmission"
)

// sh runs one command for the code: bash -c in the worktree or cwd, under the execution's shell policy, with the code
// server's environment without FLEET_* (no run token, gateway URL or Access file). It returns the whole stdout and
// stderr; a non-zero exit is a result, not a failure. rt is the runtime that sent the call: once a reset stopped it, no
// new command starts for it.
func (s *codeServer) sh(rt *codeRuntime, arguments any) (any, *codeCallError) {
	return s.shInvocation(rt, arguments, "", "")
}

func (s *codeServer) shInvocation(rt *codeRuntime, arguments any, namespace, callID string) (any, *codeCallError) {
	// sh(cmd, {cwd, timeoutMs, args}); a field of another type reads as its zero value.
	args := typed[struct {
		Command   string      `json:"command"`
		Cwd       string      `json:"cwd"`
		Args      []jsonValue `json:"args"`
		TimeoutMs jsonValue   `json:"timeoutMs"`
	}](arguments)
	command := args.Command
	if strings.TrimSpace(command) == "" {
		return nil, callError("error", "bad-arguments", "command required")
	}
	dir := s.spec.Dir
	cwd := args.Cwd
	if cwd == "" {
		cwd = dir
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(dir, cwd)
	}
	s.mu.Lock()
	if s.closed || rt != nil && (rt.stopped || rt.gone) {
		s.mu.Unlock()
		return nil, callError("error", "job-ended", "the runtime was reset or the code server is stopping")
	}
	tmp, err := s.shellTmp()
	s.mu.Unlock()
	if err != nil {
		return nil, callError("error", "sandbox", err.Error())
	}
	policy := s.spec.Shell
	tool := codeHeavyTool(command)
	if tool == "scratch-pg" && policy != nil && policy.Sandbox {
		return nil, callError("error", "sandbox", "scratch PostgreSQL requires Unix sockets; use the native Fleet shell")
	}
	var argsList []string
	for _, raw := range args.Args {
		value, ok := valStr(raw)
		if !ok {
			return nil, callError("error", "bad-arguments", "args must contain strings")
		}
		argsList = append(argsList, value)
	}
	modeDir := ""
	if tool == "" && policy != nil && policy.Sandbox && runtime.GOOS == "linux" &&
		os.Getenv("FLEET_HEAVY_CONTROL") != "" && os.Getenv(heavyGoShimEnv) != "" {
		var closeMode func()
		modeDir, closeMode, err = codeGoMode()
		if err == nil {
			defer closeMode()
		}
	}
	argv, err := shellArgv(policy, s.spec.Sandbox, cwd, tmp, command, argsList, modeDir)
	if err != nil {
		return nil, callError("error", "sandbox", err.Error())
	}
	lease, release, err := os.Pipe()
	if err != nil {
		return nil, callError("error", "sh-start", err.Error())
	}
	defer lease.Close()
	defer release.Close()
	filterArg := "none"
	files := []*os.File{lease}
	if policy != nil && policy.Sandbox {
		filter, err := shellSocketFilter()
		if err != nil {
			return nil, callError("error", "sandbox", err.Error())
		}
		if filter != nil {
			defer filter.Close()
			files = append(files, filter)
			filterArg = "seccomp"
			argv = slices.Insert(argv, 1, "--seccomp", "3")
		}
	}
	cmd := obs.Command(exe(), append([]string{"code-shell", filterArg}, argv...)...)
	cmd.ExtraFiles = files
	cmd.Dir = cwd
	cmd.Env = shellEnv(s.spec.Env, policy)
	if modeDir != "" {
		setEnv(cmd.Cmd, codeGoModeEnv, modeDir)
	}
	launchCtx := context.Background()
	var holder heavyCommandClient
	var ticket *phaseadmission.Ticket
	if tool != "" && os.Getenv("FLEET_HEAVY_CONTROL") != "" {
		var cancel context.CancelFunc
		launchCtx, cancel = context.WithCancel(launchCtx)
		defer cancel()
		if rt != nil && rt.dead != nil {
			waitCtx := launchCtx
			errtrack.Go("code.heavy-request", func() {
				select {
				case <-rt.dead:
					cancel()
				case <-waitCtx.Done():
				}
			})
		}
		var reply heavyLocalReply
		var socket *net.UnixConn
		if namespace == "" {
			reply, socket, err = askHeavyLocal(launchCtx, tool)
		} else {
			if callID == "" || callID == "null" {
				return nil, callError("error", "heavy-admission", "missing Code Mode call identity")
			}
			invocation := heavyInvocation{
				ID:         fmt.Sprintf("%x", sha256.Sum256([]byte(namespace+"\x1f"+callID))),
				Generation: 1,
			}
			output, _ := envLookup(cmd.Env, "FLEET_OUTPUT_DIR")
			record := heavyInvocationOutputPath(output, invocation)
			if record == "" {
				return nil, callError("error", "heavy-admission", "missing Code Mode invocation receipt directory")
			}
			if err := recordExclusiveReceipt(record, invocation); err != nil {
				if !errors.Is(err, os.ErrExist) {
					return nil, callError("error", "heavy-admission", err.Error())
				}
				invocation.Recover = true
			}
			reply, socket, err = askHeavyInvocation(launchCtx, tool, invocation)
			if err == nil && invocation.Recover {
				defer socket.Close()
				return M{"state": reply.State, "launch": reply.Launch}, nil
			}
		}
		if err != nil {
			return nil, callError("error", "heavy-admission", err.Error())
		}
		defer socket.Close()
		ticket = reply.Ticket
		if ticket == nil {
			setEnv(cmd.Cmd, "FLEET_HEAVY_CONTROL", "")
		} else {
			var endLease func()
			launchCtx, endLease = observeHeavyOwner(launchCtx, socket, ticket)
			defer endLease()
			db, err := openHeavyCommandJournal(reply.Journal)
			if err != nil {
				return nil, callError("error", "heavy-admission", err.Error())
			}
			defer db.Close()
			holder = heavyCommandClient{slice: reply.Slice, scopeProperties: reply.ScopeProperties,
				journal: heavyCommandJournal{db: db, path: reply.Journal, enabled: true}}
			setEnv(cmd.Cmd, "FLEET_HEAVY_COMMAND_KIND", tool)
			if _, err := holder.scopeCommand(launchCtx, *ticket, cmd.Cmd); err != nil {
				return nil, callError("error", "heavy-admission", err.Error())
			}
		}
	}
	if s.spec.GitEnv != nil {
		gitApply(cmd.Cmd, *s.spec.GitEnv)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// The group is killed when the command exits. ponytail: 1 s for a child that left the group (setsid) and keeps the
	// output open; then the output is closed and the call returns.
	cmd.WaitDelay = time.Second
	var deadline time.Duration
	if ms, ok := num(args.TimeoutMs.V); ok && ms > 0 && ms < 1e12 { // beyond 30 years: no timeout, not an overflow
		deadline = time.Duration(ms * float64(time.Millisecond))
	}
	s.mu.Lock()
	if s.closed || rt != nil && (rt.stopped || rt.gone) { // a reset or a dead runtime: nobody gets the result
		s.mu.Unlock()
		return nil, callError("error", "job-ended", "the runtime was reset or the code server is stopping")
	}
	// What the command left running in its group is killed when it exits, before the reap (supervise.Spawn).
	p, err := supervise.Spawn(supervise.Spec{Cmd: cmd.Cmd, Context: launchCtx, Deadline: deadline, KillLeftovers: true})
	if err != nil {
		s.mu.Unlock()
		return nil, callError("error", "sh-start", err.Error())
	}
	s.procs[p] = true
	s.mu.Unlock()
	p.Wait()
	if ticket != nil && launchCtx.Err() != nil {
		if err := holder.stopLocalScope(*ticket); err != nil {
			fmt.Fprintln(os.Stderr, "code shell admission cleanup:", err)
		}
	}
	s.mu.Lock()
	delete(s.procs, p)
	s.mu.Unlock()
	r := M{"code": nil, "stdout": stdout.String(), "stderr": stderr.String()}
	if st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && st.Signaled() {
		r["signal"] = st.Signal().String()
		if p.TimedOut() { // a command that ended by itself just before the timer is no timeout
			r["timedOut"] = true
		}
	} else {
		r["code"] = cmd.ProcessState.ExitCode()
	}
	return r, nil
}

// Only literal standard entry points can be classified before the shell is
// launched. The sandbox and its socket filter stay in the original argv.
func codeHeavyTool(command string) string {
	if strings.ContainsAny(command, ";&|<>\n\r`$'\"\\(){}*?[]~#") {
		return ""
	}
	args := strings.Fields(command)
	if len(args) > 1 && (args[0] == "bash" || args[0] == "/bin/bash") {
		script := strings.TrimPrefix(args[1], "./")
		if script == "scripts/check.sh" || script == "scripts/check-scratch.sh" {
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return ""
	}
	switch strings.TrimPrefix(args[0], "./") {
	case "go":
		if heavyGoBuild(args[1:]) {
			return "go"
		}
	case "scripts/check.sh":
		if len(args) == 1 || slices.Contains([]string{"go", "go-test", "smoke", "all"}, args[1]) {
			return "scratch-pg"
		}
		if args[1] == "go-build" {
			return "go"
		}
	case "scripts/check-scratch.sh":
		if len(args) > 1 && args[1] == "--pg" {
			return "scratch-pg"
		}
		if len(args) > 1 && args[1] == "--" {
			return "go"
		}
	}
	return ""
}

// codeShellGuardian owns the shell group and kills it when the server's lease closes, including after SIGKILL.
func codeShellGuardian(args []string) error {
	if len(args) < 2 || syscall.Getpgrp() != os.Getpid() {
		return errors.New("code shell requires its own process group and control pipe")
	}
	lease := os.NewFile(3, "shell lifetime")
	defer lease.Close()
	syscall.CloseOnExec(3)
	errtrack.Go("code-shell.lease", func() {
		io.Copy(io.Discard, lease)
		syscall.Kill(-os.Getpid(), syscall.SIGKILL)
	})
	cmd := obs.Command(args[1], args[2:]...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if args[0] == "seccomp" {
		filter := os.NewFile(4, "shell seccomp")
		defer filter.Close()
		syscall.CloseOnExec(4)
		cmd.ExtraFiles = []*os.File{filter}
	}
	// The shell stays in this guardian's group, which the lease's end kills.
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd.Cmd, SameGroup: true})
	if err == nil {
		err = proc.Wait()
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			return err
		}
		st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
		if ok && st.Signaled() {
			sig := st.Signal()
			signal.Reset(sig)
			syscall.Kill(os.Getpid(), sig)
			os.Exit(128 + int(sig))
		}
		os.Exit(cmd.ProcessState.ExitCode())
	}
	return nil
}

// shellEnv is a command's environment: the code server's, without the run token, gateway URL, Access file and MCP owner
// (FLEET_RUN_TOKEN, FLEET_GATEWAY_URL, FLEET_CF_ACCESS_FILE, FLEET_MCP_* except the admission owner's PID pin), plus
// the execution's own variables, USER and LOGNAME as the harness has them, and TMPDIR=/tmp in a Linux sandbox.
func shellEnv(extra map[string]string, policy *codeShell) []string {
	linuxSandbox := runtime.GOOS == "linux" && policy != nil && policy.Sandbox
	scopedTool := policy != nil && policy.ToolDir != ""
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return k == "FLEET_RUN_TOKEN" || k == "FLEET_GATEWAY_URL" || k == "FLEET_CF_ACCESS_FILE" || strings.HasPrefix(k, "FLEET_MCP_") && k != mcpOwnerPIDKey ||
			k == "PATH" && scopedTool ||
			linuxSandbox && k == "TMPDIR"
	})
	if scopedTool {
		path := nativeToolPath(policy.ToolDir, os.Getenv("PATH"))
		if shim := os.Getenv(heavyGoShimEnv); shim != "" {
			path = nativeToolPath(shim, path)
		}
		env = append(env, "PATH="+path)
	}
	if linuxSandbox {
		env = append(env, "TMPDIR=/tmp")
	}
	if u, err := user.Current(); err == nil {
		for _, k := range []string{"USER", "LOGNAME"} {
			if os.Getenv(k) == "" {
				env = append(env, k+"="+u.Username)
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(extra)) {
		if v := extra[k]; strings.HasPrefix(k, "FLEET_") && v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// shellTmp is the code server's private /tmp for Linux sh commands, made on first use and kept for the execution, so
// one command's /tmp files reach the next; nil elsewhere. The caller holds s.mu.
func (s *codeServer) shellTmp() (string, error) {
	if runtime.GOOS != "linux" || s.spec.Shell == nil || !s.spec.Shell.Sandbox || s.spec.Shell.ReadOnly {
		return "", nil
	}
	if s.tmp == "" {
		d, err := os.MkdirTemp("", "fleet-code-tmp-")
		if err != nil {
			return "", err
		}
		s.tmp = d
	}
	return s.tmp, nil
}

// darwinShellProfile is the macOS sandbox for sh, deny-default as Codex's seatbelt policy: processes, reads, writes
// only under the write roots, the system services ordinary commands need (user lookup, notifications, logging), no
// other Mach service (so no launchd job or app runs outside the sandbox for it), signals only inside the sandbox, and
// network (IP and the DNS socket, no other Unix socket) only when the policy has it.
func darwinShellProfile(roots, protected, hidden, visible []string, network bool) string {
	return darwinShellProfileDeny(roots, protected, hidden, visible, network, privateFolders())
}

// darwinShellProfileDeny: darwinShellProfile with the private folders given; they are refused after every allow.
func darwinShellProfileDeny(roots, protected, hidden, visible []string, network bool, private []string) string {
	q := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace
	var b strings.Builder
	b.WriteString("(version 1)(deny default)(allow process-exec)(allow process-fork)(allow signal (target same-sandbox))" +
		"(allow process-info* (target same-sandbox))(allow file-read*)(allow sysctl-read)(allow user-preference-read)" +
		"(allow ipc-posix-sem)(allow ipc-posix-shm-read-data ipc-posix-shm-read-metadata)(allow pseudo-tty)" +
		`(allow iokit-open (iokit-registry-entry-class "RootDomainUserClient"))` +
		`(allow file-write-data file-ioctl (literal "/dev/null") (literal "/dev/zero") (literal "/dev/dtracehelper") (regex #"^/dev/tty") (regex #"^/dev/fd/"))` +
		`(allow file-read* file-write* file-ioctl (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+"))` +
		`(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo") (global-name "com.apple.system.opendirectoryd.membership")` +
		` (global-name "com.apple.system.notification_center") (global-name "com.apple.logd") (global-name "com.apple.system.logger")` +
		` (global-name "com.apple.sysmond") (global-name "com.apple.bsd.dirhelper") (global-name "com.apple.securityd.xpc"))`)
	for _, h := range hidden {
		b.WriteString(`(deny file-read* (subpath "` + q(h) + `"))`)
	}
	if len(hidden) > 0 && len(visible) > 0 {
		b.WriteString("(allow file-read*")
		for _, v := range visible {
			b.WriteString(` (subpath "` + q(v) + `")`)
		}
		b.WriteString(")")
	}
	if len(roots) > 0 {
		b.WriteString("(allow file-write*")
		for _, r := range roots {
			b.WriteString(` (subpath "` + q(r) + `")`)
		}
		b.WriteString(")")
	}
	for _, g := range protected { // in any case: macOS file systems ignore it, so .GIT is the same directory
		b.WriteString(`(deny file-write* (subpath "` + q(g) + `") (regex #"^` + strings.ReplaceAll(regexp.QuoteMeta(filepath.Dir(g)), `"`, `.`) + `/\.[Gg][Ii][Tt](/|$)"))`)
	}
	if network {
		b.WriteString(`(allow network-outbound (remote ip) (literal "/private/var/run/mDNSResponder"))(allow network-inbound (local ip))(allow system-socket)` +
			`(allow mach-lookup (global-name "com.apple.dnssd.service") (global-name "com.apple.SystemConfiguration.configd")` +
			` (global-name "com.apple.SystemConfiguration.DNSConfiguration") (global-name "com.apple.networkd") (global-name "com.apple.trustd")` +
			` (global-name "com.apple.trustd.agent") (global-name "com.apple.SecurityServer") (global-name "com.apple.ocspd"))`)
	}
	b.WriteString(privateDenyProfile(private))
	b.WriteString(installWriteDeny())
	return b.String()
}

// shellArgv is the sh command: bash -c, unsandboxed for a harness whose own shell has no sandbox (Claude), else in an OS
// sandbox that reads files, writes only the policy's write roots and the temporary directories (nothing for a read-only
// start), signals only inside itself, reaches no host Unix socket, and has network only when the policy says so. A write
// root's .git stays read-only unless another write root lies inside it, as in Codex. tmp is the private /tmp on Linux.
func shellArgv(policy *codeShell, sandbox, cwd, tmp, command string, args []string, modeDir ...string) ([]string, error) {
	bash := "/bin/bash"
	if !isFile(bash) {
		bash = "/bin/sh"
	}
	run := append([]string{bash, "-c", command, "fleet-code"}, args...)
	if policy == nil {
		return run, nil
	}
	if err := requireInstallSet(); err != nil {
		return nil, err
	}
	if !policy.Sandbox {
		// Claude's sh has no shell sandbox; on macOS the private folders are still refused, by this one sandbox-exec.
		if folders := privateFolders(); len(folders) > 0 {
			return append([]string{"/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)" + privateDenyProfile(folders) + exceptionWriteDeny(selfPath, codeSpecPath) + installWriteDeny()}, run...), nil
		}
		if runtime.GOOS == "linux" { // the install paths read-only; without bwrap the shell is refused, never unguarded
			if !bwrapGuardOK() {
				return nil, errors.New("sh refused: bwrap cannot start, so the trusted install paths cannot be guarded")
			}
			guard, err := bwrapGuardArgs(selfPath, codeSpecPath)
			if err != nil {
				return nil, err
			}
			bwrap, err := bwrapPath()
			if err != nil {
				return nil, err
			}
			return append(append([]string{bwrap}, guard...), run...), nil
		}
		return run, nil
	}
	network, readOnly := policy.Network, policy.ReadOnly
	pinned := policy.Pinned
	paths := func(list []string, fixed bool) ([]string, error) {
		var out []string
		for _, p := range list {
			if p != "" {
				c, err := canon(p)
				if fixed && (err != nil || c != p) {
					return nil, errors.New("shell sandbox grant path changed")
				}
				if err == nil && !slices.Contains(out, c) {
					out = append(out, c)
				}
			}
		}
		return out, nil
	}
	// hide: the executor's data directory (run files with run tokens, MCP sockets), unreadable but for the read roots, the
	// write roots and a HOME inside it (a harness home: its Git configuration).
	hide, err := paths(policy.Hide, pinned)
	if err != nil {
		return nil, err
	}
	read, err := paths(policy.Read, pinned)
	if err != nil {
		return nil, err
	}
	if home, err := canon(os.Getenv("HOME")); err == nil && os.Getenv("HOME") != "" &&
		(slices.ContainsFunc(hide, func(h string) bool { return under(home, h) }) || runtime.GOOS == "linux" && under(home, "/tmp")) {
		read = append(read, home)
	}
	var roots []string // none for a read-only start, not even the temporary directories
	if !readOnly {
		roots, err = paths(policy.Write, pinned)
		if err != nil {
			return nil, err
		}
		if runtime.GOOS == "darwin" { // on Linux /tmp is private and TMPDIR points there
			temps, _ := paths([]string{os.Getenv("TMPDIR"), "/private/tmp"}, false)
			for _, r := range temps {
				if !slices.Contains(roots, r) {
					roots = append(roots, r)
				}
			}
		}
	}
	var protected []string
	for _, r := range roots {
		g := filepath.Join(r, ".git")
		if _, err := os.Lstat(g); err == nil && !slices.ContainsFunc(roots, func(o string) bool { return under(o, g) }) {
			protected = append(protected, g)
		}
	}
	switch runtime.GOOS {
	case "darwin":
		// The executor's data directory (run files with run tokens, MCP sockets) is unreadable except the read and write
		// roots in it, as on Linux.
		return append([]string{sandbox, "-p", darwinShellProfile(roots, protected, hide, append(read, roots...), network)}, run...), nil
	case "linux":
		argv := []string{sandbox, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc"}
		// Hide host runtime files and executor secrets. shellSocketFilter blocks Unix sockets independently of their
		// filesystem location or the network namespace.
		hidden := []string{"/run"}
		if st, err := os.Lstat("/var/run"); err == nil && st.Mode()&os.ModeSymlink == 0 {
			hidden = append(hidden, "/var/run")
		}
		if x := os.Getenv("XDG_RUNTIME_DIR"); x != "" && !under(x, "/run") {
			if st, err := os.Stat(x); err == nil && st.IsDir() {
				hidden = append(hidden, x)
			}
		}
		hidden = append(hidden, hide...)
		for _, h := range hidden {
			argv = append(argv, "--tmpfs", h)
		}
		if tmp != "" {
			argv = append(argv, "--bind", tmp, "/tmp")
		} else {
			argv = append(argv, "--tmpfs", "/tmp")
		}
		if network { // the resolver file may live under /run (systemd-resolved)
			if r, err := filepath.EvalSymlinks("/etc/resolv.conf"); err == nil && under(r, "/run") {
				argv = append(argv, "--ro-bind", r, r)
			}
		}
		for _, r := range read { // read roots under a hidden directory stay readable
			argv = append(argv, "--ro-bind", r, r)
		}
		for _, r := range roots {
			argv = append(argv, "--bind", r, r)
		}
		for _, g := range protected {
			argv = append(argv, "--ro-bind", g, g)
		}
		guarded, err := verifiedInstallPaths()
		if err != nil {
			return nil, err
		}
		for _, p := range guarded { // after the write roots: a root in or over an install path stays read-only there
			if slices.ContainsFunc(hide, func(h string) bool { return under(p, h) }) {
				continue // hidden with its data directory: binding it would show its files
			}
			argv = append(argv, "--ro-bind", p, p)
		}
		if wrapper, lock, ok := trustedGoToolBindPaths(goFlagsToolexec(os.Getenv("GOFLAGS")), os.Getenv(goToolLockEnv)); ok {
			argv = append(argv, "--ro-bind", wrapper, wrapper, "--ro-bind", lock, lock)
		}
		if shim := os.Getenv(heavyGoShimEnv); shim != "" && os.Getenv("FLEET_HEAVY_CONTROL") != "" {
			// Expose the launcher file under the private /tmp, never its owner socket or directory.
			argv = append(argv, "--ro-bind", exe(), filepath.Join(shim, "go"))
		}
		if len(modeDir) > 0 && modeDir[0] != "" {
			argv = append(argv, "--ro-bind", modeDir[0], modeDir[0])
		}
		if readOnly {
			argv = append(argv, "--remount-ro", "/tmp")
		}
		argv = append(argv, "--unshare-ipc", "--unshare-pid", "--die-with-parent", "--new-session")
		if !network {
			argv = append(argv, "--unshare-net")
		}
		return append(append(argv, "--chdir", cwd), run...), nil
	}
	return nil, errors.New("no shell sandbox on " + runtime.GOOS)
}

// codeFileMu makes each write and edit one step: an edit's read and write never interleave with another's.
var codeFileMu sync.Mutex

// resolveIn follows the symlinks of rel inside the worktree real, as the native Write tool does: the result has none
// left, or the path leaves the worktree (an error).
func resolveIn(real, rel string) (string, error) {
	for hops := 0; ; {
		parts := strings.Split(rel, "/")
		changed := false
		for i := range parts {
			at := filepath.Join(append([]string{real}, parts[:i+1]...)...)
			st, err := os.Lstat(at)
			if err != nil {
				break // not there yet: write creates it
			}
			if st.Mode()&os.ModeSymlink == 0 {
				continue
			}
			if hops++; hops > 40 {
				return "", errors.New(rel + ": too many symlinks")
			}
			target, err := os.Readlink(at)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(at), target)
			}
			if c, err := canon(filepath.Dir(target)); err == nil { // the real spelling (/var is /private/var on macOS)
				target = filepath.Join(c, filepath.Base(target))
			}
			next, err := worktreePath(real, filepath.Join(append([]string{target}, parts[i+1:]...)...))
			if err != nil {
				return "", err
			}
			rel, changed = next, true
			break
		}
		if !changed {
			return rel, nil
		}
	}
}

// codeFile serves write and edit inside the worktree dir. It resolves the path's symlinks inside the worktree, then
// walks it by directory handle (os.Root), checking that no component became a symlink meanwhile and comparing each
// directory, and the file, with the worktree's .git by file identity: no symlink, other spelling (macOS ignores case)
// or concurrent rename reaches .git. The file itself is opened without following a symlink.
func codeFile(dir, tool string, arguments any) (any, *codeCallError) {
	// write(path, text) and edit(path, old, new, {all}); a field of another type reads as its zero value.
	args := typed[struct {
		Path string `json:"path"`
		Text string `json:"text"`
		Old  string `json:"old"`
		New  string `json:"new"`
		All  bool   `json:"all"`
	}](arguments)
	codeFileMu.Lock()
	defer codeFileMu.Unlock()
	real, err := canon(dir)
	if err != nil {
		return nil, callError("error", "io", err.Error())
	}
	rel, err := worktreePath(dir, args.Path)
	if err == nil {
		rel, err = resolveIn(real, rel)
	}
	if err != nil {
		return nil, callError("error", "outside-worktree", err.Error())
	}
	for _, p := range installPaths() { // a trusted install folder whose canonical place lies inside the worktree
		if reachesInstall(filepath.Join(real, rel), p) {
			return nil, callError("error", "trusted-path", "the trusted install paths are not writable from code mode")
		}
	}
	old := args.Old
	if tool == "edit" && old == "" {
		return nil, callError("error", "bad-arguments", "old required")
	}
	fail := func(err error) (any, *codeCallError) {
		if strings.Contains(err.Error(), "path escapes") {
			return nil, callError("error", "outside-worktree", err.Error())
		}
		return nil, callError("error", "io", err.Error())
	}
	root, err := os.OpenRoot(real)
	if err != nil {
		return fail(err)
	}
	defer root.Close()
	cur := root
	defer func() {
		if cur != root {
			cur.Close()
		}
	}()
	git, gitErr := cur.Lstat(".git")
	isGit := func(st os.FileInfo) bool { return gitErr == nil && os.SameFile(st, git) }
	if d := filepath.Dir(rel); d != "." {
		for _, c := range strings.Split(d, "/") {
			if tool == "write" {
				if err := cur.Mkdir(c, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
					return fail(err)
				}
			}
			next, err := cur.OpenRoot(c)
			if err != nil {
				return fail(err)
			}
			opened, err := next.Stat(".")
			link, lerr := cur.Lstat(c) // after the open: a component swapped for a symlink in between does not match
			if cur != root {
				cur.Close()
			}
			cur = next
			if err != nil || lerr != nil || link.Mode()&os.ModeSymlink != 0 || !os.SameFile(opened, link) {
				return nil, callError("error", "outside-worktree", rel+" changed while it was written")
			}
			if isGit(opened) {
				return nil, callError("error", "outside-worktree", rel+" is under .git")
			}
		}
	}
	// The new contents go to a temporary file renamed over the name: readers never see a half-written file, a failed
	// write keeps the old contents, and a hard link (to a file in .git, say) keeps its contents.
	name := filepath.Base(rel)
	mode := os.FileMode(0o644)
	var b []byte
	// Open without waiting on a FIFO. Only regular files pass the check below.
	if f, err := cur.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil {
		st, err := f.Stat()
		if err == nil && isGit(st) {
			err = errors.New(rel + " is .git")
		}
		if err == nil && !st.Mode().IsRegular() {
			err = errors.New(rel + " is not a regular file")
		}
		if err == nil {
			mode = st.Mode().Perm()
			if tool == "edit" {
				b, err = io.ReadAll(f)
			}
		}
		f.Close()
		if err != nil {
			return fail(err)
		}
	} else if tool == "edit" || !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	data := []byte(args.Text)
	replaced := 0
	if tool == "edit" {
		replaced = strings.Count(string(b), old)
		switch {
		case replaced == 0:
			return nil, callError("error", "not-found", "old does not occur in "+rel)
		case replaced > 1 && !args.All:
			return nil, callError("error", "not-unique", fmt.Sprintf("old occurs %d times in %s: pass {all: true} or a longer old", replaced, rel))
		}
		data = []byte(strings.ReplaceAll(string(b), old, args.New))
	}
	tmp := fmt.Sprintf(".fleet-%d.tmp", time.Now().UnixNano()) // short: any legal name stays legal beside it
	f, err := cur.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return fail(err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode) // the umask narrowed the create
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// Resolve the destination again from the worktree at publication. A renamed directory handle cannot
		// serve as the authority for the final path.
		relTmp := filepath.Join(filepath.Dir(rel), tmp)
		staged, stageErr := cur.Lstat(tmp)
		atPath, pathErr := root.Lstat(relTmp)
		dir := filepath.Join(real, filepath.Dir(rel))
		resolved, resolveErr := canon(dir)
		if stageErr != nil || pathErr != nil || resolveErr != nil || resolved != dir || !os.SameFile(staged, atPath) {
			cur.Remove(tmp)
			return nil, callError("error", "outside-worktree", rel+" changed while it was written")
		}
		err = root.Rename(relTmp, rel)
	}
	if err != nil {
		cur.Remove(tmp)
		return fail(err)
	}
	if tool == "edit" {
		return M{"path": rel, "replaced": replaced}, nil
	}
	return M{"path": rel, "bytes": len(data)}, nil
}

// worktreePath is p relative to the worktree dir; a path outside it, the worktree itself or one under .git is refused.
func worktreePath(dir, p string) (string, error) {
	if p == "" {
		return "", errors.New("path required")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	p = filepath.Clean(p)
	bases := []string{filepath.Clean(dir)}
	if c, err := canon(dir); err == nil {
		bases = append(bases, c)
	}
	for _, b := range bases {
		if rel, err := filepath.Rel(b, p); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
			// Any .git, a nested repository's (submodule) too, in any case: macOS file systems ignore it.
			if slices.ContainsFunc(strings.Split(rel, "/"), func(c string) bool { return strings.EqualFold(c, ".git") }) {
				return "", errors.New(rel + " is under .git")
			}
			return rel, nil
		}
	}
	return "", errors.New(p + " is outside the working directory")
}
