// review_run: a reviewer of an exact head runs commands on that head, in a closed copy without network
// (docs/designs/fleet-conversations.md, "Commands of a reviewer"). It runs in the Fleet MCP server, outside the
// harness's own read-only sandbox, and starts no Fleet run.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"

	goversion "go/version"

	"golang.org/x/mod/modfile"
)

const (
	// reviewRunMemory: the most memory one command may use. No run has a limit of its own to take over: the host limits
	// only all runs together, and a test must not take that from the others. A cold build and
	// all tests of the coordinator with their PostgreSQL peak at 2.5 GB.
	reviewRunMemory = 4 << 30
	// reviewRunWait: env_exec's longest bound. Go ends a test itself after ten minutes.
	reviewRunWait = time.Hour
	goProxy       = "https://proxy.golang.org"
)

// reviewRunSpec is what the launch hands to the Fleet MCP server of a reviewer that may run commands.
type reviewRunSpec struct {
	Head string `json:"head"`
	// Root is the executor's data directory, for the run marker.
	Root string `json:"root"`
	// Modules is the project's Go module cache in download form, which writers fill: every module read from it is
	// checked like one from the network.
	Modules string `json:"modules"`
	// Repo is the repository's address on github.com, "" for any other: only a public repository may fetch.
	Repo string `json:"repo"`
	// GoToolExec and GoToolLock carry the host Go compile/link serializer when fleetwork.slice is memory-constrained.
	GoToolExec string `json:"goToolExec,omitempty"`
	GoToolLock string `json:"goToolLock,omitempty"`
}

// reviewRunOS is a variable only for the tests.
var reviewRunOS = runtime.GOOS

// reviewRunFor returns the spec for a start that gets review_run, else nil: a Codex or Claude reviewer of an exact pushed
// head on a Linux host. Whether the sandbox starts there is for the copy's own check to say (prepare), not for a list of
// hosts. A writer has no exact head, and a bot conversation or a fork is no review of its own.
func (e *executor) reviewRunFor(harness string, sp contract.StartPayload, project contract.ProjectContext, repo *contract.ProjectRepo) *reviewRunSpec {
	if harness != "codex" && harness != "claude" || reviewRunOS != "linux" || !exactHeadReview(sp, project) || len(sp.Fork) > 0 ||
		sp.BotConversation != nil && *sp.BotConversation {
		return nil
	}
	spec := &reviewRunSpec{
		Head:       *project.Worktree.BaseRef,
		Root:       e.root,
		GoToolExec: e.workerGoToolExec,
		GoToolLock: e.workerGoToolLock,
	}
	if cache, err := projectCacheRoot(e.root, str0(sp.ProjectId)); err == nil {
		spec.Modules = filepath.Join(cache, "modules", "cache", "download")
	}
	if repo != nil {
		ref, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
		if ok && ref.Provider == "github" && ref.Host == "github.com" {
			spec.Repo = "https://github.com/" + ref.Slug
		}
	}
	return spec
}

// reviewCopy is one execution's closed copy, under the run's TMPDIR: the executor removes it with the run.
type reviewCopy struct {
	reviewRunSpec
	execution, dir string
	work, goroot   string
	files, ready   bool
	runs           int
}

var reviewCopies struct {
	sync.Mutex // one command at a time: they share the copy and the host's memory
	copy       *reviewCopy
}

func reviewRunCall(c *delegationContext, q any) (any, error) {
	command := typed[struct {
		Command string `json:"command"`
	}](q).Command
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command required")
	}
	reviewCopies.Lock()
	defer reviewCopies.Unlock()
	execution, _ := c.execution()
	r := reviewCopies.copy
	if r == nil || r.execution != execution {
		dir, err := os.MkdirTemp(str0(c.TempDir), "review-run-")
		if err != nil {
			return nil, err
		}
		r = &reviewCopy{reviewRunSpec: *c.Review, execution: execution, dir: dir, work: str0(c.Workdir)}
		reviewCopies.copy = r
	}
	return mcpText(r.answer(command), nil), nil
}

// answer runs the command. "not run" says that the command proves nothing, for a reason of the host and not of the
// change; it is no tool error.
func (r *reviewCopy) answer(command string) M {
	if err := r.prepare(); err != nil {
		return M{"status": "not run", "reason": err.Error()}
	}
	out, code, err := r.closedCommand(command, true)
	if err != nil {
		return M{"status": "not run", "reason": err.Error(), "output": out}
	}
	reply := M{"status": "ran", "head": r.Head, "exitCode": code, "output": out}
	if postgresBin() == "" {
		reply["note"] = "This host has no PostgreSQL programs: tests that need PostgreSQL skip, and go test still prints ok."
	}
	return reply
}

func (r *reviewCopy) at(name string) string { return filepath.Join(r.dir, name) }

// prepare makes the copy once. A failed step is tried again at the next call, which keeps what is already there.
func (r *reviewCopy) prepare() error {
	if r.ready {
		return nil
	}
	for _, d := range []string{"src", "modules", "build", "fetch", "home", "tmp"} {
		if err := os.MkdirAll(r.at(d), 0o700); err != nil {
			return err
		}
	}
	if !r.files {
		if err := r.checkout(); err != nil {
			return fmt.Errorf("the copy of %s could not be made: %w", r.Head, err)
		}
		r.files = true
	}
	if err := r.goModules(); err != nil {
		return err
	}
	if out, code, err := r.closed("true"); err != nil || code != 0 {
		return fmt.Errorf("the sandbox does not start on this host: %v %s", err, strings.TrimSpace(out))
	}
	r.ready = true
	return nil
}

// checkout writes the files of the head from an empty repository that borrows the checkout's objects (borrowObjects):
// no configuration, attributes or replace refs of the host's shared checkout, and no .git in the copy.
func (r *reviewCopy) checkout() error {
	repo := r.at("repo")
	if err := removeTree(repo); err != nil {
		return err
	}
	if err := borrowObjects(r.work, repo); err != nil {
		return err
	}
	_, err := r.git("--work-tree="+r.at("src"), "-c", "core.bare=false", "checkout", "--quiet", "--force", r.Head, "--", ".")
	return err
}

func (r *reviewCopy) git(args ...string) (string, error) {
	c := hardenedGit(append([]string{"--git-dir=" + r.at("repo")}, args...)...)
	c.Env = append(c.Env, "GIT_ATTR_NOSYSTEM=1", "GIT_NO_REPLACE_OBJECTS=1")
	c.Dir = r.at("src")
	out, err := c.Output()
	return string(out), err
}

// officialGo is the form of a released Go version; any other toolchain name in go.mod is refused.
var officialGo = regexp.MustCompile(`^go1\.[0-9]+(\.[0-9]+|rc[0-9]+)?$`)

// goModules brings the Go toolchain and the modules that go.mod and go.sum of the head name into the copy, outside the
// sandbox. An official Go program reads only those files, at their places in an otherwise empty tree without links, and
// no code of the head runs. Go checks every module with go.sum and sum.golang.org, and the toolchain always with
// sum.golang.org.
func (r *reviewCopy) goModules() error {
	list, err := r.git("ls-tree", "-r", "-z", "--name-only", r.Head)
	if err != nil {
		return errors.New("the files of the head could not be listed")
	}
	need, dirs := "", []string{}
	for name := range strings.SplitSeq(list, "\x00") {
		parts := strings.Split(name, "/")
		if path.Base(name) != "go.mod" || slices.Contains(parts, "vendor") {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the head has a file at %q", name)
		}
		dir := filepath.Join(r.at("fetch"), path.Dir(name))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		mod, err := r.git("cat-file", "blob", r.Head+":"+name)
		if err != nil {
			return fmt.Errorf("%s of the head could not be read", name)
		}
		sum, _ := r.git("cat-file", "blob", r.Head+":"+path.Join(path.Dir(name), "go.sum")) // a module may need none
		if err := errors.Join(os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o600),
			os.WriteFile(filepath.Join(dir, "go.sum"), []byte(sum), 0o600)); err != nil {
			return err
		}
		if slices.ContainsFunc(parts, func(part string) bool {
			return part == "testdata" || strings.HasPrefix(part, "_") || strings.HasPrefix(part, ".")
		}) {
			continue // no module of its own for Go, but another go.mod may name its folder
		}
		file, err := modfile.Parse(name, []byte(mod), nil)
		if err != nil {
			return fmt.Errorf("the head's go.mod is not readable: %w", err)
		}
		for _, replace := range file.Replace { // the only line that names a folder
			if to := replace.New; to.Version == "" && (path.IsAbs(to.Path) || !filepath.IsLocal(path.Join(path.Dir(name), to.Path))) {
				return fmt.Errorf("go.mod may only name folders of the head: %s names %q", name, to.Path)
			}
		}
		var versions []string
		if file.Go != nil {
			versions = append(versions, "go"+file.Go.Version)
		}
		if file.Toolchain != nil && file.Toolchain.Name != "default" {
			versions = append(versions, file.Toolchain.Name)
		}
		for _, v := range versions {
			if !officialGo.MatchString(v) {
				return fmt.Errorf("%s names %q, which is no official Go release", name, v)
			}
			if need == "" || goversion.Compare(v, need) > 0 {
				need = v
			}
		}
		dirs = append(dirs, dir)
	}
	if len(dirs) == 0 {
		return errors.New("this head has no Go module, and only Go is supported")
	}
	host, err := exec.LookPath("go")
	if os.Getenv(heavyGoShimEnv) != "" {
		// goFetch clears the launch environment, so discovery must use Go itself.
		host, err = underlyingGo()
	}
	if err != nil {
		host = "/usr/local/go/bin/go"
	}
	toolchain := func(name, proxy string) error {
		out, err := r.goFetch(host, r.at("home"), name, proxy, true, "env", "GOROOT", "GOVERSION")
		if err != nil {
			return err
		}
		root, version, _ := strings.Cut(strings.TrimSpace(out), "\n")
		version, _, _ = strings.Cut(version, " ") // experiments of the build
		if goversion.Compare(version, need) < 0 {
			return fmt.Errorf("the host has %s, the head needs %s", version, need)
		}
		r.goroot = root
		return nil
	}
	if err := toolchain("local", "off"); err != nil {
		if err := r.fetch(func(proxy string, _ bool) error { return toolchain(need, proxy) }); err != nil {
			return fmt.Errorf("Go %s is not on this host: %w", need, err)
		}
	}
	for _, dir := range dirs {
		if err := r.fetch(func(proxy string, public bool) error {
			_, err := r.goFetch(filepath.Join(r.goroot, "bin", "go"), dir, "local", proxy, public, "mod", "download")
			return err
		}); err != nil {
			return fmt.Errorf("the Go modules of the head could not be brought into the copy: %w", err)
		}
	}
	return nil
}

// fetch tries the project's module cache first. Only when something is missing there, and the repository is public, it
// asks the Go proxy: the names of a private project's modules never leave the host.
func (r *reviewCopy) fetch(get func(proxy string, public bool) error) error {
	cache := (&url.URL{Scheme: "file", Path: r.Modules}).String()
	err := get(cache, false)
	if err == nil || r.Repo == "" {
		return err
	}
	// Nobody is signed in here: hardenedGit has no HOME and no credential helper, so only a public repository answers.
	c := hardenedGit("-c", "credential.helper=", "ls-remote", "--quiet", r.Repo, "HEAD")
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/false")
	if _, code, gitErr := r.bounded(c.Cmd, probeWait); gitErr != nil || code != 0 {
		return err
	}
	return get(cache+","+goProxy, true)
}

// goFetch runs one Go command that may only read the head's go.mod and go.sum and the named proxies. Its environment is
// complete, so nothing of the head, of the host's Go settings or of a login has a part in where it fetches from.
func (r *reviewCopy) goFetch(program, dir, toolchain, proxy string, sumDB bool, args ...string) (string, error) {
	c := newCmd(program, dir)
	c.Args = append(c.Args, args...)
	c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + r.at("home"), "TMPDIR=" + r.at("tmp"), "GOENV=off", "GOWORK=off",
		"GOTOOLCHAIN=" + toolchain, "GOPROXY=" + proxy, "GOVCS=*:off", "GOAUTH=off", "GOFLAGS=-modcacherw",
		"GOMODCACHE=" + r.at("modules"), "GOPATH=" + r.at("home/go"), "GOCACHE=" + r.at("build")}
	if !sumDB { // go.sum still decides; a module missing there does not build in the copy
		c.Env = append(c.Env, "GOSUMDB=off")
	}
	var answer tailBuffer
	c.Stdout = &answer // apart from the notes on stderr, such as "go: downloading go1.26.12"
	notes, code, err := r.bounded(c, probeWait)
	if err == nil && code != 0 {
		err = errors.New(strings.TrimSpace(notes))
	}
	return answer.String(), err
}

// closed runs a shell command in the sandbox and in a systemd scope of its own, so that memory running out there ends
// the command and never the review. The exit code is the one that bwrap reports of the command itself: without it systemd
// or the sandbox failed, which says nothing about the head.
func (r *reviewCopy) closed(command string) (string, int, error) {
	return r.closedCommand(command, false)
}

func (r *reviewCopy) closedCommand(command string, admit bool) (string, int, error) {
	var lease heavyLocalReply
	launchCtx := context.Background()
	if admit && os.Getenv("FLEET_HEAVY_CONTROL") != "" {
		reply, socket, err := askHeavyLocal(launchCtx, "review")
		if err != nil {
			return "", 0, err
		}
		defer socket.Close()
		lease = reply
		var endLease func()
		launchCtx, endLease = observeHeavyOwner(launchCtx, socket, lease.Ticket)
		defer endLease()
	}
	// No process outlives a command, so its /tmp and HOME (a PostgreSQL of the tests) start empty.
	if err := errors.Join(removeTree(r.at("tmp")), os.MkdirAll(r.at("tmp/home"), 0o700)); err != nil {
		return "", 0, err
	}
	status, err := os.OpenFile(r.at("status"), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer status.Close()
	// The shell in front keeps the run marker, by which the end of the run finds the command. bwrap starts without it:
	// its first process stays visible in the copy, with the environment that bwrap got.
	c := newCmd("/bin/sh", "/")
	c.Args = append([]string{"/bin/sh", "-c", `/usr/bin/env -i "$@"; exit $?`, "sh"}, r.argv(command)...)
	c.ExtraFiles = []*os.File{status} // --json-status-fd 3
	r.runs++
	unit := fmt.Sprintf("%s#%d", r.dir, r.runs)
	properties := []string{fmt.Sprintf("--property=MemoryMax=%d", reviewRunMemory), "--property=MemorySwapMax=0"}
	var holder heavyCommandClient
	if lease.Ticket == nil {
		scopeWorkerCommand(c, unit, properties...)
	} else {
		db, err := openHeavyCommandJournal(lease.Journal)
		if err != nil {
			return "", 0, err
		}
		defer db.Close()
		holder = heavyCommandClient{slice: lease.Slice, scopeProperties: properties,
			journal: heavyCommandJournal{db: db, path: lease.Journal, enabled: true}}
		unit, err = holder.scopeCommand(launchCtx, *lease.Ticket, c)
		if err != nil {
			return "", 0, err
		}
	}
	out, _, err := r.boundedContext(launchCtx, c, reviewRunWait)
	if lease.Ticket != nil && launchCtx.Err() != nil {
		return out, 0, errors.Join(context.Cause(launchCtx), holder.stopLocalScope(*lease.Ticket), err)
	}
	code, ended := commandExit(r.at("status"))
	if ended && err == nil && code == 0 {
		return out, 0, nil
	}
	if !ended && err == nil {
		err = errors.New("the sandbox stopped before the command ended")
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeWait)
	defer cancel()
	// The scope is empty now and ends by itself. It is not stopped here, as workerScopeExit does: a stop that comes
	// before systemd has read the memory event ends the scope as a success.
	for ctx.Err() == nil {
		state, _ := workerSystemctl(ctx, unit, "show", "--property=ActiveState", "--property=Result")
		if strings.Contains(state, "ActiveState=failed") {
			resetWorkerScope(ctx, unit)
			if strings.Contains(state, "Result=oom-kill") {
				err = fmt.Errorf("memory: the command used more than %d GB", reviewRunMemory>>30)
			}
			break
		}
		if strings.Contains(state, "ActiveState=inactive") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return out, code, err
}

// commandExit reads the exit code that bwrap wrote when the command itself ended.
func commandExit(status string) (code int, ended bool) {
	b, _ := os.ReadFile(status)
	for line := range bytes.Lines(b) {
		var s struct {
			ExitCode *int `json:"exit-code"`
		}
		if json.Unmarshal(line, &s) == nil && s.ExitCode != nil {
			code, ended = *s.ExitCode, true
		}
	}
	return code, ended
}

// argv is the sandbox: no network, no process or file of the host but the system's programs, Go and the copy. /run is
// absent and the loopback is its own, so no service of the host, such as its PostgreSQL, can be reached.
func (r *reviewCopy) argv(command string) []string {
	argv := []string{"/usr/bin/bwrap", "--unshare-net", "--unshare-ipc", "--unshare-pid", "--die-with-parent", "--new-session", "--clearenv", "--json-status-fd", "3"}
	for _, d := range []string{"/usr", "/lib", "/lib64", "/lib32", "/bin", "/sbin", "/etc/passwd", "/etc/group", "/etc/nsswitch.conf",
		"/etc/hosts", "/etc/localtime", "/etc/alternatives", "/etc/ld.so.cache"} {
		argv = append(argv, "--ro-bind-try", d, d)
	}
	argv = append(argv, "--proc", "/proc", "--dev", "/dev", "--bind", r.at("tmp"), "/tmp", "--ro-bind", r.goroot, r.goroot,
		"--bind", r.at("src"), "/src", "--ro-bind", r.at("modules"), "/go/modules", "--bind", r.at("build"), "/go/build")
	for _, kv := range [][2]string{
		{"PATH", strings.Join(slices.DeleteFunc([]string{filepath.Join(r.goroot, "bin"), postgresBin(), "/usr/bin", "/bin"}, func(d string) bool { return d == "" }), ":")},
		{"HOME", "/tmp/home"}, {"TMPDIR", "/tmp"}, {"LANG", "C.UTF-8"},
		{"GOMODCACHE", "/go/modules"}, {"GOCACHE", "/go/build"}, {"GOPROXY", "off"}, {"GOTOOLCHAIN", "local"},
	} {
		argv = append(argv, "--setenv", kv[0], kv[1])
	}
	if wrapper, lock, ok := trustedGoToolBindPaths(r.GoToolExec, r.GoToolLock); ok {
		argv = append(argv, "--ro-bind", wrapper, wrapper, "--ro-bind", lock, lock,
			"--setenv", "GOFLAGS", "-toolexec="+wrapper, "--setenv", goToolLockEnv, lock)
	}
	// bwrap leaves every inherited file open for the command: the status file, and whatever the harness left open.
	return append(argv, "--chdir", "/src", "--", "/bin/bash", "-c",
		`for f in /proc/self/fd/*; do n=${f##*/}; if ((n > 2)); then exec {n}>&-; fi; done; exec /bin/bash -c "$1"`, "bash", command)
}

// postgresBin is the folder of the host's newest PostgreSQL programs (Debian and Ubuntu keep them out of PATH), or "".
func postgresBin() string {
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb")
	if len(found) == 0 {
		return ""
	}
	return filepath.Dir(found[len(found)-1])
}

func hasPostgreSQLFixtureTools() bool {
	bin := postgresBin()
	for _, tool := range []string{"initdb", "pg_ctl", "psql"} {
		if bin != "" {
			if _, err := exec.LookPath(filepath.Join(bin, tool)); err == nil {
				continue
			}
		}
		if _, err := exec.LookPath(tool); err != nil {
			return false
		}
	}
	return true
}

// bounded runs one program of the copy, with the run marker so that the end of the run ends it too. It stops the program
// when the host's free disk space falls to its floor.
func (r *reviewCopy) bounded(c *exec.Cmd, wait time.Duration) (string, int, error) {
	return r.boundedContext(context.Background(), c, wait)
}

func (r *reviewCopy) boundedContext(ctx context.Context, c *exec.Cmd, wait time.Duration) (string, int, error) {
	var out tailBuffer
	c.Stderr = &out
	if c.Stdout == nil {
		c.Stdout = &out
	}
	setEnv(c, runMarkerKey, r.execution)
	setEnv(c, runOwnerKey, r.Root)
	if r.diskLow() {
		return "", 0, errReviewDisk
	}
	if err := context.Cause(ctx); err != nil {
		return "", 0, err
	}
	p, err := supervise.Spawn(supervise.Spec{Cmd: c, Deadline: wait, KillLeftovers: true})
	if err != nil {
		return "", 0, err
	}
	low := false
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for done := false; !done; {
		select {
		case <-p.Done():
			done = true
		case <-ctx.Done():
			p.End(context.Cause(ctx))
			_ = p.Wait()
			return out.String(), 0, context.Cause(ctx)
		case <-tick.C:
			if r.diskLow() {
				low = true
				p.End(errReviewDisk)
			}
		}
	}
	err = p.Wait()
	var exit *exec.ExitError
	switch {
	case low:
		return out.String(), 0, errReviewDisk
	case p.TimedOut():
		return out.String(), 0, fmt.Errorf("stopped after %s", wait)
	case errors.As(err, &exit) && exit.ExitCode() < 0:
		return out.String(), 0, fmt.Errorf("the program was stopped: %s", exit)
	case errors.As(err, &exit):
		return out.String(), exit.ExitCode(), nil
	}
	return out.String(), 0, err
}

var errReviewDisk = errors.New("disk: the host's free space is at its floor")

func (r *reviewCopy) diskLow() bool {
	free, total, _ := statHostDisk(r.dir)
	floor, ok := contract.HostDiskFloor(total)
	return ok && *free < floor
}
