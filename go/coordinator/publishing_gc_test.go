package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestPublishingGCStaleDraftActivity(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-gcDraftAge - time.Hour)
	ready := publishingGCObservation{branch: "fleet/invented", draft: true, created: old, updated: old}
	if !ready.staleDraft(now) {
		t.Fatal("old inactive Fleet draft should qualify for commit verification")
	}
	for _, tc := range []struct {
		name   string
		change func(*publishingGCObservation)
	}{
		{"recent creation", func(o *publishingGCObservation) { o.created = now }},
		{"recent activity", func(o *publishingGCObservation) { o.updated = now }},
		{"unknown activity", func(o *publishingGCObservation) { o.updated = time.Time{} }},
		{"active checks", func(o *publishingGCObservation) { o.active = true }},
		{"ready for review", func(o *publishingGCObservation) { o.draft = false }},
		{"custom prefix unowned", func(o *publishingGCObservation) { o.branch = "other/invented" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ready
			tc.change(&o)
			if o.staleDraft(now) {
				t.Fatal("draft must be excluded")
			}
		})
	}
}

// Replacement proof must be a distinct, unambiguous merge in the same provider repository.
func TestPublishingGCSupersededProof(t *testing.T) {
	const req = "https://github.com/o/r/pull/10"
	task := func(m deliveryMergedPR) publishingGCTask {
		return publishingGCTask{id: "t", state: string(db.TaskStateCompleted), merged: m}
	}
	merged := deliveryMergedPR{Number: 11, URL: "https://github.com/o/r/pull/11", MergedAt: "2026-01-01T00:00:00Z"}
	if got := task(merged).reason(req); got != gcSuperseded {
		t.Fatalf("matching merge: %q", got)
	}
	for name, m := range map[string]deliveryMergedPR{
		"same request": {Number: 10, URL: req, MergedAt: merged.MergedAt},
		"other repo":   {Number: 11, URL: "https://github.com/x/y/pull/11", MergedAt: merged.MergedAt},
		"ambiguous":    {Number: 11, URL: merged.URL, MergedAt: merged.MergedAt, Stage: "ambiguous"},
		"not merged":   {Number: 11, URL: merged.URL},
	} {
		if got := task(m).reason(req); got != "" {
			t.Errorf("%s: reason %q", name, got)
		}
	}
	gl := task(deliveryMergedPR{Number: 5, URL: "https://gitlab.com/acme/pull/two/-/merge_requests/5", MergedAt: merged.MergedAt})
	if got := gl.reason("https://gitlab.com/acme/pull/one/-/merge_requests/5"); got != "" {
		t.Errorf("GitLab repositories containing /pull/ must not collide: %q", got)
	}
	comment := "Closed automatically by Fleet: " + gcSuperseded + " (T-1)"
	if !legacySupersededDelete(publishingGCRequestPrefix+"x", comment, false) ||
		legacySupersededDelete(publishingGCRequestPrefix+"x", comment, true) ||
		legacySupersededDelete(publishingGCRequestPrefix+"x", "Closed automatically by Fleet: "+gcCancelled, false) ||
		legacySupersededDelete("operator", comment, false) {
		t.Error("only a non-keep superseded GC command is fenced")
	}
	row := db.ForgeRetirement{RequestID: publishingGCRequestPrefix + "x", ClosingComment: ptr("Closed automatically by Fleet: " + gcSuperseded + " (T-1)")}
	if !retirementKeepsRef(row) {
		t.Error("superseded GC retirement must keep its ref, including one recorded before the change")
	}
	row.ClosingComment = ptr("Closed automatically by Fleet: " + gcCancelled)
	if retirementKeepsRef(row) {
		t.Error("unrelated GC reasons keep their existing deletion")
	}
	if retirementKeepsRef(db.ForgeRetirement{RequestID: "operator", ClosingComment: row.ClosingComment}) {
		t.Error("explicit operator close keeps its existing behavior")
	}
}
