// Run budget per task (docs/designs/fleet-delivery-pipeline.md "Run budget per task"): a task whose agent runs reach
// the project's taskRunBudget admits no new run and hands the PM a proposal.
package main

import (
	"encoding/json"
	"fmt"
	"strconv"

	"fleet/coordinator/db"
)

// defaultTaskRunBudget is the project setting taskRunBudget's default; 0 turns the budget off.
const defaultTaskRunBudget = 15

// taskRunBudgetWait is the wait reason of a task stopped by its run budget.
func taskRunBudgetWait(n int) string { return "run budget reached (" + strconv.Itoa(n) + " runs)" }

// taskRunBudgetOf reads the project's setting (a non-negative integer; absent: the default).
func taskRunBudgetOf(q *Request, projectID string) int {
	if projectID == "" {
		return defaultTaskRunBudget
	}
	st, err := projectSettingsByID(q, projectID)
	if err != nil {
		return defaultTaskRunBudget
	}
	var n int
	if raw, ok := st["taskRunBudget"]; ok && json.Unmarshal(raw, &n) == nil && n >= 0 {
		return n
	}
	return defaultTaskRunBudget
}

// taskRunBudgetCheck refuses a new agent run of a task that is at its budget. The task row lock orders concurrent
// admissions of one task, so two runs cannot both read the count below the budget.
func taskRunBudgetCheck(q *Request, projectID, taskID string) error {
	if taskID == "" {
		return nil
	}
	budget := taskRunBudgetOf(q, projectID)
	if budget <= 0 {
		return nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return nil // no such task row: nothing to budget
	}
	n, err := q.db().TaskRunBudgetCount(q.ctx(), taskID)
	if err != nil {
		return err
	}
	if int(n) >= budget {
		return fail(409, taskRunBudgetWait(int(n)))
	}
	return nil
}

// taskRunBudgetReached runs in the transaction that admitted a run: when it was the budget's last, the task shows the
// stop and the PM gets one proposal. The next admission is refused by taskRunBudgetCheck.
func taskRunBudgetReached(q *Request, projectID, taskID string) error {
	if taskID == "" {
		return nil
	}
	budget := taskRunBudgetOf(q, projectID)
	if budget <= 0 {
		return nil
	}
	n, err := q.db().TaskRunBudgetCount(q.ctx(), taskID)
	if err != nil || int(n) < budget {
		return err
	}
	reason := taskRunBudgetWait(int(n))
	if err := q.db().TaskRunBudgetStop(q.ctx(), db.TaskRunBudgetStopParams{ID: taskID, WaitReason: &reason}); err != nil {
		return err
	}
	return problemRaise(q, "task-run-budget", Problem{
		Cause: "task-run-budget:" + taskID, ProjectID: projectID, Rule: "task-run-budget", Severity: "normal",
		Text: fmt.Sprintf("Task %s: %s. Propose one of two moves: narrow the task with the replan text, or ask the owner one question. To admit more runs, raise the project's taskRunBudget.", taskID, reason),
		Data: runBudgetEvidence{TaskID: taskID, Runs: int(n), Budget: budget},
	})
}

// runBudgetEvidence is the Problem's evidence.
type runBudgetEvidence struct {
	TaskID string `json:"taskId"`
	Runs   int    `json:"runs"`
	Budget int    `json:"budget"`
}
