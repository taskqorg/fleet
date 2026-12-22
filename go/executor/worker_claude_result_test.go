package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A final native Claude result records the harness outcome. The worker must still settle the leader and its owned
// descendants. A leader that exits by itself keeps its own exit status. A leader still alive when the grace ends
// is ended by the worker, and the run then takes the outcome its result stated: an unknown outcome here made the
// coordinator abandon finished turns (production, 2026-12-14). Reproduces the stall in which the result was
// recorded while the run stayed live: the leader lingered, or exited while a descendant held stdout open.
func TestWorkerClaudeFinalResultSettlement(t *testing.T) {
	const result = `printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"ok"}'` + "\n"
	for _, tc := range []struct {
		name, after, want string
	}{
		{"descendant holds stdout after clean exit", "sleep 60 &\nexit 0\n", "completed"},
		{"descendant holds stdout after nonzero exit", "sleep 60 &\nexit 3\n", "failed"},
		{"error result, descendant holds stdout", "ERR sleep 60 &\nexit 1\n", "failed"},
		{"error result, lingering leader is torn down", "ERR sleep 60\n", "failed"},
		{"lingering leader is torn down, the result's outcome stands", "sleep 60\n", "completed"},
		{"lingering leader with a background child is torn down", "sleep 60 &\nsleep 60\n", "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // each case owns its executor, journal and worker process
			e, root := scriptExecutor(t)
			defer e.db.Close()
			const execution, cid, sid = "claude-final-result", "start", "session"
			dir := e.commandDir(sid, "")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			harness := filepath.Join(dir, "fake-claude")
			body := result + tc.after
			if rest, ok := strings.CutPrefix(tc.after, "ERR "); ok {
				body = strings.Replace(result, `"is_error":false`, `"is_error":true`, 1) + rest
			}
			if err := os.WriteFile(harness, []byte("#!/bin/sh\nread -r user\n"+body), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := newCmd(harness, dir)
			command := typedCommand(M{"id": cid, "executionId": execution, "sessionId": sid, "kind": "start", "payload": M{"harness": "claude"}})
			if err := e.launch(execution, cid, sid); err != nil {
				t.Fatal(err)
			}
			l, err := e.spawnWorker(command, workerSpec{
				Kind: "harness", Execution: execution, CommandId: cid, Session: sid,
				DataDir: root, Dir: dir, Work: dir, Root: dir, Harness: "claude", NativeInput: "task\n",
				CmdPath: cmd.Path, CmdArgs: cmd.Args, CmdDir: cmd.Dir,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			e.live[execution] = l
			t.Cleanup(func() { _ = workerStop(l.worker.sock, "") })
			start := time.Now()
			for { // the worker's shutdown grace (5 s, 750 ms in the test binary) can outlast what settle allows
				if err := e.tick(); err != nil {
					t.Fatal(err)
				}
				if _, ok := e.live[execution]; !ok {
					break
				}
				if time.Since(start) > 30*time.Second {
					t.Fatal("run did not settle after its final result")
				}
				time.Sleep(25 * time.Millisecond)
			}
			if got := lastReceipt(e, cid); got != tc.want {
				t.Fatalf("receipt = %q, want %q", got, tc.want)
			}
		})
	}
}
