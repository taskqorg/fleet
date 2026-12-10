package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func setupClosedChangeFixture(t *testing.T, e *testCoordEnv, slug string) (project, repo, taskID, sid, runID, head, branch, url string, ref contract.RepoRef, read deliveryRecoveryRead) {
	t.Helper()
	project, repo = "invented-closed-"+slug, "invented/"+slug
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{
			"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos":     []doc{{"remote": "https://github.com/" + repo + ".git", "defaultBranch": "main"}},
			"roles":     doc{"worker": "coding-worker"},
			"execution": doc{"forge": true}, "integration": doc{"mode": "pr"},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented closed-change fixture."}},
	}}, e.ownerHeaders(), &doc{})
	taskID, sid, runID = newID(), newID(), newID()
	lifecycleTask(t, e, taskID, sid, runID, "succeeded")
	lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting delivery proof',expected_outcome=$3 WHERE id=$1",
		taskID, project, "Deliver the updated feature cleanly from main.")
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2,payload='{"access":"write","branch":true,"agentConfig":{"id":"coding-worker"}}' WHERE id=$1`, sid, project)
	lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", runID, project)
	head, branch = strings.Repeat("a", 40), "fleet/"+sid
	url = "https://github.com/" + repo + "/pull/42"
	ref = contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &runID, Number: 42, State: "OPEN", IsDraft: false,
			Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	read = func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		if projectID != project || tool != "pull_get" || args["number"] != "42" {
			t.Fatalf("unexpected forge read %s/%s: %v", projectID, tool, args)
		}
		pr := ghPull{Number: 42, State: "closed", URL: url}
		pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "main"
		*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
		return jsonBytes(pr), nil
	}
	return
}

func TestDeliveryClosedWithoutMergeChoices(t *testing.T) {
	e := openTestCoordinator(t, false)

	t.Run("start fresh from main", func(t *testing.T) {
		project, _, taskID, sid, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "start-fresh")
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid, problemID string
		var rawOptions []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, q.options, p.id
			FROM question q JOIN problem p ON p.question_id=q.id
			WHERE q.task_id=$1 AND q.state='open' AND p.cause=$2 AND p.state='open'`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qid, &rawOptions, &problemID); err != nil {
			t.Fatalf("expected open closed-change question and problem: %v", err)
		}
		wantOptions := []string{closedChangeStartFresh, closedChangeReopen, closedChangeCancel}
		if got := tgChoices(rawOptions); !slices.Equal(got, wantOptions) {
			t.Fatalf("options = %v, want %v", got, wantOptions)
		}

		// Invalid answer is refused.
		if code, _ := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": "Do something else",
		}, e.ownerHeaders()); code != 400 {
			t.Fatalf("invalid choice status = %d, want 400", code)
		}

		// Answer "Start fresh from main".
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeStartFresh,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer start fresh: %d %s", code, body)
		}

		var qState, pState, tState, waitReason, newSid, newInput string
		var abandoned bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			(SELECT state FROM problem WHERE id=$2),
			(SELECT state FROM task WHERE id=$3),
			coalesce((SELECT wait_reason FROM task WHERE id=$3), ''),
			coalesce((SELECT s.id FROM session s WHERE s.task_id=$3 AND s.id <> $4 ORDER BY s.created_at DESC LIMIT 1), ''),
			coalesce((SELECT m.text FROM message m JOIN session s ON s.id=m.session_id WHERE s.task_id=$3 AND s.id <> $4 ORDER BY m.seq DESC LIMIT 1), ''),
			coalesce((SELECT (value->>'abandoned')::boolean FROM audit_log WHERE target='task:'||$3 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1), false)`,
			qid, problemID, taskID, sid).Scan(&qState, &pState, &tState, &waitReason, &newSid, &newInput, &abandoned); err != nil {
			t.Fatal(err)
		}
		if qState != "answered" || pState != "closed" || tState != "in_progress" || waitReason != "" || newSid == "" || !abandoned {
			t.Fatalf("after start fresh: q=%s p=%s task=%s wait=%q newSid=%q abandoned=%v",
				qState, pState, tState, waitReason, newSid, abandoned)
		}
		if !strings.Contains(newInput, "Deliver the updated feature cleanly from main.") || !strings.Contains(newInput, "abandoned") {
			t.Fatalf("fresh writer prompt missing expected outcome or abandonment context: %q", newInput)
		}

		// Finish the fresh turn and run delivery passes again: the abandoned closed PR must never reopen the Problem or raise another question.
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE task_id=$1 AND ended_at IS NULL`, taskID)
		for range 3 {
			deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		}
		var openProblems, totalQuestions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM problem WHERE cause=$1 AND state='open'),
			(SELECT count(*) FROM question WHERE task_id=$2)`,
			taskRecoveryCause(taskID, deliveryRecoveryCause), taskID).Scan(&openProblems, &totalQuestions); err != nil {
			t.Fatal(err)
		}
		if openProblems != 0 || totalQuestions != 1 {
			t.Fatalf("after subsequent passes on abandoned PR: openProblems=%d totalQuestions=%d, want 0 and 1", openProblems, totalQuestions)
		}
	})

	t.Run("reopen closed change and no-repeat", func(t *testing.T) {
		project, _, taskID, sid, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen")
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid, problemID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, p.id
			FROM question q JOIN problem p ON p.question_id=q.id
			WHERE q.task_id=$1 AND q.state='open' AND p.cause=$2 AND p.state='open'`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qid, &problemID); err != nil {
			t.Fatalf("expected open closed-change question: %v", err)
		}

		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %s", code, body)
		}

		var qState, pState, tState string
		var activeInSameSession int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			(SELECT state FROM problem WHERE id=$2),
			(SELECT state FROM task WHERE id=$3),
			(SELECT count(*) FROM execution WHERE task_id=$3 AND session_id=$4 AND state IN ('preparing','running','waiting'))`,
			qid, problemID, taskID, sid).Scan(&qState, &pState, &tState, &activeInSameSession); err != nil {
			t.Fatal(err)
		}
		if qState != "answered" || pState != "closed" || tState != "in_progress" || activeInSameSession != 1 {
			t.Fatalf("after reopen: q=%s p=%s task=%s activeInSameSession=%d", qState, pState, tState, activeInSameSession)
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
	})

	t.Run("cancel the task", func(t *testing.T) {
		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "cancel")
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid, problemID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, p.id
			FROM question q JOIN problem p ON p.question_id=q.id
			WHERE q.task_id=$1 AND q.state='open' AND p.cause=$2 AND p.state='open'`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qid, &problemID); err != nil {
			t.Fatalf("expected open closed-change question: %v", err)
		}

		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeCancel,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer cancel: %d %s", code, body)
		}

		var qState, pState, tState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			(SELECT state FROM problem WHERE id=$2),
			(SELECT state FROM task WHERE id=$3)`,
			qid, problemID, taskID).Scan(&qState, &pState, &tState); err != nil {
			t.Fatal(err)
		}
		if qState != "answered" || pState != "closed" || tState != "cancelled" {
			t.Fatalf("after cancel: q=%s p=%s task=%s", qState, pState, tState)
		}
	})

	t.Run("reopen omitted when forge disallows", func(t *testing.T) {
		project, repo, taskID, sid, runID, head, branch, url, ref, _ := setupClosedChangeFixture(t, e, "no-reopen")
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			target := deliveryRecoveryTarget{
				ref: ref,
				worker: db.DeliveryCIWorkersRow{
					Number: "42", Branch: branch, BaseBranch: "main", ProjectID: &project,
					TaskID: &taskID, SessionID: &sid, ExecutionID: runID, Head: head,
				},
			}
			o := deliveryRecoveryObservation{head: head, url: url, closed: true, canReopen: false}
			return deliveryRecoveryProblemWith(q, task, target, db.TaskAcceptanceExecutionRow{ID: runID, SessionID: &sid}, o,
				deliveryClosed, "The forge closed this published change without a merge")
		}); err != nil {
			t.Fatal(err)
		}
		var qid string
		var rawOptions []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, options FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid, &rawOptions); err != nil {
			t.Fatal(err)
		}
		wantOptions := []string{closedChangeStartFresh, closedChangeCancel}
		if got := tgChoices(rawOptions); !slices.Equal(got, wantOptions) {
			t.Fatalf("options without reopen = %v, want %v (repo %s)", got, wantOptions, repo)
		}
		if code, _ := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 400 {
			t.Fatalf("disallowed reopen choice status = %d, want 400", code)
		}
	})
}

func TestDeliveryClosedProblemRecoverRetryEligibility(t *testing.T) {
	e := openTestCoordinator(t, false)
	project, _, taskID, sid, firstRun, _, _, _, ref, read := setupClosedChangeFixture(t, e, "retry-latest")

	// Add a newer execution on the same task/session so latest != firstRun (the publishing execution).
	secondRun := newID()
	lifecycleSQL(t, e, `UPDATE execution SET started_at=now()-interval '20 seconds',ended_at=now()-interval '15 seconds' WHERE id=$1`, firstRun)
	lifecycleSQL(t, e, `INSERT INTO execution(id,project_id,task_id,session_id,kind,state,observation,started_at,ended_at,data)
		VALUES($1,$2,$3,$4,'agent_run','succeeded','confirmed',now()-interval '10 seconds',now()-interval '5 seconds','{"outcome":"succeeded"}')`,
		secondRun, project, taskID, sid)

	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

	var problemID, qid string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.id, p.question_id
		FROM problem p WHERE p.cause=$1 AND p.state='open'`,
		taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&problemID, &qid); err != nil {
		t.Fatalf("expected open closed-PR problem: %v", err)
	}

	// Simulate an existing closed-PR Problem whose data still names the earlier publishing execution.
	lifecycleSQL(t, e, `UPDATE problem SET data = jsonb_set(data, '{executionId}', to_jsonb($2::text)) WHERE id=$1`, problemID, firstRun)

	// Check problem_get recovery eligibility: must be current and retry eligible (not stale / earlier execution).
	var detail contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": problemID}, e.ownerHeaders(), &detail)
	if detail.Recovery == nil || detail.Recovery.State != "current" {
		t.Fatalf("problem_get recovery = %+v, want current", detail.Recovery)
	}
	retryIdx := slices.IndexFunc(detail.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool { return a.Action == "retry" })
	if retryIdx < 0 || detail.Recovery.Actions[retryIdx].Status != "eligible" {
		t.Fatalf("retry action eligibility = %+v, want eligible", detail.Recovery.Actions)
	}

	// Another recovery Problem on the same task is still blocked by the open closed-change question.
	otherCause := taskRecoveryCause(taskID, "missing_result")
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "task-recovery", Problem{
			Cause: otherCause, ProjectID: project, Text: "Missing result",
			Data: map[string]string{"taskId": taskID, "executionId": secondRun, "sessionId": sid},
		})
	}); err != nil {
		t.Fatal(err)
	}
	var otherProblemID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`, otherCause).Scan(&otherProblemID); err != nil {
		t.Fatal(err)
	}
	if code, body := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{
		"id": otherProblemID, "action": "retry", "reason": "Try retrying other problem while decision is open",
	}, e.ownerHeaders()); code != 409 || !strings.Contains(string(jsonBytes(body)), "A human decision is pending on this task's recovery") {
		t.Fatalf("other problem retry = %d %v, want 409 pending human decision", code, body)
	}

	// problem_recover retry on the closed-PR Problem itself succeeds for the latest execution, closes the Problem, and withdraws its question.
	var reply contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{
		"id": problemID, "action": "retry", "reason": "Retry latest execution after closed PR",
	}, e.ownerHeaders(), &reply)
	if deref(reply.ExecutionId) == "" || reply.Problem.State != "closed" {
		t.Fatalf("problem_recover retry reply = %+v, want new execution and closed problem", reply)
	}
	var qState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM question WHERE id=$1`, qid).Scan(&qState); err != nil {
		t.Fatal(err)
	}
	if qState != "withdrawn" {
		t.Fatalf("closed-change question state after problem_recover retry = %q, want withdrawn", qState)
	}
}
