package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestIntegrationKnownMergedStageGaps(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session := newID(), newID()
	lifecycleTask(t, e, task, session, newID(), "succeeded")
	branch := "fleet/" + session
	head := strings.Repeat("b", 40)
	old := strings.Repeat("a", 40)
	stamp := time.Now().UTC().Add(-time.Minute)
	prov, host, repo := "gitlab", "gitlab.example.com", "group/repo"
	cases := []struct {
		name    string
		receipt string
		items   []contract.DeliveryItem
		ev      deliveryEvidence
	}{
		{"same merged head", head, []contract.DeliveryItem{{ProjectId: "fleet", Repo: repo, Number: 219, Provider: &prov, Host: &host, Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStageMerged}}, deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: head}, ClosedListStartedAt: stamp.Add(time.Second), ClosedListReadAt: stamp.Add(time.Second)}},
		{"linked-only merged", old, nil, deliveryEvidence{ReadProject: "fleet", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: head, State: "merged", StartedAt: stamp.Add(time.Second), ReadAt: stamp.Add(time.Second)}}}},
	}
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	oldRecords := pubRecords
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = oldRecords
		pubMu.Unlock()
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := contract.PublishingRecord{ProjectId: "fleet", Repo: repo, Number: 219, Provider: contract.PublishingProvider(prov), Host: host, Branch: &branch, HeadSha: &tc.receipt, Stage: string(contract.DeliveryStagePrOpen)}
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example.com/group/repo": {projects: []string{"fleet"}, items: tc.items, ci: tc.ev}}}
			deliveryMu.Unlock()
			pubMu.Lock()
			pubRecords = map[string]cachedPublishingRecord{"fixture": {PublishingRecord: rec, observedAt: stamp}}
			pubMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				_, items, _, err := publishingItems(q, &contract.PublishingStatusRequest{TaskId: &task}, map[string]bool{"fleet": true}, nil)
				if err != nil {
					return err
				}
				if len(items) != 1 || items[0].Stage != contract.DeliveryStageMerged {
					t.Errorf("want merged; got %+v", items)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublishingMergedStageUsesCurrentIdentityAndEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session := newID(), newID()
	lifecycleTask(t, e, task, session, newID(), "succeeded")
	branch := "fleet/" + session
	old, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Hour)
	later := recorded.Add(time.Minute)
	provider, host, repo := "gitlab", "gitlab.example.com", "group/repo"
	release := "v1"
	mergedAt := "2026-12-17T04:46:20Z"
	baseItem := contract.DeliveryItem{ProjectId: "fleet", Repo: repo, Number: 219, Provider: &provider, Host: &host, Branch: &branch, HeadSha: &newHead, Stage: contract.DeliveryStageMerged, Merged: &mergedAt}
	tests := []struct {
		name                    string
		ev                      deliveryEvidence
		problem                 string
		item                    contract.DeliveryItem
		want                    contract.DeliveryStage
		wantHead                string
		keepRelease, keepMerged bool
	}{
		{"newer merge", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later}, "", baseItem, contract.DeliveryStageMerged, newHead, false, true},
		{"older merge", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: recorded.Add(-time.Second), ClosedListReadAt: recorded.Add(-time.Second)}, "", baseItem, contract.DeliveryStagePrOpen, old, false, false},
		{"equal time", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: recorded, ClosedListReadAt: recorded}, "", baseItem, contract.DeliveryStagePrOpen, old, false, false},
		{"missing time", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}}, "", baseItem, contract.DeliveryStagePrOpen, old, false, false},
		{"other project", deliveryEvidence{ReadProject: "other", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later}, "", baseItem, contract.DeliveryStagePrOpen, old, false, false},
		{"failed poll", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later}, "failed", baseItem, contract.DeliveryStagePrOpen, old, false, false},
		{"reopened later", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later, OpenHeads: map[int64]string{219: newHead}, OpenListStartedAt: later.Add(time.Second), OpenListReadAt: later.Add(time.Second)}, "", baseItem, contract.DeliveryStagePrOpen, newHead, false, false},
		{"exact installed evidence", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later}, "", func() contract.DeliveryItem {
			x := baseItem
			x.Stage = contract.DeliveryStageInstalled
			x.Release = &release
			return x
		}(), contract.DeliveryStageInstalled, newHead, true, true},
		{"cross-project list cannot lend installation", deliveryEvidence{ReadProject: "other", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: newHead, State: "merged", StartedAt: later, ReadAt: later}}}, "", func() contract.DeliveryItem {
			x := baseItem
			x.ProjectId = "other"
			x.Stage = contract.DeliveryStageInstalled
			x.Release = &release
			return x
		}(), contract.DeliveryStageMerged, newHead, false, false},
		{"other head cannot lend installation", deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later}, "", func() contract.DeliveryItem {
			x := baseItem
			x.HeadSha = &old
			x.Stage = contract.DeliveryStageInstalled
			x.Release = &release
			return x
		}(), contract.DeliveryStageMerged, newHead, false, false},
	}
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	pubMu.Lock()
	savedRecords := pubRecords
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = savedRecords
		pubMu.Unlock()
	})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := contract.PublishingRecord{ProjectId: "fleet", Repo: repo, Number: 219, Provider: contract.PublishingProvider(provider), Host: host, Branch: &branch, HeadSha: &old, Stage: string(contract.DeliveryStagePrOpen)}
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example.com/group/repo": {projects: []string{"fleet"}, items: []contract.DeliveryItem{tc.item}, ci: tc.ev, problem: tc.problem}}}
			deliveryMu.Unlock()
			pubMu.Lock()
			pubRecords = map[string]cachedPublishingRecord{"fixture": {PublishingRecord: rec, observedAt: recorded}}
			pubMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				_, items, recs, err := publishingItems(q, &contract.PublishingStatusRequest{TaskId: &task}, map[string]bool{"fleet": true}, nil)
				if err != nil {
					return err
				}
				if len(items) != 1 || len(recs) != 1 {
					t.Fatalf("unexpected count: %+v %+v", items, recs)
				}
				item := items[0]
				if item.Stage != tc.want || deref(item.HeadSha) != tc.wantHead || (item.Release != nil) != tc.keepRelease || (item.Merged != nil) != tc.keepMerged {
					t.Fatalf("wrong state: %+v", item)
				}
				if deref(recs[0].HeadSha) != old || recs[0].Stage != string(contract.DeliveryStagePrOpen) {
					t.Fatalf("source publication was changed: %+v", recs[0])
				}
				for _, h := range []string{old, newHead} {
					allowed, err := q.db().AuditBranchHeadPublished(q.ctx(), db.AuditBranchHeadPublishedParams{ProjectID: "fleet", Branch: branch, HeadSha: h})
					if err != nil {
						return err
					}
					if allowed {
						t.Fatalf("display observation authorized head %s", h)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMergedObservationRejectsOtherForgeIdentity(t *testing.T) {
	old, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	recorded := time.Now().UTC().Add(-time.Minute)
	later := recorded.Add(time.Second)
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: "group/repo", Number: 219, Provider: "gitlab", Host: "gitlab.example.com", HeadSha: &old}
	ev := deliveryEvidence{ReadProject: "fleet", MergedHeads: map[int64]string{219: newHead}, ClosedListStartedAt: later, ClosedListReadAt: later}
	for _, key := range []string{"gitlab:other.example.com/group/repo", "group/repo", "gitlab:gitlab.example.com/group/other"} {
		last := deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{"fleet"}, ci: ev}}}
		if got := observedPublishing(last, rec, recorded); got.state != "" || got.head != "" {
			t.Fatalf("foreign forge %s qualified: %+v", key, got)
		}
	}
}

func TestLinkedMergeKeepsMatchingReceiptTimeWithoutListItem(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session := newID(), newID()
	lifecycleTask(t, e, task, session, newID(), "succeeded")
	branch := "fleet/" + session
	head := strings.Repeat("a", 40)
	mergeAt := "2026-12-17T04:46:20Z"
	recorded := time.Now().UTC().Add(-time.Hour)
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: "group/repo", Number: 219, Provider: "gitlab", Host: "gitlab.example.com", Branch: &branch, HeadSha: &head, Stage: string(contract.DeliveryStageMerged), Since: mergeAt, Merged: &mergeAt}
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example.com/group/repo": {projects: []string{"fleet"}, ci: deliveryEvidence{ReadProject: "fleet", LinkedHeads: map[string]linkedHead{"fleet|219": {Head: head, State: "merged", StartedAt: recorded.Add(time.Minute), ReadAt: recorded.Add(time.Minute)}}}}}}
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
		_, items, _, err := publishingItems(q, &contract.PublishingStatusRequest{TaskId: &task}, map[string]bool{"fleet": true}, nil)
		if err != nil {
			return err
		}
		if len(items) != 1 || items[0].Stage != contract.DeliveryStageMerged || deref(items[0].Merged) != mergeAt || items[0].Since != mergeAt {
			t.Fatalf("known matching receipt time lost: %+v", items)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestLinkedGitLabClosureUsesOwnReadTimeAndProject(t *testing.T) {
	old := time.Now().UTC().Add(-time.Hour)
	open := old.Add(time.Minute)
	closeAt := open.Add(time.Minute)
	head := strings.Repeat("b", 40)
	previous := strings.Repeat("a", 40)
	read := func(ctx context.Context, _ string, _ map[string]string) ([]byte, error) {
		*(ctx.Value(forgeStartedAtKey{}).(*time.Time)) = closeAt
		*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = closeAt
		return jsonBytes(glMR{IID: 219, State: "closed", SHA: head, WebURL: "https://gitlab.example.com/group/repo/-/merge_requests/219"}), nil
	}
	got := readLinkedGitLabRequests(t.Context(), read, "gitlab.example.com", "group/repo", []int64{219}, []int64{219}, nil, map[int64]deliveryRevision{219: {Head: head}}, nil, false)
	if len(got) != 1 || !got[0].linkedReadAt.Equal(closeAt) {
		t.Fatalf("missing exact linked read time: %+v", got)
	}
	ev := deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{219: head}, OpenListStartedAt: open, OpenListReadAt: open, ClosedListStartedAt: old, ClosedListReadAt: old, LinkedClosed: map[string]linkedClosure{"fleet|219": {StartedAt: got[0].linkedStartedAt, ReadAt: got[0].linkedReadAt, Project: "fleet"}}}
	last := deliveryState{repos: map[string]*deliveryRepo{"gitlab:gitlab.example.com/group/repo": {ci: ev}}}
	rec := contract.PublishingRecord{ProjectId: "fleet", Repo: "group/repo", Number: 219, Provider: "gitlab", Host: "gitlab.example.com", HeadSha: &previous}
	if got := observedHead(last, rec, old); got != "" {
		t.Fatalf("later closure must suppress open head: %s", got)
	}
	rec.ProjectId = "other"
	last.repos["gitlab:gitlab.example.com/group/repo"].ci.ReadProject = "other"
	if got := observedHead(last, rec, old); got != head {
		t.Fatalf("another project's closure suppressed this project's open head: %q", got)
	}
}

func setC06PublishingFixtures(t *testing.T, rec cachedPublishingRecord) {
	t.Helper()
	pubMu.Lock()
	savedRecords := pubRecords
	pubRecords = map[string]cachedPublishingRecord{publishingRecordKey(rec.ProjectId, rec.PublishingRecord): rec}
	pubMu.Unlock()
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	t.Cleanup(func() {
		pubMu.Lock()
		pubRecords = savedRecords
		pubMu.Unlock()
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
	})
}

func TestPublishingReceiptFallbackKeepsInstallationProvenance(t *testing.T) {
	e := openTestCoordinator(t, false)
	old := time.Now().UTC().Add(-time.Minute)
	head, branch := strings.Repeat("a", 40), "fleet/provenance"
	const host, repo, number = "gitlab.example.com", "group/repo", 914
	mergeAt, installAt := old.Format(time.RFC3339), old.Add(time.Second).Format(time.RFC3339)
	rec := contract.PublishingRecord{ProjectId: "fleet", Provider: "gitlab", Host: host, Repo: repo, Number: number,
		Branch: &branch, HeadSha: &head, Stage: string(contract.DeliveryStageMerged), Since: mergeAt, Merged: &mergeAt}
	setC06PublishingFixtures(t, cachedPublishingRecord{PublishingRecord: rec, observedAt: old})
	key := (deliveryBlocker{Provider: "gitlab", Host: host, Repo: repo}).repositoryKey()
	for _, project := range []string{"other", "fleet"} {
		t.Run(project, func(t *testing.T) {
			item := contract.DeliveryItem{ProjectId: project, Provider: ptr("gitlab"), Host: ptr(host), Repo: repo, Number: number,
				Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStageInstalled, Since: installAt, Release: ptr("v1.261218.1")}
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {
				projects: []string{project, "fleet"}, items: []contract.DeliveryItem{item},
				ci: deliveryEvidence{ReadProject: project, MergedHeads: map[int64]string{number: head},
					ClosedListStartedAt: old.Add(-time.Second), ClosedListReadAt: old.Add(time.Second)},
			}}}
			deliveryMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				_, items, records, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
				if err != nil {
					return err
				}
				if len(items) != 1 || len(records) != 1 {
					t.Fatalf("expected one row and its receipt: %+v %+v", items, records)
				}
				row := items[0]
				if project == "other" && (row.Stage != contract.DeliveryStageMerged || row.Release != nil || row.Since != mergeAt) {
					t.Fatalf("shared repo lent another project's installation: %+v", row)
				}
				if project == "fleet" && (row.Stage != contract.DeliveryStageInstalled || deref(row.Release) != "v1.261218.1" || row.Since != installAt) {
					t.Fatalf("matching installation evidence lost: %+v", row)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublishingStatusDeduplicatesOverlappingOpenAndMerge(t *testing.T) {
	e := openTestCoordinator(t, false)
	old := time.Now().UTC().Add(-time.Minute)
	openRead, closeRead := old.Add(time.Second), old.Add(3*time.Second)
	mergeAt := old.Add(2 * time.Second).Format(time.RFC3339Nano)
	head, branch := strings.Repeat("b", 40), "fleet/overlap"
	const host, repo, number = "gitlab.example.com", "group/repo", 915
	rec := contract.PublishingRecord{ProjectId: "fleet", Provider: "gitlab", Host: host, Repo: repo, Number: number,
		Branch: &branch, HeadSha: &head, Stage: string(contract.DeliveryStagePrOpen), Since: old.Format(time.RFC3339Nano)}
	setC06PublishingFixtures(t, cachedPublishingRecord{PublishingRecord: rec, observedAt: old})
	open := contract.DeliveryItem{ProjectId: "fleet", Provider: ptr("gitlab"), Host: ptr(host), Repo: repo, Number: number,
		Branch: &branch, HeadSha: &head, Stage: contract.DeliveryStagePrOpen, Since: rec.Since}
	merged := open
	merged.Stage, merged.Merged, merged.Since = contract.DeliveryStageMerged, &mergeAt, mergeAt
	key := (deliveryBlocker{Provider: "gitlab", Host: host, Repo: repo}).repositoryKey()
	for _, rows := range [][]contract.DeliveryItem{{open, merged}, {merged, open}} {
		deliveryMu.Lock()
		deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{"fleet"}, items: rows,
			ci: deliveryEvidence{ReadProject: "fleet", OpenHeads: map[int64]string{number: head}, MergedHeads: map[int64]string{number: head},
				OpenListStartedAt: openRead, OpenListReadAt: openRead, ClosedListStartedAt: closeRead, ClosedListReadAt: closeRead}}}}
		deliveryMu.Unlock()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			_, items, records, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
			if err != nil {
				return err
			}
			if len(items) != 1 || items[0].Stage != contract.DeliveryStageMerged || deref(items[0].Merged) != mergeAt || items[0].Since != mergeAt {
				t.Errorf("overlapping lists must yield one row with the verified merge time: %+v", items)
			}
			if len(records) != 1 || records[0].Stage != string(contract.DeliveryStagePrOpen) || deref(records[0].HeadSha) != head {
				t.Fatalf("receipt changed: %+v", records)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublishingLinkedOnlyMergeUsesProviderTime(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo, number = "gitlab.example.com", "group/repo", 916
	head, branch := strings.Repeat("c", 40), "fleet/linked-merge"
	old := time.Date(2026, 12, 18, 1, 2, 0, 0, time.UTC)
	readAt := old.Add(time.Minute)
	const rawMergeAt = "2026-12-18T08:02:30.412+07:00"
	const mergeAt = "2026-12-18T01:02:30.412Z"
	read := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		if tool != "delivery_mr" || args["mr_iid"] != "916" {
			t.Fatalf("unexpected %s %v", tool, args)
		}
		*ctx.Value(forgeStartedAtKey{}).(*time.Time) = readAt.Add(-time.Second)
		*ctx.Value(forgeReadAtKey{}).(*time.Time) = readAt
		return jsonBytes(glMR{IID: number, State: "merged", SHA: head, SourceBranch: branch,
			WebURL: "https://gitlab.example.com/group/repo/-/merge_requests/916", MergedAt: ptr(rawMergeAt)}), nil
	}
	observed := map[int64]linkedHead{}
	readLinkedGitLabRequests(t.Context(), read, host, repo, []int64{number}, nil, nil, nil, observed, false)
	rec := contract.PublishingRecord{ProjectId: "fleet", Provider: "gitlab", Host: host, Repo: repo, Number: number,
		Branch: &branch, HeadSha: &head, Stage: string(contract.DeliveryStagePrOpen)}
	setC06PublishingFixtures(t, cachedPublishingRecord{PublishingRecord: rec, observedAt: old})
	key := (deliveryBlocker{Provider: "gitlab", Host: host, Repo: repo}).repositoryKey()
	deliveryMu.Lock()
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{"fleet"}, ci: deliveryEvidence{
		ReadProject: "other", LinkedHeads: map[string]linkedHead{"fleet|916": observed[number]},
	}}}}
	deliveryMu.Unlock()
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, items, _, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{"fleet": true}, nil)
		if err != nil {
			return err
		}
		if len(items) != 1 || items[0].Stage != contract.DeliveryStageMerged || deref(items[0].Merged) != mergeAt || items[0].Since != mergeAt || items[0].Release != nil {
			t.Fatalf("linked-only merge lost provider time or invented delivery evidence: %+v", items)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPublishingLinkedOnlyChangesInvalidateOwnProject(t *testing.T) {
	const host, repo, number = "gitlab.example.com", "group/repo", 917
	old := time.Now().UTC().Add(-time.Minute)
	head := strings.Repeat("d", 40)
	rec := contract.PublishingRecord{ProjectId: "fleet", Provider: "gitlab", Host: host, Repo: repo, Number: number, HeadSha: &head,
		Stage: string(contract.DeliveryStagePrOpen)}
	setC06PublishingFixtures(t, cachedPublishingRecord{PublishingRecord: rec, observedAt: old})
	other := rec
	other.ProjectId = "other"
	pubMu.Lock()
	pubRecords[publishingRecordKey(other.ProjectId, other)] = cachedPublishingRecord{PublishingRecord: other, observedAt: old}
	pubMu.Unlock()
	state := func(status string, started time.Time) deliveryState {
		key := (deliveryBlocker{Provider: "gitlab", Host: host, Repo: repo}).repositoryKey()
		return deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{"other", "fleet"}, ci: deliveryEvidence{
			ReadProject: "other", LinkedHeads: map[string]linkedHead{
				"fleet|917": {State: status, Head: head, StartedAt: started, ReadAt: started.Add(time.Second)},
				"other|917": {State: "opened", Head: head, StartedAt: started, ReadAt: started.Add(time.Second)},
			},
		}}}}
	}
	opened := state("opened", old.Add(time.Second))
	merged := state("merged", old.Add(2*time.Second))
	repeated := state("merged", old.Add(3*time.Second))
	if changed, _ := deliveryChangedProjects(opened, merged); len(changed) != 1 || !changed["fleet"] {
		t.Errorf("linked-only merge must invalidate only fleet: %v", changed)
	}
	if changed, _ := deliveryChangedProjects(merged, repeated); len(changed) != 0 {
		t.Errorf("new read times on an equivalent result must not invalidate: %v", changed)
	}
}

func TestPublishingStatusBoundedMergedListRetainsProviderTime(t *testing.T) {
	e := openTestCoordinator(t, false)
	const number = 916
	const project, repo = "fleet", "invented/repo"
	const rawTime = "2026-12-16T23:00:00.512+07:00"
	const mergeTime = "2026-12-16T16:00:00.512Z"
	now := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	oldHead, mergedHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	branch := "fleet/bounded-list"
	for _, provider := range []string{"gitlab", "github"} {
		t.Run(provider, func(t *testing.T) {
			host := "github.com"
			var evidence deliveryEvidence
			if provider == "gitlab" {
				host = "gitlab.example"
				list := glRepo{merged: []glMR{{IID: number, SourceBranch: branch, SHA: mergedHead, State: "merged", MergedAt: ptr(rawTime)}}}
				items, _ := gitlabDeliveryStages(project, host, repo, list, now)
				if len(items) != 0 {
					t.Fatalf("test must use a merge beyond the ordinary display cutoff, got %+v", items)
				}
				evidence = gitLabDeliveryFacts(list, now)
			} else {
				pull := ghPull{Number: number, MergedAt: ptr(rawTime), State: "closed"}
				pull.Head.Ref, pull.Head.SHA = branch, mergedHead
				list := ghRepo{closed: []ghPull{pull}}
				items, _, _ := deliveryStagesWithMerged(project, repo, list, taskDeliveryRollout{}, now)
				if len(items) != 0 {
					t.Fatalf("test must use a merge beyond the ordinary display cutoff, got %+v", items)
				}
				evidence = githubDeliveryFacts(list, now)
			}
			evidence.ReadProject, evidence.ClosedListStartedAt, evidence.ClosedListReadAt = project, now.Add(-time.Second), now
			rec := contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProvider(provider), Host: host,
				Repo: repo, Number: number, Branch: &branch, HeadSha: &oldHead, Stage: string(contract.DeliveryStagePrOpen)}
			setC06PublishingFixtures(t, cachedPublishingRecord{PublishingRecord: rec, observedAt: now.Add(-72 * time.Hour)})
			key := (deliveryBlocker{Provider: provider, Host: host, Repo: repo}).repositoryKey()
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project}, ci: evidence}}}
			deliveryMu.Unlock()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				_, items, records, err := publishingItems(q, &contract.PublishingStatusRequest{}, map[string]bool{project: true}, nil)
				if err != nil {
					return err
				}
				if len(items) != 1 || items[0].Stage != contract.DeliveryStageMerged || deref(items[0].Merged) != mergeTime ||
					items[0].Since != mergeTime || items[0].Release != nil {
					t.Errorf("bounded merge must retain provider time %s and only prove merge, got %+v", mergeTime, items)
				}
				if len(records) != 1 || deref(records[0].HeadSha) != oldHead || records[0].Stage != string(contract.DeliveryStagePrOpen) {
					t.Errorf("provider read modified the source receipt: %+v", records)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublishingSharedGitLabRepositoryReadsEachLinkedProject(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, repo = "gitlab.example", "invented/shared"
	const mergeInList, mergeOnlyLinked = 916, 918
	oldHead, mergedHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	const mergedAt = "2026-12-16T16:00:00Z"
	projects := []string{"c06-shared-a", "c06-shared-b"}
	remote := "https://" + host + "/" + repo
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	for _, project := range projects {
		e.opInto(t, "connections_create", doc{"name": project, "provider": "gitlab"}, e.ownerHeaders(), &doc{})
		e.opInto(t, "connections_set_access", doc{"connection": project, "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &doc{})
		e.opInto(t, "connections_key_add", doc{"connection": project, "value": "invented-token-" + project}, e.ownerHeaders(), &doc{})
		e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
			"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
				"repos": []doc{{"remote": remote + ".git", "forge": "gitlab", "connection": project}}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented shared-repository fixture."}},
		}}, e.ownerHeaders(), &doc{})
	}

	receiptTime := time.Now().UTC().Add(-72 * time.Hour)
	for _, project := range projects {
		for _, number := range []int64{mergeInList, mergeOnlyLinked} {
			task, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, task, sid, run, "succeeded")
			url := fmt.Sprintf("%s/-/merge_requests/%d", remote, number)
			branch := fmt.Sprintf("fixture/merge-%d", number)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2, state='waiting', wait_reason='question', result_destination=$3 WHERE id=$1`, task, project, url)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,execution_id,text,state,addressed_to,data)
				VALUES($1,'operator_decision',$2,$3,$4,$5,'Invented technical blocker','open','bot:fixture-pm','{"blocker":"technical"}')`, newID(), project, task, sid, run)
			record := contract.PublishingRecord{ProjectId: project, Repo: repo, Provider: "gitlab", Host: host, Number: number,
				Branch: &branch, HeadSha: &oldHead, Url: url, Stage: string(contract.DeliveryStagePrOpen)}
			if project == projects[0] && number == mergeInList {
				setC06PublishingFixtures(t, cachedPublishingRecord{PublishingRecord: record, observedAt: receiptTime})
			} else {
				pubMu.Lock()
				pubRecords[publishingRecordKey(project, record)] = cachedPublishingRecord{PublishingRecord: record, observedAt: receiptTime}
				pubMu.Unlock()
			}
		}
	}

	merge := func(number int64) glMR {
		return glMR{IID: number, State: "merged", SHA: mergedHead, MergedAt: ptr(mergedAt),
			WebURL: fmt.Sprintf("%s/-/merge_requests/%d", remote, number), SourceBranch: fmt.Sprintf("fixture/merge-%d", number)}
	}
	var details sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Fleet-Call-Id", newID())
		w.Header().Set("Content-Type", "application/json")
		switch tool := path.Base(req.URL.Path); tool {
		case "mrs_merged":
			_, _ = w.Write(jsonBytes([]glMR{merge(mergeInList)}))
		case "delivery_mr":
			var args map[string]string
			if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
				t.Errorf("bad fixture gateway arguments: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			number, _ := strconv.ParseInt(args["mr_iid"], 10, 64)
			details.Store(fmt.Sprintf("%s|%d", path.Base(path.Dir(req.URL.Path)), number), true)
			_, _ = w.Write(jsonBytes(merge(number)))
		case "mrs_open", "pipelines_running", "pipelines_pending", "pipelines_failed", "releases":
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected gateway tool %s", tool)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("FLEET_GATEWAY_URL", server.URL)

	deliveryMu.Lock()
	previousKeylessAt := deliveryKeylessAt
	deliveryKeylessAt = time.Now()
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryKeylessAt = previousKeylessAt
		deliveryMu.Unlock()
	})
	if err := deliveryPass(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	deliveryMu.Lock()
	state := deliveryLast.repos["gitlab:"+host+"/"+repo]
	deliveryMu.Unlock()
	if state == nil || state.problem != "" || (state.ci.ReadProject != projects[0] && state.ci.ReadProject != projects[1]) {
		t.Fatalf("shared provider list was not read: %+v", state)
	}
	for _, project := range projects {
		for _, number := range []int64{mergeInList, mergeOnlyLinked} {
			key := fmt.Sprintf("%s|%d", project, number)
			_, requested := details.Load(key)
			if number == mergeInList && project == state.ci.ReadProject {
				if requested {
					t.Errorf("%s already has its own list evidence and needs no detail read", key)
				}
				continue
			}
			if !requested {
				t.Errorf("%s: missing detail read on its project's connection", key)
			}
			if observed := state.ci.LinkedHeads[key]; observed.Head != mergedHead || observed.MergedAt != mergedAt {
				t.Errorf("%s must use its own authorized detail to track the result, got %+v", key, observed)
			}
		}
	}
}
