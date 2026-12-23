package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

const (
	defaultTaskRunBudget = 15               // the mark where a task asks for a look; it stops nothing
	maxTaskRunBudget     = int64(1<<53 - 1) // exact IEEE-754 / JSON safe integer bound preserved by openObject
	taskRunBudgetSource  = "task-run-budget"
)

func taskRunBudgetCause(taskID string) string {
	return "task-run-budget:" + taskID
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
	return taskRunBudgetFromSettings(projectSettingsOf(q, projectID))
}

func taskRunBudgetFromSettings(settings rawObject) int64 {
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

// taskRunSignal is the evidence of a run-budget Problem: what each run so far changed, for the one who looks.
type taskRunSignal struct {
	TaskID        string        `json:"taskId"`
	TaskCode      string        `json:"taskCode,omitempty"`
	ExecutionID   string        `json:"executionId,omitempty"` // the last finished run
	Count         int64         `json:"count"`
	Budget        int64         `json:"budget"`
	Runs          []taskRunFact `json:"runs"`
	RepeatedError string        `json:"repeatedError,omitempty"`
}

type taskRunFact struct {
	ExecutionID string    `json:"executionId"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	Error       string    `json:"error,omitempty"`
	StartedAt   time.Time `json:"startedAt"`
	Changed     string    `json:"changed,omitempty"` // empty while the run works
}

const (
	changedNothing = "nothing"
	// taskRunsIdle: so many finished runs in a row that changed nothing are a circle. One alone can be a wait.
	taskRunsIdle = 2
)

func taskRunSignalOf(q *Request, t db.Task, mark int64, runs []db.TaskAgentRunsRow) (taskRunSignal, error) {
	s := taskRunSignal{TaskID: t.ID, TaskCode: deref(t.Code), Count: int64(len(runs)), Budget: mark, Runs: []taskRunFact{}}
	// A step's run can have no project: read unscoped.
	facts, err := unscoped(q, func() ([]db.TaskRunFactsRow, error) { return q.db().TaskRunFacts(q.ctx(), t.ID) })
	if err != nil {
		return s, err
	}
	errs, most := map[string]int{}, 1
	for _, run := range runs {
		fact := taskRunFact{ExecutionID: run.ID, Kind: run.Kind, State: run.State, Error: run.Problem, StartedAt: run.StartedAt.Time}
		// What is recorded after the end of a run is still its own, until the next run starts.
		until := time.Time{}
		if run.EndedAt != nil {
			for _, next := range runs {
				if !next.StartedAt.Time.Before(*run.EndedAt) {
					until = next.StartedAt.Time
					break
				}
			}
		}
		changed := []string{}
		for _, n := range facts {
			if !n.At.Time.Before(run.StartedAt.Time) && (until.IsZero() || n.At.Time.Before(until)) {
				changed = append(changed, n.Kind+" "+n.Ref)
			}
		}
		fact.Changed = strings.Join(changed, ", ")
		if run.EndedAt != nil {
			s.ExecutionID, fact.Changed = run.ID, firstString(fact.Changed, changedNothing)
		}
		s.Runs = append(s.Runs, fact)
		if run.Problem != "" {
			if errs[run.Problem]++; errs[run.Problem] > most {
				most, s.RepeatedError = errs[run.Problem], run.Problem
			}
		}
	}
	return s, nil
}

// idle: the latest finished runs that changed nothing, one after another, and started after the given time.
func (s taskRunSignal) idle(after time.Time) (ids []string) {
	for _, run := range slices.Backward(s.Runs) {
		if run.Changed == "" {
			continue // still at work
		}
		if run.Changed != changedNothing || !run.StartedAt.After(after) {
			break
		}
		ids = append(ids, run.ExecutionID)
	}
	slices.Reverse(ids)
	return ids
}

func (s taskRunSignal) text() string {
	text := fmt.Sprintf("%s needs a look: %d agent runs so far (mark %d).", taskReference(s.TaskID, optStr(s.TaskCode)), s.Count, s.Budget)
	if s.RepeatedError != "" {
		text += " Runs ended with the same error more than once: " + cutRunes(s.RepeatedError, 200) + "."
	}
	if idle := s.idle(time.Time{}); len(idle) >= taskRunsIdle {
		text += fmt.Sprintf(" The last %d finished runs changed nothing: %s.", len(idle), strings.Join(idle, ", "))
	}
	return text + " Fleet goes on with the task. Read what each run changed, then close this Problem, or lead the task by hand: write to its conversation (message_send), " +
		"hold it (task_hold), take it over (task_external_handoff) or cancel it (task_cancel)."
}

// reconcileTaskRuns gives the signal once at the mark and keeps an open one current. It stops nothing. One that somebody
// closed comes back when the runs started since then changed nothing again (taskRunsIdle). A finished task, a disabled mark
// or a count under it clears the signal. apply false only reports whether there is something to write.
func reconcileTaskRuns(q *Request, id string, apply bool) (bool, error) {
	t, err := q.db().TaskGet(q.ctx(), id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	mark := projectTaskRunBudget(q, deref(t.ProjectID))
	given, err := q.db().TaskRunSignalled(q.ctx(), id)
	if err != nil {
		return false, err
	}
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRunBudgetCause(id))
	open := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var runs []db.TaskAgentRunsRow
	live := t.TombstonedAt == nil && openTask[string(t.State)] && mark > 0
	if live {
		if runs, err = unscoped(q, func() ([]db.TaskAgentRunsRow, error) { return q.db().TaskAgentRuns(q.ctx(), id) }); err != nil {
			return false, err
		}
	}
	if !live || int64(len(runs)) < mark {
		if !open && !given.Signalled || !apply {
			return open || given.Signalled, nil
		}
		if err := audit(q, "task:"+id, "run-budget-cleared", nil, struct {
			Count  int   `json:"count"`
			Budget int64 `json:"budget"`
		}{len(runs), mark}, auditExtra{ProjectID: t.ProjectID, Reason: "the task finished or is under the mark"}); err != nil {
			return true, err
		}
		return true, problemClose(q, taskRunBudgetCause(id))
	}
	s, err := taskRunSignalOf(q, t, mark, runs)
	if err != nil {
		return false, err
	}
	if open {
		var old taskRunSignal
		if err := json.Unmarshal(p.Data, &old); err != nil {
			return false, err
		}
		if string(jsonBytes(old)) == string(jsonBytes(s)) {
			return false, nil
		}
	} else if given.Signalled && len(s.idle(given.ClosedAt.Time)) < taskRunsIdle {
		return false, nil // somebody looked and closed it
	}
	if !apply {
		return true, nil
	}
	if !open {
		if err := audit(q, "task:"+id, "run-budget", nil, struct {
			ExecutionID string `json:"executionId"`
			Count       int64  `json:"count"`
			Budget      int64  `json:"budget"`
		}{s.ExecutionID, s.Count, mark}, auditExtra{ProjectID: t.ProjectID, Reason: s.text()}); err != nil {
			return true, err
		}
		// It can be closed with a snooze or a note of work: coming back reaches the one who looks.
		if err := q.db().ProblemForgetWork(q.ctx(), taskRunBudgetCause(id)); err != nil {
			return true, err
		}
	}
	// Unowned: it waits on the coordinator's list at once.
	return true, problemRaise(q, taskRunBudgetSource, Problem{Cause: taskRunBudgetCause(id), ProjectID: deref(t.ProjectID), Text: s.text(), RefreshText: true, Unowned: true, Data: s})
}

// auditTaskRunBudgets is the reconciler pass. Only a task with something to write takes the write lock.
func auditTaskRunBudgets(ctx context.Context, a *App) error {
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().TaskRunBudgetCandidates(q.ctx())
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		var due bool
		err := a.store.Read(ctx, nil, func(q *Request) (err error) {
			due, err = reconcileTaskRuns(q, id, false)
			return err
		})
		if err == nil && due {
			err = a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
					return err
				}
				_, err := reconcileTaskRuns(q, id, true)
				return err
			})
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

// automaticTurn: the turn is generated by Fleet (a wake, recovery, delivery verification or other automation), not an
// owner or writer message and not the reply to an owner decision. Read from provenance, never from the request id:
// callers choose ids of their own and queued wakes fold into `fold:<id>`.
func automaticTurn(prov *agentProvenance) bool {
	return prov != nil && !prov.Reply && (prov.AutomationSource != "" || prov.SentBy == "Fleet")
}
