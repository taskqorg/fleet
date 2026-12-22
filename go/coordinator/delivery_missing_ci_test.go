package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

type githubAbsentCIFixture struct {
	pull        ghPull
	start       time.Time
	finish      time.Time
	manualStart time.Time
	queueStart  time.Time
	queueFinish time.Time
	actions     map[string][]byte
	checks      []byte
	statuses    []byte
	queue       []byte
	errorEvent  string
	noStarted   string
	reads       []string
}

func isolateMissingCIBaseObservation(t *testing.T, project string, ref contract.RepoRef, number int64) {
	t.Helper()
	// The observer retains advisory state outside the test database.
	key := deliveryBaseKey(project, ref.Provider, ref.Host, ref.Slug, number)
	deliveryBaseMu.Lock()
	previous, existed := deliveryBaseObs[key]
	delete(deliveryBaseObs, key)
	deliveryBaseMu.Unlock()
	t.Cleanup(func() {
		deliveryBaseMu.Lock()
		defer deliveryBaseMu.Unlock()
		if existed {
			deliveryBaseObs[key] = previous
		} else {
			delete(deliveryBaseObs, key)
		}
	})
}

func newGitHubAbsentCIFixture(head, branch string, number int64, at time.Time) *githubAbsentCIFixture {
	f := &githubAbsentCIFixture{
		start: at.Add(-time.Second), finish: at,
		actions: map[string][]byte{
			"pull_request":      []byte(`{"total_count":0,"workflow_runs":[]}`),
			"workflow_dispatch": []byte(`{"total_count":0,"workflow_runs":[]}`),
		},
		checks:   []byte(`{"total_count":0,"check_runs":[]}`),
		statuses: jsonBytes(doc{"sha": head, "total_count": 0, "statuses": []doc{}}),
		queue: jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{
			"number": number, "state": "OPEN", "headRefOid": head, "mergeQueueEntry": nil,
		}}}}),
	}
	f.pull = ghPull{Number: number, State: "open", MergeState: "clean", URL: "https://github.com/" + githubPublicRepo + "/pull/" + strconv.FormatInt(number, 10)}
	f.pull.Head.Repo.FullName, f.pull.Head.Ref, f.pull.Head.SHA = githubPublicRepo, branch, head
	f.pull.Base.Ref = "main"
	return f
}

func (f *githubAbsentCIFixture) read(ctx context.Context, op string, args map[string]string) ([]byte, error) {
	f.reads = append(f.reads, op)
	observed, _ := ctx.Value(forgeReadAtKey{}).(*time.Time)
	started, _ := ctx.Value(forgeStartedAtKey{}).(*time.Time)
	if observed != nil {
		*observed = f.finish
		if op == "delivery_merge_queue_entry" && !f.queueFinish.IsZero() {
			*observed = f.queueFinish
		}
	}
	if started != nil && f.noStarted != op {
		*started = f.start
		if args["event"] == "workflow_dispatch" && !f.manualStart.IsZero() {
			*started = f.manualStart
		}
		if op == "delivery_merge_queue_entry" && !f.queueStart.IsZero() {
			*started = f.queueStart
		}
	}
	switch op {
	case "pull_get":
		return jsonBytes(f.pull), nil
	case "delivery_check_runs":
		return f.checks, nil
	case "commit_status":
		return f.statuses, nil
	case "delivery_merge_queue_entry":
		if f.queue == nil {
			return nil, errors.New("synthetic queue unavailable")
		}
		return f.queue, nil
	case "workflow_runs_sha":
		if args["sha"] != f.pull.Head.SHA || args["workflow"] != deliveryWorkflow {
			return nil, errors.New("unexpected workflow query")
		}
		if args["event"] == f.errorEvent {
			return nil, errors.New("synthetic read failure")
		}
		return f.actions[args["event"]], nil
	default:
		return nil, errors.New("unexpected fixture operation: " + op)
	}
}

func TestGitHubReadyPRWithoutCIUsesCompletePostThresholdEvidence(t *testing.T) {
	const number int64 = 2379001
	head, branch := strings.Repeat("a", 40), "fleet/invented"
	ready := time.Now().UTC().Add(-20 * time.Minute)
	project := "fleet"
	target := deliveryRecoveryTarget{
		ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo},
		worker: db.DeliveryCIWorkersRow{Number: strconv.FormatInt(number, 10), Branch: branch, BaseBranch: "main", Head: head,
			ReadyAt: pgtype.Timestamptz{Time: ready, Valid: true}, ReadyObserved: true, ProjectID: &project, State: "open"},
	}
	otherHead := strings.Repeat("b", 40)
	type verify func(*githubAbsentCIFixture, *deliveryRecoveryTarget)
	for _, tc := range []struct {
		name  string
		setup verify
		queue []int64
		want  bool
	}{
		{name: "two exact complete empty lists", want: true},
		{name: "before threshold", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.start, f.finish = ready.Add(9*time.Minute), ready.Add(9*time.Minute+time.Second)
		}},
		{name: "started before threshold", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.manualStart = ready.Add(prCIMissingAfter - time.Second)
		}},
		{name: "unknown ready", setup: func(_ *githubAbsentCIFixture, t *deliveryRecoveryTarget) { t.worker.ReadyAt = pgtype.Timestamptz{} }},
		{name: "ready from another head", setup: func(_ *githubAbsentCIFixture, t *deliveryRecoveryTarget) { t.worker.Head = otherHead }},
		{name: "incomplete workflows", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.actions["workflow_dispatch"] = []byte(`{"total_count":1,"workflow_runs":[]}`)
		}},
		{name: "missing workflow list", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.actions["workflow_dispatch"] = []byte(`{"total_count":0}`)
		}},
		{name: "workflow error", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) { f.errorEvent = "workflow_dispatch" }},
		{name: "provider lists another head", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.actions["pull_request"] = jsonBytes(doc{"total_count": 1, "workflow_runs": []doc{{"id": 1, "head_sha": otherHead, "event": "pull_request"}}})
		}},
		{name: "missing check runs array", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.checks = []byte(`{"total_count":0}`)
		}},
		{name: "no primary read start receipt", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.noStarted = "commit_status"
		}},
		{name: "queue entry omitted", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.queue = jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{
				"number": number, "state": "OPEN", "headRefOid": head,
			}}}})
		}},
		{name: "queue entry state unknown", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.queue = jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{
				"number": number, "state": "OPEN", "headRefOid": head, "mergeQueueEntry": doc{"state": "invented"},
			}}}})
		}},
		{name: "required success", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.checks = jsonBytes(doc{"total_count": 1, "check_runs": []doc{{"id": 1, "head_sha": head, "name": "go", "status": "completed", "conclusion": "success"}}})
		}},
		{name: "required running", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.checks = jsonBytes(doc{"total_count": 1, "check_runs": []doc{{"id": 1, "head_sha": head, "name": "go", "status": "in_progress"}}})
		}},
		{name: "pipeline already in queue", queue: []int64{number}},
		{name: "queue unavailable", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) { f.queue = nil }},
		{name: "queue proof predates threshold", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.queueStart = ready.Add(prCIMissingAfter - time.Second)
		}},
		{name: "earlier queue receipt bounds observation", want: true, setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) {
			f.queueStart = f.start.Add(-5 * time.Second)
			f.queueFinish = f.finish.Add(-4 * time.Second)
		}},
		{name: "draft", setup: func(f *githubAbsentCIFixture, _ *deliveryRecoveryTarget) { f.pull.Draft = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateMissingCIBaseObservation(t, project, target.ref, number)
			f := newGitHubAbsentCIFixture(head, branch, number, ready.Add(11*time.Minute))
			local := target
			if tc.setup != nil {
				tc.setup(f, &local)
			}
			observed, err := observeDeliveryRecovery(t.Context(), local, tc.queue, f.read)
			if err != nil {
				t.Fatal(err)
			}
			work := observed.work(true)
			got := work.code == deliveryCheckFailed
			if got != tc.want {
				t.Fatalf("missing CI wake=%t want=%t; work=%+v; reads=%v", got, tc.want, work, f.reads)
			}
			if got && (!strings.Contains(work.evidence, f.pull.URL+"/checks") || observed.failedJob != (deliveryFailedCIJob{})) {
				t.Fatalf("missing CI has incorrect evidence: %+v", work)
			}
			if got && !f.queueFinish.IsZero() && !observed.readAt.Equal(f.queueFinish) {
				t.Fatalf("missing CI omitted earlier queue observation: %s want %s", observed.readAt, f.queueFinish)
			}
		})
	}
}

// Every project with required checks gets one rule: nothing to do for ten minutes, then a wake that names the missing check.
func TestRequiredCIThatNeverStartsInAnyProject(t *testing.T) {
	const number int64 = 2379002
	head, branch, project := strings.Repeat("a", 40), "fleet/invented", "invented"
	ready := time.Now().UTC().Add(-time.Hour)
	check := func(name, status, completed string) []byte {
		return jsonBytes(doc{"total_count": 1, "check_runs": []doc{{"id": 1, "head_sha": head, "name": name,
			"status": status, "conclusion": "success", "completed_at": completed}}})
	}
	for _, tc := range []struct {
		name, provider, state string
		after                 time.Duration
		checks                []byte
		unready               bool
		pipeline              string
		want                  deliveryRecoveryCode
	}{
		{name: "nothing started after two minutes", state: "blocked", after: 2 * time.Minute},
		{name: "nothing started after eleven minutes", state: "blocked", after: 11 * time.Minute, want: deliveryCheckFailed},
		{name: "ready time unknown", state: "blocked", after: 11 * time.Minute, unready: true},
		{name: "another check still runs", state: "blocked", after: 11 * time.Minute, checks: check("build", "in_progress", "")},
		{name: "another check ended a minute ago", state: "blocked", after: 11 * time.Minute,
			checks: check("build", "completed", ready.Add(10*time.Minute).Format(time.RFC3339))},
		{name: "another check ended long ago", state: "blocked", after: 21 * time.Minute,
			checks: check("build", "completed", ready.Add(10*time.Minute).Format(time.RFC3339)), want: deliveryCheckFailed},
		{name: "required check passed", state: "blocked", after: 11 * time.Minute,
			checks: check("check", "completed", ready.Format(time.RFC3339)), want: deliveryMerge},
		{name: "forge calls it mergeable", state: "clean", after: 11 * time.Minute, want: deliveryMerge},
		{name: "GitLab pipeline absent after two minutes", provider: "gitlab", state: "ci_must_pass", after: 2 * time.Minute},
		{name: "GitLab pipeline absent after eleven minutes", provider: "gitlab", state: "ci_must_pass", after: 11 * time.Minute, want: deliveryCheckFailed},
		{name: "GitLab pipeline skipped by the commit after two minutes", provider: "gitlab", state: "ci_must_pass", pipeline: "skipped", after: 2 * time.Minute},
		{name: "GitLab pipeline skipped by the commit after eleven minutes", provider: "gitlab", state: "ci_must_pass", pipeline: "skipped",
			after: 11 * time.Minute, want: deliveryCheckFailed},
		{name: "GitLab does not require a pipeline", provider: "gitlab", state: "mergeable", after: 11 * time.Minute, want: deliveryMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := deliveryRecoveryTarget{
				ref: contract.RepoRef{Provider: firstString(tc.provider, "github"), Host: "forge.test", Slug: "invented/delivery"},
				worker: db.DeliveryCIWorkersRow{Number: strconv.FormatInt(number, 10), Branch: branch, BaseBranch: "main", Head: head,
					ReadyAt: pgtype.Timestamptz{Time: ready, Valid: true}, ReadyObserved: !tc.unready, ProjectID: &project, State: "open"},
			}
			isolateMissingCIBaseObservation(t, project, target.ref, number)
			f := newGitHubAbsentCIFixture(head, branch, number, ready.Add(tc.after))
			f.pull.Head.Repo.FullName, f.pull.MergeState = target.ref.Slug, tc.state
			if tc.checks != nil {
				f.checks = tc.checks
			}
			read := func(ctx context.Context, op string, args map[string]string) ([]byte, error) {
				switch op {
				case "delivery_required_checks":
					return []byte(`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"check"}]}}]`), nil
				case "delivery_required_branch":
					return []byte(`{"name":"main"}`), nil
				case "delivery_mr":
					*ctx.Value(forgeReadAtKey{}).(*time.Time), *ctx.Value(forgeStartedAtKey{}).(*time.Time) = f.finish, f.start
					mr := doc{"iid": number, "source_project_id": 1, "target_project_id": 1, "source_branch": branch,
						"target_branch": "main", "sha": head, "state": "opened", "detailed_merge_status": tc.state, "web_url": "https://forge.test/mr"}
					if tc.pipeline != "" {
						mr["head_pipeline"] = doc{"id": 7, "sha": head, "status": tc.pipeline}
					}
					return jsonBytes(mr), nil
				}
				return f.read(ctx, op, args)
			}
			o, err := observeDeliveryRecovery(t.Context(), target, nil, read)
			work := o.work(true)
			if err != nil || work.code != tc.want {
				t.Fatalf("work %+v, error %v, want %q", work, err, tc.want)
			}
			if tc.want == deliveryCheckFailed && (!strings.Contains(work.evidence, "Required CI did not start") || strings.Contains(work.evidence, "merge")) {
				t.Fatalf("the wake does not give the true reason: %q", work.evidence)
			}
		})
	}
}

// The declared CI of lead-assistant follows the same rule. A commit status, such as the recorded review, is not a check.
func TestDeclaredCIThatNeverStarts(t *testing.T) {
	head, project := strings.Repeat("a", 40), "lead-assistant"
	ready := time.Now().UTC().Add(-time.Hour)
	target := deliveryRecoveryTarget{
		ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: "taskqorg/lead-assistant"},
		worker: db.DeliveryCIWorkersRow{Number: "2379003", Branch: "fleet/invented", BaseBranch: "main", Head: head,
			ReadyAt: pgtype.Timestamptz{Time: ready, Valid: true}, ReadyObserved: true, ProjectID: &project, State: "open"},
	}
	isolateMissingCIBaseObservation(t, project, target.ref, 2379003)
	for _, tc := range []struct {
		name   string
		rollup any
		after  time.Duration
		want   deliveryRecoveryCode
	}{
		{"no check at all, two minutes", nil, 2 * time.Minute, ""},
		{"no check at all, eleven minutes", nil, 11 * time.Minute, deliveryCheckFailed},
		{"only a commit status, eleven minutes", doc{"contexts": doc{"pageInfo": doc{"hasNextPage": false}, "nodes": []doc{{}}}}, 11 * time.Minute, deliveryCheckFailed},
	} {
		f := newGitHubAbsentCIFixture(head, target.worker.Branch, 2379003, ready.Add(tc.after))
		f.pull.Head.Repo.FullName = target.ref.Slug
		o, err := observeDeliveryRecovery(t.Context(), target, nil, func(ctx context.Context, op string, args map[string]string) ([]byte, error) {
			if op != "delivery_declared_ci" {
				return f.read(ctx, op, args)
			}
			*ctx.Value(forgeReadAtKey{}).(*time.Time), *ctx.Value(forgeStartedAtKey{}).(*time.Time) = f.finish, f.start
			return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": doc{"number": 2379003, "baseRefName": "main", "headRefOid": head,
				"commits": doc{"nodes": []doc{{"commit": doc{"oid": head, "statusCheckRollup": tc.rollup}}}}}}}}), nil
		})
		if work := o.work(true); err != nil || work.code != tc.want {
			t.Fatalf("%s: work %+v, error %v, want %q", tc.name, work, err, tc.want)
		}
	}
}

// Fleet's required go exists only after its parts have ended. A head with one go job has no parts.
func TestFleetGoIsRunningWhileItsPartsRun(t *testing.T) {
	const number int64 = 2379004
	head, project := strings.Repeat("a", 40), "fleet"
	ready := time.Now().UTC().Add(-time.Hour)
	target := deliveryRecoveryTarget{
		ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo},
		worker: db.DeliveryCIWorkersRow{Number: strconv.FormatInt(number, 10), Branch: "fleet/invented", BaseBranch: "main", Head: head,
			ReadyAt: pgtype.Timestamptz{Time: ready, Valid: true}, ReadyObserved: true, ProjectID: &project, State: "open"},
	}
	isolateMissingCIBaseObservation(t, project, target.ref, number)
	for _, tc := range []struct {
		name    string
		checks  string // name:conclusion, a missing conclusion runs
		running bool
		want    deliveryRecoveryCode
	}{
		{"parts run, no go yet", "app:success go-build:success go-test: ui-stability:success", true, ""},
		{"parts ended, go not created yet", "app:success go-build:success go-test:success ui-stability:success", false, ""},
		{"a part is run again beside the old go", "app:success go-build:success go:failure go-test: ui-stability:success", true, ""},
		{"split go passed", "app:success go-build:success go-test:success ui-stability:success go:success", false, deliveryMerge},
		{"single go runs", "app:success go:", true, ""},
		{"single go passed", "app:success go:success", false, deliveryMerge},
	} {
		f := newGitHubAbsentCIFixture(head, target.worker.Branch, number, ready.Add(11*time.Minute))
		f.pull.MergeState = "blocked"
		var runs []doc
		for i, c := range strings.Fields(tc.checks) {
			name, conclusion, _ := strings.Cut(c, ":")
			run := doc{"id": i + 1, "head_sha": head, "name": name, "status": "in_progress", "started_at": ready.Format(time.RFC3339)}
			if conclusion != "" {
				run["status"], run["conclusion"], run["completed_at"] = "completed", conclusion, ready.Add(10*time.Minute).Format(time.RFC3339)
			}
			runs = append(runs, run)
		}
		f.checks = jsonBytes(doc{"total_count": len(runs), "check_runs": runs})
		o, err := observeGitHubRecoveryChecks(t.Context(), target, f.read, deliveryRecoveryObservation{head: head, mergeState: "blocked", readAt: f.finish})
		if work := o.work(true); err != nil || o.running != tc.running || work.code != tc.want {
			t.Fatalf("%s: running %t, work %+v, error %v, want %t and %q", tc.name, o.running, work, err, tc.running, tc.want)
		}
	}
}
