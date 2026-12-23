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

	"fleet/contract"
	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

const (
	defaultTaskRunBudget = 15               // the mark where a task asks for a look; it stops nothing
	maxTaskRunBudget     = int64(1<<53 - 1) // exact IEEE-754 / JSON safe integer bound preserved by openObject
	reviewSeriesLook     = 2                // failed reviews in a row where a task asks for the same look (owner decision 2026-12-23)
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
	// FailedReviews: the reviews that failed in a row (TaskReviewFails), given from the second one.
	FailedReviews []taskFailedReview `json:"failedReviews,omitempty"`
}

type taskFailedReview struct {
	ExecutionID     string   `json:"executionId"`
	Head            string   `json:"head,omitempty"`
	ArtifactID      string   `json:"artifactId,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	EarlierFindings []string `json:"earlierFindings,omitempty"` // "F1 not fixed": the fix did not work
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

func taskRunSignalOf(q *Request, t db.Task, mark int64, runs []db.TaskAgentRunsRow, fails []db.TaskReviewFailsRow) (taskRunSignal, error) {
	s := taskRunSignal{TaskID: t.ID, TaskCode: deref(t.Code), Count: int64(len(runs)), Budget: mark, Runs: []taskRunFact{}}
	// A step's run can have no project: read unscoped.
	facts, err := unscoped(q, func() ([]db.TaskRunFactsRow, error) { return q.db().TaskRunFacts(q.ctx(), t.ID) })
	if err != nil {
		return s, err
	}
	if len(fails) >= reviewSeriesLook {
		for _, f := range fails {
			s.FailedReviews = append(s.FailedReviews, taskFailedReview(f))
		}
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
	text := fmt.Sprintf("%s needs a look: %d agent runs so far", taskReference(s.TaskID, optStr(s.TaskCode)), s.Count)
	if s.Budget > 0 {
		text += fmt.Sprintf(" (mark %d)", s.Budget)
	}
	text += "."
	if len(s.FailedReviews) > 0 {
		var reports, notFixed []string
		for _, f := range s.FailedReviews {
			if f.ArtifactID != "" {
				reports = append(reports, f.ArtifactID)
			}
			for _, mark := range f.EarlierFindings {
				if strings.HasSuffix(mark, " not fixed") {
					notFixed = append(notFixed, mark)
				}
			}
		}
		text += fmt.Sprintf(" %d reviews in a row failed. Reports: %s.", len(s.FailedReviews), strings.Join(reports, ", "))
		if len(notFixed) > 0 {
			text += " A fix did not work: " + strings.Join(notFixed, ", ") + "."
		}
		text += " The author was asked whether the findings are places of one mistake. If the task text is the cause, ask for a replan (problem_recover, action replan)."
	}
	if s.RepeatedError != "" {
		text += " Runs ended with the same error more than once: " + cutRunes(s.RepeatedError, 200) + "."
	}
	if idle := s.idle(time.Time{}); len(idle) >= taskRunsIdle {
		text += fmt.Sprintf(" The last %d finished runs changed nothing: %s.", len(idle), strings.Join(idle, ", "))
	}
	return text + " Fleet goes on with the task. Read what each run changed, then close this Problem, or lead the task by hand: write to its conversation (message_send), " +
		"hold it (task_hold), take it over (task_external_handoff) or cancel it (task_cancel)."
}

// newLook: the look is asked for the first time since the mark was reached, or for this series of failed reviews, known by
// its first one. back: a closed signal comes back for the reason it had. apply records what is given.
func newLook(q *Request, t db.Task, s taskRunSignal, given db.TaskRunSignalledRow, back, apply bool) (bool, error) {
	mark := s.Budget > 0 && s.Count >= s.Budget && (back || !given.Signalled)
	series := len(s.FailedReviews) > 0 && (back && !mark || s.FailedReviews[0].ExecutionID != given.ReviewsFrom)
	extra := auditExtra{ProjectID: t.ProjectID, Reason: s.text()}
	if mark && apply {
		if err := audit(q, "task:"+t.ID, "run-budget", nil, struct {
			ExecutionID string `json:"executionId"`
			Count       int64  `json:"count"`
			Budget      int64  `json:"budget"`
		}{s.ExecutionID, s.Count, s.Budget}, extra); err != nil {
			return true, err
		}
	}
	if series && apply {
		if err := audit(q, "task:"+t.ID, "run-budget-reviews", nil, s.FailedReviews[0], extra); err != nil {
			return true, err
		}
	}
	return mark || series, nil
}

// reconcileTaskRuns gives the signal once at the mark and once for each series of failed reviews, and keeps an open one
// current. It stops nothing. One that somebody closed comes back when the runs started since then changed nothing again
// (taskRunsIdle). A finished task, or one with neither reason left, clears the signal. apply false only reports whether there is something to write.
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
	var fails []db.TaskReviewFailsRow
	live := t.TombstonedAt == nil && openTask[string(t.State)]
	if live {
		if runs, err = unscoped(q, func() ([]db.TaskAgentRunsRow, error) { return q.db().TaskAgentRuns(q.ctx(), id) }); err != nil {
			return false, err
		}
		if fails, err = unscoped(q, func() ([]db.TaskReviewFailsRow, error) { return q.db().TaskReviewFails(q.ctx(), id) }); err != nil {
			return false, err
		}
	}
	// A mark of 0 switches only the count off.
	if !live || (mark <= 0 || int64(len(runs)) < mark) && len(fails) < reviewSeriesLook {
		if !open && !given.Signalled || !apply {
			return open || given.Signalled, nil
		}
		if err := audit(q, "task:"+id, "run-budget-cleared", nil, struct {
			Count  int   `json:"count"`
			Budget int64 `json:"budget"`
		}{len(runs), mark}, auditExtra{ProjectID: t.ProjectID, Reason: "the task finished, or is under the mark with no failed reviews in a row"}); err != nil {
			return true, err
		}
		return true, problemClose(q, taskRunBudgetCause(id))
	}
	s, err := taskRunSignalOf(q, t, mark, runs, fails)
	if err != nil {
		return false, err
	}
	back := !open && len(s.idle(given.ClosedAt.Time)) >= taskRunsIdle
	fresh, err := newLook(q, t, s, given, back, apply)
	if err != nil || !open && !fresh {
		return false, err // somebody looked and closed it
	}
	if !fresh {
		var old taskRunSignal
		if err := json.Unmarshal(p.Data, &old); err != nil {
			return false, err
		}
		if string(jsonBytes(old)) == string(jsonBytes(s)) {
			return false, nil
		}
	}
	if !apply {
		return true, nil
	}
	if fresh {
		// It can be closed or open with a snooze or a note of work: a new look reaches the one who looks.
		if err := q.db().ProblemForgetWork(q.ctx(), taskRunBudgetCause(id)); err != nil {
			return true, err
		}
		if err := problemClose(q, taskRunBudgetCause(id)); err != nil {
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

const replanTask = "replan"

// taskReplannable: the caller may ask for a replan of this Problem's task.
func taskReplannable(q *Request, p db.Problem) (taskRunSignal, db.Task, error) {
	s, t, err := taskLookable(q, p)
	if err != nil {
		return s, t, err
	}
	// The stored list is as old as the last audit pass: a Pass since then ended the series.
	fails, err := q.db().TaskReviewFails(q.ctx(), t.ID)
	if err != nil {
		return s, t, err
	}
	if len(fails) < reviewSeriesLook {
		return s, t, fail(409, "A replan needs failed reviews in a row")
	}
	if pr, open, err := liveReviewConvergencePR(q, t.ID, deref(t.ProjectID)); err != nil || pr.Number > 0 && !open {
		if err == nil {
			err = fail(409, "The task's change is not open any more")
		}
		return s, t, err
	}
	blocked, err := waitReason(q, t.ID)
	if err == nil && deref(t.WaitReason) == awaitingReviewReplan {
		blocked = "replan"
	}
	if err == nil && blocked != "" {
		err = fail(409, "The task has an unresolved "+blocked)
	}
	return s, t, err
}

// taskLookable: the caller may decide on the open task of this open Problem.
func taskLookable(q *Request, p db.Problem) (s taskRunSignal, t db.Task, err error) {
	if err := json.Unmarshal(p.Data, &s); err != nil {
		return s, t, err
	}
	bot, _ := problemCaller(q)
	if q.agent != "" && bot == "" {
		return s, t, fail(403, "A run cannot have a task replanned: that is for a person, the coordinator or a bot on duty")
	}
	project := deref(p.ProjectID)
	if duty, err := recoveryDutyCaller(q, p, bot); err != nil {
		return s, t, err
	} else if !duty && (bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, project)) {
		return s, t, fail(403, "Only a bot with the system Problems duty or a project operator can decide on this task")
	}
	if p.State != "open" {
		return s, t, fail(409, "The Problem is closed")
	}
	t, err = taskLoad(q, s.TaskID)
	if err != nil {
		return s, t, err
	}
	if !openTask[string(t.State)] || taskStopped(t) {
		return s, t, fail(409, "The task is held, paused, finished or finishing outside Fleet")
	}
	return s, t, nil
}

// taskReplanEligibility offers the replan on a signal that lists failed reviews.
func taskReplanEligibility(q *Request, p db.Problem) (*contract.ProblemRecoveryEligibility, error) {
	var s taskRunSignal
	if err := json.Unmarshal(p.Data, &s); err != nil || len(s.FailedReviews) == 0 {
		return nil, err
	}
	action := contract.ProblemRecoveryAction{Action: replanTask, Status: "eligible"}
	var refusal *HTTPError
	if _, _, err := taskReplannable(q, p); errors.As(err, &refusal) && refusal.Code < 500 {
		action.Status, action.Reason = "blocked", &refusal.Msg
	} else if err != nil {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: "current", Actions: []contract.ProblemRecoveryAction{action}}, nil
}

// replanTaskOp stops the writer and starts a replan of the task (review_replan.go). The replan's own Problem takes over.
func replanTaskOp(q *Request, p db.Problem, reason string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	s, _, err := taskReplannable(q, p)
	if err != nil {
		return out, err
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), s.TaskID); err != nil {
		return out, err
	}
	if p, err = problemFindLocked(q, p.ID); err != nil {
		return out, err
	}
	_, t, err := taskReplannable(q, p)
	if err != nil {
		return out, err
	}
	if err := requestReviewReplan(q, t, reason); err != nil {
		return out, err
	}
	return closeRecovered(q, p, replanTask, reason, out)
}

// closeRecovered records the action somebody chose on the signal and closes it.
func closeRecovered(q *Request, p db.Problem, action, reason string, out contract.ProblemRecoverReply) (contract.ProblemRecoverReply, error) {
	if err := audit(q, "problem:"+p.ID, "recovery", nil, action, auditExtra{ProjectID: p.ProjectID, Reason: reason}); err != nil {
		return out, err
	}
	if err := problemClose(q, p.Cause); err != nil {
		return out, err
	}
	p, err := q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

// automaticTurn: the turn is generated by Fleet (a wake, recovery, delivery verification or other automation), not an
// owner or writer message and not the reply to an owner decision. Read from provenance, never from the request id:
// callers choose ids of their own and queued wakes fold into `fold:<id>`.
func automaticTurn(prov *agentProvenance) bool {
	return prov != nil && !prov.Reply && (prov.AutomationSource != "" || prov.SentBy == "Fleet")
}
