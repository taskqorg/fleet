package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// budgetReconcileFixture: a project with taskRunBudget and a queued task holding n unpriced agent_run rows.
func budgetReconcileFixture(t *testing.T, e *testCoordEnv, pid string, budget int, runs int) (taskID string, rev int64) {
	t.Helper()
	var proj projectWriteResult
	e.opInto(t, "project_create", doc{
		"requestId": pid + "-create", "id": pid,
		"content": doc{
			"settings": doc{"id": pid, "name": pid, "contextFiles": []string{"rules.md"},
				"roles": doc{"worker": "coding-worker"}, "taskRunBudget": budget},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented budget fixture."}},
		},
	}, e.ownerHeaders(), &proj)
	var created struct {
		ID string `json:"id"`
	}
	e.opInto(t, "task_create", doc{"requestId": pid + "-task", "projectId": pid, "title": "Budgeted", "expectedOutcome": "Reconcile."}, e.ownerHeaders(), &created)
	for i := 0; i < runs; i++ {
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`,
			pid+"-run-"+itoa(i), pid, created.ID)
	}
	return created.ID, int64(proj.Revision)
}

func setBudget(t *testing.T, e *testCoordEnv, pid string, rev int64, budget int, id string) int64 {
	t.Helper()
	var next projectWriteResult
	e.opInto(t, "project_update", doc{"projectId": pid, "requestId": id, "baseRevision": rev,
		"content": doc{
			"settings": doc{"id": pid, "name": pid, "contextFiles": []string{"rules.md"},
				"roles": doc{"worker": "coding-worker"}, "taskRunBudget": budget},
			"contextFiles": []doc{{"path": "rules.md", "text": "Invented budget fixture."}},
		}}, e.ownerHeaders(), &next)
	return int64(next.Revision)
}

func reconcileBudget(t *testing.T, e *testCoordEnv) {
	t.Helper()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, taskRunBudgetReconcile); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func budgetState(t *testing.T, e *testCoordEnv, taskID string) (wait string, open int) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(wait_reason,'') FROM task WHERE id=$1`, taskID).Scan(&wait); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return
}

func TestTaskRunBudgetReconcileSetsAndClears(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-rec"
	taskID, rev := budgetReconcileFixture(t, e, pid, 3, 5) // already over budget

	reconcileBudget(t, e)
	reconcileBudget(t, e) // idempotent
	if wait, open := budgetState(t, e, taskID); wait != "run budget reached (5 runs)" || open != 1 {
		t.Fatalf("over budget: wait=%q problems=%d, want stop and 1 problem", wait, open)
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget'`, "task:"+taskID).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("run-budget audits = %d err=%v, want 1", audits, err)
	}

	// Raising the budget above the count lifts the stop and closes the Problem.
	rev = setBudget(t, e, pid, rev, 6, pid+"-raise")
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "" || open != 0 {
		t.Fatalf("raised: wait=%q problems=%d, want none", wait, open)
	}

	// Lowering it stops again; 0 clears again.
	rev = setBudget(t, e, pid, rev, 2, pid+"-lower")
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "run budget reached (5 runs)" || open != 1 {
		t.Fatalf("lowered: wait=%q problems=%d", wait, open)
	}
	setBudget(t, e, pid, rev, 0, pid+"-off")
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "" || open != 0 {
		t.Fatalf("budget 0: wait=%q problems=%d, want none", wait, open)
	}
}

func TestTaskRunBudgetReconcileLeavesOtherWaitsAndUnderBudget(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-rec-keep"
	taskID, _ := budgetReconcileFixture(t, e, pid, 3, 2) // under budget
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "" || open != 0 {
		t.Fatalf("under budget: wait=%q problems=%d", wait, open)
	}
	// A settled start refusal is replaced by the stop; an unrelated wait reason is kept.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('budget-rec-keep-x','agent_run','succeeded',$1,$2,'{}')`, pid, taskID)
	lifecycleSQL(t, e, `UPDATE task SET wait_reason='worker start refused' WHERE id=$1`, taskID)
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "run budget reached (3 runs)" || open != 1 {
		t.Fatalf("refused start: wait=%q problems=%d", wait, open)
	}
	lifecycleSQL(t, e, `UPDATE task SET wait_reason='permission' WHERE id=$1`, taskID)
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "permission" || open != 1 {
		t.Fatalf("other wait: wait=%q problems=%d, want kept with the Problem", wait, open)
	}
}

func TestTaskRunBudgetAutostartRefusalKeepsStop(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-auto"
	taskID, _ := budgetReconcileFixture(t, e, pid, 1, 1)
	// Review-attributed run only: autostart still sees a startable task but admission is refused at the budget.
	lifecycleSQL(t, e, `UPDATE execution SET task_id=NULL, review_task_id=$1 WHERE project_id=$2`, taskID, pid)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return autoStartTask(q, taskID) }); err != nil {
		t.Fatal(err)
	}
	if wait, _ := budgetState(t, e, taskID); wait != "run budget reached (1 runs)" {
		t.Fatalf("wait=%q, want the run budget text, not worker start refused", wait)
	}
}

func TestTaskRunBudgetCountsAndGatesPipelineSteps(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-pipe"
	taskID, _ := budgetReconcileFixture(t, e, pid, 3, 1)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('budget-pipe-run','pipeline_run','running',$1,$2,$3)`,
		pid, taskID, `{"pipelineId":"p","taskId":"`+taskID+`"}`)
	// Two task-less agent steps of the task's run; one carries both a task id and the run id and counts once.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,data) VALUES
		('budget-pipe-s1','agent_run','succeeded',$1,'{"pipelineRunId":"budget-pipe-run"}'),
		('budget-pipe-s2','agent_run','succeeded',$1,'{"pipelineRunId":"budget-pipe-run"}')`, pid)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('budget-pipe-s3','agent_run','succeeded',$1,$2,'{"pipelineRunId":"budget-pipe-run"}')`, pid, taskID)
	// A Lab trial run of the same task is not the task's primary run.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,experiment_id,data) VALUES ('budget-pipe-other','agent_run','succeeded',$1,NULL,'{"pipelineRunId":"nope"}')`, pid)

	var n int64
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { n, err = q.db().TaskAgentRunCount(q.ctx(), taskID); return }); err != nil || n != 4 {
		t.Fatalf("count = %d err=%v, want 4 (1 run + 3 steps, none twice)", n, err)
	}
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := taskRunBudgetCheck(q, &agentSession{ProjectID: pid, PipelineRunID: "budget-pipe-run"}, "")
		return err
	})
	var he *HTTPError
	if !errors.As(err, &he) || he.Code != 409 || !strings.Contains(he.Msg, "run budget reached (4 runs)") {
		t.Fatalf("pipeline step gate = %v, want 409 run budget reached (4 runs)", err)
	}
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "run budget reached (4 runs)" || open != 1 {
		t.Fatalf("wait=%q problems=%d", wait, open)
	}
	var _ = json.RawMessage(nil)
}

func TestTaskRunBudgetDueIsReadOnlyAndTracksCount(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-due"
	taskID, rev := budgetReconcileFixture(t, e, pid, 3, 5)
	due := func() []string {
		var ids []string
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { ids, err = taskRunBudgetDue(q); return }); err != nil {
			t.Fatalf("due in a read-only transaction: %v", err)
		}
		return ids
	}
	if ids := due(); len(ids) != 1 || ids[0] != taskID {
		t.Fatalf("due = %v, want the over-budget task", ids)
	}
	reconcileBudget(t, e)
	if ids := due(); len(ids) != 0 {
		t.Fatalf("due after reconcile = %v, want none", ids)
	}
	// The count drops but stays over budget: stop and Problem follow it.
	lifecycleSQL(t, e, `UPDATE execution SET data = data || '{"nativeLaunchRejected":true}' WHERE id=$1`, pid+"-run-0")
	if ids := due(); len(ids) != 1 {
		t.Fatalf("due after count change = %v", ids)
	}
	reconcileBudget(t, e)
	wait, open := budgetState(t, e, taskID)
	var text string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if wait != "run budget reached (4 runs)" || open != 1 || !strings.Contains(text, "(4 runs)") {
		t.Fatalf("wait=%q problems=%d text=%q, want 4 runs everywhere", wait, open, text)
	}
	// The count drops to zero with the Problem open: it closes once the budget is lifted.
	lifecycleSQL(t, e, `UPDATE execution SET data = data || '{"nativeLaunchRejected":true}' WHERE project_id=$1`, pid)
	lifecycleSQL(t, e, `UPDATE task SET wait_reason=NULL WHERE id=$1`, taskID)
	setBudget(t, e, pid, rev, 0, pid+"-off")
	if ids := due(); len(ids) != 1 {
		t.Fatalf("due with zero runs and an open Problem = %v", ids)
	}
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "" || open != 0 {
		t.Fatalf("wait=%q problems=%d, want none", wait, open)
	}
}

func TestTaskRunBudgetSettlementKeepsStopAndOneAudit(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-settle"
	taskID, _ := budgetReconcileFixture(t, e, pid, 2, 2)
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='confirmed' WHERE project_id=$1 AND id=$2`, pid, pid+"-run-1")
	lifecycleSQL(t, e, `UPDATE task SET state='in_progress' WHERE id=$1`, taskID)
	reconcileBudget(t, e)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := settleTask(q, taskID, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if wait, open := budgetState(t, e, taskID); wait != "run budget reached (2 runs)" || open != 1 {
		t.Fatalf("after settlement wait=%q problems=%d, want the stop kept", wait, open)
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget'`, "task:"+taskID).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("run-budget audits = %d err=%v, want 1", audits, err)
	}
}

func TestTaskRunBudgetRefreshKeepsReachingRunAndTally(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-refresh"
	taskID, _ := budgetReconcileFixture(t, e, pid, 3, 5)
	reconcileBudget(t, e)
	lifecycleSQL(t, e, `UPDATE problem SET data = data || '{"executionId":"reaching-run"}' WHERE cause=$1`, taskRunBudgetCause(taskID))
	// Another wait reason owns the task, and the count drops but stays over budget: the Problem still follows it.
	lifecycleSQL(t, e, `UPDATE task SET wait_reason='permission' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `UPDATE execution SET data = data || '{"nativeLaunchRejected":true}' WHERE id=$1`, pid+"-run-0")
	reconcileBudget(t, e)
	var text, exec string
	var count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text, coalesce(data->>'executionId',''), count FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&text, &exec, &count); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "(4 runs)") || exec != "reaching-run" || count != 1 {
		t.Fatalf("text=%q executionId=%q tally=%d, want 4 runs, reaching-run kept, tally 1", text, exec, count)
	}
	if wait, _ := budgetState(t, e, taskID); wait != "permission" {
		t.Fatalf("wait=%q, want the other wait kept", wait)
	}
}

func TestTaskRunBudgetStopSurvivesFirstExecutionAndFailedRun(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-start"
	taskID, _ := budgetReconcileFixture(t, e, pid, 1, 1)
	lifecycleSQL(t, e, `UPDATE execution SET state='running' WHERE project_id=$1`, pid)
	reconcileBudget(t, e)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := taskTransition(q, taskID, "first_execution", "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var state string
	lifecycleRow := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID)
	if err := lifecycleRow.Scan(&state); err != nil || state != "in_progress" {
		t.Fatalf("state=%q err=%v, want in_progress", state, err)
	}
	if wait, _ := budgetState(t, e, taskID); wait != "run budget reached (1 runs)" {
		t.Fatalf("wait=%q after first_execution, want the stop kept", wait)
	}
	// The started run fails: settlement keeps the stop, and the reconciler adds no second audit.
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', observation='confirmed' WHERE project_id=$1`, pid)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := settleTask(q, taskID, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reconcileBudget(t, e)
	if wait, open := budgetState(t, e, taskID); wait != "run budget reached (1 runs)" || open != 1 {
		t.Fatalf("wait=%q problems=%d, want the stop and its Problem", wait, open)
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget'`, "task:"+taskID).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("run-budget audits = %d err=%v, want 1", audits, err)
	}
}
