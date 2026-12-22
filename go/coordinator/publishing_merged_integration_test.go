package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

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
