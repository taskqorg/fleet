package main

import (
	"encoding/json"
	"testing"
)

// Requirement: fleet.md#persistent-bots: a bot conversation whose account changes resumes that account's own native
// thread with the turns since its last run; only an account without a thread of the conversation gets the whole
// transcript.
// Risk: two accounts taking turns on one bot conversation re-send its whole transcript on every change.
func TestBotAccountChangeResumesAccountThread(t *testing.T) {
	run := func(id, binding, native, host string) agentExecution {
		return agentExecution{ID: id, HostID: ptr(host), ProjectID: "fleet", NativeSessionID: native,
			EffectiveAccount: json.RawMessage(`{"binding":"` + binding + `"}`), Dispatch: &agentDispatch{Harness: "codex"}}
	}
	es := []agentExecution{run("e1", "a", "thread-a", "pds"), run("e2", "a", "thread-a", "pds"), run("e3", "b", "thread-b", "pds"), run("e4", "b", "thread-b", "pds"), run("e5", "a", "", "pds")}
	turns := []agentTurn{{executionID: "e1"}, {executionID: "e2"}, {executionID: "e3"}, {executionID: "e4"}, {executionID: "e5"}}
	d := dispatchSpec{Harness: "codex"}

	native, since := botAccountThread(es, turns, "e5", "a", "pds", "fleet", d)
	if native != "thread-a" || len(since) != 3 || since[0].executionID != "e3" {
		t.Fatalf("account a: thread %q, %d turns since", native, len(since))
	}
	// An account new to the conversation, and a thread on another host or of another harness, get the whole transcript.
	if native, _ := botAccountThread(es, turns, "e5", "c", "pds", "fleet", d); native != "" {
		t.Fatalf("new account resumes %q", native)
	}
	if native, _ := botAccountThread(es, turns, "e5", "a", "mac", "fleet", d); native != "" {
		t.Fatalf("other host resumes %q", native)
	}
	if native, _ := botAccountThread(es, turns, "e5", "a", "pds", "fleet", dispatchSpec{Harness: "claude"}); native != "" {
		t.Fatalf("other harness resumes %q", native)
	}
}
