package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Requirement: docs/designs/fleet-host-cleanup.md#11-inventory-reconcile and the pull request clean-up remove only work
// that ended or is merged. Risk: a session's unpushed work, a branch or an open pull request that nobody merged is deleted.
func TestCleanUpKeepsUnmergedWork(t *testing.T) {
	t.Run("host inventory", func(t *testing.T) {
		for _, c := range []struct {
			name string
			row  db.InventorySessionsRow
			want inventoryVerdict
		}{
			{"no row", db.InventorySessionsRow{}, inventoryUnknown},
			{"open task between turns", db.InventorySessionsRow{Known: true, AllTerminal: true}, inventoryRetained},
			{"merged, task open", db.InventorySessionsRow{Known: true, Merges: []byte(`{"o/r":{"head":"h"}}`)}, inventoryRetained},
			{"chat that never ran", db.InventorySessionsRow{Known: true, Taskless: true}, inventoryRetained},
			{"archived, live run", db.InventorySessionsRow{Known: true, Archived: true, Live: true}, inventoryKeep},
			{"accepted, question open", db.InventorySessionsRow{Known: true, Accepted: true, Asking: true}, inventoryDeferred},
			{"accepted, command pending", db.InventorySessionsRow{Known: true, Accepted: true, Busy: true}, inventoryDeferred},
			{"ended step uploading", db.InventorySessionsRow{Known: true, Pipeline: true, AllTerminal: true, Uploading: true}, inventoryDeferred},
			{"accepted", db.InventorySessionsRow{Known: true, Accepted: true}, inventoryTeardown},
			{"ended review", db.InventorySessionsRow{Known: true, Review: true, AllTerminal: true}, inventoryTeardown},
		} {
			if got := classifyInventory(c.row); got != c.want {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	})

	// An idle worktree goes a day after its last run, and an unchanged one is not asked again after a refusal.
	t.Run("idle worktree", func(t *testing.T) {
		now := time.Now()
		refused := now.Add(-time.Hour)
		for _, c := range []struct {
			name, reason  string
			ended, change time.Duration // before now
			want          bool
		}{
			{"day over", "", 25 * time.Hour, 25 * time.Hour, true},
			{"ran today", "", 23 * time.Hour, 23 * time.Hour, false},
			{"refused, unchanged", "dehydrate-output-kept", 25 * time.Hour, 25 * time.Hour, false},
			{"refused, output emptied since", "dehydrate-output-kept", 25 * time.Hour, time.Minute, true},
			{"was busy", "busy-launch", 25 * time.Hour, 25 * time.Hour, true},
		} {
			last := db.KeptTeardownWorkspacesRow{Reason: c.reason, At: &refused}
			if got := dehydrateDue(jsonBytes(now.Add(-c.ended).UnixMilli()), last, float64(now.Add(-c.change).UnixMilli()), now); got != c.want {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	})

	// Only a confirmed merge of the session's own branch is evidence for its teardown.
	t.Run("merge evidence", func(t *testing.T) {
		const sid, at = "08a24aa8-535b-4aa3-acaf-f7f0433132bf", "2026-11-27T12:00:00Z"
		sha := strings.Repeat("a", 40)
		var got []sessionMergeEvidence
		got = appendSessionMerge(got, "fleet", "fleet/"+sid, sha, "", true)          // not merged
		got = appendSessionMerge(got, "fleet", "fleet/"+sid, sha, at, false)         // a fork's branch
		got = appendSessionMerge(got, "fleet", "fleet/not-a-session", sha, at, true) // another branch
		if got = appendSessionMerge(got, "fleet", "fleet/"+sid, sha, at, true); len(got) != 1 || got[0].Session != sid || got[0].Head != sha {
			t.Errorf("evidence %v, want the confirmed merge only", got)
		}
	})

	t.Run("stale draft", func(t *testing.T) {
		now := time.Now().UTC()
		old := now.Add(-gcDraftAge - time.Hour)
		for _, c := range []struct {
			name   string
			change func(*publishingGCObservation)
			want   bool
		}{
			{"old and idle", func(*publishingGCObservation) {}, true},
			{"recent activity", func(o *publishingGCObservation) { o.updated = now }, false},
			{"unknown activity", func(o *publishingGCObservation) { o.updated = time.Time{} }, false},
			{"checks running", func(o *publishingGCObservation) { o.active = true }, false},
			{"ready for review", func(o *publishingGCObservation) { o.draft = false }, false},
			{"a person's branch", func(o *publishingGCObservation) { o.branch = "other/invented" }, false},
		} {
			o := publishingGCObservation{branch: "fleet/invented", draft: true, created: old, updated: old}
			c.change(&o)
			if got := o.staleDraft(now); got != c.want {
				t.Errorf("%s: stale %v, want %v", c.name, got, c.want)
			}
		}
	})

	// A replacement is another request of the same repository with a confirmed merge, and its closed predecessor keeps its branch.
	t.Run("superseded request", func(t *testing.T) {
		const request, at = "https://github.com/o/r/pull/10", "2026-01-01T00:00:00Z"
		for _, c := range []struct {
			name, request string
			merged        deliveryMergedPR
			want          string
		}{
			{"merged replacement", request, deliveryMergedPR{Number: 11, URL: "https://github.com/o/r/pull/11", MergedAt: at}, gcSuperseded},
			{"the request itself", request, deliveryMergedPR{Number: 10, URL: request, MergedAt: at}, ""},
			{"another repository", request, deliveryMergedPR{Number: 11, URL: "https://github.com/x/y/pull/11", MergedAt: at}, ""},
			{"another GitLab repository", "https://gitlab.com/a/pull/one/-/merge_requests/5", deliveryMergedPR{Number: 5, URL: "https://gitlab.com/a/pull/two/-/merge_requests/5", MergedAt: at}, ""},
			{"ambiguous", request, deliveryMergedPR{Number: 11, URL: "https://github.com/o/r/pull/11", MergedAt: at, Stage: "ambiguous"}, ""},
			{"not merged", request, deliveryMergedPR{Number: 11, URL: "https://github.com/o/r/pull/11"}, ""},
		} {
			if got := (publishingGCTask{id: "t", state: string(db.TaskStateCompleted), merged: c.merged}).reason(c.request); got != c.want {
				t.Errorf("%s: reason %q, want %q", c.name, got, c.want)
			}
		}
		comment := gcSupersededComment + gcSuperseded + " (T-1)"
		if !retirementKeepsRef(db.ForgeRetirement{RequestID: publishingGCRequestPrefix + "x", ClosingComment: &comment}) {
			t.Error("the branch of a superseded request is deleted")
		}
		if !legacySupersededDelete(publishingGCRequestPrefix+"x", comment, false) {
			t.Error("a queued deletion of a superseded request's branch is not stopped")
		}
	})
}
