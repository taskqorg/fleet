package main

import (
	"context"
	"strings"
	"testing"

	"fleet/contract"
)

func TestGenericGitHubFailureDoesNotGuessRun(t *testing.T) {
	const project, repo, branch = "invented-ci-project", "invented/repository", "fleet/writer"
	head := strings.Repeat("a", 40)
	failed := ghRun{ID: 12, Workflow: 1, Branch: branch, HeadSHA: head, Event: "pull_request", Conclusion: "failure", UpdatedAt: "2026-12-18T12:00:00Z"}
	newer := ghRun{ID: 13, Workflow: 2, Branch: branch, HeadSHA: head, Event: "pull_request", Conclusion: "failure", UpdatedAt: "2026-12-18T12:01:00Z"}
	change := failedChange{stage: contract.DeliveryStagePrFailed, repo: repo, branch: branch, head: head,
		url: "https://github.com/" + repo + "/pull/42", key: repo, number: 42}

	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
	})
	for _, tc := range []struct {
		name      string
		revisions map[int64]deliveryRevision
	}{
		{"required 12 and newer optional 13", map[int64]deliveryRevision{
			42: {Branch: branch, Base: "main", Head: head},
		}},
		{"same branch and head on PRs targeting different branches", map[int64]deliveryRevision{
			42: {Branch: branch, Base: "main", Head: head},
			43: {Branch: branch, Base: "release", Head: head},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The broad API does not identify which run is required by the PR or which
			// PR authored run 13. Same source branch and commit prove neither.
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{
				repo: {projects: []string{project}, ci: deliveryEvidence{Changes: tc.revisions, Runs: []ghRun{failed, newer}}},
			}}
			deliveryMu.Unlock()
			if key, run := failedGitLabDeliveryPipeline(change, project); key != "" || run != 0 {
				t.Fatalf("assigned a precise CI identity from unbound evidence: %q run=%d", key, run)
			}
		})
	}
}

func TestGenericGitLabFailureUsesOnlyObservedMRPipeline(t *testing.T) {
	const project, repo, branch = "invented-ci-project", "invented/repository", "fleet/writer"
	const key = "gitlab:gitlab.example.com/" + repo
	head := strings.Repeat("a", 40)
	change := failedChange{stage: contract.DeliveryStagePrFailed, repo: repo, branch: branch, head: head,
		url: "https://gitlab.example.com/" + repo + "/-/merge_requests/42", key: key, number: 42}
	selected := deliveryRevision{Branch: branch, Head: head, Pipeline: &glMRPipeline{ID: 12, SHA: head, Status: "failed"}}
	sibling := deliveryRevision{Branch: branch, Head: head, Pipeline: &glMRPipeline{ID: 13, SHA: head, Status: "failed"}}

	deliveryMu.Lock()
	saved := deliveryLast
	deliveryMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = saved
		deliveryMu.Unlock()
	})
	for _, tc := range []struct {
		name     string
		selected deliveryRevision
		problem  string
		want     int64
	}{
		{name: "exact MR", selected: selected, want: 12},
		{name: "sibling MR only"},
		{name: "retained after poll failure", selected: selected, problem: "invented provider outage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deliveryMu.Lock()
			deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project}, problem: tc.problem,
				ci: deliveryEvidence{Changes: map[int64]deliveryRevision{42: tc.selected, 43: sibling}}}}}
			deliveryMu.Unlock()
			gotKey, run := failedGitLabDeliveryPipeline(change, project)
			wantKey := ""
			if tc.want != 0 {
				wantKey = key + "#42"
			}
			if gotKey != wantKey || run != tc.want {
				t.Fatalf("identity was %q run=%d, want %q run=%d", gotKey, run, wantKey, tc.want)
			}
		})
	}
}

func TestGitLabPipelineIdentityKeepsCancelledOutcomeSeparate(t *testing.T) {
	for _, tc := range []struct {
		status string
		wantID int64
	}{
		{"failed", 12},
		{"canceled", 0},
	} {
		t.Run(tc.status, func(t *testing.T) {
			read := func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
				if tool != "pipeline_jobs" || args["pipeline_id"] != "12" {
					t.Fatalf("unexpected pipeline job read %s %v", tool, args)
				}
				return []byte("[]"), nil
			}
			head := strings.Repeat("a", 40)
			o, err := observeGitLabRecoveryFailedPipeline(t.Context(), read,
				deliveryRecoveryObservation{head: head}, &glMRPipeline{ID: 12, Status: tc.status}, head)
			if err != nil || o.failedGitLabPipeline != tc.wantID || o.failedJob.id != 0 {
				t.Fatalf("pipeline=%d job=%d err=%v, expected pipeline=%d and no job", o.failedGitLabPipeline, o.failedJob.id, err, tc.wantID)
			}
		})
	}
}
