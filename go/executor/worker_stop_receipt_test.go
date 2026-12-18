package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestWorkerStopReceiptWithLostReply(t *testing.T) {
	const startID = "start-command"
	for _, tc := range []struct {
		name          string
		exit          *workerExit
		outputBlocked bool
		replyAccepted bool
		want          string
	}{
		{name: "confirmed", exit: &workerExit{CommandID: startID, Status: "stopped", Stopped: true}, want: "stopped"},
		{name: "output failure", exit: &workerExit{CommandID: startID, Status: "stopped", Stopped: true}, outputBlocked: true, want: "stopped"},
		{name: "cleanup unknown", exit: &workerExit{CommandID: startID, Status: "unknown", Stopped: true, CleanupUnknown: true}, want: "unknown"},
		{name: "unresolved processes", exit: &workerExit{CommandID: startID, Status: "stopped", Stopped: true, ProcessesUnresolved: true}, want: "unknown"},
		{name: "natural exit", exit: &workerExit{CommandID: startID, Status: "completed"}, want: "unknown"},
		{name: "unverified output failure", exit: &workerExit{CommandID: startID, Status: "unknown", Stopped: true, CleanupUnknown: true},
			outputBlocked: true, replyAccepted: true, want: "unknown"},
		{name: "different launch", exit: &workerExit{CommandID: "previous-start", Status: "stopped", Stopped: true}, want: "unknown"},
		{name: "legacy exit", exit: &workerExit{Status: "stopped", Stopped: true}, want: "unknown"},
		{name: "no exit", want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, root := scriptExecutor(t)
			const execution = "worker-stop-lost-reply"
			const commandID = "stop-command"
			dir := workerDirFor(root, execution)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			sock, cleanupDir, err := workerSockPath(dir)
			if err != nil {
				t.Fatal(err)
			}
			if cleanupDir != "" {
				t.Cleanup(func() { _ = os.RemoveAll(cleanupDir) })
			}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			if err := os.Chmod(sock, 0600); err != nil {
				t.Fatal(err)
			}
			if err := listener.SetDeadline(time.Now().Add(workerControlTimeout)); err != nil {
				t.Fatal(err)
			}
			serverResult := make(chan error, 1)
			go func() {
				serverResult <- func() error {
					conn, err := listener.AcceptUnix()
					if err != nil {
						return err
					}
					defer conn.Close() // Closing without writing models a lost control reply.
					if err := conn.SetDeadline(time.Now().Add(workerControlTimeout)); err != nil {
						return err
					}
					var req workerControlReq
					if err := json.NewDecoder(conn).Decode(&req); err != nil {
						return err
					}
					if req.Action != "stop" || req.CommandId != commandID {
						return fmt.Errorf("unexpected worker control request: %+v", req)
					}
					if tc.exit != nil {
						if err := writeWorkerExit(dir, *tc.exit); err != nil {
							return err
						}
					}
					if tc.replyAccepted {
						return json.NewEncoder(conn).Encode(workerControlResp{Ok: true, Accepted: true})
					}
					return nil
				}()
			}()

			if tc.outputBlocked {
				dir := e.commandDir(execution, "")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "output"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			start := M{"id": startID, "kind": "script", "executionId": execution,
				"payload": M{"command": "fixture"}}
			if _, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", startID, enc(start)); err != nil {
				t.Fatal(err)
			}
			e.live[execution] = &live{
				command: commandOf(enc(start)),
				worker:  &liveWorker{dir: dir, sock: sock},
			}
			stop := M{"id": commandID, "kind": "stop", "executionId": execution}
			if err := e.run(stop); err != nil {
				t.Fatal(err)
			}
			if err := <-serverResult; err != nil {
				t.Fatal(err)
			}
			if tc.exit != nil {
				settle(t, e, execution)
			}
			if tc.outputBlocked && lastReceipt(e, startID) != "failed" {
				t.Fatal("fixture did not fail the run's output collection")
			}
			if err := e.run(stop); err != nil {
				t.Fatal(err)
			}
			var terminal bool
			if err := e.db.QueryRow("SELECT terminal FROM commands WHERE id=?", commandID).Scan(&terminal); err != nil || !terminal {
				t.Fatalf("stop terminal=%v, err=%v", terminal, err)
			}
			rows, err := e.db.Query(`SELECT json_extract(body,'$.status') FROM outbox
				WHERE route='/api/hosts/receipts' AND json_extract(body,'$.commandId')=? ORDER BY rowid`, commandID)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var terminalStatuses []string
			for rows.Next() {
				var status string
				if err := rows.Scan(&status); err != nil {
					t.Fatal(err)
				}
				if status != "accepted" {
					terminalStatuses = append(terminalStatuses, status)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(terminalStatuses, []string{tc.want}) {
				t.Fatalf("stop terminal receipts = %v, want [%s]", terminalStatuses, tc.want)
			}
		})
	}
}
