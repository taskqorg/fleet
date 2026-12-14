package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

const (
	defaultTaskRunBudget = 15
	maxTaskRunBudget     = int64(1<<53 - 1) // exact IEEE-754 / JSON safe integer bound preserved by openObject
	taskRunBudgetSource  = "task-run-budget"
)

func taskRunBudgetCause(taskID string) string {
	return "task-run-budget:" + taskID
}

func taskRunBudgetMessage(count int64) string {
	return fmt.Sprintf("run budget reached (%d runs)", count)
}

// parseTaskRunBudget parses taskRunBudget as a non-negative whole number in any valid JSON number form
// (including 2.0, 2e0, 1.5e1). 0 disables the budget.
func parseTaskRunBudget(raw json.RawMessage) (int64, bool) {
	if jsType(raw) != "number" {
		return 0, false
	}
	s := strings.TrimSpace(string(raw))
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() {
		return 0, false
	}
	n := r.Num()
	if n.Sign() < 0 || !n.IsInt64() {
		return 0, false
	}
	v := n.Int64()
	if v > maxTaskRunBudget {
		return 0, false
	}
	return v, true
}

func projectTaskRunBudget(q *Request, projectID string) int64 {
	if projectID == "" {
		return defaultTaskRunBudget
	}
	settings := projectSettingsOf(q, projectID)
	if settings == nil {
		return defaultTaskRunBudget
	}
	raw, ok := settings["taskRunBudget"]
	if !ok {
		return defaultTaskRunBudget
	}
	v, valid := parseTaskRunBudget(raw)
	if !valid {
		return defaultTaskRunBudget
	}
	return v
}

type taskRunBudgetPending struct {
	task   db.Task
	count  int64
	budget int64
}

type taskRunBudgetAudit struct {
	ExecutionID string `json:"executionId"`
	Count       int64  `json:"count"`
	Budget      int64  `json:"budget"`
}

type taskRunBudgetProblemData struct {
	TaskID      string `json:"taskId"`
	TaskCode    string `json:"taskCode,omitempty"`
	ExecutionID string `json:"executionId"`
	Count       int64  `json:"count"`
	Budget      int64  `json:"budget"`
}

// taskRunBudgetCheck enforces the per-task agent_run budget under the task row lock before a new
// task-bound agent_run is admitted, including a task-bound pipeline agent step. Bot turns are outside it.
func taskRunBudgetCheck(q *Request, s *agentSession, taskID string) (*taskRunBudgetPending, error) {
	if s.BotID != "" {
		return nil, nil
	}
	if taskID == "" {
		taskID = s.ReviewTaskID
	}
	if taskID == "" && s.PipelineRunID != "" {
		// A task-bound pipeline agent step carries no task id: its run's primary task owns it.
		id, err := q.db().PipelinePrimaryTaskForRun(q.ctx(), s.PipelineRunID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		taskID = deref(id)
	}
	if taskID == "" && s.ReviewHead != "" && s.ProjectID != "" {
		if id, writer, _ := resolveSessionStartReviewTask(q, "", "", s.ProjectID, s.CreatedByExecutionID, s.CreatedBySessionID); writer != "" {
			taskID = id
		}
	}
	if taskID == "" {
		return nil, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return nil, err
	}
	t, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	budget := projectTaskRunBudget(q, firstString(deref(t.ProjectID), s.ProjectID))
	if budget <= 0 {
		return nil, nil
	}
	count, err := q.db().TaskAgentRunCount(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	if count >= budget {
		return nil, fail(409, taskRunBudgetMessage(count))
	}
	return &taskRunBudgetPending{task: t, count: count, budget: budget}, nil
}

// recordTaskRunBudgetReached records the task audit entry and opens one Problem when the newly
// admitted run brings the task's agent_run count to its budget.
func recordTaskRunBudgetReached(q *Request, pending *taskRunBudgetPending, executionID string) error {
	if pending == nil {
		return nil
	}
	newCount := pending.count + 1
	if newCount < pending.budget {
		return nil
	}
	t := pending.task
	msg := taskRunBudgetMessage(newCount)
	if _, err := q.db().TaskRunBudgetSetWait(q.ctx(), db.TaskRunBudgetSetWaitParams{ID: t.ID, WaitReason: msg}); err != nil {
		return err
	}
	if err := audit(q, "task:"+t.ID, "run-budget", nil, taskRunBudgetAudit{
		ExecutionID: executionID,
		Count:       newCount,
		Budget:      pending.budget,
	}, auditExtra{ProjectID: t.ProjectID, Reason: msg}); err != nil {
		return err
	}
	_, err := problemRaiseID(q, taskRunBudgetSource, Problem{
		Cause:       taskRunBudgetCause(t.ID),
		ProjectID:   deref(t.ProjectID),
		Text:        fmt.Sprintf("%s · %s (budget %d).", taskReference(t.ID, t.Code), msg, pending.budget),
		RefreshText: true,
		Data: taskRunBudgetProblemData{
			TaskID:      t.ID,
			TaskCode:    deref(t.Code),
			ExecutionID: executionID,
			Count:       newCount,
			Budget:      pending.budget,
		},
	})
	return err
}

func isTaskRunBudgetWait(reason string) bool {
	return strings.HasPrefix(reason, "run budget reached")
}

// taskRunBudgetDue lists the open tasks whose run-budget stop or Problem differs from the live run count: at or over the
// budget without the stop or Problem, or showing the stop or an open Problem while under it.
func taskRunBudgetDue(q *Request) ([]string, error) {
	rows, err := q.db().TaskRunBudgetCandidates(q.ctx())
	if err != nil {
		return nil, err
	}
	budgets := map[string]int64{}
	var due []string
	for _, r := range rows {
		budget, ok := budgets[r.ProjectID]
		if !ok {
			budget = projectTaskRunBudget(q, r.ProjectID)
			budgets[r.ProjectID] = budget
		}
		over := budget > 0 && r.Runs >= budget
		stopped := isTaskRunBudgetWait(r.WaitReason)
		var needed bool
		if over {
			canShow := stopped || r.WaitReason == "" || r.WaitReason == workerStartRefused
			needed = !r.HasProblem || r.ProblemRuns != r.Runs || (canShow && r.WaitReason != taskRunBudgetMessage(r.Runs))
		} else {
			needed = stopped || r.HasProblem
		}
		if needed {
			due = append(due, r.ID)
		}
	}
	return due, nil
}

// taskRunBudgetReconcile sets and clears the run-budget stop and its Problem from the live run count: a task at or over
// its project's budget shows "run budget reached (N runs)" and has one open Problem; a task under the budget (a raised
// budget, 0, or fewer counted runs) loses the stop and the Problem closes.
func taskRunBudgetReconcile(q *Request) error {
	due, err := taskRunBudgetDue(q)
	if err != nil {
		return err
	}
	for _, id := range due {
		if err := taskRunBudgetReconcileTask(q, id); err != nil {
			return err
		}
	}
	return nil
}

// taskRunBudgetReconcileTask re-reads the count under the task row lock and applies the stop or lifts it.
func taskRunBudgetReconcileTask(q *Request, taskID string) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return err
	}
	t, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	budget := projectTaskRunBudget(q, deref(t.ProjectID))
	count, err := q.db().TaskAgentRunCount(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	if budget <= 0 || count < budget {
		changed, err := q.db().TaskRunBudgetClearWait(q.ctx(), t.ID)
		if err != nil {
			return err
		}
		if changed > 0 {
			if err := audit(q, "task:"+t.ID, "run-budget-cleared", nil, taskRunBudgetAudit{Count: count, Budget: budget},
				auditExtra{ProjectID: t.ProjectID, Reason: fmt.Sprintf("run budget lifted (%d runs, budget %d)", count, budget)}); err != nil {
				return err
			}
		}
		return problemClose(q, taskRunBudgetCause(t.ID))
	}
	msg := taskRunBudgetMessage(count)
	changed, err := q.db().TaskRunBudgetSetWait(q.ctx(), db.TaskRunBudgetSetWaitParams{ID: t.ID, WaitReason: msg})
	if err != nil {
		return err
	}
	if changed > 0 {
		if err := audit(q, "task:"+t.ID, "run-budget", nil, taskRunBudgetAudit{Count: count, Budget: budget},
			auditExtra{ProjectID: t.ProjectID, Reason: msg}); err != nil {
			return err
		}
	}
	open, err := q.db().ProblemOpenByCause(q.ctx(), taskRunBudgetCause(t.ID))
	if err == nil {
		// The same stop stays active: refresh its figures, keep the run that reached the budget and the tally.
		text := fmt.Sprintf("%s · %s (budget %d).", taskReference(t.ID, t.Code), msg, budget)
		data, err := problemData(taskRunBudgetSource, Problem{Cause: taskRunBudgetCause(t.ID), ProjectID: deref(t.ProjectID),
			Data: taskRunBudgetProblemData{TaskID: t.ID, TaskCode: deref(t.Code), Count: count, Budget: budget}})
		if err != nil {
			return err
		}
		return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: open.ID, Text: &text, Data: data, PreserveDataKey: ptr("executionId")})
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	_, err = problemRaiseID(q, taskRunBudgetSource, Problem{
		Cause:     taskRunBudgetCause(t.ID),
		ProjectID: deref(t.ProjectID),
		Text:      fmt.Sprintf("%s · %s (budget %d).", taskReference(t.ID, t.Code), msg, budget),
		Data:      taskRunBudgetProblemData{TaskID: t.ID, TaskCode: deref(t.Code), Count: count, Budget: budget},
	})
	return err
}
