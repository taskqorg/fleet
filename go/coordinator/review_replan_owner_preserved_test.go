package main

import (
	"errors"
	"fleet/coordinator/db"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReplanDroppingOwnerDecisionStillAsks(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	const old = "Adopt, review and land PR #7 (branch outside/invented): the list shows details only to the owner.\n\n" +
		"Owner decision 2026-01-02: details are read only by the owner.\n\n" +
		"Expected outcome:\nPR landed and installed.\n\n" +
		"Rules: this PR was written outside Fleet. Do not rewrite it from scratch.\n\n" +
		"Out list: this long section only gives history and is dropped when the task is narrowed, it is not an outcome line."
	taskID, writer, executionID := seedWriterTask(t, e, "Land PR #7: details only to the owner", old)
	now := time.Now().UTC()
	for i := range reviewConvergenceFailLimit {
		head := strings.Repeat(strconv.Itoa(i+1), 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F"+strconv.Itoa(i+1)+" [code] docs/designs/invented.md#who-reads-details: A caller outside the audience reads the details.\n")
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders()); status != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	step := func() string {
		t.Helper()
		var result string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, _, err = decideTaskAction(q, time.Now().UTC(), db.TaskWake{SourceID: task.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := step(); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		_, plan, err = reviewReplanLoad(q, taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	next := strings.Replace(old, "Owner decision 2026-01-02: details are read only by the owner.\n\n", "", 1)
	request := &Request{app: e.app, agent: "execution:" + plan.ExecutionID}
	request.person = e.app.people.Load().person(testOwnerEmail)
	_, err := e.app.runOp(request, "task_update", jsonBytes(doc{"taskId": taskID, "expectedOutcome": next, "reviewReplan": doc{"summary": "Narrow the task"}}), nil)
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, plan.ExecutionID)
	if got := step(); got != "review replan awaits owner" {
		t.Fatalf("got %q", got)
	}
	var stored string
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.expected_outcome,(SELECT count(*) FROM question q WHERE q.task_id=t.id AND q.state='open' AND q.kind='operator_decision') FROM task t WHERE t.id=$1`, taskID).Scan(&stored, &n); err != nil {
		t.Fatal(err)
	}
	if stored != old || n != 1 {
		t.Fatalf("owner decision lost or not asked: same=%v open=%d", stored == old, n)
	}
}

func TestReplanMislabelledAnsweredDecisionCurrentBoundary(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	const old = "Adopt, review and land PR #7 (branch outside/invented): the list shows details only to the owner.\n\n" +
		"Owner decision 2026-01-02: details are read only by the owner.\n\n" +
		"Expected outcome:\nPR landed and installed.\n\n" +
		"Rules: this PR was written outside Fleet. Do not rewrite it from scratch.\n\n" +
		"Out list: this long section only gives history and is dropped when the task is narrowed, it is not an outcome line."
	taskID, writer, executionID := seedWriterTask(t, e, "Land PR #7: details only to the owner", old)
	now := time.Now().UTC()
	for i := range reviewConvergenceFailLimit {
		head := strings.Repeat(strconv.Itoa(i+1), 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F"+strconv.Itoa(i+1)+" [code] docs/designs/invented.md#who-reads-details: A caller outside the audience reads the details.\n")
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders()); status != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	step := func() string {
		t.Helper()
		var result string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, _, err = decideTaskAction(q, time.Now().UTC(), db.TaskWake{SourceID: task.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := step(); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		_, plan, err = reviewReplanLoad(q, taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	next := "Verify public access"
	request := &Request{app: e.app, agent: "execution:" + plan.ExecutionID}
	request.person = e.app.people.Load().person(testOwnerEmail)
	_, err := e.app.runOp(request, "task_update", jsonBytes(doc{"taskId": taskID, "liveCheck": next, "reviewReplan": doc{"summary": "Narrow the task", "ownerDecision": "answered-decision", "decision": "May external users see details?"}}), nil)
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, plan.ExecutionID)
	if got := step(); got != "review replan applied" {
		t.Fatalf("got %q", got)
	}
	var stored, liveCheck string
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.expected_outcome,coalesce(t.completion_requirements->>'liveCheck',''),(SELECT count(*) FROM question q WHERE q.task_id=t.id AND q.state='open' AND q.kind='operator_decision') FROM task t WHERE t.id=$1`, taskID).Scan(&stored, &liveCheck, &n); err != nil {
		t.Fatal(err)
	}
	if stored != old || liveCheck != next || n != 0 {
		t.Fatalf("owner decision lost or not asked: same=%v open=%d", stored == old, n)
	}
}

func TestReplanFalsePremiseCurrentBoundary(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	const old = "Adopt, review and land PR #7 (branch outside/invented): the list shows details only to the owner.\n\n" +
		"Owner decision 2026-01-02: details are read only by the owner.\n\n" +
		"Expected outcome:\nPR landed and installed.\n\n" +
		"Rules: this PR was written outside Fleet. Do not rewrite it from scratch.\n\n" +
		"Out list: this long section only gives history and is dropped when the task is narrowed, it is not an outcome line."
	taskID, writer, executionID := seedWriterTask(t, e, "Land PR #7: details only to the owner", old)
	now := time.Now().UTC()
	for i := range reviewConvergenceFailLimit {
		head := strings.Repeat(strconv.Itoa(i+1), 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F"+strconv.Itoa(i+1)+" [code] docs/designs/invented.md#who-reads-details: A caller outside the audience reads the details.\n")
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders()); status != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	step := func() string {
		t.Helper()
		var result string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, _, err = decideTaskAction(q, time.Now().UTC(), db.TaskWake{SourceID: task.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := step(); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		_, plan, err = reviewReplanLoad(q, taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	next := "Verify public access"
	request := &Request{app: e.app, agent: "execution:" + plan.ExecutionID}
	request.person = e.app.people.Load().person(testOwnerEmail)
	_, err := e.app.runOp(request, "task_update", jsonBytes(doc{"taskId": taskID, "liveCheck": next, "reviewReplan": doc{"summary": "Narrow the task", "ownerDecision": "false-premise", "decision": "Can this premise be met?"}}), nil)
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded',observation='confirmed',ended_at=now() WHERE id=$1`, plan.ExecutionID)
	if got := step(); got != "review replan applied" {
		t.Fatalf("got %q", got)
	}
	var stored, liveCheck string
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.expected_outcome,coalesce(t.completion_requirements->>'liveCheck',''),(SELECT count(*) FROM question q WHERE q.task_id=t.id AND q.state='open' AND q.kind='operator_decision') FROM task t WHERE t.id=$1`, taskID).Scan(&stored, &liveCheck, &n); err != nil {
		t.Fatal(err)
	}
	if stored != old || liveCheck != next || n != 0 {
		t.Fatalf("owner decision lost or not asked: same=%v open=%d", stored == old, n)
	}
}

// Revoking the writer director must prevent a fresh replan without changing owner text or opening a spurious owner decision.
func TestReplanRevokedDirectorDoesNotStart(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, writer, _ := seedWriterTask(t, e, "revoked", "Keep the existing authorization.")
	lifecycleSQL(t, e, `UPDATE person SET owner=false,roles=ARRAY['viewer'] WHERE email=$1`, testOwnerEmail)
	lifecycleSQL(t, e, `DELETE FROM person_grant WHERE email=$1`, testOwnerEmail)
	var got error
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		got = reviewReplanStart(q, task, db.Problem{ID: newID()}, &reviewReplan{Refusal: reviewConvergenceRefusal{WriterSessionID: writer}}, nil)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var refusal *HTTPError
	if !errors.As(got, &refusal) || refusal.Code != 403 {
		t.Fatalf("revoked director: %v", got)
	}
	var outcome string
	var sessions, questions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT expected_outcome,(SELECT count(*) FROM session WHERE task_id=$1),(SELECT count(*) FROM question WHERE task_id=$1 AND state='open') FROM task WHERE id=$1`, taskID).Scan(&outcome, &sessions, &questions); err != nil {
		t.Fatal(err)
	}
	if outcome != "Keep the existing authorization." || sessions != 1 || questions != 0 {
		t.Fatalf("revoked: outcome=%q sessions=%d questions=%d", outcome, sessions, questions)
	}
}
