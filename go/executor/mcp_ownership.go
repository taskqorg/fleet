package main

// Local MCP ownership extends the existing execution journal, never the task scheduler.
import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"modernc.org/sqlite"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/executor/supervise"
)

type mcpOwner struct {
	browser                *browserAuthority
	onBrowserCall          func(path string) bool // the browser loaded path on the managed target (action browser-call); false: not recorded
	browserTools           *browserToolTelemetry
	browserOutsideGuard    bool              // Linux ACP runs sit inside bwrap; run fleet-browser-chromium from the unguarded worker
	browserExecutable      string            // host-bound Chromium path from spec.Servers["project-browser"], verified in installPaths
	browserExecHash        string            // SHA-256 of browserExecutable at worker start
	browserDataDir         string            // executor data dir for runTempDir validation
	browserBaseEnv         []string          // trusted host PATH/locale/TLS vars from worker spec.CmdEnv
	projectEnv             *projectEnvConfig // the project environment this run may call; nil: none
	heavyLocal             *heavyLocalBinding
	heavyWaitMu            sync.Mutex
	heavyWaiters           int
	heavyWaitSince         time.Time
	heavyWaitTotal         time.Duration
	local                  *workerMCPStore
	execution, dir, socket string
	listener               *net.UnixListener
	ready                  chan struct{}
	mu                     sync.Mutex
	readyOnce              sync.Once
	closed                 bool
	generations            map[string]*mcpGeneration
	connections            map[*net.UnixConn]bool
	pending                sync.WaitGroup
}

// mcpLaunchSpec: the members of a trusted MCP launch spec (a binding) the executor reads; the spec itself passes on to
// the guardian and the bound command as written.
type mcpLaunchSpec struct {
	ReceiptPath       string    `json:"receiptPath"`
	PathPolicy        string    `json:"pathPolicy"`
	Generation        string    `json:"generation"`
	Dependency        string    `json:"dependency"`
	Command           string    `json:"command"`
	TargetSha256      string    `json:"targetSha256"`
	Dependencies      jsonValue `json:"dependencies"`      // name -> path, for mcpPrivatePath
	OwnedDependencies jsonValue `json:"ownedDependencies"` // names, for mcpPrivatePath
	Tools             []any     `json:"tools"`             // the selected tool names, for filterMCP
}

// ownerRequest: one request on an execution's MCP owner socket: a guardian's registration (identity, with generation,
// dependency, command and targetSha256 for an owned dependency), or action prepare or lookup.
type ownerRequest struct {
	Action            string            `json:"action"`
	Identity          string            `json:"identity"`
	Generation        string            `json:"generation"`
	Dependency        string            `json:"dependency"`
	Command           string            `json:"command"`
	TargetSha256      string            `json:"targetSha256"`
	Scene             string            `json:"scene"`
	HTMLSHA           string            `json:"htmlSha256"`
	Path              string            `json:"path"` // browser-call: the target page the browser loaded
	HeavyInvocation   *heavyInvocation  `json:"heavyInvocation,omitempty"`
	RecordInvocation  bool              `json:"recordInvocation,omitempty"`
	Tool              string            `json:"tool"` // project-env: the tool and its arguments
	Arguments         map[string]any    `json:"arguments"`
	Dependencies      map[string]string `json:"dependencies"`
	OwnedDependencies []string          `json:"ownedDependencies"`
	Args              []string          `json:"args,omitempty"`
	ChildHome         string            `json:"childHome,omitempty"`
	BrowserZoom       int               `json:"browserZoom,omitempty"`

	Capture *contract.BrowserCaptureObservation `json:"capture"`
}

// ownerRequestOf: the owner request of v, an ownerRequest or its JSON.
func ownerRequestOf(v any) ownerRequest {
	if r, ok := v.(ownerRequest); ok {
		return r
	}
	return typed[ownerRequest](v)
}

// decodeObject reads one JSON value from d (numbers as json.Number): an object or null, as a struct decode admits.
func decodeObject(d *json.Decoder) (any, error) {
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, ok := v.(M); !ok && v != nil {
		return nil, errors.New("JSON value is not an object")
	}
	return v, nil
}

// ownerAnswer: the owner's answer to a request; the guardian passes the identity and error members on as they came.
type ownerAnswer struct {
	Registered  bool      `json:"registered"`
	Error       string    `json:"error"`
	ExecutionId jsonValue `json:"executionId"`
	ErrorKind   jsonValue `json:"errorKind"`
	ErrorCode   jsonValue `json:"errorCode"`
}

func newLocalMCPOwner(local *workerMCPStore, execution string) (*mcpOwner, error) {
	dir, err := mcpOwnerDir()
	if err != nil {
		return nil, err
	}
	o := &mcpOwner{local: local, execution: execution, dir: dir, socket: filepath.Join(dir, "owner.sock"), ready: make(chan struct{}), connections: map[*net.UnixConn]bool{}, generations: map[string]*mcpGeneration{}}
	o.listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: o.socket, Net: "unix"})
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err = os.Chmod(o.socket, 0600); err != nil {
		o.listener.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	errtrack.Go("mcp.accept", func() { o.accept() })
	return o, nil
}

// MCP socket paths enter native argv. Keep their random portion a fixed width within the old maximum.
func mcpOwnerDir() (string, error) {
	for {
		dir := nativeTempPath(os.TempDir(), "fleet-mcp-")
		err := os.Mkdir(dir, 0700)
		if !os.IsExist(err) {
			return dir, err
		}
	}
}

func (o *mcpOwner) accept() {
	for {
		c, err := o.listener.AcceptUnix()
		if err != nil {
			return
		}
		o.mu.Lock()
		if o.closed {
			o.mu.Unlock()
			c.Close()
			return
		}
		o.connections[c] = true
		o.pending.Add(1)
		o.mu.Unlock()
		errtrack.Go("mcp.register", func() {
			defer o.pending.Done()
			defer c.Close()
			defer func() { o.mu.Lock(); delete(o.connections, c); o.mu.Unlock() }()
			c.SetDeadline(time.Now().Add(probeWait))
			received, err := decodeObject(json.NewDecoder(c))
			if err != nil {
				return
			}
			request := typed[ownerRequest](received)
			select {
			case <-o.ready:
			case <-time.After(probeWait):
				return
			}

			if request.Action == "project-env" {
				o.serveProjectEnv(c, request)
				return
			}
			if request.Action == "run-browser" {
				o.serveBrowserRun(c, request)
				return
			}
			if request.Action == "heavy-local" {
				o.serveHeavyLocal(c, request)
				return
			}

			o.mu.Lock()
			if o.closed {
				o.mu.Unlock()
				return
			}
			pid, uid, err := mcpPeer(c)
			if err == nil && uid != os.Geteuid() {
				err = errors.New("MCP peer owner differs")
			}
			answer := M{}
			keep := false
			var end func()
			if err == nil {
				if request.Action == "prepare" || request.Action == "lookup" || request.Generation != "" {
					answer, keep, end, err = o.generationRequest(c, pid, request)
				} else {
					err = o.register(pid, request.Identity)
					if err == nil {
						keep = true
						end = func() {}
					}
				}
			}
			if answer == nil {
				answer = M{}
			}
			answer["registered"] = err == nil
			answer["executionId"] = o.execution
			if err != nil {
				answer["error"] = err.Error()
				var sqliteErr *sqlite.Error
				var errno syscall.Errno
				if errors.As(err, &sqliteErr) {
					answer["errorKind"], answer["errorCode"] = "sqlite", sqliteErr.Code()
				} else if errors.As(err, &errno) {
					answer["errorKind"], answer["errorCode"] = "system", int(errno)
				}
			}
			o.mu.Unlock()
			writeErr := json.NewEncoder(c).Encode(answer)
			if keep && err == nil {
				if writeErr == nil {
					c.SetDeadline(time.Time{})
					io.Copy(io.Discard, c)
				}
				o.mu.Lock()
				end()
				o.mu.Unlock()
			}

		})
	}
}
func descendant(pid, root int) bool {
	table, err := processes()
	if err != nil {
		return false
	}
	parents := map[int]int{}
	for _, p := range table {
		parents[p.pid] = p.ppid
	}
	seen := map[int]bool{}
	for pid > 1 && !seen[pid] {
		if pid == root {
			return true
		}
		seen[pid] = true
		pid = parents[pid]
	}
	return false
}
func (o *mcpOwner) register(pid int, id string) error {
	return o.registerPeer(pid, id, false)
}
func (o *mcpOwner) registerPeer(pid int, id string, ownerChild bool) error {
	verifyWith := func(root int, rootID string) error {
		actual, e := identity(pid)
		if e != nil || id == "" || actual != id {
			return errors.New("MCP guardian identity differs")
		}
		actual, e = identity(root)
		if e != nil || actual != rootID || !(descendant(pid, root) || ownerChild && descendant(pid, os.Getpid())) {
			return errors.New("MCP guardian belongs to another execution")
		}
		group, e := syscall.Getpgid(pid)
		if e != nil || group != pid {
			return errors.New("MCP guardian is not its group leader")
		}
		path, e := processExecutable(pid)
		self, _ := filepath.EvalSymlinks(exe())
		if e != nil || path != self {
			return errors.New("MCP guardian executable differs")
		}
		return nil
	}
	root, rootID, fenced := o.local.rootState()
	if fenced || root == 0 {
		return errors.New("MCP execution launch is not open")
	}
	return o.local.register(pid, id, func() error { return verifyWith(root, rootID) })
}
func (o *mcpOwner) close() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	o.readyOnce.Do(func() { close(o.ready) })
	o.local.fence()
	o.listener.Close()
	for c := range o.connections {
		c.Close()
	}
	o.mu.Unlock()
	o.pending.Wait()
	return nil
}

// The guardian stays a live incarnation after the actual server exits. Only it signals its own group.
func mcpGuardian(args []string) error {
	if len(args) != 2 {
		return errors.New("MCP guardian needs local owner and launch spec")
	}
	if g, e := syscall.Getpgid(os.Getpid()); e != nil || g != os.Getpid() {
		return errors.New("MCP guardian requires its own process group")
	}
	control := os.NewFile(3, "owner-lifetime")
	if control == nil {
		return errors.New("MCP owner lifetime missing")
	}
	if st, e := control.Stat(); e != nil || st.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("MCP owner lifetime is not a pipe")
	}
	syscall.CloseOnExec(3)
	status := os.NewFile(4, "server-status")
	if status == nil {
		return errors.New("MCP private status pipe missing")
	}
	if st, e := status.Stat(); e != nil || st.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("MCP private status is not a pipe")
	}
	syscall.CloseOnExec(4)
	defer status.Close()
	defer control.Close()
	report := M{"stage": "ownership", "registration": "unknown", "guardianPid": os.Getpid(), "provenance": "guardian-private-status", "outcome": "unknown"}
	reported := false
	publish := func() {
		if !reported {
			json.NewEncoder(status).Encode(report)
			status.Close()
			reported = true
		}
	}
	defer publish()
	kill := func() { syscall.Kill(-os.Getpid(), syscall.SIGKILL) }
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	defer signal.Stop(signals)
	errtrack.Go("mcp-guardian.signal", func() { <-signals; kill() })
	ended := make(chan struct{})
	errtrack.Go("mcp-guardian.control", func() { io.Copy(io.Discard, control); close(ended); kill() })
	c, err := dialMCPOwner(args[0])
	if err != nil {
		return err
	}
	defer func() { publish(); c.Close() }()
	c.SetDeadline(time.Now().Add(probeWait))
	id, err := identity(os.Getpid())
	if err != nil {
		return err
	}
	report["guardianIdentity"] = id
	spec, err := dec(args[1]) // passed on to the bound command as written
	if err != nil {
		return err
	}
	s := typed[mcpLaunchSpec](spec)
	if err = json.NewEncoder(c).Encode(M{"identity": id, "generation": s.Generation, "dependency": s.Dependency, "command": s.Command, "targetSha256": s.TargetSha256}); err != nil {
		return err
	}
	received, err := decodeObject(json.NewDecoder(c))
	if err != nil {
		return errors.New("MCP ownership acknowledgement unknown; no server start")
	}
	answer := typed[ownerAnswer](received)
	if !answer.Registered {
		report["registration"] = "refused"
		report["refusalReason"] = answer.Error
		report["errorKind"], report["errorCode"] = answer.ErrorKind.V, answer.ErrorCode.V
		return errors.New("MCP ownership refused: " + answer.Error)
	}
	report["registration"] = "acknowledged"
	report["executionId"] = answer.ExecutionId.V
	report["stage"] = "binding"
	c.SetDeadline(time.Time{})
	errtrack.Go("mcp-guardian.owner", func() { io.Copy(io.Discard, c); kill() })
	cmd, cleanup, err := mcpBoundCommand(spec)
	if err != nil {
		return err
	}
	defer cleanup()
	select {
	case <-ended:
		return errors.New("MCP owner closed before start")
	default:
	}
	current, err := identity(os.Getpid())
	if err != nil || current != id {
		return errors.New("MCP incarnation changed before work")
	}
	discard, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer discard.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, discard
	if s.Dependency == sceneChromium {
		cmd = sceneChromiumCommand(cmd, discard)
	}
	report["stage"] = "spawn"
	// The server stays in this guardian's process group: the guardian's group kill ends it with its descendants.
	var proc *supervise.Proc
	if proc, err = supervise.Spawn(supervise.Spec{Cmd: cmd, SameGroup: true}); err == nil {
		proc.Wait()
		report["stage"] = "server-exit"
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			report["signal"], report["outcome"] = int(ws.Signal()), "signaled"
		} else {
			report["exitCode"], report["outcome"] = cmd.ProcessState.ExitCode(), "exited"
		}
	}
	publish()
	os.Stdout.Close() // downstream sees server exit, while this guardian still owns orphaned descendants
	<-ended
	return err
}
func privateSocket(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("MCP socket must be absolute")
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil || !parent.IsDir() || parent.Mode().Perm() != 0700 || owner(parent) != os.Geteuid() {
		return errors.New("MCP owner directory unsafe")
	}
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0600 || owner(st) != os.Geteuid() {
		return errors.New("MCP owner socket unsafe")
	}
	return nil
}

// cleanupMCPGroups never sends a bare stored PGID a signal. Missing guardian plus a surviving group stays unknown.
func cleanupMCPGroups(db *sql.DB, execution string) error {
	rows, err := db.Query("SELECT pid,identity FROM mcp_groups WHERE execution=?", execution)
	if err != nil {
		return err
	}
	ids := map[int]string{}
	for rows.Next() {
		var pid int
		var id string
		if err = rows.Scan(&pid, &id); err != nil {
			rows.Close()
			return err
		}
		ids[pid] = id
	}
	rows.Close()
	return cleanupMCPPIDs(ids, func(pid int, id string) error {
		_, err := db.Exec("DELETE FROM mcp_groups WHERE execution=? AND pid=? AND identity=?", execution, pid, id)
		return err
	})
}

func cleanupMCPPIDs(ids map[int]string, after func(pid int, id string) error) error {
	for pid, id := range ids {
		actual, e := identity(pid)
		if e == nil && actual == id {
			if e = signalOwned(pid, id, syscall.SIGUSR1); e != nil && !gone(pid, id) {
				return e
			}
		}
		// Existing reconciliation's bounded exit observation; timeout is uncertainty, never permission to rerun.
		absent := false
		for i := 0; i < 20; i++ {
			if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
				absent = true
				break
			}

			time.Sleep(100 * time.Millisecond)
		}
		if !absent {
			return fmt.Errorf("MCP group %d cleanup unknown; ownership retained", pid)
		}
		if after != nil {
			if err := after(pid, id); err != nil {
				return err
			}
		}
	}
	return nil
}

type mcpChild struct {
	cmd             *exec.Cmd
	proc            *supervise.Proc // the guardian, which kills its own group once control closes
	control, status *os.File
	in              io.WriteCloser
	out             io.ReadCloser
	done            chan error
}

func startMCPChild(socket string, spec any, root string, input io.Reader, output io.Writer, direct bool, extraEnv ...string) (*mcpChild, error) {
	return startMCPChildWith(nil, socket, spec, root, input, output, direct, extraEnv...)
}

func startMCPChildWith(start func(*exec.Cmd) (*supervise.Proc, error), socket string, spec any, root string, input io.Reader, output io.Writer, direct bool, extraEnv ...string) (*mcpChild, error) {
	lease, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	statusReader, statusWriter, err := os.Pipe()
	if err != nil {
		lease.Close()
		writer.Close()
		return nil, err
	}
	cmd := newCmd(exe(), root)
	cmd.Env = mcpChildEnv(os.Getenv("PATH"))
	if typed[mcpLaunch](spec).codeMode() {
		passEnv(cmd, runMarkerKey)
	}
	for _, kv := range extraEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			setEnv(cmd, k, v)
		}
	}
	cmd.Args = append(cmd.Args, "mcp-guardian", socket, enc(spec))
	cmd.ExtraFiles = []*os.File{lease, statusWriter}
	child := &mcpChild{cmd: cmd, control: writer, status: statusReader, done: make(chan error, 1)}
	fail := func(err error) (*mcpChild, error) {
		lease.Close()
		writer.Close()
		statusReader.Close()
		statusWriter.Close()
		if child.in != nil {
			child.in.Close()
		}
		if child.out != nil {
			child.out.Close()
		}
		return nil, err
	}
	if direct {
		// Version probes may inherit the MCP input pipe without reading it. A copying relay would steal protocol bytes.
		source, ok := input.(*os.File)
		if !ok {
			return fail(errors.New("owned dependency input must be a file descriptor"))
		}
		destination, ok := output.(*os.File)
		if !ok {
			return fail(errors.New("owned dependency output must be a file descriptor"))
		}
		cmd.Stdin, cmd.Stdout = source, destination
	} else {
		child.in, err = cmd.StdinPipe()
		if err != nil {
			return fail(err)
		}
		child.out, err = cmd.StdoutPipe()
		if err != nil {
			return fail(err)
		}
	}
	discard, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fail(err)
	}
	defer discard.Close()
	cmd.Stderr = discard
	if direct && ownedStderrPassthrough(spec) {
		// Only the browser adapter reads its owned Chromium's stderr; it redacts the tail and keeps it in private logs.
		cmd.Stderr = os.Stderr
	}
	if start == nil {
		start = func(cmd *exec.Cmd) (*supervise.Proc, error) { return supervise.Spawn(supervise.Spec{Cmd: cmd}) }
	}
	proc, err := start(cmd)
	if err != nil {
		return fail(err)
	}
	child.proc = proc
	lease.Close()
	statusWriter.Close()
	errtrack.Go("mcp.child", func() {
		child.done <- proc.Wait()
		if !direct {
			if closer, ok := input.(io.Closer); ok {
				closer.Close()
			}
		}
	})
	return child, nil
}

// ownedStderrPassthrough reports whether an owned dependency's stderr may reach its caller. Only the browser
// adapter redacts it; every other owned dependency keeps stderr discarded.
func ownedStderrPassthrough(spec any) bool {
	m, _ := spec.(M)
	return m["dependency"] == "fleet-browser-chromium"
}

func (c *mcpChild) close() {
	c.control.Close()
	if c.in != nil {
		c.in.Close()
	}
	if c.out != nil {
		c.out.Close()
	}
	c.status.Close()
	<-c.done
}
func mcpStdio(socket string, spec any, input io.Reader, output io.Writer, root, policy string, parentLease ...io.ReadCloser) (resultErr error) {
	phase, status := "socket", safeMCPStatus(nil)
	s := typed[mcpLaunchSpec](spec)
	var markListed func()
	if prefix := s.ReceiptPath; prefix != "" {
		f, err := openMCPReceipt(prefix)
		if err == nil {
			// An interrupted sidecar leaves explicit unknown, never a fabricated exit.
			json.NewEncoder(f).Encode(M{"phase": phase, "returnedError": nil, "status": status, "provenance": "runtime-sidecar-observation", "listed": false})
			f.Sync()
			markListed = func() { json.NewEncoder(f).Encode(M{"listed": true}) }
			defer func() {
				json.NewEncoder(f).Encode(M{"phase": phase, "returnedError": resultErr != nil, "status": safeMCPStatus(status), "provenance": "runtime-sidecar-observation"})
				f.Sync()
				f.Close()
			}()
		} else {
			fmt.Fprintln(os.Stderr, "MCP safe diagnostic receipt unavailable")
		}
	}
	if err := privateSocket(socket); err != nil {
		return err
	}
	out, _ := jClone(spec).(M) // the spec passed on, with this owner's members added
	if out == nil {
		out = M{}
	}
	phase = "dependency"
	deps, _ := s.Dependencies.V.(M)
	owned, _ := s.OwnedDependencies.V.([]any)
	var browserTools *browserToolTelemetry
	if len(owned) > 0 {
		answer, connection, err := mcpOwnerCall(socket, M{"action": "prepare", "dependencies": s.Dependencies, "ownedDependencies": s.OwnedDependencies})
		if err != nil {
			return err
		}
		connection.Close()
		out["generation"] = answer["generation"]
		out["ownerSocket"] = socket
		browserTools = typed[struct {
			BrowserTools *browserToolTelemetry `json:"browserTools"`
		}](answer).BrowserTools
	}
	phase = "child-home"
	direct := policy == "owned-command"
	if !direct {
		// The launch outside the shell guard keeps both where no run can write, and removes them itself: nothing else does.
		parent, host := filepath.Dir(socket), os.Getenv(mcpHostDirKey)
		if host != "" {
			parent = host
		}
		home, err := os.MkdirTemp(parent, "mcp-home-")
		if err != nil {
			return err
		}
		out["childHome"] = home
		if host != "" { // the guardian passes its temporary folder on to the server: Chromium's profile goes with home
			os.Setenv("TMPDIR", home)
		}
		path, err := mcpPrivatePath(deps, parent, owned)
		if err != nil {
			return err
		}
		if host != "" {
			defer func() {
				if bin, _, _ := strings.Cut(path, string(os.PathListSeparator)); filepath.Dir(bin) == parent {
					os.Chmod(bin, 0o700)
					os.RemoveAll(bin)
				}
				os.RemoveAll(home)
			}()
		}
		out["childPath"] = path
	}
	phase = "spawn"
	child, err := startMCPChild(socket, out, root, input, output, direct)
	if err != nil {
		return err
	}
	defer child.close()
	if direct {
		if len(parentLease) != 1 {
			return errors.New("owned dependency lacks parent lifetime")
		}
		lease := parentLease[0]
		defer lease.Close()
		errtrack.Go("mcp.lease", func() { io.Copy(io.Discard, lease); child.control.Close() })
		status = readMCPStatus(child.status)
		if status["outcome"] != "exited" || status["exitCode"] != float64(0) {
			return errors.Join(errors.New("owned dependency result unknown or failed; no replay"), &mcpLifecycleError{status})
		}
		child.proc.Ending(nil)
		return nil
	}
	phase = "transport"
	source, ok := input.(io.ReadCloser)
	if !ok {
		return errors.New("MCP input must be owned and closable")
	}
	destination, ok := output.(*os.File)
	if !ok {
		return errors.New("MCP output requires an owned file descriptor")
	}
	ownedOutput, err := mcpPollableFile(destination)
	if err != nil {
		return err
	}
	defer ownedOutput.Close()
	var closing, unexpectedExit atomic.Bool
	var observedStatus atomic.Value
	var relay *browserCancelRelay
	if slices.Contains(owned, any("fleet-browser-chromium")) {
		relay = &browserCancelRelay{upstream: json.NewEncoder(child.in), pending: map[string]json.RawMessage{}}
	}
	queued, err := newMCPInput(source, func() {
		closing.Store(true)
		child.proc.Ending(context.Canceled) // the client closed its server
		child.control.Close()
		child.out.Close()
		ownedOutput.Close()
	}, relay)
	if err != nil {
		return err
	}
	defer queued.close()
	statusDone := make(chan struct{})
	errtrack.Go("mcp.status", func() {
		defer close(statusDone)
		status := readMCPStatus(child.status)
		observedStatus.Store(status)
		if !closing.Load() {
			unexpectedExit.Store(true)
			child.proc.Ending(errors.New("the MCP server ended by itself"))
			child.control.Close()
			child.in.Close()
			child.out.Close()
			queued.source.Close()
			ownedOutput.Close()
		}
	})
	defer func() {
		closing.Store(true)
		child.proc.Ending(cmp.Or(resultErr, context.Canceled))
		child.control.Close() // The sole private status writer exits with its guardian; descendants never inherit it.
		<-statusDone
		child.status.Close()
		status = observedStatus.Load().(M)
		if resultErr != nil {
			resultErr = errors.Join(resultErr, &mcpLifecycleError{status})
		}
	}()
	phase = "forward"
	err = filterMCP(queued, ownedOutput, child.in, child.out, root, s.Tools, policy, browserTools, markListed, relay)
	if unexpectedExit.Load() {
		return errors.Join(err, errors.New("MCP server exited or status was lost; outcome unknown; no replay"))
	}
	if err == nil {
		phase = "input-eof"
	}
	return err
}

// Prefixes are supplied only by the execution owner; each invocation creates an exclusive private file.
func openMCPReceipt(prefix string) (*os.File, error) {
	invalid := errors.New("unsafe MCP diagnostic destination")
	if !filepath.IsAbs(prefix) || filepath.Clean(prefix) != prefix {
		return nil, invalid
	}
	if _, err := os.Lstat(prefix); !os.IsNotExist(err) {
		return nil, invalid
	}
	parent := filepath.Dir(prefix)
	current := string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(parent, current), string(filepath.Separator))
	for _, part := range parts {
		if part == "" {
			return nil, invalid
		}
		current = filepath.Join(current, part)
		st, err := os.Lstat(current)
		if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || (owner(st) != 0 && owner(st) != os.Geteuid()) || (st.Mode().Perm()&0022 != 0 && !(owner(st) == 0 && st.Mode()&os.ModeSticky != 0)) {
			return nil, invalid
		}
	}
	st, err := os.Stat(parent)
	if err != nil || owner(st) != os.Geteuid() || st.Mode().Perm() != 0700 {
		return nil, invalid
	}
	directory, err := openInside(string(filepath.Separator), parts)
	if err != nil {
		return nil, invalid
	}
	defer directory.Close()
	fd, err := unix.Openat(int(directory.Fd()), filepath.Base(prefix)+"-"+newUUID()+".jsonl", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, invalid
	}
	return os.NewFile(uintptr(fd), "mcp-safe-receipt"), nil
}

// A directory name alone is insufficient authority to remove a path from the journal.
func removeMCPOwnerDir(path string) {
	if !filepath.IsAbs(path) || !strings.HasPrefix(filepath.Base(path), "fleet-mcp-") {
		return
	}
	st, err := os.Lstat(path)
	if err == nil && st.IsDir() && st.Mode().Perm() == 0700 && owner(st) == os.Geteuid() {
		filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0700)
			}
			return err
		})
		os.RemoveAll(path)
	}
}

// Keep reading input while a response is pending so queued requests cannot hide owner EOF. Bytes stay in memory only.
type mcpInput struct {
	source   io.ReadCloser
	original io.Closer
	mu       sync.Mutex
	cond     *sync.Cond
	buffer   bytes.Buffer
	err      error
	done     chan struct{}
}

func newMCPInput(source io.ReadCloser, closed func(), cancellation ...*browserCancelRelay) (*mcpInput, error) {
	file, ok := source.(*os.File)
	if !ok {
		return nil, errors.New("MCP input requires an owned file descriptor")
	}
	owned, err := mcpPollableFile(file)
	if err != nil {
		return nil, err
	}
	q := &mcpInput{source: owned, original: source, done: make(chan struct{})}
	q.cond = sync.NewCond(&q.mu)

	errtrack.Go("mcp.queue", func() {
		defer close(q.done)
		if len(cancellation) != 0 && cancellation[0] != nil {
			decoder := json.NewDecoder(q.source)
			for {
				var raw json.RawMessage
				err := decoder.Decode(&raw)
				if err == nil && cancellation[0].input(raw) {
					continue
				}
				q.mu.Lock()
				if err == nil {
					q.buffer.Write(raw)
					q.buffer.WriteByte('\n')
				}
				q.err = err
				q.cond.Broadcast()
				q.mu.Unlock()
				if err != nil {
					closed()
					return
				}
			}
		}
		buffer := make([]byte, 32*1024)
		for {
			n, err := q.source.Read(buffer)
			q.mu.Lock()
			if n > 0 {
				q.buffer.Write(buffer[:n])
			}
			q.err = err
			q.cond.Broadcast()
			q.mu.Unlock()
			if err != nil {
				closed()
				return
			}
		}
	})
	return q, nil
}
func (q *mcpInput) Read(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.buffer.Len() == 0 && q.err == nil {
		q.cond.Wait()
	}
	if q.buffer.Len() > 0 {
		return q.buffer.Read(p)
	}
	return 0, q.err
}
func (q *mcpInput) close() { q.source.Close(); q.original.Close(); <-q.done }

// Inherited pipes may be blocking; an owned pollable duplicate makes Close interrupt pending I/O.
func mcpPollableFile(file *os.File) (*os.File, error) {
	fd, err := unix.Dup(int(file.Fd()))
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	if err = unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "mcp-io"), nil
}

// Project the private status explicitly; missing status never establishes exit.
type mcpLifecycleError struct{ status M }

func (e *mcpLifecycleError) Error() string {
	return "MCP lifecycle interrupted; outcome unknown; no replay: " + enc(e.status)
}

// guardianStatus: the guardian's private status report as read; safeMCPStatus keeps only its known values.
type guardianStatus struct {
	Stage            string   `json:"stage"`
	Registration     string   `json:"registration"`
	Outcome          string   `json:"outcome"`
	Provenance       string   `json:"provenance"`
	ErrorKind        string   `json:"errorKind"`
	RefusalReason    string   `json:"refusalReason"`
	GuardianIdentity string   `json:"guardianIdentity"`
	ExecutionId      string   `json:"executionId"`
	GuardianPid      *float64 `json:"guardianPid"`
	ExitCode         *float64 `json:"exitCode"`
	Signal           *float64 `json:"signal"`
	ErrorCode        *float64 `json:"errorCode"`
}

func safeMCPStatus(raw M) M {
	return safeStatus(typed[guardianStatus](raw))
}

func safeStatus(raw guardianStatus) M {
	out := M{"stage": "unknown", "registration": "unknown", "outcome": "unknown", "provenance": "status-unavailable"}
	for key, field := range map[string]struct {
		v      string
		values []string
	}{"stage": {raw.Stage, []string{"ownership", "binding", "spawn", "server-exit"}}, "registration": {raw.Registration, []string{"unknown", "refused", "acknowledged"}}, "outcome": {raw.Outcome, []string{"unknown", "exited", "signaled"}}, "provenance": {raw.Provenance, []string{"guardian-private-status"}}, "errorKind": {raw.ErrorKind, []string{"sqlite", "system"}}, "refusalReason": {raw.RefusalReason, []string{"MCP peer owner differs", "MCP execution launch is not open", "MCP guardian identity differs", "MCP guardian belongs to another execution", "MCP guardian is not its group leader", "MCP guardian executable differs", "MCP group registration conflicts with retained identity", "MCP execution is fenced", "MCP peer belongs to another execution", "MCP peer executable differs", "MCP generation is stale or unknown", "MCP dependency generation lost its parent", "dependency was not selected by the binding", "MCP dependency target changed", "MCP fixed dependency identity differs", "MCP generation preparer changed", "MCP generation already has a guardian"}}} {
		for _, allowed := range field.values {
			if field.v == allowed {
				out[key] = allowed
			}
		}
	}
	identity := raw.GuardianIdentity
	if len(identity) > 0 && len(identity) <= 80 && onlyBytes(identity, func(b byte) bool { return b >= '0' && b <= '9' || b == '-' }) {
		out["guardianIdentity"] = identity
	}
	execution := raw.ExecutionId
	if len(execution) == 36 && execution[8] == '-' && execution[13] == '-' && execution[18] == '-' && execution[23] == '-' {
		hex := strings.ReplaceAll(execution, "-", "")
		if len(hex) == 32 && onlyBytes(hex, func(b byte) bool { return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F' }) {
			out["executionId"] = execution
		}
	}

	for key, field := range map[string]struct {
		n   *float64
		max float64
	}{"guardianPid": {raw.GuardianPid, 2147483647}, "exitCode": {raw.ExitCode, 255}, "signal": {raw.Signal, 127}, "errorCode": {raw.ErrorCode, 2147483647}} {
		if field.n != nil && *field.n >= 0 && *field.n <= field.max && *field.n == float64(int64(*field.n)) {
			out[key] = *field.n
		}
	}
	_, exitCode := out["exitCode"]
	_, signal := out["signal"]
	if out["outcome"] == "exited" && !exitCode || out["outcome"] == "signaled" && !signal {
		out["outcome"] = "unknown"
	}
	return out
}

func readMCPStatus(input io.Reader) M {
	d := json.NewDecoder(input)
	d.UseNumber()
	var raw any
	if d.Decode(&raw) != nil {
		return safeStatus(guardianStatus{})
	}
	return safeStatus(typed[guardianStatus](raw))
}
