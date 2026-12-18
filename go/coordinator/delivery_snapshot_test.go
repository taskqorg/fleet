package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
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

// Requirement: publishing_status shows the latest verified PR head without rewriting the managed receipt.
// Risk: a stale receipt head hides the head GitHub reports, or a failed/old poll or another host replaces the receipt.
func TestPublishingStatusShowsLaterVerifiedHead(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, session := newID(), newID()
	lifecycleTask(t, e, taskID, session, newID(), "succeeded")
	branch := "fleet/" + session
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	records := pubRecords
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = records
		pubMu.Unlock()
	})
	for _, tc := range []struct {
		name, itemHost, itemHead, problem string
		checked                           time.Time
		wantHead                          string
	}{
		{"later success", "github.com", newHead, "", recorded.Add(time.Minute), newHead},
		{"same head", "github.com", oldHead, "", recorded.Add(time.Minute), oldHead},
		{"older poll", "github.com", newHead, "", recorded.Add(-time.Minute), oldHead},
		{"failed poll", "github.com", newHead, "rate limited", recorded.Add(time.Minute), oldHead},
		{"other host", "ghe.example", newHead, "", recorded.Add(time.Minute), oldHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := contract.DeliveryItem{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 2320, Stage: contract.DeliveryStagePrOpen,
				Provider: ptr("github"), Host: ptr(tc.itemHost), Branch: &branch, HeadSha: &tc.itemHead}
			ev := deliveryEvidence{OpenListStartedAt: tc.checked, OpenListReadAt: tc.checked}
			if tc.itemHost == "github.com" {
				ev.OpenHeads, ev.ReadProject = map[int64]string{2320: tc.itemHead}, "fleet"
			}
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{strings.ToLower(item.Repo): {projects: []string{"fleet"},
				items: []contract.DeliveryItem{item}, checkedAt: tc.checked, problem: tc.problem, ci: ev}}}
			deliveryMu.Unlock()
			rec := contract.PublishingRecord{ProjectId: "fleet", Repo: item.Repo, Number: 2320, Provider: "github", Host: "github.com",
				Branch: &branch, HeadSha: &oldHead, Stage: string(contract.DeliveryStagePrOpen)}
			pubMu.Lock()
			pubRecords = map[string]cachedPublishingRecord{"k": {PublishingRecord: rec, observedAt: recorded}}
			pubMu.Unlock()
			wantItems := 1
			if tc.itemHost != "github.com" {
				wantItems = 2 // another host's PR with the same number is its own row
			}
			err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				_, items, recs, err := publishingItems(q, &contract.PublishingStatusRequest{TaskId: &taskID},
					map[string]bool{"fleet": true}, nil)
				if err != nil || len(items) != wantItems || len(recs) != 1 {
					t.Fatalf("lost item or record: %+v %+v %v", items, recs, err)
				}
				for _, it := range items {
					if deref(it.Host) == "github.com" && deref(it.HeadSha) != tc.wantHead || deref(it.TaskId) != taskID || deref(it.SessionId) != session {
						t.Fatalf("item head/identity = %+v, want head %s", it, tc.wantHead)
					}
				}
				if deref(recs[0].HeadSha) != oldHead {
					t.Fatalf("managed record rewritten: %+v", recs[0])
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Risk: a poll that finished after a receipt but read the PR before it orders after it; a same-number PR on another
// host or provider shares a slot with it.
func TestPublishingStatusHeadOrderAndForgeIdentity(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	records := pubRecords
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = records
		pubMu.Unlock()
	})
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 7, Provider: "github", Host: "github.com",
		HeadSha: &oldHead, Stage: string(contract.DeliveryStagePrOpen)}
	pubMu.Lock()
	pubRecords = map[string]cachedPublishingRecord{"k": {PublishingRecord: rec, observedAt: recorded}}
	pubMu.Unlock()
	mk := func(host string, head string) contract.DeliveryItem {
		return contract.DeliveryItem{ProjectId: "fleet", Repo: rec.Repo, Number: 7, Stage: contract.DeliveryStagePrOpen,
			Provider: ptr("github"), Host: ptr(host), HeadSha: &head}
	}
	read := func(repo deliveryRepo) []contract.DeliveryItem {
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{strings.ToLower(rec.Repo): &repo}}
		deliveryMu.Unlock()
		_, items, _, err := publishingItems(&Request{}, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	// The poll finished after the receipt but read the open list before it.
	items := read(deliveryRepo{projects: []string{"fleet"}, items: []contract.DeliveryItem{mk("github.com", newHead)},
		checkedAt: recorded.Add(time.Minute), ci: deliveryEvidence{OpenListStartedAt: recorded.Add(-time.Minute), OpenListReadAt: recorded.Add(-time.Minute)}})
	if len(items) != 1 || deref(items[0].HeadSha) != oldHead {
		t.Fatalf("early read must not outrank the receipt: %+v", items)
	}
	// Each head is ordered by the time of the list read it came from: open requests by the open list, closed ones
	// (merged, releasing, installed) by the closed list (GitHub pulls_closed, GitLab mrs_merged).
	later, same, earlier := recorded.Add(time.Minute), recorded, recorded.Add(-time.Minute)
	for _, tc := range []struct {
		name, problem, project string
		stage                  contract.DeliveryStage
		ev                     deliveryEvidence
		noRow                  bool // the request is no longer in Delivery's display list
		wantNew                bool
	}{
		{"open later", "", "fleet", contract.DeliveryStagePrOpen, deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later}, false, true},
		{"open equal", "", "fleet", contract.DeliveryStagePrOpen, deliveryEvidence{OpenListStartedAt: same, OpenListReadAt: same}, false, false},
		{"open older", "", "fleet", contract.DeliveryStagePrOpen, deliveryEvidence{OpenListStartedAt: earlier, OpenListReadAt: earlier}, false, false},
		{"open no read time", "", "fleet", contract.DeliveryStagePrOpen, deliveryEvidence{ClosedListStartedAt: later, ClosedListReadAt: later}, false, false},
		{"open failed poll", "boom", "fleet", contract.DeliveryStagePrOpen, deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later}, false, false},
		{"merged later closed read", "", "fleet", contract.DeliveryStageMerged, deliveryEvidence{ClosedListStartedAt: later, ClosedListReadAt: later}, false, true},
		{"merged open read only", "", "fleet", contract.DeliveryStageMerged, deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later}, false, false},
		{"merged equal", "", "fleet", contract.DeliveryStageMerged, deliveryEvidence{ClosedListStartedAt: same, ClosedListReadAt: same}, false, false},
		{"releasing later", "", "fleet", contract.DeliveryStageReleasing, deliveryEvidence{ClosedListStartedAt: later, ClosedListReadAt: later}, false, true},
		{"installed later", "", "fleet", contract.DeliveryStageInstalled, deliveryEvidence{ClosedListStartedAt: later, ClosedListReadAt: later}, false, true},
		{"installed older", "", "fleet", contract.DeliveryStageInstalled, deliveryEvidence{ClosedListStartedAt: earlier, ClosedListReadAt: earlier}, false, false},
		{"merged failed poll", "boom", "fleet", contract.DeliveryStageMerged, deliveryEvidence{ClosedListStartedAt: later, ClosedListReadAt: later}, false, false},
		{"read for another project", "", "other", contract.DeliveryStagePrOpen, deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later}, false, false},
		{"aged out of the display list", "", "fleet", contract.DeliveryStageMerged, deliveryEvidence{ClosedListStartedAt: later, ClosedListReadAt: later}, true, true},
		{"aged out, equal read", "", "fleet", contract.DeliveryStageMerged, deliveryEvidence{ClosedListStartedAt: same, ClosedListReadAt: same}, true, false},
	} {
		ev := tc.ev
		ev.ReadProject = tc.project
		if publishingOpenStage(tc.stage, "") {
			ev.OpenHeads = map[int64]string{7: newHead}
		} else {
			ev.MergedHeads = map[int64]string{7: newHead}
		}
		repo := deliveryRepo{projects: []string{tc.project}, problem: tc.problem, checkedAt: later, ci: ev}
		if !tc.noRow {
			item := mk("github.com", newHead)
			item.Stage = tc.stage
			repo.items = []contract.DeliveryItem{item}
		}
		got := read(repo)
		wantHead := oldHead
		if tc.wantNew {
			wantHead = newHead
		}
		if tc.name == "read for another project" {
			// the row is another project's, relabelled; only the record's own project reads qualify
			got = slices.DeleteFunc(got, func(it contract.DeliveryItem) bool { return it.ProjectId != "fleet" })
		}
		if len(got) == 0 || deref(got[len(got)-1].HeadSha) != wantHead {
			t.Fatalf("%s: want head %s, got %+v", tc.name, wantHead, got)
		}
		if !tc.noRow && tc.wantNew && got[0].Stage != tc.stage {
			t.Fatalf("%s: stage must stay %s: %+v", tc.name, tc.stage, got)
		}
	}
	// A request carried by both lists (open row and merged row) shows one head.
	mergedRow := mk("github.com", newHead)
	mergedRow.Stage = contract.DeliveryStageMerged
	got := read(deliveryRepo{projects: []string{"fleet"}, items: []contract.DeliveryItem{mk("github.com", oldHead), mergedRow}, checkedAt: later,
		ci: deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later, ReadProject: "fleet", OpenHeads: map[int64]string{7: newHead}}})
	for _, it := range got {
		if deref(it.HeadSha) != newHead {
			t.Fatalf("every row of one request shows one head: %+v", got)
		}
	}
	// A record of another provider or host never reads this repository's list.
	for _, other := range []contract.PublishingRecord{
		{ProjectId: "fleet", Repo: rec.Repo, Number: 7, Provider: "gitlab", Host: "github.com", HeadSha: &oldHead},
		{ProjectId: "fleet", Repo: rec.Repo, Number: 7, Provider: "github", Host: "ghe.example", HeadSha: &oldHead},
		{ProjectId: "fleet", Repo: rec.Repo, Number: 7, Provider: "github", Host: "", HeadSha: &oldHead},
	} {
		last := deliveryState{repos: map[string]*deliveryRepo{strings.ToLower(rec.Repo): {projects: []string{"fleet"},
			ci: deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later, ReadProject: "fleet", OpenHeads: map[int64]string{7: newHead}}}}}
		if h := observedHead(last, other, recorded); h != "" {
			t.Fatalf("%+v must not qualify, got %s", other, h)
		}
	}
	// The managed record is kept untouched (no new grant, same authorization head) when an observed head is shown.
	item := mk("github.com", newHead)
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{strings.ToLower(rec.Repo): {projects: []string{"fleet"}, items: []contract.DeliveryItem{item},
		checkedAt: later, ci: deliveryEvidence{OpenListStartedAt: later, OpenListReadAt: later, ReadProject: "fleet", OpenHeads: map[int64]string{7: newHead}}}}}
	deliveryMu.Unlock()
	_, shown, recs, err := publishingItems(&Request{}, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
	if err != nil || len(shown) != 1 || deref(shown[0].HeadSha) != newHead || len(recs) != 1 || deref(recs[0].HeadSha) != oldHead {
		t.Fatalf("record must be retained beside the shown head: %v %+v %+v", err, shown, recs)
	}
	// The same slug and number on another host keeps its own row.
	items = read(deliveryRepo{projects: []string{"fleet"}, items: []contract.DeliveryItem{mk("ghe.example", newHead)},
		checkedAt: recorded.Add(time.Minute), ci: deliveryEvidence{OpenListStartedAt: recorded.Add(time.Minute), OpenListReadAt: recorded.Add(time.Minute)}})
	if len(items) != 2 {
		t.Fatalf("hosts must not share a row: %+v", items)
	}
	_ = e
}

// Risk: a GitLab merged request ordered by the open-list time (or by none) shows a stale head.
func TestPublishingStatusGitLabHeadUsesOwnListRead(t *testing.T) {
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	facts := gitLabDeliveryFacts(glRepo{open: []glMR{}, openReadAt: recorded.Add(time.Minute), mergedReadAt: recorded.Add(2 * time.Minute)}, recorded)
	if !facts.OpenListReadAt.Equal(recorded.Add(time.Minute)) || !facts.ClosedListReadAt.Equal(recorded.Add(2*time.Minute)) {
		t.Fatalf("mrs_open and mrs_merged read times not retained separately: %+v", facts)
	}
	rec := contract.PublishingRecord{ProjectId: "p", Repo: "g/r", Number: 3, Provider: "gitlab", Host: "gitlab.example", HeadSha: &oldHead}
	for _, tc := range []struct {
		name   string
		closed bool
		ev     deliveryEvidence
		want   bool
	}{
		{"merged read later", true, deliveryEvidence{ClosedListStartedAt: recorded.Add(time.Minute), ClosedListReadAt: recorded.Add(time.Minute)}, true},
		{"merged read equal", true, deliveryEvidence{ClosedListStartedAt: recorded, ClosedListReadAt: recorded}, false},
		{"merged, only open read later", true, deliveryEvidence{OpenListStartedAt: recorded.Add(time.Minute), OpenListReadAt: recorded.Add(time.Minute)}, false},
		{"open read later", false, deliveryEvidence{OpenListStartedAt: recorded.Add(time.Minute), OpenListReadAt: recorded.Add(time.Minute)}, true},
		{"open, only merged read later", false, deliveryEvidence{ClosedListStartedAt: recorded.Add(time.Minute), ClosedListReadAt: recorded.Add(time.Minute)}, false},
	} {
		tc.ev.ReadProject = "p"
		if tc.closed {
			tc.ev.MergedHeads = map[int64]string{3: newHead}
		} else {
			tc.ev.OpenHeads = map[int64]string{3: newHead}
		}
		last := deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example/g/r": {projects: []string{"p"}, ci: tc.ev}}}
		if got := observedHead(last, rec, recorded) != ""; got != tc.want {
			t.Fatalf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// Risk: the request sits in both lists, or was closed unmerged, or was read for another project and retained.
func TestPublishingStatusObservedHeadListChoice(t *testing.T) {
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 7, Provider: "github", Host: "github.com", HeadSha: &a}
	later := recorded.Add(time.Minute)
	for _, tc := range []struct {
		name string
		ev   deliveryEvidence
		want string
	}{
		{"open shows the record, merged moved on", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: a}, MergedHeads: map[int64]string{7: b},
			OpenListStartedAt: later, OpenListReadAt: later, ClosedListStartedAt: later.Add(time.Second), ClosedListReadAt: later.Add(time.Second)}, b},
		{"open shows a third head, merged is later", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: c}, MergedHeads: map[int64]string{7: b},
			OpenListStartedAt: later, OpenListReadAt: later, ClosedListStartedAt: later.Add(time.Second), ClosedListReadAt: later.Add(time.Second)}, b},
		{"closed without merge is not in the merged heads", deliveryEvidence{ReadProject: "fleet", ClosedListStartedAt: later, ClosedListReadAt: later}, ""},
		{"open head then closed without merge in the same poll", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: b}, ClosedUnmerged: map[int64]string{7: b},
			OpenListStartedAt: later, OpenListReadAt: later, ClosedListStartedAt: later.Add(time.Second), ClosedListReadAt: later.Add(time.Second)}, ""},
		{"closed without merge as recent as the open read", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: b}, ClosedUnmerged: map[int64]string{7: b},
			OpenListStartedAt: later, OpenListReadAt: later, ClosedListStartedAt: later, ClosedListReadAt: later}, ""},
		{"genuine reopen: open read newer than the unmerged close", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: b}, ClosedUnmerged: map[int64]string{7: c},
			OpenListStartedAt: later.Add(time.Second), OpenListReadAt: later.Add(time.Second), ClosedListStartedAt: later, ClosedListReadAt: later}, b},
		{"cached closed read older than a fresh open list that lacks the request", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{8: c}, MergedHeads: map[int64]string{7: b},
			OpenListStartedAt: later.Add(time.Minute), OpenListReadAt: later.Add(time.Minute), ClosedListStartedAt: later, ClosedListReadAt: later}, b},
		{"gitlab-style closure read after the open list (linked request)", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: b}, ClosedUnmerged: map[int64]string{7: b},
			OpenListStartedAt: later, OpenListReadAt: later, ClosedListStartedAt: later.Add(time.Second), ClosedListReadAt: later.Add(time.Second)}, ""},
		{"retained read made for another project", deliveryEvidence{ReadProject: "other", OpenHeads: map[int64]string{7: b}, OpenListStartedAt: later, OpenListReadAt: later}, ""},
	} {
		last := deliveryState{repos: map[string]*deliveryRepo{"taskqorg/fleet": {projects: []string{"fleet"}, ci: tc.ev}}}
		if got := observedHead(last, rec, recorded); got != tc.want {
			t.Fatalf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	// The adapters keep merged requests apart from unmerged closed ones.
	merged := "2026-01-01T00:00:00Z"
	var gp ghPull
	gp.Number, gp.Head.SHA, gp.MergedAt = 8, b, &merged
	var un ghPull
	un.Number, un.Head.SHA = 9, c
	f := githubDeliveryFacts(ghRepo{closed: []ghPull{gp, un}}, recorded)
	if f.MergedHeads[8] != b || f.MergedHeads[9] != "" || f.ClosedUnmerged[9] != c || f.ClosedUnmerged[8] != "" {
		t.Fatalf("merged heads: %+v", f.MergedHeads)
	}
}

// Risk: a PR read open at head B and closed without merge in the same poll is shown with the stale open head.
func TestPublishingStatusClosedUnmergedKeepsReceiptHead(t *testing.T) {
	e := openTestCoordinator(t, false)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	later := recorded.Add(time.Minute)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	records := pubRecords
	pubRecords = map[string]cachedPublishingRecord{"k": {PublishingRecord: contract.PublishingRecord{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 7,
		Provider: "github", Host: "github.com", HeadSha: &a, Stage: string(contract.DeliveryStagePrOpen)}, observedAt: recorded}}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = records
		pubMu.Unlock()
	})
	var gp ghPull
	gp.Number, gp.Head.SHA = 7, b
	for _, tc := range []struct {
		name         string
		open, closed time.Time
		want         string
	}{
		{"closed unmerged in the same poll", later, later.Add(time.Second), a},
		{"reopened by a later open read", later.Add(2 * time.Second), later.Add(time.Second), b},
	} {
		ev := githubDeliveryFacts(ghRepo{open: []ghPull{gp}, closed: []ghPull{gp}}, later)
		ev.OpenListReadAt, ev.ClosedListReadAt, ev.ReadProject = tc.open, tc.closed, "fleet"
		ev.OpenListStartedAt, ev.ClosedListStartedAt = tc.open, tc.closed
		item := contract.DeliveryItem{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 7, Stage: contract.DeliveryStagePrOpen,
			Provider: ptr("github"), Host: ptr("github.com"), HeadSha: &b}
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"taskqorg/fleet": {projects: []string{"fleet"}, items: []contract.DeliveryItem{item}, checkedAt: later, ci: ev}}}
		deliveryMu.Unlock()
		err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			_, items, recs, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
			if err != nil {
				return err
			}
			if len(items) != 1 || deref(items[0].HeadSha) != tc.want || items[0].Stage == contract.DeliveryStageMerged ||
				len(recs) != 1 || deref(recs[0].HeadSha) != a {
				t.Fatalf("%s: want %s, got %+v %+v", tc.name, tc.want, items, recs)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Risk: a rejected observation still shows in a duplicate row of the same request.
func TestPublishingStatusRejectedHeadHiddenInDuplicateRows(t *testing.T) {
	e := openTestCoordinator(t, false)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	later := recorded.Add(time.Minute)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	records := pubRecords
	pubRecords = map[string]cachedPublishingRecord{"k": {PublishingRecord: contract.PublishingRecord{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 7,
		Provider: "github", Host: "github.com", HeadSha: &a, Stage: string(contract.DeliveryStagePrOpen)}, observedAt: recorded}}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = records
		pubMu.Unlock()
	})
	open := contract.DeliveryItem{ProjectId: "fleet", Repo: "taskqorg/fleet", Number: 7, Stage: contract.DeliveryStagePrOpen,
		Provider: ptr("github"), Host: ptr("github.com"), HeadSha: &b}
	mergedRow := open
	mergedRow.Stage, mergedRow.HeadSha = contract.DeliveryStageMerged, &a
	// Merged evidence for A takes precedence over the earlier open evidence for B.
	ev := deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{7: b}, MergedHeads: map[int64]string{7: a},
		OpenListStartedAt: later, OpenListReadAt: later, ClosedListStartedAt: later.Add(time.Second), ClosedListReadAt: later.Add(time.Second)}
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"taskqorg/fleet": {projects: []string{"fleet"}, items: []contract.DeliveryItem{open, mergedRow}, checkedAt: later, ci: ev}}}
	deliveryMu.Unlock()
	err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, items, _, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
		for _, it := range items {
			if deref(it.HeadSha) == b {
				t.Fatalf("rejected head shown: %+v", items)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// Falling back to the receipt must remove installation status for another head.
	installed := open
	installed.Stage, installed.Release = contract.DeliveryStageInstalled, ptr("v1.261218.1")
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"taskqorg/fleet": {
		projects: []string{"fleet"}, items: []contract.DeliveryItem{installed, open},
		ci: deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{7: b}, ClosedListStartedAt: recorded, ClosedListReadAt: later},
	}}}
	deliveryMu.Unlock()
	err = e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, items, _, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
		for _, it := range items {
			if deref(it.HeadSha) != a || it.Release != nil || it.Stage != contract.DeliveryStagePrOpen {
				t.Fatalf("stale installation paired with receipt head: %+v", items)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A merged GitLab MR observed after a stale open receipt must remain merged in task-scoped publishing_status.
func TestPublishingStatusTaskScopedGitLabMergedAfterOldReceipt(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	for _, p := range []struct{ table, id string }{{"task", task}, {"session", session}, {"execution", run}} {
		lifecycleSQL(t, e, "UPDATE "+p.table+" SET project_id='cs' WHERE id=$1", p.id)
	}
	branch := "fleet/" + session
	const oldHead = "9403708e87e0a838610e4e39d6ee607078d5bd20"
	const mergedHead = "1ebb0191163b51ebc4608ade1e81d2018873f8ba"
	const mergeAt = "2026-12-17T04:46:20.787Z"
	recorded := time.Date(2026, 12, 17, 4, 38, 11, 863942817, time.UTC)
	readAt := time.Date(2026, 12, 17, 5, 30, 39, 262735892, time.UTC)
	provider, host, repo := "gitlab", "gitlab.ufobe.com", "gradus/cyprusbz-next"
	item := contract.DeliveryItem{ProjectId: "cs", Repo: repo, Number: 289, Stage: contract.DeliveryStageMerged, HeadSha: ptr(mergedHead), Branch: &branch, Provider: &provider, Host: &host, Merged: ptr(mergeAt)}
	rec := contract.PublishingRecord{ProjectId: "cs", Repo: repo, Number: 289, Provider: contract.PublishingProvider(provider), Host: host, Stage: string(contract.DeliveryStagePrOpen), HeadSha: ptr(oldHead), Branch: &branch}
	key := (deliveryBlocker{Provider: provider, Host: host, Repo: repo}).repositoryKey()
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{"cs"}, items: []contract.DeliveryItem{item}, ci: deliveryEvidence{ReadProject: "cs", ClosedListStartedAt: readAt, ClosedListReadAt: readAt, MergedHeads: map[int64]string{289: mergedHead}}}}}
	deliveryMu.Unlock()
	pubMu.Lock()
	savedRecords := pubRecords
	pubRecords = map[string]cachedPublishingRecord{"fixture": {PublishingRecord: rec, observedAt: recorded}}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = savedRecords
		pubMu.Unlock()
	})
	var status contract.PublishingStatusReply
	e.opInto(t, "publishing_status", doc{"projectId": "cs", "taskId": task}, e.ownerHeaders(), &status)
	if len(status.Items) != 1 || len(status.Records) != 1 {
		t.Fatalf("lost task-scoped item or receipt: %+v %+v", status.Items, status.Records)
	}
	if it := status.Items[0]; it.Stage != contract.DeliveryStageMerged || deref(it.HeadSha) != mergedHead || deref(it.Merged) != mergeAt || deref(it.TaskId) != task {
		t.Fatalf("merged project delivery regressed: %+v", it)
	}
	if rec := status.Records[0]; deref(rec.HeadSha) != oldHead || rec.Stage != string(contract.DeliveryStagePrOpen) {
		t.Fatalf("source receipt changed: %+v", rec)
	}
}

// A scoped linked GitLab read is display evidence, never a managed publication receipt.
func TestPublishingLinkedReadUpdatesDisplayWithoutAuthorizingHead(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session := newID(), newID()
	lifecycleTask(t, e, task, session, newID(), "succeeded")
	branch := "fleet/" + session
	old, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Minute)
	later := recorded.Add(time.Second)
	provider, host, repo := "gitlab", "gitlab.example.com", "group/repo"
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: repo, Number: 219, Provider: contract.PublishingProvider(provider), Host: host, Branch: &branch, HeadSha: &old, Stage: string(contract.DeliveryStagePrOpen)}
	item := contract.DeliveryItem{ProjectId: "fleet", Repo: repo, Number: 219, Provider: &provider, Host: &host, Branch: &branch, HeadSha: &old, Stage: contract.DeliveryStagePrOpen}
	key := (deliveryBlocker{Provider: provider, Host: host, Repo: repo}).repositoryKey()
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{"fleet"}, items: []contract.DeliveryItem{item}, ci: deliveryEvidence{ReadProject: "other", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: newHead, State: "opened", StartedAt: later, ReadAt: later}}}}}}
	deliveryMu.Unlock()
	pubMu.Lock()
	savedRecords := pubRecords
	pubRecords = map[string]cachedPublishingRecord{"fixture": {PublishingRecord: rec, observedAt: recorded}}
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = savedRecords
		pubMu.Unlock()
	})
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, items, recs, err := publishingItems(q, &contract.PublishingStatusRequest{TaskId: &task}, map[string]bool{"fleet": true}, nil)
		if err != nil {
			return err
		}
		if len(items) != 1 || len(recs) != 1 || deref(items[0].HeadSha) != newHead || deref(recs[0].HeadSha) != old {
			t.Fatalf("display or retained receipt wrong: %+v %+v", items, recs)
		}
		allowed, err := q.db().AuditBranchHeadPublished(q.ctx(), db.AuditBranchHeadPublishedParams{ProjectID: "fleet", Branch: branch, HeadSha: newHead})
		if err != nil {
			return err
		}
		if allowed {
			t.Fatal("provider observation authorized an unrecorded head")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPublishingLinkedHeadOrdersIdentityAndTime(t *testing.T) {
	old, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	later := recorded.Add(time.Minute)
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: "group/repo", Number: 219, Provider: "gitlab", Host: "gitlab.example.com", HeadSha: &old}
	tests := []struct {
		name          string
		ev            deliveryEvidence
		problem, want string
	}{
		{"linked open", deliveryEvidence{ReadProject: "fleet", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "opened", StartedAt: later, ReadAt: later}}}, "", b},
		{"linked merge", deliveryEvidence{ReadProject: "fleet", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "merged", StartedAt: later, ReadAt: later}}}, "", b},
		{"different project list, owned linked read", deliveryEvidence{ReadProject: "other", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "opened", StartedAt: later, ReadAt: later}}}, "", b},
		{"another project linked read", deliveryEvidence{ReadProject: "other", LinkedHeads: map[string]linkedHead{"other|219": {Head: b, State: "opened", StartedAt: later, ReadAt: later}}}, "", ""},
		{"later-started open beats slower merge", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{219: c}, OpenListStartedAt: later.Add(time.Second), OpenListReadAt: later.Add(time.Second), LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "merged", StartedAt: later, ReadAt: later.Add(2 * time.Second)}}}, "", c},
		{"overlapping open read", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{219: b}, OpenListStartedAt: recorded.Add(-time.Second), OpenListReadAt: later}, "", ""},
		{"open read without start", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{219: b}, OpenListReadAt: later}, "", ""},
		{"linked read before receipt", deliveryEvidence{ReadProject: "fleet", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "opened", StartedAt: recorded, ReadAt: recorded}}}, "", ""},
		{"linked closure after open", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{219: b}, OpenListStartedAt: later, OpenListReadAt: later, LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "closed", StartedAt: later.Add(time.Second), ReadAt: later.Add(time.Second)}}}, "", ""},
		{"later open than linked merged", deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{219: c}, OpenListStartedAt: later.Add(time.Second), OpenListReadAt: later.Add(time.Second), LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "merged", StartedAt: later, ReadAt: later}}}, "", c},
		{"failed refresh", deliveryEvidence{ReadProject: "fleet", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: b, State: "opened", StartedAt: later, ReadAt: later}}}, "failed", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			last := deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example.com/group/repo": {problem: tc.problem, ci: tc.ev}}}
			if got := observedHead(last, rec, recorded); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func observedHead(last deliveryState, rec contract.PublishingRecord, recordedAt time.Time) string {
	observation := observedPublishing(last, rec, recordedAt)
	if observation.head == deref(rec.HeadSha) {
		return ""
	}
	return observation.head
}
