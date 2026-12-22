package main

import (
	"testing"
)

// Own test O11: stop ends a running agent, with one real worker.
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
