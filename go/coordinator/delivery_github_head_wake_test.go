package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

func TestGitHubDeliveryWakesOncePerReadyPRHead(t *testing.T) {
	env := openTestCoordinator(t, false)
	const project = "fleet"
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: projectpublisher.Repo}
	env.opInto(t, "project_create", doc{"id": project, "requestId": "invented-ci-recovery-project", "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + ref.Slug + ".git"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented CI fixture."}},
	}}, env.ownerHeaders(), &doc{})
	task, session, publisher := newID(), newID(), newID()
	lifecycleTask(t, env, task, session, publisher, "succeeded")
	lifecycleSQL(t, env, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, task, project, awaitingDeliveryProof)
	lifecycleSQL(t, env, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, session, project)
	lifecycleSQL(t, env, `UPDATE execution SET project_id=$2 WHERE id=$1`, publisher, project)

	head, branch := strings.Repeat("a", 40), "fleet/"+session
	url := "https://github.com/" + ref.Slug + "/pull/42"
	target := deliveryRecoveryTarget{ref: ref, latestChange: true, sole: true, worker: db.DeliveryCIWorkersRow{
		ProjectID: ptr(project), TaskID: &task, SessionID: &session, ExecutionID: publisher,
		Head: head, Branch: branch, BaseBranch: "main", Number: "42",
	}}
	admit := func(ciRun int64, line string) {
		t.Helper()
		observed := deliveryRecoveryObservation{head: head, url: url, baseBranch: "main", readAt: time.Now().UTC(), check: "go", firstLine: line}
		if ciRun > 0 {
			observed.checkURL = fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", ref.Slug, ciRun, ciRun+100)
			observed.failedJob = deliveryFailedCIJob{id: ciRun + 100, run: ciRun}
		}
		if err := env.appStore.Write(env.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return admitDeliveryCIWorker(q, target, observed, nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertAdmissions := func(want int) {
		t.Helper()
		var turns, runs int
		if err := env.ownerStore.pool.QueryRow(env.ctx, `SELECT
			(SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='delivery-recovery-admission'),
			(SELECT count(*) FROM execution WHERE task_id=$1 AND id<>$2 AND kind='agent_run')`, task, publisher).Scan(&turns, &runs); err != nil {
			t.Fatal(err)
		}
		if turns != want || runs != want {
			t.Fatalf("managed admissions=%d and recovery executions=%d, want %d each", turns, runs, want)
		}
	}
	finish := func(execution string) {
		t.Helper()
		lifecycleSQL(t, env, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()
			WHERE task_id=$1 AND id=$2`, task, execution)
		lifecycleSQL(t, env, `UPDATE queued_message SET state='delivered' WHERE session_id=$1 AND execution_id=$2`, session, execution)
		lifecycleSQL(t, env, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, task, awaitingDeliveryProof)
	}

	const same = "example.go: invented assertion failed"
	admit(101, same)
	assertAdmissions(1)

	// The exact-run reader deployed before the new field still recognizes this admission.
	legacyRunFingerprint := (deliveryRecoveryObservation{head: head, failedJob: deliveryFailedCIJob{id: 201, run: 101}}).fingerprint(deliveryCheckFailed)
	var recordedHead, admissionExecution string
	if err := env.ownerStore.pool.QueryRow(env.ctx, `SELECT value->>'githubFailedHead',value->>'executionId' FROM audit_log
		WHERE target='task:'||$1 AND field='delivery-recovery-admission'
		AND value->>'change'=$2 AND value->>'fingerprint'=$3 AND value->>'executionId'<>''`,
		task, target.key(), legacyRunFingerprint).Scan(&recordedHead, &admissionExecution); err != nil || recordedHead != head {
		t.Fatalf("exact-run readback head=%q, want %q, error=%v", recordedHead, head, err)
	}

	// A coordinator upgrading from a row with only the old exact-run key still fences that run.
	lifecycleSQL(t, env, `UPDATE audit_log SET value=value-'githubFailedHead'
		WHERE target='task:'||$1 AND field='delivery-recovery-admission' AND value->>'executionId'=$2`, task, admissionExecution)
	finish(admissionExecution)
	admit(101, same)
	assertAdmissions(1)
	lifecycleSQL(t, env, `UPDATE audit_log SET value=value||jsonb_build_object('githubFailedHead',$3::text)
		WHERE target='task:'||$1 AND field='delivery-recovery-admission' AND value->>'executionId'=$2`, task, admissionExecution, head)
	admit(102, same)
	assertAdmissions(1)
	admit(103, "")
	assertAdmissions(1)

	// A new head earns a wake even when the provider only returns fallback evidence.
	originalHead, successorHead := head, strings.Repeat("b", 40)
	head, target.worker.Head = successorHead, successorHead
	const fallback = "invented missing workflow run"
	admit(0, fallback)
	assertAdmissions(2)
	var successorExecution string
	if err := env.ownerStore.pool.QueryRow(env.ctx, `SELECT value->>'executionId' FROM audit_log
		WHERE target='task:'||$1 AND field='delivery-recovery-admission' AND value->>'githubFailedHead'=$2`,
		task, successorHead).Scan(&successorExecution); err != nil {
		t.Fatal(err)
	}
	finish(successorExecution)

	// A later matching fallback fingerprint from another head cannot hide the established wake.
	head, target.worker.Head = originalHead, originalHead
	target.ref.Slug = strings.ToUpper(ref.Slug)
	admit(0, fallback)
	assertAdmissions(2)
	var skipped bool
	if err := env.ownerStore.pool.QueryRow(env.ctx, `SELECT EXISTS (SELECT FROM audit_log
		WHERE target='task:'||$1 AND field='delivery-recovery-skip' AND value->>'change'=$2
		AND value->>'head'=$3 AND value->>'reason'='failed-ci-head-already-admitted')`,
		task, target.key(), originalHead).Scan(&skipped); err != nil || !skipped {
		t.Fatalf("same-head fallback did not use the canonical prior admission: recorded=%v, error=%v", skipped, err)
	}

	// When only a legacy fallback matches, keep its recovery history. When the exact head also
	// matches, prefer that admitted head over the newer, unbound fallback.
	lifecycleSQL(t, env, `UPDATE audit_log SET value=value-'githubFailedHead'
		WHERE target='task:'||$1 AND field='delivery-recovery-admission' AND value->>'executionId'=$2`, task, successorExecution)
	target.ref = ref
	fallbackFingerprint := (deliveryRecoveryObservation{check: "go", firstLine: fallback}).fingerprint(deliveryCheckFailed)
	// The coordinator reads with wildcard visibility. These rows still have no authority in Fleet.
	lifecycleSQL(t, env, `INSERT INTO audit_log(id,target,field,value,actor,project_id,at,payload) VALUES
		($1,'task:'||$4,'delivery-recovery-admission',
		 jsonb_build_object('change',$5::text,'fingerprint',$6::text,'executionId','invented-foreign-head','githubFailedHead',$7::text),
		 'invented','invented-other-project',now(),'{}'),
		($2,'task:'||$4,'delivery-recovery-admission',
		 jsonb_build_object('change',$5::text,'fingerprint',$6::text,'executionId','invented-foreign-fallback'),
		 'invented','invented-other-project',now(),'{}'),
		($3,'task:'||$4,'delivery-recovery-admission',
		 jsonb_build_object('change',$5::text,'fingerprint',$6::text,'executionId','invented-unbound-project'),
		 'invented',NULL,now(),'{}')`, newID(), newID(), newID(), task, target.key(), fallbackFingerprint, successorHead)
	for _, tc := range []struct{ head, execution string }{{successorHead, successorExecution}, {originalHead, admissionExecution}} {
		if err := env.appStore.Read(env.ctx, nil, func(q *Request) error {
			raw, err := q.db().DeliveryRecoveryLast(q.ctx(), db.DeliveryRecoveryLastParams{
				TaskTarget: "task:" + task, ProjectID: project, Change: target.key(),
				Fingerprint: fallbackFingerprint, GithubFailedHead: tc.head,
			})
			if err != nil {
				return err
			}
			var outcome deliveryRecoveryAdmission
			if err := json.Unmarshal(raw, &outcome); err != nil {
				return err
			}
			if outcome.ExecutionID != tc.execution {
				return fmt.Errorf("head %s read execution %s, want %s", tc.head, outcome.ExecutionID, tc.execution)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
