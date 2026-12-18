package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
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

func TestDeliveryClosedOwnerWithdrawalReplay(t *testing.T) {
	e := openTestCoordinator(t, false)
	project, repo, taskID, _, _, head, branch, url, ref, read := setupClosedChangeFixture(t, e, "owner-withdrawal", "main", false)
	// The approved replan has no positive close receipt or admitted restart.
	replanID := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id, kind, project_id, task_id, text, state, answer, cause, data)
		VALUES ($1, 'operator_decision', $2, $3, 'Review replan', 'answered', 'Narrow with the replan text', $4, $5)`,
		replanID, project, taskID, reviewReplanCause(taskID), jsonBytes(doc{"reviewConvergence": reviewConvergenceData{
			PRProvider: ref.Provider, PRHost: ref.Host, PRRepo: repo, PRNumber: 42, PRBranch: branch, PRHead: head,
		}}))

	oldClosure := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	closedAt := oldClosure
	poll := func() {
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil,
			func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
				if tool != "pull_get" {
					return read(ctx, projectID, tool, args)
				}
				pr := ghPull{Number: 42, State: "closed", URL: url, ClosedAt: closedAt}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "main"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			})
	}
	card := func() (string, string) {
		t.Helper()
		var id, cardHead string
		var options []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, options, data->'closedChange'->>'head' FROM question
			WHERE task_id=$1 AND state='open' AND cause=$2`, taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).
			Scan(&id, &options, &cardHead); err != nil || !slices.Equal(tgChoices(options), []string{closedChangeStartFresh, closedChangeCancel}) {
			t.Fatalf("closed-change card = %q options=%s: %v", id, options, err)
		}
		return id, cardHead
	}
	poll()
	originalID, _ := card()
	const reason = "The change closed as part of the approved review replan"
	e.opInto(t, "questions_withdraw", doc{"ids": []string{originalID}, "reason": reason}, e.ownerHeaders(), &doc{})

	for _, observedClosure := range []string{oldClosure, "", oldClosure} {
		closedAt = observedClosure
		poll()
	}
	var cards, executions, decisions int
	var originalState, replanAnswer, taskState string
	var audited bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state,
		(SELECT count(*) FROM question WHERE task_id=$2 AND cause=q.cause),
		EXISTS (SELECT FROM audit_log a WHERE a.target='question:'||q.id AND a.field='state' AND a.value='"withdrawn"'
		  AND a.actor=q.data->'withdrawal'->>'actor' AND a.payload->>'reason'=$4),
		(SELECT answer FROM question WHERE id=$3 AND state='answered'),
		(SELECT state FROM task WHERE id=$2),
		(SELECT count(*) FROM execution WHERE task_id=$2),
		(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field='delivery-closed-decision')
		FROM question q WHERE q.id=$1`, originalID, taskID, replanID, reason).
		Scan(&originalState, &cards, &audited, &replanAnswer, &taskState, &executions, &decisions); err != nil {
		t.Fatal(err)
	}
	if originalState != "withdrawn" || cards != 1 || !audited || replanAnswer != "Narrow with the replan text" ||
		taskState != "waiting" || executions != 1 || decisions != 0 {
		t.Fatalf("after replay: card=%s cards=%d audited=%t replan=%q task=%s executions=%d decisions=%d",
			originalState, cards, audited, replanAnswer, taskState, executions, decisions)
	}

	// A later forge closure at the same head must still produce the ordinary choices.
	closedAt = time.Now().UTC().Format(time.RFC3339Nano)
	poll()
	laterID, laterHead := card()
	if laterID == originalID || laterHead != head {
		t.Fatalf("new closure card = %s at %s, want a new card at %s", laterID, laterHead, head)
	}
	systemWithdraw := func(id string) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			// A stale-answer path can perform this automatic withdrawal under the owner's identity.
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			return withdrawLifecycleDecision(q, id, &project, "Invented system withdrawal")
		}); err != nil {
			t.Fatal(err)
		}
	}
	systemWithdraw(laterID)
	poll()
	systemReplacementID, _ := card()
	if systemReplacementID == laterID {
		t.Fatal("system withdrawal suppressed the ordinary replacement card")
	}

	// A different exact head routes normally even when the forge omits the closure timestamp.
	systemWithdraw(systemReplacementID)
	closedAt, head = "", strings.Repeat("b", 40)
	poll()
	if _, changedHead := card(); changedHead != head {
		t.Fatalf("new head card = %s, want %s", changedHead, head)
	}
}

func TestDeliveryClosedWithoutMergeChoices(t *testing.T) {
	e := openTestCoordinator(t, false)

	t.Run("stale worker role leaves a duty problem", func(t *testing.T) {
		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "stale-worker-profile", "main", false)
		lifecycleSQL(t, e, `UPDATE definition_revision r
			SET content=jsonb_set(r.content::jsonb,'{settings,roles,worker}',to_jsonb('invented-removed-profile'::text))::text
			FROM definition d WHERE d.id=$1 AND d.kind='project' AND r.id=d.id AND r.kind=d.kind AND r.revision=d.head`, project)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var fault string
		var card *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->>'cardFault', question_id FROM problem
			WHERE cause=$1 AND state='open'`, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&fault, &card); err != nil {
			t.Fatal(err)
		}
		if fault != "no_eligible_controls" || card != nil {
			t.Fatalf("removed worker profile produced a recovery card: fault %q, card %v", fault, card)
		}
	})

	startFresh := func(t *testing.T, slug string, replanAction *string) {
		project, repo, taskID, sid, runID, head, branch, _, ref, read := setupClosedChangeFixture(t, e, slug, "main", true)
		if replanAction != nil {
			lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				plan := reviewReplan{TaskID: taskID, AppliedAt: ptr(time.Now()), Change: reviewConvergenceData{
					PRProvider: ref.Provider, PRHost: ref.Host, PRRepo: repo, PRNumber: 42, PRBranch: branch, PRHead: head,
					CloseRequestID: "invented-retirement-request", CloseError: "invented closure refusal", AppliedAction: *replanAction,
				}}
				return problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: project, Text: "Review replan", Data: plan})
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Even if the worker recorded a CLOSED status receipt before the recovery poll, the decision still appears.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+repo, "status", nil, contract.PublishingHostRecord{
				ProjectId: ptr(project), SourceExecutionId: &runID, Number: 42, State: "CLOSED", IsDraft: false,
				Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
			}, auditExtra{ProjectID: ptr(project)})
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		if deref(replanAction) == reviewConvergenceCancel {
			var freshChoices, attempts int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
				(SELECT count(*) FROM question WHERE task_id=$1 AND state='open' AND options ? $2),
				(SELECT count(*) FROM execution WHERE task_id=$1)`, taskID, closedChangeStartFresh).
				Scan(&freshChoices, &attempts); err != nil || freshChoices != 0 || attempts != 1 {
				t.Fatalf("stopped cancellation start-fresh choices=%d attempts=%d err=%v", freshChoices, attempts, err)
			}
			return
		}

		var qid, problemID string
		var rawOptions []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, q.options, p.id
			FROM question q JOIN problem p ON p.question_id=q.id
			WHERE q.task_id=$1 AND q.state='open' AND p.cause=$2 AND p.state='open'`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qid, &rawOptions, &problemID); err != nil {
			t.Fatalf("expected open closed-change question and problem: %v", err)
		}
		// Without a supported forge reopen operation on GitHub, reopen is omitted.
		wantOptions := []string{closedChangeStartFresh, closedChangeCancel}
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
			t.Fatalf("question_answer start fresh: %d %v", code, body)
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
		if replanAction != nil {
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE cause=$1`, reviewReplanCause(taskID)).Scan(&state); err != nil || state != "closed" {
				t.Fatalf("superseded replan Problem = %q, err=%v", state, err)
			}
		}
		if !strings.Contains(newInput, "Deliver the updated feature cleanly from main.") || !strings.Contains(newInput, "abandoned") {
			t.Fatalf("fresh writer prompt missing expected outcome or abandonment context: %q", newInput)
		}
		if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
			return checkCurrentPublishingSession(q, project, taskID, sid)
		}); err == nil || !strings.Contains(err.Error(), "Publishing moved to a fresh writer") {
			t.Fatalf("closed-change restart did not fence publishing by the earlier writer: %v", err)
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
	}
	t.Run("start fresh from main after closed status receipt", func(t *testing.T) {
		startFresh(t, "start-fresh", nil)
	})
	t.Run("start fresh after a stopped replan has confirmed closed change evidence", func(t *testing.T) {
		startFresh(t, "start-fresh-after-replan", ptr(""))
	})
	t.Run("a stopped cancellation fences a fresh writer after confirmed closure", func(t *testing.T) {
		startFresh(t, "no-start-after-cancel", ptr(reviewConvergenceCancel))
	})

	t.Run("closed-change decisions wait for an active replan", func(t *testing.T) {
		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "active-replan", "main", false)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var questionID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&questionID); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, "UPDATE task SET wait_reason=$2 WHERE id=$1", taskID, awaitingReviewReplan)
		var exact contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"questionId": questionID, "includeEligibility": true}, e.ownerHeaders(), &exact)
		if len(exact.Questions) != 1 || deref(exact.Questions[0].AnswerEligibility) != "unavailable" {
			t.Fatalf("closed change during replan has active controls: %+v", exact.Questions)
		}
		for _, answer := range []string{closedChangeStartFresh, closedChangeCancel} {
			code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": questionID, "answer": answer}, e.ownerHeaders())
			if code != 409 || body["message"] != errTaskWaitingReviewReplan.Msg {
				t.Fatalf("answer %q during replan: %d %v", answer, code, body)
			}
		}
		assertOpenCards := func(want int) {
			t.Helper()
			var count int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open' AND data ? 'closedChange'`, taskID).Scan(&count); err != nil || count != want {
				t.Fatalf("open closed-change questions = %d, want %d (%v)", count, want, err)
			}
		}
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: project, Text: "Review replan",
				Data: reviewReplan{TaskID: taskID, Escalated: true}})
		}); err != nil {
			t.Fatal(err)
		}
		if got := replanDeadlineStep(t, e, taskID, time.Now()); got != "review replan awaits owner" {
			t.Fatalf("stale closed-change question blocked the review replan: %q", got)
		}
		assertOpenCards(0)
		for range 2 {
			deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
			assertOpenCards(0)
		}
		lifecycleSQL(t, e, "UPDATE task SET wait_reason='awaiting delivery proof' WHERE id=$1", taskID)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		assertOpenCards(1)
	})

	t.Run("reopen closed change verifies forge reopen outside tx and never repeats", func(t *testing.T) {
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
	})

	t.Run("reopen refuses archived session before forge mutation", func(t *testing.T) {
		var reopenCalls int
		e.app.closedChangeReopen = func(_ context.Context, _ string, _ closedChangeDecision) error {
			reopenCalls++
			return nil
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, sid, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen-archived", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE session SET archived_at=now() WHERE id=$1`, sid)
		if code, _ := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 409 {
			t.Fatalf("archived session reopen status = %d, want 409", code)
		}
		if reopenCalls != 0 {
			t.Fatalf("forge reopen called on archived session: %d", reopenCalls)
		}
	})

	t.Run("reopen revalidates session and approved head before forge mutation", func(t *testing.T) {
		var reopenCalls int
		e.app.closedChangeReopen = func(_ context.Context, _ string, _ closedChangeDecision) error {
			reopenCalls++
			return nil
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		// Case A: session archived between answer and poll.
		projectA, _, taskA, sidA, _, _, _, _, refA, readA := setupClosedChangeFixture(t, e, "reopen-archive-later", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, refA, []string{projectA}, nil, readA)
		var qidA string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskA).Scan(&qidA); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qidA, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("answer reopen A: %d %v", code, body)
		}
		lifecycleSQL(t, e, `UPDATE session SET archived_at=now() WHERE id=$1`, sidA)
		deliveryCIWorkerPass(e.ctx, e.app, refA, []string{projectA}, nil, readA)
		if reopenCalls != 0 {
			t.Fatalf("forge reopen called after session archived between answer and poll: %d", reopenCalls)
		}
		var stateA string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'reopenState' FROM audit_log WHERE target='task:'||$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1`, taskA).Scan(&stateA); err != nil {
			t.Fatal(err)
		}
		if stateA != closedReopenFailed {
			t.Fatalf("reopenState after late archive = %q, want failed", stateA)
		}

		// Case B: PR already reopened on forge at a DIFFERENT head SHA than approved.
		projectB, repoB, taskB, _, _, _, branchB, urlB, refB, readB := setupClosedChangeFixture(t, e, "reopen-moved-head", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, refB, []string{projectB}, nil, readB)
		var qidB string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskB).Scan(&qidB); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qidB, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("answer reopen B: %d %v", code, body)
		}
		otherHead := strings.Repeat("b", 40)
		readMovedOpen := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool == "pull_get" {
				pr := ghPull{Number: 42, State: "open", Draft: true, URL: urlB}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = otherHead, branchB, repoB, "main"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			}
			return readB(ctx, projectID, tool, args)
		}
		deliveryCIWorkerPass(e.ctx, e.app, refB, []string{projectB}, nil, readMovedOpen)
		if reopenCalls != 0 {
			t.Fatalf("forge reopen called on moved head: %d", reopenCalls)
		}
		var stateB string
		var activeB int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target='task:'||$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT count(*) FROM execution WHERE task_id=$1 AND state IN ('preparing','running','waiting'))`, taskB).Scan(&stateB, &activeB); err != nil {
			t.Fatal(err)
		}
		if stateB != closedReopenFailed || activeB != 0 {
			t.Fatalf("moved head: reopenState=%q active=%d, want failed and 0", stateB, activeB)
		}
	})

	t.Run("unconfirmed forge reopen reconciles on next pass without repeating write", func(t *testing.T) {
		var reopenCalls int
		e.app.closedChangeReopen = func(_ context.Context, _ string, _ closedChangeDecision) error {
			reopenCalls++
			return closedReopenUnconfirmedErr{err: errors.New("gateway timeout")}
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, repo, taskID, sid, _, head, branch, url, ref, read := setupClosedChangeFixture(t, e, "reopen-unconfirmed", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("answer reopen: %d %v", code, body)
		}

		// First pass gets an unconfirmed transport error -> recorded as unconfirmed.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'reopenState' FROM audit_log WHERE target='task:'||$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1`, taskID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if reopenCalls != 1 || state != closedReopenUnconfirmed {
			t.Fatalf("after timeout: reopenCalls=%d state=%q, want 1 and unconfirmed", reopenCalls, state)
		}

		// Next pass sees the forge actually applied the reopen on the exact approved head -> settles as reopened and admits the turn without re-mutating.
		readReopened := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool == "pull_get" {
				pr := ghPull{Number: 42, State: "open", Draft: true, URL: url}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, repo, "main"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			}
			return read(ctx, projectID, tool, args)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, readReopened)
		var active int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target='task:'||$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT count(*) FROM execution WHERE task_id=$1 AND session_id=$2 AND state IN ('preparing','running','waiting'))`, taskID, sid).Scan(&state, &active); err != nil {
			t.Fatal(err)
		}
		if reopenCalls != 1 || state != closedReopenReopened || active != 1 {
			t.Fatalf("after reconciliation: reopenCalls=%d state=%q active=%d, want 1, reopened and 1", reopenCalls, state, active)
		}
	})

	t.Run("replacement PR after start fresh gets its own closed-change card", func(t *testing.T) {
		project, repo, taskID, sid, _, head, _, _, ref, read := setupClosedChangeFixture(t, e, "replacement-pr", "main", false)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var firstQID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&firstQID); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": firstQID, "answer": closedChangeStartFresh,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("start fresh: %d %v", code, body)
		}

		// Finish the fresh writer's turn and publish a replacement PR #43 that also closes without merge.
		var freshSid, freshRun string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT e.id, e.session_id FROM execution e WHERE e.task_id=$1 AND e.session_id <> $2 ORDER BY e.started_at DESC LIMIT 1`,
			taskID, sid).Scan(&freshRun, &freshSid); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()-interval '5 seconds' WHERE id=$1`, freshRun)
		freshBranch := "fleet/" + freshSid
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+repo, "publish_draft", nil, contract.PublishingHostRecord{
				ProjectId: ptr(project), SourceExecutionId: &freshRun, Number: 43, State: "OPEN", IsDraft: false,
				Provider: ref.Provider, Host: ref.Host, Repo: repo, HeadSha: head, Branch: freshBranch, BaseBranch: ptr("main"),
			}, auditExtra{ProjectID: ptr(project)})
		}); err != nil {
			t.Fatal(err)
		}
		read43 := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			switch tool {
			case "pull_get":
				if args["number"] != "43" {
					t.Fatalf("unexpected pull_get for %v (PR #42 should be abandoned)", args)
				}
				pr := ghPull{Number: 43, State: "closed", URL: "https://github.com/" + repo + "/pull/43"}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, freshBranch, repo, "main"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			case "delivery_required_branch":
				return nil, fail(404, "Branch not found")
			default:
				t.Fatalf("unexpected forge read %s", tool)
				return nil, nil
			}
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read43)

		var secondQID string
		var secondOptions []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.question_id, q.options
			FROM problem p JOIN question q ON q.id=p.question_id
			WHERE p.cause=$1 AND p.state='open' AND q.state='open'`,
			taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&secondQID, &secondOptions); err != nil {
			t.Fatalf("expected fresh closed-change question for replacement PR #43: %v", err)
		}
		if secondQID == firstQID || !slices.Equal(tgChoices(secondOptions), []string{closedChangeStartFresh, closedChangeCancel}) {
			t.Fatalf("replacement PR question = %s (first %s), options = %v", secondQID, firstQID, tgChoices(secondOptions))
		}
	})

	t.Run("cancel the task", func(t *testing.T) {
		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "cancel", "main", false)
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
			t.Fatalf("question_answer cancel: %d %v", code, body)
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

	t.Run("reopen omitted when source branch is gone and label matches non-main base", func(t *testing.T) {
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error { return nil }
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "no-reopen", "release", false)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid string
		var rawOptions []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, options FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid, &rawOptions); err != nil {
			t.Fatal(err)
		}
		wantOptions := []string{"Start fresh from release", closedChangeCancel}
		if got := tgChoices(rawOptions); !slices.Equal(got, wantOptions) {
			t.Fatalf("options = %v, want %v", got, wantOptions)
		}
		if code, _ := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 400 {
			t.Fatalf("disallowed reopen choice status = %d, want 400", code)
		}
	})

	t.Run("legacy open optionless closed-change question is upgraded", func(t *testing.T) {
		project, _, taskID, sid, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "upgrade-legacy", "main", false)
		cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
		var legacyQID string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := problemRaise(q, "task-recovery", Problem{
				Cause: cause, ProjectID: project, Text: "Legacy closed PR problem",
				Data: map[string]string{"taskId": taskID, "executionId": runID, "sessionId": sid, "code": string(deliveryClosed), "head": head},
			}); err != nil {
				return err
			}
			open, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if err != nil {
				return err
			}
			by := "fleet"
			rep, err := createProblemDecision(q, open, questionAsk{
				Kind: "operator_decision", Text: "Legacy optionless question", AskedBy: &by,
				TaskID: taskID, ProjectID: project, DirectToOwner: true,
				Data: jsonBytes(workStallDecision{ProblemID: open.ID, Problem: problemCode(open.Seq), Escalation: "authority"}),
			}, testOwnerEmail)
			legacyQID = rep.QuestionId
			return err
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var legacyState, newQID string
		var newOptions []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			p.question_id, q.options
			FROM problem p JOIN question q ON q.id=p.question_id
			WHERE p.cause=$2 AND p.state='open'`, legacyQID, cause).Scan(&legacyState, &newQID, &newOptions); err != nil {
			t.Fatal(err)
		}
		if legacyState != "withdrawn" || newQID == legacyQID || !slices.Equal(tgChoices(newOptions), []string{closedChangeStartFresh, closedChangeCancel}) {
			t.Fatalf("legacyState=%s newQID=%s options=%v", legacyState, newQID, tgChoices(newOptions))
		}
	})

	t.Run("non-legacy operator decision with explicit options is preserved", func(t *testing.T) {
		project, _, taskID, sid, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "preserve-decision", "main", false)
		cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
		var customQID string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := problemRaise(q, "task-recovery", Problem{
				Cause: cause, ProjectID: project, Text: "Custom escalation",
				Data: map[string]string{"taskId": taskID, "executionId": runID, "sessionId": sid, "code": string(deliveryClosed), "head": head},
			}); err != nil {
				return err
			}
			open, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if err != nil {
				return err
			}
			by := "bot-pm"
			rep, err := createProblemDecision(q, open, questionAsk{
				Kind: "operator_decision", Text: "Explicit product escalation", Options: jsonBytes([]string{"Keep", "Drop"}), AskedBy: &by,
				TaskID: taskID, ProjectID: project, DirectToOwner: true,
				Data: jsonBytes(workStallDecision{ProblemID: open.ID, Problem: problemCode(open.Seq), Escalation: "product"}),
			}, testOwnerEmail)
			customQID = rep.QuestionId
			return err
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var state, linkedQID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.state, p.question_id
			FROM question q JOIN problem p ON p.cause=$2 AND p.state='open'
			WHERE q.id=$1`, customQID, cause).Scan(&state, &linkedQID); err != nil {
			t.Fatal(err)
		}
		if state != "open" || linkedQID != customQID {
			t.Fatalf("explicit operator decision was altered: state=%s linkedQID=%s (want open and %s)", state, linkedQID, customQID)
		}
	})

	t.Run("merged replacement PR supersedes older closed PR", func(t *testing.T) {
		project, _, taskID, _, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "merged-supersedes", "main", false)
		// Publish a replacement PR #43 that has already merged while the task still awaits delivery proof.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "merged", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qCount, pCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM question WHERE task_id=$1),
			(SELECT count(*) FROM problem WHERE cause=$2)`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qCount, &pCount); err != nil {
			t.Fatal(err)
		}
		if qCount != 0 || pCount != 0 {
			t.Fatalf("older closed PR raised stale decision despite merged replacement: questions=%d problems=%d", qCount, pCount)
		}
	})

	t.Run("answer withdraws the superseded closed-change card before the poll", func(t *testing.T) {
		project, _, taskID, _, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "withdraw-superseded", "main", false)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid, problemID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, p.id
			FROM question q JOIN problem p ON p.question_id=q.id
			WHERE q.task_id=$1 AND q.state='open' AND p.cause=$2 AND p.state='open'`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&qid, &problemID); err != nil {
			t.Fatalf("expected open closed-change question: %v", err)
		}

		// Replacement PR #43 merges while PR #42's closed-change card is still open.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "merged", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}

		// Even before the next poll, answering Cancel on the superseded card is refused and leaves the task open.
		if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeCancel,
		}, e.ownerHeaders()); code != 409 || reply["message"] != supersededClosedQuestion {
			t.Fatalf("superseded answer = %d %v", code, reply)
		}
		var state, reason string
		var audited bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, data->'withdrawal'->>'reason',
			EXISTS (SELECT 1 FROM audit_log WHERE target='question:'||q.id AND value='"withdrawn"'
			  AND payload->>'reason'=q.data->'withdrawal'->>'reason')
			FROM question q WHERE id=$1`, qid).Scan(&state, &reason, &audited); err != nil ||
			state != "withdrawn" || reason != supersededClosedQuestion || !audited {
			t.Fatalf("answer withdrawal = %s, %q, audited=%t: %v", state, reason, audited, err)
		}
		var taskState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM task WHERE id=$1`, taskID).Scan(&taskState); err != nil {
			t.Fatal(err)
		}
		if taskState == "cancelled" {
			t.Fatal("superseded card cancelled the task")
		}

		// The next poll closes the superseded Problem and preserves the withdrawal.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qState, pState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			(SELECT state FROM problem WHERE id=$2)`, qid, problemID).Scan(&qState, &pState); err != nil {
			t.Fatal(err)
		}
		if qState != "withdrawn" || pState != "closed" {
			t.Fatalf("after superseding poll: q=%s p=%s, want withdrawn/closed", qState, pState)
		}
	})

	t.Run("start fresh pins worktree baseRef to approved non-main base branch", func(t *testing.T) {
		project, _, taskID, sid, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "start-fresh-base", "release/v2", false)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": "Start fresh from release/v2",
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer start fresh: %d %v", code, body)
		}

		var newBase, newRepo string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(payload->>'startBaseBranch', ''), coalesce(payload->>'startRepo', '')
			FROM session WHERE task_id=$1 AND id<>$2`, taskID, sid).Scan(&newBase, &newRepo); err != nil {
			t.Fatal(err)
		}
		wantRepo := "github:github.com/" + ref.Slug
		if newBase != "release/v2" || newRepo != wantRepo {
			t.Fatalf("new session startBaseBranch=%q startRepo=%q, want release/v2 and %q", newBase, newRepo, wantRepo)
		}
		// Even when two repos share the same slug on different forges, full repo identity selects the exact one.
		p := &contract.StartPayload{Project: map[string]json.RawMessage{
			"worktree": jsonBytes(contract.ProjectWorktree{}),
			"repos": jsonBytes([]doc{
				{"id": "gitlab-mirror", "forge": "gitlab", "host": "gitlab.example.com", "remote": "https://gitlab.example.com/" + ref.Slug + ".git", "defaultBranch": "main"},
				{"id": "github-origin", "remote": "https://github.com/" + ref.Slug + ".git", "defaultBranch": "release/v2"},
			}),
		}}
		if err := startFreshCheckoutAt(nil, "", p, newBase, newRepo); err != nil {
			t.Fatalf("startFreshCheckoutAt: %v", err)
		}
		var wt contract.ProjectWorktree
		if err := json.Unmarshal(p.Project["worktree"], &wt); err != nil {
			t.Fatal(err)
		}
		var repos []struct{ ID string }
		if err := json.Unmarshal(p.Project["repos"], &repos); err != nil {
			t.Fatal(err)
		}
		if deref(wt.BaseRef) != "origin/release/v2" || wt.StartFromOrigin == nil || !*wt.StartFromOrigin || len(repos) != 2 || repos[0].ID != "github-origin" {
			t.Fatalf("worktree=%+v repos=%+v, want baseRef=origin/release/v2 startFromOrigin=true repos[0]=github-origin", wt, repos)
		}
		if err := startFreshCheckoutAt(nil, "", p, newBase, "github:github.com/invented/removed-repo"); err == nil {
			t.Fatal("startFreshCheckoutAt succeeded for a removed repository, want error")
		}
	})

	t.Run("transient preflight branch read keeps approved reopen pending until retry succeeds", func(t *testing.T) {
		var calls int
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error {
			calls++
			return nil
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, sid, _, head, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen-transient", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}

		// First poll after approval hits a transient 502 on the branch check: must stay pending, not failed.
		flakyRead := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool == "delivery_required_branch" {
				return nil, fail(502, "upstream gateway timeout")
			}
			return read(ctx, projectID, tool, args)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, flakyRead)

		var reopenState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'reopenState' FROM audit_log
			WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1`, "task:"+taskID).Scan(&reopenState); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenPending || calls != 0 {
			t.Fatalf("after transient branch error: reopenState=%q calls=%d, want pending and 0", reopenState, calls)
		}

		// Next poll with healthy branch read completes the reopen and admits the continuation turn.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var runCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT count(*) FROM execution WHERE task_id=$2 AND session_id=$3 AND state='preparing')`,
			"task:"+taskID, taskID, sid).Scan(&reopenState, &runCount); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenReopened || calls != 1 || runCount != 1 {
			t.Fatalf("after retry: reopenState=%q calls=%d runs=%d, want reopened/1/1 (head=%s)", reopenState, calls, runCount, head)
		}
	})

	t.Run("pending reopen does not reopen superseded change when replacement publishes after approval", func(t *testing.T) {
		var calls int
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error {
			calls++
			return nil
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, sid, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen-superseded", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}

		// Replacement PR #43 is published before the pending reopen runs.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "merged", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var reopenState string
		var runCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT count(*) FROM execution WHERE task_id=$2 AND session_id=$3 AND state='preparing')`,
			"task:"+taskID, taskID, sid).Scan(&reopenState, &runCount); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenFailed || calls != 0 || runCount != 0 {
			t.Fatalf("superseded pending reopen: state=%q calls=%d runs=%d, want failed/0/0", reopenState, calls, runCount)
		}
	})

	t.Run("replacement published during forge reopen blocks stale continuation admission", func(t *testing.T) {
		var project, taskID, sid, runID, head string
		var ref contract.RepoRef
		var read deliveryRecoveryRead
		project, _, taskID, sid, runID, head, _, _, ref, read = setupClosedChangeFixture(t, e, "reopen-race", "main", true)
		e.app.closedChangeReopen = func(ctx context.Context, _ string, _ closedChangeDecision) error {
			// Simulate replacement PR #43 publishing while the forge reopen call is in flight.
			return e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
				return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, map[string]any{
					"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
					"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
					"state": "open", "sourceExecutionId": runID,
				}, auditExtra{ProjectID: &project})
			})
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var reopenState string
		var runCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT count(*) FROM execution WHERE task_id=$2 AND session_id=$3 AND state='preparing')`,
			"task:"+taskID, taskID, sid).Scan(&reopenState, &runCount); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenFailed || runCount != 0 {
			t.Fatalf("race superseded reopen: state=%q runs=%d, want failed/0", reopenState, runCount)
		}

		// On the next poll, even if PR #42 is reported open (and #43 is merged), PR #42 must not re-enter recovery.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "merged", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}
		reopenedRead := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool == "pull_get" {
				var pr ghPull
				pr.Number, pr.State, pr.Draft, pr.URL = 42, "open", true, "https://github.com/"+ref.Slug+"/pull/42"
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, "fleet/topic", ref.Slug, "main"
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				return jsonBytes(pr), nil
			}
			return read(ctx, projectID, tool, args)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, reopenedRead)

		var nextRuns, openProblems int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM execution WHERE task_id=$1 AND session_id=$2 AND state='preparing'),
			(SELECT count(*) FROM problem WHERE cause=$3 AND state='open')`,
			taskID, sid, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&nextRuns, &openProblems); err != nil {
			t.Fatal(err)
		}
		if nextRuns != 0 || openProblems != 0 {
			t.Fatalf("next poll after race re-entered recovery: runs=%d problems=%d, want 0/0", nextRuns, openProblems)
		}
	})

	t.Run("later blocking question defers pending reopen without mutating forge", func(t *testing.T) {
		var calls int
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error {
			calls++
			return nil
		}
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, sid, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen-blocked", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}

		// Open a separate blocking question on the task before the reopen poll runs.
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,options,asked_by,data)
			VALUES($1,$2,$3,'operator_decision','open','Hold for product sign-off','["Proceed","Stop"]'::jsonb,'bot-pm','{"escalation":"product"}')`,
			newID(), project, taskID)

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var reopenState string
		var runCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT count(*) FROM execution WHERE task_id=$2 AND session_id=$3 AND state='preparing')`,
			"task:"+taskID, taskID, sid).Scan(&reopenState, &runCount); err != nil {
			t.Fatal(err)
		}
		if calls != 0 || reopenState != closedReopenPending || runCount != 0 {
			t.Fatalf("blocked reopen: calls=%d state=%q runs=%d, want 0/pending/0", calls, reopenState, runCount)
		}
	})

	t.Run("definitive 403 branch lookup records terminal reopen failure", func(t *testing.T) {
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error { return nil }
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen-branch-403", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}
		forbiddenBranchRead := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			if tool == "delivery_required_branch" {
				return nil, fail(403, "Forbidden")
			}
			return read(ctx, projectID, tool, args)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, forbiddenBranchRead)

		var reopenState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'reopenState' FROM audit_log
			WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1`, "task:"+taskID).Scan(&reopenState); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenFailed {
			t.Fatalf("403 branch preflight reopenState = %q, want failed", reopenState)
		}
	})

	t.Run("superseded closed receipt fails pending reopen on poll instead of leaving it pending", func(t *testing.T) {
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error { return nil }
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, _, runID, head, branch, _, ref, read := setupClosedChangeFixture(t, e, "closed-receipt-superseded", "main", true)
		// Record a CLOSED status receipt on PR #42.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "42",
				"branch": branch, "baseBranch": "main", "headSha": head,
				"state": "closed", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}
		// Replacement PR #43 merges before the next poll.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "merged", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var reopenState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'reopenState' FROM audit_log
			WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1`, "task:"+taskID).Scan(&reopenState); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenFailed {
			t.Fatalf("closed-receipt superseded reopenState = %q, want failed", reopenState)
		}
	})

	t.Run("confirmed 404 read during pending reopen records terminal failure and raises problem", func(t *testing.T) {
		e.app.closedChangeReopen = func(context.Context, string, closedChangeDecision) error { return nil }
		t.Cleanup(func() { e.app.closedChangeReopen = nil })

		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "reopen-404", "main", true)
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var qid string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&qid); err != nil {
			t.Fatal(err)
		}
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qid, "answer": closedChangeReopen,
		}, e.ownerHeaders()); code != 200 {
			t.Fatalf("question_answer reopen: %d %v", code, body)
		}

		notFoundRead := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			return nil, fail(404, "Not Found")
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, notFoundRead)

		var reopenState, pState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT value->>'reopenState' FROM audit_log WHERE target=$1 AND field='delivery-closed-decision' ORDER BY seq DESC LIMIT 1),
			(SELECT state FROM problem WHERE cause=$2 ORDER BY seq DESC LIMIT 1)`,
			"task:"+taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&reopenState, &pState); err != nil {
			t.Fatal(err)
		}
		if reopenState != closedReopenFailed || pState != "open" {
			t.Fatalf("404 pending reopen: state=%q problem=%q, want failed/open", reopenState, pState)
		}
	})

	t.Run("problem_recover retry does not bypass a separate human product decision on a closed-change problem", func(t *testing.T) {
		project, _, taskID, sid, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "retry-no-bypass", "main", false)
		cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
		var problemID string
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := problemRaise(q, "task-recovery", Problem{
				Cause: cause, ProjectID: project, Text: "Custom product escalation",
				Data: map[string]string{"taskId": taskID, "executionId": runID, "sessionId": sid, "code": string(deliveryClosed), "head": head},
			}); err != nil {
				return err
			}
			open, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if err != nil {
				return err
			}
			problemID = open.ID
			by := "bot-pm"
			_, err = createProblemDecision(q, open, questionAsk{
				Kind: "operator_decision", Text: "Explicit product escalation", Options: jsonBytes([]string{"Keep", "Drop"}), AskedBy: &by,
				TaskID: taskID, ProjectID: project, DirectToOwner: true,
				Data: jsonBytes(workStallDecision{ProblemID: open.ID, Problem: problemCode(open.Seq), Escalation: "product"}),
			}, testOwnerEmail)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var detail contract.ProblemGetReply
		e.opInto(t, "problem_get", doc{"id": problemID}, e.ownerHeaders(), &detail)
		retryIdx := slices.IndexFunc(detail.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool { return a.Action == "retry" })
		if retryIdx < 0 || detail.Recovery.Actions[retryIdx].Status == "eligible" {
			t.Fatalf("retry unexpectedly bypassed explicit product decision: %+v", detail.Recovery.Actions)
		}
	})

	t.Run("legacy answered closed-change question without typed binding suppresses repeat", func(t *testing.T) {
		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "legacy-answered-no-repeat", "main", false)
		changeKey := "github:github.com/" + ref.Slug + "#42"
		// Simulate a legacy answered card (like Q-FLT-1382 for PR #1811) with no typed data.closedChange binding.
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,answer)
			VALUES($1,$2,$3,'operator_decision','answered',$4,'fleet','start fresh')`,
			newID(), project, taskID, "T-TEST · "+changeKey+". The forge closed this published change without a merge.")

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var openQ int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&openQ); err != nil {
			t.Fatal(err)
		}
		if openQ != 0 {
			t.Fatalf("open questions after legacy answered card = %d, want 0", openQ)
		}
	})

	t.Run("unrelated answered Fleet question for the same change does not suppress first closure card", func(t *testing.T) {
		project, _, taskID, _, _, _, _, _, ref, read := setupClosedChangeFixture(t, e, "unrelated-answered-allows-card", "main", false)
		changeKey := "github:github.com/" + ref.Slug + "#42"
		// Prior answered Fleet question for the same change key containing "closed" and "merge" in another context.
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,answer)
			VALUES($1,$2,$3,'operator_decision','answered',$4,'fleet','granted')`,
			newID(), project, taskID, "T-TEST · "+changeKey+". Merge queue check closed with access error; grant repository access.")

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var openQ int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&openQ); err != nil {
			t.Fatal(err)
		}
		if openQ != 1 {
			t.Fatalf("open questions after unrelated answered card = %d, want 1", openQ)
		}
	})

	t.Run("abandoning replacement PR #43 does not revive older closed PR #42", func(t *testing.T) {
		project, _, taskID, _, runID, head, _, _, ref, read := setupClosedChangeFixture(t, e, "abandoned-supersedes", "main", false)
		// Publish closed replacement PR #43 and record it as abandoned (start_fresh).
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "closed", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project}); err != nil {
				return err
			}
			return audit(q, "task:"+taskID, "delivery-closed-decision", nil, closedChangeRecord{
				Change: "github:github.com/" + ref.Slug + "#43", Action: closedActionStartFresh, Abandoned: true,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

		var openQ, openP int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM question WHERE task_id=$1 AND state='open'),
			(SELECT count(*) FROM problem WHERE cause=$2 AND state='open')`,
			taskID, taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&openQ, &openP); err != nil {
			t.Fatal(err)
		}
		if openQ != 0 || openP != 0 {
			t.Fatalf("older closed PR #42 was revived after PR #43 was abandoned: questions=%d problems=%d", openQ, openP)
		}
	})

	t.Run("older merged PR #42 does not withdraw current closed PR #43 decision", func(t *testing.T) {
		project, _, taskID, _, runID, head, branch, _, ref, _ := setupClosedChangeFixture(t, e, "older-merged-no-withdraw", "main", false)
		// Publish newer closed PR #43 while PR #42's receipt still says open.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "closed", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}
		readBoth := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			switch tool {
			case "pull_get":
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				if args["number"] == "42" {
					pr := ghPull{Number: 42, State: "closed", MergedAt: ptr("2026-12-10T09:00:00Z"), URL: "https://github.com/" + ref.Slug + "/pull/42"}
					pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, ref.Slug, "main"
					return jsonBytes(pr), nil
				}
				pr := ghPull{Number: 43, State: "closed", URL: "https://github.com/" + ref.Slug + "/pull/43"}
				pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, "fleet/topic-v2", ref.Slug, "main"
				return jsonBytes(pr), nil
			case "delivery_required_branch":
				return nil, fail(404, "Branch not found")
			default:
				t.Fatalf("unexpected forge read %s/%s: %v", projectID, tool, args)
				return nil, nil
			}
		}

		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, readBoth)
		var origQID, origPID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, question_id FROM problem WHERE cause=$1 AND state='open'`,
			taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&origPID, &origQID); err != nil {
			t.Fatalf("expected open Problem with linked question after first pass: %v", err)
		}
		// Second pass: polling older merged #42 must not close #43's Problem or withdraw and recreate #43's question.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, readBoth)

		var qState, pState, linkedQID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			(SELECT state FROM problem WHERE id=$2),
			(SELECT coalesce(question_id, '') FROM problem WHERE id=$2)`,
			origQID, origPID).Scan(&qState, &pState, &linkedQID); err != nil {
			t.Fatal(err)
		}
		if qState != "open" || pState != "open" || linkedQID != origQID {
			t.Fatalf("older merged PR #42 disturbed PR #43 decision: question=%q problem=%q linkedQID=%q (want open/open/%s)", qState, pState, linkedQID, origQID)
		}
	})

	t.Run("older merged PR #42 does not withdraw a newer legacy pre-upgrade closed PR #43 card", func(t *testing.T) {
		project, _, taskID, _, runID, head, branch, _, ref, _ := setupClosedChangeFixture(t, e, "older-merged-legacy-43", "main", false)
		// Publish newer closed PR #43 while PR #42's receipt still says open.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return audit(q, "publishing:"+ref.Slug, "status", nil, map[string]any{
				"provider": "github", "host": "github.com", "repo": ref.Slug, "number": "43",
				"branch": "fleet/topic-v2", "baseBranch": "main", "headSha": head,
				"state": "closed", "sourceExecutionId": runID,
			}, auditExtra{ProjectID: &project})
		}); err != nil {
			t.Fatal(err)
		}
		// Seed a pre-upgrade legacy delivery-closed-without-merge Problem and optionless question for PR #43
		// with neither data.change nor closedChange metadata (only the change key in the text).
		legacyQID := newID()
		legacyPID := newID()
		change43 := "github:github.com/" + ref.Slug + "#43"
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,question_id)
			VALUES($1,$2,'delivery','delivery-recovery',$3,$4,$5,'open',$6)`,
			legacyPID, taskRecoveryCause(taskID, deliveryRecoveryCause), project,
			"T-TEST · "+change43+". The forge closed this published change without a merge.",
			`{"code":"delivery-closed-without-merge"}`, legacyQID)
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,asked_by,data)
			VALUES($1,$2,$3,'operator_decision','open',$4,'fleet',$5)`,
			legacyQID, project, taskID,
			"T-TEST · "+change43+". The forge closed this published change without a merge.",
			`{"problemId":"`+legacyPID+`","escalation":"authority"}`)

		read42Merged := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
			switch tool {
			case "pull_get":
				*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
				if args["number"] == "42" {
					pr := ghPull{Number: 42, State: "closed", MergedAt: ptr("2026-12-10T09:00:00Z"), URL: "https://github.com/" + ref.Slug + "/pull/42"}
					pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, ref.Slug, "main"
					return jsonBytes(pr), nil
				}
				return nil, fail(503, "temporary error on #43")
			default:
				return nil, fail(404, "not found")
			}
		}

		// Observing #42 merged before #43 is upgraded must NOT close #43's legacy Problem or withdraw its question.
		deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read42Merged)

		var qState, pState string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT state FROM question WHERE id=$1),
			(SELECT state FROM problem WHERE id=$2)`, legacyQID, legacyPID).Scan(&qState, &pState); err != nil {
			t.Fatal(err)
		}
		if qState != "open" || pState != "open" {
			t.Fatalf("older merged PR #42 withdrew legacy PR #43 card: question=%q problem=%q, want open/open", qState, pState)
		}
	})
}

func TestDeliveryClosedGitLabOmitsUnfencedReopen(t *testing.T) {
	e := openTestCoordinator(t, false)
	// Without a conditional head-fenced reopen provider, GitLab closed MRs must not offer Reopen.
	var canReopen bool
	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		target := deliveryRecoveryTarget{
			ref:    contract.RepoRef{Provider: "gitlab", Host: "gitlab.example.com", Slug: "group/app"},
			worker: db.DeliveryCIWorkersRow{ProjectID: ptr("proj")},
		}
		canReopen = deliveryCanReopen(q, target, deliveryRecoveryObservation{branchPresent: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if canReopen {
		t.Fatal("deliveryCanReopen = true for GitLab without conditional head-fenced reopen, want false")
	}
	if err := reopenClosedChangeOnForge(e.ctx, e.app, "proj", "task-1", &closedChangeDecision{
		Provider: "gitlab", Host: "gitlab.example.com", Repo: "group/app", Number: "42",
	}, true); err == nil {
		t.Fatal("reopenClosedChangeOnForge succeeded for GitLab without conditional head fence, want error")
	}
}

func TestDeliveryClosedProblemRecoverRetryEligibility(t *testing.T) {
	e := openTestCoordinator(t, false)
	project, _, taskID, sid, firstRun, _, _, _, ref, read := setupClosedChangeFixture(t, e, "retry-latest", "main", false)

	// Add a newer execution on the same task/session so latest != firstRun (the publishing execution).
	secondRun := newID()
	lifecycleSQL(t, e, `UPDATE execution SET started_at=now()-interval '20 seconds',ended_at=now()-interval '15 seconds' WHERE id=$1`, firstRun)
	lifecycleSQL(t, e, `INSERT INTO execution(id,project_id,task_id,session_id,kind,state,observation,started_at,ended_at,data)
		VALUES($1,$2,$3,$4,'agent_run','succeeded','confirmed',now()-interval '10 seconds',now()-interval '5 seconds','{"outcome":"succeeded"}')`,
		secondRun, project, taskID, sid)

	var deadEnds int
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "problem.recovery.dead_end" && s.Kind == obs.KindCheck && deref(s.TaskID) == taskID {
			deadEnds++
		}
	})
	defer obs.SetSink(nil)

	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)
	// Repeat poll on the same closed change must evaluate the persisted linked Problem and not emit a false dead end.
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, read)

	var problemID, qid, problemText string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.id, p.question_id, p.text
		FROM problem p WHERE p.cause=$1 AND p.state='open'`,
		taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&problemID, &qid, &problemText); err != nil {
		t.Fatalf("expected open closed-PR problem: %v", err)
	}
	if !strings.Contains(problemText, "Eligible controls: retry.") {
		t.Fatalf("closed-PR Problem text should list retry as eligible, got: %s", problemText)
	}
	if deadEnds != 0 {
		t.Fatalf("closed-PR Problem with eligible retry must not emit problem.recovery.dead_end, got %d", deadEnds)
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
	// T-FLT-1116: the closed change's own question does not block complete_with_gap either.
	for _, a := range detail.Recovery.Actions {
		if a.Action == "complete_with_gap" && strings.Contains(deref(a.Reason), "human decision is pending") {
			t.Fatalf("complete_with_gap blocked by the closed change's own question: %+v", a)
		}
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

	// If the retried turn opens a replacement PR #43 while old PR #42 stays closed, PR #42 does not re-raise a blocking card.
	var retryRun string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1 ORDER BY started_at DESC LIMIT 1`, taskID).Scan(&retryRun); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()-interval '5 seconds' WHERE id=$1`, retryRun)
	head := strings.Repeat("a", 40)
	branch := "fleet/" + sid
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return audit(q, "publishing:"+ref.Slug, "publish_draft", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &retryRun, Number: 43, State: "OPEN", IsDraft: true,
			Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	readBoth := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		if tool == "pull_get" && args["number"] == "43" {
			pr := ghPull{Number: 43, State: "open", Draft: true, URL: "https://github.com/" + ref.Slug + "/pull/43"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, ref.Slug, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		return read(ctx, projectID, tool, args)
	}
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, readBoth)
	var openQuestions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&openQuestions); err != nil {
		t.Fatal(err)
	}
	if openQuestions != 0 {
		t.Fatalf("old closed PR raised a blocking question despite replacement PR #43: openQuestions=%d", openQuestions)
	}

	// If replacement PR #43 later closes without merge too — even if a late CLOSED status receipt for older PR #42 arrives after it — PR #43 still receives its own typed closed-change card.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now()-interval '1 second' WHERE task_id=$1 AND ended_at IS NULL`, taskID)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := audit(q, "publishing:"+ref.Slug, "status", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &retryRun, Number: 43, State: "CLOSED", IsDraft: false,
			Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
		}, auditExtra{ProjectID: ptr(project)}); err != nil {
			return err
		}
		return audit(q, "publishing:"+ref.Slug, "status", nil, contract.PublishingHostRecord{
			ProjectId: ptr(project), SourceExecutionId: &firstRun, Number: 42, State: "CLOSED", IsDraft: false,
			Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, HeadSha: head, Branch: branch, BaseBranch: ptr("main"),
		}, auditExtra{ProjectID: ptr(project)})
	}); err != nil {
		t.Fatal(err)
	}
	readBothClosed := func(ctx context.Context, projectID, tool string, args map[string]string) ([]byte, error) {
		if tool == "pull_get" && args["number"] == "43" {
			pr := ghPull{Number: 43, State: "closed", URL: "https://github.com/" + ref.Slug + "/pull/43"}
			pr.Head.SHA, pr.Head.Ref, pr.Head.Repo.FullName, pr.Base.Ref = head, branch, ref.Slug, "main"
			*(ctx.Value(forgeReadAtKey{}).(*time.Time)) = time.Now()
			return jsonBytes(pr), nil
		}
		return read(ctx, projectID, tool, args)
	}
	deliveryCIWorkerPass(e.ctx, e.app, ref, []string{project}, nil, readBothClosed)
	var closed43QID string
	var closed43Change string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.id, coalesce(q.data->'closedChange'->>'number', '')
		FROM question q WHERE q.task_id=$1 AND q.state='open'`, taskID).Scan(&closed43QID, &closed43Change); err != nil {
		t.Fatalf("expected closed-change card for closed replacement PR #43: %v", err)
	}
	if closed43Change != "43" {
		t.Fatalf("closed-change card number = %q, want 43", closed43Change)
	}
	// Close the replacement PR #43 problem/question cleanly before testing veto below.
	lifecycleSQL(t, e, `UPDATE question SET state='withdrawn' WHERE id=$1`, closed43QID)
	lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE cause=$1`, taskRecoveryCause(taskID, deliveryRecoveryCause))

	// A non-closed delivery-nonconvergence Problem (such as delivery-merge-veto) does not gain retry eligibility.
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE task_id=$1 AND ended_at IS NULL`, taskID)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason='awaiting delivery proof' WHERE id=$1`, taskID)
	var latestID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM execution WHERE task_id=$1 ORDER BY started_at DESC LIMIT 1`, taskID).Scan(&latestID); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "task-recovery", Problem{
			Cause: taskRecoveryCause(taskID, deliveryRecoveryCause), ProjectID: project, Text: "Vetoed delivery",
			Data: map[string]string{"taskId": taskID, "executionId": latestID, "sessionId": sid, "code": string(deliveryVeto)},
		})
	}); err != nil {
		t.Fatal(err)
	}
	var vetoProblemID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM problem WHERE cause=$1 AND state='open'`,
		taskRecoveryCause(taskID, deliveryRecoveryCause)).Scan(&vetoProblemID); err != nil {
		t.Fatal(err)
	}
	if code, body := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{
		"id": vetoProblemID, "action": "retry", "reason": "Try retrying vetoed delivery",
	}, e.ownerHeaders()); code != 409 || !strings.Contains(string(jsonBytes(body)), "This recovery cause does not authorize a retry") {
		t.Fatalf("veto delivery problem retry = %d %v, want 409 unauthorized retry cause", code, body)
	}
}
