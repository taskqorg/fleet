package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// L4 Delivery recovery: from the facts of a change, wait, wake the author with the true reason, or open a Problem for CI
// that hangs. The failures are a change that nobody wakes, a wake while CI still works, and a wake for an old head.
func TestDeliveryRecovery(t *testing.T) {
	// Replay the routing fields of T-SMN-132's stored execution rows through the coordinator's decoder.
	failed := db.Execution{State: db.ExecutionStateFailed, Observation: db.ObservationConfirmed, HostID: ptr("windows"),
		Data: []byte(`{"error":"out of memory","dispatch":{},"oomFree":18382036992,"oomRetryStarted":true}`)}
	run, err := executionAs[agentExecution](failed)
	if err != nil || run.Dispatch == nil || run.Error != contract.RunOutOfMemory || !run.OOMRetryStarted {
		t.Fatalf("stored OOM execution did not decode: %v", err)
	}
	t.Log("stored execution with oomFree loaded")
	if _, err := automaticOOMRetry(&run, true); err == nil {
		t.Error("an already used OOM retry can start again")
	}
	refused := db.Execution{State: db.ExecutionStateFailed, Observation: db.ObservationConfirmed,
		Data: []byte(`{"dispatch":{"oomRetry":{"free":18382036992,"host":"windows"}}}`)}
	retry, err := executionAs[dispatchExecution](refused)
	if err != nil || retry.Dispatch == nil || retry.Dispatch.OOMRetry == nil || !retry.Dispatch.OOMRetry.excludes("windows") {
		t.Fatalf("stored retry with the old free field did not decode or exclude windows: %v", err)
	}
	t.Log("stored dispatch with oomRetry.free loaded and excludes windows")
	failed.Data = []byte(`{"error":"out of memory","dispatch":{}}`)
	run, err = executionAs[agentExecution](failed)
	if err != nil {
		t.Fatal(err)
	}
	if route, err := automaticOOMRetry(&run, true); err != nil || route == nil || !route.excludes("windows") {
		t.Errorf("OOM without a saved memory figure must allow recovery away from windows: %v", err)
	}

	t.Run("a scoped work report hides raw placement details from its broad director", func(t *testing.T) {
		q := &Request{person: &Person{Owner: true}}
		const raw = "invented private host at /invented/account"
		if out := workReportWait(q, raw); out != raw {
			t.Errorf("ordinary broad report changed its reason: %q", out)
		}
		q.checkProject = "fleet"
		if out := workReportWait(q, raw); out != "Waiting for an eligible host" || workReportWait(q, "") != "" {
			t.Errorf("scoped report reason was not scrubbed: %q", out)
		}
	})
	t.Run("a scoped publishing receipt with no local source adds no anonymous costs", func(t *testing.T) {
		in := workReportIn{projectCheck: true, prRuns: []db.WorkReportPrRunsRow{{ProjectID: "fleet", Number: 42, ExecutionID: "publisher"}}}
		linked := workLinkedPrs(in)["fleet"]
		if len(linked.sources) != 0 || linked.prs[42] == nil || !linked.prs[42].executions["publisher"] {
			t.Errorf("a publishing receipt was misattributed or lost: %+v", linked)
		}
	})
	t.Run("work report check cannot call unrelated operations", func(t *testing.T) {
		named := &deliveryCheckSession{Reads: []string{workReportOperation}}
		for _, name := range []string{workReportOperation, "worker_done"} {
			if !workReportCheckOp(named, name) {
				t.Errorf("refused the named check operation %s", name)
			}
		}
		for _, name := range []string{"analytics_query", "analytics_series", "telemetry_query", "fplan_get", "problem_get", "site_call", "task_update", "session_transition", "message_send"} {
			if workReportCheckOp(named, name) {
				t.Errorf("admitted unrelated operation %s", name)
			}
			if !workReportCheckOp(nil, name) {
				t.Errorf("changed checks unrelated to the work report for %s", name)
			}
		}
	})
	t.Run("work report receipt requires complete source coverage", func(t *testing.T) {
		start := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
		whole := workReportIn{delivery: true, from: start, to: start.Add(2 * time.Hour), deliveryFrom: "2026-12-30", refreshedAt: "2026-12-30T08:00:00Z"}
		if reason := workReportCoverageRefusal(whole); reason != "" {
			t.Errorf("a complete zero-event window was refused: %s", reason)
		}
		for _, change := range []func(*workReportIn){
			func(in *workReportIn) { in.delivery = false },
			func(in *workReportIn) { in.deliveryRowsMissing = true },
			func(in *workReportIn) { in.prRunsMissing = true },
			func(in *workReportIn) { in.deliveryFrom = "2026-12-31" },
			func(in *workReportIn) { in.refreshedAt = "2026-12-30T07:59:59Z" },
			func(in *workReportIn) { in.runs = []db.WorkReportRunsRow{{Kind: "agent_run", HasTotals: false}} },
		} {
			partial := whole
			change(&partial)
			if reason := workReportCoverageRefusal(partial); reason == "" {
				t.Error("missing source data was treated as complete")
			}
		}
	})
	t.Run("work report receipt rejects a different binding", func(t *testing.T) {
		at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		installed := at.Add(-5 * time.Minute)
		from, to := at.Add(-25*time.Hour), at.Add(-24*time.Hour)
		stamp := func(at time.Time) *string { return ptr(at.Format(time.RFC3339Nano)) }
		check := telemetryCheck{execution: "run-a", project: "fleet", task: "task-a", key: "check-a", director: "director-a",
			subject: liveCheckSubject{key: "install-a", checkKey: "check-a", taskID: "task-a", projectID: "fleet", installedAt: installed, now: at.Add(time.Second),
				delivery: deliveryMergedPR{Release: "release-a", HeadSHA: "head-a", MergeSHA: "merge-a"}}}
		row := db.TelemetryCheckRead{ID: "receipt-a", ExecutionID: check.execution, ProjectID: check.project, TaskID: check.task, CheckKey: check.key, ObservedAt: at}
		facts := telemetryMeasurementFacts{Director: check.director, InstallationBinding: check.subject.key,
			TelemetryMeasurement: contract.TelemetryMeasurement{Operation: workReportOperation, Unit: workReportCheckUnit, Count: 1, Complete: true,
				From: stamp(from), To: stamp(to), ObservedAt: stamp(at), CheckKey: &check.key, InstalledAt: stamp(installed),
				Release: ptr("release-a"), HeadSha: ptr("head-a"), MergeSha: ptr("merge-a")}}
		claim := workReportClaim{id: row.ID, from: from, to: to}
		if reason := workReportReceiptMismatch(row, facts, check, claim); reason != "" {
			t.Errorf("valid receipt for a past window: %s", reason)
		}
		for _, tc := range []struct {
			name   string
			change func(*db.TelemetryCheckRead, *telemetryMeasurementFacts, *telemetryCheck, *workReportClaim)
		}{
			{"execution", func(r *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.ExecutionID = "run-b"
			}},
			{"task", func(r *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.TaskID = "task-b"
			}},
			{"project", func(r *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.ProjectID = "other"
			}},
			{"director", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.Director = "other"
			}},
			{"key", func(r *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.CheckKey = "other"
			}},
			{"row key copy", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.CheckKey = ptr("other")
			}},
			{"installation", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.InstallationBinding = "install-b"
			}},
			{"reinstall same head", func(_ *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, c *telemetryCheck, _ *workReportClaim) {
				c.subject.installedAt = at.Add(time.Second)
			}},
			{"release", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.Release = ptr("release-b")
			}},
			{"head", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.HeadSha = ptr("head-b")
			}},
			{"merge", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.MergeSha = ptr("merge-b")
			}},
			{"observation before installation", func(r *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.ObservedAt = installed.Add(-time.Second)
				f.ObservedAt = stamp(r.ObservedAt)
			}},
			{"observation time mismatch", func(r *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.ObservedAt = at.Add(time.Second)
			}},
			{"from", func(_ *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, c *workReportClaim) {
				c.from = from.Add(time.Second)
			}},
			{"to", func(_ *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, c *workReportClaim) {
				c.to = to.Add(time.Second)
			}},
			{"partial", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.Complete = false
			}},
			{"telemetry", func(_ *db.TelemetryCheckRead, f *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				f.Operation = "telemetry_trace"
			}},
			{"unexpected sample", func(r *db.TelemetryCheckRead, _ *telemetryMeasurementFacts, _ *telemetryCheck, _ *workReportClaim) {
				r.Sample = ptr("{}")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, f, c, reported := row, facts, check, claim
				tc.change(&r, &f, &c, &reported)
				if reason := workReportReceiptMismatch(r, f, c, reported); reason == "" {
					t.Error("accepted a receipt that did not match the check")
				}
			})
		}
		line := "Work report receipt: " + row.ID + " " + *stamp(from) + " " + *stamp(to)
		if decoded, ok := workReportClaimOf(line); !ok || decoded.id != row.ID || !decoded.from.Equal(from) || !decoded.to.Equal(to) {
			t.Errorf("cannot read a valid claim: %+v", decoded)
		}
		for _, text := range []string{"", line + "\n" + line, "Work report receipt: receipt-a now now", line + " added"} {
			if _, ok := workReportClaimOf(text); ok {
				t.Errorf("accepted an invalid or repeated receipt claim: %q", text)
			}
		}
	})
	t.Run("nonvisual work report gap preserves all prerequisites", func(t *testing.T) {
		report := "Missing capability: tool:analytics_work_report"
		browser := "Missing capability: tool:project-browser"
		task := db.Task{CompletionRequirements: jsonBytes(map[string]string{"visualImpact": "nonvisual"})}
		for _, summary := range []string{report + "\n" + browser, browser + "\n" + report} {
			if got := deliveryWorkReportGap(task, summary); got != "analytics_work_report, project-browser" {
				t.Errorf("gap %q: missing %q", summary, got)
			}
			if reads := deliveryRoleReads(task, summary); len(reads) != 0 {
				t.Errorf("unqualified mixed gap was admitted: %v", reads)
			}
		}
		if got := deliveryWorkReportGap(task, browser); got != "" {
			t.Errorf("browser-only gap was treated as a work report: %q", got)
		}
		task.CompletionRequirements = jsonBytes(map[string]string{"visualImpact": "visual"})
		if got := deliveryWorkReportGap(task, report); got != "" {
			t.Errorf("visual gap was treated as nonvisual: %q", got)
		}
		for _, impact := range []string{"visual", "minor-ui"} {
			task.CompletionRequirements = jsonBytes(map[string]string{"visualImpact": impact})
			for _, summary := range []string{report + "\n" + browser, browser + "\n" + report} {
				if got := deliveryWorkReportGap(task, summary); got != "analytics_work_report, project-browser" {
					t.Errorf("%s mixed gap lost prerequisites: %q", impact, got)
				}
			}
		}
	})
	t.Run("work report scope is the authorized check task project", func(t *testing.T) {
		allowed := &Person{Owner: true}
		for _, tc := range []struct {
			name    string
			q       Request
			want    string
			refused bool
		}{
			{name: "ordinary Hub read", q: Request{hubProject: "hub"}, want: "hub"},
			{name: "named check", q: Request{checkProject: "fleet", checkWorkReport: true, person: allowed, agentRunProject: "fleet", agentRunTask: "task"}, want: "fleet"},
			{name: "unnamed read", q: Request{checkProject: "fleet", person: allowed, agentRunProject: "fleet", agentRunTask: "task"}, refused: true},
			{name: "missing task binding", q: Request{checkProject: "fleet", checkWorkReport: true, person: allowed, agentRunProject: "fleet"}, refused: true},
			{name: "run project mismatch", q: Request{checkProject: "fleet", checkWorkReport: true, person: allowed, agentRunProject: "specq", agentRunTask: "task"}, refused: true},
			{name: "off-project Hub argument", q: Request{checkProject: "fleet", checkWorkReport: true, person: allowed, agentRunProject: "fleet", agentRunTask: "task", hubProject: "specq"}, refused: true},
			{name: "revoked access", q: Request{checkProject: "fleet", checkWorkReport: true, person: &Person{}, agentRunProject: "fleet", agentRunTask: "task"}, refused: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := workReportProject(&tc.q)
				if (err != nil) != tc.refused || deref(got) != tc.want {
					t.Errorf("project %q, err %v, want %q (refused %t)", deref(got), err, tc.want, tc.refused)
				}
			})
		}
	})
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	ended := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC) // the run ended and its change was ready
	at := func(minutes int) time.Time { return ended.Add(time.Duration(minutes) * time.Minute) }
	type facts = deliveryRecoveryObservation
	absent, cancelled := []string{"check"}, []deliveryCancelledCheck{{"check", "https://forge.test/job/2"}}
	for _, c := range []struct {
		name     string
		minutes  int // from the end of the run to this read
		o        facts
		reviewed bool
		want     deliveryRecoveryCode
		stalled  bool
	}{
		{"draft", 180, facts{draft: true}, false, deliveryDraft, false},
		{"conflict with the target", 5, facts{rebase: true, mergeState: "dirty"}, true, deliveryRebase, false},
		{"required check failed while another runs", 5, facts{check: "go", running: true}, false, deliveryCheckFailed, false},
		{"required check cancelled", 5, facts{cancelledChecks: cancelled}, true, deliveryCheckCancelled, false},
		{"required check cancelled while another runs", 59, facts{cancelledChecks: cancelled, running: true}, true, "", false},
		{"required check cancelled while another hangs", 60, facts{cancelledChecks: cancelled, running: true}, true, deliveryCheckCancelled, true},
		{"checks run", 59, facts{running: true}, false, "", false},
		{"checks hang", 60, facts{running: true}, false, "", true},
		{"checks started again a while after the run", 180, facts{running: true, pendingSince: at(165)}, false, "", false},
		{"in the merge queue", 59, facts{queued: true}, true, "", false},
		{"stuck in the merge queue", 90, facts{queued: true}, true, "", true},
		{"green without a review", 5, facts{}, false, deliveryReview, false},
		{"green, reviewed and not merging", 5, facts{mergeState: "clean"}, true, deliveryMerge, false},
		{"required CI not started yet", 9, facts{absentCI: absent}, true, "", false},
		{"required CI never started", 11, facts{absentCI: absent}, true, deliveryCheckFailed, false},
		{"required CI waits for a check that runs", 11, facts{absentCI: absent, headCIRunning: true, headCISince: at(1)}, true, "", false},
		{"required CI waits for a check that just ended", 11, facts{absentCI: absent, headCIEndedAt: at(10)}, true, "", false},
		{"required CI waits for a check that hangs", 75, facts{absentCI: absent, headCIRunning: true, headCISince: at(1)}, true, "", true},
		{"required CI never started after its wake", 75, facts{absentCI: absent}, true, deliveryCheckFailed, true},
	} {
		o := c.o
		o.head, o.url, o.readAt, o.requiredCIComplete = head, "https://forge.test/pull/7", at(c.minutes), true
		ready := db.DeliveryCIWorkersRow{Head: head, ReadyAt: pgtype.Timestamptz{Time: ended, Valid: true}, ReadyObserved: true}
		o.missingCI = missingRequiredCI(ready, o, o.readAt, "/checks")
		work := o.work(c.reviewed)
		latest := db.TaskAcceptanceExecutionRow{EndedAt: &ended}
		if len(o.cancelledChecks) > 0 && o.cancelledCheckWaits(latest) {
			work = deliveryRecoveryWork{}
		}
		_, _, stalled := ciPendingStall(o, latest)
		if work.code != c.want || stalled != c.stalled {
			t.Errorf("%s: wake %q, Problem %t; want %q, %t", c.name, work.code, stalled, c.want, c.stalled)
		}
		if c.o.absentCI != nil && c.want != "" && !strings.Contains(work.evidence, "Missing: check") {
			t.Errorf("%s: the wake does not name the check: %q", c.name, work.evidence)
		}
	}
	// Fleet's go check exists only after its parts have ended: a running part is running CI.
	if _, running := ciGoPartsRunning([]deliveryGitHubCheck{{ID: 1, Name: "go", Head: head, Status: "completed"},
		{ID: 2, Name: "go-test", Head: head, Status: "in_progress"}}, head); !running {
		t.Error("a running part of go is not seen")
	}

	// A newer or merged head ends the failure of the older one; anything else keeps it.
	for _, c := range []struct {
		name string
		o    changeObservation
		want bool
	}{
		{"a newer head", changeObservation{other, contract.DeliveryStagePrOpen, true, at(1)}, true},
		{"merged", changeObservation{other, contract.DeliveryStageMerged, false, ended}, true},
		{"the failed head", changeObservation{head, contract.DeliveryStagePrCi, true, at(1)}, false},
		{"a head read before the failure", changeObservation{other, contract.DeliveryStagePrCi, true, ended}, false},
		{"closed without a merge", changeObservation{other, "", false, at(1)}, false},
	} {
		if got := c.o.supersedesFailedHead(head, ended); got != c.want {
			t.Errorf("%s: ends the older failure %t, want %t", c.name, got, c.want)
		}
	}
	// A newer open change on the branch replaces a failed or closed one; a second branch or an ambiguous proof does not.
	newer := selectedDeliveryChange{stage: contract.DeliveryStagePrOpen, repo: "invented/project", branch: "fleet/topic", number: 8}
	for _, c := range []struct {
		stage, branch string
		number        int64
		after         time.Duration
		want          bool
	}{
		{"pr_failed", newer.branch, 7, 0, true}, {"closed", newer.branch, 7, 0, true}, {"ambiguous", newer.branch, 7, 0, false},
		{"pr_failed", "fleet/other", 7, 0, false}, {"pr_failed", newer.branch, 8, 0, false},
		{"closed", newer.branch, 7, deliveryProofStallLimit, false}, // the wait ends, also when no pass retains the new change
	} {
		if got := newer.replaces(deliveryMergedPR{Stage: c.stage, Repo: newer.repo, Branch: c.branch, Number: c.number}, &ended, ended.Add(c.after)); got != c.want {
			t.Errorf("%+v: replaced %t", c, got)
		}
	}
	// An answer of the forge counts from the start of its read, so a head published during a slow read is newer.
	slow := facts{startedAt: at(-1), readAt: at(1)}
	if !(changeObservation{other, contract.DeliveryStagePrOpen, true, ended}).supersedesFailedHead(head, slow.formedAt()) {
		t.Error("a head published during the read does not end the failure of its answer")
	}
	if lists := (deliveryEvidence{OpenListStartedAt: at(0), ClosedListStartedAt: at(-1), OpenListReadAt: at(1), ReadAt: at(1)}); !lists.formedAt().Equal(at(-1)) || !lists.openListFormedAt().Equal(at(0)) {
		t.Error("the lists of a slow read do not count from its start")
	}
	for _, c := range []struct {
		name string
		o    facts
		want recoveryHeadOutcome
	}{
		{"newer head", facts{head: other}, recoveryHeadSuperseded},
		{"newer head with its own failure", facts{head: other, check: "go"}, recoveryHeadBlocked},
		{"failed head", facts{head: head, check: "go"}, recoveryHeadStillOld},
		{"no answer of the forge", facts{}, recoveryHeadUnread},
	} {
		if got := c.o.recoveryOutcome(head, ended); got != c.want {
			t.Errorf("recovery, %s: %q, want %q", c.name, got, c.want)
		}
	}

	// The same failure on a new head goes one step up, to a person at last; another failure starts again.
	failure := func(line string) string {
		return facts{head: other, check: "go", firstLine: line}.fingerprint(deliveryCheckFailed)
	}
	last := deliveryRecoveryAdmission{Fingerprint: facts{head: head, check: "go", firstLine: "job 41 failed after 93s"}.fingerprint(deliveryCheckFailed), Rung: deliverySameSession}
	if got := nextDeliveryRung(last, failure("another error")); got != deliverySameSession {
		t.Errorf("another failure goes to step %d, want %d", got, deliverySameSession)
	}
	for _, want := range []deliveryRecoveryRung{deliveryOtherHost, deliveryStrongerClass, deliveryOtherAgent, deliveryPerson, deliveryPerson} {
		if got := nextDeliveryRung(last, failure("job 52 failed after 101s")); got != want {
			t.Errorf("after step %d the same failure goes to step %d, want %d", last.Rung, got, want)
		}
		last.Rung = want
	}

	t.Run("draft recovery observation", func(t *testing.T) {
		now := ended.Add(5 * time.Minute)
		branch := "fleet/b3cd0b9d-a2eb-4cf9-b609-8db3013ce1a4"
		change := selectedDeliveryChange{
			stage: contract.DeliveryStagePrOpen, repo: "taskqorg/fleet", repoKey: "taskqorg/fleet",
			number: 3034, branch: branch, head: other, draft: true,
			url: "https://github.com/taskqorg/fleet/pull/3034",
		}
		freshRepo := func() *deliveryRepo {
			return &deliveryRepo{
				projects: []string{"fleet"},
				ci: deliveryEvidence{
					ReadProject:       "fleet",
					OpenListStartedAt: now.Add(-time.Minute),
					OpenListReadAt:    now.Add(-59 * time.Second),
					OpenHeads:         map[int64]string{3034: other},
				},
				items: []contract.DeliveryItem{{
					ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 3034,
					Branch: ptr(branch), HeadSha: ptr(other), IsDraft: ptr(true),
					Stage: contract.DeliveryStagePrOpen,
				}},
			}
		}
		saved := deliveryLast
		t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
		setRepo := func(r *deliveryRepo) {
			deliveryMu.Lock()
			deliveryLast = deliveryState{source: contract.DeliverySourceKey, repos: map[string]*deliveryRepo{}}
			if r != nil {
				deliveryLast.repos["taskqorg/fleet"] = r
			}
			deliveryMu.Unlock()
		}
		cases := []struct {
			name string
			repo func() *deliveryRepo
			want draftObservationStatus
		}{
			{"fresh exact draft", freshRepo, draftObservationMatched},
			{"missing repo", func() *deliveryRepo { return nil }, draftObservationMissing},
			{"restored snapshot", func() *deliveryRepo { r := freshRepo(); r.restored = true; return r }, draftObservationMissing},
			{"poll problem", func() *deliveryRepo { r := freshRepo(); r.problem = "timeout"; return r }, draftObservationMissing},
			{"other read project", func() *deliveryRepo { r := freshRepo(); r.ci.ReadProject = "other"; return r }, draftObservationMissing},
			{"incomplete unlisted", func() *deliveryRepo { r := freshRepo(); r.ci.OpenHeads = map[int64]string{}; return r }, draftObservationMissing},
			{"stale open list", func() *deliveryRepo {
				r := freshRepo()
				r.ci.OpenListStartedAt = now.Add(-deliveryProofStallLimit)
				r.ci.OpenListReadAt = r.ci.OpenListStartedAt.Add(time.Second)
				return r
			}, draftObservationStale},
			{"complete list unlisted", func() *deliveryRepo {
				r := freshRepo()
				r.ci.OpenHeads = map[int64]string{}
				r.ci.OpenListComplete = true
				return r
			}, draftObservationMismatch},
			{"different head", func() *deliveryRepo { r := freshRepo(); r.ci.OpenHeads[3034] = head; return r }, draftObservationMismatch},
			{"ready pull request", func() *deliveryRepo { r := freshRepo(); r.items[0].IsDraft = ptr(false); return r }, draftObservationMismatch},
			{"active ci stage", func() *deliveryRepo { r := freshRepo(); r.items[0].Stage = contract.DeliveryStagePrCi; return r }, draftObservationMismatch},
			{"different branch", func() *deliveryRepo { r := freshRepo(); r.items[0].Branch = ptr("fleet/other"); return r }, draftObservationMismatch},
		}
		for _, tc := range cases {
			setRepo(tc.repo())
			if got := providerDraftRecoveryObservation("fleet", change, now); got != tc.want {
				t.Errorf("%s: got status %d, want %d", tc.name, got, tc.want)
			}
		}

		// Open retained proof from an earlier failed head of the same request allows
		// live draft confirmation; closed, landed, or other-project proof does not.
		proof := db.TaskDeliveryResult{TaskID: "task-1", ProjectID: ptr("fleet"), VerificationKey: "k1"}
		openPR := deliveryMergedPR{
			Repo: "taskqorg/fleet", Number: 3034, URL: "https://github.com/taskqorg/fleet/pull/3034",
			Branch: branch, HeadSHA: head, Stage: string(contract.DeliveryStagePrFailed),
		}
		if !draftRecoveryRetainedOpen("fleet", proof, openPR) {
			t.Error("open pr_failed retained proof should allow live draft observation of the same request")
		}
		closedPR := openPR
		closedPR.Stage, closedPR.ClosedAt = "closed", ended.Format(time.RFC3339)
		if draftRecoveryRetainedOpen("fleet", proof, closedPR) {
			t.Error("closed retained proof must not allow draft observation")
		}
		deliveredPR := openPR
		deliveredPR.Stage, deliveredPR.Delivered = string(contract.DeliveryStageInstalled), true
		if draftRecoveryRetainedOpen("fleet", proof, deliveredPR) {
			t.Error("delivered retained proof must block draft observation")
		}
		mergedPR := openPR
		mergedPR.Stage, mergedPR.MergedAt, mergedPR.MergeSHA = string(contract.DeliveryStageMerged), ended.Format(time.RFC3339), other
		if draftRecoveryRetainedOpen("fleet", proof, mergedPR) {
			t.Error("merged retained proof must block draft observation")
		}
		if draftRecoveryRetainedOpen("other", proof, openPR) {
			t.Error("other-project retained proof must block draft observation")
		}
	})
}
