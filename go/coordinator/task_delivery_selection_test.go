package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestInstalledDeliverySelectionKeepsDuplicateOutOfRecovery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "fleet"
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: githubPublicRepo}
	e.opInto(t, "project_create", doc{"id": project, "requestId": "selection-fixture", "content": doc{
		"settings": doc{"id": project, "name": "Fleet", "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + ref.Slug + ".git", "defaultBranch": "main"}},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented selection fixture."}},
	}}, e.ownerHeaders(), &doc{})
	task, duplicateSession, duplicateRun, selectedSession, selectedRun := newID(), newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, duplicateSession, duplicateRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,created_at=now()-interval '1 hour',
		result_destination='Reviewed pull request',completion_requirements='{"liveCheck":"Check the installed result","acceptance":"human"}'
		WHERE id=$1`, task, project)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}'
		WHERE id=$1`, duplicateSession, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", duplicateRun, project)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", selectedSession, task, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,ended_at)
		VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,now()-interval '20 minutes')`, selectedRun, task, selectedSession, project)
	selected := deliveryMergedPR{
		Repo: ref.Slug, Number: 41, URL: publishingGCURL(ref, 41), Branch: "fleet/" + selectedSession, HeadSHA: strings.Repeat("a", 40),
		MergeSHA: strings.Repeat("b", 40), MergedAt: time.Now().Add(-15 * time.Minute).UTC().Format(time.RFC3339),
		Stage: "installed", Release: "v1.261211.54", ReleaseTarget: strings.Repeat("c", 40), Delivered: true, ReleaseCovered: true,
		DeliveredAt: time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261211.54"}},
	}
	duplicate := deliveryMergedPR{Repo: ref.Slug, Number: 42, URL: publishingGCURL(ref, 42),
		Branch: "fleet/" + duplicateSession, HeadSHA: strings.Repeat("d", 40), Stage: "pr_open"}
	target := deliveryRecoveryTarget{ref: ref, worker: db.DeliveryCIWorkersRow{
		Number: "42", TaskID: &task, ProjectID: ptr(project), SessionID: &duplicateSession,
		ExecutionID: duplicateRun, Branch: duplicate.Branch, Head: duplicate.HeadSHA, BaseBranch: "main",
	}}
	write := func(fn func(*Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	write(func(q *Request) error {
		for _, receipt := range []struct {
			pr         deliveryMergedPR
			run, state string
		}{{selected, selectedRun, "MERGED"}, {duplicate, duplicateRun, "OPEN"}} {
			pr := receipt.pr
			if err := audit(q, "publishing:"+ref.Slug, "status", nil, contract.PublishingHostRecord{
				SourceExecutionId: &receipt.run, ProjectId: ptr(project), Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug,
				Number: pr.Number, State: receipt.state, Branch: pr.Branch, HeadSha: pr.HeadSHA, BaseBranch: ptr("main"),
			}, auditExtra{ProjectID: ptr(project)}); err != nil {
				return err
			}
		}
		row, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		return deliveryRecoveryProblem(q, row, target, duplicate.HeadSHA, deliveryRoute, "Invented conflicting request exhausted recovery")
	})
	save := func(pr deliveryMergedPR) {
		write(func(q *Request) error {
			return deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{ref.Slug: {
				projects: []string{project}, delivered: []deliveryMergedPR{pr},
				items: []contract.DeliveryItem{{Number: duplicate.Number, Repo: ref.Slug, Url: duplicate.URL,
					Branch: &duplicate.Branch, HeadSha: &duplicate.HeadSHA, Stage: contract.DeliveryStagePrOpen}},
			}}})
		})
	}
	request := doc{"taskId": task, "deliverySelection": contract.TaskDeliverySelection{
		PrUrl: selected.URL, HeadSha: selected.HeadSHA, DuplicatePrUrl: duplicate.URL, DuplicateHeadSha: duplicate.HeadSHA,
	}}
	uninstalled := selected
	uninstalled.Stage, uninstalled.Delivered = "installing", false
	save(uninstalled)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_update", request, e.ownerHeaders()); code != 409 {
		t.Fatalf("uninstalled selection: %d %v", code, body)
	}
	save(selected)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_update", request, e.ownerHeaders()); code != 409 {
		t.Fatalf("unreviewed selection: %d %v", code, body)
	}
	var questionID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.question_id FROM problem p JOIN question q ON q.id=p.question_id
		WHERE p.cause=$1 AND p.state='open' AND q.state='open'`, taskRecoveryCause(task, deliveryRecoveryCause)).Scan(&questionID); err != nil {
		t.Fatal(err)
	}
	write(func(q *Request) error {
		return audit(q, "forge:"+ref.Slug+":"+selected.HeadSHA, "code-review", nil, doc{
			"branch": selected.Branch, "headSha": selected.HeadSHA, "host": ref.Host, "provider": ref.Provider,
		}, auditExtra{ProjectID: ptr(project)})
	})
	for range 2 {
		e.opInto(t, "task_update", request, e.ownerHeaders(), &contract.TaskDetail{})
	}
	var questionState, problemState, retainedHead string
	var accepted bool
	var selections int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state::text,p.state::text,dr.proof->>'headSha',t.accepted_at IS NOT NULL,
		(SELECT count(*) FROM audit_log WHERE target='task:'||t.id AND field='delivery-selection')
		FROM question q JOIN problem p ON p.question_id=q.id JOIN task t ON t.id=q.task_id
		JOIN task_delivery_result dr ON dr.task_id=t.id WHERE q.id=$1`, questionID).
		Scan(&questionState, &problemState, &retainedHead, &accepted, &selections); err != nil {
		t.Fatal(err)
	}
	if questionState != "withdrawn" || problemState != "closed" || retainedHead != selected.HeadSHA || accepted || selections != 1 {
		t.Fatalf("selection state: question=%s problem=%s head=%s accepted=%t selections=%d",
			questionState, problemState, retainedHead, accepted, selections)
	}
	read := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		if projectID != project || tool != "pull_get" || args["number"] != "42" {
			t.Fatalf("unexpected forge call %s/%s %v", projectID, tool, args)
		}
		pr := ghPull{Number: 42, State: "open", Draft: true, URL: duplicate.URL, Mergeable: ptr(false), MergeState: "dirty"}
		pr.Head.Ref, pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = duplicate.Branch, duplicate.HeadSHA, ref.Slug, "main"
		*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
		return jsonBytes(pr), nil
	}
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
	var skips, admissions int
	readRecovery := func() {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			count(*) FILTER (WHERE field='delivery-recovery-skip' AND value->>'reason'='change-superseded'),
			count(*) FILTER (WHERE field='delivery-recovery-admission') FROM audit_log WHERE target='task:'||$1`,
			task).Scan(&skips, &admissions); err != nil {
			t.Fatal(err)
		}
	}
	readRecovery()
	if skips != 1 || admissions != 0 {
		t.Fatalf("superseded head: skips=%d admissions=%d", skips, admissions)
	}
	duplicate.HeadSHA = strings.Repeat("e", 40)
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
	readRecovery()
	var currentHead string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT data->>'head' FROM problem
		WHERE cause=$1 AND state='open'), '')`, taskRecoveryCause(task, deliveryRecoveryCause)).Scan(&currentHead); err != nil {
		t.Fatal(err)
	}
	if skips != 1 || (admissions != 1 && currentHead != duplicate.HeadSHA) {
		t.Fatalf("changed active head: skips=%d admissions=%d problem head=%q", skips, admissions, currentHead)
	}
}
