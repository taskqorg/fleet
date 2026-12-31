package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/executor/supervise"
	"fleet/obs"
)

var releaseVerRe = regexp.MustCompile(`^[1-9][0-9]*\.[0-9]{6}\.(0|[1-9][0-9]*)$`)

type workerSpec struct {
	Kind         string          `json:"kind"` // "harness" or "script"
	Execution    string          `json:"execution"`
	CommandId    string          `json:"commandId"`
	Traceparent  string          `json:"traceparent,omitempty"`
	Session      string          `json:"session"`
	DataDir      string          `json:"dataDir"`
	Dir          string          `json:"dir"`
	ProjectID    string          `json:"projectId,omitempty"`
	Work         string          `json:"work"`
	Root         string          `json:"root"`
	Git          string          `json:"git,omitempty"`
	InputDir     string          `json:"inputDir"`
	Harness      string          `json:"harness"`
	ACP          bool            `json:"acp"`
	Native       string          `json:"native"`
	NativeInput  string          `json:"nativeInput,omitempty"`
	CmdPath      string          `json:"cmdPath"`
	CmdArgs      []string        `json:"cmdArgs"`
	CmdEnv       []string        `json:"cmdEnv"`
	CmdDir       string          `json:"cmdDir"`
	Profile      M               `json:"profile,omitempty"`
	Servers      M               `json:"servers,omitempty"`
	Extra        []string        `json:"extra,omitempty"`
	GitRoots     []any           `json:"gitRoots,omitempty"`
	Guard        *installSet     `json:"guard,omitempty"` // the executor's installPaths: this worker has no home to derive them
	GatewayConns map[string]bool `json:"gatewayConns,omitempty"`
	UseMCP       bool            `json:"useMcp"`
	TimeoutMs    *int64          `json:"timeoutMs,omitempty"`
	Trial        *[2]string      `json:"trial,omitempty"`
	InitialSeq   uint64          `json:"initialSeq"`
	ObserveSpawn bool            `json:"observeSpawn,omitempty"`
	Scoped       bool            `json:"scoped,omitempty"`

	BrowserTools *browserToolTelemetry `json:"browserTools,omitempty"`
	HeavyLocal   *heavyLocalBinding    `json:"heavyLocal,omitempty"`
}

type workerStartReply struct {
	Ok          bool                          `json:"ok"`
	FailReason  string                        `json:"failReason,omitempty"`
	Unknown     bool                          `json:"unknown,omitempty"`
	Pid         int                           `json:"pid,omitempty"`
	Grp         int                           `json:"grp,omitempty"`
	Owned       map[int]string                `json:"owned,omitempty"`
	MCPDir      string                        `json:"mcpDir,omitempty"`
	NativeSpawn *contract.NativeSpawnEvidence `json:"nativeSpawn,omitempty"`
}

type workerRecord struct {
	Seq        uint64          `json:"seq"`
	Kind       string          `json:"kind"` // "owned", "mcp_group", "browser_call", "native", "native_event", "fleet_event", "steer_result", "stopped"
	EventSeq   uint64          `json:"eventSeq,omitempty"`
	ObservedAt int64           `json:"observedAt,omitempty"`
	EventType  string          `json:"eventType,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	Native     string          `json:"native,omitempty"`
	Owned      map[int]string  `json:"owned,omitempty"`
	Pid        int             `json:"pid,omitempty"`
	Identity   string          `json:"identity,omitempty"`
	Target     string          `json:"target,omitempty"` // "browser_call": the site target the run's browser used
	Path       string          `json:"path,omitempty"`   // "browser_call": the target page it loaded successfully
	CommandId  string          `json:"commandId,omitempty"`
	Ok         bool            `json:"ok,omitempty"`
}

type workerControlReq struct {
	Action    string `json:"action"` // "steer", "stop", "ping"
	CommandId string `json:"commandId,omitempty"`
	Text      string `json:"text,omitempty"`
}

type workerControlResp struct {
	Ok       bool   `json:"ok"`
	Accepted bool   `json:"accepted,omitempty"`
	Error    string `json:"error,omitempty"`
}

type workerExit struct {
	CommandID           string                             `json:"commandId,omitempty"`
	WorktreeObservation *contract.WorktreeObservation      `json:"worktreeObservation,omitempty"`
	Status              string                             `json:"status"`
	QuotaRejected       bool                               `json:"quotaRejected,omitempty"`
	OOMKilled           bool                               `json:"oomKilled,omitempty"`
	ExitCode            *int64                             `json:"exitCode,omitempty"`
	StdoutClosed        bool                               `json:"stdoutClosed"`
	CleanupUnknown      bool                               `json:"cleanupUnknown"`
	CleanupCause        workerCleanupCause                 `json:"cleanupCause,omitempty"`
	ProcessesUnresolved bool                               `json:"processesUnresolved,omitempty"`
	TimedOut            bool                               `json:"timedOut"`
	Stopped             bool                               `json:"stopped"`
	Completed           bool                               `json:"completed"`
	Succeeded           bool                               `json:"succeeded"`
	ResultTeardown      bool                               `json:"resultTeardown,omitempty"` // the worker ended a leader lingering after its final native result
	Native              string                             `json:"native,omitempty"`
	Seq                 uint64                             `json:"seq"`
	Orphans             int                                `json:"orphans"`
	MCPDir              string                             `json:"mcpDir,omitempty"`
	StartedAt           time.Time                          `json:"startedAt"`
	CPUSeconds          float64                            `json:"cpuSeconds"`
	HasCPU              bool                               `json:"hasCpu"`
	PeakRSS             uint64                             `json:"peakRss"`
	ScopeMemory         workerScopeMemory                  `json:"scopeMemory,omitzero"`
	Resources           *contract.ExecutionResourceSummary `json:"resources,omitempty"`
	StderrTail          *string                            `json:"stderrTail,omitempty"`
}

func (ex *workerExit) failureReason() string {
	if ex.OOMKilled {
		return contract.RunOutOfMemory
	}
	if ex.QuotaRejected {
		return antigravityQuotaStop
	}
	return ""
}

// The exit record carries only a fixed reason code. stage also validates codes read from disk.
type workerCleanupCause string

const (
	cleanupScanFailed         workerCleanupCause = "process_scan_failed"
	cleanupSettlementScan     workerCleanupCause = "settlement_scan_failed"
	cleanupIdentityUnreadable workerCleanupCause = "owned_identity_unreadable"
	cleanupProcessesRemaining workerCleanupCause = "owned_processes_remaining"
	cleanupHarnessExit        workerCleanupCause = "harness_exit_unconfirmed"
	cleanupStdoutUnconfirmed  workerCleanupCause = "stdout_drain_unconfirmed"
	cleanupMCPOwnerClose      workerCleanupCause = "owner_close_failed"
	cleanupGroupUnconfirmed   workerCleanupCause = "group_cleanup_unconfirmed"
	cleanupOwnedFailed        workerCleanupCause = "owned_cleanup_failed"
	cleanupRunScanFailed      workerCleanupCause = "escaped_process_scan_failed"
	cleanupProtocolFailed     workerCleanupCause = "protocol_outcome_unconfirmed"
)

func (c workerCleanupCause) stage() string {
	switch c {
	case cleanupScanFailed:
		return "observe_owned"
	case cleanupSettlementScan, cleanupIdentityUnreadable, cleanupProcessesRemaining:
		return "settle_owned"
	case cleanupHarnessExit:
		return "shutdown_grace"
	case cleanupStdoutUnconfirmed:
		return "drain_stdout"
	case cleanupMCPOwnerClose:
		return "mcp_owner"
	case cleanupGroupUnconfirmed:
		return "mcp_groups"
	case cleanupOwnedFailed, cleanupRunScanFailed:
		return "cleanup_owned"
	case cleanupProtocolFailed:
		return "protocol"
	}
	return ""
}

func (c *workerCleanupCause) remember(first workerCleanupCause) {
	if *c == "" {
		*c = first
	}
}

func workerSettlementCause(alive bool, err error) workerCleanupCause {
	var unknown identityUnknown
	switch {
	case errors.As(err, &unknown):
		return cleanupIdentityUnreadable
	case err != nil:
		return cleanupSettlementScan
	case alive:
		return cleanupProcessesRemaining
	}
	return ""
}

type workerMCPStore struct {
	mu         sync.Mutex
	root       int
	rootID     string
	fenced     bool
	groupsFile string
	groups     map[int]string
	onGroup    func(pid int, id string)
}

func (s *workerMCPStore) rootState() (int, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.root, s.rootID, s.fenced
}

func (s *workerMCPStore) setRoot(pid int, id string) {
	s.mu.Lock()
	s.root, s.rootID = pid, id
	s.mu.Unlock()
}

func (s *workerMCPStore) fence() {
	s.mu.Lock()
	s.fenced = true
	s.mu.Unlock()
}

func (s *workerMCPStore) snapshot() map[int]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int]string, len(s.groups))
	for k, v := range s.groups {
		out[k] = v
	}
	return out
}

func (s *workerMCPStore) register(pid int, id string, verify func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fenced || s.root == 0 {
		return errors.New("MCP execution launch is not open")
	}
	if err := verify(); err != nil {
		return err
	}
	if prev, ok := s.groups[pid]; ok {
		if prev != id {
			return errors.New("MCP group registration conflicts with retained identity")
		}
		return nil
	}
	if err := appendJSONLine(s.groupsFile, M{"pid": pid, "identity": id}); err != nil {
		return err
	}
	s.groups[pid] = id
	if err := verify(); err != nil {
		return err
	}
	if s.onGroup != nil {
		s.onGroup(pid, id)
	}
	return nil
}

func appendJSONLine(path string, v any) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(enc(v) + "\n"); err != nil {
		return err
	}
	return f.Sync()
}

// acquireReleasePin holds LOCK_SH on <dataDir>/active-releases/<ver>.lock so fleet-update keeps this worker's
// release directory and its managed harness/tool pins until the worker exits.
func acquireReleasePin(dataDir string) *os.File {
	if dataDir == "" {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(self)
	if err != nil {
		return nil
	}
	ver := filepath.Base(filepath.Dir(resolved))
	if !releaseVerRe.MatchString(ver) {
		return nil
	}
	dir := filepath.Join(dataDir, "active-releases")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, ver+".lock"), os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH); err != nil {
		f.Close()
		return nil
	}
	return f
}

func workerDirFor(root, execution string) string {
	return filepath.Join(root, "workers", execution)
}

func workerSockPath(workerDir string) (sockPath string, cleanupDir string, err error) {
	candidate := filepath.Join(workerDir, "worker.sock")
	if len(candidate) <= 95 {
		return candidate, "", nil
	}
	dir, err := os.MkdirTemp("", "fw-")
	if err != nil {
		return "", "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	sockPath = filepath.Join(dir, "s")
	if err := os.WriteFile(filepath.Join(workerDir, "sock.path"), []byte(sockPath), 0o600); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	return sockPath, dir, nil
}

func readWorkerSockPath(workerDir string) string {
	if b, err := os.ReadFile(filepath.Join(workerDir, "sock.path")); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	return filepath.Join(workerDir, "worker.sock")
}

func removeWorkerDir(root, execution string) {
	dir := workerDirFor(root, execution)
	if b, err := os.ReadFile(filepath.Join(dir, "sock.path")); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			sockDir := filepath.Dir(s)
			if strings.HasPrefix(filepath.Base(sockDir), "fw-") {
				_ = os.RemoveAll(sockDir)
			}
		}
	}
	logGoPhaseSummary(dir, execution)
	_ = os.RemoveAll(dir)
}

type workerLogWriter struct {
	mu  sync.Mutex
	f   *os.File
	seq uint64
}

func (w *workerLogWriter) emit(rec workerRecord) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seq++
	rec.Seq = w.seq
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := w.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return w.f.Sync()
}

// harnessCacheProfile: the launch profile of a harness turn of any kind with the project cache root (T-FLT-1232).
func harnessCacheProfile(cmd *exec.Cmd, spec *workerSpec) (M, error) {
	pp, err := goCacheLaunchProfile(cmd, spec.DataDir, spec.ProjectID, spec.Profile, spec.GitRoots)
	if err == nil && (spec.Harness == "claude" || spec.Harness == "antigravity") {
		addDirWritableRoots(cmd, pp)
	}
	if err == nil && spec.Harness == "antigravity" && !jIsTrue(pp, "readOnly") {
		addAntigravityGoTool(cmd)
	}
	return pp, err
}

func runWorker(args []string) error {
	if len(args) != 1 && (len(args) != 2 || args[1] != "browser-authority" && args[1] != "capture-authority") {
		return errors.New("run-worker requires worker directory")
	}
	workerDir := args[0]
	ready := os.NewFile(3, "worker-ready")
	if ready == nil {
		return errors.New("worker ready pipe missing")
	}
	unix.CloseOnExec(3)
	replyOnce := sync.Once{}
	sendReply := func(r workerStartReply) {
		replyOnce.Do(func() {
			_, _ = ready.WriteString(enc(r) + "\n")
			_ = ready.Close()
		})
	}
	defer sendReply(workerStartReply{Ok: false, FailReason: "worker exited before starting"})

	var authority *browserAuthority
	var capturePipe *os.File
	if len(args) == 2 && args[1] == "capture-authority" {
		if err := protectCaptureMemory(); err != nil {
			return err
		}
		unix.CloseOnExec(4)
		capturePipe = os.NewFile(4, "capture-authority")
		defer capturePipe.Close()
	}
	if len(args) == 2 && args[1] == "browser-authority" {
		unix.CloseOnExec(4)
		pipe := os.NewFile(4, "browser-authority")
		err := json.NewDecoder(pipe).Decode(&authority)
		pipe.Close()
		if err != nil || authority == nil {
			return errors.New("browser authority unavailable")
		}
	}

	spec, err := loadWorkerSpec(workerDir)
	if err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}
	var scope string
	if spec.Scoped {
		scope, err = verifyWorkerScope(workerDir)
		if err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
	}
	// Before anything the run starts, so their spans hang under the run.
	run := startRunSpans(&spec, time.Now().UnixMilli())
	if err := useManagedTools(); err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}
	if pin := acquireReleasePin(spec.DataDir); pin != nil {
		defer pin.Close()
	}
	var wlock *os.File
	if spec.Scoped {
		// systemd-run moves itself to the scope before exec, retaining the
		// launch lock and the existing handshake and authority descriptors.
		fd := 3 + len(args)
		unix.CloseOnExec(fd)
		wlock = os.NewFile(uintptr(fd), "worker.lock")
	} else {
		wlock, err = lockWorker(workerDir)
	}
	if err != nil || wlock == nil {
		if err == nil {
			err = errors.New("worker lock descriptor missing")
		}
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}
	defer wlock.Close()
	if scope != "" {
		writeWorkerMemoryScope(workerDir, scope)
	}
	// A poller that replaced itself in place reaps this worker by pid (reapReattachedWorker).
	_ = os.WriteFile(filepath.Join(workerDir, "worker.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)

	evFile, err := os.OpenFile(filepath.Join(workerDir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}
	defer evFile.Close()
	lw := &workerLogWriter{f: evFile}

	sockPath, cleanupSockDir, err := workerSockPath(workerDir)
	if err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}
	if cleanupSockDir != "" {
		defer os.RemoveAll(cleanupSockDir)
	}
	_ = os.Remove(sockPath)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}
	defer listener.Close()
	if err := os.Chmod(sockPath, 0o600); err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
		return err
	}

	var mcp *mcpOwner
	var mcpStore *workerMCPStore
	if spec.UseMCP || len(spec.Servers) > 0 || spec.HeavyLocal != nil {
		mcpStore = &workerMCPStore{
			groupsFile: filepath.Join(workerDir, "mcp_groups.jsonl"),
			groups:     map[int]string{},
			onGroup: func(pid int, id string) {
				_ = lw.emit(workerRecord{Kind: "mcp_group", Pid: pid, Identity: id})
			},
		}
		mcp, err = newLocalMCPOwner(mcpStore, spec.Execution)
		if err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		mcp.browser = authority
		mcp.mu.Lock()
		mcp.heavyLocal = spec.HeavyLocal
		mcp.mu.Unlock()
		if authority != nil && authority.Access.TargetId != nil {
			target := *authority.Access.TargetId
			var mu sync.Mutex
			seen := map[string]bool{}
			mcp.onBrowserCall = func(path string) bool {
				mu.Lock()
				defer mu.Unlock()
				if !validBrowserCallPath(path) {
					return false
				}
				if seen[path] {
					return true
				}
				if len(seen) >= maxVerifiedPaths || lw.emit(workerRecord{Kind: "browser_call", Target: target, Path: path}) != nil {
					return false
				}
				seen[path] = true
				return true
			}
		}
		mcp.browserTools = spec.BrowserTools
		if spec.Kind == "harness" && contract.IsACPHarness(spec.Harness) && runtime.GOOS == "linux" && has(spec.Servers, "project-browser") {
			if exePath, hash, ok := ownerBrowserExecutable(spec.Servers); ok {
				mcp.browserOutsideGuard = true
				mcp.browserExecutable = exePath
				mcp.browserExecHash = hash
				mcp.browserDataDir = spec.DataDir
				mcp.browserBaseEnv = browserOwnerEnv(spec.CmdEnv)
			}
		}
		defer func() {
			_ = mcp.close()
			removeMCPOwnerDir(mcp.dir)
		}()
	}

	cmd := &exec.Cmd{Path: spec.CmdPath, Args: append([]string(nil), spec.CmdArgs...), Env: append([]string(nil), spec.CmdEnv...), Dir: spec.CmdDir}
	passEnv(cmd, "GOMAXPROCS")
	passWorkerGoToolEnv(cmd)
	if capturePipe != nil {
		if spec.Kind != "script" || spec.UseMCP || cmd.Path != exe() || len(cmd.Args) != 3 || cmd.Args[1] != "design-capture-client" {
			return errCaptureBroker
		}
		cmd.ExtraFiles = []*os.File{capturePipe}
	}
	var sess Session
	if spec.Kind == "harness" {
		servers := spec.Servers
		if servers == nil {
			servers = M{}
		}
		if mcp != nil {
			receiptRoot, err := canon(spec.Dir)
			if err != nil {
				sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
				return err
			}
			// Set before the harness starts, so no call can arrive earlier.
			env, err := ownProjectEnv(servers, mcp.socket)
			if err != nil {
				sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
				return err
			}
			mcp.mu.Lock()
			mcp.projectEnv = env
			mcp.mu.Unlock()
			servers, err = spec.wrapHarnessMCPServers(mcp.socket, receiptRoot)
			if err != nil {
				sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
				return err
			}
		}
		h := Harnesses[spec.Harness]
		if h == nil {
			err := errors.New("unknown harness")
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		if err := h.WireMCP(cmd, spec.Profile, servers, spec.Extra); err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: "browser-prefix-unbound: " + err.Error()})
			return err
		}
		pp, err := harnessCacheProfile(cmd, &spec)
		if err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: "Go cache: " + err.Error()})
			return err
		}
		cmd, sess = h.Protocol(cmd, spec.Root, spec.Native, pp, servers)
		if cs, ok := sess.(*codexSession); ok {
			cs.marks = filepath.Join(spec.DataDir, "codex-instructions")
		}
		if as, ok := sess.(*acpSession); ok {
			as.readRoots = []string{spec.InputDir}
			if has(spec.Servers, "project-browser") {
				as.readRoots = append(as.readRoots, browserCaptureDir(spec.DataDir, spec.Execution))
			}
		}
	} else {
		if mcp != nil {
			cmd.Env = append(cmd.Env, "FLEET_MCP_OWNER="+mcp.socket)
		}
	}

	if spec.HeavyLocal != nil && mcp != nil {
		if err := installHeavyGoShim(cmd, mcp.dir); err != nil {
			return err
		}
		setEnv(cmd, "FLEET_HEAVY_CONTROL", mcp.socket)
		setEnv(cmd, "FLEET_HEAVY_EXECUTOR", exe())
		setEnv(cmd, mcpOwnerPIDKey, strconv.Itoa(os.Getpid()))
	}
	if err := markRun(cmd, spec.DataDir, spec.Execution); err != nil {
		sendReply(workerStartReply{Ok: false, FailReason: "run temporary directory: " + err.Error()})
		return err
	}
	if spec.Kind == "harness" && spec.Harness == "claude" {
		prompt, err := stageClaudeSystemPrompt(runTempDir(spec.DataDir, spec.Execution), spec.Profile)
		if err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: "Claude system prompt file: " + err.Error()})
			return err
		}
		defer os.Remove(prompt) // Also remove it if setup or spawn fails before normal run cleanup.
		cmd.Args = append(cmd.Args, "--system-prompt-file", prompt)
	}

	protocol := sess != nil
	var stdin io.WriteCloser
	if spec.NativeInput != "" || protocol {
		if stdin, err = cmd.StdinPipe(); err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
	}

	var stderr, stdoutFile, pr, pw, rawLog, outLog *os.File
	if spec.Kind == "harness" {
		if stderr, err = os.Create(filepath.Join(spec.Dir, spec.Execution+".stderr")); err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		defer stderr.Close()
		cmd.Stderr = stderr
		if pr, pw, err = os.Pipe(); err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		cmd.Stdout = pw
		if rawLog, err = os.Create(filepath.Join(spec.Dir, spec.Execution+".native.jsonl")); err != nil {
			pr.Close()
			pw.Close()
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		if protocol {
			if outLog, err = os.OpenFile(filepath.Join(spec.Dir, spec.Execution+".protocol-out.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
				pr.Close()
				pw.Close()
				rawLog.Close()
				sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
				return err
			}
		}
	} else {
		output := filepath.Join(spec.Dir, "output")
		if stdoutFile, err = os.Create(filepath.Join(output, "script.stdout")); err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		defer stdoutFile.Close()
		if stderr, err = os.Create(filepath.Join(output, "script.stderr")); err != nil {
			sendReply(workerStartReply{Ok: false, FailReason: err.Error()})
			return err
		}
		defer stderr.Close()
		cmd.Stdout, cmd.Stderr = stdoutFile, stderr
	}
	closePipeSide := func() {
		if pr != nil {
			pr.Close()
		}
		if rawLog != nil {
			rawLog.Close()
		}
		if outLog != nil {
			outLog.Close()
		}
	}

	var ident string
	var identErr error
	var generation *string
	if spec.ObserveSpawn {
		generation = nativeLaunchGeneration(cmd, spec.Harness, releaseHarnesses(), version)
	}
	var worktreeAtStart *contract.WorktreeObservation
	if spec.Kind == "harness" {
		worktreeAtStart = observeRunWorktree(spec.Git, spec.Work, spec.Root != spec.Dir, "start")
	}

	if spec.Kind == "harness" && contract.IsACPHarness(spec.Harness) {
		if err := guardHarnessCommand(cmd); err != nil {
			if pw != nil {
				pw.Close()
			}
			closePipeSide()
			sendReply(workerStartReply{Ok: false, FailReason: "harness did not start: " + err.Error()})
			return err
		}
	}
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, KillLeftovers: protocol, Started: func(pid int) { ident, identErr = identity(pid) }})
	if err != nil {
		if pw != nil {
			pw.Close()
		}
		closePipeSide()
		prefix := "harness did not start: "
		var report *contract.NativeSpawnEvidence
		if spec.Kind == "script" {
			prefix = "script spawn failed: "
		} else {
			report = nativeSpawnEvidence(err, generation)
		}
		sendReply(workerStartReply{Ok: false, FailReason: prefix + err.Error(), NativeSpawn: report})
		return err
	}
	if pw != nil {
		pw.Close()
	}

	l := &live{
		cmd:       cmd,
		proc:      proc,
		exited:    proc.Done(),
		native:    spec.Native,
		seq:       spec.InitialSeq,
		completed: spec.Kind == "script",
		owned:     map[int]string{},
		journaled: map[int]bool{},
		metrics:   newRunMetrics(spec.GatewayConns),
		started:   time.Now(),
		timeoutMs: spec.TimeoutMs,
	}
	emitWorktree := func(observation *contract.WorktreeObservation) {
		l.seq++
		_ = lw.emit(workerRecord{Kind: "fleet_event", EventSeq: l.seq, EventType: string(contract.FleetEventTypeWorktreeObservation),
			Data: json.RawMessage(enc(observation))})
	}
	if worktreeAtStart != nil {
		emitWorktree(worktreeAtStart)
	}

	if !protocol {
		l.group = proc.Pid
	}
	if spec.Kind == "harness" && NewBlocks != nil {
		l.blocks = NewBlocks()
	}
	if spec.TimeoutMs != nil && *spec.TimeoutMs > 0 {
		l.deadline = time.Now().Add(time.Duration(*spec.TimeoutMs) * time.Millisecond)
	}
	killFail := func() {
		proc.End(errors.New("the run did not start"))
		proc.Wait()
		closePipeSide()
	}
	// Claude's stdin stays open until its result, so a steer can join the running turn.
	var claude *claudeInput
	if spec.NativeInput != "" && !protocol {
		_, werr := stdin.Write([]byte(spec.NativeInput))
		if spec.Harness == "claude" {
			claude = &claudeInput{stdin: stdin}
		} else {
			stdin.Close()
		}
		if werr != nil {
			killFail()
			sendReply(workerStartReply{Ok: false, Unknown: true})
			return werr
		}
	}
	if identErr != nil {
		killFail()
		sendReply(workerStartReply{Ok: false, Unknown: true})
		return identErr
	}
	l.owned[proc.Pid] = ident
	_ = l.observe()
	ownedFile := filepath.Join(workerDir, "owned.jsonl")
	for pid, id := range l.owned {
		if err := appendJSONLine(ownedFile, M{"pid": pid, "identity": id}); err != nil {
			killFail()
			sendReply(workerStartReply{Ok: false, Unknown: true})
			return err
		}
		l.journaled[pid] = true
	}
	if mcpStore != nil {
		mcpStore.setRoot(proc.Pid, ident)
	}
	if mcp != nil {
		mcp.readyOnce.Do(func() { close(mcp.ready) })
	}

	lines := make(chan string, 1024)
	var mu sync.Mutex
	var stdoutEOF bool
	l.lines = lines
	if protocol {
		l.wire = &wire{session: sess, stdin: stdin, log: outLog}
		meta, err := writeFrame(stdin, outLog, sess.Initialize())
		if err != nil {
			killFail()
			sendReply(workerStartReply{Ok: false, Unknown: true})
			return err
		}
		lines <- enc(meta)
	}
	if spec.Kind == "harness" {
		w := l.wire
		acpProto := spec.ACP
		errtrack.Go("worker.stdout", func() {
			readStdout(pr, rawLog, w, acpProto, lines, &stdoutEOF, func() bool { mu.Lock(); defer mu.Unlock(); return l.stopped })
		})
	} else {
		close(lines)
	}

	mcpDir := ""
	if mcp != nil {
		mcpDir = mcp.dir
	}
	var report *contract.NativeSpawnEvidence
	if spec.ObserveSpawn {
		report = nativeSpawnEvidence(nil, generation)
	}
	sendReply(workerStartReply{Ok: true, Pid: proc.Pid, Grp: proc.Pid, Owned: l.owned, MCPDir: mcpDir, NativeSpawn: report})

	var closedSock atomic.Bool
	var quotaRejected bool
	var cleanupCause workerCleanupCause // protected by mu
	markCleanupUnknown := func(cause workerCleanupCause) {
		l.cleanupUnknown = true
		cleanupCause.remember(cause)
	}
	mcpCleanupAttempted := false // protected by mu
	killOwned := func() error {
		if protocol {
			_ = l.observe() // Final cleanup verifies ownership after the leader exits.
			proc.Kill()
			if !mcpCleanupAttempted {
				// The worker loop first gives each guardian a chance to end its group.
				return nil
			}
		}
		return l.cleanup()
	}
	errtrack.Go("worker.sock", func() {
		for {
			c, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			if closedSock.Load() {
				c.Close()
				return
			}
			errtrack.Go("worker.conn", func() {
				defer c.Close()
				if uid, err := peerUID(c); err != nil || uid != os.Geteuid() {
					return
				}
				var req workerControlReq
				if json.NewDecoder(c).Decode(&req) != nil {
					return
				}
				var resp workerControlResp
				switch req.Action {
				case "ping":
					resp.Ok = true
				case "stop":
					mu.Lock()
					l.stopped = true
					proc.Ending(context.Canceled)
					if killOwned() == nil {
						resp.Ok, resp.Accepted = true, true
					} else {
						markCleanupUnknown(cleanupOwnedFailed)
					}
					mu.Unlock()
					if resp.Accepted {
						_ = lw.emit(workerRecord{Kind: "stopped", CommandId: req.CommandId, Ok: true})
					}
				case "steer":
					sent := false
					if claude != nil && req.Text != "" {
						sent = claude.steer(req.Text, req.CommandId)
					}
					if l.wire != nil {
						l.wire.mu.Lock()
						if l.wire.session != nil && l.wire.stdin != nil && req.Text != "" {
							if frame := l.wire.session.Steer(req.Text, req.CommandId); frame != nil {
								_, serr := writeFrame(l.wire.stdin, l.wire.log, frame)
								sent = serr == nil
							}
						}
						l.wire.mu.Unlock()
					}
					resp.Ok = sent
				}
				_ = json.NewEncoder(c).Encode(resp)
			})
		}
	})

	recordOwned := func() {
		mu.Lock()
		defer mu.Unlock()
		// A missed sample leaves the last owned identities intact. Final cleanup
		// takes fresh snapshots and checks whether those incarnations are gone.
		_ = l.observe()
		added := map[int]string{}
		for pid, id := range l.owned {
			if l.journaled[pid] {
				continue
			}
			_ = appendJSONLine(ownedFile, M{"pid": pid, "identity": id})
			l.journaled[pid] = true
			added[pid] = id
		}
		if len(added) > 0 {
			_ = lw.emit(workerRecord{Kind: "owned", Owned: added})
		}
	}

	resultSeen := false // protected by mu
	handleLine := func(line string) bool {
		v, derr := dec(line)
		event, isObj := v.(M)
		if derr != nil || !isObj {
			event = M{"type": "unparsed", "raw": line}
		}
		if h := Harnesses[spec.Harness]; h != nil {
			event = h.Normalize(event)
		}
		if claude != nil {
			if command := claude.observe(event); command != "" {
				_ = lw.emit(workerRecord{Kind: "steer_result", CommandId: command, Ok: true})
			}
		}
		atMs := nowMs()
		if l.metrics != nil {
			l.metrics.observeEvent(spec.Harness, event, atMs)
		}
		projection := M{}
		if l.blocks != nil {
			projection = l.blocks.Project(spec.Harness, event, uint64(atMs))
		}
		run.observe(event, projection, atMs)
		n, _ := projection["session"].(string)
		if n != "" && (!l.nativeObserved || n != l.native) {
			l.native, l.nativeObserved = n, true
			_ = lw.emit(workerRecord{Kind: "native", Native: n})
		}
		kind := "unknown"
		ev := typed[harnessEvent](event)
		if k, ok := valStr(ev.Type); ok {
			kind = k
		}
		if kind == "steer.result" {
			steer := typed[steerResult](event)
			_ = lw.emit(workerRecord{Kind: "steer_result", CommandId: str0(steer.CommandID), Ok: steer.Ok != nil && *steer.Ok})
		}
		// ACP reports a steer on the event that carries it (acpSession.taken).
		if command, ok := str(event["steered"]); ok {
			_ = lw.emit(workerRecord{Kind: "steer_result", CommandId: command, Ok: true})
		}
		if command, ok := str(event["refusedSteer"]); ok {
			_ = lw.emit(workerRecord{Kind: "steer_result", CommandId: command})
		}
		mu.Lock()
		if kind == string(contract.FleetEventTypeProtocolFailed) && !l.stopped && !preTurnRejected(event) {
			markCleanupUnknown(cleanupProtocolFailed)
			l.stopped = true
			proc.Ending(errors.New("the protocol failed"))
		}
		if kind == "turn.failed" && event["stopReason"] == antigravityQuotaStop {
			quotaRejected = true
		}
		if projection["completed"] == true {
			l.completed = true
		}
		mu.Unlock()
		l.seq++
		retained := maps.Clone(event)
		retained["fleetNormalized"] = projection
		_ = lw.emit(workerRecord{Kind: "native_event", EventSeq: l.seq, ObservedAt: atMs, EventType: kind, Data: json.RawMessage(enc(retained))})
		if kind == "turn.completed" || kind == "turn.failed" || kind == "result" || ev.event() == "result" {
			emitWorktree(observeRunWorktree(spec.Git, spec.Work, spec.Root != spec.Dir, "turn"))
		}
		// A final native result on a plain-stdout harness (Claude) starts the same grace: the result records the
		// harness outcome only, so the leader and every owned descendant must still be seen to settle.
		// An error result is final too: it settles the run the same way, and the leader's status decides the outcome.
		// A task notification's result is not the prompt's: the run goes on to the prompt's own.
		finalResult := !protocol && spec.Kind == "harness" && (kind == "result" && !ev.notificationResult() || ev.event() == "result")
		if finalResult && claude != nil {
			finalResult = claude.turnEnded()
		}
		if finalResult {
			mu.Lock()
			resultSeen = true
			mu.Unlock()
		}
		return finalResult || protocol && (kind == "turn.completed" || kind == "turn.failed" || kind == string(contract.FleetEventTypeProtocolFailed))
	}

	cleanup := func() bool {
		var closeErr, groupErr error
		if mcp != nil {
			closeErr = mcp.close()
			groupErr = cleanupMCPPIDs(mcpStore.snapshot(), nil)
			if groupErr != nil {
				l.seq++
				_ = lw.emit(workerRecord{Kind: "fleet_event", EventSeq: l.seq, EventType: "mcp.cleanup_unknown", Data: json.RawMessage(enc(M{"reason": groupErr.Error(), "ownershipRetained": true}))})
			}
		}
		mu.Lock()
		mcpCleanupAttempted = true
		ownedErr := l.cleanup()
		if closeErr != nil {
			markCleanupUnknown(cleanupMCPOwnerClose)
		}
		if groupErr != nil {
			markCleanupUnknown(cleanupGroupUnconfirmed)
		}
		if ownedErr != nil {
			markCleanupUnknown(cleanupOwnedFailed)
		}
		mu.Unlock()
		if ownedErr != nil {
			l.seq++
			_ = lw.emit(workerRecord{Kind: "fleet_event", EventSeq: l.seq, EventType: string(contract.FleetEventTypeProcessCleanupUnknown), Data: json.RawMessage(enc(M{"reason": ownedErr.Error()}))})
		}
		orphans, scanErr := cleanupRun(spec.DataDir, spec.Execution)
		l.orphans = orphans
		if scanErr != nil {
			mu.Lock()
			markCleanupUnknown(cleanupRunScanFailed)
			mu.Unlock()
		}
		return groupErr == nil && scanErr == nil
	}

	beat := time.NewTicker(tickEvery)
	defer beat.Stop()
	var deadlineC <-chan time.Time
	var deadlineTimer *time.Timer
	if !l.deadline.IsZero() {
		deadlineTimer = time.NewTimer(max(time.Millisecond, time.Until(l.deadline)))
		defer deadlineTimer.Stop()
		deadlineC = deadlineTimer.C
	}
	linesOpen := lines != nil
	if !linesOpen {
		l.eof = true
	}
	exitedSent := false
	var shutdownC <-chan time.Time
	stdoutForcedClosed := false
	processesSettled, processesUnresolved := false, false
	var settlementCause workerCleanupCause
	// A plain-stdout harness gets its owned-tree teardown once the leader has exited after a final result, whichever
	// was seen last. Other exits keep the single teardown after the loop.
	exitCleaned := false
	// The worker killed a leader that was still alive when the grace after its final native result ended.
	resultTeardown := false // protected by mu
	teardownFailed := false // protected by mu; the worker's own kill failed, so no exit will be awaited
	settleCompleted := func() {
		mu.Lock()
		done := resultSeen
		mu.Unlock()
		if protocol || !exitedSent || exitCleaned || !done {
			return
		}
		exitCleaned = true
		// Descendants can keep stdout open after the leader exits; the leader's own exit status stays its own.
		processesUnresolved = !cleanup()
		shutdownC = time.After(workerShutdownGrace)
	}
	checkProcesses := func() {
		mu.Lock()
		defer mu.Unlock()
		alive, err := l.aliveOwned()
		settlementCause = workerSettlementCause(alive, err)
		if err == nil {
			processesSettled = !alive
		} else if !protocol && settlementCause == cleanupSettlementScan {
			processesSettled = true
			markCleanupUnknown(settlementCause)
		}
	}
	for {
		mu.Lock()
		failed := teardownFailed
		mu.Unlock()
		if failed || exitedSent && l.eof && processesSettled {
			break
		}
		var lc <-chan string
		if linesOpen {
			lc = lines
		}
		var ex <-chan struct{}
		if !exitedSent {
			ex = l.exited
		}
		select {
		case line, ok := <-lc:
			if !ok {
				l.eof, linesOpen = true, false
				continue
			}
			if handleLine(line) && !exitedSent && shutdownC == nil {
				shutdownC = time.After(workerShutdownGrace)
			}
			if exitedSent {
				// The result can be read after the leader exited; owned descendants that were never sampled
				// (the run marker still finds them) are settled by the same teardown.
				settleCompleted()
			}
		case <-ex:
			exitedSent = true
			shutdownC = nil
			if protocol {
				// Descendants can keep stdout open or await their MCP owner.
				processesUnresolved = !cleanup()
				shutdownC = time.After(workerShutdownGrace)
			}
			settleCompleted()
			checkProcesses()
		case <-shutdownC:
			shutdownC = nil
			mu.Lock()
			if exitedSent {
				if !l.eof {
					stdoutForcedClosed = true
					_ = pr.Close()
				}
				if !processesSettled {
					cleanupCause.remember(settlementCause)
				}
				processesUnresolved = processesUnresolved || !processesSettled
				processesSettled = true
				l.cleanupUnknown = l.cleanupUnknown || processesUnresolved
			} else if !l.exitedNow() {
				switch {
				case l.stopped:
					// An accepted stop already signalled the leader; its exit is the stop's, not an unconfirmed one.
				case resultSeen:
					// The final native result already states the harness outcome. The leader only lingers (a
					// background task, a slow shutdown), so this teardown ends the run without making it unknown.
					resultTeardown = true
					proc.Ending(nil)
				default:
					proc.Ending(errors.New("the harness did not exit"))
					markCleanupUnknown(cleanupHarnessExit)
				}
				if err := killOwned(); err != nil {
					// The leader may stay alive: report unknown instead of waiting for an exit that may not come.
					resultTeardown = false
					teardownFailed = true
					markCleanupUnknown(cleanupOwnedFailed)
				}
			}
			mu.Unlock()
		case <-deadlineC:
			if spec.Kind == "script" && spec.HeavyLocal != nil && mcp != nil {
				waited, parked := mcp.heavyWaitElapsed()
				remaining := time.Until(l.deadline) + waited
				if parked || remaining > 0 {
					if parked {
						remaining = max(remaining, tickEvery)
					}
					deadlineTimer.Reset(remaining)
					continue
				}
			}
			deadlineC = nil
			mu.Lock()
			if !l.exitedNow() && !l.stopped {
				l.timedOut, l.stopped = true, true
				proc.Ending(context.DeadlineExceeded)
				l.seq++
				_ = lw.emit(workerRecord{Kind: "fleet_event", EventSeq: l.seq, EventType: string(contract.FleetEventTypeScriptTimeout), Data: json.RawMessage(enc(contract.ScriptTimeout{TimeoutMs: l.timeoutMs}))})
				if killOwned() != nil {
					markCleanupUnknown(cleanupOwnedFailed)
				}
			}
			mu.Unlock()
		case <-beat.C:
			recordOwned()
			if exitedSent && !processesSettled {
				checkProcesses()
			}
		}
	}

	closedSock.Store(true)
	listener.Close()
	// A steer the harness never took waits for the next turn.
	var untaken []string
	if claude != nil {
		untaken = claude.drain()
	}
	if l.wire != nil {
		l.wire.mu.Lock()
		if as, ok := l.wire.session.(*acpSession); ok {
			untaken = as.untaken()
		}
		l.wire.mu.Unlock()
	}
	for _, command := range untaken {
		_ = lw.emit(workerRecord{Kind: "steer_result", CommandId: command})
	}
	if l.wire != nil {
		l.wire.mu.Lock()
		if l.wire.log != nil {
			l.wire.log.Close()
		}
		l.wire.mu.Unlock()
	}
	if !protocol && !exitCleaned {
		processesUnresolved = !cleanup()
	}
	if processesUnresolved {
		// Retain any identities learned during cleanup for a later startup retry.
		recordOwned()
	}
	var code *int64
	if l.state() != nil && l.state().Exited() {
		c := int64(l.state().ExitCode())
		code = &c
	}
	mu.Lock()
	_ = l.observe()
	// An EOF already read before grace expired still confirms the drain.
	// A known pre-turn refusal can return from the reader without EOF.
	// After a failed teardown the loop left without draining stdout: the reader may still run, so its flag is not read.
	stdoutClosed := spec.Kind != "harness" || !teardownFailed && stdoutEOF
	if !stdoutClosed && (l.completed || resultSeen || stdoutForcedClosed) {
		markCleanupUnknown(cleanupStdoutUnconfirmed)
	}
	res := buildExecutionResourceSummary(l)
	var cpu float64
	for _, c := range l.cpu {
		cpu += c
	}
	// Only the worker's own kill of a leader it saw alive counts as this teardown. A leader that exited by itself
	// in the same instant keeps its own exit status.
	tornDown := false
	if st := l.state(); resultTeardown && st != nil {
		ws, ok := st.Sys().(syscall.WaitStatus)
		tornDown = ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
	}
	succeeded := l.state() != nil && l.state().Success() || tornDown && l.completed
	cleanupUnknown := l.cleanupUnknown
	exitCleanupCause := cleanupCause
	timedOut := l.timedOut
	stopped := l.stopped
	completed := l.completed
	quotaStopped := quotaRejected
	mu.Unlock()
	l.seq++
	run.finish(l.blocks, nowMs())
	ex := workerExit{
		CommandID:           spec.CommandId,
		Status:              runStatus(cleanupUnknown, timedOut || quotaStopped, stopped, succeeded && completed),
		QuotaRejected:       quotaStopped,
		ExitCode:            code,
		StdoutClosed:        stdoutClosed,
		CleanupUnknown:      cleanupUnknown,
		CleanupCause:        exitCleanupCause,
		ProcessesUnresolved: processesUnresolved,
		TimedOut:            timedOut,
		Stopped:             stopped,
		Completed:           completed,
		Succeeded:           succeeded,
		ResultTeardown:      tornDown,
		Native:              l.native,
		Seq:                 l.seq,
		Orphans:             l.orphans,
		MCPDir:              mcpDir,
		StartedAt:           l.started,
		CPUSeconds:          cpu,
		HasCPU:              len(l.cpu) > 0,
		PeakRSS:             l.peakRSS,
		Resources:           res,
		StderrTail:          stderrTail(spec.Dir, spec.Execution, code),
	}
	if spec.Kind == "harness" {
		ex.WorktreeObservation = observeRunWorktree(spec.Git, spec.Work, spec.Root != spec.Dir, "exit")
	}
	if scope != "" {
		ex.ScopeMemory = workerScopeMemory{
			Peak: memoryBytes(cgroupValue(scope, "memory.peak")), Limit: memoryBytes(cgroupValue(scope, "memory.max")),
		}
	}
	return writeWorkerExit(workerDir, ex)
}

// runStatus is a run's outcome from its exit and cleanup evidence.
func runStatus(cleanupUnknown, cut, stopped, succeeded bool) string {
	switch {
	case cleanupUnknown:
		return "unknown"
	case cut: // the time limit or the provider's quota ended it
	case stopped:
		return "stopped"
	case succeeded:
		return "completed"
	}
	return "failed"
}

func writeWorkerExit(workerDir string, ex workerExit) error {
	tmpExit := filepath.Join(workerDir, "exit.json.tmp")
	if err := os.WriteFile(tmpExit, []byte(enc(ex)), 0o600); err != nil {
		return err
	}
	return os.Rename(tmpExit, filepath.Join(workerDir, "exit.json"))
}

// ---- Poller-side worker client & reattachment ----

type liveWorker struct {
	dir            string
	sock           string
	trial          *[2]string
	lastSeq        uint64
	offset         int64
	scoped         bool
	scopePeak      uint64
	scopeOOM       uint64
	scopeKillNoOOM bool
	ancestorOOM    ancestorOOMSnapshot
	noStartReply   bool
}

func (e *executor) spawnWorker(c contract.Command, spec workerSpec, authority *browserAuthority) (*live, error) {
	return e.spawnWorkerWithCapture(c, spec, authority, nil)
}

func (e *executor) spawnWorkerWithCapture(c contract.Command, spec workerSpec, authority *browserAuthority, capture *captureUploadAuthority) (*live, error) {
	spec.Scoped = e.workerSlicePath != ""
	if capture == nil {
		spec.HeavyLocal = e.heavyLocalBinding()
		if spec.HeavyLocal != nil {
			spec.HeavyLocal.ReceiptDir = runTempDir(e.root, spec.Execution)
		}
	}
	spec.Traceparent = str0(c.Traceparent())
	if spec.Kind == "harness" {
		// The worker's environment carries no PATH: hand it the Git the executor finds.
		if git, err := exec.LookPath("git"); err == nil {
			spec.Git = git
		}
	}
	if has(spec.Servers, "project-browser") {
		spec.BrowserTools = &browserToolTelemetry{
			Root: e.root, Host: e.host, Traceparent: str0(c.Traceparent()), ExecutionID: spec.Execution, Run: c.Run(),
		}
	}
	wdir := workerDirFor(e.root, spec.Execution)
	if err := os.MkdirAll(wdir, 0o700); err != nil {
		return nil, err
	}
	if err := writeWorkerSpec(wdir, spec); err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer pr.Close()
	cmd := newCmd(exe(), e.root)
	cmd.Args = append(cmd.Args, "run-worker", wdir)
	setEnv(cmd, "GOMAXPROCS", workerGoProcs())
	if e.workerGoToolExec != "" && e.workerGoToolLock != "" {
		setEnv(cmd, "GOFLAGS", "-toolexec="+e.workerGoToolExec)
		setEnv(cmd, goToolLockEnv, e.workerGoToolLock)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err == nil {
		defer devNull.Close()
		cmd.Stdin, cmd.Stdout = devNull, devNull
	}
	if werr, err := os.OpenFile(filepath.Join(wdir, "worker.stderr"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		defer werr.Close()
		cmd.Stderr = werr
	}
	cmd.ExtraFiles = []*os.File{pw}
	if authority != nil {
		pipe, err := browserPipe(authority)
		if err != nil {
			pw.Close()
			return nil, err
		}
		defer pipe.Close()
		cmd.Args = append(cmd.Args, "browser-authority")
		cmd.ExtraFiles = append(cmd.ExtraFiles, pipe)
	}

	if capture != nil {
		if authority != nil || !isDesignCaptureJob(c) || capture.Execution != spec.Execution || protectCaptureMemory() != nil {
			pw.Close()
			return nil, errCaptureBroker
		}
		pipe, err := browserPipe(capture)
		if err != nil {
			pw.Close()
			return nil, errCaptureBroker
		}
		defer pipe.Close()
		cmd.Args = append(cmd.Args, "capture-authority")
		cmd.ExtraFiles = append(cmd.ExtraFiles, pipe)
	}

	var lock *os.File
	var ancestorOOM ancestorOOMSnapshot
	if spec.Scoped {
		if e.workerSlicePath != "" {
			ancestorOOM = snapshotAncestorOOM(e.workerSlicePath)
			free, _, ok := memory()
			fmt.Fprintln(os.Stderr, workBudgetLine("/sys/fs/cgroup", e.workerSlicePath, spec.Execution, free, ok))
		}
		lock, err = lockWorker(wdir)
		if err != nil {
			pw.Close()
			return nil, err
		}
		defer lock.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, lock)
		scopeWorkerCommand(cmd, wdir, e.workerScopeProperties...)
	}
	run := obs.Run{ExecutionID: spec.Execution}
	tp, _, _ := strings.Cut(runTrace(&spec), " ")
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd, SameGroup: true, Context: obs.WithRun(obs.WithRemote(context.Background(), tp), run)})
	if err != nil {
		pw.Close()
		return nil, err
	}
	if lock != nil {
		lock.Close() // Only the scoped process holds the lock from here.
	}
	pw.Close()

	var rep workerStartReply
	line, rerr := bufio.NewReader(pr).ReadString('\n')
	unconfirmed := func(err error) error {
		if personalScriptJob(c) {
			return errors.Join(errWorkerStartUnknown, err)
		}
		return err
	}
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return nil, unconfirmed(rerr)
	}
	if line == "" {
		if spec.Scoped {
			// A signalled launcher with no reply can be the scope's OOM victim.
			_ = proc.Wait()
			if state := cmd.ProcessState; state != nil && !state.Exited() {
				return &live{
					command: c, native: spec.Native, seq: spec.InitialSeq, trial: spec.Trial, started: time.Now(),
					worker: &liveWorker{dir: wdir, scoped: true, noStartReply: true, ancestorOOM: ancestorOOM},
				}, nil
			}
			return nil, unconfirmed(errors.New("scoped worker exited without reporting start status. Check the systemd user manager"))
		}
		return nil, unconfirmed(errors.New("worker exited without reporting start status"))
	}
	if err := json.Unmarshal([]byte(line), &rep); err != nil {
		return nil, unconfirmed(err)
	}
	if !rep.Ok {
		if rep.Unknown {
			return nil, errWorkerStartUnknown
		}
		if rep.NativeSpawn != nil {
			return nil, &nativeSpawnError{reason: rep.FailReason, spawn: rep.NativeSpawn}
		}
		return nil, errors.New(rep.FailReason)
	}
	l := &live{
		command:     c,
		native:      spec.Native,
		seq:         spec.InitialSeq,
		completed:   spec.Kind == "script",
		owned:       rep.Owned,
		journaled:   map[int]bool{},
		started:     time.Now(),
		group:       rep.Grp,
		trial:       spec.Trial,
		nativeSpawn: rep.NativeSpawn,
		worker: &liveWorker{
			dir:         wdir,
			sock:        readWorkerSockPath(wdir),
			trial:       spec.Trial,
			scoped:      spec.Scoped,
			ancestorOOM: ancestorOOM,
		},
	}
	if rep.MCPDir != "" {
		if _, err := e.db.Exec("UPDATE launches SET mcp_dir=? WHERE execution=?", rep.MCPDir, spec.Execution); err != nil {
			_ = workerStop(l.worker.sock, "")
			return nil, unconfirmed(err)
		}
	}
	if err := e.ownGroup(spec.Execution, rep.Grp, l); err != nil {
		_ = workerStop(l.worker.sock, "")
		return nil, errWorkerStartUnknown
	}
	return l, nil
}

var errWorkerStartUnknown = errors.New("worker start outcome unknown")

func workerCall(sock string, req workerControlReq) (workerControlResp, error) {
	var resp workerControlResp
	if err := privateSocket(sock); err != nil {
		return resp, err
	}
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return resp, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(workerControlTimeout))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return resp, err
	}
	if err := json.NewDecoder(c).Decode(&resp); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return resp, fmt.Errorf("%w: %v", errWorkerReplyTimeout, err)
		}
		return resp, err
	}
	return resp, nil
}

// errWorkerReplyTimeout: the request was delivered and the reply did not come in time.
var errWorkerReplyTimeout = errors.New("worker reply timed out")

func workerStop(sock, cid string) error {
	resp, err := workerCall(sock, workerControlReq{Action: "stop", CommandId: cid})
	if err != nil || !resp.Accepted {
		if err == nil {
			err = errors.New("worker stop not accepted")
		}
		return err
	}
	return nil
}

// A detached worker can commit its exit before its stop control reply reaches
// the executor. Keep that stop open for normal exit settlement only with
// positive proof from this worker; an unconfirmed exit cannot prove a stop.
func workerStoppedOnDisk(workerDir, commandID string) bool {
	exit, found, err := readWorkerExit(workerDir)
	return err == nil && found && commandID != "" && exit.CommandID == commandID &&
		exit.Status == "stopped" && exit.Stopped &&
		!exit.CleanupUnknown && !exit.ProcessesUnresolved && !exit.TimedOut && !exit.QuotaRejected
}

func workerSteer(sock, cid, text string) bool {
	resp, err := workerCall(sock, workerControlReq{Action: "steer", CommandId: cid, Text: text})
	return err == nil && resp.Ok
}

// reapReattachedWorker waits for a worker that an earlier image of this process started. After an in-place replacement
// the worker is still this process's child and nothing else waits for it, so it would stay a zombie. A pid that is not
// our child fails at once.
func reapReattachedWorker(workerDir string) {
	b, err := os.ReadFile(filepath.Join(workerDir, "worker.pid"))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return
	}
	errtrack.Go("worker.reap", func() {
		var ws unix.WaitStatus
		for {
			if _, err := unix.Wait4(pid, &ws, 0, nil); err != unix.EINTR {
				return
			}
		}
	})
}

const workerControlTimeout = 5 * time.Second

// A protocol turn can finish while its server stays open. Give EOF on stdin time to shut it down before forcing an
// unconfirmed process outcome. A variable only so the test binary, when it runs as the worker, can shorten the wait.
var workerShutdownGrace = 5 * time.Second

func lockWorker(workerDir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(workerDir, "worker.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("worker lock held: %w", err)
	}
	return f, nil
}

// workerLockAlive checks whether worker.lock is held by the launched worker or its scope launcher.
func workerLockAlive(workerDir string) (alive bool, err error) {
	lockPath := filepath.Join(workerDir, "worker.lock")
	f, err := os.Open(lockPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return true, nil
		}
		// Existing cleanup callers treat a true result as a fence, even if the lock check failed.
		return true, err
	}
	return false, nil
}

func readWorkerExit(workerDir string) (*workerExit, bool, error) {
	b, err := os.ReadFile(filepath.Join(workerDir, "exit.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var ex workerExit
	if err := json.Unmarshal(b, &ex); err != nil {
		return nil, true, err
	}
	return &ex, true, nil
}

func readWorkerSpec(workerDir string) (*workerSpec, bool) {
	b, err := os.ReadFile(filepath.Join(workerDir, "spec.json"))
	if err != nil {
		return nil, false
	}
	var s workerSpec
	if json.Unmarshal(b, &s) != nil {
		return nil, false
	}
	return &s, true
}

func readWorkerPIDLines(path string) map[int]string {
	ids, _ := workerPIDLines(path)
	return ids
}

func workerPIDLines(path string) (map[int]string, error) {
	out := map[int]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row struct {
			Pid      int    `json:"pid"`
			Identity string `json:"identity"`
		}
		if json.Unmarshal([]byte(line), &row) == nil && row.Pid > 0 && row.Identity != "" {
			out[row.Pid] = row.Identity
		} else {
			err = errors.New("invalid worker process identity")
		}
	}
	return out, err
}

func (e *executor) drainWorkerEvents(execution string, l *live) error {
	w := l.worker
	f, err := os.Open(filepath.Join(w.dir, "events.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if w.offset > 0 {
		if _, err := f.Seek(w.offset, io.SeekStart); err != nil {
			return err
		}
	}
	r := bufio.NewReader(f)
	for {
		line, rerr := r.ReadString('\n')
		if !strings.HasSuffix(line, "\n") {
			// Incomplete line at EOF: leave w.offset before this fragment.
			break
		}
		w.offset += int64(len(line))
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if rerr != nil {
				break
			}
			continue
		}
		var rec workerRecord
		if json.Unmarshal([]byte(trimmed), &rec) != nil {
			if rerr != nil {
				break
			}
			continue
		}
		if rec.Seq <= w.lastSeq {
			if rerr != nil {
				break
			}
			continue
		}
		if err := e.applyWorkerRecord(execution, l, rec); err != nil {
			return err
		}
		w.lastSeq = rec.Seq
		if rerr != nil {
			break
		}
	}
	return nil
}

func (e *executor) applyWorkerRecord(execution string, l *live, rec workerRecord) error {
	var binding string
	var stops antigravityQuotaStops
	if rec.Kind == "native_event" && rec.EventType == string(contract.FleetEventTypeLimitReading) {
		binding, stops = antigravityRunQuota(l.command, rec.Data)
	}
	if binding != "" {
		e.antigravityQuotaMu.Lock()
		defer e.antigravityQuotaMu.Unlock()
	}
	return e.inTx(func() error {
		// Reserve the SQLite writer before steer_result reads the command.
		// The checkpoint rolls back with the record and its outbox writes.
		if _, err := e.ex.Exec("UPDATE launches SET worker_seq=? WHERE execution=?", rec.Seq, execution); err != nil {
			return err
		}
		switch rec.Kind {
		case "owned":
			if l.owned == nil {
				l.owned = map[int]string{}
			}
			for pid, id := range rec.Owned {
				if _, err := e.ex.Exec("INSERT OR IGNORE INTO owned(execution,pid,identity) VALUES(?,?,?)", execution, pid, id); err != nil {
					return err
				}
				l.owned[pid] = id
			}
		case "mcp_group":
			if _, err := e.ex.Exec("INSERT OR IGNORE INTO mcp_groups(execution,pid,identity) VALUES(?,?,?)", execution, rec.Pid, rec.Identity); err != nil {
				return err
			}
		case "browser_call":
			e.recordSiteCall(execution, rec.Target, rec.Path)
		case "native":
			sid, err := workOf(l.command)
			if err != nil {
				return err
			}
			if _, err := e.ex.Exec("INSERT OR REPLACE INTO sessions(id,native) VALUES(?,?)", sid, rec.Native); err != nil {
				return err
			}
			if err := e.receipt(l.command, "started", rec.Native); err != nil {
				return err
			}
			l.native = rec.Native
		case "native_event":
			if binding != "" {
				if err := putAntigravityQuota(e.ex, binding, stops); err != nil {
					return err
				}
			}
			if rec.EventSeq > l.seq {
				l.seq = rec.EventSeq
			}
			if err := e.nativeEventAt(l.command, rec.EventSeq, rec.EventType, rec.Data, rec.ObservedAt); err != nil {
				return err
			}
		case "fleet_event":
			if rec.EventSeq > l.seq {
				l.seq = rec.EventSeq
			}
			if err := e.event(l.command, rec.EventSeq, contract.FleetEventType(rec.EventType), rec.Data); err != nil {
				return err
			}
		case "steer_result":
			if b, ok := e.commandBody(rec.CommandId, true); ok {
				if err := e.finish(commandOf(b), okStatus(rec.Ok), ""); err != nil {
					return err
				}
			}
		case "stopped":
			l.stopped = true
		}
		return nil
	})
}

func (e *executor) finishScopedWorkerRun(execution string, l *live, oom bool, memory workerScopeMemory) (bool, error) {
	orphans, cleanupErr := cleanupRun(e.root, execution)
	status := "stopped"
	switch {
	case oom:
		status = "failed"
	case cleanupErr != nil:
		status = "unknown"
	}
	// The worker may have emitted more events than this poller observed.
	exit := workerExit{
		Status: status, OOMKilled: oom, Stopped: l.stopped,
		Native: l.native, Seq: uint64(nowMs()), StartedAt: l.started,
		Orphans: orphans, ScopeMemory: memory,
	}
	if cleanupErr != nil {
		exit.CleanupUnknown = true
		exit.CleanupCause = cleanupRunScanFailed
		exit.ProcessesUnresolved = true
	}
	if err := writeWorkerExit(l.worker.dir, exit); err != nil {
		return false, err
	}
	return e.finishWorkerRun(execution, l, &exit)
}

func (e *executor) finishWorkerRun(execution string, l *live, ex *workerExit) (bool, error) {
	l.native = ex.Native
	l.stopped = ex.Stopped
	l.timedOut = ex.TimedOut
	l.cleanupUnknown = ex.CleanupUnknown
	l.completed = ex.Completed
	l.orphans = ex.Orphans
	l.eof = ex.StdoutClosed
	l.workerExit = ex
	removeRunFiles(e.root, execution)
	executionSpan(execution, l)
	var ownedRemaining *bool
	if !ex.CleanupUnknown {
		ownedRemaining = new(bool)
	}
	closed := contract.ProcessClosed{
		WorktreeObservation:             ex.WorktreeObservation,
		ExitCode:                        ex.ExitCode,
		TurnCompleted:                   &ex.Completed,
		StdoutClosed:                    ex.StdoutClosed,
		ObservedOwnedProcessesRemaining: ownedRemaining,
		CleanupUnknown:                  ex.CleanupUnknown,
		Resources:                       ex.Resources,
		ScopeMemory:                     ex.ScopeMemory.contract(),
		StderrTail:                      ex.StderrTail,
	}
	if ex.StdoutClosed && !ex.CleanupUnknown && !ex.ProcessesUnresolved && ex.Status != "unknown" {
		if sid, err := workOf(l.command); err == nil {
			e.compactRunLogs(e.commandDir(sid, workspaceKey(l.command)), execution)
		}
	}
	if personalScriptJob(l.command) {
		if err := e.finishPersonalScriptRun(execution, l, ex, closed); err != nil {
			return false, err
		}
		return e.finishWorkerStops(execution, l)
	}
	sid, err := workOf(l.command)
	if err != nil {
		return false, err
	}
	dir := e.commandDir(sid, workspaceKey(l.command))
	closed.McpListed = mcpListedAtClose(dir, execution, ex.Status == "completed")
	output := []string{"output"}
	if st, err := os.Lstat(filepath.Join(dir, "worktree", "output")); err == nil && st.IsDir() {
		output = []string{"worktree", "output"}
	}
	var declared []string
	if e.artifacts(dir, output, execution, &declared) != nil {
		e.personalOutputCollectionSkipped(l.command, dir)
		if l.trial != nil {
			removeTrial(l.trial[0], l.trial[1])
		}
		if err := e.finishClosed(l.command, "failed", l.native, ex, closed); err != nil {
			return false, err
		}
		return e.finishWorkerStops(execution, l)
	}
	e.workerDiagnostics(dir, execution, l.command, ex.Seq+1)
	if personalAgentRun(l.command) {
		e.dropPersonalOutput(l.command, dir, output)
	}
	e.declared = declared
	if l.trial != nil {
		if err := e.event(l.command, ex.Seq+2, contract.FleetEventTypeTrialRemoved, contract.TrialRemoved{Removed: removeTrial(l.trial[0], l.trial[1])}); err != nil {
			return false, err
		}
	}
	if err := e.finishClosed(l.command, ex.Status, l.native, ex, closed); err != nil {
		return false, err
	}
	return e.finishWorkerStops(execution, l)
}

func (e *executor) workerDiagnostics(dir, execution string, c contract.Command, seq uint64) {
	var diagnostics []string
	if err := e.artifacts(dir, []string{execution + ".mcp"}, execution, &diagnostics); err != nil {
		_ = e.event(c, seq, "mcp.diagnostics_unavailable", M{"reason": "safe receipt collection failed"})
	}
}

func mcpListedAtClose(dir, execution string, completed bool) map[string]bool {
	folder := execution + ".mcp"
	entries, err := os.ReadDir(filepath.Join(dir, folder))
	if err != nil {
		return nil
	}
	listed := map[string]bool{}
	unknown := map[string]bool{}
	servers := map[string]string{sha([]byte("fleet")): "fleet", sha([]byte("code")): "code"}
	for _, entry := range entries {
		suffix, receipt := strings.CutPrefix(entry.Name(), "mcp-lifecycle-")
		hash, _, _ := strings.Cut(suffix, "-")
		server := servers[hash]
		if !receipt || server == "" || listed[server] {
			continue
		}
		if status := readMCPListing(dir, folder, entry); status == nil {
			unknown[server] = true
			delete(listed, server)
		} else if *status || completed && !unknown[server] {
			listed[server] = *status
		}
	}
	return listed
}

func readMCPListing(dir, folder string, entry os.DirEntry) *bool {
	if !entry.Type().IsRegular() {
		return nil
	}
	f, err := openInside(dir, []string{folder, entry.Name()})
	if err != nil {
		return nil
	}
	defer f.Close()
	d := json.NewDecoder(f)
	var listed *bool
	for {
		var record M
		switch err := d.Decode(&record); err {
		case io.EOF:
			return listed
		case nil:
			if value, ok := record["listed"].(bool); ok {
				listed = &value
			}
		default:
			return nil
		}
	}
}

func (e *executor) finishWorkerStops(execution string, l *live) (bool, error) {
	// l.stopped is the worker's own record; a stop delivered before a natural exit is settled as well.
	rs, err := e.db.Query("SELECT body FROM commands WHERE json_extract(body,'$.executionId')=? AND json_extract(body,'$.kind')='stop' AND terminal=0", execution)
	if err != nil {
		return false, err
	}
	var bodies []string
	for rs.Next() {
		var b string
		rs.Scan(&b)
		bodies = append(bodies, b)
	}
	rs.Close()
	st := "stopped"
	if l.cleanupUnknown || (l.workerExit != nil && l.workerExit.ProcessesUnresolved) {
		st = "unknown"
	}
	for _, b := range bodies {
		if err := e.finish(commandOf(b), st, l.native); err != nil {
			return false, err
		}
	}
	return true, nil
}

// baseEnvState snapshots PATH and tool env vars before useManagedTools mutates them so unix.Exec starts clean.
type baseEnvState struct {
	path string
	vars map[string]*string
}

func captureBaseEnv(keys map[string]string) baseEnvState {
	s := baseEnvState{path: os.Getenv("PATH"), vars: map[string]*string{}}
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			c := v
			s.vars[k] = &c
		} else {
			s.vars[k] = nil
		}
	}
	return s
}

func (s baseEnvState) restore() {
	_ = os.Setenv("PATH", s.path)
	for k, v := range s.vars {
		if v == nil {
			_ = os.Unsetenv(k)
		} else {
			_ = os.Setenv(k, *v)
		}
	}
}

// selfExecTarget returns the resolved current/fleet-executor binary path when this poller runs inside a versioned
// release tree and current now points to another installed release.
func selfExecTarget() string {
	if selfPath == "" {
		return ""
	}
	return selfExecTargetFrom(selfPath)
}

func selfExecTargetFrom(resolvedSelf string) string {
	releaseDir := filepath.Dir(resolvedSelf)
	ver := filepath.Base(releaseDir)
	if !releaseVerRe.MatchString(ver) {
		return ""
	}
	currentLink := filepath.Join(filepath.Dir(releaseDir), "current", filepath.Base(resolvedSelf))
	resolvedCur, err := filepath.EvalSymlinks(currentLink)
	if err != nil || resolvedCur == resolvedSelf {
		return ""
	}
	nextVer := filepath.Base(filepath.Dir(resolvedCur))
	if !releaseVerRe.MatchString(nextVer) || !isFile(resolvedCur) {
		return ""
	}
	return resolvedCur
}

// writeWorkerSpec writes the worker's spec with the executor's install set: the detached worker has an empty
// environment and no home to derive it from.
func writeWorkerSpec(wdir string, spec workerSpec) error {
	if err := requireInstallSet(); err != nil {
		return err
	}
	set := installSetNow()
	spec.Guard = &set
	return os.WriteFile(filepath.Join(wdir, "spec.json"), []byte(enc(spec)), 0o600)
}

// loadWorkerSpec reads the spec and takes the install set from it.
func loadWorkerSpec(workerDir string) (workerSpec, error) {
	var spec workerSpec
	b, err := os.ReadFile(filepath.Join(workerDir, "spec.json"))
	if err == nil {
		err = json.Unmarshal(b, &spec)
	}
	if gerr := takeInstallSet(spec.Guard); err == nil {
		err = gerr
	}
	return spec, err
}
