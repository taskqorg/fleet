package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

func TestGitHubMissingCIWakeFollowsManagedHeadReceiptOnce(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "fleet"
	const number int64 = 2379002
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo}
	isolateMissingCIBaseObservation(t, project, ref, number)
	e.opInto(t, "project_create", doc{"id": project, "requestId": "missing-ci-project", "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + ref.Slug + ".git"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented missing-CI fixture."}},
	}}, e.ownerHeaders(), &doc{})
	task, session, source := newID(), newID(), newID()
	lifecycleTask(t, e, task, session, source, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, task, project, awaitingDeliveryProof)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, session, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=now()-interval '14 minutes' WHERE id=$1`, source, project)

	branch := "fleet/" + session
	receipt := func(field, head string, draft bool, age time.Duration) {
		t.Helper()
		value := doc{"sourceExecutionId": source, "number": number, "branch": branch, "headSha": head,
			"baseBranch": "main", "provider": "github", "host": "github.com", "state": "open", "isDraft": draft, "result": doc{"isDraft": draft}}
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload)
			VALUES($1,$2,$3,$4,'synthetic',$5,$6,'{}')`,
			newID(), "publishing:"+ref.Slug, field, jsonBytes(value), project, time.Now().Add(-age))
	}
	poll := func(head string, failed bool, readOffset time.Duration) {
		t.Helper()
		f := newGitHubAbsentCIFixture(head, branch, number, time.Now().UTC().Add(readOffset+2*time.Second))
		if failed {
			f.checks = jsonBytes(doc{"total_count": 1, "check_runs": []doc{{
				"id": 9, "head_sha": head, "name": "go", "status": "completed", "conclusion": "failure",
				"details_url": "https://github.com/" + ref.Slug + "/actions/runs/101/job/201",
				"app":         doc{"slug": "github-actions"},
			}}})
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil,
			func(ctx context.Context, useProject, op string, args map[string]string) ([]byte, error) {
				if useProject != project {
					t.Errorf("unexpected fixture project %q", useProject)
				}
				switch op {
				case "delivery_check_annotations":
					return json.Marshal([]doc{})
				case "delivery_job_excerpt":
					if !failed {
						t.Error("no-run observation must never fetch a failed job excerpt")
					}
					return json.Marshal(doc{})
				}
				return f.read(ctx, op, args)
			})
	}
	assertAdmissions := func(want int) {
		t.Helper()
		var admissions, runs int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission' AND value ? 'githubFailedHead'),
			(SELECT count(*) FROM execution WHERE task_id=$1 AND id<>$2 AND kind='agent_run'
			 AND data#>>'{dispatch,input}' LIKE '%No CI workflow run more than ten minutes%')`, task, source).Scan(&admissions, &runs); err != nil {
			t.Fatal(err)
		}
		if admissions != want || runs != want {
			t.Fatalf("managed admissions=%d and recovery executions=%d, want %d each", admissions, runs, want)
		}
	}
	finish := func(head string) {
		t.Helper()
		var active string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'executionId' FROM audit_log
			WHERE target='task:'||$1 AND field='delivery-recovery-admission' AND value->>'githubFailedHead'=$2`,
			task, head).Scan(&active); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, active)
		lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE session_id=$1 AND execution_id=$2`, session, active)
		lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, task, awaitingDeliveryProof)
	}

	// Unknown CI preserves the ordinary review path. Confirm and settle only that distinct turn.
	finishOrdinary := func(required bool) {
		t.Helper()
		var run, input string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.id, e.data#>>'{dispatch,input}'
			FROM audit_log a JOIN execution e ON e.id=a.value->>'executionId'
			WHERE a.target='task:'||$1 AND a.field='delivery-recovery-admission'
			  AND NOT (a.value ? 'githubFailedHead') AND e.state NOT IN ('succeeded','failed')
			ORDER BY a.seq DESC LIMIT 1`, task).Scan(&run, &input); err != nil {
			if !required && errors.Is(err, pgx.ErrNoRows) {
				return
			}
			t.Fatal(err)
		}
		if !strings.Contains(input, "Arrange exact-head review") {
			t.Fatalf("unexpected ordinary action: %q", input)
		}
		t.Log("unknown CI admitted the existing exact-head review path, not a CI wake")
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, run)
		lifecycleSQL(t, e, `UPDATE queued_message SET state='delivered' WHERE session_id=$1 AND execution_id=$2`, session, run)
		lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, task, awaitingDeliveryProof)
	}
	head, nextHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	receipt("publish_draft", head, true, 20*time.Minute)
	poll(head, false, 0)
	assertAdmissions(0)
	finishOrdinary(true)
	receipt("mark_ready", head, false, 11*time.Minute)
	receipt("status", head, false, time.Minute)
	poll(head, false, 0)
	assertAdmissions(1)
	finish(head)
	poll(head, false, 0)
	assertAdmissions(1)
	poll(head, true, 0)
	assertAdmissions(1)
	// A fresh draft boundary invalidates earlier readiness even on the same SHA.
	receipt("mark_ready", nextHead, false, 14*time.Minute)
	receipt("status", nextHead, true, 2*time.Minute)
	receipt("status", nextHead, false, time.Minute)
	poll(nextHead, false, 0)
	assertAdmissions(1)
	finishOrdinary(false)
	// The new ready interval can earn one wake only after its own ten-minute window.
	poll(nextHead, false, 11*time.Minute)
	assertAdmissions(2)
}
