package main

import (
	"slices"
	"strings"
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
		{"Investigate.", "Fleet report-only investigation. Otherwise reviewed PR with installed evidence.", false},
		{"Use " + pull, "Fleet report-only investigation if no code change is needed. Otherwise reviewed PR with installed evidence.", false},
		{"A reviewed PR is required even if the investigation finds no code change.", "Fleet report-only investigation if no code change is needed. Otherwise reviewed PR with installed evidence.", false},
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
	none := func(phase string) string { return `{"phase":"` + phase + `","state":"no_worktree"}` }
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
		{"no worktree at the exit", `{"outcome":"succeeded","summary":"Done."}`, none("exit"), false},
	} {
		e := rawObject{"report": []byte(c.report), "runHealth": []byte(`{"work":{"state":"observed"},"start":` + observed("start") + `,"last":` + c.last + `}`)}
		if got := noChangeReport(e); got != c.want {
			t.Errorf("%s: a finished run with no change: %t, want %t", c.name, got, c.want)
		}
	}
	// Who judges a no-change result: whoever has the project, a person, a machine login or an agent; never a viewer or a
	// person without the project. That the task's own run may not is checked with the release of a stop.
	project := "fleet"
	member := &Person{Email: "coordinator@example.test", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}}}
	for _, c := range []struct {
		name string
		q    *Request
		want bool
	}{
		{"project member", &Request{person: member}, true},
		{"coordinator machine login", &Request{person: &Person{Email: "site-agents", AccessCommonName: "site-agents", Roles: member.Roles, Grants: member.Grants}}, true},
		{"a bot", &Request{person: member, agent: "bot:pm"}, true},
		{"viewer", &Request{person: &Person{Email: "v@example.test", Roles: []string{"viewer"}, Grants: member.Grants}}, false},
		{"other project", &Request{person: &Person{Email: "o@example.test", Roles: member.Roles, Grants: []personGrant{{Kind: "project", ID: "elsewhere"}}}}, false},
	} {
		if got := maySettleDeliveredResult(c.q, db.Task{ProjectID: &project}, true); got != c.want {
			t.Errorf("%s judges a no-change result: %t, want %t", c.name, got, c.want)
		}
	}
	// Agents press the same buttons as people (fleet.md R7). Only secrets, identity and the owner's choice of an unsealed
	// design stay closed to them; a new "agent": "no" needs the owner's decision.
	if want := []string{"connections_key_add", "connections_token_create", "design_unsealed_select", "hosts_register", "hosts_rotate_secret",
		"local_agent_connect", "service_grant_take", "telegram_link_code"}; !slices.Equal(personOnlyOperations, want) {
		t.Errorf("operations closed to agents: %v, want %v", personOnlyOperations, want)
	}
	// A host without an environment for one project takes the work of the others: it does not refuse starts.
	if !capacityRefusal(missingProjectEnvironmentCause("windows"), "windows has no environment for project cs") ||
		capacityRefusal("host:windows:review-checkout", "No compatible repository checkout on windows") {
		t.Error("a missing project environment counts as a fault of the host, or a missing checkout does not")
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
			InstalledVersion: "v1", CheckedAt: &c.at, DeliveryKey: "key", EvidenceArtifactID: "report", CaptureKey: "capture", VersionTarget: strings.Repeat("a", 40)}
		if got := liveCheckAttestationRefusal(check, liveCheckSubject{key: "key", installedAt: installed, now: now}) == ""; got != c.want {
			t.Errorf("live check %s: proves the task %t, want %t", c.name, got, c.want)
		}
		if liveCheckAttestationRefusal(check, liveCheckSubject{now: now}) == "" {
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

	summary := contract.DailySummaryViewReply{Delivered: contract.DailySummaryDelivered{Count: 1, Rows: []contract.DailySummaryDelivery{{Title: "Invented", NotChecked: ptr(true)}}}}
	for _, text := range []string{dailySummaryHTML(summary), dailySummaryPlain(summary)} {
		if !strings.Contains(text, "No live check configured") || strings.Contains(text, "unproven") {
			t.Errorf("a task without a live check reads %q in the daily summary", text)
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

	t.Run("local usage report and daily summary", func(t *testing.T) {
		lu := buildWorkReportLocalUsage([]string{"2026-12-29", "2026-12-30"}, []db.LocalUsageRangeRow{
			{HostID: "owner-mac", Harness: "claude", Day: "2026-12-30", Model: "claude-opus-4-6", InputTokens: 1200, CacheReadTokens: 5000, CacheWriteTokens: 100, OutputTokens: 300},
			{HostID: "owner-mac", Harness: "codex", Day: "2026-12-30", Model: ""},
		})
		if lu.InputTokens != 1200 || lu.OutputTokens != 300 || len(lu.Rows) != 1 || !slices.Equal(lu.MissingDays, []string{"2026-12-29"}) {
			t.Fatalf("localUsage = %+v", lu)
		}
		rep := workReportOf(workReportIn{
			from: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC), mid: time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC),
			to: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), now: time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC),
			hours: 48, top: 10, th: workReportDefaults, localUsage: lu,
		})
		if rep.Totals.TokensInput != 0 || rep.LocalUsage == nil || rep.LocalUsage.InputTokens != 1200 {
			t.Fatalf("localUsage leaked into Fleet totals or missing: totals=%+v local=%+v", rep.Totals, rep.LocalUsage)
		}
		if !slices.ContainsFunc(rep.Notes, func(s string) bool { return strings.Contains(s, "missing UTC days: 2026-12-29") }) {
			t.Fatalf("missing day note absent: %v", rep.Notes)
		}
		wl := formatDailyWorkLine(db.WorkReportTaskFlowRow{Opened: 4, Closed: 3, OpenAtEnd: 12}, lu)
		sum := contract.DailySummaryViewReply{WorkLine: &wl}
		for _, text := range []string{dailySummaryHTML(sum), dailySummaryPlain(sum)} {
			if !strings.Contains(text, "Tasks: 4 opened, 3 closed, 12 open") || !strings.Contains(text, "local tokens: 1.2k in / 300 out") {
				t.Fatalf("daily summary missing workLine: %q", text)
			}
		}
		unk := formatDailyWorkLine(db.WorkReportTaskFlowRow{Opened: 1, Closed: 0, OpenAtEnd: 5}, buildWorkReportLocalUsage([]string{"2026-12-30"}, nil))
		if !strings.Contains(unk, "local tokens unknown") {
			t.Fatalf("missing local usage did not read unknown: %q", unk)
		}
	})
}
