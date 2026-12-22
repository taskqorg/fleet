package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A successful CI status alone cannot prove that the selected merge reached
// the deploy branch, that both environments deployed, or that health matches.
func TestGitLabInstallationEvidence(t *testing.T) {
	head, merge, other := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	deploy := gitLabDeployment{DeployJobs: []string{"deploy-dev-next", "deploy-next"}, HealthURL: "https://example.test/api/health"}
	// GitLab omits both explicit commit fields for a fast-forward merge.
	_, merges := gitlabDeliveryStages("example", "gitlab.example.com", "example/project", glRepo{merged: []glMR{{
		State: "merged", SHA: merge, MergedAt: ptr("2026-12-04T12:00:00.125Z"),
	}}}, time.Now())
	for _, tc := range []struct {
		name, status, pipelineSHA, pipelineRef, at, jobStatus, ancestor, health string
		want                                                                    bool
	}{
		{"installed ancestor", "success", head, "main", "2026-12-04T12:01:00Z", "success", merge, head, true},
		{"wrong commit", "success", other, "main", "2026-12-04T12:01:00Z", "success", merge, head, false},
		{"merge request ref", "success", head, "refs/merge-requests/93/head", "2026-12-04T12:01:00Z", "success", merge, head, false},
		{"failed pipeline", "failed", head, "main", "2026-12-04T12:01:00Z", "success", merge, head, false},
		{"skipped deploy", "success", head, "main", "2026-12-04T12:01:00Z", "skipped", merge, head, false},
		{"missing deploy", "success", head, "main", "2026-12-04T12:01:00Z", "", merge, head, false},
		{"unrelated history", "success", head, "main", "2026-12-04T12:01:00Z", "success", other, head, false},
		{"stale site", "success", head, "main", "2026-12-04T12:01:00Z", "success", merge, other, false},
		{"pipeline predates merge", "success", head, "main", "2026-12-04T12:00:00Z", "success", merge, head, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
				switch tool {
				case "delivery_branch":
					return json.Marshal(doc{"name": args["branch"], "commit": doc{"id": head}})
				case "delivery_pipelines":
					if args["ref"] != "main" || args["sha"] != head {
						t.Fatalf("pipeline query = %v", args)
					}
					return json.Marshal([]glPipeline{{ID: 204, Status: tc.status, SHA: tc.pipelineSHA, Ref: tc.pipelineRef, UpdatedAt: tc.at}})
				case "pipeline_jobs":
					jobs := []doc{{"id": 1, "name": "deploy-dev-next", "status": "success"}}
					if tc.jobStatus != "" {
						jobs = append(jobs, doc{"id": 2, "name": "deploy-next", "status": tc.jobStatus})
					}
					return json.Marshal(jobs)
				case "delivery_merge_base":
					if args["merge"] != merge || args["head"] != head {
						t.Fatalf("ancestry query = %v", args)
					}
					return json.Marshal(doc{"id": tc.ancestor})
				default:
					return nil, fmt.Errorf("unexpected read %s", tool)
				}
			}
			proofs, err := observeGitLabInstallation(t.Context(), read, deploy, "main", merges,
				func(_ context.Context, _ string) (string, error) { return tc.health, nil })
			if err != nil || (proofs[merge] != nil) != tc.want {
				t.Fatalf("installation = %+v, %v", proofs, err)
			}
			if tc.want && (proofs[merge].Pipeline != 204 || proofs[merge].Jobs["deploy-next"] != 2 ||
				proofs[merge].HealthSHA != head || proofs[merge].Policy != deploy.policyKey()) {
				t.Fatalf("incomplete installation receipt: %+v", proofs[merge])
			}
		})
	}
}
