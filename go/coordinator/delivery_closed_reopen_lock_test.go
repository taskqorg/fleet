package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
)

func setupClosedChangeFixture(t *testing.T, e *testCoordEnv, slug, baseBranch string, branchPresent bool) (project, repo, taskID, sid, runID, head, branch, url string, ref contract.RepoRef, read deliveryRecoveryRead) {
	t.Helper()
	project, repo = "invented-closed-"+slug, "invented/"+slug
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{
			"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + repo + ".git", "defaultBranch": baseBranch}},
			"roles":     doc{"worker": "coding-worker"},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented closed-change fixture."}},
	}}, e.ownerHeaders(), &doc{})
	taskID, sid, runID = newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, runID, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof',expected_outcome=$3 WHERE id=$1",
		taskID, project, "Deliver the updated feature cleanly from "+baseBranch+".")
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", runID, project)
	head, branch = strings.Repeat("a", 40), "fleet/"+sid
	url = "https://github.com/" + repo + "/pull/42"
	ref = contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &runID, Number: 42, State: "OPEN", IsDraft: false,
			Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr(baseBranch),
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	read = func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		if projectID != project {
			t.Fatalf("unexpected project %s", projectID)
		}
		switch tool {
		case "pull_get":
			if args["number"] != "42" {
				t.Fatalf("unexpected pull_get args: %v", args)
			}
			pr := ghPull{Number: 42, State: "closed", URL: url}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, baseBranch
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		case "delivery_required_branch":
			if !branchPresent {
				return nil, fail(404, "Branch not found")
			}
			return jsonBytes(doc{"name": branch}), nil
		default:
			t.Fatalf("unexpected forge read %s/%s: %v", projectID, tool, args)
			return nil, nil
		}
	}
	return
}

// An approved reopen of a closed change runs its forge read and its forge reopen without the GLOBAL lock: a writer of
// another task commits while each is blocked, and the reopen happens once (the reopen case of the deleted
// TestDeliveryClosedWithoutMergeChoices).
func TestClosedChangeReopenHoldsNoGlobalLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	var reopenCalls int
	var reopenErr error
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce, enterOnce sync.Once
	var reopenArg string
	ctx, cancel := context.WithCancel(e.ctx)
	t.Cleanup(func() { cancel(); releaseOnce.Do(func() { close(release) }) })
	e.app.closedChangeReopen = func(ctx context.Context, _ string, cc closedChangeDecision) error {
		reopenCalls++
		reopenArg = cc.Number
		enterOnce.Do(func() { close(entered) })
		select {
		case <-release:
			return reopenErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.Cleanup(func() { e.app.closedChangeReopen = nil })

	project, _, taskID, sid, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen", "main", true)
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

	var qid, problemID string
	var rawOptions []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, q.options, p.id
		FROM question q JOIN problem p ON p.question_id=q.id
		WHERE q.task_id=$1 AND q.state='open' AND p.cause=$2 AND p.state='open'`,
		taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qid, &rawOptions, &problemID); err != nil {
		t.Fatalf("expected open closed-change question: %v", err)
	}
	wantOptions := []string{closedChangeStartFresh, closedChangeReopen, closedChangeCancel}
	if got := tgChoices(rawOptions); !slices.Equal(got, wantOptions) {
		t.Fatalf("options = %v, want %v", got, wantOptions)
	}

	// Answering "Reopen the closed change" validates the session, records pending reopen, and closes question & Problem without calling the forge inside the DB tx.
	if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
		"questionId": qid, "answer": closedChangeReopen,
	}, e.ownerHeaders()); code != 200 {
		t.Fatalf("question_answer reopen: %d %v", code, body)
	}
	if reopenCalls != 0 {
		t.Fatalf("forge reopen called inside answer tx: reopenCalls = %d, want 0", reopenCalls)
	}

	var qState, pState, reopenState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM question WHERE id=$1),
		(SELECT state FROM problem WHERE id=$2),
		coalesce((SELECT value->>'reopenState' FROM audit_log WHERE target='task:'||$3 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1), '')`,
		qid, problemID, taskID).Scan(&qState, &pState, &reopenState); err != nil {
		t.Fatal(err)
	}
	if qState != "answered" || pState != "closed" || reopenState != closedReopenPending {
		t.Fatalf("after reopen answer: q=%s p=%s reopenState=%q", qState, pState, reopenState)
	}

	// Keep the remote reopen blocked while a different task takes GLOBAL.
	other, otherSession, otherRun := newID(), newID(), newID()
	lifecycleTask(t, e, other, otherSession, otherRun, "succeeded")
	finished := make(chan struct{})
	readEntered, readRelease := make(chan struct{}), make(chan struct{})
	var readEnterOnce, readReleaseOnce sync.Once
	started := false
	t.Cleanup(func() {
		cancel()
		readReleaseOnce.Do(func() { close(readRelease) })
		releaseOnce.Do(func() { close(release) })
		if started {
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Error("pass cleanup timed out")
			}
		}
	})
	blockingRead := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		if projectID != project {
			return nil, errors.New("unexpected project")
		}
		switch tool {
		case "pull_get":
			if args["number"] != "42" {
				return nil, errors.New("unexpected pull number")
			}
			readEnterOnce.Do(func() { close(readEntered) })
			select {
			case <-readRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			pr := ghPull{Number: 42, State: "closed", URL: "https://github.com/" + ref.Slug + "/pull/42"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = strings.Repeat("a", 40), "fleet/"+sid, ref.Slug, "main"
			if at, ok := ctx.Value(forgeReadAtKey{}).(*time.Time); ok {
				*at = time.Now()
			}
			return jsonBytes(pr), nil
		case "delivery_required_branch":
			return jsonBytes(doc{"name": "fleet/" + sid}), nil
		default:
			return nil, errors.New("unexpected forge tool")
		}
	}
	started = true
	go func() {
		defer close(finished)
		deliveryCIWorkerPass(ctx, e.app, ref, []string{project}, nil, blockingRead)
	}()
	touch := func(stage string) {
		t.Helper()
		writer := make(chan error, 1)
		wctx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		go func() {
			writer <- e.appStore.Write(wctx, nil, []string{GLOBAL}, func(q *Request) error {
				var got string
				return q.tx.QueryRow(q.ctx(), `UPDATE task SET updated_at=now() WHERE id=$1 RETURNING id`, other).Scan(&got)
			})
		}()
		select {
		case err := <-writer:
			if err != nil {
				t.Fatalf("%s: %v", stage, err)
			}
		case <-wctx.Done():
			cancel()
			select {
			case <-writer:
			case <-time.After(5 * time.Second):
				t.Error("writer cleanup timed out")
			}
			t.Fatalf("%s: %v", stage, wctx.Err())
		}
	}
	select {
	case <-readEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("pull_get not reached")
	}
	touch("forge read")
	readReleaseOnce.Do(func() { close(readRelease) })
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("remote reopen not reached")
	}
	touch("remote reopen")
	releaseOnce.Do(func() { close(release) })
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("delivery pass did not finish")
	}
	if reopenArg != "42" {
		t.Fatalf("unexpected reopen number %q", reopenArg)
	}
	if reopenCalls != 1 {
		t.Fatalf("reopenCalls = %d, want 1", reopenCalls)
	}

	var tState string
	var activeInSameSession int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM task WHERE id=$1),
		(SELECT count(*) FROM execution WHERE task_id=$1 AND session_id=$2 AND state IN ('preparing','running','waiting')),
		coalesce((SELECT value->>'reopenState' FROM audit_log WHERE target='task:'||$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1), '')`,
		taskID, sid).Scan(&tState, &activeInSameSession, &reopenState); err != nil {
		t.Fatal(err)
	}
	if tState != "in_progress" || activeInSameSession != 1 || reopenState != closedReopenReopened {
		t.Fatalf("after delivery reopen pass: task=%s activeInSameSession=%d reopenState=%q", tState, activeInSameSession, reopenState)
	}

	// Even if the turn finishes and the forge still shows the PR closed, a new question must never be raised again for the same closed change.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE task_id=$1 AND ended_at IS NULL`, taskID)
	for range 3 {
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
	}
	var totalQuestions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1`, taskID).Scan(&totalQuestions); err != nil {
		t.Fatal(err)
	}
	if totalQuestions != 1 {
		t.Fatalf("repeated passes raised a second question: totalQuestions=%d, want 1", totalQuestions)
	}
}
