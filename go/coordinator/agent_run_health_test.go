package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

func runWorkSample(phase, head, digest string) *contract.WorktreeObservation {
	return &contract.WorktreeObservation{Phase: phase, State: "observed", Head: &head, WorktreeDigest: &digest, ChangedFiles: new(int64)}
}

// Retained production runs predate worktree sampling. Reconstruct the supplied
// unchanged Windows state and use the recorded Fleet errors and ordinary exits.
func TestRunWorkDecemberReplay(t *testing.T) {
	rules := shippedGapRules(t)
	const read = "Fleet read could not complete. Retry the read."
	const delegation = "Coordinator rejected delegation: Director fleet-machine-tight is not a person of this project."
	for _, tc := range []struct {
		name, tool, output string
		repeats            int
		wantGap            bool
	}{
		{"T-FLT-764", "commandExecution", "FAIL tests/ui/example.test.ts\nAssertionError", 17, false},
		{"Windows Codex at 10:46:16, 3 calls", "execution_status", read, 3, true},
		{"Windows Codex at 10:46:16, 6 calls", "task_get", read, 5, true},
		{"Windows Codex at 10:50:42", "execution_status", read, 7, true},
		{"Windows Codex at 10:50:47", "execution_status", read, 6, true},
		{"C-FLT-1465 at 02:17:45, failed", "session_view", read, 2, true},
		{"C-FLT-592 at 02:17:43, failed", "session_view", read, 3, true},
		{"Codex, repeated director rejection", "session_start", delegation, 2, true},
		{"P-1920 closed problem_update race", "problem_update", `{"error":"Coordinator rejected delegation","message":"The problem is closed","statusCode":409}`, 2, false},
		{"problem_update owner refusal", "problem_update", `{"error":"Coordinator rejected delegation","message":"Only the problem's owner bot or the owner acts on it","statusCode":403}`, 2, true},
		{"problem_update unrelated 409", "problem_update", `{"error":"Coordinator rejected delegation","message":"Resolve the task blocker. Fleet clears the stall when it observes recovery.","statusCode":409}`, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class, _, ok := rules.classify(gapFailure{Source: "agent", Tool: tc.tool, Text: tc.output})
			if got := ok && liveGapClass(class) && liveGapRepeated(tc.repeats); got != tc.wantGap {
				t.Fatalf("gap %q repeated %d times: alert=%v", class, tc.repeats, got)
			}
		})
	}
	for _, name := range []string{"T-FLT-750", "T-FLT-754"} {
		t.Run(name, func(t *testing.T) {
			var h runHealth
			head, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
			h.observe(runWorkSample("start", head, digest), 1000)
			h.CommitClaim = true
			if got := h.observe(runWorkSample("turn", head, digest), 2000); got != "commit" {
				t.Fatalf("no commit mismatch: %q", got)
			}
			h.observe(runWorkSample("exit", head, digest), 3000)
			if !h.emptyExit() {
				t.Fatal("unchanged worktree yielded a deliverable")
			}
		})
	}
}

// Only a defect-class placement cause marks a wait as needing a fix: every
// registered code, by its class.
func TestPlacementDefectWait(t *testing.T) {
	defects := 0
	for _, def := range refusalRegistryList {
		want := def.Class == ClassDefect
		if want {
			defects++
		}
		if got := placementDefectCode(def.Code); got != want {
			t.Errorf("placementDefectCode(%s) = %v, want %v (class %s)", def.Code, got, want, def.Class)
		}
	}
	if defects == 0 {
		t.Fatal("no defect-class refusal codes registered")
	}
}

// The defect rule reads the same routes as the stall: no route at all needs a
// fix, and a held continuation home is the only route that counts. The held
// case is tested here, not through dispatchRun: the fixture has no executor
// that keeps a conversation home across turns, so dispatchChoice never holds one.
func TestPlacementDefectWaitRoutes(t *testing.T) {
	defect := func(host string) *candidate {
		return &candidate{Host: host, Cause: "host:" + host + ":start-access", Skipped: host + " lacks start-access-v1"}
	}
	offline := &candidate{Host: "other", Cause: "host:other:offline", Skipped: "other is offline"}
	if !placementDefectWait(nil) {
		t.Error("no candidate is not a defect wait")
	}
	home := defect("home")
	home.isHome = true
	cs := []*candidate{offline, home}
	_, _, held := dispatchChoice(cs)
	if held != home {
		t.Fatalf("dispatchChoice held %v, want the home", held)
	}
	if !placementDefectWait(stallCandidates(cs, held)) {
		t.Error("a held home refused for a defect is not a defect wait")
	}
	if placementDefectWait(stallCandidates(cs, nil)) {
		t.Error("an offline route counts as a defect wait")
	}
}
