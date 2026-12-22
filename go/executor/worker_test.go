package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// Own test O11: stop ends a running agent, with one real worker. A stop after the end reads that end from the journal: a
// confirmed one is stopped, an unconfirmed one stays unknown, because its processes may be alive (T-FLT-1250).
func TestWorkerStopOverSocket(t *testing.T) {
	e, root := scriptExecutor(t)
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
	late := func(id, execution, want string) {
		t.Helper()
		if err := e.run(M{"id": id, "executionId": execution, "sessionId": "w3-sess", "kind": "stop", "payload": M{}}); err != nil {
			t.Fatal(err)
		}
		if got := lastReceipt(e, id); got != want {
			t.Fatalf("late stop receipt = %q, want %s", got, want)
		}
	}
	late("w3-late", "w3-exec", "stopped")

	if err := e.run(M{"id": "w3-lost", "executionId": "w3-dead", "sessionId": "w3-sess", "kind": "script", "payload": M{"command": `sleep 30`}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(workerDirFor(root, "w3-dead"), "worker.pid"))
	pid, perr := strconv.Atoi(string(b))
	if err := errors.Join(err, perr); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	settle(t, e, "w3-dead")
	late("w3-late-dead", "w3-dead", "unknown")
}
