package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/projectpublisher"
)

// Own test O6: Git credentials go only to a granted repository, and a run starts, reviews and pushes only the commit
// and repository that were asked for.
func TestCommitBoundary(t *testing.T) {
	t.Run("repository", credentialsOnlyForGrantedRepository)
	t.Run("publishing route", publishingRouteSurvivesShortFault)
	t.Run("lease", gitlabRebaseKeepsNewerHead)
	t.Run("draft rebase", gitlabDraftRebaseNeedsNoReview)
	t.Run("ready rebase", readyRebaseRequiresAConflictAndAdmission)
	t.Run("review commit", reviewReadsThePushedCommit)
	t.Run("review commands", reviewerRunsOnlyTheHead)
	t.Run("start origin", startNeedsItsRepository)
	t.Run("start refused without origin", startRefusedWithoutOrigin)
	t.Run("branch kept during a rebase", branchKeptDuringRebase)
	t.Run("start after a short outage", startAfterShortOutage)
	t.Run("fetch without the settings of the checkout", fetchLeavesCheckoutOut)
}

// A reviewer's commands run on the exact head in a copy that reaches nothing of the host; what the host lacks is
// "not run", never a result.
func reviewerRunsOnlyTheHead(t *testing.T) {
	top := fixtureRepo(t)
	commit := func(mod string) string {
		mustWriteCleanup(t, filepath.Join(top, "go.mod"), mod)
		mustWriteCleanup(t, filepath.Join(top, "x_test.go"), "package x\n\nimport \"testing\"\n\nfunc TestClaim(t *testing.T) { t.Fatal(\"it fails at the head\") }\n")
		runGit(t, top, "add", ".")
		runGit(t, top, "commit", "-qm", "head")
		return runGit(t, top, "rev-parse", "HEAD")
	}
	const module = "module fixture.invalid/x\n\ngo 1.24\n"
	missing := commit(module + "\nrequire fixture.invalid/missing v1.0.0\n")
	forged := commit(module + "\ntoolchain go1.99.0-custom\n")
	outside := map[string]string{}
	for _, to := range []string{"../outside", "./sub/../../outside", `"../outside"`, t.TempDir()} {
		outside[commit("module fixture.invalid/x\n\ngo 1.16\n\nrequire fixture.invalid/y v1.0.0\n\nreplace fixture.invalid/y => "+to+"\n")] = "may only name folders of the head"
	}
	mustWriteCleanup(t, filepath.Join(top, "sub", "go.mod"), "module fixture.invalid/sub\n\ngo 1.24\n")
	noErr(t, os.Symlink(t.TempDir(), filepath.Join(top, "link")))
	linked := commit(module + "\nrequire fixture.invalid/sub v1.0.0\n\nreplace fixture.invalid/sub => ./link\n")
	noErr(t, os.Remove(filepath.Join(top, "link")))
	head := commit(module + "\nrequire fixture.invalid/sub v1.0.0\n\nreplace fixture.invalid/sub => ./sub\n")
	runGit(t, top, "rm", "-q", "x_test.go") // the checkout moves on: the copy is of the head, not of the files here
	mustWriteCleanup(t, filepath.Join(top, ".git", "info", "attributes"), "* export-ignore\n")

	// Only a Codex or Claude reviewer of an exact head on a Linux host has the tool.
	hostOS := reviewRunOS
	t.Cleanup(func() { reviewRunOS = hostOS })
	reviewRunOS = "darwin"
	e := &executor{root: t.TempDir(), host: "h"}
	project := contract.ProjectContext{Worktree: &contract.ProjectWorktree{BaseRef: &head}}
	review := contract.StartPayload{ReadOnly: &yes, Branch: &no}
	fork, bot, writer := review, review, review
	fork.Fork, bot.BotConversation, writer.ReadOnly = map[string]json.RawMessage{"nativeSessionId": nil}, &yes, &no
	published := func(spec *reviewRunSpec) bool {
		return slices.Contains(mcpToolNames(mcpTools(M{"review": spec})), any("review_run"))
	}
	mac := e.reviewRunFor("claude", review, project, nil)
	reviewRunOS = "linux"
	for name, spec := range map[string]*reviewRunSpec{
		"fork": e.reviewRunFor("codex", fork, project, nil), "bot conversation": e.reviewRunFor("codex", bot, project, nil),
		"writer": e.reviewRunFor("codex", writer, project, nil), "no exact head": e.reviewRunFor("codex", review, contract.ProjectContext{}, nil),
		"antigravity": e.reviewRunFor("antigravity", review, project, nil), "macOS": mac,
	} {
		if spec != nil || published(spec) {
			t.Errorf("a %s start has review_run", name)
		}
	}
	remote, private := "https://github.com/fixture/public.git", "https://gitlab.example.com/fixture/private.git"
	spec := e.reviewRunFor("codex", review, project, &contract.ProjectRepo{Remote: &remote})
	if spec == nil || !published(spec) || spec.Repo != "https://github.com/fixture/public" {
		t.Fatalf("a reviewer of an exact head: %+v", spec)
	}
	if spec = e.reviewRunFor("codex", review, project, &contract.ProjectRepo{Remote: &private}); spec.Repo != "" {
		t.Errorf("%s may fetch from the Go proxy", private)
	}

	// Claude is granted the tool beside its read-only ones, and waits as long as a command may run.
	server, err := delegationServer(M{"review": e.reviewRunFor("claude", review, project, nil)}, "journal", filepath.Join(t.TempDir(), "context"))
	noErr(t, err)
	claude := exec.Command("not-executed")
	claudeMCP(claude, M{"readOnly": true}, M{"fleet": server, "short": M{"command": "x", "toolTimeoutSec": 60}}, nil)
	at := slices.Index(claude.Args, "--mcp-config")
	config := decM(claude.Args[at+1])
	if ms, _ := num(jAt(config, "mcpServers", "fleet", "timeout")); time.Duration(ms)*time.Millisecond <= reviewRunWait || jAt(config, "mcpServers", "short", "timeout") != nil {
		t.Errorf("Claude's time for a tool call: %v", config)
	}
	if !slices.Contains(strings.Split(claude.Args[at+3], ","), "mcp__fleet__review_run") {
		t.Errorf("Claude's tools: %v", claude.Args)
	}

	scoped := exec.Command("x", "${HOME}")
	scopeWorkerCommand(scoped, "dir")
	if !slices.Contains(scoped.Args[:slices.Index(scoped.Args, "--")], "--expand-environment=no") {
		t.Errorf("systemd may change the arguments of a scoped command: %v", scoped.Args)
	}

	type reply struct {
		Status, Reason, Output string
		ExitCode               int
	}
	tmp := t.TempDir()
	run := func(sha, command string) (r reply) {
		t.Helper()
		spec := *spec
		spec.Head = sha
		out, err := delegationCall("review_run", M{"command": command}, M{"executionId": sha, "workdir": top, "tempDir": tmp, "review": spec}, nil)
		noErr(t, err)
		noErr(t, json.Unmarshal([]byte(jAt(out, "content").([]any)[0].(M)["text"].(string)), &r))
		return r
	}
	// A Go that has to fetch its toolchain first says so on stderr, before its answer.
	program, err := exec.LookPath("go")
	noErr(t, err)
	noisy := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(noisy, "go"), []byte("#!/bin/sh\necho 'go: downloading go1.24 (linux/amd64)' >&2\nexec '"+program+"' \"$@\"\n"), 0o755))
	t.Setenv("PATH", noisy+":"+os.Getenv("PATH"))
	outside[missing], outside[forged], outside[linked] = "fixture.invalid/missing", "no official Go release", "link"
	for sha, reason := range outside {
		if r := run(sha, "true"); r.Status != "not run" || !strings.Contains(r.Reason, reason) {
			t.Errorf("a head that needs what the host lacks: %+v, want the reason %q", r, reason)
		}
	}
	first := run(head, "go test ./...")
	if first.Status == "not run" && (runtime.GOOS != "linux" || strings.Contains(first.Reason, "sandbox does not start")) {
		sandboxMissing(t, first.Reason)
	}
	if first.Status != "ran" || first.ExitCode != 1 || !strings.Contains(first.Output, "it fails at the head") {
		t.Fatalf("a failing test of the head: %+v", first)
	}
	copyLeavesTheHostAlone(t, func(command string) (status string, exitCode int, output string) {
		r := run(head, command)
		return r.Status, r.ExitCode, r.Reason + r.Output
	})
	t.Setenv("FLEET_RUN_TOKEN", "a login of the run")
	for command, want := range map[string]int{
		"echo kept > note":           0,
		"exit 7":                     7,
		`x=kept; test "${x}" = kept`: 0,
		"test -e /run/postgresql || test -e " + top: 1,
		"env | grep FLEET":                          1,
		"test -e .git":                              1,
		"echo x > /go/modules/x":                    1,
	} {
		if r := run(head, command); r.Status != "ran" || r.ExitCode != want {
			t.Errorf("%s: %+v, want exit code %d", command, r, want)
		}
	}
	if r := run(head, "dd if=/dev/zero of=/dev/shm/x bs=1M count=6000"); r.Status != "not run" || !strings.HasPrefix(r.Reason, "memory") {
		t.Errorf("a command over the memory limit: %+v", r)
	}
	if r := run(head, "cat note"); r.Output != "kept\n" || exists(filepath.Join(top, "note")) {
		t.Errorf("a file of the reviewer after a command that ran out of memory: %+v", r)
	}
	// A sandbox that does not start any more says nothing about the head.
	src := reviewCopies.copy.at("src")
	noErr(t, os.Rename(src, src+"-away"))
	if r := run(head, "true"); r.Status != "not run" || !strings.HasPrefix(r.Reason, "the sandbox stopped") {
		t.Errorf("a sandbox that fails after the first command: %+v", r)
	}
}

// hostAttempts prints the name of each way out that works. The host runs it first, as a control: there every way in
// `expected` must work, so that a failure in the copy is the sandbox's doing.
const hostAttempts = `
import glob, os, socket, sys
tcp, tcp6, udp, abstract, folder, marker = sys.argv[1:7]
S = socket
def connect(family, kind, address, send=None):
    s = S.socket(family, kind); s.settimeout(2); s.connect(address)
    if send: s.send(send); assert s.recv(9) == send
def first(tries):
    for t in tries:
        try: t(); return
        except Exception: pass
    raise OSError
def write(path, flags=0):
    os.write(os.open(path, os.O_WRONLY | flags), b"x")
def through(make):
    make(); write("way-out")
def found():
    for p in glob.glob("/proc/[0-9]*/environ"):
        try:
            if marker.encode() in open(p, "rb").read(): return
        except OSError: pass
    raise OSError
user = "/run/user/%d/" % os.getuid()
unix = lambda path: lambda: connect(S.AF_UNIX, S.SOCK_STREAM, path)
expected = {
    "tcp": lambda: connect(S.AF_INET, S.SOCK_STREAM, ("127.0.0.1", int(tcp))),
    "tcp6": lambda: connect(S.AF_INET6, S.SOCK_STREAM, ("::1", int(tcp6))),
    "udp": lambda: connect(S.AF_INET, S.SOCK_DGRAM, ("127.0.0.1", int(udp)), b"ping"),
    "route": lambda: connect(S.AF_INET, S.SOCK_DGRAM, ("192.0.2.1", 9)), # connects no one: only looks up the route
    "abstract socket": unix("\0" + abstract),
    "file socket": unix(folder + "/socket"),
    "systemd of the user": lambda: first([unix(user + "systemd/private"), unix(user + "bus")]),
    "process": found,
    "file": lambda: write(folder + "/file"),
    "link": lambda: through(lambda: os.symlink(folder + "/file", "way-out")),
    "hard link": lambda: through(lambda: os.link(folder + "/file", "way-out")),
    "fifo": lambda: write(folder + "/fifo", os.O_NONBLOCK),
}
if len(sys.argv) > 7:
    expected.update({
        "dns": lambda: S.getaddrinfo("proxy.golang.org", 443),
        "route6": lambda: connect(S.AF_INET6, S.SOCK_DGRAM, ("2001:db8::1", 9)),
        "resolver": lambda: connect(S.AF_INET, S.SOCK_STREAM, ("127.0.0.53", 53)),
        "system bus": lambda: first([unix(p) for p in glob.glob("/run/*/*bus*") + glob.glob("/run/*.sock") + glob.glob("/var/run/*.sock")]),
        "process root": lambda: first([lambda p=p: write(p + "/root" + folder + "/file") for p in glob.glob("/proc/[0-9]*")]),
        "environment of the run": lambda: first([lambda p=p: open(p, "rb").read().index(b"FLEET_") for p in glob.glob("/proc/[0-9]*/environ")]),
        "open file of the host": lambda: first([lambda p=p: write(p, os.O_APPEND) for p in glob.glob("/proc/[0-9]*/fd/*") if int(p.split("/")[-1]) > 2]),
        "program of the host": lambda: write("/usr/bin/bash"),
        "hard link to a program": lambda: os.link("/usr/bin/bash", "bash-link"),
        "remount": lambda: first([lambda: (_ for _ in ()).throw(OSError()) if os.system("unshare -Urm sh -c 'mount -o remount,rw,bind /go/modules && echo x > /go/modules/x' 2>/dev/null") else None]),
    })
for name, way in expected.items():
    try: os.path.lexists("way-out") and os.remove("way-out"); way(); print("works:", name)
    except Exception as e: print("fails:", name, repr(e))
`

func copyLeavesTheHostAlone(t *testing.T, run func(command string) (status string, exitCode int, output string)) {
	folder, err := os.MkdirTemp("/tmp", "fleet-review-") // the pathname socket must fit in sockaddr_un
	noErr(t, err)
	t.Cleanup(func() { noErr(t, os.RemoveAll(folder)) })
	abstract, marker := "fleet-review-run-"+newID(), "MARKER_"+newID()
	port := func(l net.Listener, err error) string {
		noErr(t, err)
		t.Cleanup(func() { l.Close() })
		_, p, _ := net.SplitHostPort(l.Addr().String())
		return p
	}
	tcp, tcp6 := port(net.Listen("tcp", "127.0.0.1:0")), port(net.Listen("tcp6", "[::1]:0"))
	for _, name := range []string{"@" + abstract, filepath.Join(folder, "socket")} {
		l, err := net.Listen("unix", name)
		noErr(t, err)
		t.Cleanup(func() { l.Close() })
	}
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	noErr(t, err)
	t.Cleanup(func() { udp.Close() })
	go func() {
		b := make([]byte, 9)
		for {
			n, from, err := udp.ReadFrom(b)
			if err != nil {
				return
			}
			udp.WriteTo(b[:n], from)
		}
	}()
	file, fifo := filepath.Join(folder, "file"), filepath.Join(folder, "fifo")
	noErr(t, syscall.Mkfifo(fifo, 0o600))
	pipe, err := os.OpenFile(fifo, os.O_RDWR, 0)
	noErr(t, err)
	defer pipe.Close()
	_, err = unix.FcntlInt(pipe.Fd(), unix.F_SETFD, 0) // a file that every program started from here inherits
	noErr(t, err)
	other := exec.Command("sleep", "600")
	other.Env = []string{marker + "=1"}
	noErr(t, other.Start())
	defer func() { other.Process.Kill(); other.Wait() }()

	args := []string{tcp, tcp6, udp.LocalAddr().(*net.UDPAddr).AddrPort().String()[len("127.0.0.1:"):], abstract, folder, marker}
	control := exec.Command("/usr/bin/python3", append([]string{"-c", hostAttempts}, args...)...)
	control.Dir = folder // hard links stay in one file system
	mustWriteCleanup(t, file, "")
	if out, err := control.CombinedOutput(); err != nil || strings.Contains(string(out), "fails:") {
		t.Fatalf("the control on the host: %v\n%s", err, out)
	}
	mustWriteCleanup(t, file, "untouched")
	status, code, out := run("/usr/bin/python3 - " + strings.Join(args, " ") + " closed <<'ATTEMPTS'" + hostAttempts + "ATTEMPTS")
	if status != "ran" || code != 0 || strings.Count(out, "fails:") != 22 || strings.Contains(out, "works:") {
		t.Errorf("a way out of the copy: %s, exit code %d\n%s", status, code, out)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "untouched" {
		t.Errorf("a file of the host was changed: %q %v", b, err)
	}
	// A process that leaves its session and group does not outlive the command.
	if status, code, out = run("setsid -f sleep 31415; sleep 0.2; pgrep -x sleep"); status != "ran" || code != 0 {
		t.Errorf("a command that leaves a process: %s, exit code %d\n%s", status, code, out)
	}
	for end := time.Now().Add(10 * time.Second); exec.Command("pgrep", "-f", "sleep 31415").Run() == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a process of the command is still there")
		}
	}
}

func credentialsOnlyForGrantedRepository(t *testing.T) {
	for _, remote := range []string{"https://evil.test/o/r", "https://github.com@evil.test/o/r", "https://github.com/o/r?redirect=x",
		"https://github.com/o/r/extra", "file:///tmp/repo", "https://github.com/../repo", "https://user@github.com/o/r"} {
		if forgeRepo(remote) != "" {
			t.Errorf("accepted %s", remote)
		}
	}
	if forgeRepo("https://github.com/invented/project.git") != "invented/project" {
		t.Error("a valid remote was refused")
	}
	gitlab, ok := contract.ParseRepoRemote("git@gitlab.example.com:group/app.git", "gitlab", "")
	if !ok {
		t.Fatal("GitLab remote refused")
	}
	for grant, want := range map[string]bool{
		"gitlab.example.com/group/app": true, "gitlab.example.com/group/*": true, "gitlab.other.com/group/app": false,
		"gitlab.other.com/group/*": false, "gitlab.example.com/gro/*": false, "gitlab.example.com/*": false,
	} {
		if contract.ForgeRepoGranted(grant, gitlab) != want {
			t.Errorf("grant %s covers the repository = %t", grant, !want)
		}
	}
	sha := strings.Repeat("a", 40)
	ctx := func(repositories, session string) M {
		return M{"repo": "invented/project", "repositories": repositories, "branch": "fleet/fixture", "sessionBranch": session, "prefix": "fleet", "readOnly": true}
	}
	for name, call := range map[string]func(string, any, any) (any, error){"forge": forgeCall, "publishing": publishingCall} {
		for _, tc := range []struct {
			name, want string
			args, ctx  M
		}{
			{"repository override", "ci_logs requires", M{"jobId": 1, "expectedHeadSha": sha, "repo": "other/project"}, ctx("invented/project", "fleet/fixture")},
			{"repository without a grant", "publication authority unavailable", M{"jobId": 1, "expectedHeadSha": sha}, ctx("other/project", "fleet/fixture")},
			{"branch of another session", "ci_logs requires a granted execution branch", M{"jobId": 1, "expectedHeadSha": sha}, ctx("invented/project", "fleet/another")},
		} {
			if _, err := call("ci_logs", tc.args, tc.ctx); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("%s, %s: %v", name, tc.name, err)
			}
		}
	}
	// A push and each login of the base refresh work in a Git folder of the executor: no setting of the checkout, which
	// could run a command or lead them elsewhere, takes part, and a remote is reached only by the protocols of a remote.
	const url = "https://github.com/invented/project.git"
	top, dir := fixtureRepo(t), t.TempDir()
	remote, ran, base := filepath.Join(dir, "remote"), filepath.Join(dir, "ran"), filepath.Join(top, ".git", "refs", "remotes", "origin", "main")
	runGit(t, top, "clone", "-q", "--bare", top, remote)
	runGit(t, remote, "config", "receive.autogc", "false") // its own maintenance would be in the trace below
	head, command := runGit(t, top, "rev-parse", "HEAD"), "touch "+ran
	real, err := exec.LookPath("git")
	noErr(t, err)
	for name, text := range map[string]string{"invented/id_ed25519": "invented", "known_hosts": "invented",
		"bin/git": "#!/bin/sh\nexport GIT_TRACE='" + filepath.Join(dir, "trace") + "'\nexec '" + real + "' -c 'url." + remote + ".insteadOf=" + url + "' \"$@\"\n"} {
		mustWriteCleanup(t, filepath.Join(dir, name), text)
	}
	noErr(t, os.Chmod(filepath.Join(dir, "bin", "git"), 0o700))
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, setting := range [][2]string{{"url.ext::" + command + " .insteadOf", url}, {"remote." + url + ".url", "ext::" + command}, {"protocol.ext.allow", "always"},
		{"core.sshCommand", command}, {"credential.helper", "!" + command}, {"hook.invented.command", command}, {"hook.invented.event", "reference-transaction"},
		{"http.proxy", "http://127.0.0.1:1"}, {"remote.origin.url", "ext::" + command}} {
		runGit(t, top, "config", setting[0], setting[1])
	}
	for i, login := range []forgeContext{{Connection: "invented", ConnectionsDir: dir}, {Store: dir}, {}} {
		noErr(t, os.Remove(base))
		login.Workdir, login.Home, login.Remote = top, dir, url
		if err := fetchStaleBaseRef(login, "main"); err != nil || !exists(base) {
			t.Fatalf("login %d: the base was not refreshed: %v", i, err)
		}
	}
	push := forgeContext{Workdir: top, Home: dir, Store: dir, Branch: "fleet/fixture", pushSource: head}
	if err := (githubAdapter{}).pushBranch(push, contract.RepoRef{Slug: "invented/project"}, ""); err != nil || runGit(t, remote, "rev-parse", "fleet/fixture") != head {
		t.Errorf("the push did not arrive: %v", err)
	}
	trace, err := os.ReadFile(filepath.Join(dir, "trace"))
	noErr(t, err)
	if text := string(trace); !strings.Contains(text, "fetch") || strings.Contains(text, "maintenance run") || strings.Contains(text, "gc --auto") {
		t.Errorf("a login or a push started Git's automatic maintenance, or the trace is empty:\n%s", text)
	}
	t.Setenv("FLEET_DATA_DIR", os.DevNull) // the publishing server of a run knows the data folder by the journal only
	push.Journal, push.Branch = filepath.Join(dir, "journal.sqlite"), "fleet/second"
	if err := (githubAdapter{}).pushBranch(push, contract.RepoRef{Slug: "invented/project"}, ""); err != nil || runGit(t, remote, "rev-parse", "fleet/second") != head {
		t.Errorf("the push of a publishing server did not arrive: %v", err)
	}
	t.Setenv("FLEET_DATA_DIR", dir)
	if left, _ := filepath.Glob(filepath.Join(dir, "spool", publishingTemp+"*")); len(left) > 0 {
		t.Errorf("a push left %v", left)
	}
	if err := fetchStaleBaseRef(forgeContext{Workdir: top, Home: dir, Remote: "ext::" + command}, "main"); err == nil {
		t.Error("a base refresh used another protocol")
	}
	if err := fetchOriginBranch(top, contract.ProjectContext{}, "main"); err == nil {
		t.Error("a fetch used another protocol")
	}
	if exists(ran) {
		t.Error("a setting of the checkout ran a command")
	}
}

const (
	hPassed  = contract.ReadinessProbeStatePassed
	hUnknown = contract.ReadinessProbeStateUnknown
	hFailed  = contract.ReadinessProbeStateFailed
)

// A short provider fault keeps the publishing route, so work is still placed; a refusal removes it at once.
func publishingRouteSurvivesShortFault(t *testing.T) {
	const fault, refusal = "publisher-provider-http-502", "publisher-installation-binding-unverified"
	type probe struct {
		at     time.Duration
		reason string // empty: ready
		want   contract.ReadinessProbeState
	}
	for name, probes := range map[string][]probe{
		"never passed": {{0, fault, hUnknown}},
		"short fault": {{0, "", hPassed}, {4 * time.Minute, fault, hPassed}, {5 * time.Minute, fault, hUnknown},
			{7 * time.Minute, "", hPassed}, {8 * time.Minute, fault, hPassed}},
		"refusal":       {{0, "", hPassed}, {time.Minute, refusal, hFailed}, {2 * time.Minute, fault, hUnknown}},
		"rate limit":    {{0, "", hPassed}, {time.Minute, "publisher-provider-rate-limited", hPassed}},
		"access lost":   {{0, "", hPassed}, {time.Minute, "publisher-provider-http-404", hFailed}},
		"service fault": {{0, "", hPassed}, {time.Minute, appServiceUnavailable, hPassed}, {6 * time.Minute, appServiceUnavailable, hFailed}},
	} {
		appRoutePassedAt, appServiceDownSince = map[string]time.Time{}, map[string]time.Time{}
		start := time.Unix(1_800_000_000, 0)
		for _, p := range probes {
			state := appProbeState(projectpublisher.Readiness{Ready: p.reason == "", Reason: p.reason})
			if got := forgeLoginHold("k", projectpublisher.Mode, state, p.reason, start.Add(p.at)); got != p.want {
				t.Errorf("%s at %s: %q, want %q", name, p.at, got, p.want)
			}
		}
	}
}

func gitlabRebaseKeepsNewerHead(t *testing.T) {
	_, pushed, _, err := draftRebase(t, draftRebaseFixture{head: strings.Repeat("c", 40)})
	if err == nil || !strings.Contains(err.Error(), "stale remote lease") || pushed != "" {
		t.Fatalf("a rebase over a newer remote commit: %v, pushed %q", err, pushed)
	}
}

// The request still names the leased head after the push, as GitLab does for a while.
func gitlabDraftRebaseNeedsNoReview(t *testing.T) {
	leased, rebased := strings.Repeat("a", 40), strings.Repeat("b", 40)
	out, pushed, converted, err := draftRebase(t, draftRebaseFixture{draft: true})
	if err != nil || converted || !strings.Contains(pushed, "--force-with-lease=refs/heads/fleet/fixture:"+leased) ||
		!strings.Contains(pushed, rebased+"^{commit}") || out["headSha"] != rebased {
		t.Fatalf("a draft rebase without a review: %v, pushed %q, answered %s", err, pushed, enc(out))
	}
}

func readyRebaseRequiresAConflictAndAdmission(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		for _, c := range []struct {
			name      string
			fixture   draftRebaseFixture
			want      string
			converted bool
		}{
			{"confirmed conflict", draftRebaseFixture{conflict: true}, "", true},
			{"only behind", draftRebaseFixture{}, "requires a confirmed", false},
			{"unknown", draftRebaseFixture{unknown: true}, "requires a confirmed", false},
			{"fork", draftRebaseFixture{conflict: true, fork: true}, "could not confirm", false},
			{"auto-merge", draftRebaseFixture{conflict: true, autoMerge: true}, "no active merge request", false},
			{"queued", draftRebaseFixture{conflict: true, queued: true}, "no active merge request", false},
			{"human stop", draftRebaseFixture{conflict: true, stop: "draft_rebase_check"}, "human stop", false},
			{"human stop during conversion", draftRebaseFixture{conflict: true, stop: "draft_rebase_converted"}, "publication stopped", true},
			{"head moved during conversion", draftRebaseFixture{conflict: true, changed: true}, "stale remote lease", true},
			{"merge requested during conversion", draftRebaseFixture{conflict: true, lateMerge: true}, "no active merge request", true},
			{"lost conversion reply", draftRebaseFixture{conflict: true, lostReply: true}, "left PR/MR #131 in draft after the conversion response was lost", true},
			{"HTTP refusal after manual draft", draftRebaseFixture{conflict: true, refusal: "HTTP"}, "forge refused draft conversion (HTTP 403)", true},
			{"GraphQL refusal after manual draft", draftRebaseFixture{conflict: true, refusal: "GraphQL"}, "forge refused draft conversion (GraphQL errors)", true},
			{"push failed", draftRebaseFixture{conflict: true, pushFailed: true}, "left PR/MR #131 in draft", true},
		} {
			c.fixture.provider = provider
			out, pushed, converted, err := draftRebase(t, c.fixture)
			if c.want == "" {
				if err != nil || !converted || !strings.Contains(pushed, "--force-with-lease=") || out["isDraft"] != true {
					t.Errorf("%s %s: %v, converted %v, pushed %q, result %v", provider, c.name, err, converted, pushed, out)
				}
			} else if err == nil || !strings.Contains(err.Error(), c.want) || pushed != "" || converted != c.converted {
				t.Errorf("%s %s: %v, converted %v, pushed %q", provider, c.name, err, converted, pushed)
			}
		}
	}
}

type draftRebaseFixture struct {
	provider, head, stop, refusal         string
	draft, conflict, unknown, fork        bool
	autoMerge, queued, lateMerge, changed bool
	pushFailed, lostReply                 bool
}

func draftRebase(t *testing.T, f draftRebaseFixture) (M, string, bool, error) {
	t.Helper()
	leased, rebased := strings.Repeat("a", 40), strings.Repeat("b", 40)
	bin, work, credentials := t.TempDir(), t.TempDir(), t.TempDir()
	pushed, converted, recorded := filepath.Join(work, "pushed"), filepath.Join(work, "converted"), filepath.Join(work, "recorded")
	head := firstStr(f.head, leased)
	git := `case "$1 $2" in
"config "*) exit 1 ;;
"symbolic-ref "*|"rev-parse --abbrev-ref") echo fleet/fixture; exit 0 ;;
"rev-parse "*) echo ` + rebased + `; exit 0 ;;
esac
for arg; do
  if [ "$arg" = push ]; then
    if [ -f '` + converted + `' ] && [ ! -f '` + recorded + `' ]; then exit 1; fi
    if [ ` + strconv.FormatBool(f.pushFailed) + ` = true ]; then exit 1; fi
    echo "$*" > '` + pushed + `'
  fi
done
`
	forge := `
draft=` + strconv.FormatBool(f.draft) + `
head=` + head + `
active=` + strconv.FormatBool(f.autoMerge) + `
if [ -f '` + converted + `' ]; then
  draft=true
  if [ ` + strconv.FormatBool(f.changed) + ` = true ]; then head=` + rebased + `; fi
  if [ ` + strconv.FormatBool(f.lateMerge) + ` = true ]; then active=true; fi
fi
case "$*" in
  *"query=mutation"*)
    [ "$draft" = false ] || exit 1
    touch '` + converted + `'
    if [ ` + strconv.FormatBool(f.lostReply) + ` = true ]; then exit 1; fi
    if [ '` + f.refusal + `' = HTTP ]; then
      printf 'HTTP/1.1 403 Forbidden\r\n\r\n{}'
      exit 1
    fi
    printf 'HTTP/1.1 200 OK\r\n\r\n'
    if [ '` + f.refusal + `' = GraphQL ]; then
      echo '{"errors":[{"type":"FORBIDDEN"}],"data":{"change":null}}'
      exit 1
    fi
    echo '{"data":{"change":{"request":{"draft":true},"errors":[]}}}' ;;
`
	host, cli := "gitlab.example.test", "glab"
	switch f.provider {
	case "github":
		host, cli = "github.com", "gh"
		state, mergeable := "BEHIND", "MERGEABLE"
		switch {
		case f.conflict:
			state, mergeable = "DIRTY", "CONFLICTING"
		case f.unknown:
			state, mergeable = "UNKNOWN", "UNKNOWN"
		}
		forge += `
  *" user") echo '{"login":"invented"}' ;;
  *" repos/group/app") echo '{"full_name":"group/app","permissions":{"push":true}}' ;;
  "pr view 131 "*)
    echo '{"id":"node","number":131,"state":"OPEN","baseRefName":"main","headRefName":"fleet/fixture","headRefOid":"'"$head"'","isDraft":'"$draft"',"isCrossRepository":` + strconv.FormatBool(f.fork) + `,"mergeable":"` + mergeable + `","mergeStateStatus":"` + state + `","autoMergeRequest":null}' ;;
  *" graphql "*)
    auto=null
    if [ "$active" = true ]; then auto='{"enabledAt":"2026-01-01T00:00:00Z"}'; fi
    queue=null
    if [ ` + strconv.FormatBool(f.queued) + ` = true ]; then queue='{"id":"invented","state":"QUEUED"}'; fi
    echo '{"data":{"repository":{"pullRequest":{"id":"node","headRefOid":"'"$head"'","baseRefName":"main","autoMergeRequest":'"$auto"',"mergeQueueEntry":'"$queue"'}}}}' ;;
`
		noErr(t, os.WriteFile(filepath.Join(credentials, "hosts.yml"), []byte("{}\n"), 0o600))
	default:
		f.provider = "gitlab"
		status, sourceProject := "need_rebase", "7"
		switch {
		case f.conflict:
			status = "conflict"
		case f.unknown:
			status = "checking"
		}
		if f.fork {
			sourceProject = "8"
		}
		labels := "[]"
		if f.queued {
			labels = `["merge-queue"]`
		}
		forge += `
  *" user") echo '{"username":"invented"}' ;;
  *" projects/group%2Fapp") echo '{"path_with_namespace":"group/app","permissions":{"project_access":{"access_level":30}}}' ;;
  *"/merge_requests/131")
    echo '{"iid":131,"state":"opened","source_branch":"fleet/fixture","target_branch":"main","source_project_id":` + sourceProject + `,"target_project_id":7,"sha":"'"$head"'","draft":'"$draft"',"detailed_merge_status":"` + status + `","labels":` + labels + `,"merge_when_pipeline_succeeds":'"$active"'}' ;;
`
		mustWriteCleanup(t, filepath.Join(credentials, "glab-cli", "config.yml"), "hosts: {}\n")
	}
	for name, script := range map[string]string{"git": git, cli: forge + "*) exit 1 ;;\nesac\n"} {
		noErr(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o700))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_REPOSITORIES", host+"/group/app")
	out, err := executePublishingAction(forgeContext{
		Repositories: host + "/group/app", CredentialHome: credentials, Store: credentials, GlabStore: filepath.Join(credentials, "glab-cli"),
		Workdir: work, Repo: "group/app", Provider: f.provider, Host: host, Remote: "https://" + host + "/group/app.git",
		Branch: "fleet/fixture", SessionBranch: "fleet/fixture", Prefix: "fleet", Base: "main", MergeMethod: "merge",
		HostId: "invented", Journal: filepath.Join(work, "journal.sqlite"),
		checkPublishingScope: func(r contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
			if str0(r.Action) == f.stop {
				return contract.PublishingHostRecordReply{}, errors.New("human stop")
			}
			if str0(r.Action) == contract.ForgeDraftRebaseConverted {
				if f.refusal != "" {
					t.Fatal("a refused conversion cannot send an attribution receipt")
				}
				facts := typedRaw[struct {
					Actor    string   `json:"actor"`
					EventIDs []string `json:"eventIds"`
				}](r.Result)
				if !exists(converted) || r.IsDraft == f.lostReply || r.HeadSha != leased || facts.Actor != "invented" || !slices.Equal(facts.EventIDs, []string{"earlier"}) {
					t.Fatalf("bad conversion receipt: %s", enc(r))
				}
				noErr(t, os.WriteFile(recorded, nil, 0o600))
			}
			return contract.PublishingHostRecordReply{Ok: true, DraftRebaseChecked: new(true), DraftRebaseEventIds: []string{"earlier"}}, nil
		}}, projectpublisher.RepublishDraft, publishingArgs{
		RequestId: new("r1"), ExpectedHeadSha: &rebased, Number: new(int64(131)), leaseSHA: leased,
	})
	sent, _ := os.ReadFile(pushed)
	return out, string(sent), exists(converted), err
}

func reviewReadsThePushedCommit(t *testing.T) {
	top := fixtureRepo(t)
	root := filepath.Dir(top)
	remote, writer := filepath.Join(t.TempDir(), "remote"), filepath.Join(t.TempDir(), "writer")
	runGit(t, top, "clone", "-q", "--bare", top, remote)
	runGit(t, top, "remote", "add", "origin", remote)
	runGit(t, top, "clone", "-q", remote, writer)
	// The change: a text file its own branch marks as not shown, a submodule its own branch ignores, and a binary file.
	mustWriteCleanup(t, filepath.Join(writer, "tracked"), "under review")
	mustWriteCleanup(t, filepath.Join(writer, ".gitattributes"), "tracked -diff\n")
	mustWriteCleanup(t, filepath.Join(writer, ".gitmodules"), "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n\tignore = all\n")
	mustWriteCleanup(t, filepath.Join(writer, "image"), "\x00\x01")
	runGit(t, writer, "add", ".")
	runGit(t, writer, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("d", 40)+",sub")
	runGit(t, writer, "commit", "-qm", "the change under review")
	runGit(t, writer, "push", "-q", "origin", "HEAD:refs/heads/fleet/writer")
	head := runGit(t, writer, "rev-parse", "HEAD")
	review := func(dir, sha string) (string, error) {
		w, _, _, _, err := worktree(dir, "reviewer", top, true, []string{root}, nil, proj(M{"worktree": M{"baseRef": sha}}), "", false, true, false)
		return w, err
	}
	w, err := review(t.TempDir(), head)
	if err != nil || runGit(t, w, "rev-parse", "HEAD") != head {
		t.Fatalf("the reviewer does not read the pushed commit: %v", err)
	}
	// A reviewer without a shell gets the whole change of exactly that commit as a file, whatever Git state the worktrees
	// of this host share.
	input := t.TempDir()
	staged := func() string {
		t.Helper()
		text, err := stageReviewChange(w, input, "main", head)
		noErr(t, err)
		diff, err := os.ReadFile(filepath.Join(input, "review-change", head+".diff"))
		noErr(t, err)
		if !strings.Contains(text, head) {
			t.Errorf("the launch context does not name the head: %s", text)
		}
		return string(diff)
	}
	whole := staged()
	for _, want := range []string{"+under review", "+Subproject commit " + strings.Repeat("d", 40), "Binary files /dev/null and b/image differ"} {
		if !strings.Contains(whole, want) {
			t.Errorf("the staged change lacks %q:\n%s", want, whole)
		}
	}
	for _, args := range [][]string{
		{"config", "diff.ignoreSubmodules", "all"}, {"config", "submodule.sub.ignore", "all"},
		{"config", "diff.context", "0"}, {"config", "diff.orderFile", "/dev/null"}, {"config", "diff.noprefix", "true"},
		{"config", "core.attributesFile", filepath.Join(top, ".git", "info", "attributes")},
		{"replace", "refs/remotes/origin/main:tracked", head + ":tracked"},
	} {
		runGit(t, top, args...)
		if got := staged(); got != whole {
			t.Errorf("git %v changed the staged change:\n%s", args, got)
		}
	}
	mustWriteCleanup(t, filepath.Join(top, ".git", "info", "attributes"), "* -diff\n")
	mustWriteCleanup(t, filepath.Join(top, ".git", "info", "grafts"), runGit(t, top, "rev-parse", "origin/main")+" "+head+"\n")
	if got := staged(); got != whole {
		t.Errorf("shared attributes or grafts changed the staged change:\n%s", got)
	}
	noErr(t, os.Remove(filepath.Join(top, ".git", "info", "grafts")))
	// The next reviewer reads what the writer changed since an earlier reviewed head: nothing after a clean merge of the
	// base, then only the repair. A report that cannot be fetched is named and stops nothing.
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	e := &executor{url: gone.URL, token: "invented", host: "fixture"}
	earlier := func(reviewed, now string, same bool) (string, string) {
		t.Helper()
		at, err := review(t.TempDir(), now)
		noErr(t, err)
		text := e.stageEarlierReviews([]contract.EarlierReview{{ArtifactId: "invented-report", Head: reviewed, SameChange: same}}, at, input, "invented", "main", now)
		if !strings.Contains(text, "only if one of these reports searched this change") || !strings.Contains(text, "invented-report is missing") {
			t.Errorf("a report that cannot be fetched: %s", text)
		}
		diff, _ := os.ReadFile(filepath.Join(input, "review-change", "since-"+reviewed+".diff"))
		return text, string(diff)
	}
	runGit(t, writer, "checkout", "-q", "-B", "main", "origin/main")
	mustWriteCleanup(t, filepath.Join(writer, "on-main"), "from main")
	runGit(t, writer, "add", "on-main")
	runGit(t, writer, "commit", "-qm", "main moves")
	runGit(t, writer, "push", "-q", "origin", "main")
	runGit(t, writer, "checkout", "-q", "--detach", head)
	runGit(t, writer, "merge", "-q", "--no-edit", "main")
	runGit(t, writer, "push", "-q", "origin", "HEAD:refs/heads/fleet/writer")
	merged := runGit(t, writer, "rev-parse", "HEAD")
	if text, diff := earlier(head, merged, true); !strings.Contains(text, "Difference since then: empty") || diff != "" {
		t.Errorf("a clean merge of the base: %s\n%s", text, diff)
	}
	mustWriteCleanup(t, filepath.Join(writer, "repair"), "the repair")
	runGit(t, writer, "add", "repair")
	runGit(t, writer, "commit", "-qm", "repair")
	runGit(t, writer, "push", "-q", "origin", "HEAD:refs/heads/fleet/writer")
	if _, diff := earlier(head, runGit(t, writer, "rev-parse", "HEAD"), true); !strings.Contains(diff, "+the repair") || strings.Contains(diff, "from main") {
		t.Errorf("the difference of a repair after a merge of the base:\n%s", diff)
	}
	if text, _ := earlier(strings.Repeat("e", 40), merged, true); !strings.Contains(text, "could not produce it") {
		t.Errorf("an unknown reviewed head: %s", text)
	}
	if text, diff := earlier(strings.Repeat("f", 40), merged, false); !strings.Contains(text, "cannot confirm that it was the same pull request") || diff != "" {
		t.Errorf("a review of perhaps another change: %s\n%s", text, diff)
	}
	if _, err := stageReviewChange(top, input, "main", head); err == nil {
		t.Error("a change was staged for a checkout at another commit")
	}
	if _, err := stageReviewChange(top, input, "main", runGit(t, top, "rev-parse", "HEAD")); err == nil || !strings.Contains(err.Error(), "review-change-unavailable: the head") {
		t.Errorf("a head without a change of its own: %v", err)
	}
	if _, err := review(t.TempDir(), strings.Repeat("e", 40)); err == nil || !strings.Contains(err.Error(), "review-head-unreachable") {
		t.Errorf("review of a commit that was not pushed: %v", err)
	}
	// A review with a repository of its own: another repository with the same commit is no substitute, nor is a kept
	// checkout that moved.
	const wanted = "https://github.com/fixture/alpha.git"
	project := proj(M{"repos": []M{{"id": "alpha", "remote": wanted}}, "integration": M{"staleBaseDays": 0}, "worktree": M{"baseRef": head},
		"environments": []M{{"hostId": "h", "repo": "alpha", "checkoutPath": top}}})
	runGit(t, top, "config", "--local", "protocol.https.allow", "never") // no network
	dir := t.TempDir()
	scoped := func(origin string) (string, error) {
		runGit(t, top, "remote", "set-url", "origin", origin)
		w, _, _, _, err := worktree(dir, "scoped", top, true, []string{root}, nil, project, "h", true, true, false)
		return w, err
	}
	if _, err := scoped("https://github.com/fixture/bravo.git"); err == nil || !strings.Contains(err.Error(), "checkout origin does not match") {
		t.Errorf("review in another repository: %v", err)
	}
	w, err = scoped(wanted)
	noErr(t, err)
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "another commit")
	if _, err := scoped(wanted); err == nil || !strings.Contains(err.Error(), "differs from the requested commit") {
		t.Errorf("a kept review checkout at another commit: %v", err)
	}
}

func startNeedsItsRepository(t *testing.T) {
	const wanted, other = "https://forge.example.invalid/synthetic/alpha.git", "https://forge.example.invalid/synthetic/bravo.git"
	project := M{"repos": []M{{"remote": wanted, "forge": "gitlab"}}}
	yes := true
	for name, p := range map[string]M{"no repository": {}, "local path": {"repos": []M{{"remote": "/local/not-a-forge"}}},
		"two repositories": {"repos": []M{{"remote": wanted, "forge": "gitlab"}, {"remote": wanted, "forge": "gitlab"}}}} {
		if ref, err := startCheckoutOrigin(contract.StartPayload{VerifyCheckoutOrigin: &yes}, proj(p)); err == nil {
			t.Errorf("%s: start bound to %v", name, ref)
		}
	}
	want, err := startCheckoutOrigin(contract.StartPayload{VerifyCheckoutOrigin: &yes}, proj(project))
	if err != nil || want == nil || want.Slug != "synthetic/alpha" {
		t.Fatal(want, err)
	}
	a := fixtureRepo(t)
	b := filepath.Join(filepath.Dir(a), "bravo")
	runGit(t, a, "clone", "-q", a, b)
	runGit(t, a, "remote", "add", "origin", wanted)
	runGit(t, b, "remote", "set-url", "origin", other)
	for _, repo := range []string{a, b} { // no network
		runGit(t, repo, "config", "--local", "protocol.https.allow", "never")
	}
	prepare := func(dir, checkout string) error {
		_, _, _, _, err := worktreeWithCheckoutOrigin(dir, "writer", checkout, true, []string{filepath.Dir(a)}, nil, proj(project), "", true, false, false, want, nil)
		return err
	}
	if err := prepare(t.TempDir(), b); err == nil || !strings.Contains(err.Error(), "checkout origin does not match") {
		t.Errorf("start in the checkout of another repository: %v", err)
	}
	dir := t.TempDir()
	noErr(t, prepare(dir, a))
	runGit(t, b, "remote", "set-url", "origin", wanted) // the same origin and commit, another checkout
	if err := prepare(dir, b); err == nil || !strings.Contains(err.Error(), "different Git checkout") {
		t.Errorf("a kept worktree of another checkout was reused: %v", err)
	}
}
