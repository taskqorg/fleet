package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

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
