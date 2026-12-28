package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fleet/executor/supervise"
	"fleet/updatedrain"

	"golang.org/x/sys/unix"
)

// Own test O7: an update keeps the journal, waits for work that it would lose, and is not held by dead work.
func TestHostUpdate(t *testing.T) {
	t.Run("journal", journalUpgradeKeepsRows)
	t.Run("drain", updateWaitsOnlyForLiveWork)
	t.Run("upload", deadUploadEnds)
	t.Run("local agent mcp release rotation", localAgentMCPSurvivesReleaseRotation)
}

func updateWaitsOnlyForLiveWork(t *testing.T) {
	for _, tc := range []struct {
		name              string
		command, terminal bool
		launch, worker    bool
		process, transfer bool
		cleanupUnknown    bool
		activate, restart string // empty means the drain can seal
	}{
		{name: "nothing open"},
		{name: "running turn", command: true, launch: true, worker: true, restart: "start command command"},
		{name: "command in preparation", command: true, activate: "start command command", restart: "start command command"},
		{name: "worker gone", command: true, launch: true, activate: "launch execution (worker unconfirmed)", restart: "start command command"},
		{name: "transfer in work", transfer: true, activate: "required upload transfer t", restart: "required upload transfer t"},
		{name: "dead launch without command", launch: true, activate: "launch execution (command missing)"},
		{name: "dead launch of a finished command", command: true, terminal: true, launch: true, activate: "launch execution (worker unconfirmed)"},
		{name: "snapshot failure retained a closed worker", command: true, terminal: true, launch: true, cleanupUnknown: true, activate: "launch execution (worker unconfirmed)"},
		{name: "process alive after its worker", command: true, terminal: true, launch: true, process: true, activate: "launch execution (worker unconfirmed)", restart: "launch execution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cleanupUnknown && runtime.GOOS == "linux" {
				oldSnapshot := snapshotPS
				snapshotPS = func() ([]proc, error) { return nil, errors.New("process snapshot failed") }
				t.Cleanup(func() { snapshotPS = oldSnapshot })
			}
			root, err := os.MkdirTemp("/tmp", "fleet-update-") // short: a socket path is limited to about 100 bytes
			noErr(t, err)
			t.Cleanup(func() { os.RemoveAll(root) })
			t.Setenv("HOME", root)
			e := &executor{db: journal(t), root: root}
			e.ex = e.db
			insert := func(query string, args ...any) {
				t.Helper()
				if _, err := e.db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			if tc.command {
				insert(`INSERT INTO commands(id,body,terminal) VALUES('command','{"executionId":"execution","kind":"start"}',?)`, tc.terminal)
			}
			if tc.transfer {
				noErr(t, enqueue(e.db, "t", "upload", transferJob{Required: true}))
			}
			if tc.launch {
				noErr(t, e.launch("execution", "command", "session"))
				owned := map[int]string{1 << 30: "dead"} // outside the PID range
				if tc.cleanupUnknown {
					owned = make(map[int]string)
					child, err := supervise.Spawn(supervise.Spec{Cmd: exec.Command("/bin/true"), Started: func(pid int) {
						ident, err := identity(pid)
						if err == nil {
							owned[pid] = ident
						}
					}})
					noErr(t, err)
					noErr(t, child.Wait())
					if len(owned) != 1 {
						t.Fatal("could not record the exited process identity")
					}
				}
				noErr(t, e.own("execution", &live{owned: owned}))
				lock, err := os.Create(mustWriteCleanup(t, filepath.Join(workerDirFor(root, "execution"), "worker.lock"), ""))
				noErr(t, err)
				t.Cleanup(func() { lock.Close() })
				if tc.worker {
					noErr(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
				}
			}
			if tc.cleanupUnknown {
				noErr(t, writeWorkerExit(workerDirFor(root, "execution"), workerExit{CleanupUnknown: true, ProcessesUnresolved: true, CleanupCause: cleanupSettlementScan}))
			}
			if tc.process {
				id, err := identity(os.Getpid())
				noErr(t, err)
				mustWriteCleanup(t, filepath.Join(workerDirFor(root, "execution"), "exit.json"), `{"processesUnresolved":true}`)
				mustWriteCleanup(t, filepath.Join(workerDirFor(root, "execution"), "owned.jsonl"), enc(M{"pid": os.Getpid(), "identity": id})+"\n")
			}
			if got, err := e.activateIdle(t.Context()); err != nil || got != tc.activate {
				t.Errorf("activation blocker = %q, %v, want %q", got, err, tc.activate)
			}
			noErr(t, updatedrain.Listen(t.Context(), "executor", &e.updateDrain, e.updateIdle, e.activateIdle))
			conn, err := net.Dial("unix", filepath.Join(root, ".fleet-update", "executor.sock"))
			noErr(t, err)
			defer conn.Close()
			noErr(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			reply := bufio.NewReader(conn)
			if ack, err := reply.ReadString('\n'); err != nil || ack != "draining\n" {
				t.Fatalf("drain acknowledgement %q, %v", ack, err)
			}
			noErr(t, e.tick())
			if got, err := e.updateIdle(t.Context()); err != nil || got != tc.restart {
				t.Errorf("restart blocker = %q, %v, want %q", got, err, tc.restart)
			}
			if tc.cleanupUnknown {
				if ready, err := reply.ReadString('\n'); err != nil || ready != "ready\n" {
					t.Fatalf("drain response after reaping the closed worker = %q, %v", ready, err)
				}
			}
		})
	}
}

// An open upload holds the update of the host: one that cannot succeed ends as failed, one that can stays queued.
func deadUploadEnds(t *testing.T) {
	file := mustWriteCleanup(t, filepath.Join(t.TempDir(), "result.json"), "{}")
	for _, tc := range []struct{ name, path, reserve, want string }{
		{"file is gone", file + ".gone", "", "failed"},
		{"refused", file, "refused", "failed"},
		{"upload lost again and again", file, `{"artifactId":"a","state":"pending","storeId":"s1","partSize":33554432}`, "failed"},
		{"unreadable answer", file, `{"artifactId":"a","state":9}`, "queued"},
	} {
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/api/hosts/artifacts/parts":
				fmt.Fprintf(w, `{"storeId":"s1","parts":[{"partNumber":1,"url":"%s/s3/missing"}]}`, server.URL)
			case r.URL.Path == "/s3/missing":
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `<Error><Code>NoSuchUpload</Code><Message>Upload not found</Message></Error>`)
			case tc.reserve == "refused":
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"statusCode":409,"error":"Conflict","message":"Content was purged"}`)
			default:
				fmt.Fprint(w, tc.reserve)
			}
		}))
		db := journal(t)
		body := readJob(enc(M{"path": tc.path, "name": "result.json", "executionId": "x"}))
		noErr(t, enqueue(db, "upload", "upload", body))
		v, f := runJob(newTransferClient(server.URL, "invented", "h1", nil), db, "upload", "upload", body)
		server.Close()
		noErr(t, dbExec{db}.tx(func(x execer) error { return settleJob(x, "h1", "upload", "upload", body, 0, v, f) }))
		var state string
		noErr(t, db.QueryRow("SELECT state FROM transfers WHERE id='upload'").Scan(&state))
		if state != tc.want || (count(db, "outbox") == 1) != (tc.want == "failed") {
			t.Errorf("%s: %s with %d reports (%+v), want %s", tc.name, state, count(db, "outbox"), f, tc.want)
		}
	}
	if !exists(file) {
		t.Error("the file of a failed upload was removed")
	}
}

// localAgentMCPSurvivesReleaseRotation: a local agent's `releases/current/fleet-executor mcp connection <name>` stays
// alive across release rotations and deletion of its original release while its parent harness is alive, never retries
// an ambiguous write, enforces token revocation immediately, exits on owner EOF or reparenting, and leaves managed-run
// `mcp connection` boundaries unchanged.
func localAgentMCPSurvivesReleaseRotation(t *testing.T) {
	const token = "flt_invented_local_agent_token"
	var revoked atomic.Bool
	var readCalls, writeCalls atomic.Int32
	var specHold atomic.Bool
	specStarted := make(chan struct{}, 1)
	specRelease := make(chan struct{})

	spec := M{
		"name": "youtrack",
		"tools": []any{
			M{"name": "projects", "idempotent": true, "inputSchema": M{"type": "object", "properties": M{}}},
			M{"name": "issue_create", "idempotent": false, "inputSchema": M{"type": "object", "properties": M{}}},
		},
	}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"unauthorized"}`)
			return
		}
		if revoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"token-revoked"}`)
			return
		}
		switch r.URL.Path {
		case tokenSpecsPath:
			if specHold.Load() {
				select {
				case specStarted <- struct{}{}:
				default:
				}
				select {
				case <-specRelease:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprint(w, enc(M{"connections": []any{spec}}))
		case "/v1/call/youtrack/projects":
			readCalls.Add(1)
			fmt.Fprint(w, `{"projects":["FLT"]}`)
		case "/v1/call/youtrack/issue_create":
			writeCalls.Add(1)
			// Drop the connection after receiving the non-idempotent write to produce an ambiguous outcome.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gw.Close()

	// Stage three temporary releases (1.0.1, 1.0.2, 1.0.3) with releases/current -> 1.0.1.
	root := t.TempDir()
	releases := filepath.Join(root, "releases")
	selfBytes, err := os.ReadFile(exe())
	noErr(t, err)
	installRelease := func(ver string) string {
		dir := filepath.Join(releases, ver)
		noErr(t, os.MkdirAll(dir, 0o700))
		bin := filepath.Join(dir, "fleet-executor")
		noErr(t, os.WriteFile(bin, selfBytes, 0o700))
		return bin
	}
	r1 := installRelease("1.0.1")
	r2 := installRelease("1.0.2")
	r3 := installRelease("1.0.3")
	current := filepath.Join(releases, "current")
	switchCurrent := func(ver string) {
		tmp := filepath.Join(releases, ".current.tmp")
		_ = os.Remove(tmp)
		noErr(t, os.Symlink(ver, tmp))
		noErr(t, os.Rename(tmp, current))
	}
	switchCurrent("1.0.1")

	tokenFile := filepath.Join(root, "token")
	noErr(t, os.WriteFile(tokenFile, []byte(token+"\n"), 0o600))
	localEnv := append(os.Environ(), "FLEET_GATEWAY_URL="+gw.URL, "FLEET_TOKEN_FILE="+tokenFile)
	// Strip any managed-run markers from the test environment so this subprocess is strictly a local agent.
	filteredEnv := localEnv[:0]
	for _, kv := range localEnv {
		if strings.HasPrefix(kv, runMarkerKey+"=") || strings.HasPrefix(kv, "FLEET_RUN_TOKEN=") {
			continue
		}
		filteredEnv = append(filteredEnv, kv)
	}
	localEnv = filteredEnv

	callMCP := func(w io.Writer, r *bufio.Reader, id int, method string, params any) M {
		t.Helper()
		_, err := fmt.Fprintln(w, enc(M{"jsonrpc": "2.0", "id": id, "method": method, "params": params}))
		noErr(t, err)
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("MCP %s (id %d): %v", method, id, err)
		}
		return decM(line)
	}

	// 1. Start ONE local-agent MCP connection client through releases/current (-> 1.0.1).
	cmd := exec.Command(filepath.Join(current, "fleet-executor"), "mcp", "connection", "youtrack")
	cmd.Env = localEnv
	stdin, err := cmd.StdinPipe()
	noErr(t, err)
	stdout, err := cmd.StdoutPipe()
	noErr(t, err)
	noErr(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	out := bufio.NewReader(stdout)

	callMCP(stdin, out, 1, "initialize", M{"protocolVersion": "2024-11-05"})
	before := callMCP(stdin, out, 2, "tools/call", M{"name": "projects", "arguments": M{}})
	if jAt(before, "result", "isError") == true || !strings.Contains(enc(before), "FLT") {
		t.Fatalf("read before rotation failed: %s", enc(before))
	}

	// 2. Rotate releases 1.0.1 -> 1.0.2 -> 1.0.3 and delete 1.0.1 while the client stays open.
	switchCurrent("1.0.2")
	switchCurrent("1.0.3")
	noErr(t, os.RemoveAll(filepath.Dir(r1)))
	if exists(r1) {
		t.Fatalf("old release binary still exists: %s", r1)
	}
	// Wait several ownerCheckInterval ticks (20ms in test binary) so exitWithOwner runs multiple checks.
	time.Sleep(120 * time.Millisecond)

	// 3. Same MCP client still performs safe reads without restart or re-auth.
	after := callMCP(stdin, out, 3, "tools/call", M{"name": "projects", "arguments": M{}})
	if jAt(after, "result", "isError") == true || !strings.Contains(enc(after), "FLT") {
		t.Fatalf("read after old release deletion failed: %s", enc(after))
	}
	if readCalls.Load() != 2 {
		t.Fatalf("read calls = %d, want 2", readCalls.Load())
	}

	// 4. Ambiguous non-idempotent write is never retried.
	writeRes := callMCP(stdin, out, 4, "tools/call", M{"name": "issue_create", "arguments": M{}})
	if jAt(writeRes, "result", "isError") != true || !strings.Contains(enc(writeRes), "Call unknown:") {
		t.Fatalf("ambiguous write = %s, want Call unknown error", enc(writeRes))
	}
	if writeCalls.Load() != 1 {
		t.Fatalf("write calls = %d, want 1 (no duplicate write)", writeCalls.Load())
	}

	// 5. Revoked token immediately blocks subsequent calls on the same live MCP connection.
	revoked.Store(true)
	denied := callMCP(stdin, out, 5, "tools/call", M{"name": "projects", "arguments": M{}})
	if jAt(denied, "result", "isError") != true {
		t.Fatalf("revoked token call succeeded: %s", enc(denied))
	}
	revoked.Store(false)

	// 6. Owner EOF cleanly terminates the MCP server.
	noErr(t, stdin.Close())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		noErr(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("MCP server did not exit on stdin EOF")
	}

	// 7. Parent exit (reparenting) terminates an orphaned MCP server even while stdin stays open.
	pr, pw, err := os.Pipe()
	noErr(t, err)
	defer pr.Close()
	defer pw.Close()
	sr, sw, err := os.Pipe()
	noErr(t, err)
	defer sr.Close()
	_, err = fmt.Fprintln(pw, enc(M{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": M{"protocolVersion": "2024-11-05"}}))
	noErr(t, err)
	parent := exec.Command(exe(), "mcp-orphan-parent", filepath.Join(current, "fleet-executor"), "mcp", "connection", "youtrack")
	parent.Env = localEnv
	parent.Stdin = pr
	parent.ExtraFiles = []*os.File{sw}
	pidBytes, err := parent.Output()
	noErr(t, err)
	noErr(t, sw.Close())
	orphanPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	noErr(t, err)
	orphanDone := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(sr)
		close(orphanDone)
	}()
	select {
	case <-orphanDone:
	case <-time.After(2 * time.Second):
		_ = syscall.Kill(orphanPID, syscall.SIGKILL)
		t.Fatalf("orphaned MCP server (pid %d) stayed alive after parent exited", orphanPID)
	}

	// 7b. Parent exit while specOf is blocked on the gateway still terminates the orphaned MCP server (F1).
	specHold.Store(true)
	pr2, pw2, err := os.Pipe()
	noErr(t, err)
	defer pr2.Close()
	defer pw2.Close()
	sr2, sw2, err := os.Pipe()
	noErr(t, err)
	defer sr2.Close()
	gr2, gw2, err := os.Pipe()
	noErr(t, err)
	defer gr2.Close()
	parent2 := exec.Command(exe(), "mcp-orphan-parent-nowait", filepath.Join(current, "fleet-executor"), "mcp", "connection", "youtrack")
	parent2.Env = localEnv
	parent2.Stdin = pr2
	parent2.ExtraFiles = []*os.File{sw2, gr2}
	var p2Out bytes.Buffer
	parent2.Stdout = &p2Out
	noErr(t, parent2.Start())
	noErr(t, sw2.Close())
	select {
	case <-specStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("child did not reach specOf on gateway")
	}
	// Let the parent exit while specOf is still blocked, then release the gateway response.
	noErr(t, gw2.Close())
	noErr(t, parent2.Wait())
	orphanPID2, err := strconv.Atoi(strings.TrimSpace(p2Out.String()))
	noErr(t, err)
	close(specRelease)
	specHold.Store(false)
	orphanDone2 := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(sr2)
		close(orphanDone2)
	}()
	select {
	case <-orphanDone2:
	case <-time.After(2 * time.Second):
		_ = syscall.Kill(orphanPID2, syscall.SIGKILL)
		t.Fatalf("orphaned MCP server (pid %d) stayed alive when parent exited during specOf", orphanPID2)
	}

	// 8. Managed-run `mcp connection` (with run file) keeps its existing boundary and exits when its binary is removed.
	runFile := filepath.Join(root, "run.env")
	noErr(t, os.WriteFile(runFile, []byte("FLEET_RUN_TOKEN="+token+"\nFLEET_GATEWAY_URL="+gw.URL+"\n"), 0o600))
	managed := exec.Command(r2, "mcp", "connection", "youtrack", enc(spec), runFile)
	mIn, err := managed.StdinPipe()
	noErr(t, err)
	mOut, err := managed.StdoutPipe()
	noErr(t, err)
	noErr(t, managed.Start())
	t.Cleanup(func() {
		_ = mIn.Close()
		_ = managed.Process.Kill()
		_ = managed.Wait()
	})
	mReader := bufio.NewReader(mOut)
	callMCP(mIn, mReader, 1, "initialize", M{"protocolVersion": "2024-11-05"})
	noErr(t, os.RemoveAll(filepath.Dir(r2)))
	mDone := make(chan error, 1)
	go func() { mDone <- managed.Wait() }()
	select {
	case err := <-mDone:
		noErr(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("managed-run MCP server did not exit after its release binary was removed")
	}

	// 9. New sessions via releases/current pick up the latest release (1.0.3) after 1.0.1 and 1.0.2 are removed.
	resolved, err := filepath.EvalSymlinks(filepath.Join(current, "fleet-executor"))
	noErr(t, err)
	if resolved != r3 {
		t.Fatalf("releases/current resolved to %s, want %s", resolved, r3)
	}
	fresh := exec.Command(filepath.Join(current, "fleet-executor"), "mcp", "connection", "youtrack")
	fresh.Env = localEnv
	fIn, err := fresh.StdinPipe()
	noErr(t, err)
	fOut, err := fresh.StdoutPipe()
	noErr(t, err)
	noErr(t, fresh.Start())
	fReader := bufio.NewReader(fOut)
	callMCP(fIn, fReader, 1, "initialize", M{"protocolVersion": "2024-11-05"})
	freshRead := callMCP(fIn, fReader, 2, "tools/call", M{"name": "projects", "arguments": M{}})
	if jAt(freshRead, "result", "isError") == true || !strings.Contains(enc(freshRead), "FLT") {
		t.Fatalf("fresh session on 1.0.3 failed: %s", enc(freshRead))
	}
	noErr(t, fIn.Close())
	noErr(t, fresh.Wait())
}
