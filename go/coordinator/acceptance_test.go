package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// L5 Acceptance: when a finished run or a merged change settles its task. The failures are a task that settles without
// its person, its delivery, its required file or its live check.
func TestAcceptance(t *testing.T) {
	const report, pull = "Internal Fleet diagnostic report", "https://github.com/taskqorg/fleet/pull/783"
	good := db.TaskAcceptanceExecutionRow{Kind: db.ExecutionKindAgentRun, State: db.ExecutionStateSucceeded,
		Observation: db.ObservationConfirmed, Outcome: "succeeded"}
	silent, unconfirmed := good, good
	silent.Outcome, unconfirmed.Observation = "", ""
	for _, c := range []struct {
		name, requirements, destination string
		run                             db.TaskAcceptanceExecutionRow
		projectAllows, want             bool
	}{
		{"diagnostic report", `{}`, report, good, true, true},
		{"a person accepts", `{"acceptance":"human"}`, report, good, true, false},
		{"visual result", `{"visualImpact":"visual"}`, report, good, true, false},
		{"unknown visual impact", `{"visualImpact":"unknown"}`, report, good, true, false},
		{"task asks for a pull request", `{}`, "Reviewed Fleet PR and byte-verified report", good, true, false},
		{"task asks for a live check", `{"liveCheck":"Read back delivery"}`, report, good, true, false},
		{"task switched it off", `{"autoAccept":false}`, report, good, true, false},
		{"project switched it off", `{}`, report, good, false, false},
		{"run without a report", `{}`, report, silent, true, false},
		{"run whose end is not confirmed", `{}`, report, unconfirmed, true, false},
	} {
		task := db.Task{CompletionRequirements: []byte(c.requirements), ResultDestination: &c.destination}
		if got := canAutoAcceptNonPRBotResult(task, c.run, "bot", c.projectAllows); got != c.want {
			t.Errorf("%s: accepted by itself %t, want %t", c.name, got, c.want)
		}
	}

	pr := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 783, URL: pull}
	for _, c := range []struct {
		destination, requirements string
		want                      bool
	}{
		{"", `{}`, true},
		{pull, `{}`, true},
		{"Merged pull request in taskqorg/fleet.", `{}`, true},
		{"Merged pull request in taskqorg/other.", `{}`, false},
		{"Merged pull request in taskqorg/fleet and retained verification evidence", `{}`, false},
		{"Merged pull request in taskqorg/fleet.", `{"customCheck":true}`, false},
	} {
		if got := deliverySuppliesResult(db.Task{ResultDestination: &c.destination, CompletionRequirements: []byte(c.requirements)}, pr); got != c.want {
			t.Errorf("a merge settles %q %s: %t, want %t", c.destination, c.requirements, got, c.want)
		}
	}
	for _, c := range []struct {
		outcome, destination string
		want                 bool
	}{
		{"Investigation task with no code change.", "", true},
		{"Investigation task with no code change.", "The reviewed pull request", false},
		{"Add the retry button.", "", false},
	} {
		if got := reportOnlyTask(db.Task{ExpectedOutcome: &c.outcome, ResultDestination: &c.destination}); got != c.want {
			t.Errorf("%q, %q settles without a delivery: %t, want %t", c.outcome, c.destination, got, c.want)
		}
	}

	file := func(name, state string, required bool) []db.Artifact {
		return []db.Artifact{{Name: name, State: state, Required: required}}
	}
	for _, c := range []struct {
		name         string
		owed, stored []db.Artifact
		want         bool
	}{
		{"stored", file("a", "stored", true), nil, false},
		{"failed", file("a", "failed", true), nil, true},
		{"failed, not required", file("a", "failed", false), nil, false},
		{"failed, saved again", file("a", "failed", true), file("a", "stored", true), false},
		{"failed, another file saved", file("a", "failed", true), file("b", "stored", true), true},
	} {
		if got := unstoredOriginal(c.owed, c.stored); got != c.want {
			t.Errorf("required file %s: blocks the result %t, want %t", c.name, got, c.want)
		}
	}

	installed := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	now := installed.Add(time.Hour)
	for _, c := range []struct {
		name     string
		at       time.Time
		outcome  string
		complete bool
		want     bool
	}{
		{"after the installation", installed.Add(time.Minute), "affirmative", true, true},
		{"before the installation", installed.Add(-time.Minute), "affirmative", true, false},
		{"partial", installed.Add(time.Minute), "partial", true, false},
		{"not complete", installed.Add(time.Minute), "affirmative", false, false},
	} {
		check := db.TaskLiveCheckAttestation{Outcome: c.outcome, Complete: c.complete, RecordedBy: "a@example.test", Observed: "o",
			InstalledVersion: "v1", CheckedAt: &c.at}
		if got := liveCheckAttestationCounts(check, liveCheckSubject{installedAt: installed, now: now}); got != c.want {
			t.Errorf("live check %s: proves the task %t, want %t", c.name, got, c.want)
		}
	}
	proven := taskProofObservation{id: "good", at: installed, verdict: "proven"}
	failed := taskProofObservation{id: "failed", at: now, verdict: "not_yet_proven"}
	for _, order := range [][]taskProofObservation{{proven, failed}, {failed, proven}} {
		if got := latestTaskProof(order); got != failed {
			t.Errorf("a later failed check lost to %+v", got)
		}
	}

	identity, run := "agent@example.test", "run"
	targets := []contract.AgentSiteTarget{{Id: "dev", ExpectedIdentity: &identity}}
	current := func(contract.AgentSiteTarget) string { return "g1" }
	for _, c := range []struct {
		name string
		o    contract.BrowserTargetObservation
		want bool
	}{
		{"the page of this run", contract.BrowserTargetObservation{}, true},
		{"another run", contract.BrowserTargetObservation{ExecutionId: ptr("other")}, false},
		{"another project", contract.BrowserTargetObservation{ProjectId: "b"}, false},
		{"an older grant", contract.BrowserTargetObservation{Generation: "g0"}, false},
		{"another identity", contract.BrowserTargetObservation{ReasonCode: "identity_mismatch"}, false},
		{"another page", contract.BrowserTargetObservation{VerifiedPaths: []string{"/settings"}}, false},
	} {
		o := c.o
		o.TargetId, o.ProjectId, o.Generation, o.ReasonCode = "dev", firstString(o.ProjectId, "a"), firstString(o.Generation, "g1"), firstString(o.ReasonCode, "verified")
		if o.ExecutionId == nil {
			o.ExecutionId = &run
		}
		if o.VerifiedPaths == nil {
			o.VerifiedPaths = []string{"/orders"}
		}
		if got := siteSessionProven([]contract.BrowserTargetObservation{o}, "a", run, targets, current, map[string][]string{"dev": {"/orders"}}); got != c.want {
			t.Errorf("site check, %s: proves the task %t, want %t", c.name, got, c.want)
		}
	}
}
