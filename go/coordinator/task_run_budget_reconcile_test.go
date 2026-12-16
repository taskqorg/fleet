package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"fleet/contract"
)

// The stop follows the live count (state table in docs/contracts/task-lifecycle.md#run-budget): the reconciler
// opens it at the budget with one audit per count, a task-bound pipeline agent step counts once and is gated, a
// rejected native launch does not flap it, a Problem the owner closed stays closed until the count rises, and a
// raised or disabled budget or a finished task clears it.
func TestTaskRunBudgetReconcilesLiveCountAndPipelineSteps(t *testing.T) {
	e := openTestCoordinator(t, false)
	const pid = "budget-rec-proj"
	var proj projectWriteResult
	bundle := func(budget int) string {
		return fmt.Sprintf(`{"settings":{"id":"budget-rec-proj","name":"Budget Rec","contextFiles":["rules.md"],
			"roles":{"worker":"coding-worker","reviewer":"claude-reviewer","pm":"pm"},"taskRunBudget":%d},
			"contextFiles":[{"path":"rules.md","text":"Invented fixture."}]}`, budget)
	}
	e.opInto(t, "project_create", json.RawMessage(`{"requestId":"budget-rec-proj-create","id":"budget-rec-proj","content":`+bundle(2)+`}`), e.ownerHeaders(), &proj)
	setBudget := func(budget int) {
		t.Helper()
		var next projectWriteResult
		e.opInto(t, "project_update", json.RawMessage(fmt.Sprintf(`{"projectId":%q,"requestId":"budget-rec-%d-%d","baseRevision":%d,"content":%s}`,
			pid, budget, proj.Revision, proj.Revision, bundle(budget))), e.ownerHeaders(), &next)
		proj = next
	}
	newTask := func(key string) string {
		var created struct {
			ID string `json:"id"`
		}
		e.opInto(t, "task_create", doc{"requestId": "budget-rec-" + key, "projectId": pid, "title": "Rec " + key, "expectedOutcome": "Verify the reconciler."}, e.ownerHeaders(), &created)
		return created.ID
	}
	taskID := newTask("task")

	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	problems := func(id string) int {
		return count(`SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(id))
	}
	audits := func(id string) int {
		return count(`SELECT count(*) FROM audit_log WHERE target=$1 AND field='run-budget'`, "task:"+id)
	}
	reconcile := func() {
		t.Helper()
		if err := auditTaskRunBudgets(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	}
	run := func(id, task string) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ($1,'agent_run','succeeded',$2,$3,'{}')`, id, pid, task)
	}
	want := func(step, task string, p, a int) {
		t.Helper()
		if gp, ga := problems(task), audits(task); gp != p || ga != a {
			t.Fatalf("%s: problems=%d audits=%d, want %d and %d", step, gp, ga, p, a)
		}
	}

	// One writer run and one agent step of a nested pipeline run bound to the task (the shape agents start):
	// two runs, counted once each.
	run("rec-writer", taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,parent_execution_id,data) VALUES
		('rec-pipeline','pipeline_run','running',$1,$2,'rec-writer','{}')`, pid, taskID)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES
		('rec-step','agent_run','succeeded',$1,NULL,'{"pipelineRunId":"rec-pipeline"}')`, pid)
	reconcile()
	want("at budget", taskID, 1, 1)
	reconcile()
	want("same count again", taskID, 1, 1)
	var kinds string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT data->'kinds' FROM problem WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID)).Scan(&kinds); err != nil || !strings.Contains(kinds, `"step"`) {
		t.Fatalf("problem kinds = %s (err=%v), want a step group", kinds, err)
	}

	// A pipeline agent step of the task is refused at the budget.
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := taskRunBudgetCheck(q, &agentSession{PipelineRunID: "rec-pipeline", ProjectID: pid}, "", false)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "run budget reached (2 runs)") {
		t.Fatalf("pipeline step admission = %v, want run budget reached (2 runs)", err)
	}

	// A rejected native launch leaves the count, but the stop is kept until its replacement exists.
	lifecycleSQL(t, e, `UPDATE execution SET data = data || '{"nativeLaunchRejected":true}' WHERE id='rec-step'`)
	reconcile()
	want("rejected launch", taskID, 1, 1)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES
		('rec-replacement','agent_run','succeeded',$1,$2,'{"nativeResumeOf":"rec-step"}')`, pid, taskID)
	reconcile()
	want("replacement at the same count", taskID, 1, 1)

	// Once the replacement exists the rejected launch no longer holds the stop: a lowered count closes it.
	lifecycleSQL(t, e, `UPDATE execution SET data = data || '{"hostFaultOf":"rec-writer"}' WHERE id='rec-replacement'`)
	reconcile()
	want("count dropped after replacement", taskID, 0, 1)
	lifecycleSQL(t, e, `UPDATE execution SET data = data - 'hostFaultOf' WHERE id='rec-replacement'`)
	reconcile()
	want("back at budget after a clear", taskID, 1, 2)

	// The owner closes the Problem by hand: the same count does not reopen it, a higher count does.
	lifecycleSQL(t, e, `UPDATE problem SET state='closed', closed_at=now() WHERE cause=$1 AND state='open'`, taskRunBudgetCause(taskID))
	reconcile()
	want("closed by hand", taskID, 0, 2)
	run("rec-third", taskID)
	reconcile()
	want("count rose", taskID, 1, 3)

	// A raised budget clears the stop; lowering it again stops the task again with a new audit.
	setBudget(10)
	reconcile()
	want("raised budget", taskID, 0, 3)
	setBudget(2)
	reconcile()
	want("lowered budget", taskID, 1, 4)

	// A disabled budget clears the stop.
	setBudget(0)
	reconcile()
	want("budget 0", taskID, 0, 4)
	setBudget(2)
	reconcile()
	want("budget back", taskID, 1, 5)

	// A finished task's stop is closed.
	lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id=$1`, taskID)
	reconcile()
	want("finished task", taskID, 0, 5)

	if !taskRunBudgetRefusal(fail(409, taskRunBudgetMessage(2))) || taskRunBudgetRefusal(fail(409, "Session busy")) {
		t.Fatal("taskRunBudgetRefusal does not tell a budget refusal from another 409")
	}

	// Admission that reaches the budget, then the reconciler at the same count: exactly one audit.
	admitted := newTask("admitted")
	run("adm-first", admitted)
	err = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		pending, err := taskRunBudgetCheck(q, &agentSession{ProjectID: pid}, admitted, false)
		if err != nil || pending == nil {
			return fmt.Errorf("admission: pending=%v err=%v", pending, err)
		}
		if err := exec(q, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('adm-second','agent_run','running',$1,$2,'{}')`, pid, admitted); err != nil {
			return err
		}
		return recordTaskRunBudgetReached(q, pending, "adm-second")
	})
	if err != nil {
		t.Fatal(err)
	}
	want("admitted to budget", admitted, 1, 1)
	reconcile()
	want("reconciled after admission", admitted, 1, 1)

	// A pipeline agent step of the task at its budget is refused at start and ends with step:run-budget, its own
	// run-budget cause, not infra:start.
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,data) VALUES ('adm-pipeline','pipeline_run','running',$1,$2,'{}')`, pid, admitted)
	var startErr error
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		run := &runRecord{ID: "adm-pipeline", ProjectID: ptr(pid), TaskID: admitted, RequestedBy: pipelineRequester{Email: testOwnerEmail}}
		step := &pipelineDefStep{ID: "work", Kind: "agent", Profile: claudeReviewProfile}
		_, startErr = startAgentStep(q, run, step, "adm-pipeline:step:work", "Do the work", nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := stepStartProblem(startErr); got != "step:run-budget" {
		t.Fatalf("pipeline step start: err=%v problem=%q, want step:run-budget", startErr, got)
	}
	if c := contract.PlainCause("step:run-budget", ""); c.Cause != "run-budget" {
		t.Fatalf("step:run-budget cause = %q, want run-budget", c.Cause)
	}
}
