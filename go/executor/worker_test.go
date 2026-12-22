package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/obs"
)

// A completed turn must release the worker and deliver a terminal receipt even
// if a descendant keeps the harness stdout pipe open after the leader exits.
func TestWorkerFinalizesCompletedTurnWithLiveDescendant(t *testing.T) {
	t.Run("descendant keeps stdout open", func(t *testing.T) {
		testCompletedTurnShutdown(t, "exit 0", "completed")
	})
	t.Run("server ignores stdin EOF", func(t *testing.T) {
		testCompletedTurnShutdown(t, "wait", "unknown")
	})
}

// A pending settlement check can recover before grace expires. Its cause is
// diagnostic only if the worker eventually has to report cleanup unknown.
func TestWorkerSettlementCause(t *testing.T) {
	scanErr := errors.New("invented process scan error")
	for _, tc := range []struct {
		alive bool
		err   error
		want  workerCleanupCause
	}{
		{want: ""},
		{alive: true, want: cleanupProcessesRemaining},
		{err: scanErr, want: cleanupSettlementScan},
		{err: identityUnknown{pid: 123, err: scanErr}, want: cleanupIdentityUnreadable},
	} {
		if got := workerSettlementCause(tc.alive, tc.err); got != tc.want {
			t.Errorf("settlement cause = %q, want %q", got, tc.want)
		}
	}
}

// A proven pre-turn refusal fails after cleanup. An unclassified protocol
// error keeps its outcome unknown. Neither creates a reusable fresh thread.
// A rejected resume keeps Codex's own message, redacted and capped, beside the classified reason, and its close
// reports stdoutClosed false: the reader stops at the refusal, so the coordinator must not wait for stdout EOF.
// Risk: 2026-12-09 owner-mac run 7f07975f failed on thread/resume RPC -32603 with no message kept, and the
// coordinator skipped the fresh-thread restart because the close said stdoutClosed false (52 such runs in 14 days).
func TestWorkerReportsCodexPreTurnFailure(t *testing.T) {
	for _, tc := range []struct{ name, native, reply, status, reason string }{
		{"resume", "recorded-thread", `printf '%s\n' '{"id":2,"error":{"code":-32600}}'`, "failed", "thread/resume rejected by Codex (RPC -32600)"},
		{"resume internal error", "recorded-thread", `printf '%s\n' '{"id":2,"error":{"code":-32603,"message":"rollout   store busy:\n token=abc123secret ` + strings.Repeat("x", 300) + `"}}'`,
			"failed", "thread/resume rejected by Codex (RPC -32603)"},
		{"input too large", "", `printf '%s\n' '{"id":2,"result":{"thread":{"id":"fresh"}}}'
read -r line
printf '%s\n' '{"id":3,"error":{"code":-32602,"data":{"input_error_code":"input_too_large"}}}'`, "failed", "turn/start rejected by Codex (RPC -32602, input_too_large)"},
		{"unclassified", "", `printf '%s\n' '{"id":2,"result":{"thread":{"id":"fresh"}}}'
read -r line
printf '%s\n' '{"id":3,"error":{"code":-32602}}'`, "unknown", "native protocol request failed: -32602"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // each case owns its executor, journal and worker process
			testWorkerCodexPreTurnFailure(t, tc.native, tc.reply, tc.status, tc.reason)
		})
	}
}

func testWorkerCodexPreTurnFailure(t *testing.T, native, reply, status, wantReason string) {
	t.Helper()
	e, root := scriptExecutor(t)
	defer e.db.Close()
	const execution, cid, sid = "rejected-resume", "resume-cmd", "session"
	dir := e.commandDir(sid, "")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, "fake-codex")
	const fixture = `#!/bin/sh
read -r line
printf '%s\n' '{"id":1,"result":{}}'
read -r line
read -r line
`
	method := "thread/start"
	if native != "" {
		method = "thread/resume"
	}
	check := "case \"$line\" in *'\"method\":\"" + method + "\"'*) ;; *) exit 1 ;; esac\n"
	if err := os.WriteFile(harness, []byte(fixture+check+reply+"\nif read -r line; then exit 1; fi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := typedCommand(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": M{"harness": "codex"}})
	if err := e.launch(execution, cid, sid); err != nil {
		t.Fatal(err)
	}
	l, err := e.spawnWorker(command, workerSpec{Kind: "harness", Execution: execution, CommandId: cid, Session: sid,
		DataDir: root, Dir: dir, Work: dir, Root: dir, Harness: "codex", Native: native,
		CmdPath: harness, CmdArgs: []string{harness}, CmdDir: dir, Profile: M{"readOnly": true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.live[execution] = l
	t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
	settle(t, e, execution)
	if got := lastReceipt(e, cid); got != status {
		t.Fatalf("receipt = %q, want %q", got, status)
	}
	var reason string
	err = e.db.QueryRow(`SELECT json_extract(event.value,'$.data.reason') FROM outbox, json_each(body,'$.events') AS event
	 WHERE route='/api/hosts/events' AND json_extract(event.value,'$.type')='protocol.failed'`).Scan(&reason)
	if err != nil || reason != wantReason {
		t.Fatalf("protocol failure = %q, err = %v", reason, err)
	}
	var detail sql.NullString
	if err := e.db.QueryRow(`SELECT json_extract(event.value,'$.data.detail') FROM outbox, json_each(body,'$.events') AS event
	 WHERE route='/api/hosts/events' AND json_extract(event.value,'$.type')='protocol.failed'`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wantReason, "-32603") {
		want := "rollout store busy: token=[REDACTED] " + strings.Repeat("x", 180-3-len("rollout store busy: token=[REDACTED] ")) + "..."
		if detail.String != want {
			t.Fatalf("protocol failure detail = %q, want %q", detail.String, want)
		}
	} else if detail.Valid {
		t.Fatalf("protocol failure without a native message has detail %q", detail.String)
	}
	if strings.HasPrefix(wantReason, "thread/resume") {
		// The close the coordinator's fresh-thread restart reads.
		var stdoutClosed, turnCompleted, cleanupUnknown, remaining, exitCode int
		if err := e.db.QueryRow(`SELECT json_extract(body,'$.processClosed.data.stdoutClosed'),
		 json_extract(body,'$.processClosed.data.turnCompleted'), json_extract(body,'$.processClosed.data.cleanupUnknown'),
		 json_extract(body,'$.processClosed.data.observedOwnedProcessesRemaining'), json_extract(body,'$.processClosed.data.exitCode')
		 FROM outbox WHERE route='/api/hosts/receipts' AND json_extract(body,'$.status')='failed'`).
			Scan(&stdoutClosed, &turnCompleted, &cleanupUnknown, &remaining, &exitCode); err != nil {
			t.Fatal(err)
		}
		if stdoutClosed != 0 || turnCompleted != 0 || cleanupUnknown != 0 || remaining != 0 || exitCode != 0 {
			t.Fatalf("rejected resume close: stdoutClosed=%d turnCompleted=%d cleanupUnknown=%d remaining=%d exit=%d",
				stdoutClosed, turnCompleted, cleanupUnknown, remaining, exitCode)
		}
	}
	var captured int
	if err := e.db.QueryRow("SELECT count(*) FROM sessions WHERE id=? AND native='fresh'", sid).Scan(&captured); err != nil || captured != 0 {
		t.Fatalf("unaccepted thread entered the durable journal: %d, %v", captured, err)
	}
}

func testCompletedTurnShutdown(t *testing.T, afterEOF, wantReceipt string) {
	t.Helper()
	const execution, cid, sid = "completed-turn", "start-command", "session"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(root, "journal.sqlite")
	db, err := openJournal(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	e := &executor{db: db, ex: db, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}
	t.Cleanup(func() { _ = e.db.Close() })
	scanFailure := filepath.Join(workerDirFor(root, execution), "fail-process-scan")
	if err := os.Mkdir(filepath.Join(root, "spool"), 0o755); err != nil {
		t.Fatal(err)
	}
	var ended *obs.Span
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "execution" && s.ExecutionID != nil && *s.ExecutionID == execution {
			ended = s
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	dir := e.commandDir(sid, "")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, "fake-codex")
	const fixture = `#!/bin/sh
case "$1" in
  --version) printf 'codex 0.0.0\n'; exit 0 ;;
  app-server) ;;
  *) exit 1 ;;
esac
read -r line
printf '%s\n' '{"id":1,"result":{}}'
read -r line
read -r line
printf '%s\n' '{"id":2,"result":{"thread":{"id":"thread"}}}'
read -r line
sleep 60 &
for arg do
  case "$arg" in
    mcp_servers.fixture.command=*) mcp_command=${arg#*=} ;;
    mcp_servers.fixture.args=*) mcp_args=${arg#*=} ;;
  esac
done
node -e 'const [command, args] = process.argv.slice(1).map(JSON.parse);
  require("node:child_process").spawn(command, args, {stdio: ["pipe", "ignore", "ignore"]});' "$mcp_command" "$mcp_args" &
printf '%s\n' '{"id":3,"result":{"turn":{"id":"turn"}}}'
while [ ! -f complete ]; do sleep 0.05; done
printf '%s\n' '{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed"}}}'
read -r line
`
	if err := os.WriteFile(harness, []byte(fixture+afterEOF+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(root, "accounts.json")
	home, nativeHome := filepath.Join(root, "home"), filepath.Join(root, "codex-home")
	for _, path := range []string{home, nativeHome} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	account := M{"harness": "codex", "home": home, "nativeHome": nativeHome, "executable": harness,
		"mcpServers": M{"fixture": M{"transport": "stdio", "command": exe(), "args": []string{"mcp-fixture", "inspect"}}}}
	if err := os.WriteFile(registry, []byte(enc(M{"fixture": account})), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	grants := []any{M{"id": "fixture", "data": M{"tools": []string{"inspect"}}}}
	payload := M{"agentConfig": M{"id": "baseline", "model": "gpt-6.1-sol", "effort": "low", "instructions": "profile", "mcpServers": grants, "fleetTools": false, "collaborationTools": false},
		"model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "fixture", "readOnly": true}
	if err := e.run(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": payload}); err != nil {
		t.Fatal(err)
	}
	l := e.live[execution]
	if l == nil {
		t.Fatalf("harness did not start: %v", failureReasons(t, e, execution))
	}
	t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
	var receivedMu sync.Mutex
	var received []string
	var harnessSeq, firstProtocolSeq int64
	var finishReceipts []contract.Receipt
	url, _ := serve(t, func(route string, body M) int {
		receivedMu.Lock()
		defer receivedMu.Unlock()
		switch route {
		case contract.RouteEvents.Path:
			batch := typed[contract.HostEvents](body)
			for _, event := range batch.Events {
				if event.Type == string(contract.FleetEventTypeHarness) {
					harnessSeq = event.Seq
					return http.StatusConflict
				}
			}
			for _, event := range batch.Events {
				received = append(received, event.Type)
				if event.Type == "protocol.write" && firstProtocolSeq == 0 {
					firstProtocolSeq = event.Seq
				}
			}
		case contract.RouteReceipts.Path:
			receipt := typed[contract.Receipt](body)
			if receipt.ProcessClosed != nil {
				received = append(received, receipt.ProcessClosed.Type)
				finishReceipts = append(finishReceipts, receipt)
			}
			received = append(received, string(receipt.Status))
		}
		return http.StatusOK
	})
	for until := time.Now().Add(8 * time.Second); count(e.db, "owned") < 2 || count(e.db, "mcp_groups") == 0; {
		if time.Now().After(until) {
			t.Fatal("worker did not observe the harness descendant and register its MCP group")
		}
		if err := e.tick(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(tickEvery)
	}
	if err := flush(e.db, url, "invented-token", e.host); err != nil {
		t.Fatal(err)
	}
	if wantReceipt == "completed" {
		// Lose exactly one periodic ownership scan while the turn is active.
		if err := os.WriteFile(scanFailure, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for until := time.Now().Add(8 * time.Second); !exists(scanFailure + ".observed"); {
			if time.Now().After(until) {
				t.Fatal("worker did not encounter the injected scan failure")
			}
			time.Sleep(tickEvery)
		}
		// Replace the poller while the same detached worker holds the launch.
		if err := e.db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := openJournal(journalPath)
		if err != nil {
			t.Fatal(err)
		}
		e = &executor{db: db, ex: db, root: root, host: e.host, live: map[string]*live{}, sessions: e.sessions}
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
		if e.live[execution] == nil {
			t.Fatal("replacement poller did not recover the worker")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "complete"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	settle(t, e, execution)
	if ended == nil {
		t.Fatal("execution span missing")
	}
	if wantReceipt == "unknown" {
		if ended.Attrs["fleet.worker.cleanup.stage"] != "shutdown_grace" ||
			ended.Attrs["fleet.worker.cleanup.reason"] != "harness_exit_unconfirmed" || ended.Attrs["fleet.command_id"] != cid {
			t.Fatalf("shutdown cause must join the original start receipt: %v", ended.Attrs)
		}
	} else if ended.Attrs["fleet.worker.cleanup.stage"] != "" || ended.Attrs["fleet.worker.cleanup.reason"] != "" {
		t.Fatalf("settled worker published a cleanup cause: %v", ended.Attrs)
	}
	if got := lastReceipt(e, cid); got != wantReceipt {
		t.Fatalf("receipt = %q, want %q", got, wantReceipt)
	}
	for range 2 {
		if err := flush(e.db, url, "invented-token", e.host); err != nil {
			t.Fatal(err)
		}
	}
	receivedMu.Lock()
	defer receivedMu.Unlock()
	if harnessSeq == 0 || firstProtocolSeq <= harnessSeq {
		t.Fatalf("event sequence overlap: harness=%d, first protocol write=%d", harnessSeq, firstProtocolSeq)
	}
	for _, marker := range []string{"outbox.failed", "turn.completed", "process.closed", wantReceipt} {
		if !slices.Contains(received, marker) {
			t.Fatalf("missing %q in delivered events and receipts %v", marker, received)
		}
	}
	if len(finishReceipts) != 1 || finishReceipts[0].CommandId != cid || string(finishReceipts[0].Status) != wantReceipt {
		t.Fatalf("expected one bundled %s receipt for %s, got %v", wantReceipt, cid, finishReceipts)
	}
	if active := e.activeExecutions(); len(active) != 0 {
		t.Fatalf("completed execution still owns a host slot: %v", active)
	}
}

func TestWorkerUnresolvedExitReleasesCommandAndKeepsOwnership(t *testing.T) {
	e, root := scriptExecutor(t)
	defer e.db.Close()
	const execution, cid, sid = "unresolved-exit", "start-command", "session"
	body := enc(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": M{"harness": "codex"}})
	if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", cid, body); err != nil {
		t.Fatal(err)
	}
	if err := e.launch(execution, cid, sid); err != nil {
		t.Fatal(err)
	}
	// Model a worker that exhausted its cleanup grace while an owned process survived.
	cmd := exec.Command("sleep", "60")
	proc, err := supervise.Spawn(supervise.Spec{Cmd: cmd})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { proc.Kill(); _ = proc.Wait() })
	id, err := identity(proc.Pid)
	if err != nil {
		t.Fatal(err)
	}
	dir := workerDirFor(root, execution)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exit.json"), []byte(enc(workerExit{
		Status: "unknown", Seq: 10, StdoutClosed: true, CleanupUnknown: true, ProcessesUnresolved: true,
	})), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &live{command: commandOf(body), worker: &liveWorker{dir: dir}, owned: map[int]string{proc.Pid: id}}
	if err := e.own(execution, l); err != nil {
		t.Fatal(err)
	}
	e.live[execution] = l
	if err := e.tick(); err != nil {
		t.Fatal(err)
	}
	if got := lastReceipt(e, cid); got != "unknown" || len(e.live) != 0 || count(e.db, "launches") != 1 || count(e.db, "owned") != 1 {
		t.Fatalf("got receipt=%q active=%d launches=%d owned=%d", got, len(e.live), count(e.db, "launches"), count(e.db, "owned"))
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if len(e.live) != 0 || count(e.db, "launches") != 0 || count(e.db, "owned") != 0 {
		t.Fatal("restart reattached the terminal worker or retained its resolved ownership")
	}
	select {
	case <-proc.Done():
	case <-time.After(time.Second):
		t.Fatal("recorded owned process survived reconciliation")
	}
}

// Requirement: one failed process snapshot does not decide a run's outcome; every read of the final cleanup is retried,
// and snapshots that keep failing still report an error. Risk: on a loaded host one slow ps turned a successful job
// into the receipt unknown (main run 51084969160).
func TestFinalCleanupRereadsFailedSnapshot(t *testing.T) {
	snapshot := processes
	t.Cleanup(func() { processes = snapshot })
	child, err := supervise.Spawn(supervise.Spec{Cmd: exec.Command("sleep", "60")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(child.Kill)
	ident, err := identity(child.Pid)
	if err != nil {
		t.Fatal(err)
	}
	l := &live{group: child.Pid, owned: map[int]string{child.Pid: ident}}
	settle := func() []error {
		_, aliveErr := l.aliveOwned()
		_, runErr := cleanupRun(t.TempDir(), "fixture")
		return []error{aliveErr, runErr, l.cleanup()}
	}
	reads := 0
	processes = func() ([]proc, error) {
		if reads++; reads%2 == 1 { // the first read of every snapshot fails
			return nil, errors.New("fixture snapshot failed")
		}
		return snapshot()
	}
	for i, err := range settle() {
		if err != nil {
			t.Errorf("step %d: one failed snapshot decided the outcome: %v", i, err)
		}
	}
	processes = func() ([]proc, error) { return nil, errors.New("fixture snapshot failed") }
	for i, err := range settle() {
		if err == nil {
			t.Errorf("step %d: a persistent snapshot failure was hidden", i)
		}
	}
}

func TestScopedWorkerExitKeepsUnconfirmedCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		oom          bool
	}{
		{name: "scope stopped", status: "unknown"},
		{name: "scope OOM", status: "failed", oom: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, root := scriptExecutor(t)
			defer e.db.Close()
			const execution = "scoped-exit"
			dir := workerDirFor(root, execution)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := typedCommand(M{"kind": "start", "id": execution, "executionId": execution, "sessionId": "session", "payload": M{"harness": "codex"}})
			l := &live{command: cmd, worker: &liveWorker{dir: dir, scoped: true}, started: time.Now(), stopped: !tc.oom}
			snapshot := processes
			processes = func() ([]proc, error) { return nil, errors.New("fixture snapshot failed") }
			t.Cleanup(func() { processes = snapshot })
			done, err := e.finishScopedWorkerRun(execution, l, tc.oom)
			if err != nil || !done {
				t.Fatalf("finish = %t, %v", done, err)
			}
			exit, ok, err := readWorkerExit(dir)
			if err != nil || !ok || !exit.ProcessesUnresolved || exit.CleanupCause != cleanupRunScanFailed {
				t.Fatalf("exit lost cleanup evidence: %+v, %v", exit, err)
			}
			var status, cleanup string
			var remaining *string
			err = e.db.QueryRow(`SELECT json_extract(body, '$.status'), json_extract(body, '$.processClosed.data.cleanupUnknown'),
				json_extract(body, '$.processClosed.data.observedOwnedProcessesRemaining')
				FROM outbox WHERE route='/api/hosts/receipts' AND json_extract(body, '$.commandId')=?`, execution).Scan(&status, &cleanup, &remaining)
			if err != nil || status != tc.status || cleanup != "1" || remaining != nil {
				t.Fatalf("receipt status=%q cleanupUnknown=%q remaining=%v, error=%v", status, cleanup, remaining, err)
			}
		})
	}
}

func TestWorkerReattachesAcrossPollerRestart(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	jpath := filepath.Join(root, "journal.sqlite")
	db, err := openJournal(jpath)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "spool"), 0o755)
	e1 := &executor{db: db, ex: db, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}

	gate := filepath.Join(root, "gate")
	script := `while [ ! -f "` + gate + `" ]; do sleep 0.05; done; printf ok > "$FLEET_OUTPUT_DIR/res.txt"`
	if err := e1.run(M{"id": "w1-cmd", "executionId": "w1-exec", "sessionId": "w1-sess", "kind": "script", "payload": M{"command": script}}); err != nil {
		t.Fatal(err)
	}
	if len(e1.live) != 1 {
		t.Fatalf("expected 1 live worker, got %d", len(e1.live))
	}

	// Simulate poller restart: close e1's DB handle without touching the detached run-worker, then open e2 and reconcile.
	db.Close()
	db2, err := openJournal(jpath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	e2 := &executor{db: db2, ex: db2, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}
	if err := e2.reconcile(); err != nil {
		t.Fatal(err)
	}
	if _, ok := e2.live["w1-exec"]; !ok {
		t.Fatal("e2 did not reattach live detached worker")
	}
	if lastReceipt(e2, "w1-cmd") == "unknown" {
		t.Fatal("reconcile marked live detached worker unknown")
	}

	// Unblock worker and verify e2 drains exit.json, collects res.txt, and finishes completed.
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	settle(t, e2, "w1-exec")
	if got := lastReceipt(e2, "w1-cmd"); got != "completed" {
		t.Fatalf("receipt = %q, want completed", got)
	}
	if count(db2, "launches") != 0 || count(db2, "transfers") != 3 {
		t.Fatalf("launches=%d transfers=%d, want 0 and 3", count(db2, "launches"), count(db2, "transfers"))
	}
	if _, err := os.Stat(workerDirFor(root, "w1-exec")); !os.IsNotExist(err) {
		t.Fatalf("worker dir not cleaned up: %v", err)
	}
}

func TestWorkerReattachesExitedRunDuringRestart(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	jpath := filepath.Join(root, "journal.sqlite")
	db, err := openJournal(jpath)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(root, "spool"), 0o755)
	e1 := &executor{db: db, ex: db, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}

	if err := e1.run(M{"id": "w2-cmd", "executionId": "w2-exec", "sessionId": "w2-sess", "kind": "script", "payload": M{"command": `printf done > "$FLEET_OUTPUT_DIR/out.txt"`}}); err != nil {
		t.Fatal(err)
	}
	// Wait for the detached worker to write exit.json and release worker.lock WITHOUT calling e1.tick().
	wdir := workerDirFor(root, "w2-exec")
	for i := 0; i < 200; i++ {
		if _, hasExit, _ := readWorkerExit(wdir); hasExit {
			if alive, _ := workerLockAlive(wdir); !alive {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	db.Close()

	db2, err := openJournal(jpath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	e2 := &executor{db: db2, ex: db2, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}
	if err := e2.reconcile(); err != nil {
		t.Fatal(err)
	}
	if _, ok := e2.live["w2-exec"]; !ok {
		t.Fatal("e2 did not attach exited worker with exit.json")
	}
	settle(t, e2, "w2-exec")
	if got := lastReceipt(e2, "w2-cmd"); got != "completed" {
		t.Fatalf("receipt = %q, want completed", got)
	}
}

func TestWorkerStopOverSocket(t *testing.T) {
	e, _ := scriptExecutor(t)
	if err := e.run(M{"id": "w3-cmd", "executionId": "w3-exec", "sessionId": "w3-sess", "kind": "script", "payload": M{"command": `sleep 30`}}); err != nil {
		t.Fatal(err)
	}
	if err := e.run(M{"id": "w3-stop", "executionId": "w3-exec", "sessionId": "w3-sess", "kind": "stop", "payload": M{}}); err != nil {
		t.Fatal(err)
	}
	if got := lastReceipt(e, "w3-stop"); got != "accepted" {
		t.Fatalf("stop receipt = %q, want accepted", got)
	}
	settle(t, e, "w3-exec")
	if got := lastReceipt(e, "w3-cmd"); got != "stopped" {
		t.Fatalf("run receipt = %q, want stopped", got)
	}
	if got := lastReceipt(e, "w3-stop"); got != "stopped" {
		t.Fatalf("final stop receipt = %q, want stopped", got)
	}
}

func TestSelfExecTargetFromAndBaseEnv(t *testing.T) {
	relRoot, _ := filepath.EvalSymlinks(t.TempDir())
	v1Dir := filepath.Join(relRoot, "1.261127.10")
	v2Dir := filepath.Join(relRoot, "1.261127.11")
	for _, d := range []string{v1Dir, v2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "fleet-executor"), []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin1 := filepath.Join(v1Dir, "fleet-executor")
	bin2 := filepath.Join(v2Dir, "fleet-executor")
	cur := filepath.Join(relRoot, "current")
	if err := os.Symlink("1.261127.10", cur); err != nil {
		t.Fatal(err)
	}
	if got := selfExecTargetFrom(bin1); got != "" {
		t.Fatalf("same release selfExecTargetFrom = %q, want empty", got)
	}
	os.Remove(cur)
	if err := os.Symlink("1.261127.11", cur); err != nil {
		t.Fatal(err)
	}
	if got := selfExecTargetFrom(bin1); got != bin2 {
		t.Fatalf("updated release selfExecTargetFrom = %q, want %q", got, bin2)
	}

	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", "")
	os.Unsetenv("FLEET_PLAYWRIGHT_MODULE")
	base := captureBaseEnv(map[string]string{"playwright": "FLEET_PLAYWRIGHT_MODULE"})
	os.Setenv("PATH", "/pinned/node/bin:/usr/bin:/bin")
	os.Setenv("FLEET_PLAYWRIGHT_MODULE", "/pinned/pw/index.js")
	base.restore()
	if got := os.Getenv("PATH"); got != "/usr/bin:/bin" {
		t.Fatalf("restored PATH = %q", got)
	}
	if _, ok := os.LookupEnv("FLEET_PLAYWRIGHT_MODULE"); ok {
		t.Fatal("FLEET_PLAYWRIGHT_MODULE remained set after restore")
	}
}

func TestWorkerSteerResultDoesNotDeadlock(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	db, err := openJournal(filepath.Join(root, "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	os.MkdirAll(filepath.Join(root, "spool"), 0o755)
	e := &executor{db: db, ex: db, root: root, host: "fake", live: map[string]*live{}, sessions: filepath.Join(root, "sessions"), harnessCache: map[string]M{}}

	runBody := enc(M{"id": "run-1", "executionId": "exec-1", "sessionId": "sess-1", "kind": "script", "payload": M{"command": "true"}})
	steerBody := enc(M{"id": "steer-1", "executionId": "exec-1", "sessionId": "sess-1", "kind": "steer", "payload": M{"message": "ping"}})
	for id, b := range map[string]string{"run-1": runBody, "steer-1": steerBody} {
		if _, err := db.Exec("INSERT INTO commands(id,body,terminal) VALUES(?,?,0)", id, b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO launches(execution,command,session) VALUES(?,?,?)", "exec-1", runBody, "sess-1"); err != nil {
		t.Fatal(err)
	}
	l := &live{command: commandOf(runBody)}
	e.live["exec-1"] = l

	done := make(chan error, 1)
	go func() {
		done <- e.applyWorkerRecord("exec-1", l, workerRecord{Seq: 1, Kind: "steer_result", CommandId: "steer-1", Ok: true})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("applyWorkerRecord(steer_result) failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("applyWorkerRecord(steer_result) deadlocked on single-connection SQLite journal")
	}
	if got := lastReceipt(e, "steer-1"); got != "completed" {
		t.Fatalf("steer receipt = %q, want completed", got)
	}
	var term int
	if err := db.QueryRow("SELECT terminal FROM commands WHERE id='steer-1'").Scan(&term); err != nil || term != 1 {
		t.Fatalf("commands.terminal = %d (err=%v), want 1", term, err)
	}
	var seq int
	if err := db.QueryRow("SELECT worker_seq FROM launches WHERE execution='exec-1'").Scan(&seq); err != nil || seq != 1 {
		t.Fatalf("launches.worker_seq = %d (err=%v), want 1", seq, err)
	}
}

// Requirement: a quota stop with ACP end_turn writes a rejected limit reading
// and finishes as a failed execution with a quota reason.
func TestWorkerReportsAntigravityQuotaStop(t *testing.T) {
	// The worker is a child process: TestMain drops its guard for the "quota-stop" execution (mcp_stdio_test.go).
	e, root := scriptExecutor(t)
	defer e.db.Close()
	const execution, cid, sid = "quota-stop", "quota-cmd", "session"
	dir := e.commandDir(sid, "")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(root, "fake-agy")
	const fixture = `#!/bin/sh
set -eu
read -r line
printf '%s\n' '{"id":1,"result":{"protocolVersion":1}}'
read -r line
printf '%s\n' '{"id":2,"result":{"sessionId":"s","models":{"availableModels":[{"modelId":"gemini-example"}]}}}'
read -r line
printf '%s\n' '{"id":3,"result":{}}'
read -r line
case "$line" in *session/prompt*) ;; *) exit 1 ;; esac
printf '%s\n' '{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Individual quota reached. Resets in 36m22s."}}}}'
printf '%s\n' '{"id":5,"result":{"stopReason":"end_turn"}}'
if read -r line; then exit 1; fi
`
	if err := os.WriteFile(harness, []byte(fixture), 0o700); err != nil {
		t.Fatal(err)
	}
	profile := M{"harness": "antigravity", "model": "gemini-example"}
	command := typedCommand(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": profile})
	if err := e.launch(execution, cid, sid); err != nil {
		t.Fatal(err)
	}
	l, err := e.spawnWorker(command, workerSpec{Kind: "harness", Execution: execution, CommandId: cid, Session: sid,
		DataDir: root, Dir: dir, Work: dir, Root: dir, Harness: "antigravity",
		CmdPath: harness, CmdArgs: []string{harness}, CmdDir: dir, Profile: profile}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.live[execution] = l
	t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
	settle(t, e, execution)
	var reason string
	err = e.db.QueryRow(`SELECT json_extract(body,'$.error') FROM outbox
	 WHERE route='/api/hosts/receipts' AND json_extract(body,'$.status')='failed' AND json_extract(body,'$.commandId')=?`, cid).Scan(&reason)
	if err != nil || reason != antigravityQuotaStop {
		t.Fatalf("failed receipt reason = %q, err = %v", reason, err)
	}
	var period string
	err = e.db.QueryRow(`SELECT json_extract(event.value,'$.data.readings[0].period') FROM outbox, json_each(body,'$.events') AS event
	 WHERE route='/api/hosts/events' AND json_extract(event.value,'$.type')='limit_reading'`).Scan(&period)
	if err != nil || period != "5h-gemini-models" {
		t.Fatalf("quota reading period = %q, err = %v", period, err)
	}
}

// Requirement: a delayed worker record keeps its observation time, and a
// restart restores its provider reset before the sandbox can spend quota.
func TestWorkerRetainsAntigravityQuotaObservationAcrossRestart(t *testing.T) {
	e, _ := scriptExecutor(t)
	defer e.db.Close()
	const execution, cid, sid, account = "quota-journal-run", "quota-journal-cmd", "session", "test-antigravity"
	command := typedCommand(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start",
		"payload": M{"harness": "antigravity", "account": account}})
	if err := e.launch(execution, cid, sid); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	at := now.Add(-7 * time.Minute).UnixMilli()
	reset := now.Add(time.Hour).UnixMilli()
	oldReset := now.Add(time.Minute).UnixMilli()
	if err := putAntigravityQuota(e.db, account, oldReset); err != nil {
		t.Fatal(err)
	}
	status := "rejected"
	reading := limitReading("antigravity", []contract.LimitWindow{
		{Period: "5h-gemini-models", ResetsAt: &reset, Status: &status},
	}, nil)
	record := workerRecord{Seq: 1, Kind: "native_event", EventSeq: 1, ObservedAt: at,
		EventType: string(contract.FleetEventTypeLimitReading), Data: []byte(enc(reading))}
	// If the outbox cannot commit, neither the checkpoint nor the new reset can commit.
	if _, err := e.db.Exec(`CREATE TRIGGER fail_quota_event BEFORE INSERT ON outbox BEGIN SELECT raise(ABORT, 'invented storage failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.applyWorkerRecord(execution, &live{command: command}, record); err == nil {
		t.Fatal("journal accepted a failed outbox write")
	}
	var checkpoint int
	if err := e.db.QueryRow(`SELECT worker_seq FROM launches WHERE execution=?`, execution).Scan(&checkpoint); err != nil || checkpoint != 0 {
		t.Fatalf("checkpoint after failed commit = %d: %v", checkpoint, err)
	}
	if got, err := e.localAntigravityQuota(context.Background(), e.db, account); err != nil || got != oldReset {
		t.Fatalf("quota after failed commit = %d, want %d: %v", got, oldReset, err)
	}
	if _, err := e.db.Exec("DROP TRIGGER fail_quota_event"); err != nil {
		t.Fatal(err)
	}
	if err := e.applyWorkerRecord(execution, &live{command: command}, record); err != nil {
		t.Fatal(err)
	}
	var gotAt int64
	if err := e.db.QueryRow(`SELECT json_extract(body,'$.events[0].timestamp') FROM outbox WHERE route='/api/hosts/events'`).Scan(&gotAt); err != nil || gotAt != at {
		t.Fatalf("quota timestamp = %d, want %d: %v", gotAt, at, err)
	}
	var path string
	if err := e.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resetsAt":null}`))
	}))
	defer server.Close()
	restarted := &executor{db: db, url: server.URL, host: "fake"}
	var quota antigravityQuotaError
	err = restarted.antigravitySandboxPrompt(t.Context(), account, func() error {
		t.Error("restarted executor sent a sandbox prompt before reset")
		return nil
	})
	if !errors.As(err, &quota) || quota.reset == nil || *quota.reset != reset {
		t.Fatalf("restored quota admission = %v", err)
	}
}
