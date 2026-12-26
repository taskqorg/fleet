package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
