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
	"github.com/jackc/pgx/v5"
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

// A GitLab MR published twice and then rebased as it merges (fast-forward, no merge_commit_sha) merges at a
// head no publication recorded. The observer links that merge to the task and carries it to installation only
// when the merged patch equals the published one (T-CBZ-188: !256 published at 35609ef8, merged at 62a7c59a,
// stuck at pr_ci). Changed content, an open request at a moved head and a GitHub merge at a moved head do not link.
func TestGitLabRebasedMergeReachesInstallation(t *testing.T) {
	const published = "@@ -10,3 +10,4 @@ def a():\n context\n-old\n+    new  value\n"
	for _, tc := range []struct {
		name, merged          string
		open, github          bool
		linked, problemRaised bool
	}{
		{name: "same patch rebased", merged: "@@ -12,3 +12,4 @@ def a():\n context\n-old\n+    new  value\n", linked: true},
		{name: "changed patch", merged: "@@ -12,3 +12,4 @@ def a():\n context\n-old\n+    other  value\n", problemRaised: true},
		{name: "re-indented patch", merged: "@@ -12,3 +12,4 @@ def a():\n context\n-old\n+  new  value\n", problemRaised: true},
		{name: "inner whitespace changed", merged: "@@ -12,3 +12,4 @@ def a():\n context\n-old\n+    new value\n", problemRaised: true},
		{name: "open request at a moved head", merged: published, open: true},
		{name: "github merge at a moved head", merged: published, github: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gitLabPatchCache.Clear() // Every case compares the same invented heads.
			e := openTestCoordinator(t, false)
			project, repo, host := "rebased-gitlab", "example/rebased", "gitlab.example.com"
			if tc.github {
				repo, host = githubPublicRepo, "github.com"
			}
			remote := "https://" + host + "/" + repo
			jobs := []string{"deploy-dev-next", "deploy-next"}
			settings := doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
				"repos": []doc{{"remote": remote + ".git", "forge": "gitlab"}}, "integration": doc{"autoAccept": true},
				"delivery": doc{"gitlab": doc{"deployJobs": jobs}}}
			if tc.github {
				settings["repos"] = []doc{{"remote": remote + ".git"}}
				delete(settings, "delivery")
			}
			e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
				"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "GitLab deployment fixture."}},
			}}, e.ownerHeaders(), &doc{})
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			merged := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Millisecond)
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting result',created_at=$3 WHERE id=$1`,
				id, project, merged.Add(-time.Hour))
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=$3,data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`,
				run, project, merged.Add(-time.Minute))
			const number = 256
			url := fmt.Sprintf("%s/-/merge_requests/%d", remote, number)
			if tc.github {
				url = fmt.Sprintf("%s/pull/%d", remote, number)
			}
			branch := "fleet/" + sid
			first, reviewed, rebased := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
			write := func(fn func(*Request) error) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
					t.Fatal(err)
				}
			}
			provider := "gitlab"
			if tc.github {
				provider = "github"
			}
			write(func(q *Request) error {
				var errs error
				for i, head := range []string{first, reviewed} {
					errs = errors.Join(errs, audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
						ProjectId: ptr(project), SourceExecutionId: &run, Repo: repo, Host: host, Provider: provider,
						Number: number, Branch: branch, HeadSha: head, Url: url, State: "OPEN",
						Result: jsonBytes(doc{"observedAt": merged.Add(time.Duration(i-30) * time.Minute)}),
					}, auditExtra{ProjectID: ptr(project)}))
				}
				return errs
			})
			mr := glMR{State: "merged", IID: number, WebURL: url, SHA: rebased, SourceBranch: branch, TargetBranch: "main",
				SourceProjectID: 7, TargetProjectID: 7, CreatedAt: merged.Add(-time.Hour).Format(time.RFC3339Nano),
				MergedAt: ptr(merged.Format(time.RFC3339Nano))}
			var prs []deliveryMergedPR
			switch {
			case tc.open:
				// As observeTaskDeliveries takes an open-list item.
				prs = []deliveryMergedPR{{Repo: repo, Number: number, URL: url, Branch: branch, HeadSHA: rebased, Stage: "pr_ci"}}
			case tc.github:
				at := merged.Format(time.RFC3339Nano)
				prs = []deliveryMergedPR{{Repo: repo, Number: number, URL: url, Branch: branch, HeadSHA: rebased, MergeSHA: rebased,
					MergedAt: at, DeliveredAt: at, Delivered: true, Stage: string(contract.DeliveryStageMerged)}}
			default:
				_, prs = gitlabDeliveryStages(project, host, repo, glRepo{merged: []glMR{mr}}, time.Now())
				if len(prs) != 1 || prs[0].MergeSHA != rebased {
					t.Fatalf("fast-forward merge must use the final head: %+v", prs)
				}
			}
			read := func(_ context.Context, tool string, args map[string]string) ([]byte, error) {
				if args["mr_iid"] != fmt.Sprint(number) {
					t.Fatalf("read %s for %v", tool, args)
				}
				switch tool {
				case "delivery_mr_versions":
					return json.Marshal([]doc{{"id": 3, "head_commit_sha": rebased}, {"id": 2, "head_commit_sha": reviewed},
						{"id": 1, "head_commit_sha": first}})
				case "delivery_mr_version":
					v := map[string]doc{"2": {"head_commit_sha": reviewed, "diff": published}, "3": {"head_commit_sha": rebased, "diff": tc.merged}}[args["version_id"]]
					return json.Marshal(doc{"id": json.Number(args["version_id"]), "head_commit_sha": v["head_commit_sha"],
						"diffs": []doc{{"old_path": "a.go", "new_path": "a.go", "a_mode": "100644", "b_mode": "100644", "diff": v["diff"]}}})
				}
				return nil, fmt.Errorf("unexpected read %s", tool)
			}
			if !tc.github {
				if err := markGitLabRebasedPatches(t.Context(), read, host, repo,
					map[int64]gitLabPublication{number: {Head: reviewed, Branch: branch}}, prs); err != nil {
					t.Fatal(err)
				}
			} else {
				// Even a GitHub observation carrying a patch verdict never links at a moved head.
				prs[0].gitLabPatchFrom, prs[0].gitLabPatchSame = reviewed, true
			}
			linked := tc.linked
			candidates, err := gitLabInstallationCandidates(e.ctx, e.app, project, prs)
			if err != nil || (len(candidates) == 1) != linked {
				t.Fatalf("installation candidates = %+v (%v), want linked %t", candidates, err, linked)
			}
			observe := func(installs map[string]*gitLabInstallation) {
				write(func(q *Request) error {
					return observeTaskDeliveries(q, map[string]*deliveryRepo{repo: {projects: []string{project}, delivered: prs,
						gitLabInstalls: map[string]map[string]*gitLabInstallation{project: installs}}})
				})
			}
			stage := func() (string, string) {
				t.Helper()
				var stage, head string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT proof->>'stage',proof->>'headSha' FROM task_delivery_result WHERE task_id=$1`,
					id).Scan(&stage, &head)
				if errors.Is(err, pgx.ErrNoRows) {
					return "", ""
				}
				if err != nil {
					t.Fatal(err)
				}
				return stage, head
			}
			problemCount := func() int {
				t.Helper()
				var n int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'
					AND text LIKE 'Merged content differs from the reviewed head%'`, rebasedMergeMismatchCause(id)).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			observe(nil)
			if !linked {
				if got, head := stage(); head == rebased {
					t.Fatalf("moved head linked: stage=%s head=%s", got, head)
				}
				if problems, want := problemCount(), map[bool]int{true: 1, false: 0}[tc.problemRaised]; problems != want {
					t.Fatalf("merged-content Problems = %d, want %d", problems, want)
				}
				return
			}
			if got, head := stage(); got != string(contract.DeliveryStageInstalling) || head != rebased {
				t.Fatalf("merged at rebased head: stage=%s head=%s", got, head)
			}
			observe(map[string]*gitLabInstallation{rebased: {Policy: (gitLabDeployment{DeployJobs: jobs}).policyKey(), Branch: "main",
				SHA: strings.Repeat("d", 40), Pipeline: 14967, Jobs: map[string]int64{jobs[0]: 1, jobs[1]: 2},
				At: merged.Add(time.Minute).Format(time.RFC3339Nano)}})
			if got, head := stage(); got != string(contract.DeliveryStageInstalled) || head != rebased {
				t.Fatalf("installed at rebased head: stage=%s head=%s", got, head)
			}
			if problemCount() != 0 {
				t.Fatal("a rebased merge with the reviewed patch raised a merged-content Problem")
			}
		})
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
