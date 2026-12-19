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
