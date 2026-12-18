package main

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestGitLabFallbackBeforeExactPipeline(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name           string
		lifecycleFirst bool
		progress       bool
		firstExact     bool
	}{
		{"fallback then managed first", false, false, false},
		{"fallback then lifecycle first", true, false, false},
		{"completed fallback then lifecycle with new progress", true, true, false},
		{"different identified pipeline managed first", false, true, true},
		{"different identified pipeline lifecycle first", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := "invented-fallback-transition"
			ref := contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.com", Slug: "invented/fallback-transition"}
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

			pipelineID := int64(12)
			status := "failed"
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
					if args["pipeline_id"] != strconv.FormatInt(pipelineID, 10) {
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
			if tc.firstExact {
				setFacts()
			} else {
				deliveryMu.Lock()
				deliveryLast = deliveryState{}
				deliveryMu.Unlock()
			}
			wake()
			finish(1)
			var matchingWake bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT FROM audit_log
				WHERE target='task:'||$1 AND field='failed_delivery_wake'
				AND value->>'head'=$2 AND value->>'branch'=$3
				AND (value ? 'change')=$4 AND (value ? 'fingerprint')=$4)`,
				id, head, branch, tc.firstExact).Scan(&matchingWake); err != nil || !matchingWake {
				t.Fatalf("expected actual wake row exact=%v: row=%v err=%v", tc.firstExact, matchingWake, err)
			}
			if tc.firstExact {
				pipelineID++
			}

			if tc.progress {
				// The second lifecycle turn must satisfy the real recovery
				// progress requirement, independently of CI identity.
				write(func(q *Request) error {
					return audit(q, "forge:"+ref.Slug+":"+head, "code-review", nil,
						doc{"taskId": id, "headSha": head}, auditExtra{ProjectID: &project})
				})
			}
			setFacts()
			first, second := poll, wake
			if tc.lifecycleFirst {
				first, second = wake, poll
			}
			first()
			firstWant := 2
			if tc.lifecycleFirst && !tc.firstExact {
				firstWant = 1
			}
			finish(firstWant)
			t.Logf("writer admissions after first identified observation: %d", firstWant)
			second()
			finish(2)
			first()
			finish(2)
		})
	}
}
