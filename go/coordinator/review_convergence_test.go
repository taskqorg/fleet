package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

func seedReviewRound(t *testing.T, e *testCoordEnv, taskID, writerSessionID, writerExecID, head, verdict, summary string, finishedAt time.Time, storeArtifact bool) (execID, artifactID string) {
	t.Helper()
	revSessionID := newID()
	execID = newID()
	if storeArtifact {
		artifactID = newID()
	}
	payload := jsonBytes(doc{
		"access": "read", "branch": false, "role": "reviewer", "preset": "review",
		"reviewHead": head, "agentConfig": doc{"id": claudeReviewProfile},
	})
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, payload, created_by_session_id, created_by_execution_id, created_at)
		VALUES ($1, 'fleet', $2, $3::jsonb, NULLIF($4, ''), NULLIF($5, ''), $6)`,
		revSessionID, taskID, string(payload), writerSessionID, writerExecID, finishedAt.Add(-time.Second))
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, started_at, ended_at, updated_at)
		VALUES ($1, 'agent_run', 'succeeded', 'confirmed', 'fleet', $2, $3, $4, $4, $4)`,
		execID, taskID, revSessionID, finishedAt)
	if storeArtifact {
		lifecycleSQL(t, e, `INSERT INTO artifact(id, project_id, scope, content_hash, size, media_type, name, execution_id, task_id, required, role, state)
			VALUES ($1, 'fleet', 'prod', $2, 120, 'text/markdown; charset=utf-8', 'review-reply.md', $3, $4, false, 'original', 'stored')`,
			artifactID, sha256hex([]byte(artifactID)), execID, taskID)
	}
	lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id, status, artifact_id, delivered_at, review_head, verdict, verdict_summary)
		VALUES ($1, 'completed', NULLIF($2, ''), $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''))`,
		execID, artifactID, finishedAt, head, verdict, summary)
	return execID, artifactID
}

func seedFleetReviewProject(t *testing.T, e *testCoordEnv) {
	t.Helper()
	e.app.fenceTaskPublishing = func(context.Context, string) error { return nil }
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "review-conv-project", "id": fleetReviewProject, "content": doc{
		"settings": doc{
			"id": fleetReviewProject, "name": "Fleet",
			"roles":        doc{"worker": "coding-worker", "reviewer": claudeReviewProfile},
			"contextFiles": []string{"rules.md"},
			"execution":    doc{"forge": true},
			"integration":  doc{"mode": "pr", "mergeMethod": "squash"},
			"repos":        []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented review convergence fixture."}},
	}}, e.ownerHeaders(), &project)
}

func seedWriterTask(t *testing.T, e *testCoordEnv, title, outcome string) (taskID, writerSessionID, writerExecID string) {
	t.Helper()
	taskID = newID()
	writerSessionID = newID()
	writerExecID = newID()
	lifecycleSQL(t, e, `INSERT INTO task(id, project_id, title, expected_outcome, state, directed_by)
		VALUES ($1, 'fleet', $2, $3, 'in_progress', $4)`, taskID, title, outcome, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
		VALUES ($1, 'fleet', $2, $3, '{"access":"write","branch":true,"role":"worker","agentConfig":{"id":"coding-worker"}}'::jsonb)`,
		writerSessionID, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by)
		VALUES ($1, 'agent_run', 'running', 'confirmed', 'fleet', $2, $3, $4)`,
		writerExecID, taskID, writerSessionID, testOwnerEmail)
	return taskID, writerSessionID, writerExecID
}

func TestReviewConvergenceTFLT775Replay(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	h := e.ownerHeaders()

	taskID, writerSessionID, writerExecID := seedWriterTask(t, e,
		"Delivery recovery never exits in silence",
		"Named skips for the known silent exits and one operator control.")
	// Seed a published PR receipt like T-FLT-775 (PR #1857).
	head1 := "86f6a90936b17dbdb3ea7181c130d112297934e6"
	head2 := "2ceec3e0eb2a24bce801732712c8d94da5ebbd3d"
	head3 := "a2850ca7b5b880f6e54c0afd12276b884ece7782"
	head4 := "da0a2458b377dd3a6fca3f4d35e3469309aff641"
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "publish_draft", nil, contract.PublishingHostRecord{
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet", Number: 1857,
			Branch: "fleet/" + writerSessionID, BaseBranch: ptr("main"), HeadSha: head3,
			Url: "https://github.com/taskqorg/fleet/pull/1857", State: "OPEN",
			SourceExecutionId: ptr(writerExecID),
		}, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}

	// Replay T-FLT-775's first 3 Fail review rounds on 2026-12-10 UTC.
	t1 := time.Date(2026, 12, 10, 8, 26, 33, 0, time.UTC)
	t2 := time.Date(2026, 12, 10, 8, 44, 6, 0, time.UTC)
	t3 := time.Date(2026, 12, 10, 9, 4, 13, 0, time.UTC)

	_, art1 := seedReviewRound(t, e, taskID, writerSessionID, writerExecID, head1, reviewFail,
		"Known changes can still skip recovery silently.", t1, true)
	// After 1 Fail a 2nd review start is admitted.
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, head2, "session_start")
		if err != nil || ref != nil {
			t.Fatalf("after 1 Fail: ref=%+v err=%v; want admitted", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, art2 := seedReviewRound(t, e, taskID, writerSessionID, writerExecID, head2, reviewFail,
		"Recovery can still audit an older head.", t2, true)
	unconfirmed, _ := seedReviewRound(t, e, taskID, writerSessionID, writerExecID, head3, reviewFail,
		"Provisional result from an unconfirmed reviewer.", t2.Add(time.Minute), false)
	lifecycleSQL(t, e, `UPDATE execution SET observation='unconfirmed' WHERE id=$1`, unconfirmed)
	// After 2 confirmed Fails a 3rd review start is refused (owner decision 2026-12-15: two Fail rounds stop the series).
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, head3, "session_start")
		if err != nil || ref == nil || ref.FailCount != 2 {
			t.Fatalf("after 2 Fails: ref=%+v err=%v; want refusal with FailCount=2", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	_, art3 := seedReviewRound(t, e, taskID, writerSessionID, writerExecID, head3, reviewFail,
		"Recovery can still record an older head and lose a branch-only change.", t3, true)

	// 4th reviewer start (head4) must be refused with 409 "review not converging".
	code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer",
		"access": "read", "branch": false, "requestId": newID(),
		"callerSessionId": writerSessionID, "callerExecutionId": writerExecID,
	}, h)
	if code != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("4th review start = %d %v; want 409 %q", code, body, reviewConvergenceRefusalMessage)
	}

	// Verify writer turn was stopped (stopRequested=true).
	var stopReq bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT COALESCE((data->>'stopRequested')::bool, false) FROM execution WHERE id=$1`, writerExecID).Scan(&stopReq); err != nil || !stopReq {
		t.Fatalf("writer execution stopRequested=%v err=%v; want true", stopReq, err)
	}

	// The refusal is durable and the replan cannot start until the writer stops.
	var waitReason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT COALESCE(wait_reason, '') FROM task WHERE id=$1`, taskID).Scan(&waitReason); err != nil || waitReason != awaitingReviewReplan {
		t.Fatalf("task wait_reason=%q err=%v; want %s", waitReason, err, awaitingReviewReplan)
	}
	var qCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1`, taskID).Scan(&qCount); err != nil || qCount != 0 {
		t.Fatalf("question count=%d err=%v; want 0 before the replan", qCount, err)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {

		raw, err := q.db().TaskReviewLatestRefusal(q.ctx(), taskID)
		if err != nil {
			return err
		}
		var event reviewConvergenceAudit
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		got := event.Replan
		if got == nil || got.PRNumber != 1857 || got.FailCount != 3 || len(got.Reports) != 3 ||
			got.Reports[0].ArtifactID != art1 || got.Reports[1].ArtifactID != art2 || got.Reports[2].ArtifactID != art3 {
			t.Fatalf("pending replay evidence = %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify audit row was recorded for the refusal.
	var auditCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='review-not-converging'`, "task:"+taskID).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("audit count=%d err=%v; want 1", auditCount, err)
	}
	_ = head4
}

func TestReviewConvergenceRefusalPathsAuditWithoutQuestions(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	h := e.ownerHeaders()

	taskID, writerSessionID, writerExecID := seedWriterTask(t, e, "Multi-path convergence test", "Keep scope clean.")
	now := time.Now().UTC().Add(-20 * time.Minute)

	// Unreadable verdict (verdict = "") and lost reviewer events (no review_result_work row) do not count.
	seedReviewRound(t, e, taskID, writerSessionID, writerExecID, "1111111111111111111111111111111111111111", "", "", now, true)
	// Also seed a bad row on ANOTHER task to confirm isolation.
	otherTask, otherSess, otherExec := seedWriterTask(t, e, "Other task", "Other outcome")
	seedReviewRound(t, e, otherTask, otherSess, otherExec, "2222222222222222222222222222222222222222", reviewFail, "Other fail", now, true)

	// 3 Fail rounds on our task.
	for i := range 3 {
		seedReviewRound(t, e, taskID, writerSessionID, writerExecID,
			strings.Repeat(string(rune('a'+i)), 40), reviewFail, "Blocking defect", now.Add(time.Duration(i+1)*time.Minute), true)
	}

	// Path 1: session_start with role="reviewer"
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
	}, h); code != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("role=reviewer start = %d %v; want 409", code, body)
	}

	// Path 2: session_start with preset="review"
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "preset": "review", "requestId": newID(),
	}, h); code != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("preset=review start = %d %v; want 409", code, body)
	}

	// Path 3: session_start with preset="review" and reviewer="auto"
	if code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "preset": "review", "reviewer": "auto", "requestId": newID(),
	}, h); code != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("reviewer=auto start = %d %v; want 409", code, body)
	}

	// Path 4: pipeline review step (startAgentStep)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		run := &runRecord{
			ID: newID(), ProjectID: ptr("fleet"), TaskID: taskID, FleetReview: true,
			RequestedBy: pipelineRequester{Email: testOwnerEmail},
		}
		step := &pipelineDefStep{ID: "review", Kind: "agent", Role: "reviewer", Profile: claudeReviewProfile, Output: jsonBytes(pipelineReviewReply)}
		_, err := startAgentStep(q, run, step, run.ID+":step:review", "Review the diff", nil)
		var he *HTTPError
		if !isHTTPError(err, 409, &he) || !strings.Contains(he.Error(), reviewConvergenceRefusalMessage) {
			t.Fatalf("pipeline startAgentStep err=%v; want 409 %q", err, reviewConvergenceRefusalMessage)
		}
		return nil // commit so afterCommit records refusal audit
	}); err != nil {
		t.Fatal(err)
	}

	// Repeated refusals across all 4 paths share pending replan custody, record each refusal and ask nobody.
	var qCount, auditCount int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qCount); err != nil || qCount != 0 {
		t.Fatalf("question count after 4 refusals = %d (err=%v); want 0", qCount, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='review-not-converging'`, "task:"+taskID).Scan(&auditCount); err != nil || auditCount != 4 {
		t.Fatalf("audit count after 4 refusals = %d (err=%v); want 4", auditCount, err)
	}

	// Other task with only 1 Fail is unaffected.
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, otherTask, "fleet", otherExec, otherSess, "", "session_start")
		if err != nil || ref != nil {
			t.Fatalf("otherTask check: ref=%+v err=%v; want admitted", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func isHTTPError(err error, code int, target **HTTPError) bool {
	if err == nil {
		return false
	}
	var he *HTTPError
	if ok := func() bool {
		he, _ = err.(*HTTPError)
		return he != nil
	}(); ok && he.Code == code {
		*target = he
		return true
	}
	return false
}

func TestReviewConvergenceUsedPassResetsCount(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, writerSessionID, writerExecID := seedWriterTask(t, e, "Used pass reset", "Verify used pass resets counter.")
	base := time.Now().UTC().Add(-30 * time.Minute)

	// 2 Fails, then 1 UNUSED Pass, then 1 Fail => still 3 Fails since no used Pass!
	seedReviewRound(t, e, taskID, writerSessionID, writerExecID, strings.Repeat("1", 40), reviewFail, "Fail 1", base, true)
	seedReviewRound(t, e, taskID, writerSessionID, writerExecID, strings.Repeat("2", 40), reviewFail, "Fail 2", base.Add(2*time.Minute), true)
	passHead := strings.Repeat("3", 40)
	passExecution, passArt := seedReviewRound(t, e, taskID, writerSessionID, writerExecID, passHead, reviewPass, "Looks good", base.Add(4*time.Minute), true)
	seedReviewRound(t, e, taskID, writerSessionID, writerExecID, strings.Repeat("4", 40), reviewFail, "Fail 3", base.Add(6*time.Minute), true)

	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, "", "session_start")
		if err != nil || ref == nil || ref.FailCount != 3 || ref.LastPassedHead != passHead || ref.LastPassedArtifactID != passArt {
			t.Fatalf("with unused Pass: ref=%+v err=%v; want refusal with FailCount=3 and LastPassedHead=%s", ref, err, passHead)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	lifecycleSQL(t, e, `UPDATE session SET payload=payload || $2::jsonb WHERE id=(SELECT session_id FROM execution WHERE id=$1)`,
		passExecution, jsonBytes(doc{"reviewRecovery": doc{"lease": strings.Repeat("c", 40), "branch": "fleet/" + writerSessionID, "number": 1857}}))
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, "", "session_start")
		if err != nil || ref == nil || ref.LastPassedHead != passHead || ref.LastPassedArtifactID != "" {
			t.Fatalf("a Pass on an obsolete lease is evidence without a publish option: ref=%+v err=%v", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Older draft rebase receipts have no draftRebase marker or review artifact.
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "republish_draft", nil, contract.PublishingHostRecord{
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet", Number: 1857,
			HeadSha: strings.Repeat("8", 40), IsDraft: true, SourceExecutionId: ptr(writerExecID),
		}, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	// A FAILED record_code_review (error non-empty) must NOT reset the counter.
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "record_code_review", nil, contract.PublishingHostRecord{
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet", Number: 1857,
			HeadSha: passHead, Error: ptr("provider 500"), SourceExecutionId: ptr(writerExecID),
		}, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "republish_draft", nil, contract.PublishingHostRecord{
			HeadSha: strings.Repeat("8", 40), SourceExecutionId: ptr(writerExecID),
			Result: jsonBytes(doc{"draftRebase": true}),
		}, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, "", "session_start")
		if err != nil || ref == nil || ref.FailCount != 3 {
			t.Fatalf("after failed review recording and draft rebase: ref=%+v err=%v; want refusal FailCount=3", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Now record that Fleet USED that Pass for a completed record_code_review (no error).
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "record_code_review", nil, contract.PublishingHostRecord{
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet", Number: 1857,
			HeadSha: passHead, SourceExecutionId: ptr(writerExecID),
		}, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}

	// Add 1 Fail after the used Pass => count is 1 (< 2), so next review is ADMITTED!
	afterPass := time.Now().UTC().Add(1 * time.Second)
	seedReviewRound(t, e, taskID, writerSessionID, writerExecID, strings.Repeat("5", 40), reviewFail, "Post-pass fail 1", afterPass, true)

	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, "", "session_start")
		if err != nil || ref != nil {
			t.Fatalf("after used Pass + 1 Fail: ref=%+v err=%v; want admitted", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2nd Fail after the used Pass => refused again.
	seedReviewRound(t, e, taskID, writerSessionID, writerExecID, strings.Repeat("6", 40), reviewFail, "Post-pass fail 2", afterPass.Add(time.Minute), true)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExecID, writerSessionID, "", "session_start")
		if err != nil || ref == nil || ref.FailCount != 2 {
			t.Fatalf("after used Pass + 2 Fails: ref=%+v err=%v; want refusal FailCount=2", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		return audit(q, "publishing:taskqorg/fleet", "republish_draft", nil, contract.PublishingHostRecord{
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet", Number: 1857,
			HeadSha: passHead, IsDraft: true, SourceExecutionId: ptr(writerExecID),
			Result: jsonBytes(doc{"artifactId": passArt}),
		}, auditExtra{ProjectID: ptr("fleet")})
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		receipts, err := q.db().TaskLastUsedPassReceipts(q.ctx(), taskID)
		if err == nil && len(receipts) != 2 {
			t.Fatalf("expected one recorded review and one reviewed rebase, got %d used Pass receipts", len(receipts))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func seedLegacyConvergenceQuestion(t *testing.T, e *testCoordEnv, taskID, writerSessionID, savedPassArtifact string) {
	t.Helper()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", "", writerSessionID, "", "legacy fixture")
		if err != nil || ref == nil {
			t.Fatalf("legacy fixture requires 3 Fail rounds: %+v %v", ref, err)
		}
		rc := replanChange(task, *ref)
		rc.LastPassedArtifactID = savedPassArtifact
		rc.Recommendation = reviewConvergenceNarrowScope
		for _, r := range ref.LastThree {
			rc.LastFailRounds = append(rc.LastFailRounds, reviewConvergenceReportSlot{ExecutionID: r.ExecutionID, ArtifactID: r.ArtifactID})
			if r.ArtifactID != "" {
				rc.LastReportArtifactIDs = append(rc.LastReportArtifactIDs, r.ArtifactID)
			}
		}
		_, err = askQuestionAs(q, questionAsk{
			Kind: "operator_decision", ProjectID: "fleet", TaskID: taskID, SessionID: &writerSessionID,
			Text: "Review not converging. Legacy question fixture.", Options: jsonBytes(reviewConvergenceOptions(rc)),
			AskedBy: ptr("fleet"), DirectToOwner: true, Data: jsonBytes(questionData{ReviewConvergence: &rc}),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewConvergenceAnswersEndToEnd(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	h := e.ownerHeaders()

	triggerQuestion := func(t *testing.T, withPass bool) (taskID, writerSessionID, qID, passHead string) {
		t.Helper()
		var writerExecID string
		taskID, writerSessionID, writerExecID = seedWriterTask(t, e, "Answer end-to-end", "Original task outcome text.")
		// Mark writer execution succeeded so continuation can start cleanly when testing 3 more rounds / publish passed head.
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id=$1`, writerExecID)
		base := time.Now().UTC().Add(-15 * time.Minute)
		var savedPassArtifact string
		if withPass {
			passHead = "abcdef1234567890abcdef1234567890abcdef12"
			_, savedPassArtifact = seedReviewRound(t, e, taskID, writerSessionID, writerExecID, passHead, reviewPass, "Clean pass", base, true)
		}
		for i := range 3 {
			seedReviewRound(t, e, taskID, writerSessionID, writerExecID,
				strings.Repeat(string(rune('a'+i)), 40), reviewFail, "Still failing", base.Add(time.Duration(i+1)*time.Minute), true)
		}
		seedLegacyConvergenceQuestion(t, e, taskID, writerSessionID, savedPassArtifact)
		code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
			"callerSessionId": writerSessionID, "callerExecutionId": writerExecID,
		}, h)
		if code != 409 {
			t.Fatalf("expected 409 refusal, got %d", code)
		}
		var options []string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT options FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&options); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(options, reviewConvergenceMoreRounds) || !slices.Contains(options, reviewConvergenceNarrowScope) {
			t.Fatalf("legacy options changed: %v", options)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qID); err != nil {
			t.Fatal(err)
		}
		return taskID, writerSessionID, qID, passHead
	}

	const operatorEmail = "operator@trial.test"
	const viewerEmail = "viewer@trial.test"
	projectGrant := []doc{{"kind": "project", "id": "fleet"}}
	setOperatorGrant := func(t *testing.T, grants []doc) {
		t.Helper()
		e.opInto(t, "people_set", doc{"people": []doc{
			{"email": testOwnerEmail, "owner": true, "roles": []string{"operator", "architect"}},
			{"email": operatorEmail, "roles": []string{"operator"}, "grants": grants},
			{"email": viewerEmail, "roles": []string{"viewer"}, "grants": projectGrant},
		}}, h, &contract.PeopleSetReply{})
	}
	setOperatorGrant(t, projectGrant)
	operatorHeaders, viewerHeaders := e.ownerHeaders(), e.ownerHeaders()
	operatorHeaders["X-Fleet-Person"] = operatorEmail
	viewerHeaders["X-Fleet-Person"] = viewerEmail

	// Narrow scope restarts the writer and attributes the decision to the authenticated actor.
	for _, tc := range []struct {
		name, actor string
		headers     map[string]string
	}{
		{"Owner", testOwnerEmail, h},
		{"ProjectOperator", operatorEmail, operatorHeaders},
		{"SiteAgents", siteAgentsTestActor, siteAgentsTestHeaders(t, e)},
	} {
		t.Run("NarrowScope/"+tc.name, func(t *testing.T) {
			_, oldSessionID, qID, _ := triggerQuestion(t, false)
			input := doc{"questionId": qID, "answer": reviewConvergenceNarrowScope}
			var reply contract.QuestionRow
			e.opInto(t, "question_answer", input, tc.headers, &reply)
			if deref(reply.AnsweredBy) != tc.actor || deref(reply.Answer) != reviewConvergenceNarrowScope {
				t.Fatalf("Narrow scope recorded answer %q by %q, want %q by %q", deref(reply.Answer), deref(reply.AnsweredBy), reviewConvergenceNarrowScope, tc.actor)
			}
			var raw []byte
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var qd questionData
			if err := json.Unmarshal(raw, &qd); err != nil || qd.ReviewConvergence == nil {
				t.Fatalf("decode question data: %v", err)
			}
			if qd.ReviewConvergence.AppliedAction != reviewConvergenceNarrowScope || qd.ReviewConvergence.RestartSessionID == "" || qd.ReviewConvergence.RestartSessionID == oldSessionID {
				t.Fatalf("unexpected NarrowScope state: %+v", qd.ReviewConvergence)
			}
		})
	}
	t.Run("ProjectOperatorOpenPR", func(t *testing.T) {
		const host = projectpublisher.Executor
		hostHeaders := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
		poll := func(t *testing.T) {
			t.Helper()
			code, reply := e.callJSON(t, "POST", "/api/hosts/poll?wait=1ms", doc{
				"hostId": host, "platform": "linux",
				"capabilities": []string{projectpublisher.Capability, string(contract.CapabilityPublishingClosePrV2)},
			}, hostHeaders)
			if code != 200 {
				t.Fatalf("publisher poll returned %d: %v", code, reply)
			}
		}
		poll(t)
		for _, tc := range []struct {
			name        string
			revokeGrant bool
		}{
			{"ClosesPRBeforeRestart", false},
			{"GrantRevokedBeforeHandout", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, oldSessionID, qID, _ := triggerQuestion(t, false)
				head := strings.Repeat("a", 40)
				branch := "fleet/" + oldSessionID
				lifecycleSQL(t, e, `UPDATE execution SET host_id=$1 WHERE session_id=$2`, host, oldSessionID)
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					ex, err := appBranchExecution(q, "fleet", branch)
					if err != nil {
						return err
					}
					return audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
						Provider: "github", Host: projectpublisher.Host, Repo: projectpublisher.Repo, Number: 42,
						Branch: branch, BaseBranch: ptr("main"), HeadSha: head,
						State: "OPEN", SourceExecutionId: &ex.ID,
					}, auditExtra{ProjectID: ptr("fleet")})
				}); err != nil {
					t.Fatal(err)
				}

				var reply contract.QuestionRow
				e.opInto(t, "question_answer", doc{"questionId": qID, "answer": reviewConvergenceNarrowScope}, operatorHeaders, &reply)
				if deref(reply.AnsweredBy) != operatorEmail {
					t.Fatalf("answer recorded by %q, want %q", deref(reply.AnsweredBy), operatorEmail)
				}
				readDecision := func() *reviewConvergenceData {
					t.Helper()
					var raw []byte
					if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
						t.Fatal(err)
					}
					data, ok := jsonAs[questionData](raw)
					if !ok || data.ReviewConvergence == nil {
						t.Fatal("expected review convergence decision data")
					}
					return data.ReviewConvergence
				}
				rc := readDecision()
				if !rc.ClosePending || rc.RestartSessionID != "" {
					t.Fatalf("expected close before restart, got %+v", rc)
				}

				if tc.revokeGrant {
					setOperatorGrant(t, []doc{})
					t.Cleanup(func() { setOperatorGrant(t, projectGrant) })
					poll(t)
					rc = readDecision()
					if rc.ClosePending || rc.RestartSessionID != "" || !strings.Contains(rc.CloseError, "Publishing close operator grant expired") {
						t.Fatalf("expected close refusal with no restart, got %+v", rc)
					}
					var by, status string
					var handedOut bool
					err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.answered_by, c.status, c.handed_out FROM question q, command c
						WHERE q.id=$1 AND c.kind='publishing' AND c.payload->'payload'->>'requestId'=$2`, qID, rc.CloseRequestID).
						Scan(&by, &status, &handedOut)
					if err != nil || by != operatorEmail || status != "stopped" || handedOut {
						t.Fatalf("revoked decision by %q, close status %q, handed out %t, error %v", by, status, handedOut, err)
					}
					return
				}

				poll(t)
				var cmdID, jobID string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, execution_id FROM command
					WHERE kind='publishing' AND handed_out AND payload->'payload'->>'requestId'=$1`, rc.CloseRequestID).Scan(&cmdID, &jobID); err != nil {
					t.Fatalf("expected publishing close command handed to host: %v", err)
				}
				hostRequest := &Request{app: e.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
				if err := e.app.store.Read(e.ctx, hostRequest, func(q *Request) error {
					grant, err := appPublishingScope(q, &contract.PublishingAppRequest{
						HostId: host, CommandId: cmdID, ExecutionId: jobID, Action: projectpublisher.ClosePR, ExpectedHeadSha: &head,
					})
					if err != nil {
						return err
					}
					if grant.op.Branch != branch || grant.op.Head != head || grant.op.Number != 42 {
						t.Fatalf("unexpected close target: %+v", grant.op)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				// Simulate the publisher’s receipts for its fenced close operation.
				for _, stage := range []string{"begin", "confirm", "finish"} {
					if _, err := publishingRetirementCheckpoint(hostRequest, &contract.PublishingRetirementRequest{
						HostId: host, CommandId: cmdID, ExecutionId: jobID, Checkpoint: stage,
						ProviderRepositoryId: ptr(int64(1)), ClosedAt: ptr(time.Now().UTC().Format(time.RFC3339Nano)), ClosedBy: ptr("invented-publisher"),
					}, true); err != nil {
						t.Fatalf("retirement checkpoint %s: %v", stage, err)
					}
				}
				rc = readDecision()
				if rc.ClosePending || rc.RestartSessionID == "" || rc.RestartSessionID == oldSessionID {
					t.Fatalf("expected fresh writer after close, got %+v", rc)
				}
			})
		}
	})
	t.Run("ViewerRefused", func(t *testing.T) {
		_, _, qID, _ := triggerQuestion(t, false)
		if code, body := e.callJSON(t, "POST", "/api/ops/question_answer", doc{
			"questionId": qID, "answer": reviewConvergenceNarrowScope,
		}, viewerHeaders); code != 403 {
			t.Fatalf("viewer answer returned %d %v, want 403", code, body)
		}
		var state, by string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, COALESCE(answered_by, '') FROM question WHERE id=$1`, qID).Scan(&state, &by); err != nil || state != "open" || by != "" {
			t.Fatalf("refused answer left the question %q by %q, want open and unanswered, error %v", state, by, err)
		}
	})

	// 2. 2 more rounds: grants 2 more rounds; if those fail too, recommendation applies with NO second question.
	// The label of questions asked before the limit change ("3 more rounds") grants the same rounds.
	t.Run("MoreRoundsThenAutoRecommendation", func(t *testing.T) {
		taskID, writerSessionID, qID, _ := triggerQuestion(t, false)
		e.opInto(t, "question_answer", doc{"questionId": qID, "answer": reviewConvergenceLegacyMoreRounds}, h, &doc{})
		var recorded string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(answer, '') FROM question WHERE id=$1`, qID).Scan(&recorded); err != nil ||
			recorded != reviewConvergenceMoreRounds {
			t.Fatalf("legacy more-rounds answer recorded %q err=%v; want %q", recorded, err, reviewConvergenceMoreRounds)
		}

		// Verify 1 more Fail is admitted.
		afterAns := time.Now().UTC().Add(2 * time.Second)
		extra1, _ := seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat("d", 40), reviewFail, "Extra fail 1", afterAns, true)
		seedReviewText(t, e, extra1, "## Verdict\nFail: defect\nF1 [brief-design] docs/contracts/task-lifecycle.md#delivery-and-proof-states: Repeated design concern.")
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			ref, err := reviewConvergenceCheck(q, taskID, "fleet", "", writerSessionID, "", "session_start")
			if err != nil || ref != nil {
				t.Fatalf("after 2-more-rounds + 1 Fail: ref=%+v err=%v; want admitted", ref, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// 2nd extra Fail => next reviewer start is refused AND applies recommendation without a 2nd question.
		extra2, _ := seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat("e", 40), reviewFail, "Extra fail 2", afterAns.Add(time.Minute), true)
		seedReviewText(t, e, extra2, "## Verdict\nFail: defect\nF1 [brief-design] docs/contracts/task-lifecycle.md#delivery-and-proof-states: Repeated design concern.")
		code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h)
		if code != 409 {
			t.Fatalf("expected 409 after 2 extra Fails, got %d", code)
		}
		var qCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qCount); err != nil || qCount != 1 {
			t.Fatalf("question count=%d err=%v; want 1 (no second question)", qCount, err)
		}
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var qd questionData
		if err := json.Unmarshal(raw, &qd); err != nil || qd.ReviewConvergence == nil ||
			!qd.ReviewConvergence.RecommendationApplied || qd.ReviewConvergence.RestartSessionID == "" {
			t.Fatalf("expected recommendation applied with restart session, got %+v", qd.ReviewConvergence)
		}
	})

	// 3. Publish last passed head X: shown only when passed head exists, continues writer without overriding Pass gate.
	t.Run("PublishLastPassedHead", func(t *testing.T) {
		_, _, qID, passHead := triggerQuestion(t, true)
		opt := reviewConvergencePublishOption(passHead)
		e.opInto(t, "question_answer", doc{"questionId": qID, "answer": opt}, h, &doc{})
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var qd questionData
		if err := json.Unmarshal(raw, &qd); err != nil || qd.ReviewConvergence == nil || qd.ReviewConvergence.AppliedAction != opt {
			t.Fatalf("unexpected PublishLastPassedHead state: %+v", qd.ReviewConvergence)
		}
	})

	// 4. Cancel: cancels the task (and refuses if an open PR cannot be closed).
	t.Run("Cancel", func(t *testing.T) {
		taskID, _, qID, _ := triggerQuestion(t, false)
		e.opInto(t, "question_answer", doc{"questionId": qID, "answer": reviewConvergenceCancel}, h, &doc{})
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("task state after Cancel = %q (err=%v); want cancelled", state, err)
		}
	})

	// 5. Busy writer continuation and subject task:<id> refusal.
	t.Run("BusyWriterAndGuards", func(t *testing.T) {
		taskID, writerSessionID, qID, _ := triggerQuestion(t, false)
		// Simulate writer still stopping (running with stopRequested).
		busyExec := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by, data)
			VALUES ($1, 'agent_run', 'running', 'confirmed', 'fleet', $2, $3, $4, '{"stopRequested":true}'::jsonb)`,
			busyExec, taskID, writerSessionID, testOwnerEmail)

		// subject: task:<id> reviewer start must also be refused.
		if code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "subject": "task:" + taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h); code != 409 {
			t.Fatalf("subject=task:<id> reviewer start = %d; want 409", code)
		}

		// Answering 3 more rounds while writer is still stopping must queue the continuation message durably.
		e.opInto(t, "question_answer", doc{"questionId": qID, "answer": reviewConvergenceMoreRounds}, h, &doc{})
		var msgCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM queued_message WHERE session_id=$1`, writerSessionID).Scan(&msgCount); err != nil || msgCount < 1 {
			t.Fatalf("queued continuation message count=%d err=%v; want >=1", msgCount, err)
		}
	})
}

func TestReviewConvergenceRound3Fixes(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	h := e.ownerHeaders()
	now := time.Now().UTC()

	// 1. Report refresh matches only the 3 summarized Fail rounds and resolves subject-only sessions.
	t.Run("ReportRefreshScopedToSummarizedFailsAndSubjectOnly", func(t *testing.T) {
		taskID, writerSessionID, _ := seedWriterTask(t, e, "Refresh report links", "Outcome")
		_, _ = seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat("1", 40), reviewFail, "Finding 1", now.Add(-4*time.Minute), true)
		_, _ = seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat("2", 40), reviewFail, "Finding 2", now.Add(-3*time.Minute), true)
		// 3rd Fail is subject-only (no task_id on session/execution) and has no stored artifact yet.
		subjSess := newID()
		subjExec := newID()
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id, subject, directed_by, payload)
			VALUES ($1, 'fleet', $2, $3, '{"branch":false,"role":"reviewer"}'::jsonb)`,
			subjSess, "task:"+taskID, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, session_id, directed_by, ended_at, data)
			VALUES ($1, 'agent_run', 'succeeded', 'confirmed', 'fleet', $2, $3, $4, '{}'::jsonb)`,
			subjExec, subjSess, testOwnerEmail, now.Add(-2*time.Minute))
		lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id, status, review_head, verdict, verdict_summary)
			VALUES ($1, 'completed', $2, 'fail', 'Finding 3')`,
			subjExec, strings.Repeat("3", 40))

		// Trigger escalation.
		seedLegacyConvergenceQuestion(t, e, taskID, writerSessionID, "")
		code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h)
		if code != 409 {
			t.Fatalf("expected 409, got %d", code)
		}
		var qID string
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, data FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qID, &raw); err != nil {
			t.Fatal(err)
		}
		var qd questionData
		if err := json.Unmarshal(raw, &qd); err != nil || qd.ReviewConvergence == nil {
			t.Fatalf("decode question data: %v", err)
		}
		if len(qd.ReviewConvergence.LastFailRounds) != 3 || len(qd.ReviewConvergence.LastReportArtifactIDs) != 2 {
			t.Fatalf("initial slots=%+v artifacts=%v; want 3 slots, 2 artifacts", qd.ReviewConvergence.LastFailRounds, qd.ReviewConvergence.LastReportArtifactIDs)
		}

		// A late unrelated Pass report must NOT modify LastReportArtifactIDs.
		unrelatedArt := newID()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
			s := &agentSession{ID: subjSess, ProjectID: "fleet"}
			ex := &agentExecution{ID: newID(), SessionID: subjSess}
			return refreshReviewConvergenceReportLinks(wq, s, ex, unrelatedArt)
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &qd)
		if slices.Contains(qd.ReviewConvergence.LastReportArtifactIDs, unrelatedArt) {
			t.Fatalf("unrelated report evicted/polluted LastReportArtifactIDs: %v", qd.ReviewConvergence.LastReportArtifactIDs)
		}

		// Delivering the 3rd Fail's artifact via subject-only session MUST fill slot 3 in order.
		thirdArt := newID()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
			s := &agentSession{ID: subjSess, ProjectID: "fleet"}
			ex := &agentExecution{ID: subjExec, SessionID: subjSess}
			return refreshReviewConvergenceReportLinks(wq, s, ex, thirdArt)
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &qd)
		if len(qd.ReviewConvergence.LastReportArtifactIDs) != 3 || qd.ReviewConvergence.LastReportArtifactIDs[2] != thirdArt {
			t.Fatalf("after subject-only refresh LastReportArtifactIDs=%v; want slot 3 = %s", qd.ReviewConvergence.LastReportArtifactIDs, thirdArt)
		}
	})

	// 2. Pass without parsed head_sha does not offer Publish option even when session.reviewHead is set.
	t.Run("PassWithoutParsedHeadOmitsPublishOption", func(t *testing.T) {
		taskID, writerSessionID, _ := seedWriterTask(t, e, "Pass without parsed head", "Outcome")
		passSess := newID()
		passExec := newID()
		passArt := newID()
		head := strings.Repeat("a", 40)
		lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload)
			VALUES ($1, 'fleet', $2, $3, jsonb_build_object('branch', false, 'role', 'reviewer', 'reviewHead', $4::text))`,
			passSess, taskID, testOwnerEmail, head)
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, task_id, session_id, directed_by, ended_at, data)
			VALUES ($1, 'agent_run', 'succeeded', 'confirmed', 'fleet', $2, $3, $4, $5, '{}'::jsonb)`,
			passExec, taskID, passSess, testOwnerEmail, now.Add(-5*time.Minute))
		lifecycleSQL(t, e, `INSERT INTO artifact(id, project_id, scope, content_hash, size, media_type, name, execution_id, task_id, required, role, state)
			VALUES ($1, 'fleet', 'prod', $2, 120, 'text/markdown; charset=utf-8', 'review-reply.md', $3, $4, false, 'original', 'stored')`,
			passArt, sha256hex([]byte(passArt)), passExec, taskID)
		lifecycleSQL(t, e, `INSERT INTO review_result_work(execution_id, status, artifact_id, delivered_at, review_head, verdict, verdict_summary)
			VALUES ($1, 'completed', $2, $3, '', 'pass', 'Pass without head_sha')`,
			passExec, passArt, now.Add(-5*time.Minute))

		for i := 1; i <= 3; i++ {
			seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat(fmt.Sprintf("%d", i), 40), reviewFail, fmt.Sprintf("Fail %d", i), now.Add(time.Duration(i-4)*time.Minute), true)
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			ref, err := reviewConvergenceCheck(q, taskID, "fleet", "", writerSessionID, "", "session_start")
			if err != nil || ref == nil {
				t.Fatalf("expected refusal, got ref=%+v err=%v", ref, err)
			}
			if ref.LastPassedHead != "" {
				t.Fatalf("Pass without parsed head_sha must not set LastPassedHead, got %q", ref.LastPassedHead)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 3. Delayed record_code_review receipt uses result.observedAt rather than audit arrival time.
	t.Run("DelayedReceiptUsesObservedAt", func(t *testing.T) {
		taskID, writerSessionID, writerExec := seedWriterTask(t, e, "Delayed receipt observedAt", "Outcome")
		// Audit row arrived at now+10m, but observedAt was now-10m.
		observedAt := now.Add(-10 * time.Minute).Format(time.RFC3339Nano)
		val := jsonBytes(doc{
			"headSha":           strings.Repeat("9", 40),
			"sourceExecutionId": writerExec,
			"result":            doc{"observedAt": observedAt},
		})
		lifecycleSQL(t, e, `INSERT INTO audit_log(id, actor, target, field, at, value)
			VALUES ($1, 'host:test', 'publishing:taskqorg/fleet', 'record_code_review', $2, $3::jsonb)`,
			newID(), now.Add(10*time.Minute), string(val))

		// 3 Fails happened at -5m, -4m, -3m (after observedAt, before audit arrival).
		for i := 1; i <= 3; i++ {
			seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat(fmt.Sprintf("%d", i), 40), reviewFail, fmt.Sprintf("Fail %d", i), now.Add(time.Duration(i-6)*time.Minute), true)
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExec, writerSessionID, "", "session_start")
			if err != nil || ref == nil || ref.FailCount != 3 {
				t.Fatalf("expected 3 Fails after observedAt, got ref=%+v err=%v", ref, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Malformed observedAt (even with valid date prefix) must not break admission and falls back to audit_at.
		badVal := jsonBytes(doc{
			"headSha":           strings.Repeat("8", 40),
			"sourceExecutionId": writerExec,
			"result":            doc{"observedAt": "2026-99-99Tnot-a-timestamp"},
		})
		lifecycleSQL(t, e, `INSERT INTO audit_log(id, actor, target, field, at, value)
			VALUES ($1, 'host:test', 'publishing:taskqorg/fleet', 'record_code_review', $2, $3::jsonb)`,
			newID(), now.Add(-12*time.Minute), string(badVal))
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			ref, err := reviewConvergenceCheck(q, taskID, "fleet", writerExec, writerSessionID, "", "session_start")
			if err != nil || ref == nil || ref.FailCount != 3 {
				t.Fatalf("malformed observedAt should fall back to audit_at without error, got ref=%+v err=%v", ref, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 4. Already-closed and pre-begin failed ClosePR host receipts complete/fail ClosePending.
	t.Run("ClosePRHostReceiptClearsClosePending", func(t *testing.T) {
		taskID, writerSessionID, _ := seedWriterTask(t, e, "Already closed PR receipt", "Outcome")
		for i := 1; i <= 3; i++ {
			seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat(fmt.Sprintf("%d", i), 40), reviewFail, fmt.Sprintf("Fail %d", i), now.Add(time.Duration(i-4)*time.Minute), true)
		}
		seedLegacyConvergenceQuestion(t, e, taskID, writerSessionID, "")
		code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h)
		if code != 409 {
			t.Fatalf("expected 409, got %d", code)
		}
		var qID string
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, data FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qID, &raw); err != nil {
			t.Fatal(err)
		}
		var qd questionData
		_ = json.Unmarshal(raw, &qd)
		reqID := reviewConvergenceClosePrefix + qID + ":keep-branch"
		qd.ReviewConvergence.ClosePending = true
		qd.ReviewConvergence.CloseRequestID = reqID
		qd.ReviewConvergence.AppliedAction = reviewConvergenceCancel
		lifecycleSQL(t, e, `UPDATE question SET data=$1::jsonb WHERE id=$2`, string(jsonBytes(qd)), qID)

		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
			return completeReviewConvergenceAfterPRCloseByRequest(wq, reqID, now.Format(time.RFC3339))
		}); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("expected task cancelled after already-closed receipt, got state=%q err=%v", state, err)
		}

		// Pre-begin failure records CloseError and clears ClosePending.
		qd.ReviewConvergence.ClosePending = true
		qd.ReviewConvergence.CloseError = ""
		lifecycleSQL(t, e, `UPDATE question SET data=$1::jsonb WHERE id=$2`, string(jsonBytes(qd)), qID)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(wq *Request) error {
			return failReviewConvergencePRCloseByRequest(wq, reqID, "preflight failed")
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var qdAfter questionData
		_ = json.Unmarshal(raw, &qdAfter)
		if qdAfter.ReviewConvergence.ClosePending || qdAfter.ReviewConvergence.CloseError != "preflight failed" {
			t.Fatalf("expected ClosePending=false CloseError='preflight failed', got %+v", qdAfter.ReviewConvergence)
		}
	})

	// 5. Answering 3 more rounds persists AuthorizedActorEmail even when answered_by is execution:<id>.
	t.Run("OwnerDirectedAgentAnswerPreservesOwnerAuthority", func(t *testing.T) {
		taskID, writerSessionID, _ := seedWriterTask(t, e, "Owner directed agent answer", "Outcome")
		for i := 1; i <= 3; i++ {
			seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat(fmt.Sprintf("%d", i), 40), reviewFail, fmt.Sprintf("Fail %d", i), now.Add(time.Duration(i-4)*time.Minute), true)
		}
		seedLegacyConvergenceQuestion(t, e, taskID, writerSessionID, "")
		code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h)
		if code != 409 {
			t.Fatalf("expected 409, got %d", code)
		}
		var qID string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qID); err != nil {
			t.Fatal(err)
		}
		e.opInto(t, "question_answer", doc{"questionId": qID, "answer": reviewConvergenceMoreRounds}, h, &doc{})
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var qd questionData
		_ = json.Unmarshal(raw, &qd)
		if qd.ReviewConvergence.AuthorizedActorEmail != testOwnerEmail {
			t.Fatalf("AuthorizedActorEmail = %q; want %q", qd.ReviewConvergence.AuthorizedActorEmail, testOwnerEmail)
		}
		// Simulate answered_by recorded as execution:<id> and verify auto-Narrow-scope still succeeds.
		lifecycleSQL(t, e, `UPDATE question SET answered_by='execution:fake-exec' WHERE id=$1`, qID)
		afterAns := time.Now().UTC().Add(2 * time.Second)
		for i := 1; i <= 3; i++ {
			seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat(fmt.Sprintf("%x", 9+i), 40), reviewFail, fmt.Sprintf("Extra %d", i), afterAns.Add(time.Duration(i)*time.Minute), true)
		}
		code, _ = e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h)
		if code != 409 {
			t.Fatalf("expected 409 after 2 extra Fails, got %d", code)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &qd)
		if !qd.ReviewConvergence.RecommendationApplied || qd.ReviewConvergence.RestartSessionID == "" {
			t.Fatalf("expected RecommendationApplied with RestartSessionID, got %+v", qd.ReviewConvergence)
		}
	})

	// 6. publishingRecordRoute requires a verified ClosePR command and preserves ClosePending while forge_retirement is retryable.
	t.Run("ClosePRReceiptCommandBindingAndRetryableState", func(t *testing.T) {
		taskID, writerSessionID, _ := seedWriterTask(t, e, "ClosePR command binding", "Outcome")
		for i := 1; i <= 3; i++ {
			seedReviewRound(t, e, taskID, writerSessionID, "", strings.Repeat(fmt.Sprintf("%d", i), 40), reviewFail, fmt.Sprintf("Fail %d", i), now.Add(time.Duration(i-4)*time.Minute), true)
		}
		seedLegacyConvergenceQuestion(t, e, taskID, writerSessionID, "")
		code, _ := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false, "requestId": newID(),
		}, h)
		if code != 409 {
			t.Fatalf("expected 409, got %d", code)
		}
		var qID string
		var raw []byte
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, data FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&qID, &raw); err != nil {
			t.Fatal(err)
		}
		var qd questionData
		_ = json.Unmarshal(raw, &qd)
		reqID := reviewConvergenceClosePrefix + qID + ":keep-branch"
		head := strings.Repeat("a", 40)
		branch := "fleet/" + writerSessionID
		qd.ReviewConvergence.ClosePending = true
		qd.ReviewConvergence.CloseRequestID = reqID
		qd.ReviewConvergence.AppliedAction = reviewConvergenceCancel
		lifecycleSQL(t, e, `UPDATE question SET data=$1::jsonb WHERE id=$2`, string(jsonBytes(qd)), qID)

		// Register host and create a coordinator-issued ClosePR publishing command.
		hostID := "host-r4-close"
		lifecycleSQL(t, e, `INSERT INTO host(id, host_id, holder, state, payload, seq, updated_at)
			VALUES ($1, $1, $2, 'active', '{}'::jsonb, 1, now())`, hostID, testOwnerEmail)
		cmdExecID := newID()
		cmdID := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id, kind, state, observation, project_id, directed_by, host_id, data)
			VALUES ($1, 'host_job', 'running', 'confirmed', 'fleet', $2, $3, '{}'::jsonb)`, cmdExecID, testOwnerEmail, hostID)
		payload := jsonBytes(doc{"payload": contract.PublishingCommandPayload{
			Action:          "close_pr",
			ProjectId:       "fleet",
			Provider:        "github",
			Host:            "github.com",
			Repo:            "taskqorg/fleet",
			Branch:          ptr(branch),
			BaseBranch:      "main",
			Number:          ptr(int64(999)),
			ExpectedHeadSha: ptr(head),
			RequestId:       reqID,
			KeepBranch:      ptr(true),
		}})
		lifecycleSQL(t, e, `INSERT INTO command(id, host_id, project_id, execution_id, kind, status, payload)
			VALUES ($1, $2, 'fleet', $3, 'publishing', 'started', $4::jsonb)`, cmdID, hostID, cmdExecID, string(payload))

		hostReq := &Request{app: e.app, host: &authHost{HostID: hostID, Holder: testOwnerEmail}}
		hostReq.r = nil

		// 6a. Receipt WITHOUT a matching publishing command must NOT clear ClosePending or cancel the task.
		unverifiedRec := &contract.PublishingHostRecord{
			HostId: hostID, Action: ptr("close_pr"), ProjectId: ptr("fleet"),
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet",
			Kind: "pull_request", Number: 999, Branch: branch, HeadSha: head, State: "CLOSED",
			RequestId: ptr(reqID),
		}
		if _, err := publishingRecordRoute(hostReq, unverifiedRec); err != nil {
			t.Fatalf("unverified receipt error: %v", err)
		}
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID).Scan(&state); err != nil || state == "cancelled" {
			t.Fatalf("unverified close receipt must not cancel task; state=%q err=%v", state, err)
		}

		// 6b. Verified failed receipt while forge_retirement is in retryable 'closed' state MUST preserve ClosePending.
		retID := retirementID("fleet", reqID)
		lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id, provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, command_id, keep_branch, state, closed_at, closed_by)
			VALUES ($1, 'fleet', $2, 'github', 'github.com', 'taskqorg/fleet', 'main', 123, 999, $3, 'main', 'fleet/', $4, $5, $6, true, 'closed', $7, 'taskqorg-fleet-publisher[bot]')`,
			retID, reqID, branch, head, testOwnerEmail, cmdID, now.Format(time.RFC3339))
		failedRec := &contract.PublishingHostRecord{
			HostId: hostID, CommandId: ptr(cmdID), ExecutionId: ptr(cmdExecID),
			Action: ptr("close_pr"), ProjectId: ptr("fleet"),
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet",
			Kind: "pull_request", Number: 999, Branch: branch, HeadSha: head, State: "OPEN",
			RequestId: ptr(reqID), Error: ptr("transient branch delete failure"),
		}
		if _, err := publishingRecordRoute(hostReq, failedRec); err != nil {
			t.Fatalf("verified failed receipt error: %v", err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var qdMid questionData
		_ = json.Unmarshal(raw, &qdMid)
		if !qdMid.ReviewConvergence.ClosePending {
			t.Fatalf("ClosePending must stay true while forge_retirement is in retryable 'closed' state")
		}

		// 6c. Verified completed receipt MUST clear ClosePending and cancel the task.
		completedRec := &contract.PublishingHostRecord{
			HostId: hostID, CommandId: ptr(cmdID), ExecutionId: ptr(cmdExecID),
			Action: ptr("close_pr"), ProjectId: ptr("fleet"),
			Provider: "github", Host: "github.com", Repo: "taskqorg/fleet",
			Kind: "pull_request", Number: 999, Branch: branch, HeadSha: head, State: "CLOSED",
			RequestId: ptr(reqID),
			Result:    jsonBytes(doc{"observedAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)}),
		}
		beforeReceipt := time.Now().UTC().Truncate(time.Second)
		if _, err := publishingRecordRoute(hostReq, completedRec); err != nil {
			t.Fatalf("verified completed receipt error: %v", err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID).Scan(&state); err != nil || state != "cancelled" {
			t.Fatalf("verified completed close receipt must cancel task; state=%q err=%v", state, err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data FROM question WHERE id=$1`, qID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var completed questionData
		if err := json.Unmarshal(raw, &completed); err != nil || completed.ReviewConvergence == nil {
			t.Fatalf("decode completed close question: %v", err)
		}
		closedAt, err := time.Parse(time.RFC3339, completed.ReviewConvergence.ClosedAt)
		if err != nil || closedAt.Before(beforeReceipt) || closedAt.After(time.Now().UTC()) {
			t.Fatalf("future host close time was not clamped to receipt arrival: %q (%v)", completed.ReviewConvergence.ClosedAt, err)
		}
	})
}

// A task-bound writer starting a reviewed rebase need not name its own task: it binds from the
// execution, and the convergence resolver then uses it even when a subject names another task.
func TestReviewRecoveryBindsWriterTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, writerSessionID, writerExecID := seedWriterTask(t, e, "Recovery bind", "Bind task from writer execution.")
	otherTask, _, _ := seedWriterTask(t, e, "Other", "Other task.")
	req := &contract.SessionStartRequest{
		CallerExecutionId: ptr(writerExecID),
		ReviewRecovery:    &contract.ReviewRecoveryRequest{Number: 1},
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		q.agent = "execution:" + writerExecID
		got := reviewRecoveryTask(q, req, "fleet", "")
		if got != taskID {
			t.Fatalf("writer: task=%q want %q", got, taskID)
		}
		conv, wExec, wSess := resolveSessionStartReviewTask(q, got, "task:"+otherTask, "fleet", writerExecID, writerSessionID)
		if conv != taskID || wExec != writerExecID || wSess != writerSessionID {
			t.Fatalf("resolver: %q %q %q", conv, wExec, wSess)
		}
		q.agent = "execution:other"
		if got := reviewRecoveryTask(q, req, "fleet", ""); got != "" {
			t.Fatalf("non-writer bound task %q", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
