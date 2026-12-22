package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

func admitReplanForDeadline(t *testing.T, e *testCoordEnv) (string, reviewReplan) {
	t.Helper()
	taskID, writer, executionID := seedWriterTask(t, e, "Narrow the delivery work",
		"Expected outcome:\nReturn a delivery receipt.\n\nAcceptance checks:\nRead task status.")
	now := time.Now().UTC()
	for i := range 2 {
		head := strings.Repeat("a", 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F1 [brief-design] docs/contracts/task-lifecycle.md#delivery-and-proof-states: The premise needs a design.\n")
	}
	status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	if got := replanDeadlineStep(t, e, taskID, time.Now().UTC()); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	return taskID, replanDeadlinePlan(t, e, taskID)
}

func replanDeadlineStep(t *testing.T, e *testCoordEnv, taskID string, now time.Time) string {
	t.Helper()
	var result string
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		var err error
		result, _, err = decideTaskAction(q, now, db.TaskWake{SourceID: taskID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return result
}

func replanDeadlinePlan(t *testing.T, e *testCoordEnv, taskID string) reviewReplan {
	t.Helper()
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, r, err := reviewReplanLoad(q, taskID)
		plan = r
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if plan.ExecutionID == "" {
		t.Fatalf("replan did not admit an execution: %+v", plan)
	}
	return plan
}

func (e *testCoordEnv) taskScope(t *testing.T, taskID string) string {
	t.Helper()
	var s string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(expected_outcome,'') FROM task WHERE id=$1`, taskID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}
