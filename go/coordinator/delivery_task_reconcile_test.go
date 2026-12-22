package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestSequentialGitLabDeliveryKeepsCompetingMatchesAmbiguous(t *testing.T) {
	const (
		repo = "example/project"
		host = "gitlab.example.com"
		sid  = "11111111-2222-4333-8444-555555555555"
	)
	repoURL := "https://" + host + "/" + repo
	start := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	first := glMR{IID: 10, WebURL: repoURL + "/-/merge_requests/10", SourceBranch: "fleet/" + sid, TargetBranch: "main",
		SourceProjectID: 1, CreatedAt: start.Format(time.RFC3339), MergedAt: ptr(start.Add(time.Minute).Format(time.RFC3339)), SHA: strings.Repeat("a", 40)}
	last := glMR{IID: 20, WebURL: repoURL + "/-/merge_requests/20", SourceBranch: first.SourceBranch, TargetBranch: first.TargetBranch,
		SourceProjectID: 1, CreatedAt: start.Add(2 * time.Minute).Format(time.RFC3339), MergedAt: ptr(start.Add(3 * time.Minute).Format(time.RFC3339)), SHA: strings.Repeat("b", 40)}
	for _, tc := range []struct {
		name, opened, target, requirements string
		blocked, fork                      bool
	}{
		{name: "overlapping merge requests", opened: first.CreatedAt},
		{name: "different target branch", target: "release"},
		{name: "same branch name in a fork", fork: true},
		{name: "explicit pull request selection", requirements: `{"prNumber":10}`},
		{name: "blocked request on the branch", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := last
			next.CreatedAt = firstString(tc.opened, next.CreatedAt)
			next.TargetBranch = firstString(tc.target, next.TargetBranch)
			if tc.fork {
				next.SourceProjectID = 2
			}
			_, candidates := gitlabDeliveryStages("project", host, repo, glRepo{merged: []glMR{next, first}}, start.Add(time.Hour))
			if tc.blocked {
				candidates = append(candidates, deliveryMergedPR{Number: 30, Repo: repo, URL: repoURL + "/-/merge_requests/30",
					Branch: first.SourceBranch, Stage: "pr-failed", HeadSHA: strings.Repeat("c", 40)})
			}
			pr, ok := matchTaskDeliveredPR(db.TaskDeliveryCandidatesRow{CreatedAt: start, CompletionRequirements: []byte(tc.requirements)},
				deliveryProjectPolicy{repos: map[string]bool{host + "/" + repo: true}}, []string{sid}, nil, candidates)
			if !ok || pr.Stage != "ambiguous" || pr.Delivered {
				t.Fatalf("expected ambiguous delivery, got %+v, matched=%t", pr, ok)
			}
		})
	}
}

// Only a confirmed merge of the same-repository branch can authorize teardown.
func TestDeliveryTeardownNeedsMerge(t *testing.T) {
	const sid = "08a24aa8-535b-4aa3-acaf-f7f0433132bf"
	branch, sha := "fleet/"+sid, strings.Repeat("a", 40)
	const at = "2026-11-27T12:00:00Z"
	var evidence []sessionMergeEvidence
	evidence = appendSessionMerge(evidence, "fleet", branch, sha, "", true)
	evidence = appendSessionMerge(evidence, "fleet", branch, sha, at, false)
	evidence = appendSessionMerge(evidence, "fleet", "fleet/not-a-session", sha, at, true)
	evidence = appendSessionMerge(evidence, "fleet", branch, sha, at, true)
	if len(evidence) != 1 || evidence[0].Session != sid || evidence[0].Head != sha {
		t.Fatalf("teardown merge evidence = %v", evidence)
	}
}
