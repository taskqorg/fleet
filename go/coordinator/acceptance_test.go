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
	silent, unconfirmed, broken := good, good, good
	silent.Outcome, unconfirmed.Observation, broken.State = "", "", db.ExecutionStateFailed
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
		{"run that failed", `{}`, report, broken, true, false},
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
		{"https://github.com/taskqorg/fleet/pull/784", `{}`, false},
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
		{"Investigation task with no code change.\nLanding: wait", "", false},
		{"Add the retry button.", "", false},
	} {
		if got := reportOnlyTask(db.Task{ExpectedOutcome: &c.outcome, ResultDestination: &c.destination}); got != c.want {
			t.Errorf("%q, %q settles without a delivery: %t, want %t", c.outcome, c.destination, got, c.want)
		}
	}

	// The runs as stored: runHealth start and last (observed, same head and digest, last phase exit) and the worker
	// report. A finished read reports without a change qualifies; no report, a failed report or a blank summary does not.
	observed := func(phase string) string {
		return `{"head":"618421ea","phase":"` + phase + `","state":"observed","changedFiles":0,"worktreeDigest":"e3b0"}`
	}
	changed := `{"head":"618421ea","phase":"exit","state":"observed","changedFiles":1,"worktreeDigest":"aaaa"}`
	for _, c := range []struct {
		name, report, last string
		want               bool
	}{
		{"T-CBZ-226 and T-FLT-1259 runs", `{"outcome":"succeeded","summary":"No change is needed."}`, observed("exit"), true},
		{"T-FLT-1256 run: final reply only", `null`, observed("exit"), false},
		{"failed report", `{"outcome":"failed","summary":"Blocked."}`, observed("exit"), false},
		{"blank summary", `{"outcome":"succeeded","summary":"  "}`, observed("exit"), false},
		{"worktree changed", `{"outcome":"succeeded","summary":"Done."}`, changed, false},
	} {
		e := rawObject{"report": []byte(c.report), "runHealth": []byte(`{"work":{"state":"observed"},"start":` + observed("start") + `,"last":` + c.last + `}`)}
		if got := noChangeReport(e); got != c.want {
			t.Errorf("%s: a finished run with no change: %t, want %t", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		requirements, outcome string
		change                bool
	}{
		{`{}`, "Fix the guard.", true},
		{`{"resultOnly":true}`, "Fix the guard.", false},
		{`{}`, "Investigation task with no code change.", false},
	} {
		task := db.Task{ExpectedOutcome: &c.outcome, CompletionRequirements: []byte(c.requirements)}
		if _, judge, _ := noChangeJudgement(nil, task, ""); judge {
			t.Errorf("%s: a missing run waits for a judgement", c.outcome)
		}
		req, _ := taskAcceptancePolicy(task)
		if declared := req.ResultOnly || reportOnlyTask(task); declared == c.change {
			t.Errorf("%s %s: declares no change: %t, want %t", c.outcome, c.requirements, declared, !c.change)
		}
	}

	// Who judges a no-change result: a project member's login, also a machine login such as the coordinator's; never a
	// run or conversation or bot (q.agent), a viewer, or a person without the project.
	project := "fleet"
	member := &Person{Email: "coordinator@example.test", Grants: []personGrant{{Kind: "project", ID: project}}}
	for _, c := range []struct {
		name string
		q    *Request
		want bool
	}{
		{"project member", &Request{person: member}, true},
		{"coordinator machine login", &Request{person: &Person{Email: "site-agents", AccessCommonName: "site-agents", Grants: member.Grants}}, true},
		{"the run that reported", &Request{person: member, agent: "execution:6fe1c747"}, false},
		{"a bot", &Request{person: member, agent: "bot:pm"}, false},
		{"viewer", &Request{person: &Person{Email: "v@example.test", Roles: []string{"viewer"}, Grants: member.Grants}}, false},
		{"other project", &Request{person: &Person{Email: "o@example.test", Grants: []personGrant{{Kind: "project", ID: "elsewhere"}}}}, false},
	} {
		if got := mayJudgeNoChange(c.q, db.Task{ProjectID: &project}); got != c.want {
			t.Errorf("%s judges a no-change result: %t, want %t", c.name, got, c.want)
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
		{"not saved yet", file("a", "pending", true), nil, true},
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
		if liveCheckAttestationCounts(check, liveCheckSubject{now: now}) {
			t.Errorf("live check %s proves a task that was never installed", c.name)
		}
	}
	proven := taskProofObservation{id: "good", at: installed, verdict: "proven"}
	failed := taskProofObservation{id: "failed", at: now, verdict: "not_yet_proven"}
	for _, order := range [][]taskProofObservation{{proven, failed}, {failed, proven}} {
		if got := latestTaskProof(order); got != failed {
			t.Errorf("a later failed check lost to %+v", got)
		}
	}

	run, other := "run", "other"
	page := contract.BrowserTargetObservation{TargetId: "dev", ProjectId: "a", ExecutionId: &run, Generation: "g1", ReasonCode: "verified", VerifiedPaths: []string{"/orders"}}
	otherRun, otherProject, oldGrant, noGrant, otherPerson, otherPage := page, page, page, page, page, page
	otherRun.ExecutionId, otherProject.ProjectId, oldGrant.Generation, noGrant.Generation = &other, "b", "g0", ""
	otherPerson.ReasonCode, otherPage.VerifiedPaths = "identity_mismatch", []string{"/settings"}
	for _, c := range []struct {
		name            string
		seen            contract.BrowserTargetObservation
		identity, grant string
		asked           []string // the pages that the task names
		want            bool
	}{
		{"the page of this run", page, "agent@example.test", "g1", []string{"/orders"}, true},
		{"another run", otherRun, "agent@example.test", "g1", []string{"/orders"}, false},
		{"another project", otherProject, "agent@example.test", "g1", []string{"/orders"}, false},
		{"an older grant", oldGrant, "agent@example.test", "g1", []string{"/orders"}, false},
		{"the grant is gone", noGrant, "agent@example.test", "", []string{"/orders"}, false},
		{"another identity", otherPerson, "agent@example.test", "g1", []string{"/orders"}, false},
		{"no identity is set", page, "", "g1", []string{"/orders"}, false},
		{"another page", otherPage, "agent@example.test", "g1", []string{"/orders"}, false},
		{"the task names no page", page, "agent@example.test", "g1", nil, false},
	} {
		requested := map[string][]string{}
		if c.asked != nil {
			requested["dev"] = c.asked
		}
		if got := siteSessionProven([]contract.BrowserTargetObservation{c.seen}, "a", run, []contract.AgentSiteTarget{{Id: "dev", ExpectedIdentity: &c.identity}},
			func(contract.AgentSiteTarget) string { return c.grant }, requested); got != c.want {
			t.Errorf("site check, %s: proves the task %t, want %t", c.name, got, c.want)
		}
	}
}
