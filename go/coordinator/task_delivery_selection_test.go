package main

import (
	"context"
	"fmt"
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
	save := func(pr deliveryMergedPR, observedHead string, other ...deliveryMergedPR) {
		write(func(q *Request) error {
			return deliverySave(q, deliveryState{repos: map[string]*deliveryRepo{ref.Slug: {
				projects: []string{project}, delivered: append([]deliveryMergedPR{pr}, other...),
				ci: deliveryEvidence{ReadAt: time.Now(), Changes: map[int64]deliveryRevision{
					duplicate.Number: {Branch: duplicate.Branch, Head: observedHead},
				}},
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
	save(uninstalled, duplicate.HeadSHA)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_update", request, e.ownerHeaders()); code != 409 {
		t.Fatalf("uninstalled selection: %d %v", code, body)
	}
	save(selected, duplicate.HeadSHA)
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
	save(selected, strings.Repeat("f", 40))
	if code, body := e.callJSON(t, "POST", "/api/ops/task_update", request, e.ownerHeaders()); code != 409 {
		t.Fatalf("snapshot contradicts managed duplicate: %d %v", code, body)
	}
	closed := duplicate
	closed.Stage, closed.ClosedAt = "closed", time.Now().UTC().Format(time.RFC3339Nano)
	save(selected, duplicate.HeadSHA, closed)
	if code, body := e.callJSON(t, "POST", "/api/ops/task_update", request, e.ownerHeaders()); code != 409 {
		t.Fatalf("new closure alongside an older open list: %d %v", code, body)
	}
	save(selected, duplicate.HeadSHA)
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
	denied := func(context.Context, string, string, map[string]string) ([]byte, error) {
		return nil, fmt.Errorf("github pull_get: http-403 403")
	}
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, denied)
	var open bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')",
		taskRecoveryCause(task, deliveryRecoveryCause)).Scan(&open); err != nil || open {
		t.Fatalf("snapshot-proven duplicate after denied read: open=%t err=%v", open, err)
	}
	incomplete := deliveryEvidence{OpenListReadAt: time.Now()}
	deliveryCIWorkerPassObserved(e.ctx, e.app, ref, []string{project}, nil, &incomplete, denied)
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')",
		taskRecoveryCause(task, deliveryRecoveryCause)).Scan(&open); err != nil || open {
		t.Fatalf("incomplete list omitted the snapshot-proven duplicate: open=%t err=%v", open, err)
	}
	save(selected, "")
	fresh := deliveryEvidence{OpenListReadAt: time.Now(), Changes: map[int64]deliveryRevision{
		duplicate.Number: {Branch: duplicate.Branch, Head: duplicate.HeadSHA, BaseBranch: "main"},
	}}
	deliveryCIWorkerPassObserved(e.ctx, e.app, ref, []string{project}, nil, &fresh, denied)
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT EXISTS(SELECT 1 FROM problem WHERE cause=$1 AND state='open')",
		taskRecoveryCause(task, deliveryRecoveryCause)).Scan(&open); err != nil || open {
		t.Fatalf("fresh open observation before snapshot save: open=%t err=%v", open, err)
	}
	retargeted := ghPull{Number: duplicate.Number, State: "open", URL: duplicate.URL}
	retargeted.Head.Ref, retargeted.Head.SHA, retargeted.Head.Repo.FullName = duplicate.Branch, duplicate.HeadSHA, ref.Slug
	retargeted.Base.Ref = "different-target"
	target.evidence = &fresh
	observed, readErr := observeGitHubRecovery(e.ctx, target, func(context.Context, string, map[string]string) ([]byte, error) {
		return jsonBytes(retargeted), nil
	})
	if head, err := selectionRecoveryHead(nil, target, observed); readErr == nil || err != nil || head != "" {
		t.Fatalf("retargeted PR reused open evidence: head=%q read error=%v selection error=%v", head, readErr, err)
	}
	write(func(q *Request) error {
		rolledBack := selected
		rolledBack.RollbackConfirmed, rolledBack.Delivered = true, false
		matches, err := findTaskDeliveryMatches(q, []deliveryMergedPR{rolledBack, duplicate})
		if err != nil {
			return err
		}
		if len(matches) != 1 || matches[0].pr.Stage != "ambiguous" {
			return fmt.Errorf("rolled-back selection hid a competing match: %+v", matches)
		}
		newer := selected
		newer.Release, newer.ReleaseTarget = "v1.261211.56", strings.Repeat("f", 40)
		newer.InstalledOn = []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261211.56"}}
		_, err = q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{
			TaskID: task, ProjectID: ptr(project),
			Proof: jsonBytes(deliverySnapPR{deliveryMergedPR: newer, SnapDelivered: true}), VerificationKey: "invented",
		})
		if err != nil {
			return err
		}
		rolledBack = newer
		rolledBack.Stage, rolledBack.Delivered = "installing", false
		rolledBack.ObservedOn = selected.InstalledOn
		matches, err = findTaskDeliveryMatches(q, []deliveryMergedPR{rolledBack, duplicate})
		if err != nil {
			return err
		}
		if len(matches) != 1 || matches[0].pr.Stage != "ambiguous" {
			return fmt.Errorf("rollback of newer retained installation hid a competing match: %+v", matches)
		}
		return nil
	})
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

func TestDeliverySelectionOrdersGitHubCloseAndReopenEvidence(t *testing.T) {
	ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: "invented/repo"}
	openAt := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	open := ghPull{Number: 42, Head: ghPullHead{Ref: "fleet/invented", SHA: strings.Repeat("a", 40)}}
	worker := db.DeliveryCIWorkersRow{Number: "42", Branch: open.Head.Ref, Head: open.Head.SHA, ReadyAt: openAt.Add(-time.Hour)}
	for _, tc := range []struct {
		name     string
		closedAt time.Time
		closed   bool
	}{
		{"reopened before the open read", openAt.Add(-time.Minute), false},
		{"closed after the open read", openAt.Add(time.Minute), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			closed := open
			closed.ClosedAt = tc.closedAt.Format(time.RFC3339)
			facts := githubDeliveryFacts(ghRepo{open: []ghPull{open}, openReadAt: openAt, closed: []ghPull{closed}}, openAt.Add(2*time.Minute))
			snapshot := deliverySnapshot{Repos: map[string]deliverySnapRepo{
				ref.Slug: {Projects: []string{"invented"}, CI: facts, Delivered: []deliverySnapPR{
					{deliveryMergedPR: deliveryMergedPR{Number: open.Number, ClosedAt: closed.ClosedAt}},
				}},
			}}
			if got := selectionSnapshotContradicts(snapshot, ref, "invented", open.Number, worker); got != tc.closed {
				t.Fatalf("snapshot contradicted=%t, want %t", got, tc.closed)
			}
			if got := selectionObservedOpenHead(facts, worker); (got == worker.Head) == tc.closed {
				t.Fatalf("open evidence head=%q, expected closure=%t", got, tc.closed)
			}
		})
	}
}

func TestDeliverySelectionRespectsExactGitLabDestination(t *testing.T) {
	const repo = "invented/repo"
	const baseURL = "https://gitlab.example.com/" + repo + "/-/merge_requests/"
	tRow := db.Task{ResultDestination: ptr(baseURL + "42")}
	policy := deliveryProjectPolicy{repos: map[string]bool{"gitlab.example.com/" + repo: true}}
	pr := deliveryMergedPR{Repo: repo, URL: baseURL + "41", Number: 41, HeadSHA: strings.Repeat("a", 40)}
	if selectionCompatible(tRow, taskCompletionReq{}, pr, policy) {
		t.Fatal("selection overrode the exact GitLab destination")
	}
	pr.URL, pr.Number = baseURL+"42", 42
	if !selectionCompatible(tRow, taskCompletionReq{}, pr, policy) {
		t.Fatal("selection refused the exact GitLab destination")
	}
}
