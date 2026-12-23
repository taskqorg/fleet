package main

import (
	"slices"
	"strings"
	"testing"

	"fleet/coordinator/db"
)

// L3 Merge gate: a merge needs a pass of an independent reviewer on the exact head and a task that nobody stopped. The
// failures are a change that merges without a passing review and a stopped task that merges.
func TestMergeGate(t *testing.T) {
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	report := func(head, verdict string) string { return "head_sha: " + head + "\n\n## Verdict\n\n" + verdict + "\n" }
	for _, c := range []struct {
		name, report string
		want         bool
	}{
		{"pass", report(head, "Pass"), true},
		{"pass with emphasis and a reason", "**head_sha:** `" + head + "`\n\n## **Verdict**\n\n**Pass** — no findings.\n", true},
		{"pass in the heading", "head_sha: " + head + "\n\n## Verdict: Pass\n", true},
		{"pass in a structured reply", string(jsonBytes(doc{"report": report(head, "Pass")})), true},
		{"fail", report(head, "Fail: drops a check, although other checks Pass"), false},
		{"fail in a structured reply", string(jsonBytes(doc{"report": report(head, "Fail: F1")})), false},
		{"pass of another head", report(other, "Pass. Candidate "+head+" is named elsewhere."), false},
		{"pass with reservations", report(head, "Pass with nits."), false},
		{"no verdict section", "head_sha: " + head + "\n\nPass appears here.\n", false},
		{"fail after a quoted pass", "```\n" + report(head, "Pass") + "```\n" + report(head, "Fail"), false},
	} {
		if err := passingReview(reviewReportText(c.report), head); (err == nil) != c.want {
			t.Errorf("review, %s: %v, want a pass %t", c.name, err, c.want)
		}
		if got := passingRepublishReview(reviewReportText(c.report), head); got != c.want {
			t.Errorf("review for a republish, %s: %t, want a pass %t", c.name, got, c.want)
		}
		_, verdict := reviewVerdict(reviewReportText(c.report))
		if got, want := strings.Contains(reviewResultText(ptr("report"), verdict, nil), reviewClosingRule), strings.HasPrefix(c.name, "fail"); got != want {
			t.Errorf("result message, %s: closing rule %t, want %t", c.name, got, want)
		}
	}
	for stored, result := range map[bool]string{true: reviewResultText(ptr("report"), reviewFail, nil), false: reviewResultText(nil, "", nil)} {
		text := wakeText("Fleet: your session", "s", " (reviewer)", "e", "completed", "", result, stored)
		if n := strings.Count(text, "Read it with"); n != 1 || wakeResult(text, "e") != "e: completed."+result {
			t.Errorf("wake with a stored result %t names %d places to read, result %q", stored, n, wakeResult(text, "e"))
		}
	}
	if got := reviewResultText(nil, reviewFail, nil); strings.Contains(got, reviewClosingRule) {
		t.Errorf("a missing report carries the closing rule: %q", got)
	}
	// The second failed review in a row names both reports and what the reviewer said of the first one's findings.
	marks := reviewEarlierFindings(report(head, "Fail: F1") + "\nF1: not fixed: the second entry point\n- **F2** closed\nF3 new case\nF4 [code] -: a new one\n```\nF5 closed\n```\n" +
		"F6 — not fixed\nF7 [code]: not fixed: still there\nF8: closed tabs stay open\nF9 [code] -: new case handling is missing\nF10: closed by abc123\n1. F11 closed\nF12 closed tabs stay open\n")
	if want := []string{"F1 not fixed", "F2 closed", "F3 new case", "F6 not fixed", "F7 not fixed", "F10 closed", "F11 closed"}; !slices.Equal(marks, want) {
		t.Errorf("earlier findings %v, want %v", marks, want)
	}
	fails := []db.TaskReviewFailsRow{{ArtifactID: "first"}, {ArtifactID: "second", EarlierFindings: marks}}
	for n, want := range map[int]bool{1: false, 2: true} {
		got := reviewResultText(ptr("second"), reviewFail, fails[:n])
		if strings.Contains(got, "first, second") != want || strings.Contains(got, "places of one mistake") != want {
			t.Errorf("%d failed reviews in a row: %q", n, got)
		}
	}
	for session, want := range map[string]bool{"writer": false, "reviewer": true, "": false} {
		if got := independentReviewIdentity(agentExecution{ID: "x", SessionID: session}, "", "writer"); got != want {
			t.Errorf("review from session %q: independent %t, want %t", session, got, want)
		}
	}
	for _, c := range []struct {
		name string
		task db.Task
		want bool
	}{
		{"working", db.Task{State: db.TaskStateInProgress}, false},
		{"waiting for its result", db.Task{State: db.TaskStateWaiting, WaitReason: ptr(awaitingResult)}, false},
		{"paused", db.Task{State: db.TaskStatePaused}, true},
		{"held", db.Task{State: db.TaskStateInProgress, HeldBy: ptr("a@example.test")}, true},
		{"finished outside Fleet", db.Task{State: db.TaskStateWaiting, WaitReason: ptr(finishingOutsideFleet + " (owner a@example.test)")}, true},
	} {
		if got := taskStopped(c.task); got != c.want {
			t.Errorf("task, %s: stopped %t, want %t", c.name, got, c.want)
		}
	}
	// The stop of a merge that already waits at the forge is sent, and sent again until it succeeds.
	for _, c := range []struct {
		requested, attempts int64
		status              string
		want                bool
	}{{0, 0, "", false}, {7, 0, "", true}, {7, 1, "started", false}, {7, 1, "completed", false}, {7, 1, "failed", true}, {7, mergeStopFastTries, "failed", true}} {
		if got, _ := mergeStopStep(c.requested, c.attempts, c.status); got != c.want {
			t.Errorf("stop request %d after %d tries, last %q: sent %t, want %t", c.requested, c.attempts, c.status, got, c.want)
		}
	}
}
