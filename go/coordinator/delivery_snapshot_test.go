package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: scoped publishing preserves installed evidence for the exact merged head.
// Risk: a later merge receipt drops the release or lends installation evidence to another head.
func TestPublishingStatusKeepsExactInstalledDelivery(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, session := newID(), newID()
	lifecycleTask(t, e, taskID, session, newID(), "succeeded")
	branch, release := "fleet/"+session, "v1.261202.1"
	deliveryMu.Lock()
	saved := deliveryLast
	head := strings.Repeat("a", 40)
	item := contract.DeliveryItem{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 42, Stage: contract.DeliveryStageInstalled,
		Branch: &branch, HeadSha: &head, Release: &release, Since: "2026-12-02T00:02:00Z"}
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{
		item.Repo: {projects: []string{item.ProjectId}, items: []contract.DeliveryItem{item}},
	}}
	deliveryMu.Unlock()
	pubMu.Lock()
	records := pubRecords
	pubRecords = map[string]cachedPublishingRecord{}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = records
		pubMu.Unlock()
	})

	sinceMerge := "2026-12-02T00:01:00Z"
	for _, tc := range []struct {
		name, branch, head string
		wantInstalled      bool
	}{
		{"exact binding", branch, head, true},
		{"different head", branch, strings.Repeat("b", 40), false},
		{"unknown head", branch, "", false},
		{"different branch", "fleet/other-fixture", head, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := contract.PublishingRecord{
				ProjectId: item.ProjectId, Repo: item.Repo, Number: item.Number, Title: "from mediator",
				Branch: &tc.branch, HeadSha: optStr(tc.head), Stage: string(contract.DeliveryStageMerged), Since: sinceMerge,
			}
			pubMu.Lock()
			pubRecords["fixture"] = cachedPublishingRecord{PublishingRecord: receipt}
			pubMu.Unlock()
			_, items, records, err := publishingItems(&Request{}, &contract.PublishingStatusRequest{},
				map[string]bool{item.ProjectId: true}, nil)
			if err != nil || len(items) != 1 || len(records) != 1 || records[0].Stage != string(contract.DeliveryStageMerged) {
				t.Fatalf("publishing read lost the item or original receipt: %+v %+v %v", items, records, err)
			}
			got := items[0]
			if got.Title != receipt.Title {
				t.Fatalf("publishing read lost mediator metadata: %+v", got)
			}
			if tc.wantInstalled {
				if got.Stage != item.Stage || got.Since != item.Since || deref(got.Release) != release || deref(got.HeadSha) != head {
					t.Fatalf("exact merged receipt regressed installed delivery: %+v", got)
				}
			} else if got.Stage != contract.DeliveryStageMerged || got.Since != sinceMerge || got.Release != nil {
				t.Fatalf("nonmatching receipt inherited installed delivery: %+v", got)
			}
			if tc.branch == branch {
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					stages, err := taskDeliveryStages(q, []string{taskID})
					if err == nil && stages[taskID] != got.Stage {
						t.Fatalf("task stage = %q, scoped publishing stage = %q", stages[taskID], got.Stage)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Requirement: a coordinator that starts answers the last delivery pass's pull requests (with their age) before its own
// first pass. Risk: after every release publishing_status, Delivery, Home and Changes show no pull requests for a minute
// (prod 2026-11-26: 10 of 12 reads empty while a release rolled out), and a task's pull request blinks away.
func TestDeliveryStateSurvivesRestart(t *testing.T) {
	e := openTestCoordinator(t, false)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })

	at := "2026-11-26T00:00:00Z"
	pass := deliveryState{source: contract.DeliverySourceKey, refreshedAt: &at, repos: map[string]*deliveryRepo{
		"taskqorg/fleet": {projects: []string{"fleet"}, landing: 3,
			items:     []contract.DeliveryItem{{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 1101, Stage: contract.DeliveryStagePrCi}},
			delivered: []deliveryMergedPR{{Repo: "taskqorg/fleet", Number: 1099, Body: "Closes T-FLT-66", Delivered: true}}},
	}, samples: []contract.DeliverySample{{ProjectId: "fleet", Repo: ptr("taskqorg/fleet")}}}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return deliverySave(q, pass) }); err != nil {
		t.Fatal(err)
	}

	// A new process: nothing read yet.
	deliveryMu.Lock()
	deliveryLast = deliveryState{source: contract.DeliverySourceNone}
	deliveryMu.Unlock()
	deliveryRestore(e.ctx, e.app)

	out, err := deliveryStatus(&Request{}, &contract.DeliveryStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Source != contract.DeliverySourceKey || out.RefreshedAt == nil || *out.RefreshedAt != at || len(out.Items) != 1 || out.Items[0].Number != 1101 {
		t.Fatalf("the restarted coordinator answers the stored pass: %+v", out)
	}
	prs := snapshotDeliveredPRs()
	if len(prs) != 1 || prs[0].Body != "Closes T-FLT-66" || !prs[0].Delivered {
		t.Fatalf("delivered pull requests keep their body and delivery: %+v", prs)
	}

	// A pass that already ran in this process is never replaced by the stored one.
	newer := "2026-11-26T00:05:00Z"
	deliveryMu.Lock()
	deliveryLast = deliveryState{source: contract.DeliverySourcePublic, refreshedAt: &newer}
	deliveryMu.Unlock()
	deliveryRestore(e.ctx, e.app)
	deliveryMu.Lock()
	got := deliveryLast.refreshedAt
	deliveryMu.Unlock()
	if got == nil || *got != newer {
		t.Fatalf("a live pass wins over the stored one: %v", got)
	}
}

// A stale receipt or an older linked PR cannot hide active delivery from liveness.
func TestTaskDeliveryStagesKeepsObservedActivity(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, source := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, source, "succeeded")
	branch := "fleet/" + session
	keyedBranch := branch + "-" + strings.Repeat("a", 64)
	const repo = "taskqorg/fleet"
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	records := pubRecords
	readAt := time.Now().UTC()
	pubRecords = map[string]cachedPublishingRecord{
		"fixture": {observedAt: readAt.Add(-time.Minute), PublishingRecord: contract.PublishingRecord{
			Repo: repo, Number: 42, Branch: &keyedBranch, SourceExecutionId: &source, Stage: string(contract.DeliveryStagePrFailed),
			Since: readAt.Add(time.Minute).Format(time.RFC3339), // journal replay arrived after the provider read
		}},
	}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = records
		pubMu.Unlock()
	})
	for _, stage := range []contract.DeliveryStage{
		contract.DeliveryStagePrCi, contract.DeliveryStageMqWait, contract.DeliveryStageMqCi, contract.DeliveryStagePrOpen,
	} {
		if stage == contract.DeliveryStagePrOpen {
			pubMu.Lock()
			stale := pubRecords["fixture"]
			stale.Stage = string(contract.DeliveryStagePrCi)
			pubRecords["fixture"] = stale
			pubMu.Unlock()
		}
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{
			repo: {ci: deliveryEvidence{ReadAt: readAt}, items: []contract.DeliveryItem{
				{Repo: repo, Number: 41, Branch: &branch, Stage: contract.DeliveryStagePrOpen},
				{Repo: repo, Number: 42, Branch: &keyedBranch, Stage: stage},
			}},
		}}
		deliveryMu.Unlock()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			stages, err := taskDeliveryActivity(q, []string{task})
			if err == nil && stages[task] != stage {
				t.Fatalf("observed %q, task shows %q", stage, stages[task])
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		receiptAt time.Time
		want      contract.DeliveryStage
	}{
		{name: "failed poll alone does not confirm activity"},
		{name: "receipt predates failed poll", receiptAt: readAt.Add(time.Minute)},
		{name: "fresh receipt after failed poll", receiptAt: readAt.Add(3 * time.Minute), want: contract.DeliveryStageMqWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{repo: {
				problem: "invented poll failure", ci: deliveryEvidence{ReadAt: readAt}, checkedAt: readAt.Add(2 * time.Minute), items: []contract.DeliveryItem{
					{Repo: repo, Number: 42, Branch: &keyedBranch, Stage: contract.DeliveryStagePrCi},
				},
			}}}
			deliveryMu.Unlock()
			pubMu.Lock()
			cached := pubRecords["fixture"]
			cached.observedAt, cached.Stage = tc.receiptAt, string(contract.DeliveryStageMqWait)
			pubRecords["fixture"] = cached
			pubMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				stages, err := taskDeliveryActivity(q, []string{task})
				if err == nil && stages[task] != tc.want {
					t.Fatalf("task shows %q, want %q", stages[task], tc.want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name                string
		providerStage, want contract.DeliveryStage
		receiptHead         string
	}{
		{"retain CI on the same head", contract.DeliveryStagePrCi, contract.DeliveryStagePrCi, oldHead},
		{"ignore CI from a previous head", contract.DeliveryStagePrCi, contract.DeliveryStagePrOpen, newHead},
		{"respect explicit auto-merge cancellation", contract.DeliveryStageMqWait, contract.DeliveryStagePrOpen, oldHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{repo: {
				ci: deliveryEvidence{ReadAt: readAt}, items: []contract.DeliveryItem{
					{Repo: repo, Number: 42, Branch: &keyedBranch, HeadSha: &oldHead, Stage: tc.providerStage},
				},
			}}}
			deliveryMu.Unlock()
			pubMu.Lock()
			cached := pubRecords["fixture"]
			cached.observedAt, cached.Stage = readAt.Add(time.Minute), string(contract.DeliveryStagePrOpen)
			cached.HeadSha, cached.AutoMergeEnabled = &tc.receiptHead, ptr(false)
			pubRecords["fixture"] = cached
			pubMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				stages, err := taskDeliveryActivity(q, []string{task})
				if err == nil && stages[task] != tc.want {
					t.Fatalf("task shows %q, want %q", stages[task], tc.want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("GitLab queue activity uses the open-list sample time", func(t *testing.T) {
		const host = "gitlab.example.test"
		openRead := readAt.Add(-2 * time.Minute)
		gl := glRepo{openReadAt: openRead, open: []glMR{{
			IID: 42, SourceBranch: keyedBranch, SHA: oldHead,
			MergeWhenPipelineSucceeds: true, HeadPipeline: &glMRPipeline{SHA: oldHead, Status: "running"},
		}}}
		items, _ := gitlabDeliveryStages("fleet", host, repo, gl, readAt)
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
			ci: gitLabDeliveryFacts(gl, readAt), items: items, checkedAt: readAt,
		}}}
		deliveryMu.Unlock()
		for _, tc := range []struct {
			name      string
			seen      time.Time
			head      string
			autoMerge *bool
			checks    *string
			want      contract.DeliveryStage
		}{
			{"older cancellation", openRead.Add(-time.Second), oldHead, ptr(false), nil, contract.DeliveryStageMqCi},
			{"newer cancellation with completed checks", openRead.Add(time.Second), oldHead, ptr(false), ptr("success"), contract.DeliveryStagePrOpen},
			{"newer cancellation without check data", openRead.Add(time.Second), oldHead, ptr(false), nil, contract.DeliveryStagePrCi},
			{"newer cancellation from an older executor", openRead.Add(time.Second), oldHead, nil, nil, contract.DeliveryStagePrCi},
			{"newer cancellation on a different head", openRead.Add(time.Second), newHead, ptr(false), nil, contract.DeliveryStagePrOpen},
		} {
			t.Run(tc.name, func(t *testing.T) {
				receipt := contract.PublishingHostRecord{
					Provider: "gitlab", Host: host, Repo: repo, Branch: keyedBranch, Number: 42,
					State: "OPEN", HeadSha: tc.head, AutoMergeEnabled: tc.autoMerge, ChecksState: tc.checks,
					Action: ptr("cancel_merge_request"), Result: jsonBytes(doc{"cancelled": true}),
				}
				pubMu.Lock()
				pubRecords["fixture"] = cachedPublishingRecord{
					PublishingRecord: publishingRecordToContract(&receipt, ""), observedAt: tc.seen,
				}
				pubMu.Unlock()
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
					stages, err := taskDeliveryActivity(q, []string{task})
					if err == nil && stages[task] != tc.want {
						t.Fatalf("GitLab activity after cancellation at %s: got %q, want %q", tc.seen, stages[task], tc.want)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
	t.Run("complete GitLab open list supersedes omitted merge request", func(t *testing.T) {
		const host = "gitlab.example.test"
		openRead := readAt.Add(-2 * time.Minute)
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
			ci: gitLabDeliveryFacts(glRepo{open: []glMR{}, openReadAt: openRead}, readAt), checkedAt: readAt,
		}}}
		deliveryMu.Unlock()
		for _, tc := range []struct {
			seen time.Time
			want contract.DeliveryStage
		}{{openRead.Add(-time.Second), ""}, {openRead.Add(time.Second), contract.DeliveryStageMqWait}} {
			pubMu.Lock()
			cached := pubRecords["fixture"]
			cached.Provider, cached.Host, cached.observedAt = "gitlab", host, tc.seen
			cached.Stage = string(contract.DeliveryStageMqWait)
			pubRecords["fixture"] = cached
			pubMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				stages, err := taskDeliveryActivity(q, []string{task})
				if err == nil && stages[task] != tc.want {
					t.Fatalf("omitted MR shows %q, want %q", stages[task], tc.want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}
