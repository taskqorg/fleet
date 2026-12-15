package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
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

// The observer and reducer share scope, wait reasons, and acceptance rules.
// A legacy merge-only proof and another project's receipt must leave the task
// waiting. Recovery must not replay the original execution.
func TestGitLabInstalledTaskReconciliation(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project, repo = "deployed-gitlab", "example/project"
	const remote = "https://gitlab.example.com/" + repo
	jobs := []string{"deploy-dev-next", "deploy-next"}
	headers := e.ownerHeaders()
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{{"remote": remote + ".git", "forge": "gitlab"}}, "integration": doc{"autoAccept": true},
			"delivery": doc{"gitlab": doc{"deployJobs": jobs}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "GitLab deployment fixture."}},
	}}, headers, &doc{})
	for i, tc := range []struct {
		name, requirements, want string
	}{
		{"auto accepted", "{}", "completed"},
		{"owner acceptance required", `{"acceptance":"human"}`, "waiting"},
		{"explicit live check stays required", `{"liveCheck":"Verify the installed service"}`, "in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			merged := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			url := fmt.Sprintf("%s/-/merge_requests/%d", remote, i+1)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting result',
				created_at=$3,completion_requirements=$4,result_destination=$5 WHERE id=$1`, id, project, merged.Add(-time.Hour), tc.requirements, url)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2,ended_at=$3 WHERE id=$1", run, project, merged)
			pr := deliveryMergedPR{URL: url, Repo: repo, Number: int64(i + 1), Branch: "fleet/" + sid, HeadSHA: strings.Repeat("a", 40),
				MergeSHA: strings.Repeat("b", 40), MergedAt: merged.Format(time.RFC3339), Stage: "merged", DeliveredAt: merged.Format(time.RFC3339), Delivered: true}
			receipt := &gitLabInstallation{Policy: (gitLabDeployment{DeployJobs: jobs}).policyKey(), Branch: "main",
				SHA: strings.Repeat("c", 40), Pipeline: 123, Jobs: map[string]int64{jobs[0]: 1, jobs[1]: 2},
				At: merged.Add(time.Minute).Format(time.RFC3339)}
			write := func(fn func(*Request) error) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
					t.Fatal(err)
				}
			}
			write(func(q *Request) error {
				task, err := taskLoad(q, id)
				if err != nil {
					return err
				}
				if err := retainTaskDelivery(q, task, pr); err != nil {
					return err
				}
				linked, err := q.db().TaskLinkedGitLabMRs(q.ctx(), db.TaskLinkedGitLabMRsParams{
					ProjectID: ptr(project), Prefix: remote + "/-/merge_requests/",
				})
				if err == nil && !slices.Contains(linked, pr.Number) {
					return fmt.Errorf("expected exact linked merge request %d, got %v", pr.Number, linked)
				}
				return err
			})
			wake := func() {
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			}
			wake()
			checkWait := func() {
				t.Helper()
				var task contract.TaskDetail
				e.opInto(t, "task_get", doc{"taskId": id}, headers, &task)
				if task.State != "waiting" || task.NextAction == nil || task.NextAction.Kind != contract.TaskNextActionKindDelivery {
					t.Fatalf("unverified install should wait for delivery: %s %+v", task.State, task.NextAction)
				}
				write(func(q *Request) error {
					task, err := taskLoad(q, id)
					if err != nil {
						return err
					}
					if err := recoveryControlReady(q, task, db.TaskAcceptanceExecutionRow{}, "delivery", "fail", false, false); !errors.Is(err, errRecoveryDeliveryPending) {
						return fmt.Errorf("recovery eligibility: %v", err)
					}
					return nil
				})
			}
			checkWait()
			observe := func(receiptProject string) {
				write(func(q *Request) error {
					return deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{repo: {
						projects: []string{project}, delivered: []deliveryMergedPR{pr},
						gitLabInstalls: map[string]map[string]*gitLabInstallation{receiptProject: {pr.MergeSHA: receipt}},
					}}})
				})
				wake()
			}
			observe("different-project")
			checkWait()
			observe(project)
			var task contract.TaskDetail
			e.opInto(t, "task_get", doc{"taskId": id}, headers, &task)
			if string(task.State) != tc.want {
				t.Fatalf("state = %s, want %s (next: %+v)", task.State, tc.want, task.NextAction)
			}
			if i == 1 && task.DeliveredResult == nil {
				t.Fatalf("expected a human acceptance offer, got %+v", task.DeliveredResult)
			}
			if i == 2 && (task.AcceptedAt != nil || task.NextAction == nil || task.NextAction.Kind != contract.TaskNextActionKindRun) {
				t.Fatalf("expected a separate live check after installation, got %+v", task.NextAction)
			}
		})
	}
}

// A linked request that Fleet or a person closed reports its closure even when no technical blocker names it,
// so the retained task stage does not stay at the last open-list sample (T-CBZ-175: pr_ci on a replan-closed MR).
func TestReadLinkedGitLabRequestsReportsClosedRequests(t *testing.T) {
	head := strings.Repeat("a", 40)
	read := func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
		if tool != "delivery_mr" || args["mr_iid"] != "219" {
			t.Fatalf("unexpected read %s %v", tool, args)
		}
		return jsonBytes(glMR{IID: 219, State: "closed", SHA: head, SourceBranch: "fleet/session",
			WebURL: "https://gitlab.example.com/group/repo/-/merge_requests/219", ClosedAt: "2026-12-14T21:13:49.418Z"}), nil
	}
	got := readLinkedGitLabRequests(t.Context(), read, "gitlab.example.com", "group/repo", []int64{219}, nil, nil, map[int64]deliveryRevision{})
	if len(got) != 1 || got[0].Stage != "closed" || got[0].Number != 219 || got[0].HeadSHA != head ||
		got[0].Branch != "fleet/session" || got[0].ClosedAt != "2026-12-14T21:13:49.418Z" {
		t.Fatalf("closed linked request = %+v, want one closed observation", got)
	}
}
