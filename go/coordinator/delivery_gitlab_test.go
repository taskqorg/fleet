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

// A linked request that Fleet or a person closed reports its closure even when no technical blocker names it,
// so the retained task stage does not stay at the last open-list sample (T-CBZ-175: pr_ci on a replan-closed MR).
func TestReadLinkedGitLabRequestsReportsClosedRequests(t *testing.T) {
	head := strings.Repeat("a", 40)
	startedAt := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	readAt := startedAt.Add(time.Second)
	read := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		if tool != "delivery_mr" || args["mr_iid"] != "219" {
			t.Fatalf("unexpected read %s %v", tool, args)
		}
		started, hasStart := ctx.Value(forgeStartedAtKey{}).(*time.Time)
		completed, hasCompletion := ctx.Value(forgeReadAtKey{}).(*time.Time)
		if !hasStart || !hasCompletion {
			t.Fatal("linked request does not carry its read interval")
		}
		*started, *completed = startedAt, readAt
		return jsonBytes(glMR{IID: 219, State: "closed", SHA: head, SourceBranch: "fleet/session",
			WebURL: "https://gitlab.example.com/group/repo/-/merge_requests/219", ClosedAt: "2026-12-14T21:13:49.418Z"}), nil
	}
	observed := map[int64]linkedHead{}
	got := readLinkedGitLabRequests(t.Context(), read, "gitlab.example.com", "group/repo", []int64{219}, nil, nil, map[int64]deliveryRevision{}, observed, false)
	if len(got) != 1 || got[0].Stage != "closed" || got[0].Number != 219 || got[0].HeadSHA != head ||
		got[0].Branch != "fleet/session" || got[0].ClosedAt != "2026-12-14T21:13:49.418Z" ||
		!got[0].linkedStartedAt.Equal(startedAt) || !got[0].linkedReadAt.Equal(readAt) {
		t.Fatalf("closed linked request = %+v, want one closed observation", got)
	}
	if want := (linkedHead{Head: head, State: "closed", StartedAt: startedAt, ReadAt: readAt}); observed[219] != want {
		t.Fatalf("linked head = %+v, want %+v", observed[219], want)
	}
}

func TestLinkedGitLabReadsRetainHeadAndSourceTime(t *testing.T) {
	for _, state := range []string{"opened", "merged", "closed"} {
		t.Run(state, func(t *testing.T) {
			at := time.Now().UTC()
			heads := map[int64]linkedHead{}
			head := strings.Repeat("b", 40)
			read := func(ctx context.Context, _ string, _ map[string]string) ([]byte, error) {
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = at
				return jsonBytes(glMR{IID: 219, State: state, SHA: head, SourceBranch: "fleet/x", WebURL: "https://gitlab.example.com/group/repo/-/merge_requests/219"}), nil
			}
			readLinkedGitLabRequests(t.Context(), read, "gitlab.example.com", "group/repo", []int64{219}, nil, nil, map[int64]deliveryRevision{}, heads, false)
			if got := heads[219]; got.Head != head || got.State != state || !got.ReadAt.Equal(at) {
				t.Fatalf("lost source observation: %+v", got)
			}
		})
	}
}
