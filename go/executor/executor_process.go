package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
)

// wire is the protocol side of a live run: the session, its stdin and the outbound journal (protocol-out.jsonl).
type wire struct {
	mu      sync.Mutex
	session Session
	stdin   io.WriteCloser
	log     *os.File
}

// closeInput is called with the wire mutex held.
func (w *wire) closeInput() {
	if w.stdin != nil {
		w.stdin.Close()
		w.stdin = nil
	}
}

// writeFrame persists intent bytes before sending; a successful pipe write is not native acceptance.
func writeFrame(w io.Writer, log *os.File, v M) (M, error) {
	b := []byte(enc(v) + "\n")
	if _, err := log.Write(b); err != nil {
		return nil, err
	}
	if err := log.Sync(); err != nil {
		return nil, err
	}
	if _, err := w.Write(b); err != nil {
		return nil, err
	}
	frame := typedRaw[struct {
		Method *string `json:"method"`
		Id     *uint64 `json:"id"`
	}](b)
	method := "response"
	if frame.Method != nil {
		method = *frame.Method
	}
	var rid any
	if frame.Id != nil {
		rid = *frame.Id
	}
	return M{"type": "protocol.write", "method": method, "requestId": rid, "bytes": len(b), "sha256": sha(b),
		"delivery": "written to local transport; native acceptance unknown"}, nil
}

// protocolFailed is the stdout line of a protocol.failed event (contract.ProtocolFailed).
func protocolFailed(msg, reason string, rejected error) string {
	t := string(contract.FleetEventTypeProtocolFailed)
	v := contract.ProtocolFailed{Type: &t, Error: msg}
	if reason != "" {
		v.Reason = &reason
	}
	var resume codexResumeRejected
	var start codexTurnStartRejected
	switch {
	case errors.As(rejected, &resume):
		resumeRejected := true
		v.ResumeRejected = &resumeRejected
		if resume.detail != "" {
			v.Detail = &resume.detail
		}
	case errors.As(rejected, &start):
		turnStartRejected := true
		v.TurnStartRejected = &turnStartRejected
	}
	return enc(v)
}

func preTurnRejected(event M) bool {
	return jIsTrue(event, "resumeRejected") || jIsTrue(event, "turnStartRejected")
}

// readStdout journals every stdout line (raw log, fsync per line), then either passes it on or feeds the protocol.
func readStdout(r *os.File, rawLog *os.File, w *wire, acpProtocol bool, out chan<- string, eof *bool) {
	defer close(out)
	defer r.Close()
	defer rawLog.Close()
	acpComplete := false
	var quotaDrain *time.Timer
	defer func() {
		if quotaDrain != nil {
			quotaDrain.Stop()
			w.mu.Lock()
			w.closeInput()
			w.mu.Unlock()
		}
	}()
	sc := bufio.NewReader(r)
	for {
		line, err := sc.ReadString('\n')
		if line == "" && err != nil {
			*eof = err == io.EOF
			break
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if _, werr := rawLog.WriteString(line + "\n"); werr != nil || rawLog.Sync() != nil {
			break
		}
		*eof = err == io.EOF // Read only after the output channel closes.
		if w == nil {
			out <- line
			if err != nil {
				break
			}
			continue
		}
		w.mu.Lock()
		if w.session == nil || w.stdin == nil {
			w.mu.Unlock()
			if err != nil {
				break
			}
			continue
		}
		v, derr := dec(line)
		frame, isObj := v.(M)
		var requests []map[string]any
		var event map[string]any
		var done bool
		if derr == nil && isObj {
			requests, event, done, derr = w.session.Receive(frame)
		} else if derr == nil {
			derr = errors.New("frame is not an object")
		}
		var quota antigravityQuotaError
		if errors.As(derr, &quota) {
			out <- enc(event)
			event = M{"type": "turn.failed", "stopReason": antigravityQuotaStop}
			done, derr = true, nil
		}
		if derr != nil {
			if quotaDrain != nil {
				w.mu.Unlock()
				return
			}
			var rejected codexResumeRejected
			var startRejected codexTurnStartRejected
			msg := "native protocol outcome unconfirmed; no replay"
			switch {
			case errors.As(derr, &rejected):
				msg = "native resume failed before the turn started"
				w.closeInput()
			case errors.As(derr, &startRejected):
				msg = "native turn input rejected before acceptance"
				w.closeInput()
			}
			w.mu.Unlock()
			out <- protocolFailed(msg, derr.Error(), derr)
			return
		}
		for _, req := range requests {
			meta, err := writeFrame(w.stdin, w.log, req)
			if err != nil {
				w.mu.Unlock()
				if quotaDrain != nil {
					return
				}
				out <- protocolFailed("outbound delivery unknown; no replay", "", nil)
				return
			}
			out <- enc(meta)
		}
		if event != nil {
			out <- enc(event)
		}
		codex, _ := w.session.(*codexSession)
		if done && !acpComplete {
			acpComplete = true
			if codex != nil && codex.quotaReadPending {
				// Keep this below the worker's protocol shutdown grace. The
				// turn outcome is already retained, even if quota is unavailable.
				quotaDrain = time.AfterFunc(2*time.Second, func() {
					w.mu.Lock()
					defer w.mu.Unlock()
					w.closeInput()
				})
			} else {
				w.closeInput()
			}
		} else if quotaDrain != nil && codex != nil && !codex.quotaReadPending {
			quotaDrain.Stop()
			w.closeInput()
		}
		w.mu.Unlock()
		if err != nil {
			break
		}
	}
	if acpProtocol && !acpComplete {
		out <- protocolFailed("ACP EOF before terminal outcome; no replay", "", nil)
	}
}

type live struct {
	worker         *liveWorker
	workerExit     *workerExit
	nativeSpawn    *contract.NativeSpawnEvidence
	mcp            *mcpOwner
	cmd            *exec.Cmd
	exited         <-chan struct{} // closed once the process was reaped (supervise.Proc.Done)
	proc           *supervise.Proc
	command        contract.Command // as journaled; idOf reads its identities
	native         string
	nativeObserved bool
	seq            uint64
	completed      bool
	resultAt       time.Time // the harness's final successful result record was seen (Claude)
	settled        bool      // the executor tore the owned processes down after that result; not an operator stop
	stopped        bool
	owned          map[int]string
	journaled      map[int]bool // owned pids already in the journal's owned table
	cleanupUnknown bool
	lines          chan string // closed at stdout EOF
	eof            bool
	wire           *wire
	// Script commands: the process group stop and timeout kill, the deadline, and the trial worktree (top, path).
	group     int
	deadline  time.Time
	timedOut  bool
	timeoutMs *int64 // the script payload's timeout_ms, for the script.timeout event
	trial     *[2]string
	blocks    Blocks
	metrics   *runMetrics

	antigravityProofInvalidated bool
	// Resources of the owned process tree (fleet-telemetry.md, Process readings): start, peak resident bytes, and each
	// pid's last CPU seconds (a gone pid keeps its last reading).
	started     time.Time
	peakRSS     uint64
	memoryHighs []memoryHigh
	cpu         map[int]float64
	spanned     bool // the execution span is written
	swept       bool // cleanupRun ran
	orphans     int  // marked processes that escaped the owned tree, killed at run end (fleet.orphans)
}

type memoryHigh struct {
	bytes     uint64
	elapsedMs int64
}

// Only record highs can be the first sample to reach a share of the final peak.
func (l *live) sampleMemory(rss uint64, at time.Time) {
	if rss <= l.peakRSS {
		return
	}
	l.peakRSS = rss
	if !l.started.IsZero() {
		l.memoryHighs = append(l.memoryHighs, memoryHigh{rss, max(0, at.Sub(l.started).Milliseconds())})
	}
}

const executionMemoryNearPeakShare = 90 // percent

func (l *live) memoryNearPeakMs() *int64 {
	threshold := l.peakRSS - l.peakRSS*(100-executionMemoryNearPeakShare)/100
	for _, sample := range l.memoryHighs {
		if sample.bytes >= threshold {
			return &sample.elapsedMs
		}
	}
	return nil
}

// commandID and sessionID: the live command's identities, checked when it ran ("" for one that is not).
func (l *live) commandID() string { s, _ := idOf(l.command, "id"); return s }

func (l *live) sessionID() string { s, _ := workOf(l.command); return s }

// state: the reaped process's state; nil while it runs.
func (l *live) state() *os.ProcessState {
	if !l.exitedNow() {
		return nil
	}
	return l.cmd.ProcessState
}

func (l *live) exitedNow() bool {
	select {
	case <-l.exited:
		return true
	default:
		return false
	}
}

// resultGrace is how long a Claude process may outlive its final result record (output flush, hooks, MCP children)
// before the executor tears the owned processes down. Process exit and stdout close are not required for a finished turn.
var resultGrace = 20 * time.Second

// settleDue: the final successful result was seen, the process has not exited, and no stop or teardown is under way.
// The result alone never completes the run: the status still needs artifact staging and the closed-process event.
func (l *live) settleDue(now time.Time) bool {
	return !l.resultAt.IsZero() && !l.settled && !l.stopped && !l.cleanupUnknown && !l.exitedNow() && now.Sub(l.resultAt) >= resultGrace
}

// leaderAlive: the launched process is still running as the identity the run owns.
func (l *live) leaderAlive() bool {
	if l.cmd == nil || l.cmd.Process == nil || l.exitedNow() {
		return false
	}
	pid := l.cmd.Process.Pid
	table, err := processes()
	if err != nil || !running(table, pid) {
		return false
	}
	id, err := identity(pid)
	return err == nil && id == l.owned[pid]
}

// settledCompleted: an own teardown after the final result; only a process ended by our SIGKILL counts, a nonzero
// self-exit or another signal (a crash) stays failed.
func (l *live) settledCompleted() bool {
	if !l.settled || !l.completed || l.state() == nil {
		return false
	}
	ws, ok := l.state().Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// account adds one snapshot of the owned tree to the run's peak memory and CPU.
func (l *live) account(table []proc, at time.Time) {
	if l.cpu == nil {
		l.cpu = map[int]float64{}
	}
	var rss uint64
	for _, p := range table {
		if strings.HasPrefix(p.stat, "Z") {
			continue
		}
		if expected, ok := l.owned[p.pid]; ok {
			if id, err := identity(p.pid); err != nil || id != expected {
				continue
			}
			rss += p.rssKB * 1024
			l.cpu[p.pid] = max(l.cpu[p.pid], p.cpu)
		}
	}
	l.sampleMemory(rss, at)
}

// observe adds descendants of owned processes, each with its incarnation, confirming the parent link after capture.
func (l *live) observe() error {
	table, err := processes()
	if err != nil {
		return err
	}
	defer l.account(table, time.Now())
	for added := true; added; {
		added = false
		for _, p := range table {
			if _, ok := l.owned[p.pid]; ok {
				continue
			}
			expected, ok := l.owned[p.ppid]
			if !ok {
				continue
			}
			if id, err := identity(p.ppid); err != nil || id != expected {
				continue
			}
			ident, err := identity(p.pid)
			if err != nil {
				continue
			}
			again, err := processes()
			if err != nil {
				return err
			}
			linked := false
			for _, q := range again {
				if q.pid == p.pid && q.ppid == p.ppid {
					linked = true
				}
			}
			if id, err := identity(p.ppid); linked && err == nil && id == expected {
				l.owned[p.pid] = ident
				added = true
			}
		}
	}
	return nil
}

// identityUnknown: an owned pid exists but its identity cannot be read, so whether it is the recorded process is
// unknown.
type identityUnknown struct {
	pid int
	err error
}

func (u identityUnknown) Error() string {
	return fmt.Sprintf("process %d exists but its identity cannot be read: %v", u.pid, u.err)
}

func (l *live) aliveOwned() (bool, error) {
	table, err := processes()
	if err != nil {
		return false, err
	}
	for _, p := range table {
		if strings.HasPrefix(p.stat, "Z") {
			continue
		}
		expected, ok := l.owned[p.pid]
		if !ok {
			continue
		}
		cur, err := identity(p.pid)
		if err == nil {
			if cur == expected {
				return true, nil
			}
			continue // another incarnation holds the pid
		}
		// An identity read failure proves nothing (W3-3): only ESRCH from kill(pid, 0) shows the pid has gone; a pid
		// that still exists but cannot be inspected is unknown.
		if errors.Is(syscall.Kill(p.pid, 0), syscall.ESRCH) {
			continue
		}
		return false, identityUnknown{p.pid, err}
	}
	return false, nil
}

// gone checks whether a failed signal raced with exit. A zombie can still hold
// its PID even when libproc can no longer read its identity.
func gone(pid int, ident string) bool {
	return goneWithSnapshot(pid, ident, processes)
}

func goneWithSnapshot(pid int, ident string, snapshot func() ([]proc, error)) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	id, err := identity(pid)
	if err == nil && id != ident {
		return true
	}
	table, err := snapshot()
	if err != nil {
		return false
	}
	for _, p := range table {
		if p.pid == pid {
			// An unreadable identity on a live process leaves cleanup unknown.
			return strings.HasPrefix(p.stat, "Z")
		}
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func running(table []proc, pid int) bool {
	for _, p := range table {
		if p.pid == pid && !strings.HasPrefix(p.stat, "Z") {
			return true
		}
	}
	return false
}

// cleanup freezes every owned process (SIGSTOP, repeated until no new descendant appears), then kills them, each signal
// bound to the recorded incarnation. Script commands also kill their whole group; the group id is dropped once killpg
// reports no such group (ESRCH).
func (l *live) cleanup() error {
	// Only ESRCH proves the group has no members; any other error keeps the group, the owned processes are still
	// killed one by one below, and the error leaves cleanup unknown.
	var groupErr error
	if l.group != 0 {
		if err := syscall.Kill(-l.group, syscall.SIGKILL); errors.Is(err, syscall.ESRCH) {
			l.group = 0
		} else {
			groupErr = err
		}
	}
	frozen := map[int]bool{}
	for {
		if err := l.observe(); err != nil {
			return err
		}
		table, err := processes()
		if err != nil {
			return err
		}
		changed := false
		for pid, ident := range l.owned {
			if frozen[pid] || !running(table, pid) {
				continue
			}
			if id, err := identity(pid); err == nil && id == ident {
				if err := signalOwned(pid, ident, syscall.SIGSTOP); err != nil && !errors.Is(err, syscall.ESRCH) && !gone(pid, ident) {
					return err
				}
				frozen[pid], changed = true, true
			}
		}
		if !changed {
			break
		}
	}
	table, err := processes()
	if err != nil {
		return err
	}
	for pid, ident := range l.owned {
		if id, err := identity(pid); running(table, pid) && err == nil && id == ident {
			if err := signalOwned(pid, ident, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) && !gone(pid, ident) {
				return err
			}
		}
	}
	return groupErr
}

// launch records the intent to spawn before the process exists; own records owned processes as they are observed;
// release forgets both once the run is reaped.
func (e *executor) launch(execution, command, session string) error {
	_, err := e.db.Exec("INSERT OR REPLACE INTO launches(execution,command,session) VALUES(?,?,?)", execution, command, session)
	return err
}

func (e *executor) own(execution string, l *live) error {
	if l.journaled == nil {
		l.journaled = map[int]bool{}
	}
	for pid, ident := range l.owned {
		if l.journaled[pid] {
			continue
		}
		if _, err := e.db.Exec("INSERT OR IGNORE INTO owned(execution,pid,identity) VALUES(?,?,?)", execution, pid, ident); err != nil {
			return err
		}
		l.journaled[pid] = true
	}
	return nil
}

func (e *executor) ownGroup(execution string, grp int, l *live) error {
	if _, err := e.db.Exec("UPDATE launches SET grp=? WHERE execution=?", grp, execution); err != nil {
		return err
	}
	return e.own(execution, l)
}

// releaseLaunchWindow: a stop for an execution whose launch never recorded a process is the explicit decision to
// accept that uncertainty; the session is admitted again. The stop's result stays unknown.
func (e *executor) releaseLaunchWindow(execution, session string) error {
	var command, body string
	err := e.db.QueryRow(`SELECT l.command, c.body FROM launches l JOIN commands c ON c.id=l.command
		WHERE l.execution=? AND l.session=?`, execution, session).Scan(&command, &body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && personalScriptJob(commandOf(body)) {
		if err := e.holdScriptStaging(command, true); err != nil {
			return err
		}
	}
	res, err := e.db.Exec("DELETE FROM launches WHERE execution=? AND session=? AND NOT EXISTS (SELECT 1 FROM owned WHERE execution=?) AND NOT EXISTS (SELECT 1 FROM mcp_groups WHERE execution=?)", execution, session, execution, execution)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		removeRunFiles(e.root, execution) // the run token goes with the launch
	}
	return nil
}

func (e *executor) release(execution string) error {
	if err := cleanupMCPGroups(e.db, execution); err != nil {
		return err
	}
	var directory sql.NullString
	e.db.QueryRow("SELECT mcp_dir FROM launches WHERE execution=?", execution).Scan(&directory)
	err := e.inTx(func() error {
		if _, err := e.ex.Exec("DELETE FROM owned WHERE execution=?", execution); err != nil {
			return err
		}
		_, err := e.ex.Exec("DELETE FROM launches WHERE execution=?", execution)
		return err
	})
	if err == nil && directory.Valid {
		removeMCPOwnerDir(directory.String)
	}
	return err
}

type orphanedLaunch struct {
	execution string
	group     int
}

func (e *executor) orphanedLaunches(ctx context.Context) ([]orphanedLaunch, error) {
	rows, err := e.db.QueryContext(ctx, `SELECT l.execution, l.grp FROM launches l LEFT JOIN commands c ON c.id=l.command
		WHERE c.id IS NULL OR c.terminal=1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var orphans []orphanedLaunch
	for rows.Next() {
		var l orphanedLaunch
		if err := rows.Scan(&l.execution, &l.group); err != nil {
			return nil, err
		}
		orphans = append(orphans, l)
	}
	return orphans, rows.Err()
}

// Reap on the command loop, which owns e.live and serializes launch, stop and
// release. The drain listener can keep reading the journal without racing them.
func (e *executor) reapOrphanedLaunches() error {
	orphans, err := e.orphanedLaunches(context.Background())
	if err != nil {
		return err
	}
	for _, l := range orphans {
		if e.live[l.execution] != nil {
			continue
		}
		ready, err := e.orphanedLaunchGone(l.execution, l.group)
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		if err := e.release(l.execution); err != nil {
			return err
		}
		removeRunFiles(e.root, l.execution)
		removeWorkerDir(e.root, l.execution)
	}
	return nil
}

func (e *executor) orphanedLaunchGone(execution string, group int) (bool, error) {
	wdir := workerDirFor(e.root, execution)
	if alive, err := workerLockAlive(wdir); alive || err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	groupPresent := group > 0 && !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH)
	if group < 0 || groupPresent && runtime.GOOS != "darwin" {
		return false, nil
	}
	// The worker can record descendants and guardians before the poller
	// imports them into SQLite. A missing log is normal for older launches.
	owned, err := workerPIDLines(filepath.Join(wdir, "owned.jsonl"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	groupIdentity := owned[group]
	for pid, id := range owned {
		if !gone(pid, id) {
			return false, nil
		}
	}
	mcp, err := workerPIDLines(filepath.Join(wdir, "mcp_groups.jsonl"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	for pid, id := range mcp {
		if !gone(pid, id) || !errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return false, nil
		}
	}
	rows, err := e.db.Query(`SELECT pid, identity, 0 FROM owned WHERE execution=?
		UNION ALL SELECT pid, identity, 1 FROM mcp_groups WHERE execution=?`, execution, execution)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	hasOwned := len(owned) != 0
	for rows.Next() {
		var pid int
		var id string
		var guardian bool
		if err := rows.Scan(&pid, &id, &guardian); err != nil {
			return false, err
		}
		if pid <= 0 || id == "" || !gone(pid, id) || guardian && !errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return false, nil
		}
		hasOwned = hasOwned || !guardian
		if pid == group && !guardian {
			groupIdentity = id
		}
	}
	// A launch without process identities can still be in the spawn window.
	if err := rows.Err(); err != nil || !hasOwned {
		return false, err
	}
	if groupPresent && !processGroupReused(group, groupIdentity) && !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) {
		return false, nil
	}
	if exit, ok, err := readWorkerExit(wdir); err != nil {
		return false, nil
	} else if ok && exit.ProcessesUnresolved {
		_, err = cleanupRun(e.root, execution)
		return err == nil, nil
	}
	marked, err := markedProcesses(e.root, execution)
	return err == nil && len(marked) == 0, nil
}

func (e *executor) commandBody(id string, onlyOpen bool) (string, bool) {
	q := "SELECT body FROM commands WHERE id=?"
	if onlyOpen {
		q += " AND terminal=0"
	}
	ex := e.ex
	if ex == nil {
		ex = e.db
	}
	var b string
	if ex.QueryRow(q, id).Scan(&b) != nil {
		return "", false
	}
	return b, true
}

// reconcileProcesses runs at start, before any command is accepted. Detached run-workers holding worker.lock (or carrying
// an uncollected exit.json) reattach cleanly into e.live; any launch without an active or cleanly exited worker has
// its surviving owned tree frozen and killed and its run files removed (K2-6).
func (e *executor) reconcileProcesses() (int, time.Duration, error) {
	type launch struct {
		execution, command string
		workerSeq          uint64
		l                  *live
		survived           bool
		err                error
		personalScript     bool
		retryEscaped       bool
	}
	var all []*launch
	rs, err := e.db.Query("SELECT execution,command,grp,COALESCE(worker_seq,0) FROM launches")
	if err != nil {
		return -1, 0, err
	}
	groups := map[*launch]int{}
	for rs.Next() {
		x := &launch{l: &live{owned: map[int]string{}}}
		var grp int
		if err := rs.Scan(&x.execution, &x.command, &grp, &x.workerSeq); err != nil {
			rs.Close()
			return -1, 0, err
		}
		all, groups[x] = append(all, x), grp
	}
	err = rs.Err()
	rs.Close()
	if err != nil {
		return -1, 0, err
	}
	launchCount := len(all)

	unresolved := map[string]bool{}
	var launches []*launch
	for _, x := range all {
		wdir := workerDirFor(e.root, x.execution)
		alive, lockErr := workerLockAlive(wdir)
		exit, hasExit, exitErr := readWorkerExit(wdir)
		if exitErr != nil {
			unresolved[x.execution] = true
			continue
		}
		x.retryEscaped = hasExit && exit.ProcessesUnresolved
		spec, _ := readWorkerSpec(wdir)
		scoped := spec != nil && spec.Scoped
		b, hasCommand := e.commandBody(x.command, false)
		cmd := commandOf(b)
		x.personalScript = personalScriptJob(cmd)
		_, commandOpen := e.commandBody(x.command, true)
		// A confirmed exit can supersede an earlier unknown start receipt.
		// An already reported unconfirmed exit keeps its launch fence.
		uncertainExit := hasExit && (exit.ProcessesUnresolved || x.personalScript && scriptExitUnconfirmed(exit))
		needsExit := hasExit && (!uncertainExit || commandOpen)
		if x.personalScript && uncertainExit && !commandOpen {
			// An unknown start receipt may precede the worker's first
			// exit report. Reattach once to collect that report.
			result, _, err := e.readScriptOutputs(x.execution)
			if err != nil {
				return launchCount, 0, err
			}
			needsExit = !result.Reported
		}
		if hasCommand && (alive || needsExit || scoped && lockErr == nil && commandOpen) {
			native := ""
			if sid, serr := workOf(cmd); serr == nil {
				_ = e.db.QueryRow("SELECT native FROM sessions WHERE id=?", sid).Scan(&native)
			}
			if native == "" && spec != nil {
				native = spec.Native
			}
			var openStops int
			_ = e.db.QueryRow("SELECT COUNT(*) FROM commands WHERE json_extract(body,'$.executionId')=? AND json_extract(body,'$.kind')='stop' AND terminal=0", x.execution).Scan(&openStops)
			var trial *[2]string
			if spec != nil {
				trial = spec.Trial
			}
			e.live[x.execution] = &live{
				command:   cmd,
				native:    native,
				seq:       2,
				completed: spec != nil && spec.Kind == "script",
				stopped:   openStops > 0,
				owned:     readWorkerPIDLines(filepath.Join(wdir, "owned.jsonl")),
				journaled: map[int]bool{},
				started:   time.Now(),
				group:     groups[x],
				trial:     trial,
				worker: &liveWorker{
					dir:     wdir,
					sock:    readWorkerSockPath(wdir),
					trial:   trial,
					lastSeq: x.workerSeq,
					scoped:  scoped,
				},
			}
			unresolved[x.execution] = true
			reapReattachedWorker(wdir)
			continue
		}
		if _, err := e.db.Exec("UPDATE launches SET mcp_fenced=1 WHERE execution=?", x.execution); err != nil {
			return launchCount, 0, err
		}
		launches = append(launches, x)
	}

	cleanupStart := time.Now()
	for _, x := range launches {
		rows, err := e.db.Query("SELECT pid,identity FROM owned WHERE execution=?", x.execution)
		if err != nil {
			return launchCount, time.Since(cleanupStart), err
		}
		for rows.Next() {
			var pid int
			var ident string
			if err := rows.Scan(&pid, &ident); err != nil {
				rows.Close()
				return launchCount, time.Since(cleanupStart), err
			}
			x.l.owned[pid] = ident
		}
		rows.Close()
		wdir := workerDirFor(e.root, x.execution)
		for pid, ident := range readWorkerPIDLines(filepath.Join(wdir, "owned.jsonl")) {
			x.l.owned[pid] = ident
		}
		if err := cleanupMCPGroups(e.db, x.execution); err != nil {
			x.err = err
			continue
		}
		if err := cleanupMCPPIDs(readWorkerPIDLines(filepath.Join(wdir, "mcp_groups.jsonl")), nil); err != nil {
			x.err = err
			continue
		}
		// The group id is ours only while its leader is the recorded incarnation.
		if g := groups[x]; g != 0 {
			if id, err := identity(g); err == nil && id == x.l.owned[g] {
				x.l.group = g
			}
		}
		if x.survived, x.err = x.l.aliveOwned(); x.err == nil && x.survived {
			x.err = x.l.cleanup()
		}
	}
	// ponytail: one 2 s window for every killed process to leave; one still there (uninterruptible sleep) stays
	// unresolved until the next start.
	for i := 0; i < 20; i++ {
		waiting := false
		for _, x := range launches {
			if x.err == nil {
				// An unknown identity is asked again on the next pass; the final check below decides.
				alive, err := x.l.aliveOwned()
				var unknown identityUnknown
				waiting = waiting || alive || errors.As(err, &unknown)
				if !errors.As(err, &unknown) {
					x.err = err
				}
			}
		}
		if !waiting {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, x := range launches {
		alive, err := x.l.aliveOwned()
		// No owned row: the executor died between spawn and the identity write, so the process cannot be named and
		// its absence is not proven. The launch stays and keeps its session refused until a stop for it (W3-1).
		resolved := len(x.l.owned) > 0 && x.err == nil && err == nil && !alive
		if resolved && x.retryEscaped {
			_, err := cleanupRun(e.root, x.execution)
			resolved = err == nil
		}
		// Reported once, while the command is open; the reconcile below then finishes it unknown.
		if b, ok := e.commandBody(x.command, true); ok {
			if err := e.event(commandOf(b), uint64(nowMs()), contract.FleetEventTypeProcessReconciled, contract.ProcessReconciled{OwnedProcesses: int64(len(x.l.owned)), Survived: x.survived,
				LaunchWindowUnresolved: len(x.l.owned) == 0, Resolved: resolved}); err != nil {
				return launchCount, time.Since(cleanupStart), err
			}
		}
		if !resolved {
			unresolved[x.execution] = true
			continue
		}
		if x.personalScript {
			// Preserve staging when there is no confirmed exit. The
			// separate command flag lets ordinary process cleanup proceed.
			if err := e.holdScriptStaging(x.command, true); err != nil {
				return launchCount, time.Since(cleanupStart), err
			}
		}
		if err := e.release(x.execution); err != nil {
			return launchCount, time.Since(cleanupStart), err
		}
		removeWorkerDir(e.root, x.execution)
	}
	if wdirs, err := filepath.Glob(filepath.Join(e.root, "workers", "*")); err == nil {
		for _, wd := range wdirs {
			ex := filepath.Base(wd)
			if unresolved[ex] {
				continue
			}
			if alive, _ := workerLockAlive(wd); !alive {
				removeWorkerDir(e.root, ex)
			}
		}
	}
	// Run files and code server specs of every execution without an unresolved launch: no process of this executor can need them.
	files, err := filepath.Glob(filepath.Join(e.root, "runs", "*.env"))
	if err != nil {
		return launchCount, time.Since(cleanupStart), err
	}
	specs, _ := filepath.Glob(filepath.Join(e.root, "runs", "*.code.json"))
	contexts, _ := filepath.Glob(filepath.Join(e.root, "runs", "*.fleet.json"))
	cleanupAtStart(e.root, unresolved)
	for _, f := range append(append(files, specs...), contexts...) {
		if !unresolved[strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".env"), ".code.json"), ".fleet.json")] {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				return launchCount, time.Since(cleanupStart), err
			}
		}
	}
	return launchCount, time.Since(cleanupStart), nil
}

func (e *executor) reconcile() error {
	start := time.Now()
	var launches int
	var cleanup time.Duration
	openCommands := "unknown"
	defer func() {
		launchCount := "unknown"
		if launches >= 0 {
			launchCount = strconv.Itoa(launches)
		}
		fmt.Fprintf(os.Stderr, "executor: reconcile done: duration=%s launches=%s open_commands=%s cleanup=%s\n",
			time.Since(start).Round(time.Millisecond), launchCount, openCommands, cleanup.Round(time.Millisecond))
	}()
	var open int
	if err := e.db.QueryRow("SELECT COUNT(*) FROM commands WHERE terminal=0").Scan(&open); err == nil {
		openCommands = strconv.Itoa(open)
	}
	var err error
	if launches, cleanup, err = e.reconcileProcesses(); err != nil {
		return err
	}
	rs, err := e.db.Query("SELECT body FROM commands WHERE terminal=0")
	if err != nil {
		return err
	}
	var bodies []string
	for rs.Next() {
		var b string
		if err := rs.Scan(&b); err != nil {
			rs.Close()
			return err
		}
		bodies = append(bodies, b)
	}
	rs.Close()
	for _, b := range bodies {
		cmd := commandOf(b)
		execution, err := idOf(cmd, "executionId")
		if err == nil && e.live[execution] != nil {
			continue
		}
		if personalScriptJob(cmd) {
			var launched bool
			cid, err := idOf(cmd, "id")
			if err != nil {
				return err
			}
			if err := e.db.QueryRow("SELECT script_staging_held OR EXISTS(SELECT 1 FROM launches WHERE execution=?) FROM commands WHERE id=?", execution, cid).Scan(&launched); err != nil {
				return err
			}
			if !launched {
				// Staging precedes the durable launch. An open personal
				// script without a launch never started a worker.
				dir := e.sessionDir(execution)
				seq := uint64(nowMs())
				if err := e.event(cmd, seq, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: "executor restarted before script launch"}); err != nil {
					return err
				}
				if e.insideDirs(dir) {
					t0 := time.Now()
					removed := e.removeScriptStaging(dir)
					cleanup += time.Since(t0)
					stagingCleanup := contract.ScriptPersonalCleanup{Removed: removed}
					if err := e.event(cmd, seq+1, contract.FleetEventTypeScriptPersonalCleanup, stagingCleanup); err != nil {
						return err
					}
				}
				if err := e.finish(cmd, "failed", ""); err != nil {
					return err
				}
				continue
			}
		}
		if personalScriptJob(cmd) {
			err = e.finishUnconfirmedScript(cmd)
		} else {
			err = e.finish(cmd, "unknown", "")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *executor) tickOne(execution string, l *live) (bool, error) {
	if l.worker != nil {
		if err := e.drainWorkerEvents(execution, l); err != nil {
			return false, err
		}
		ex, hasExit, err := readWorkerExit(l.worker.dir)
		if err != nil {
			return false, err
		}
		if hasExit && (!l.worker.scoped || ex.OOMKilled) {
			if err := e.drainWorkerEvents(execution, l); err != nil {
				return false, err
			}
			return e.finishWorkerRun(execution, l, ex)
		}
		alive, lerr := workerLockAlive(l.worker.dir)
		if lerr == nil && !alive {
			ex, hasExit, err = readWorkerExit(l.worker.dir)
			if err != nil {
				return false, err
			}
			if err := e.drainWorkerEvents(execution, l); err != nil {
				return false, err
			}
			if l.worker.scoped {
				pending, oom, settled := workerScopeExit(e.baseCtx(), l.worker.dir)
				if pending {
					return false, nil
				}
				if oom || !hasExit && settled && l.stopped && !l.cleanupUnknown {
					return e.finishScopedWorkerRun(execution, l, oom)
				}
			}
			if hasExit {
				return e.finishWorkerRun(execution, l, ex)
			}
			for pid, id := range readWorkerPIDLines(filepath.Join(l.worker.dir, "owned.jsonl")) {
				if l.owned == nil {
					l.owned = map[int]string{}
				}
				l.owned[pid] = id
			}
			_ = cleanupMCPGroups(e.db, execution)
			_ = cleanupMCPPIDs(readWorkerPIDLines(filepath.Join(l.worker.dir, "mcp_groups.jsonl")), nil)
			_ = l.cleanup()
			cleanupRun(e.root, execution)
			removeRunFiles(e.root, execution)
			if l.trial != nil && !personalScriptJob(l.command) {
				removeTrial(l.trial[0], l.trial[1])
			}
			l.cleanupUnknown = true
			var finishErr error
			if personalScriptJob(l.command) {
				finishErr = e.finishUnconfirmedScript(l.command)
			} else {
				finishErr = e.finish(l.command, "unknown", l.native)
			}
			if finishErr != nil {
				return false, finishErr
			}
			rs, rerr := e.db.Query("SELECT body FROM commands WHERE json_extract(body,'$.executionId')=? AND json_extract(body,'$.kind')='stop' AND terminal=0", execution)
			if rerr == nil {
				var stopBodies []string
				for rs.Next() {
					var b string
					if rs.Scan(&b) == nil {
						stopBodies = append(stopBodies, b)
					}
				}
				rs.Close()
				for _, b := range stopBodies {
					_ = e.finish(commandOf(b), "unknown", l.native)
				}
			}
			return true, nil
		}
		return false, nil
	}
	if l.observe() != nil {
		l.cleanupUnknown = true
	}
	if err := e.own(execution, l); err != nil {
		return false, err
	}
	exited := l.exitedNow()
	if !exited && !l.stopped && !l.deadline.IsZero() && !time.Now().Before(l.deadline) {
		l.timedOut, l.stopped = true, true
		l.seq++
		if err := e.event(l.command, l.seq, contract.FleetEventTypeScriptTimeout, contract.ScriptTimeout{TimeoutMs: l.timeoutMs}); err != nil {
			return false, err
		}
	}
	if exited || l.stopped || l.settled {
		if l.mcp != nil {
			if err := l.mcp.close(); err != nil {
				return false, err
			}
		}
		if err := cleanupMCPGroups(e.db, execution); err != nil {
			l.cleanupUnknown = true
			if _, open := e.commandBody(l.commandID(), true); open {
				l.seq++
				if reportErr := e.nativeEvent(l.command, l.seq, "mcp.cleanup_unknown", M{"reason": err.Error(), "ownershipRetained": true}); reportErr != nil {
					return false, reportErr
				}
				if reportErr := e.finish(l.command, "unknown", l.native); reportErr != nil {
					return false, reportErr
				}
			}
			return false, err
		}
		if l.cleanup() != nil {
			l.cleanupUnknown = true
		}
		// What escaped the owned tree (double fork, setsid) still carries the run marker.
		if !l.swept {
			var err error
			l.orphans, err = cleanupRun(e.root, execution)
			l.cleanupUnknown = l.cleanupUnknown || err != nil
			l.swept = true
		}
	}
	name := commandHarness(l.command)
	h := Harnesses[name]
	if l.blocks == nil && NewBlocks != nil {
		l.blocks = NewBlocks()
	}
	for drained := false; !drained; {
		select {
		case line, ok := <-l.lines:
			if !ok {
				l.eof, drained = true, true
				break
			}
			v, err := dec(line)
			event, isObj := v.(M)
			if err != nil || !isObj {
				event = M{"type": "unparsed", "raw": line}
			}
			if h != nil {
				event = h.Normalize(event)
			}
			if name == "antigravity" && !l.completed && !l.antigravityProofInvalidated {
				l.antigravityProofInvalidated = e.observeAntigravityOpeningTool(l.command, event)
			}
			atMs := nowMs()
			if l.metrics != nil {
				l.metrics.observeEvent(name, event, atMs)
			}
			projection := M{}
			if l.blocks != nil {
				projection = l.blocks.Project(name, event, uint64(atMs))
			}
			// A harness may repeat its native identity on every event. Publish the first
			// observation and changes so ordinary event traffic can batch in the outbox.
			n, _ := projection["session"].(string) // the in-memory projection Blocks built, not received JSON
			if n != "" && (!l.nativeObserved || n != l.native) {
				sid, err := workOf(l.command)
				if err != nil {
					return false, err
				}
				if _, err := e.db.Exec("INSERT OR REPLACE INTO sessions(id,native) VALUES(?,?)", sid, n); err != nil {
					return false, err
				}
				if err := e.receipt(l.command, "started", n); err != nil {
					return false, err
				}
				l.native, l.nativeObserved = n, true
			}
			kind := "unknown"
			ev := typed[harnessEvent](event)
			if k, ok := valStr(ev.Type); ok {
				kind = k
			}
			if kind == "steer.result" {
				steer := typed[steerResult](event)
				if b, ok := e.commandBody(str0(steer.CommandID), true); ok {
					if err := e.finish(commandOf(b), okStatus(steer.Ok != nil && *steer.Ok), ""); err != nil {
						return false, err
					}
				}
			}
			if kind == string(contract.FleetEventTypeProtocolFailed) && !l.stopped && (l.wire == nil || !preTurnRejected(event)) {
				l.cleanupUnknown, l.stopped = true, true
			}
			if projection["completed"] == true {
				l.completed = true
				if name == "claude" && l.resultAt.IsZero() {
					l.resultAt = time.Now()
				}
			}
			l.seq++
			retained := maps.Clone(event) // the record as normalized, plus its projection
			retained["fleetNormalized"] = projection
			if err := e.nativeEvent(l.command, l.seq, kind, retained); err != nil {
				return false, err
			}
		default:
			drained = true
		}
	}
	if l.settleDue(time.Now()) {
		// Tear down first; settled is set only once our own kill went out, so an earlier crash never counts as settled.
		leaderAlive := l.leaderAlive() // an already-dead leader is not our kill
		if l.cleanup() != nil {
			l.cleanupUnknown = true
		} else {
			l.settled = leaderAlive
		}
		if !l.swept {
			var err error
			l.orphans, err = cleanupRun(e.root, execution) // an escaped descendant can hold stdout open
			l.cleanupUnknown = l.cleanupUnknown || err != nil
			l.swept = true
		}
	}
	if exited {
		alive, err := l.aliveOwned()
		var unknown identityUnknown
		if errors.As(err, &unknown) {
			// Not confirmed gone: the run stays live (and its session held) until the process can be seen to leave.
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if alive {
			return false, nil
		}
	}
	// Wait for stdout EOF before reaping to retain partial records.
	if !l.eof || !exited {
		return false, nil
	}
	if l.wire != nil {
		l.wire.mu.Lock()
		if l.wire.log != nil {
			l.wire.log.Close()
		}
		l.wire.mu.Unlock()
	}
	removeRunFiles(e.root, execution) // the run token is not needed after the run
	var code *int64
	if l.state() != nil && l.state().Exited() {
		c := int64(l.state().ExitCode())
		code = &c
	}
	_ = l.observe()
	res := buildExecutionResourceSummary(l)
	executionSpan(execution, l)
	l.seq++
	closedSeq := l.seq
	closed := contract.ProcessClosed{ExitCode: code, TurnCompleted: &l.completed, StdoutClosed: l.eof, ObservedOwnedProcessesRemaining: new(bool), CleanupUnknown: l.cleanupUnknown, Resources: res, StderrTail: stderrTail(e.commandDir(l.sessionID(), workspaceKey(l.command)), execution, code)}
	sid, err := workOf(l.command)
	if err != nil {
		return false, err
	}
	dir := e.commandDir(sid, workspaceKey(l.command))
	if !l.cleanupUnknown {
		e.compactRunLogs(dir, execution)
	}

	// Project sessions run in their worktree, so the agent writes output/ there.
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
		return true, e.finishClosed(l.command, "failed", l.native, closedSeq, closed, "")
	}
	// Diagnostic retention must not turn an original unknown/failure into another execution outcome
	// or hold a clean exit in waiting behind optional diagnostic log uploads.
	var diagnostics []string
	if err := e.artifacts(dir, []string{execution + ".mcp"}, execution, &diagnostics); err != nil {
		l.seq++
		_ = e.event(l.command, l.seq, "mcp.diagnostics_unavailable", M{"reason": "safe receipt collection failed"})
	}
	if personalAgentRun(l.command) {
		e.dropPersonalOutput(l.command, dir, output)
	}
	// The coordinator holds a completed run with required artifacts still uploading as waiting.
	e.declared = declared
	if l.trial != nil {
		l.seq++
		if err := e.event(l.command, l.seq, contract.FleetEventTypeTrialRemoved, contract.TrialRemoved{Removed: removeTrial(l.trial[0], l.trial[1])}); err != nil {
			return false, err
		}
	}
	status := "failed"
	switch {
	case l.cleanupUnknown:
		status = "unknown"
	case l.timedOut:
	case l.stopped:
		status = "stopped"
	case l.state() != nil && l.state().Success() && l.completed:
		status = "completed"
	case l.settledCompleted():
		status = "completed"
	}
	if err := e.finishClosed(l.command, status, l.native, closedSeq, closed, ""); err != nil {
		return false, err
	}
	if l.stopped {
		rs, err := e.db.Query("SELECT body FROM commands WHERE json_extract(body,'$.executionId')=? AND json_extract(body,'$.kind')='stop'", execution)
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
		if l.cleanupUnknown {
			st = "unknown"
		}
		for _, b := range bodies {
			if err := e.finish(commandOf(b), st, l.native); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}
