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

	"github.com/jackc/pgx/v5"

	"fleet/contract"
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
	Waiting       *taskRunWait       `json:"waiting,omitempty"`
	AnswersFrom   []string           `json:"answersFrom,omitempty"` // who gave the answers whose delivery waits
}

type taskFailedReview struct {
	ExecutionID     string   `json:"executionId"`
	Head            string   `json:"head,omitempty"`
	ArtifactID      string   `json:"artifactId,omitempty"`
	Summary         string   `json:"summary,omitempty"`
	EarlierFindings []string `json:"earlierFindings,omitempty"` // "F1 not fixed": the fix did not work
}

type taskRunFact struct {
	ExecutionID string   `json:"executionId"`
	Kind        string   `json:"kind"`
	State       string   `json:"state"`
	Error       string   `json:"error,omitempty"`
	Changed     []string `json:"changed"` // empty: nothing
}

// taskRunWait: an automatic start in this conversation was refused after this run. Review: it is a review conversation.
type taskRunWait struct {
	ExecutionID string `json:"executionId"`
	SessionID   string `json:"sessionId"`
	Review      bool   `json:"review,omitempty"`
}

// taskRuns: the agent runs of a task and the facts recorded on it. A step's run can have no project: read unscoped.
type taskRuns struct {
	runs []db.TaskAgentRunsRow
	news []db.TaskRunNewsRow
	// fails: the failed reviews in a row.
	fails []db.TaskReviewFailsRow
	// answers: who gave the answers whose delivery the look holds.
	answers []string
	// review: the next start is in a review conversation, so an earlier review is a run before it, too.
	review bool
}

// past: the task asks for a look, by its number of runs or by its failed reviews in a row. A mark of 0 switches only the first off.
func (r taskRuns) past(mark int64) bool {
	return mark > 0 && int64(len(r.runs)) >= mark || len(r.fails) >= reviewSeriesLook
}

func taskRunsOf(q *Request, taskID string, mark int64) (r taskRuns, err error) {
	return unscoped(q, func() (r taskRuns, err error) {
		if r.runs, err = q.db().TaskAgentRuns(q.ctx(), taskID); err != nil {
			return r, err
		}
		if r.fails, err = q.db().TaskReviewFails(q.ctx(), taskID); err == nil && r.past(mark) {
			if r.news, err = q.db().TaskRunNews(q.ctx(), taskID); err == nil {
				r.answers, err = q.db().TaskLookAnswers(q.ctx(), db.TaskLookAnswersParams{TaskID: taskID, Prefix: taskWaitsForLook})
			}
		}
		return r, err
	})
}

// last: the ended run that started last, however it ended. A review is none for the starts of the work conversations: the
// writer goes on after it.
func (r taskRuns) last() (last db.TaskAgentRunsRow) {
	for _, run := range r.runs {
		if run.EndedAt != nil && (r.review || run.Kind != "review") && !run.StartedAt.Time.Before(last.StartedAt.Time) {
			last = run
		}
	}
	return last
}

// new: something was first recorded since the last run started, or there is no such run yet. So each fact is the reason
// for one start: the first run after it uses it up, also when that run dies.
func (r taskRuns) new() bool {
	last := r.last()
	return last.EndedAt == nil || slices.ContainsFunc(r.news, func(n db.TaskRunNewsRow) bool { return !n.At.Time.Before(last.StartedAt.Time) })
}

// waits: the wait still holds: no run has finished since, and nothing new is recorded.
func (r taskRuns) waits(w *taskRunWait) bool {
	if w != nil {
		r.review = w.Review
	}
	return w != nil && w.ExecutionID == r.last().ID && !r.new()
}

func (r taskRuns) signal(t db.Task, mark int64) taskRunSignal {
	s := taskRunSignal{TaskID: t.ID, TaskCode: deref(t.Code), ExecutionID: r.last().ID, Count: int64(len(r.runs)), Budget: mark, Runs: []taskRunFact{}, AnswersFrom: r.answers}
	if len(r.fails) >= reviewSeriesLook {
		for _, f := range r.fails {
			s.FailedReviews = append(s.FailedReviews, taskFailedReview(f))
		}
	}
	errs, most := map[string]int{}, 1
	for _, run := range r.runs {
		fact := taskRunFact{ExecutionID: run.ID, Kind: run.Kind, State: run.State, Error: run.Problem, Changed: []string{}}
		for _, n := range r.news {
			if !n.At.Time.Before(run.StartedAt.Time) && (run.EndedAt == nil || !n.At.Time.After(*run.EndedAt)) {
				fact.Changed = append(fact.Changed, strings.TrimSpace(n.Kind+" "+n.Ref))
			}
		}
		s.Runs = append(s.Runs, fact)
		if run.Problem != "" {
			if errs[run.Problem]++; errs[run.Problem] > most {
				most, s.RepeatedError = errs[run.Problem], run.Problem
			}
		}
	}
	return s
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
	if s.Waiting == nil {
		return text + " Fleet goes on while the runs bring something new."
	}
	if len(s.AnswersFrom) > 0 {
		text += " An answer that no person gave waits to be delivered, from " + strings.Join(s.AnswersFrom, ", ") + "."
	}
	return text + " The last run changed nothing, so Fleet waits and does not start the next one by itself. Let it continue (problem_recover, action continue), " +
		"write to the task's conversation, or fix the cause and finish the task another way."
}

const (
	taskWaitsForLook = "The task waits for a look"
	waitsForALook    = "waits for a look" // the disposition of a task wake
)

// taskLookWait refuses a start that Fleet makes by itself (409).
type taskLookWait struct {
	refusal *HTTPError
	task    db.Task
	mark    int64
	session string
	runs    taskRuns
}

func (e *taskLookWait) Error() string { return e.refusal.Msg }
func (e *taskLookWait) Unwrap() error { return e.refusal }

// waitsForLook: a queued message is held by checkTaskLook. It never keeps a later message or an explicit retry waiting.
func waitsForLook(m agentQueued) bool { return strings.HasPrefix(m.Error, taskWaitsForLook) }

// automaticTurn: the turn is generated by Fleet (a wake, recovery, delivery verification or other automation), not an
// owner or writer message and not the reply to an owner decision. Read from provenance, never from the request id:
// callers choose ids of their own and queued wakes fold into `fold:<id>`.
func automaticTurn(prov *agentProvenance) bool {
	return prov != nil && !prov.Reply && (prov.AutomationSource != "" || prov.SentBy == "Fleet")
}

// asksForRuns: this name asks for the runs it starts: a person (an e-mail address) or the coordinator's login. A run or a bot
// acts as execution:<id>. TaskRunNews takes the same names for an answer that is new.
func asksForRuns(actor string) bool { return strings.Contains(actor, "@") || actor == "site-agents" }

// requestAsks: a person or the coordinator's login makes this request themselves.
func requestAsks(q *Request) bool {
	return q.person != nil && q.agent == "" && q.host == nil && q.caller == nil && !q.borrowedPerson && asksForRuns(q.person.Email)
}

// asked: agentProvenance.Asked of a queued message. One queued before Fleet recorded it is judged by its sender.
func (m *agentQueued) asked() bool {
	if m.Asked != nil {
		return *m.Asked
	}
	return m.SentBy != "Fleet" && asksForRuns(m.TraceActor)
}

// checkTaskLook is the only effect of the mark and of failed reviews on a start (task-lifecycle.md#run-budget). Every start of a task's run is
// automatic, unless a person or the coordinator's login asks for it: past them an automatic start needs something new.
// The look itself (continue) is something new.
func checkTaskLook(q *Request, s *agentSession, taskID string, prov *agentProvenance) error {
	taskID = firstString(taskID, s.ReviewTaskID)
	replan := q.reviewReplanTask != "" && q.reviewReplanTask == s.TaskID // one writer turn for one replan
	if taskID == "" || q.startAsked || replan || prov != nil && prov.Asked {
		return nil
	}
	t, err := q.db().TaskGet(q.ctx(), taskID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	mark := projectTaskRunBudget(q, firstString(deref(t.ProjectID), s.ProjectID))
	runs, err := taskRunsOf(q, t.ID, mark)
	runs.review = s.ReviewTaskID != "" || s.Role == "reviewer" || s.ReviewHead != ""
	if err != nil || !runs.past(mark) || runs.new() {
		return err
	}
	return &taskLookWait{task: t, mark: mark, session: s.ID, runs: runs, refusal: &HTTPError{Code: 409, Msg: fmt.Sprintf(
		"%s: its last run changed nothing and it has had %d agent runs", taskWaitsForLook, len(runs.runs))}}
}

// raiseTaskLook opens the task's signal for a refused start, once per wait, also when somebody closed it before. The caller
// commits it: a caller that rolls the refused start back calls it again after the rollback.
func raiseTaskLook(q *Request, err error) error {
	var wait *taskLookWait
	if !errors.As(err, &wait) {
		return nil
	}
	t := wait.task
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return err
	}
	given, err := q.db().TaskRunSignalled(q.ctx(), t.ID)
	s := wait.runs.signal(t, wait.mark)
	if err != nil || given.WaitedFor == s.ExecutionID {
		return err
	}
	s.Waiting = &taskRunWait{ExecutionID: s.ExecutionID, SessionID: wait.session, Review: wait.runs.review}
	if _, err := newLook(q, t, s, given, true); err != nil {
		return err
	}
	if err := audit(q, "task:"+t.ID, "run-budget-wait", nil, s.Waiting, auditExtra{ProjectID: t.ProjectID, Reason: wait.Error()}); err != nil {
		return err
	}
	return reopenTaskRunSignal(q, t, s)
}

// newLook: the signal was not given yet for the mark, or for this series of failed reviews, known by its first one; apply
// records that it is given now.
func newLook(q *Request, t db.Task, s taskRunSignal, given db.TaskRunSignalledRow, apply bool) (bool, error) {
	mark := s.Budget > 0 && s.Count >= s.Budget && !given.Signalled
	series := len(s.FailedReviews) > 0 && s.FailedReviews[0].ExecutionID != given.ReviewsFrom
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

// reopenTaskRunSignal: the signal can be closed, snoozed, or watched for some other work. Opening it anew reaches the one who looks.
func reopenTaskRunSignal(q *Request, t db.Task, s taskRunSignal) error {
	if err := q.db().ProblemForgetWork(q.ctx(), taskRunBudgetCause(t.ID)); err != nil {
		return err
	}
	if err := problemClose(q, taskRunBudgetCause(t.ID)); err != nil {
		return err
	}
	return raiseTaskRunSignal(q, t, s)
}

func raiseTaskRunSignal(q *Request, t db.Task, s taskRunSignal) error {
	return problemRaise(q, taskRunBudgetSource, Problem{Cause: taskRunBudgetCause(t.ID), ProjectID: deref(t.ProjectID), Text: s.text(), RefreshText: true, Data: s})
}

// taskLookOpen: the task's open signal says that it waits, and it still does. Nothing else then reports that it stands still.
func taskLookOpen(q *Request, taskID string) (bool, error) {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRunBudgetCause(taskID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var s taskRunSignal
	if err := json.Unmarshal(p.Data, &s); err != nil || s.Waiting == nil {
		return false, err
	}
	runs, err := taskRunsOf(q, taskID, 1)
	return err == nil && runs.waits(s.Waiting), err
}

// reconcileTaskRuns gives the signal once at the mark and once for each series of failed reviews, and keeps an open one
// current. A finished task, or one with neither reason left, clears the signal. apply false only reports whether there is something to write.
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
	live := t.TombstonedAt == nil && openTask[string(t.State)]
	var runs taskRuns
	if live {
		if runs, err = taskRunsOf(q, id, mark); err != nil {
			return false, err
		}
	}
	if !live || !runs.past(mark) {
		if !open && !given.Signalled || !apply {
			return open || given.Signalled, nil
		}
		if err := audit(q, "task:"+id, "run-budget-cleared", nil, struct {
			Count  int   `json:"count"`
			Budget int64 `json:"budget"`
		}{len(runs.runs), mark}, auditExtra{ProjectID: t.ProjectID, Reason: "the task finished, or is under the mark with no failed reviews in a row"}); err != nil {
			return true, err
		}
		return true, problemClose(q, taskRunBudgetCause(id))
	}
	s := runs.signal(t, mark)
	fresh, err := newLook(q, t, s, given, apply)
	if err != nil || !open && !fresh {
		return false, err // somebody closed it: only a new reason or a wait opens it again
	}
	if open {
		var old taskRunSignal
		if err := json.Unmarshal(p.Data, &old); err != nil {
			return false, err
		}
		if runs.waits(old.Waiting) {
			s.Waiting = old.Waiting
		}
		// Runs is missing in a Problem of the former hard stop.
		if old.Runs != nil && old.Count == s.Count && old.Budget == s.Budget && old.ExecutionID == s.ExecutionID && (old.Waiting == nil) == (s.Waiting == nil) &&
			len(old.FailedReviews) == len(s.FailedReviews) && slices.Equal(old.AnswersFrom, s.AnswersFrom) && !fresh {
			return false, nil
		}
	}
	if !apply {
		return true, nil
	}
	if fresh {
		return true, reopenTaskRunSignal(q, t, s)
	}
	return true, raiseTaskRunSignal(q, t, s)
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

const (
	continueTaskRuns = "continue"
	replanTask       = "replan"
)

// taskLookContinuable: the caller may let the waiting task of this Problem go on.
func taskLookContinuable(q *Request, p db.Problem) (taskRunSignal, error) {
	s, _, err := taskLookable(q, p)
	if err == nil && s.Waiting == nil {
		err = fail(409, "The task does not wait for a look: Fleet starts its next run by itself when there is work for it")
	}
	return s, err
}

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
		return s, t, fail(403, "A run cannot let a task continue or be replanned: that is for a person, the coordinator or a bot on duty")
	}
	project := deref(p.ProjectID)
	if duty, err := recoveryDutyCaller(q, p, bot); err != nil {
		// A project PM bot that owns the Problem holds no recovery duty, but may let its own project's task continue.
		if !assignedRecoveryBot(q, p, bot) {
			return s, t, err
		}
	} else if !duty && (bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, project)) {
		return s, t, fail(403, "Only the Problem's owner bot, assigned duty or a project operator can decide on this task")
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

func taskLookEligibility(q *Request, p db.Problem) (*contract.ProblemRecoveryEligibility, error) {
	out := &contract.ProblemRecoveryEligibility{State: "current"}
	add := func(name string, err error) error {
		action := contract.ProblemRecoveryAction{Action: name, Status: "eligible"}
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			action.Status, action.Reason = "blocked", &refusal.Msg
		} else if err != nil {
			return err
		}
		out.Actions = append(out.Actions, action)
		return nil
	}
	s, err := taskLookContinuable(q, p)
	if err := add(continueTaskRuns, err); err != nil {
		return nil, err
	}
	if len(s.FailedReviews) > 0 {
		_, _, err = taskReplannable(q, p)
		if err := add(replanTask, err); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// continueTaskRunsOp records the look as something new, so the next automatic run starts, and starts it: the message that
// or child result that waits in the conversation, or a new message when the refused start left none.
func continueTaskRunsOp(q *Request, p db.Problem, reason string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	s, err := taskLookContinuable(q, p)
	if err != nil {
		return out, err
	}
	sessionID := s.Waiting.SessionID
	if err := kitLock(q, "session:"+sessionID); err != nil {
		return out, err
	}
	if _, err := sessionLocked(q, sessionID); err != nil {
		return out, err
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), s.TaskID); err != nil {
		return out, err
	}
	if p, err = problemFindLocked(q, p.ID); err != nil {
		return out, err
	}
	if s, err = taskLookContinuable(q, p); err != nil {
		return out, err
	}
	if s.Waiting.SessionID != sessionID {
		return out, fail(409, "The waiting conversation changed. Read the Problem again.")
	}
	if err := audit(q, "task:"+s.TaskID, "run-budget-continue", nil, s.Waiting, auditExtra{ProjectID: p.ProjectID, Reason: reason}); err != nil {
		return out, err
	}
	if queued, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &sessionID, State: ptr("queued")}); err != nil {
		return out, err
	} else if child, err := q.db().DelegationResultWaits(q.ctx(), sessionID); err != nil {
		return out, err
	} else if child {
		if err := q.app.delegationReconcile(q); err != nil { // the op holds DISPATCH, as the dispatch pass does
			return out, err
		}
	} else if !slices.ContainsFunc(queued, waitsForLook) {
		sent, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &sessionID, RequestId: ptr("run-budget-continue:" + s.Waiting.ExecutionID),
			Text: ptr("Fleet: somebody looked at this task and lets it continue: " + reason + "\nThe last run changed nothing. Read the current state of the task and its delivery first.")}, "wake")
		if err != nil {
			return out, err
		}
		if sent.execution != nil {
			out.ExecutionId = &sent.execution.ID
		}
	}
	// Each kept message of the task is delivered, also when an earlier one of them brings nothing.
	kept, err := queuedMessages(q, db.QueuedMessagesParams{State: ptr("queued")})
	if err != nil {
		return out, err
	}
	for i := range kept {
		if !waitsForLook(kept[i]) {
			continue
		}
		in, err := sessionByID(q, kept[i].SessionID)
		if err != nil {
			return out, err
		}
		if firstString(in.DeliveryID, in.TaskID, in.ReviewTaskID) == s.TaskID {
			kept[i].Asked = ptr(true)
			if err := queuedMessagePut(q, &kept[i]); err != nil {
				return out, err
			}
		}
	}
	wakeDispatchAfter(q)
	return closeRecovered(q, p, continueTaskRuns, reason, out)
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
