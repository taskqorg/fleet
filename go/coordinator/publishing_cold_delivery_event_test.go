package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestColdLinkedPublishingCutoffAndProject(t *testing.T) {
	const project, other, host, repo, number = "scope-a", "scope-b", "gitlab.example", "group/project", 917
	oldStart := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	newStart := oldStart.Add(time.Minute)
	oldHead, nextHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	mergedAt := oldStart.Add(-time.Second).Format(time.RFC3339)
	pair := func(head string, since time.Time) deliveryState {
		return deliveryState{repos: map[string]*deliveryRepo{"gitlab:" + host + "/" + repo: {
			projects: []string{project, other},
			ci: deliveryEvidence{ReadProject: other, LinkedHeads: map[string]linkedHead{
				"scope-a|917": {Head: head, State: "merged", MergedAt: mergedAt, StartedAt: since, ReadAt: since.Add(time.Second)},
			}},
		}}}
	}

	before := pair(oldHead, oldStart)
	if keys := coldLinkedPublishingIdentities(before, pair(oldHead, oldStart), nil, nil); len(keys) != 0 {
		t.Fatalf("an identical read must require no audit lookup: %+v", keys)
	}
	later := pair(oldHead, newStart)
	keys := coldLinkedPublishingIdentities(before, later, nil, nil)
	if len(keys) != 1 || keys[0].ProjectID != project || keys[0].Number != number || !keys[0].AfterAt.Equal(oldStart) {
		t.Fatalf("equivalent evidence can cross a receipt time only from the old start: %+v", keys)
	}
	rec := contract.PublishingRecord{ProjectId: project, Provider: contract.PublishingProviderGitlab, Host: host, Repo: repo, Number: number, HeadSha: &oldHead}
	if publishingStatusObservationChanged(before, later, cachedPublishingRecord{PublishingRecord: rec, observedAt: oldStart.Add(-time.Second)}) {
		t.Fatal("equivalent observations both later than the receipt must not emit")
	}
	if !publishingStatusObservationChanged(before, later, cachedPublishingRecord{PublishingRecord: rec, observedAt: oldStart}) {
		t.Fatal("a later eligible observation must invalidate the receipt whose prior evidence overlapped")
	}
	moved := pair(nextHead, newStart)
	keys = coldLinkedPublishingIdentities(before, moved, nil, nil)
	if len(keys) != 1 || keys[0].ProjectID != project || !keys[0].AfterAt.IsZero() {
		t.Fatalf("an exact head change should include older receipts in the linked project: %+v", keys)
	}
	if keys := coldLinkedPublishingIdentities(before, moved, map[string]bool{project: true}, nil); len(keys) != 0 {
		t.Fatalf("an already marked project must require no cold audit lookup: %+v", keys)
	}
	if keys := coldLinkedPublishingIdentities(before, moved, nil, map[string]bool{publishingRecordKey(project, rec): true}); len(keys) != 0 {
		t.Fatalf("a request already evaluated using its warm receipt must require no cold audit lookup: %+v", keys)
	}
}
