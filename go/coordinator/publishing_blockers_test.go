package main

import (
	"strings"
	"testing"
	"time"
)

// T-FLT-143: a replaced head pipeline withdraws its decision. A different
// pipeline ref or an incomplete listing cannot masquerade as a replacement.
func TestGitLabDeliveryAuthorityEvidence(t *testing.T) {
	d := deliveryBlocker{Provider: "gitlab", Host: "gitlab.example.test", Repo: "group/repo", Branch: "fleet/session",
		Number: 15, Head: strings.Repeat("b", 40), Run: 75, Operation: "ci_logs"}
	mr := glMR{IID: d.Number, SourceBranch: d.Branch, SHA: d.Head, HeadPipeline: &glMRPipeline{ID: d.Run, SHA: d.Head, Status: "failed"}}
	old := glPipeline{ID: d.Run, Ref: d.Branch, SHA: d.Head, Status: "failed"}
	replaced := mr
	replaced.HeadPipeline = &glMRPipeline{ID: d.Run + 1, SHA: d.Head, Status: "pending"}
	synthetic := glPipeline{ID: d.Run + 2, Ref: d.Branch, SHA: d.Head, Status: "pending"}
	for _, tc := range []struct {
		name  string
		repo  glRepo
		stale bool
	}{
		{"same scope", glRepo{open: []glMR{mr}, failed: []glPipeline{old}}, false},
		{"replaced pipeline", glRepo{open: []glMR{replaced}}, true},
		{"unassociated pipeline on the same branch", glRepo{open: []glMR{mr}, pending: []glPipeline{synthetic}}, false},
		{"closed in complete list", glRepo{open: []glMR{}}, true},
		{"incomplete list", glRepo{open: make([]glMR, 30)}, false},
		{"unknown reads", glRepo{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gitLabDeliveryFacts(tc.repo, time.Now()).conflicts(d, true); got != tc.stale {
				t.Fatalf("stale = %v, want %v", got, tc.stale)
			}
		})
	}
}
