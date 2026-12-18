package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestCIPendingStall(t *testing.T) {
	ended := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	latest := db.TaskAcceptanceExecutionRow{EndedAt: &ended}
	sha := strings.Repeat("a", 40)
	base := deliveryRecoveryObservation{head: sha, url: "https://example.test/pull/7", running: true}
	for _, c := range []struct {
		name   string
		mutate func(*deliveryRecoveryObservation)
		latest db.TaskAcceptanceExecutionRow
		want   bool
	}{
		{"pending 59 minutes", func(o *deliveryRecoveryObservation) { o.readAt = ended.Add(59 * time.Minute) }, latest, false},
		{"pending 60 minutes", func(o *deliveryRecoveryObservation) { o.readAt = ended.Add(60 * time.Minute) }, latest, true},
		{"queued 90 minutes", func(o *deliveryRecoveryObservation) {
			o.running, o.queued, o.readAt = false, true, ended.Add(90*time.Minute)
		}, latest, true},
		{"result reported", func(o *deliveryRecoveryObservation) { o.running, o.readAt = false, ended.Add(3*time.Hour) }, latest, false},
		{"draft", func(o *deliveryRecoveryObservation) { o.draft, o.readAt = true, ended.Add(3*time.Hour) }, latest, false},
		{"run still open", func(o *deliveryRecoveryObservation) { o.readAt = ended.Add(3 * time.Hour) }, db.TaskAcceptanceExecutionRow{}, false},
	} {
		o := base
		c.mutate(&o)
		since, reason, ok := ciPendingStall(o, c.latest)
		if ok != c.want {
			t.Fatalf("%s: stalled = %v, want %v", c.name, ok, c.want)
		}
		if ok && (!since.Equal(ended) || !strings.Contains(reason, o.url) || !strings.Contains(reason, sha)) {
			t.Fatalf("%s: since %v reason %q", c.name, since, reason)
		}
	}
}

// A worker that only waits for CI ends its run instead of sleeping.
func TestCodingWorkerEndsRunWhileCIPending(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config", "agents", "coding-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Do not sleep or poll while CI runs", "waiting for CI", "request_merge right after mark_ready"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("coding-worker instructions lack %q", want)
		}
	}
}

// The real recovery pass observes a published head from the forge and admits
// at most one coding turn for a failed pipeline run. An already requested exact-head
// review owns the green result without a coding turn.
func TestManagedCIResultContinuation(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, provider, host, result, first string
	}{
		{"github failure", "github", "github.com", "failure", ""},
		{"gitlab failure", "gitlab", "gitlab.example.com", "failure", ""},
		{"github green", "github", "github.com", "success", ""},
		{"gitlab green", "gitlab", "gitlab.example.com", "success", ""},
		{"gitlab managed first", "gitlab", "gitlab.example.com", "failure", "managed"},
		{"gitlab lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"gitlab mixed case lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"gitlab mixed case managed first", "gitlab", "gitlab.example.com", "failure", "managed"},
		{"gitlab empty jobs lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"gitlab empty jobs managed first", "gitlab", "gitlab.example.com", "failure", "managed"},
		{"gitlab malformed jobs managed first", "gitlab", "gitlab.example.com", "failure", "managed"},
		{"gitlab malformed jobs lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"gitlab jobs timeout managed first", "gitlab", "gitlab.example.com", "failure", "managed"},
		{"gitlab jobs timeout lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"gitlab jobs denied managed first", "gitlab", "gitlab.example.com", "failure", "managed"},
		{"gitlab jobs denied lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"gitlab jobs denied ready receipt", "gitlab", "gitlab.example.com", "failure", ""},
		{"gitlab mr denied", "gitlab", "gitlab.example.com", "failure", ""},
		{"gitlab mismatched pipeline head", "gitlab", "gitlab.example.com", "failure", ""},
		{"gitlab mismatched published head with jobs denied", "gitlab", "gitlab.example.com", "failure", ""},
		{"gitlab cancelled job lifecycle first", "gitlab", "gitlab.example.com", "failure", "lifecycle"},
		{"github refused lifecycle", "github", "github.com", "failure", "refused"},
		{"github proof-only draft fallback", "github", "github.com", "failure", "draft-fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := "invented-ci-" + strings.ReplaceAll(tc.name, " ", "-")
			ref := contract.RepoRef{Provider: tc.provider, Host: tc.host, Slug: "invented/" + project}
			if strings.Contains(tc.name, "mixed case") {
				ref.Slug = "Invented/" + project
			}
			base := "https://" + ref.Host + "/" + ref.Slug
			e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
				"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
					"repos":     []doc{{"remote": base + ".git", "forge": ref.Provider}},
					"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented CI fixture."}},
			}}, e.ownerHeaders(), &doc{})
			id, sid, run := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1", id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", run, project)
			pipelineID := int64(12)
			jobID := int64(7)
			head, branch := strings.Repeat("a", 40), "fleet/"+sid
			change, jobURL := base+"/pull/42", base+"/actions/runs/12/job/7"
			if ref.Provider == "gitlab" {
				change, jobURL = base+"/-/merge_requests/42", base+"/-/jobs/7"
			}
			write := func(fn func(*Request) error) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
					t.Fatal(err)
				}
			}
			write(func(q *Request) error {
				record := contract.PublishingHostRecord{ProjectId: &project, SourceExecutionId: &run,
					Number: 42, State: "OPEN", Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
					HeadSha: head, Branch: branch, BaseBranch: ptr("main"), Url: change}
				record.IsDraft = true
				if err := audit(q, "publishing:"+ref.Slug, "publish_draft", nil, record, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				if tc.first != "" {
					return nil // the forge can observe readiness before the publishing receipt catches up
				}
				record.IsDraft = false
				return audit(q, "publishing:"+ref.Slug, "mark_ready", nil, record, auditExtra{ProjectID: &project})
			})

			const excerpt = "error: invented regression [REDACTED]"
			jobDetailsUnavailable := strings.Contains(tc.name, "malformed jobs") ||
				strings.Contains(tc.name, "jobs timeout") || strings.Contains(tc.name, "jobs denied")
			refusedGitLab := strings.Contains(tc.name, "mr denied") || strings.Contains(tc.name, "mismatched")
			status, reads := "pending", 0
			read := func(ctx context.Context, pid, tool string, args map[string]string) ([]byte, error) {
				if pid != project {
					t.Fatalf("forge read in %q, want %q", pid, project)
				}
				if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok {
					*at = time.Now()
				}
				switch tool {
				case "pull_get":
					pr := ghPull{Number: 42, State: "open", URL: change, Mergeable: ptr(true), MergeState: "clean"}
					pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, ref.Slug, "main"
					return jsonBytes(pr), nil
				case "delivery_required_checks":
					return []byte(`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"unit"}]}}]`), nil
				case "delivery_required_branch":
					return []byte(`{"name":"main"}`), nil
				case "delivery_check_runs":
					check := deliveryGitHubCheck{ID: 15, Head: head, Name: "unit", Status: "in_progress", Conclusion: status, DetailsURL: jobURL, URL: jobURL}
					check.App.Slug = "github-actions"
					optionalURL := base + "/actions/runs/13/job/90"
					optional := deliveryGitHubCheck{ID: 90, Head: head, Name: "optional", Status: "completed", Conclusion: "failure", DetailsURL: optionalURL, URL: optionalURL}
					optional.App.Slug = "github-actions"
					if status != "pending" {
						check.Status = "completed"
					}
					return jsonBytes(doc{"total_count": 2, "check_runs": []deliveryGitHubCheck{check, optional}}), nil
				case "delivery_check_annotations":
					return []byte("[]"), nil
				case "delivery_merge_queue_entry":
					pr := doc{"number": 42, "state": "OPEN", "headRefOid": head}
					return jsonBytes(doc{"data": doc{"repository": doc{"pullRequest": pr}}}), nil
				case "delivery_mr":
					pipelineStatus := status
					if status == "failure" {
						pipelineStatus = "failed"
					}
					mrHead, pipelineHead, mergeStatus := head, head, "mergeable"
					if pipelineStatus == "failed" {
						switch {
						case strings.Contains(tc.name, "mr denied"):
							return nil, &HTTPError{Code: 403, Msg: "forbidden"}
						case strings.Contains(tc.name, "mismatched pipeline head"):
							pipelineHead, mergeStatus = strings.Repeat("b", 40), "ci_still_running"
						case strings.Contains(tc.name, "mismatched published head"):
							mrHead = strings.Repeat("b", 40)
							pipelineHead = mrHead
						}
					}
					return jsonBytes(glMR{IID: 42, SHA: mrHead, State: "opened", SourceProjectID: 1, TargetProjectID: 1,
						SourceBranch: branch, TargetBranch: "main", DetailedMergeStatus: mergeStatus, WebURL: change,
						HeadPipeline: &glMRPipeline{ID: pipelineID, SHA: pipelineHead, Status: pipelineStatus}}), nil
				case "pipeline_jobs":
					if args["pipeline_id"] != strconv.FormatInt(pipelineID, 10) {
						t.Fatalf("wrong GitLab pipeline: %v", args)
					}
					if refusedGitLab && !strings.Contains(tc.name, "mismatched published head") {
						t.Fatalf("unproved GitLab pipeline attempted job discovery")
					}
					switch {
					case strings.Contains(tc.name, "malformed jobs"):
						return []byte(`[{"id":7,"name":"bad-partial-result","status":"failed"},{"id":"invalid"}]`), nil
					case strings.Contains(tc.name, "jobs timeout"):
						return nil, context.DeadlineExceeded
					case strings.Contains(tc.name, "jobs denied"):
						return nil, &HTTPError{Code: 403, Msg: "forbidden"}
					}
					if strings.Contains(tc.name, "empty jobs") {
						return jsonBytes([]doc{}), nil
					}
					if strings.Contains(tc.name, "cancelled job") {
						return jsonBytes([]doc{{"id": jobID, "name": "a-cancelled", "status": "canceled"},
							{"id": jobID + 1, "name": "unit", "status": "failed", "web_url": jobURL}}), nil
					}
					return jsonBytes([]doc{{"id": jobID, "name": "unit", "status": "failed", "web_url": jobURL}}), nil
				case "delivery_job_excerpt":
					reads++
					if status != "failure" || args["job_id"] != strconv.FormatInt(jobID, 10) || args["head"] != head ||
						args["branch"] != branch || args["host"] != ref.Host {
						t.Fatalf("unexpected job excerpt read: %v", args)
					}
					return jsonBytes(contract.PublishingCILogsReply{Provider: contract.PublishingProvider(ref.Provider),
						Host: ref.Host, Repo: ref.Slug, Branch: branch, HeadSha: head, JobId: jobID,
						RunId: ptr(int64(pipelineID)), PipelineId: ptr(int64(pipelineID)), Excerpt: excerpt,
						Windows: []contract.PublishingCIWindow{{Source: contract.PublishingCIWindowSourceLog, EndByte: int64(len(excerpt))}}}), nil
				default:
					t.Fatalf("unexpected forge read %q", tool)
					return nil, nil
				}
			}
			poll := func() { deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read) }
			admitted := func() (int, string, string) {
				t.Helper()
				var count int
				var eid, input string
				err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), coalesce(max(id), ''),
					coalesce(max(data->'dispatch'->>'input'), '') FROM execution
					WHERE session_id=$1 AND id<>$2 AND kind='agent_run'`, sid, run).Scan(&count, &eid, &input)
				if err != nil {
					t.Fatal(err)
				}
				return count, eid, input
			}
			poll()
			if count, _, _ := admitted(); count != 0 || reads != 0 {
				t.Fatalf("pending CI started %d turns and read %d logs", count, reads)
			}
			status = tc.result
			if status == "success" {
				// Exercise the exact-head review guard. A reviewer waiting on a
				// placement defect is visible to review recovery, but does not
				// count as pending primary work that would short-circuit polling.
				review, reviewSession := newID(), newID()
				lifecycleSQL(t, e, `INSERT INTO session(id,project_id,created_by_execution_id,directed_by,payload)
					VALUES($1,$2,$3,$4,'{"access":"read","role":"reviewer"}')`, reviewSession, project, run, testOwnerEmail)
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,directed_by,wait_reason,data)
					VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4,'placement', $5)`, review, reviewSession, project, testOwnerEmail,
					jsonBytes(doc{"placementDefect": true, "dispatch": doc{"input": "Review exact head " + head, "access": "read"}}))
				poll()
				if count, _, _ := admitted(); count != 0 || reads != 0 {
					t.Fatalf("green CI with exact-head review started %d coding turns or read %d logs", count, reads)
				}
				return
			}
			failed := deliveryMergedPR{Repo: ref.Slug, Number: 42, URL: change, Branch: branch,
				HeadSHA: head, Stage: string(contract.DeliveryStagePrFailed)}
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
				id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: failed}), deliveryCheckKey(id, "", failed))
			wake := func() {
				write(func(q *Request) error { return wakeTask(q, id) })
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			}
			if refusedGitLab {
				wake()
				poll()
				if count, _, _ := admitted(); count != 0 || reads != 0 {
					t.Fatalf("unproved GitLab failure: got %d turns and %d log reads", count, reads)
				}
				return
			}
			if tc.first == "draft-fallback" {
				// No provider run ID or ready receipt exists. The original fallback remains available.
				wake()
				if count, _, _ := admitted(); count != 1 {
					t.Fatalf("draft fallback admitted %d writer turns, want one", count)
				}
				return
			}
			if tc.first != "" {
				key := deliveryBlocker{Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug}.repositoryKey()
				deliveryMu.Lock()
				previous := deliveryLast
				deliveryMu.Unlock()
				t.Cleanup(func() {
					deliveryMu.Lock()
					deliveryLast = previous
					deliveryMu.Unlock()
				})
				setFacts := func() {
					revision := deliveryRevision{Branch: branch, Head: head, Pipeline: &glMRPipeline{ID: pipelineID, SHA: head, Status: "failed"}}
					evidence := deliveryEvidence{Changes: map[int64]deliveryRevision{42: revision}}
					deliveryMu.Lock()
					deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project}, ci: evidence}}}
					deliveryMu.Unlock()
				}
				setFacts()
				finishRun := func(want int) {
					t.Helper()
					count, _, _ := admitted()
					if count != want {
						t.Fatalf("admitted %d writer turns, want %d", count, want)
					}
					lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()
						WHERE session_id=$1 AND id<>$2 AND state<>'succeeded'`, sid, run)
					lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered'
						WHERE session_id=$1 AND execution_id IS NOT NULL`, sid)
					lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, id, awaitingDeliveryProof)
				}
				switch tc.first {
				case "refused":
					lifecycleSQL(t, e, `UPDATE session SET archived_at=now() WHERE id=$1`, sid)
					wake()
					finishRun(0)
					lifecycleSQL(t, e, `UPDATE session SET archived_at=NULL WHERE id=$1`, sid)
					poll()
					finishRun(1)
				case "lifecycle":
					wake()
					finishRun(1)
					poll()
					finishRun(1)
				case "managed":
					poll()
					finishRun(1)
					if jobDetailsUnavailable {
						_, _, input := admitted()
						if reads != 0 || !strings.Contains(input, "Failed required check GitLab pipeline") ||
							!strings.Contains(input, "Failed-job log excerpt unavailable") || strings.Contains(input, "bad-partial-result") {
							t.Fatalf("admitted without verified job detail: reads=%d input=%q", reads, input)
						}
					}
					var storedChange string
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'change' FROM audit_log
						WHERE target='task:'||$1 AND field='delivery-recovery-admission'`, id).Scan(&storedChange); err != nil ||
						storedChange != ref.Provider+":"+ref.Host+"/"+ref.Slug+"#42" {
						t.Fatalf("historical managed spelling was changed: %q, %v", storedChange, err)
					}
					wake()
					finishRun(1)
				}
				pipelineID++
				if ref.Provider == "github" {
					jobURL = base + "/actions/runs/" + strconv.FormatInt(pipelineID, 10) + "/job/7"
				}
				setFacts()
				poll()
				finishRun(2)
				if tc.first == "managed" {
					// A reused workflow ID on a distinct head cannot refer to the old admission.
					head = strings.Repeat("b", 40)
					failed.HeadSHA = head
					lifecycleSQL(t, e, `UPDATE task_delivery_result SET proof=$2, verification_key=$3 WHERE task_id=$1`,
						id, jsonBytes(deliverySnapPR{deliveryMergedPR: failed}), deliveryCheckKey(id, "", failed))
					write(func(q *Request) error {
						record := contract.PublishingHostRecord{ProjectId: &project, SourceExecutionId: &run,
							Number: 42, State: "OPEN", Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
							HeadSha: head, Branch: branch, BaseBranch: ptr("main"), Url: change}
						return audit(q, "publishing:"+ref.Slug, "republish_draft", nil, record, auditExtra{ProjectID: &project})
					})
					setFacts()
					poll()
					finishRun(3)
				}
				return
			}
			wake()
			if count, _, _ := admitted(); count != 0 {
				t.Fatalf("generic lifecycle wake started %d turns before the scoped CI read", count)
			}
			poll()
			count, eid, input := admitted()
			if jobDetailsUnavailable {
				if count != 1 || reads != 0 || !strings.Contains(input, "Failed required check GitLab pipeline") ||
					!strings.Contains(input, "Failed-job log excerpt unavailable") {
					t.Fatalf("managed ready receipt admitted %d writer turns, read %d jobs, input=%q", count, reads, input)
				}
				return
			}
			if count != 1 || reads != 1 || !strings.Contains(input, branch) || !strings.Contains(input, head) ||
				!strings.Contains(input, "Failed required check unit") || !strings.Contains(input, jobURL) ||
				!strings.Contains(input, "Failed-job log excerpt") || !strings.Contains(input, excerpt) {
				t.Fatalf("failed CI did not admit one same-branch turn with verified evidence: count=%d reads=%d input=%q", count, reads, input)
			}
			lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',ended_at=now() WHERE id=$1`, eid)
			lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE execution_id=$1`, eid)
			// A different failed job in the same run is the same pipeline result.
			jobID = 8
			jobURL = strings.TrimSuffix(jobURL, "7") + "8"
			poll()
			if count, _, _ := admitted(); count != 1 {
				t.Fatalf("same result admitted %d attempts, want 1", count)
			}
			var skipped bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT FROM audit_log
				WHERE target='task:'||$1 AND field='delivery-recovery-skip' AND value->>'reason'='failed-ci-run-already-admitted')`,
				id).Scan(&skipped); err != nil || !skipped {
				t.Fatalf("repeated pipeline result bypassed the admission fence: recorded=%t, err=%v", skipped, err)
			}
		})
	}
}
