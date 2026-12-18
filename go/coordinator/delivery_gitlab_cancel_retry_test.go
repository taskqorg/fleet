package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestGitLabCanceledPipelineRetryAdmission(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, firstStatus string
		lifecycleFirst    bool
		legacyManaged     bool
		cancelAfterFailed bool
		want              int
	}{
		{name: "canceled then failed managed first", firstStatus: "canceled", want: 2},
		{name: "canceled then failed lifecycle first", firstStatus: "canceled", lifecycleFirst: true, want: 2},
		{name: "existing failed record managed first", firstStatus: "failed", want: 1},
		{name: "existing failed record lifecycle first", firstStatus: "failed", lifecycleFirst: true, want: 1},
		{name: "legacy canceled ambiguity managed first", firstStatus: "canceled", legacyManaged: true, want: 1},
		{name: "legacy canceled ambiguity lifecycle first", firstStatus: "canceled", lifecycleFirst: true, legacyManaged: true, want: 1},
		{name: "managed failed then canceled then failed", firstStatus: "failed", cancelAfterFailed: true, want: 2},
		{name: "lifecycle failed then canceled then failed", firstStatus: "failed", lifecycleFirst: true, cancelAfterFailed: true, want: 2},
		{name: "legacy managed failed then canceled then failed", firstStatus: "failed", legacyManaged: true, cancelAfterFailed: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := "invented-cancel-retry"
			ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.com", Slug: "invented/cancel-retry"}
			remote := "https://" + ref.Host + "/" + ref.Slug
			e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
				"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
					"repos": []doc{{"remote": remote + ".git", "forge": ref.Provider}}, "execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
				"contextFiles": []doc{{"path": "rules.md", "text": "Invented CI fixture."}},
			}}, e.ownerHeaders(), &doc{})
			id, sid, initialRun := newID(), newID(), newID()
			lifecycleTask(t, e, id, sid, initialRun, "succeeded")
			lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, id, project, awaitingDeliveryProof)
			lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
			lifecycleSQL(t, e, `UPDATE execution SET project_id=$2 WHERE id=$1`, initialRun, project)
			head, branch := strings.Repeat("a", 40), "fleet/"+sid
			url := remote + "/-/merge_requests/42"
			write := func(fn func(*Request) error) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
					t.Fatal(err)
				}
			}
			write(func(q *Request) error {
				receipt := contract.PublishingHostRecord{ProjectId: &project, SourceExecutionId: &initialRun,
					Number: 42, State: "OPEN", Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
					HeadSha: head, Branch: branch, BaseBranch: ptr("main"), Url: url, IsDraft: true}
				return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, receipt, auditExtra{ProjectID: &project})
			})
			failed := deliveryMergedPR{Repo: ref.Slug, Number: 42, URL: url, Branch: branch,
				HeadSHA: head, Stage: string(contract.DeliveryStagePrFailed)}
			lifecycleSQL(t, e, `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3,$4)`,
				id, project, jsonBytes(deliverySnapPR{deliveryMergedPR: failed}), deliveryCheckKey(id, "", failed))

			const pipelineID = 12
			status := tc.firstStatus
			read := func(ctx context.Context, pid, tool string, args map[string]string) ([]byte, error) {
				if pid != project {
					t.Fatalf("unexpected provider project %q", pid)
				}
				if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok {
					*at = time.Now()
				}
				switch tool {
				case "delivery_mr":
					return jsonBytes(glMR{IID: 42, SHA: head, State: "opened", SourceProjectID: 1, TargetProjectID: 1,
						SourceBranch: branch, TargetBranch: "main", DetailedMergeStatus: "mergeable", WebURL: url,
						HeadPipeline: &glMRPipeline{ID: pipelineID, SHA: head, Status: status}}), nil
				case "pipeline_jobs":
					if args["pipeline_id"] != "12" {
						t.Fatalf("unexpected pipeline: %v", args)
					}
					return jsonBytes([]doc{{"id": 7, "name": "unit", "status": "failed", "web_url": remote + "/-/jobs/7"}}), nil
				case "delivery_job_excerpt":
					return nil, &HTTPError{Code: 403, Msg: "fixture excerpt unavailable"}
				default:
					t.Fatalf("unexpected provider read %s", tool)
					return nil, nil
				}
			}
			poll := func() { deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read) }
			wake := func() {
				write(func(q *Request) error { return wakeTask(q, id) })
				runLifecycleWake(t, e, "task:"+id, time.Now().Add(time.Second))
			}
			finish := func(want int) {
				t.Helper()
				var count int
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution
					WHERE session_id=$1 AND id<>$2 AND kind='agent_run'`, sid, initialRun).Scan(&count); err != nil || count != want {
					t.Fatalf("status=%q writer admissions=%d, want %d, error=%v", status, count, want, err)
				}
				lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()
					WHERE session_id=$1 AND id<>$2 AND state<>'succeeded'`, sid, initialRun)
				lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE session_id=$1 AND execution_id IS NOT NULL`, sid)
				lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, id, awaitingDeliveryProof)
			}
			key := deliveryBlocker{Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug}.repositoryKey()
			deliveryMu.Lock()
			saved := deliveryLast
			deliveryMu.Unlock()
			t.Cleanup(func() {
				deliveryMu.Lock()
				deliveryLast = saved
				deliveryMu.Unlock()
			})
			setFacts := func() {
				deliveryMu.Lock()
				defer deliveryMu.Unlock()
				deliveryLast = deliveryState{repos: map[string]*deliveryRepo{key: {projects: []string{project},
					ci: deliveryEvidence{Changes: map[int64]deliveryRevision{42: {Branch: branch, Head: head,
						Pipeline: &glMRPipeline{ID: pipelineID, SHA: head, Status: status}}}}}}}
			}
			setFacts()
			lifecycleInitial := tc.cancelAfterFailed && tc.lifecycleFirst
			if lifecycleInitial {
				wake()
			} else {
				poll()
			}
			finish(1)
			var field, firstFingerprint, outcome string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT field,value->>'fingerprint',coalesce(value->>'gitLabPipelineOutcome','') FROM audit_log
				WHERE target='task:'||$1 AND field IN ('delivery-recovery-admission','failed_delivery_wake')`, id).
				Scan(&field, &firstFingerprint, &outcome); err != nil {
				t.Fatal(err)
			}
			if lifecycleInitial {
				if field != "failed_delivery_wake" || outcome != "" {
					t.Fatalf("expected verified lifecycle wake, got %s outcome=%q", field, outcome)
				}
			} else if field != "delivery-recovery-admission" || outcome != status {
				t.Fatalf("expected managed admission outcome %q, got %s outcome=%q", status, field, outcome)
			}
			legacy := gitLabFailedCIRecoveryFingerprint(head, pipelineID)
			if (firstFingerprint == legacy) != (status == "failed") {
				t.Fatalf("unexpected legacy identity for status %q: %q", status, firstFingerprint)
			}
			if tc.legacyManaged {
				// Recreate the old persisted representation of the real admission above.
				lifecycleSQL(t, e, `UPDATE audit_log SET value=jsonb_set(value-'gitLabPipelineOutcome','{fingerprint}',to_jsonb($2::text))
					WHERE target='task:'||$1 AND field='delivery-recovery-admission'`, id, legacy)
			}
			poll()
			finish(1)

			if tc.cancelAfterFailed {
				status = "canceled"
				setFacts()
				poll()
				finish(tc.want)
				poll()
				finish(tc.want)
			}

			status = "failed"
			setFacts()
			first, second := poll, wake
			if tc.lifecycleFirst {
				first, second = wake, poll
			}
			first()
			finish(tc.want)
			second()
			finish(tc.want)
			first()
			finish(tc.want)
		})
	}
}
