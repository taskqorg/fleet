package main

import (
	"strings"
	"testing"
)

// Requirement: an agent failure records its cause on the execution: the preparation reason, a protocol failure, or a
// non-zero exit with the last stderr line. Risk: Claude runs on owner-mac failed with no reason anywhere (2026-11-11,
// Lab experiment 5e9021a4: "connection-missing" was dropped).
func TestEventProblem(t *testing.T) {
	for _, c := range []struct {
		kind string
		data doc
		want string
	}{
		{"preparation.failed", doc{"reason": "connection-missing"}, "preparation failed: connection-missing"},
		{"protocol.failed", doc{"error": "ACP EOF before terminal outcome; no replay"}, "harness protocol failed: ACP EOF before terminal outcome; no replay"},
		{"protocol.failed", doc{"error": "native resume failed before the turn started", "reason": "thread/resume rejected by Codex (RPC -32603)", "resumeRejected": true,
			"detail": "Internal  error:\n" + strings.Repeat("x", 300)},
			"harness protocol failed: thread/resume rejected by Codex (RPC -32603): Internal error: " + strings.Repeat("x", 180-3-len("Internal error: ")) + "..."},
		{"process.closed", doc{"exitCode": 1.0, "stderrTail": "warming up\nError: model not available\n"}, "harness exited 1: Error: model not available"},
		{"process.closed", doc{"exitCode": 0.0}, ""},
		{"setup", doc{"ok": true}, ""},
	} {
		if got := eventProblem(c.kind, c.data, false); got != c.want {
			t.Errorf("%s: got %q want %q", c.kind, got, c.want)
		}
	}
	// A pipeline script step's exit is the script's own failure: never the agent-crash cause ("update the agent on the
	// host"), and its stderr says why. Risk: 2026-11-25 three avatar-make request steps failed on a missing input file and
	// Live told the owner the agent program crashed.
	if got := eventProblem("process.closed", doc{"exitCode": 1.0, "stderrTail": "Traceback\nFileNotFoundError: binding.json\n"}, true); got != "script exited 1: FileNotFoundError: binding.json" {
		t.Errorf("script exit: got %q", got)
	}
}
