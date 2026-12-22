package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"fleet/contract"
	"fleet/coordinator/db"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDeliveryCIObservation(t *testing.T) {
	now := time.Now()
	ready := now.Add(-prCIMissingAfter)
	head := strings.Repeat("a", 40)
	pr := ghPull{Number: 1543}
	pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = head, githubPublicRepo, "main"
	run := ghRun{ID: 20, Attempt: 2, HeadSHA: head, Status: "in_progress"}
	job := deliveryCIJob{ID: 30, RunID: run.ID, RunAttempt: run.Attempt, Name: "app",
		HeadSHA: head, Status: "completed", Conclusion: "failure"}
	job.Steps = []struct{ Name, Conclusion string }{{"Checkout", "success"}, {"Contract lint", "failure"}}
	failed := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{job})
	if failed == nil || failed.Check != "app / Contract lint" ||
		failed.URL != "https://github.com/taskqorg/fleet/actions/runs/20/job/30" || failed.Head != head {
		t.Fatalf("failed job message: %+v", failed)
	}
	for _, tc := range []struct {
		name string
		edit func(*deliveryCIJob)
	}{
		{"optional job", func(j *deliveryCIJob) { j.Name = "design-approval" }},
		{"old head", func(j *deliveryCIJob) { j.HeadSHA = strings.Repeat("b", 40) }},
		{"old attempt", func(j *deliveryCIJob) { j.RunAttempt-- }},
		{"other run", func(j *deliveryCIJob) { j.RunID-- }},
		{"successful job", func(j *deliveryCIJob) { j.Conclusion = "success" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := job
			tc.edit(&candidate)
			if got := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{candidate}); got != nil {
				t.Fatalf("unexpected alert: %+v", got)
			}
		})
	}
	// The required go check needs go-build, go-test and ui-stability: the failed part is reported, not go, and a
	// cancelled part with go failed because of it is no failure (the cancelled-run rerun handles it).
	gate, part := job, job
	gate.ID, gate.Name, gate.Steps = 31, "go", nil
	part.ID, part.Name, part.Steps = 32, "go-test", nil
	if got := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{gate, part}); got == nil || got.Check != "go-test" || got.Job.id != 32 {
		t.Fatalf("split go run reported %+v, want go-test", got)
	}
	part.Conclusion = "cancelled"
	if got := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{gate, part}); got != nil {
		t.Fatalf("cancelled part reported as a failure: %+v", got)
	}
	parts := []deliveryCIJob{gate}
	for i, name := range ciGoParts {
		p := part
		p.ID, p.Name, p.Conclusion = int64(50+i), name, "success"
		parts = append(parts, p)
	}
	if got := deliveryCIObservation(pr, ready, now, run, parts); got == nil || got.Check != "go" || got.Job.id != 31 {
		t.Fatalf("go failed on its own with every part green reported %+v, want go", got)
	}
	if !matchesCompletedRequiredCIJob(head, run, part, true) || matchesCompletedRequiredCIJob(head, run, gate, true) {
		t.Fatal("a split run's cancelled part must count and its go gate must not")
	}
	gateCheck := deliveryGitHubCheck{ID: 40, Name: "go", Status: "completed", Conclusion: "failure", Head: head}
	partChecks := []deliveryGitHubCheck{gateCheck,
		{ID: 41, Name: "go-build", Status: "completed", Conclusion: "success", Head: head},
		{ID: 42, Name: "ui-stability", Status: "completed", Conclusion: "cancelled", Head: head},
		{ID: 43, Name: "go-test", Status: "completed", Conclusion: "failure", Head: head},
		{ID: 44, Name: "go-test", Status: "completed", Conclusion: "failure", Head: strings.Repeat("b", 40)}}
	if got := ciGoPartCheck(partChecks, head, gateCheck); got.ID != 43 {
		t.Fatalf("failed go check read as %+v, want the go-test check", got)
	}
	partChecks[3].Conclusion = "success"
	if got := ciGoPartCheck(partChecks, head, gateCheck); got.ID != 42 {
		t.Fatalf("go failed by a cancelled part read as %+v, want the cancelled check", got)
	}
	if got := ciGoPartCheck(partChecks[:1], head, gateCheck); got.ID != 40 {
		t.Fatalf("go without parts read as %+v", got)
	}
	type rollupCheck = struct{ Status, Conclusion, State, Name string }
	if !rollupRequiredCIFailed([]rollupCheck{{Name: "go", Conclusion: "FAILURE"}}) ||
		rollupRequiredCIFailed([]rollupCheck{{Name: "go", Conclusion: "FAILURE"}, {Name: "go-test", Conclusion: "CANCELLED"}}) ||
		!rollupRequiredCIFailed([]rollupCheck{{Name: "go", Conclusion: "FAILURE"}, {Name: "go-test", Conclusion: "FAILURE"}}) {
		t.Fatal("rollup: go failed only by a cancelled part must not count as a failed check")
	}
	if !rollupRequiredCIFailed([]rollupCheck{{Name: "go", Conclusion: "FAILURE"}, {Name: "go-test", Conclusion: "SUCCESS"}}) {
		t.Fatal("rollup: go failed with every part passed must count as a failed check")
	}
	if got := deliveryCIObservation(pr, ready, now, ghRun{}, nil); got != nil {
		t.Fatalf("alert at exactly ten minutes: %+v", got)
	}
	later := now.Add(time.Second)
	if got := deliveryCIObservation(pr, time.Time{}, later, ghRun{}, nil); got != nil {
		t.Fatalf("unknown readiness reported missing: %+v", got)
	}
	if got := deliveryCIObservation(pr, ready, later, ghRun{}, nil); got == nil ||
		got.URL != "https://github.com/taskqorg/fleet/pull/1543/checks" {
		t.Fatalf("missing CI alert: %+v", got)
	}
	for _, status := range []string{"queued", "in_progress", "completed"} {
		run.Status, run.Conclusion = status, "success"
		if got := deliveryCIObservation(pr, ready, later, run, nil); got != nil {
			t.Fatalf("%s run reported missing: %+v", status, got)
		}
	}
	pr.Draft = true
	if got := deliveryCIObservation(pr, ready, later, ghRun{}, nil); got != nil {
		t.Fatalf("draft reported missing: %+v", got)
	}
}

func TestDeliveryRecoveryProgress(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name        string
		observation deliveryRecoveryObservation
		reviewed    bool
		want        deliveryRecoveryCode
	}{
		{"draft", deliveryRecoveryObservation{draft: true}, false, deliveryDraft},
		{"rebase", deliveryRecoveryObservation{rebase: true, mergeState: "need_rebase"}, true, deliveryRebase},
		{"required check failed", deliveryRecoveryObservation{check: "go", running: true}, false, deliveryCheckFailed},
		{"pipeline failed", deliveryRecoveryObservation{check: "unit"}, true, deliveryCheckFailed},
		{"checks running", deliveryRecoveryObservation{running: true}, false, ""},
		{"merge queued", deliveryRecoveryObservation{queued: true}, true, ""},
		{"missing exact-head review", deliveryRecoveryObservation{}, false, deliveryReview},
		{"merge idle", deliveryRecoveryObservation{mergeState: "clean"}, true, deliveryMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.observation.head = head
			if got := tc.observation.work(tc.reviewed).code; got != tc.want {
				t.Fatalf("work = %q, want %q", got, tc.want)
			}
		})
	}
	o := deliveryRecoveryObservation{head: head, check: "go", firstLine: "example.go: error: invented failure"}
	fingerprint := o.fingerprint(deliveryCheckFailed)
	var history deliveryRecoveryAdmission
	for _, want := range []deliveryRecoveryRung{
		deliverySameSession, deliveryOtherHost, deliveryStrongerClass, deliveryOtherAgent, deliveryPerson, deliveryPerson,
	} {
		o.head = strings.Repeat("b", 40)
		got := nextDeliveryRung(history, o.fingerprint(deliveryCheckFailed))
		if got != want {
			t.Fatalf("unchanged diagnostic landed on rung %d, want %d", got, want)
		}
		history = deliveryRecoveryAdmission{Fingerprint: fingerprint, Rung: got}
	}
	o.firstLine = "example.go: error: different invented failure"
	if got := nextDeliveryRung(history, o.fingerprint(deliveryCheckFailed)); got != deliverySameSession {
		t.Fatalf("changed diagnostic landed on rung %d, want %d", got, deliverySameSession)
	}
	// Run-specific numbers and ids do not make a new diagnostic.
	o.firstLine = "error: job 4107 failed after 93s at 0a1b2c3d4e"
	first := o.fingerprint(deliveryCheckFailed)
	o.firstLine = "error: job 4212 failed after 101s at 9f8e7d6c5b"
	if o.fingerprint(deliveryCheckFailed) != first {
		t.Fatal("run-specific text changed the diagnostic fingerprint")
	}
}

func TestGitLabDeliveryRecoveryObservesTargetAndPipeline(t *testing.T) {
	head := strings.Repeat("a", 40)
	target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "gitlab"}, worker: db.DeliveryCIWorkersRow{
		Number: "42", Branch: "fleet/topic", BaseBranch: "release/v2",
	}}
	for _, tc := range []struct {
		mergeState, pipeline, target string
		want                         deliveryRecoveryCode
		bad                          bool
	}{
		{"need_rebase", "failed", "release/v2", deliveryRebase, false},
		{"ci_must_pass", "failed", "release/v2", deliveryCheckFailed, false},
		{"ci_still_running", "running", "release/v2", "", false},
		{"ci_still_running", "success", "release/v2", "", false}, // a merge train pipeline runs beside the head pipeline
		{"mergeable", "success", "release/v2", "", false},
		{"mergeable", "success", "main", "", true},
	} {
		t.Run(tc.mergeState+"/"+tc.target, func(t *testing.T) {
			read := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_mr":
					return jsonBytes(glMR{IID: 42, SHA: head, State: "opened", SourceProjectID: 1, TargetProjectID: 1,
						SourceBranch: target.worker.Branch, TargetBranch: tc.target, DetailedMergeStatus: tc.mergeState, MergeWhenPipelineSucceeds: true,
						HeadPipeline: &glMRPipeline{ID: 3, SHA: head, Status: tc.pipeline}}), nil
				case "pipeline_jobs":
					return []byte(`[{"id":6,"name":"optional","status":"failed","allow_failure":true},{"id":7,"name":"unit","status":"failed"}]`), nil
				default:
					t.Fatalf("unexpected read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitLabRecovery(t.Context(), target, read)
			if (err != nil) != tc.bad || got.work(true).code != tc.want && !tc.bad {
				t.Fatalf("observation %+v, error %v, want %s", got, err, tc.want)
			}
			if tc.want == deliveryCheckFailed && (got.check != "unit" || got.failedJob != (deliveryFailedCIJob{id: 7, run: 3})) {
				t.Fatalf("wrong failure fingerprint facts: %+v", got)
			}
		})
	}
}

func TestDeliveryRecoveryRefusalsHaveAnAuthorizedControl(t *testing.T) {
	for code, route := range deliveryProblemRoutes {
		if route.control == "" {
			t.Errorf("%s leaves no next action", code)
		}
		if !route.person {
			switch code {
			case deliveryHeld, deliveryVeto, deliveryDecision, deliveryReplyPending, deliveryCheckCancelled:
				// An existing control or Problems duty owns recovery.
			default:
				t.Errorf("%s has neither an existing authorized control nor a person", code)
			}
		}
	}
}

func TestGitHubDeliveryRecoveryReadsOnlyRequiredCurrentHead(t *testing.T) {
	head := strings.Repeat("a", 40)
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Slug: "invented/delivery"},
		worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/topic", BaseBranch: "release/v2"},
	}
	pr := ghPull{Number: 42, State: "open", MergeState: "blocked"}
	pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA = target.ref.Slug, target.worker.Branch, head
	pr.Base.Ref = target.worker.BaseBranch
	read := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
		switch tool {
		case "pull_get":
			return jsonBytes(pr), nil
		case "delivery_required_checks":
			return []byte(`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint","integration_id":19}]}}]`), nil
		case "delivery_required_branch":
			return []byte(`{"name":"release/v2"}`), nil
		case "delivery_check_runs":
			return jsonBytes(doc{"total_count": 3, "check_runs": []doc{
				{"id": 4, "name": "lint", "head_sha": head, "status": "completed", "conclusion": "failure", "app": doc{"id": 19}},
				{"id": 5, "name": "lint", "head_sha": head, "status": "completed", "conclusion": "success", "app": doc{"id": 12}},
				{"id": 7, "name": "optional", "head_sha": head, "status": "completed", "conclusion": "failure"},
			}}), nil
		case "delivery_check_annotations":
			if fields["id"] != "4" {
				t.Fatalf("read annotation for unrequired check: %v", fields)
			}
			return []byte(`[{"annotation_level":"warning","message":"unused"},{"annotation_level":"failure","message":"error: invented fixture"}]`), nil
		default:
			t.Fatalf("unexpected forge read %s", tool)
			return nil, nil
		}
	}
	o, err := observeGitHubRecovery(t.Context(), target, read)
	if err != nil || o.check != "lint" || o.firstLine != "error: invented fixture" || o.work(false).code != deliveryCheckFailed {
		t.Fatalf("incorrect failure observation %+v, error %v", o, err)
	}
}

func TestDeclaredNoQueueDeliveryReadsExactHeadCI(t *testing.T) {
	head, stale := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, project, checkHead, conclusion, app, workflow string
		want                                                deliveryRecoveryCode
		absent                                              bool
		wantError                                           string
	}{
		{name: "declared", project: "lead-assistant", checkHead: head, conclusion: "SUCCESS", app: "github-actions", workflow: "CI", want: deliveryMerge},
		{name: "failed required check and green namesake", project: "lead-assistant", checkHead: head, conclusion: "FAILURE", app: "github-actions", workflow: "CI", want: deliveryCheckFailed},
		{name: "stale check", project: "lead-assistant", checkHead: stale, conclusion: "SUCCESS", app: "github-actions", workflow: "CI", wantError: "did not return declared CI"},
		{name: "skipped check", project: "lead-assistant", checkHead: head, conclusion: "SKIPPED", app: "github-actions", workflow: "CI", wantError: "no passing conclusion"},
		{name: "wrong app", project: "lead-assistant", checkHead: head, conclusion: "SUCCESS", app: "invented-app", workflow: "CI", absent: true},
		{name: "wrong workflow", project: "lead-assistant", checkHead: head, conclusion: "SUCCESS", app: "github-actions", workflow: "Other", absent: true},
		{name: "unknown declaration", project: "another-project", checkHead: head, conclusion: "success", wantError: "HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := deliveryRecoveryTarget{
				ref:    contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/lead-assistant"},
				worker: db.DeliveryCIWorkersRow{ProjectID: &tc.project, BaseBranch: "main", Number: "3"},
			}
			rulesReads := 0
			read := func(_ context.Context, tool string, fields map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_required_checks":
					rulesReads++
					return nil, errors.New("HTTP 403")
				case "delivery_declared_ci":
					if fields["number"] != target.worker.Number {
						t.Fatalf("check runs requested for %q", fields["number"])
					}
					check := func(app, workflow, id, conclusion string) doc {
						return doc{"name": "check", "status": "COMPLETED", "conclusion": conclusion,
							"checkSuite": doc{"app": doc{"slug": app}, "workflowRun": doc{"workflow": doc{"id": id, "name": workflow}}}}
					}
					contexts := doc{"pageInfo": doc{"hasNextPage": false}, "nodes": []doc{
						check(tc.app, tc.workflow, "invented-required", tc.conclusion),
						check("github-actions", "Optional", "invented-optional", "SUCCESS"),
					}}
					commit := doc{"oid": tc.checkHead, "statusCheckRollup": doc{"contexts": contexts}}
					pr := doc{"number": 3, "baseRefName": "main", "headRefOid": head,
						"commits": doc{"nodes": []doc{{"commit": commit}}}}
					return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": pr}}}), nil
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitHubRecoveryChecks(t.Context(), target, read, deliveryRecoveryObservation{head: head})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
			} else if err != nil || got.work(true).code != tc.want || (len(got.absentCI) > 0) != tc.absent {
				t.Fatalf("work = %+v, error = %v, want %s", got.work(true), err, tc.want)
			}
			if (rulesReads == 0) != (tc.project == "lead-assistant") {
				t.Fatalf("branch rules read %d times for project %s", rulesReads, tc.project)
			}
		})
	}
}

func TestGitHubDeliveryRecoveryObservesMergeQueue(t *testing.T) {
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Slug: "invented/delivery"},
		worker: db.DeliveryCIWorkersRow{Number: "42", Branch: "fleet/topic", BaseBranch: "release/v2"},
	}
	entry := func(state, entry, head string) []byte {
		e := any(nil)
		if entry != "" {
			e = doc{"state": entry}
		}
		return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{
			"number": 42, "state": state, "headRefOid": head, "mergeQueueEntry": e}}}})
	}
	for _, tc := range []struct {
		name     string
		reply    []byte // the merge queue read's reply; nil: the read fails
		mqCI     bool   // the delivery pass saw the pull request in a merge group run
		queued   bool
		merged   bool
		closed   bool
		deferred bool // a push between the reads defers the pass
		// suppressed: providerPoll defers or suppresses the queue read itself (repeated 403 or 504)
		suppressed bool
		want       deliveryRecoveryCode
	}{
		{name: "queued", reply: entry("OPEN", "QUEUED", head), queued: true},
		{name: "awaiting the merge group", reply: entry("OPEN", "AWAITING_CHECKS", head), queued: true},
		{name: "mergeable entry", reply: entry("OPEN", "MERGEABLE", head), queued: true},
		{name: "locked entry", reply: entry("OPEN", "LOCKED", head), queued: true},
		{name: "dequeued after a failed group", reply: entry("OPEN", "", head), want: deliveryMerge},
		{name: "unmergeable entry", reply: entry("OPEN", "UNMERGEABLE", head), want: deliveryMerge},
		{name: "merged by the queue", reply: entry("MERGED", "", head), merged: true, closed: true},
		{name: "closed after the REST read", reply: entry("CLOSED", "", head), closed: true},
		{name: "pushed between the reads", reply: entry("OPEN", "QUEUED", other), deferred: true},
		{name: "transport failure", want: deliveryMerge},
		{name: "suppressed read", suppressed: true, want: deliveryMerge},
		{name: "suppressed read in a merge group run", suppressed: true, mqCI: true, queued: true},
		{name: "transport failure in a merge group run", mqCI: true, queued: true},
		{name: "GraphQL errors", reply: []byte(`{"data":null,"errors":[{"type":"RATE_LIMITED","message":"invented"}]}`), want: deliveryMerge},
		{name: "GraphQL errors in a merge group run", reply: []byte(`{"errors":[{"type":"RATE_LIMITED"}]}`), mqCI: true, queued: true},
		{name: "no pull request", reply: []byte(`{"data":{"repository":{"pullRequest":null}}}`), want: deliveryMerge},
		{name: "dequeued in a merge group run", reply: entry("OPEN", "", head), mqCI: true, queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := ghPull{Number: 42, State: "open", MergeState: "clean"}
			pr.Head.Repo.FullName, pr.Head.Ref, pr.Head.SHA = target.ref.Slug, target.worker.Branch, head
			pr.Base.Ref = target.worker.BaseBranch
			var asked []string
			read := func(ctx context.Context, tool string, fields map[string]string) ([]byte, error) {
				switch tool {
				case "pull_get":
					return jsonBytes(pr), nil
				case "delivery_required_checks":
					return []byte(`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint"}]}}]`), nil
				case "delivery_required_branch":
					return []byte(`{"name":"release/v2"}`), nil
				case "delivery_check_runs":
					return jsonBytes(doc{"total_count": 1, "check_runs": []doc{
						{"id": 4, "name": "lint", "head_sha": head, "status": "completed", "conclusion": "success"},
					}}), nil
				case "delivery_merge_queue_entry":
					asked = append(asked, fields["number"])
					if tc.suppressed {
						return nil, errors.Join(errors.New("github delivery_merge_queue_entry: 403"),
							&providerPollDeferred{providerPollReply: providerPollReply{status: 403}, until: time.Now().Add(time.Hour)})
					}
					if tc.reply == nil {
						return nil, fmt.Errorf("github delivery_merge_queue_entry: %w", errNotGranted)
					}
					return tc.reply, nil
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			var queue []int64
			if tc.mqCI {
				queue = []int64{41, 42}
			}
			o, err := observeDeliveryRecovery(t.Context(), target, queue, read)
			var deferred *providerPollDeferred
			if !slices.Equal(asked, []string{"42"}) || errors.As(err, &deferred) != tc.deferred || err != nil && !tc.deferred {
				t.Fatalf("merge queue reads %v, error %v, want one read of pull request 42 and deferred %v", asked, err, tc.deferred)
			}
			if tc.deferred {
				return // deliveryCIWorkerPoll writes nothing for a deferred pass
			}
			// A merge or close is decided before any work (admitDeliveryCIWorker).
			if o.queued != tc.queued || o.merged != tc.merged || o.closed != tc.closed || !tc.closed && o.work(true).code != tc.want {
				t.Fatalf("observation queued=%v merged=%v closed=%v work %q, want %v, %v, %v and %q",
					o.queued, o.merged, o.closed, o.work(true).code, tc.queued, tc.merged, tc.closed, tc.want)
			}
		})
	}
}

func TestGitHubGraphQLReadSendsVariables(t *testing.T) {
	spec := gatewayProviders["github"].Tools["delivery_merge_queue_entry"]
	if spec.CoordinatorRequires == nil || deref(spec.ServiceActor) != "coordinator" || spec.Method != "POST" || len(spec.Inject["query"]) == 0 {
		t.Fatalf("merge queue read is not a coordinator-only GraphQL query: %+v", spec)
	}
	body, err := forgeGatewayBody("github", spec, map[string]string{"owner": "invented", "repo": "delivery", "number": "42"})
	if err != nil || string(jsonBytes(body)) != `{"variables":{"owner":"invented","repo":"delivery","number":42}}` {
		t.Fatalf("GraphQL body %s, error %v", jsonBytes(body), err)
	}
	if body, _ := forgeGatewayBody("github", gatewayProviders["github"].Tools["pull_get"], map[string]string{"number": "42"}); string(jsonBytes(body)) != `{"number":"42"}` {
		t.Fatalf("REST body changed: %s", jsonBytes(body))
	}
	// One GraphQL path serves every pull request: the cached reply of one must never answer another.
	a, _ := githubReadKey("delivery_merge_queue_entry", map[string]string{"owner": "invented", "repo": "delivery", "number": "42"})
	b, _ := githubReadKey("delivery_merge_queue_entry", map[string]string{"owner": "invented", "repo": "delivery", "number": "43"})
	if a == b {
		t.Fatalf("pull requests 42 and 43 share the cache key %q", a)
	}
}

func TestForgeBaseState(t *testing.T) {
	head := strings.Repeat("a", 40)
	readAt := time.Date(2026, 12, 10, 9, 12, 0, 0, time.UTC)
	cases := []struct {
		name         string
		provider     string
		mergeable    string
		mergeState   string
		hasConflicts bool
		want         baseStateClass
	}{
		// GitHub values
		{"github dirty", "github", "", "dirty", false, baseStateConflict},
		{"github DIRTY with CONFLICTING", "github", "CONFLICTING", "DIRTY", false, baseStateConflict},
		{"github mergeable false with draft", "github", "false", "draft", false, baseStateConflict},
		{"github CONFLICTING with DRAFT", "github", "CONFLICTING", "DRAFT", false, baseStateConflict},
		{"github behind", "github", "true", "behind", false, baseStateBehind},
		{"github BEHIND null mergeable", "github", "", "BEHIND", false, baseStateBehind},
		{"github clean", "github", "true", "clean", false, baseStateCurrent},
		{"github MERGEABLE CLEAN", "github", "MERGEABLE", "CLEAN", false, baseStateCurrent},
		{"github draft mergeable true", "github", "true", "draft", false, baseStateCurrent},
		{"github draft mergeable null", "github", "", "draft", false, baseStateUnknown},
		{"github clean mergeable null", "github", "", "clean", false, baseStateUnknown},
		{"github unknown state", "github", "MERGEABLE", "UNKNOWN", false, baseStateUnknown},
		{"github unknown mergeable", "github", "UNKNOWN", "CLEAN", false, baseStateUnknown},
		{"github both empty", "github", "", "", false, baseStateUnknown},
		// GitLab values
		{"gitlab need_rebase", "gitlab", "", "need_rebase", false, baseStateBehind},
		{"gitlab conflict", "gitlab", "", "conflict", false, baseStateConflict},
		{"gitlab has_conflicts on draft", "gitlab", "", "draft_status", true, baseStateConflict},
		{"gitlab has_conflicts while checking", "gitlab", "", "checking", true, baseStateConflict},
		{"gitlab checking", "gitlab", "", "checking", false, baseStateUnknown},
		{"gitlab unchecked", "gitlab", "", "unchecked", false, baseStateUnknown},
		{"gitlab preparing", "gitlab", "", "preparing", false, baseStateUnknown},
		{"gitlab mergeable", "gitlab", "", "mergeable", false, baseStateCurrent},
		{"gitlab draft_status clean", "gitlab", "", "draft_status", false, baseStateCurrent},
		// Unknown provider
		{"unknown provider", "other", "false", "dirty", true, baseStateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := forgeBaseState(tc.provider, tc.mergeable, tc.mergeState, tc.hasConflicts, head, readAt)
			if got.Class != tc.want || got.Head != head || !got.ReadAt.Equal(readAt) {
				t.Fatalf("forgeBaseState(%q,%q,%q,%v) = %+v, want class %q head %q readAt %v",
					tc.provider, tc.mergeable, tc.mergeState, tc.hasConflicts, got, tc.want, head, readAt)
			}
			// Unknown is never shown as conflict or as clean.
			if tc.want == baseStateUnknown {
				if advice := formatBaseAdvice(got, "main", true); advice != "" {
					t.Fatalf("unknown base state produced advice: %q", advice)
				}
			}
		})
	}

	conflict := forgeBaseState("github", "CONFLICTING", "DIRTY", false, "abc1234"+strings.Repeat("0", 33), readAt)
	advice := formatBaseAdvice(conflict, "main", false)
	for _, want := range []string{
		"base: conflicts with main",
		"forge: DIRTY",
		"read 09:12 UTC for head abc1234",
		"A review of this head will be invalidated by the rebase you need.",
		"Rebase before the next review request.",
	} {
		if !strings.Contains(advice, want) {
			t.Fatalf("conflict advice %q missing %q", advice, want)
		}
	}

	behind := forgeBaseState("github", "MERGEABLE", "BEHIND", false, "abc1234"+strings.Repeat("0", 33), readAt)
	if got := formatBaseAdvice(behind, "main", false); got != "" {
		t.Fatalf("behind without up-to-date requirement gave advice: %q", got)
	}
	behindAdvice := formatBaseAdvice(behind, "main", true)
	if !strings.Contains(behindAdvice, "base: behind main") || !strings.Contains(behindAdvice, "Rebase before mark_ready.") {
		t.Fatalf("behind advice = %q", behindAdvice)
	}
}

// GitHub answers the rules read of a private repository on a plan without rulesets with a 403 that names the plan.
// That repository enforces no required checks; every other 403 stays a failed read.
func TestGitHubRulesPlanUnavailableMeansNoRules(t *testing.T) {
	plan := `{"message":"Upgrade to GitHub Pro or make this repository public to enable this feature.","status":"403"}`
	line := func(status int64, code, output string) contract.CallLine {
		return contract.CallLine{CallId: "invented-call", Status: status, Outcome: contract.CallOutcomeError, ErrorCode: &code, Output: json.RawMessage(output)}
	}
	for _, tc := range []struct {
		name, provider, tool string
		line                 contract.CallLine
		want                 bool
	}{
		{"plan without rulesets", "github", "delivery_required_checks", line(403, "http-403", plan), true},
		{"ordinary 403", "github", "delivery_required_checks", line(403, "http-403", `{"message":"Resource not accessible by integration"}`), false},
		{"rate limit 403", "github", "delivery_required_checks", line(403, "http-403", `{"message":"API rate limit exceeded"}`), false},
		{"plan text on another status", "github", "delivery_required_checks", line(404, "http-404", plan), false},
		{"gateway refusal", "github", "delivery_required_checks", line(403, "not-granted", plan), false},
		{"no gateway call", "github", "delivery_required_checks", contract.CallLine{Status: 403, ErrorCode: new("http-403"), Output: json.RawMessage(plan)}, false},
		{"another read", "github", "pull_get", line(403, "http-403", plan), false},
		{"another provider", "gitlab", "delivery_required_checks", line(403, "http-403", plan), false},
	} {
		if got := githubRulesPlanUnavailable(tc.provider, tc.tool, tc.line); got != tc.want {
			t.Errorf("%s: plan-unavailable = %v, want %v", tc.name, got, tc.want)
		}
	}

	head := strings.Repeat("a", 40)
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/private"},
		worker: db.DeliveryCIWorkersRow{Number: "7", Branch: "fleet/topic", BaseBranch: "main"},
	}
	for _, tc := range []struct {
		name      string
		rules     func() ([]byte, error)
		wantError string
	}{
		// readForgeGateway answers the plan 403 as this empty rule set.
		{name: "plan without rulesets", rules: func() ([]byte, error) { return []byte("[]"), nil }},
		{name: "ordinary 403", rules: func() ([]byte, error) { return nil, errors.New("github delivery_required_checks: http-403 403") }, wantError: "http-403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, tool string, _ map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_required_checks":
					return tc.rules()
				case "delivery_required_branch":
					return []byte(`{"name":"main","protection":{"required_status_checks":{"contexts":[]}}}`), nil
				default:
					t.Fatalf("unexpected forge read %s", tool)
					return nil, nil
				}
			}
			got, err := observeGitHubRecoveryChecks(t.Context(), target, read, deliveryRecoveryObservation{head: head})
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || got.check != "" || got.running || len(got.cancelledChecks) != 0 {
				t.Fatalf("no required checks observed as %+v, error %v", got, err)
			}
		})
	}
}
