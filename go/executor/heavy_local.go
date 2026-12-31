package main

import (
	"context"
	"crypto/sha256"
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/executor/supervise"
	"fleet/obs"
	"fleet/phaseadmission"
	"golang.org/x/sys/unix"
)

// Only host paths and estimates enter the worker specification. The owner
// authenticates to the coordinator. The caller keeps its own launch context.
type heavyLocalBinding struct {
	Host, URL, SecretFile, Journal, Slice string
	OutboxJournal, ReceiptDir             string
	GoBytes, PGSuiteBytes, ChromeBytes    int64
	ScopeProperties                       []string
}

func (e *executor) heavyLocalBinding() *heavyLocalBinding {
	journal := os.Getenv("FLEET_HEAVY_COMMAND_JOURNAL")
	if journal == "" {
		return nil
	}
	bytes := func(key string) int64 {
		n, _ := strconv.ParseInt(os.Getenv(key), 10, 64)
		return n
	}
	return &heavyLocalBinding{
		Host: e.host, URL: e.url, SecretFile: envOr("FLEET_HOST_SECRET_FILE", defaultSecretFile()),
		Journal: journal, Slice: e.workerSlicePath,
		OutboxJournal:   filepath.Join(e.root, "journal.sqlite"),
		ScopeProperties: e.workerScopeProperties,
		GoBytes:         bytes("FLEET_HEAVY_GO_BYTES"),
		ChromeBytes:     bytes("FLEET_HEAVY_CHROME_BYTES"),
		PGSuiteBytes:    bytes("FLEET_HEAVY_SCRATCH_PG_SUITE_BYTES"),
	}
}

type heavyInvocation struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	Recover    bool   `json:"recover,omitempty"`
}

func newHeavyInvocation() heavyInvocation {
	return heavyInvocation{ID: newID(), Generation: 1}
}

type heavyLocalReply struct {
	State, Launch        string
	Error                string
	Enabled              bool
	Journal, Slice       string
	Ticket               *phaseadmission.Ticket
	ScopeProperties      []string
	confirmQuestionsZoom func(contract.QuestionsZoomLaunch) (*contract.QuestionsZoomReceipt, error)
}

const heavyGoShimEnv = "FLEET_HEAVY_GO_DIR"

func installHeavyGoShim(cmd *exec.Cmd, directory string) error {
	shimDir := filepath.Join(directory, "go-launch")
	if err := os.Mkdir(shimDir, 0o700); err != nil {
		return err
	}
	if err := os.Symlink(exe(), filepath.Join(shimDir, "go")); err != nil {
		return err
	}
	path, ok := envLookup(cmd.Env, "PATH")
	if !ok {
		path = os.Getenv("PATH")
	}
	setEnv(cmd, "PATH", shimDir+string(os.PathListSeparator)+path)
	setEnv(cmd, heavyGoShimEnv, shimDir)
	return nil
}

func heavyGoInvocation() bool {
	return filepath.Base(os.Args[0]) == "go" && os.Getenv(heavyGoShimEnv) != ""
}

func heavyGoBuild(args []string) bool {
	if len(args) > 0 && args[0] == "-C" {
		if len(args) < 3 {
			return false
		}
		args = args[2:]
	} else if len(args) > 0 && strings.HasPrefix(args[0], "-C=") {
		args = args[1:]
	}
	return len(args) > 0 && (args[0] == "build" || args[0] == "test")
}

// underlyingGo finds the first host Go executable after skipping Fleet's own launch shim.
func underlyingGo() (string, error) {
	self, err := os.Stat(exe())
	if err != nil {
		return "", err
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		goTool, err := exec.LookPath(filepath.Join(dir, "go"))
		if err != nil {
			continue
		}
		info, err := os.Stat(goTool)
		if err == nil && !os.SameFile(info, self) {
			return goTool, nil
		}
	}
	return "", errors.New("underlying Go executable unavailable on PATH")
}

func runHeavyGo(args []string) error {
	goTool, err := underlyingGo()
	if err != nil {
		return err
	}
	if heavyGoBuild(args) && os.Getenv("FLEET_HEAVY_CONTROL") != "" && !heldHeavyLocal("go") {
		if modeDir := os.Getenv(codeGoModeEnv); modeDir != "" {
			if err := requireDisabledCodeGo(modeDir); err != nil {
				return err
			}
		} else {
			return runHeavyLocal(append([]string{"go", "--", goTool}, args...))
		}
	}
	return syscall.Exec(goTool, append([]string{goTool}, args...), os.Environ())
}

func heldHeavyLocal(tool string) bool {
	kind := os.Getenv("FLEET_HEAVY_COMMAND_KIND")
	return insideHeavyCommand() && (kind == tool || kind == "scratch-pg" && tool == "go")
}

func (o *mcpOwner) serveHeavyLocal(socket *net.UnixConn, request ownerRequest) {
	_ = socket.SetReadDeadline(time.Time{})
	if err := o.runHeavyLocalLease(socket, request); err != nil {
		_ = socket.SetWriteDeadline(time.Now().Add(probeWait))
		_ = json.NewEncoder(socket).Encode(heavyLocalReply{Error: err.Error()})
	}
}

func (o *mcpOwner) runHeavyLocalLease(socket *net.UnixConn, request ownerRequest) error {
	o.mu.Lock()
	binding := o.heavyLocal
	pid, uid, err := mcpPeer(socket)
	if err == nil && (uid != os.Geteuid() || o.closed || binding == nil) {
		err = errors.New("heavy command owner is unavailable")
	}
	if err == nil {
		_, err = o.allowedPeer(pid, exe())
	}
	o.mu.Unlock()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peerDone := make(chan struct{})
	questions := request.Tool == contract.QuestionsZoomPurpose
	confirmation := make(chan contract.QuestionsZoomLaunch, 1)
	errtrack.Go("heavy-command.peer", func() {
		defer close(peerDone)
		defer cancel()
		if questions {
			var launch contract.QuestionsZoomLaunch
			if err := json.NewDecoder(io.LimitReader(socket, 4096)).Decode(&launch); err != nil {
				return
			}
			confirmation <- launch
		}
		_, _ = io.Copy(io.Discard, socket)
	})
	invocation := heavyInvocation{}
	if request.HeavyInvocation != nil {
		invocation = *request.HeavyInvocation
	}
	if request.RecordInvocation && !invocation.Recover {
		recover, err := retainHeavyInvocation(binding, o.execution, invocation)
		if err != nil {
			return err
		}
		invocation.Recover = recover
	}
	return o.withHeavyLocalGrant(ctx, binding, request.Tool, invocation, func(reply heavyLocalReply) error {
		_ = socket.SetWriteDeadline(time.Now().Add(probeWait))
		if err := json.NewEncoder(socket).Encode(reply); err != nil {
			return err
		}
		if questions && reply.Ticket != nil {
			select {
			case launch := <-confirmation:
				receipt, err := reply.confirmQuestionsZoom(launch)
				if err != nil {
					return err
				}
				_ = socket.SetWriteDeadline(time.Now().Add(probeWait))
				if err := json.NewEncoder(socket).Encode(receipt); err != nil {
					return err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if reply.Ticket != nil {
			<-peerDone
		}
		return nil
	})
}

func (o *mcpOwner) withHeavyLocalGrant(ctx context.Context, binding *heavyLocalBinding, tool string, invocation heavyInvocation, use func(heavyLocalReply) error) error {
	if invocation.Recover && (invocation.ID == "" || invocation.Generation <= 0) {
		return errors.New("heavy command recovery requires the original request ID and generation")
	}
	if binding == nil {
		if invocation.Recover {
			return errors.New("heavy command recovery has no owner binding")
		}
		return use(heavyLocalReply{})
	}
	var demand int64
	switch tool {
	case "mode", "recover":
	case "go":
		demand = binding.GoBytes
	case "scratch-pg":
		demand = binding.PGSuiteBytes
	case "review":
		demand = reviewRunMemory
	case "chrome":
		demand = binding.ChromeBytes
	case "chrome-zoom", contract.QuestionsZoomPurpose:
		demand = zoomBrowserMemory
	default:
		return errors.New("unknown local heavy command")
	}
	token, err := hostSecret(binding.SecretFile)
	if err != nil {
		return errors.New("host admission credential unavailable")
	}
	client := heavyCommandClient{host: binding.Host, transport: newTransferClient(binding.URL, token, binding.Host, accessToken(accessFile()))}
	if invocation.Recover {
		return o.recoverHeavyLocal(ctx, client, binding, invocation, use)
	}
	if tool == "recover" {
		return errors.New("heavy command recovery requires the original request ID and generation")
	}
	mode, err := client.exchange(ctx, contract.HeavyCommandRequest{Action: "poll"})
	if err != nil {
		return err
	}
	if tool == "mode" {
		return use(heavyLocalReply{Enabled: mode.Enabled})
	}
	if !mode.Enabled {
		return use(heavyLocalReply{})
	}
	if binding.Slice == "" || demand <= 0 {
		return errors.New("heavy command scope or demand unavailable")
	}
	if invocation.ID == "" || invocation.Generation != 1 {
		return errors.New("heavy command launch requires a fresh caller identity")
	}
	request := contract.HeavyCommandRequest{
		Continuation: &invocation.ID,
		Ticket:       &contract.HeavyCommandTicket{RequestId: invocation.ID, Generation: invocation.Generation},
		Demands:      []contract.HeavyCommandDemand{{HostId: binding.Host, Bytes: demand}},
	}
	if tool == contract.QuestionsZoomPurpose {
		request.Purpose = new(contract.QuestionsZoomPurpose)
	}
	if o.execution != "" {
		request.ExecutionId = &o.execution
	} else if tool != "chrome" || invocation.Recover {
		return errors.New("heavy command execution unavailable")
	}
	defer func() {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), probeWait)
		defer cancelStop()
		request.Action, request.Demands = "stop", nil
		if _, err := client.exchange(stopCtx, request); err != nil {
			request.HostId = binding.Host
			db, err := openJournal(binding.OutboxJournal)
			if err == nil {
				err = queueTo(db, contract.RouteHeavyCommand, request)
				_ = db.Close()
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "retain heavy command stop:", err)
			}
		}
	}()
	endWait := o.beginHeavyWait()
	ticket, err := client.localGrant(ctx, request)
	endWait()
	if err != nil {
		return err
	}
	if ticket == nil {
		return errors.New("heavy command mode changed before launch")
	}
	reply := heavyLocalReply{Journal: binding.Journal, Slice: binding.Slice, Ticket: ticket, ScopeProperties: binding.ScopeProperties}
	if tool == contract.QuestionsZoomPurpose {
		reply = heavyLocalReply{Ticket: ticket}
		reply.confirmQuestionsZoom = func(launch contract.QuestionsZoomLaunch) (*contract.QuestionsZoomReceipt, error) {
			return confirmQuestionsZoom(ctx, client, binding.Journal, *ticket, o.execution, launch)
		}
	}
	return use(reply)
}

// Recovery never enters the grant path. The coordinator checks ownership of
// the original ticket before this host reads its own launch journal.
func (o *mcpOwner) recoverHeavyLocal(ctx context.Context, client heavyCommandClient, binding *heavyLocalBinding, invocation heavyInvocation, use func(heavyLocalReply) error) error {
	reply, err := client.exchange(ctx, contract.HeavyCommandRequest{
		Action: "status", ExecutionId: &o.execution,
		Ticket: &contract.HeavyCommandTicket{RequestId: invocation.ID, Generation: invocation.Generation},
	})
	if err != nil {
		return err
	}
	if reply.State == nil || str0(reply.Continuation) != invocation.ID {
		return errors.New("original heavy command state unavailable")
	}
	if str0(reply.Reason) == phaseadmission.OriginLaunchRecorded {
		return use(heavyLocalReply{State: *reply.State, Launch: "recorded"})
	}
	db, err := openHeavyCommandJournal(binding.Journal)
	if err != nil {
		return err
	}
	defer db.Close()
	var pid int
	var birth string
	err = db.QueryRowContext(ctx, `SELECT coalesce(pid,0), coalesce(process_identity,'')
		FROM heavy_command_reservation WHERE request_id=? AND generation=? ORDER BY round DESC LIMIT 1`,
		invocation.ID, invocation.Generation).Scan(&pid, &birth)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	result := heavyLocalReply{State: *reply.State, Launch: "unconfirmed"}
	if pid > 0 && birth != "" {
		result.Launch = "recorded"
		if actual, err := processIdentity(pid); err == nil && actual == birth {
			result.Launch = "running"
		}
	}
	return use(result)
}

func (o *mcpOwner) beginHeavyWait() func() {
	o.heavyWaitMu.Lock()
	if o.heavyWaiters == 0 {
		o.heavyWaitSince = time.Now()
	}
	o.heavyWaiters++
	o.heavyWaitMu.Unlock()
	return func() {
		o.heavyWaitMu.Lock()
		defer o.heavyWaitMu.Unlock()
		o.heavyWaiters--
		if o.heavyWaiters == 0 {
			o.heavyWaitTotal += time.Since(o.heavyWaitSince)
		}
	}
}

func (o *mcpOwner) heavyWaitElapsed() (time.Duration, bool) {
	o.heavyWaitMu.Lock()
	defer o.heavyWaitMu.Unlock()
	if o.heavyWaiters > 0 {
		return o.heavyWaitTotal + time.Since(o.heavyWaitSince), true
	}
	return o.heavyWaitTotal, false
}

// heavy-local runs inside the caller's original launch context. The owner
// never executes the caller's argv or sends its credential.
func runHeavyLocal(args []string) error {
	if len(args) > 0 && args[0] == "--recover" {
		if len(args) != 2 {
			return errors.New("usage: heavy-local --recover <invocation-file>")
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read original heavy invocation: %w", err)
		}
		var invocation heavyInvocation
		if err := json.Unmarshal(data, &invocation); err != nil {
			return fmt.Errorf("read original heavy invocation: %w", err)
		}
		if invocation.ID == "" || invocation.Generation <= 0 {
			return errors.New("heavy command recovery requires the original request ID and generation")
		}
		invocation.Recover = true
		ctx, cancel := context.WithTimeout(context.Background(), probeWait)
		defer cancel()
		reply, socket, err := askHeavyInvocation(ctx, "recover", invocation, false)
		if err != nil {
			return err
		}
		defer socket.Close()
		return json.NewEncoder(os.Stdout).Encode(struct{ State, Launch string }{reply.State, reply.Launch})
	}
	var record string
	if len(args) >= 2 && args[0] == "--record" {
		record, args = args[1], args[2:]
		if record == "" {
			return errors.New("heavy command invocation file path is empty")
		}
	}
	browserScratch := len(args) > 0 && args[0] == "--browser-scratch"
	if browserScratch {
		args = args[1:]
	}

	if len(args) == 1 && args[0] == "require-disabled" {
		return requireLegacyHeavyLocal()
	}
	if len(args) == 2 && args[0] == "held" {
		if heldHeavyLocal(args[1]) {
			return nil
		}
		return errors.New("no enclosing heavy command scope")
	}
	if len(args) < 3 || args[1] != "--" {
		return errors.New("usage: heavy-local <go|scratch-pg|chrome> -- <command> [args...]")
	}
	if browserScratch && args[0] != "chrome" {
		return errors.New("browser scratch requires Chromium admission")
	}
	switch args[0] {
	case "go", "scratch-pg", "chrome":
	default:
		return errors.New("unknown local heavy command")
	}
	if insideHeavyCommand() {
		return errors.New("nested heavy command exceeds its enclosing reservation")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	invocation := newHeavyInvocation()
	if record != "" {
		if err := recordExclusiveReceipt(record, invocation); err != nil {
			return err
		}
	}
	reply, socket, err := askHeavyInvocation(ctx, args[0], invocation, record == "")
	if err != nil {
		return err
	}
	defer socket.Close()
	if reply.Launch != "" {
		return errors.New("original heavy command already recorded")
	}
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	lease, endLease := observeHeavyOwner(ctx, socket, reply.Ticket)
	defer endLease()
	if err := context.Cause(lease); err != nil {
		return err
	}
	if args[0] == "chrome" {
		if _, err := fmt.Fprintln(os.Stdout, "admission-ready"); err != nil {
			return err
		}
	}
	cmd := obs.Command(args[2], args[3:]...).Cmd
	cmd.Env = os.Environ()
	if browserScratch && reply.Ticket != nil {
		setEnv(cmd, "FLEET_HEAVY_BROWSER_SCRATCH", "1")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	var proc *supervise.Proc
	var holder heavyCommandClient
	if reply.Ticket == nil {
		setEnv(cmd, "FLEET_HEAVY_CONTROL", "")
		proc, err = supervise.Spawn(supervise.Spec{Cmd: cmd, Context: ctx})
	} else {
		setEnv(cmd, "FLEET_HEAVY_COMMAND_KIND", args[0])
		db, openErr := openHeavyCommandJournal(reply.Journal)
		if openErr != nil {
			return openErr
		}
		defer db.Close()
		holder = heavyCommandClient{slice: reply.Slice, scopeProperties: reply.ScopeProperties, journal: heavyCommandJournal{path: reply.Journal, db: db, enabled: true}}
		proc, err = holder.start(lease, *reply.Ticket, cmd)
	}
	if err != nil {
		return err
	}
	select {
	case <-lease.Done():
		_ = socket.Close()
		if reply.Ticket != nil {
			cleanupErr := holder.stopLocalScope(*reply.Ticket)
			proc.End(context.Cause(lease))
			return errors.Join(context.Cause(lease), cleanupErr, proc.Wait())
		}
		proc.Signal(syscall.SIGTERM)
		return errors.Join(context.Cause(lease), proc.Wait())
	case <-proc.Done():
	}
	return proc.Wait()
}

// The caller owns the receipt path and can retain it beyond this process.
func recordExclusiveReceipt(path string, value any) error {
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return syncHeavyReceipt(parent, file, value)
}

func syncHeavyReceipt(parent, file *os.File, value any) error {
	if err := errors.Join(json.NewEncoder(file).Encode(value), file.Sync(), file.Close()); err != nil {
		return err
	}
	return parent.Sync()
}

// The spool copy survives run cleanup. A committed transfer is also a durable
// fence after the local receipt or the uploaded spool file has been removed.
func retainHeavyInvocation(binding *heavyLocalBinding, execution string, invocation heavyInvocation) (recover bool, err error) {
	if execution == "" || invocation.Generation != 1 || !filepath.IsLocal(invocation.ID) || filepath.Base(invocation.ID) != invocation.ID {
		return false, errors.New("invalid automatic heavy command identity")
	}
	name := "heavy-command-" + invocation.ID + ".json"
	sum := sha256.Sum256([]byte(execution + "\x00" + invocation.ID))
	id := fmt.Sprintf("heavy-%x", sum)
	db, err := openJournal(binding.OutboxJournal)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var present int
	err = db.QueryRow("SELECT 1 FROM transfers WHERE id=?", id).Scan(&present)
	if !errors.Is(err, sql.ErrNoRows) {
		return err == nil, err
	}
	write := func(dir, filename string) error {
		fd, err := openArtifactInputDir(dir)
		if err != nil {
			return err
		}
		parent := os.NewFile(uintptr(fd), dir)
		defer parent.Close()
		fd, err = unix.Openat(int(parent.Fd()), filename, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		return syncHeavyReceipt(parent, os.NewFile(uintptr(fd), filename), invocation)
	}
	if err := write(binding.ReceiptDir, name); err != nil {
		if errors.Is(err, os.ErrExist) {
			return true, nil
		}
		return false, fmt.Errorf("retain heavy invocation: %w", err)
	}
	spool := filepath.Join(filepath.Dir(binding.OutboxJournal), "spool")
	if err := write(spool, id); err != nil {
		return false, fmt.Errorf("spool heavy invocation: %w", err)
	}
	job := M{"path": filepath.Join(spool, id), "spool": true, "name": name, "mediaType": "application/json", "executionId": execution, "required": false}
	result, err := db.Exec("INSERT OR IGNORE INTO transfers(id,kind,body,created_at) VALUES(?,'upload',?,?)", id, enc(job), nowMs())
	if err != nil {
		return false, err
	}
	inserted, err := result.RowsAffected()
	return inserted == 0, err
}

func requireLegacyHeavyLocal() error {
	if os.Getenv("FLEET_HEAVY_CONTROL") == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeWait)
	defer cancel()
	reply, socket, err := askHeavyLocal(ctx, "mode")
	if err != nil {
		return err
	}
	_ = socket.Close()
	if reply.Enabled {
		return errors.New("browser service has no heavy command admission binding")
	}
	return nil
}

func observeHeavyOwner(ctx context.Context, socket *net.UnixConn, ticket *phaseadmission.Ticket) (context.Context, func()) {
	if ticket == nil {
		return ctx, func() {}
	}
	lease, cancel := context.WithCancelCause(ctx)
	errtrack.Go("heavy-command.owner-link", func() {
		_, _ = io.Copy(io.Discard, socket)
		cancel(errors.New("heavy command lost its owner connection"))
	})
	return lease, func() { cancel(nil) }
}

func (c heavyCommandClient) stopLocalScope(ticket phaseadmission.Ticket) error {
	ctx, cancel := context.WithTimeout(context.Background(), probeWait)
	defer cancel()
	scope, err := c.journal.fenceStart(ctx, ticket)
	if err != nil || scope == "" {
		return err
	}
	_, err = c.clean(ctx, ticket, scope)
	return err
}

// The caller owns the connection after a reply. Closing it ends the lease.
func askHeavyLocal(ctx context.Context, tool string) (heavyLocalReply, *net.UnixConn, error) {
	reply, socket, err := askHeavyInvocation(ctx, tool, newHeavyInvocation(), tool != "mode")
	if err == nil && reply.Launch != "" {
		_ = socket.Close()
		return reply, nil, errors.New("original heavy command already recorded")
	}
	return reply, socket, err
}

func askHeavyInvocation(ctx context.Context, tool string, invocation heavyInvocation, record bool) (heavyLocalReply, *net.UnixConn, error) {
	var reply heavyLocalReply
	socket, err := dialMCPOwner(os.Getenv("FLEET_HEAVY_CONTROL"))
	if err != nil {
		return reply, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	err = json.NewEncoder(socket).Encode(ownerRequest{Action: "heavy-local", Tool: tool, HeavyInvocation: &invocation, RecordInvocation: record})
	if err == nil {
		err = json.NewDecoder(socket).Decode(&reply)
	}
	if err == nil && reply.Error != "" {
		err = errors.New(reply.Error)
	}
	if err != nil {
		_ = socket.Close()
		return reply, nil, fmt.Errorf("heavy command start not confirmed: %w", err)
	}
	return reply, socket, nil
}
