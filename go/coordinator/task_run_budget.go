// Run budget per task (docs/designs/fleet-delivery-pipeline.md "Run budget per task"): a task whose agent runs reach
// the project's taskRunBudget admits no new run and hands the PM a proposal.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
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

// taskRunCount counts the task's agent runs once each: writer, reviewer, replan and recovery runs, priced or not.
func taskRunCount(q *Request, taskID string) (int, error) {
	var n int
	err := q.tx.QueryRow(q.ctx(),
		`SELECT count(*) FROM execution WHERE kind='agent_run' AND tombstoned_at IS NULL AND (task_id=$1 OR review_task_id=$1)`,
		taskID).Scan(&n)
	return n, err
}

// taskRunBudgetCheck refuses a new agent run of a task that is at its budget. The refusal is also recorded after the
// request rolls back: the task's wait reason and one proposal for the PM.
func taskRunBudgetCheck(q *Request, projectID, taskID string) error {
	if taskID == "" {
		return nil
	}
	budget := taskRunBudgetOf(q, projectID)
	if budget <= 0 {
		return nil
	}
	n, err := taskRunCount(q, taskID)
	if err != nil || n < budget {
		return err
	}
	app, baseCtx := q.app, context.WithoutCancel(q.ctx())
	afterRollback(q, func() { recordTaskRunBudget(baseCtx, app, projectID, taskID, n) })
	return fail(409, taskRunBudgetWait(n))
}

// recordTaskRunBudget stops the task visibly (wait reason, shown on the task and /live) and raises one proposal.
func recordTaskRunBudget(ctx context.Context, a *App, projectID, taskID string, n int) {
	if a == nil {
		return
	}
	_ = a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		reason := taskRunBudgetWait(n)
		if err := exec(q, `UPDATE task SET wait_reason=$2, updated_at=now() WHERE id=$1 AND state IN ('queued','in_progress','waiting') AND wait_reason IS DISTINCT FROM $2`, taskID, reason); err != nil {
			return err
		}
		return problemRaise(q, "task-run-budget", Problem{
			Cause: "task-run-budget:" + taskID, ProjectID: projectID, Rule: "task-run-budget", Severity: "normal",
			Text: fmt.Sprintf("Task %s %s. Propose one of two moves: narrow the task with the replan text, or ask the owner one question. Run counts and spend are in the task's execution list.", taskID, reason),
			Data: map[string]any{"taskId": taskID, "runs": n},
		})
	})
}
