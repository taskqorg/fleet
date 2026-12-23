package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	adoptReplanBranch      = "adopt_branch"
	replanAdoptAvailable   = "available"
	replanAdoptPending     = "pending"
	restartReviewReplan    = "restart_replan"
	replanRestartAvailable = "available"
	replanRestartPending   = "pending"
)

func isReviewReplanProblem(p db.Problem) bool {
	taskID := jsonPathString(p.Data, "taskId")
	return p.Source == reviewReplanSource && taskID != "" && p.Cause == reviewReplanCause(taskID)
}

func reviewReplanCanRestart(t db.Task, p db.Problem, r reviewReplan, e *agentExecution) bool {
	return t.State == db.TaskStateWaiting && deref(t.WaitReason) == awaitingReviewReplan && t.HeldBy == nil &&
		p.State == "open" && p.QuestionID == nil && p.Cause == reviewReplanCause(t.ID) &&
		r.TaskID == t.ID && t.ProjectID != nil && deref(p.ProjectID) == *t.ProjectID &&
		!r.Finished && !r.Escalated && !r.Restarted && r.RestartState != replanRestartPending && r.AppliedAt == nil && r.Proposal == nil &&
		r.EscalationReason == "" && !r.Change.ClosePending && r.Change.CloseError == "" && r.Change.ClosedAt == "" &&
		e != nil && e.ID == r.ExecutionID && e.SessionID == r.SessionID && e.TaskID == t.ID &&
		e.ProjectID == *t.ProjectID && e.ReviewReplan && e.terminal() && e.Observation == "confirmed"
}

func reviewReplanIdle(q *Request, t db.Task) error {
	if blocked, err := waitReason(q, t.ID); err != nil || blocked != "" {
		if err != nil {
			return err
		}
		return fail(409, "The task has an unresolved "+blocked)
	}
	if active, err := q.db().TaskReviewReplanActiveWork(q.ctx(), &t.ID); err != nil || active {
		if err != nil {
			return err
		}
		return fail(409, "Task work is still active")
	}
	return nil
}

func offerReviewReplanRestart(q *Request, t db.Task, p db.Problem, r reviewReplan) error {
	if r.RestartState == replanRestartAvailable {
		return nil
	}
	owner, err := newProblemOwner(q, deref(t.ProjectID))
	if err != nil {
		return err
	}
	r.RestartState = replanRestartAvailable
	if err := reviewReplanSave(q, p, r); err != nil {
		return err
	}
	return q.db().ReviewReplanRecoveryCard(q.ctx(), db.ReviewReplanRecoveryCardParams{
		ID: p.ID, OwnerBotID: owner, Phase: "new", Wake: true,
		Text: "Review replan ended without a proposal on " + firstString(deref(t.Code), t.ID) + replanBlockerSuffix(r),
		Note: "Restart replan with problem_recover action restart_replan. See problem_get for current eligibility.",
	})
}

func reviewReplanRestartReady(q *Request, p db.Problem, t db.Task, r reviewReplan) error {
	bot, _ := problemCaller(q)
	duty, err := recoveryDutyCaller(q, p, bot)
	if err != nil {
		return err
	}
	if duty {
		if active, err := botUnpaused(q, bot); err != nil || !active {
			if err != nil {
				return err
			}
			return fail(403, "The assigned duty bot is paused")
		}
	} else if bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, deref(p.ProjectID)) {
		// A project operator may act through their own local agent; only another bot's run is refused.
		return recoveryAuthorityRefusal(restartReviewReplan)
	}
	e, err := executionMaybe(q, r.ExecutionID)
	if err != nil {
		return err
	}
	if r.RestartState != replanRestartAvailable || !reviewReplanCanRestart(t, p, r, e) {
		return fail(409, "The Problem no longer has a replan awaiting restart")
	}
	return reviewReplanIdle(q, t)
}

func reviewReplanRestartEligibility(q *Request, p db.Problem) (*contract.ProblemRecoveryEligibility, error) {
	var r reviewReplan
	if err := json.Unmarshal(p.Data, &r); err != nil {
		return nil, err
	}
	if r.AdoptState == replanAdoptAvailable {
		t, err := taskLoad(q, r.TaskID)
		if err != nil {
			return nil, err
		}
		action := contract.ProblemRecoveryAction{Action: adoptReplanBranch, Status: "eligible"}
		var refusal *HTTPError
		if err := replanAdoptReady(q, p, t, r); errors.As(err, &refusal) && refusal.Code < 500 {
			action.Status, action.Reason = "blocked", &refusal.Msg
		} else if err != nil {
			return nil, err
		}
		return &contract.ProblemRecoveryEligibility{State: "current", Actions: []contract.ProblemRecoveryAction{action}}, nil
	}
	if r.RestartState != replanRestartAvailable {
		return nil, nil
	}
	t, err := taskLoad(q, r.TaskID)
	if err != nil {
		return nil, err
	}
	action := contract.ProblemRecoveryAction{Action: restartReviewReplan, Status: "eligible"}
	var refusal *HTTPError
	if err := reviewReplanRestartReady(q, p, t, r); errors.As(err, &refusal) && refusal.Code < 500 {
		action.Status, action.Reason = "blocked", &refusal.Msg
	} else if err != nil {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: "current", Actions: []contract.ProblemRecoveryAction{action}}, nil
}

func restartReviewReplanOp(q *Request, p db.Problem, reason string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	if !isReviewReplanProblem(p) {
		return out, fail(409, "Expected a review replan Problem")
	}
	bot, _ := problemCaller(q)
	if bot != "" {
		if err := kitLock(q, "bot:"+bot); err != nil {
			return out, err
		}
	}
	taskID := jsonPathString(p.Data, "taskId")
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return out, err
	}
	p, err := problemFindLocked(q, p.ID)
	if err != nil {
		return out, err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return out, err
	}
	var r reviewReplan
	if err := json.Unmarshal(p.Data, &r); err != nil {
		return out, err
	}
	if err := reviewReplanRestartReady(q, p, t, r); err != nil {
		return out, err
	}
	r.RestartState = replanRestartPending
	r.PersonDecision, r.DecidedBy = decidesReplan(q)
	if err := reviewReplanSave(q, p, r); err != nil {
		return out, err
	}
	if err := q.db().ReviewReplanRecoveryCard(q.ctx(), db.ReviewReplanRecoveryCardParams{
		ID: p.ID, Phase: "working", Text: "Fleet is restarting the review replan on " + firstString(deref(t.Code), t.ID) + ".",
	}); err != nil {
		return out, err
	}
	if err := audit(q, "task:"+t.ID, "review-replan-restart", nil, r.ExecutionID, auditExtra{
		ProjectID: t.ProjectID, Reason: problemCode(p.Seq) + " · " + reason,
	}); err != nil {
		return out, err
	}
	if err := wakeTask(q, t.ID); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

// A start refused by placement is a technical blocker for project duty, not a scope question.
func replanBlockerSuffix(r reviewReplan) string {
	if r.StartBlocker == "" {
		return ""
	}
	return ". Technical blocker: the replan start was never handed out. " + r.StartBlocker
}

// offerReplanBranchAdoption: the open PR's branch has no writer conversation
// Fleet can continue (an adopted PR, another task's branch, a deleted or
// unauthorized conversation). A technical blocker for project duty, never an
// owner question: duty may start a fresh writer on the branch; the PR stays open.
func offerReplanBranchAdoption(q *Request, t db.Task, p db.Problem, r *reviewReplan, blocker string) error {
	if r.AdoptState == replanAdoptAvailable && r.AdoptBlocker == blocker {
		return nil
	}
	owner, err := newProblemOwner(q, deref(t.ProjectID))
	if err != nil {
		return err
	}
	r.AdoptState, r.AdoptBlocker = replanAdoptAvailable, blocker
	if err := reviewReplanSave(q, p, *r); err != nil {
		return err
	}
	return q.db().ReviewReplanRecoveryCard(q.ctx(), db.ReviewReplanRecoveryCardParams{
		ID: p.ID, OwnerBotID: owner, Phase: "new", Wake: true,
		Text: "Narrow replan on " + firstString(deref(t.Code), t.ID) + " keeps " + firstString(r.Change.PRURL, fmt.Sprintf("#%d", r.Change.PRNumber)) +
			" open, but " + blocker + ". Technical blocker.",
		Note: "Start a fresh writer on the open PR's branch with problem_recover action adopt_branch. See problem_get for current eligibility.",
	})
}

func replanAdoptReady(q *Request, p db.Problem, t db.Task, r reviewReplan) error {
	bot, _ := problemCaller(q)
	duty, err := recoveryDutyCaller(q, p, bot)
	if err != nil {
		return err
	}
	if duty {
		if active, err := botUnpaused(q, bot); err != nil || !active {
			if err != nil {
				return err
			}
			return fail(403, "The assigned duty bot is paused")
		}
	} else if bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, deref(p.ProjectID)) {
		return recoveryAuthorityRefusal(adoptReplanBranch)
	}
	if p.State != "open" || r.AdoptState != replanAdoptAvailable || r.Finished || r.AppliedAt == nil ||
		t.State != db.TaskStateWaiting || deref(t.WaitReason) != awaitingReviewReplan || t.HeldBy != nil {
		return fail(409, "The Problem no longer has an open PR awaiting a writer")
	}
	return reviewReplanIdle(q, t)
}

func adoptReplanBranchOp(q *Request, p db.Problem, reason string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	if !isReviewReplanProblem(p) {
		return out, fail(409, "Expected a review replan Problem")
	}
	bot, _ := problemCaller(q)
	if bot != "" {
		if err := kitLock(q, "bot:"+bot); err != nil {
			return out, err
		}
	}
	taskID := jsonPathString(p.Data, "taskId")
	if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
		return out, err
	}
	p, err := problemFindLocked(q, p.ID)
	if err != nil {
		return out, err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return out, err
	}
	var r reviewReplan
	if err := json.Unmarshal(p.Data, &r); err != nil {
		return out, err
	}
	if err := replanAdoptReady(q, p, t, r); err != nil {
		return out, err
	}
	r.AdoptState = replanAdoptPending
	r.PersonDecision, r.DecidedBy = decidesReplan(q)
	if err := reviewReplanSave(q, p, r); err != nil {
		return out, err
	}
	if err := q.db().ReviewReplanRecoveryCard(q.ctx(), db.ReviewReplanRecoveryCardParams{
		ID: p.ID, Phase: "working", Text: "Fleet is starting a writer on the open PR's branch for " + firstString(deref(t.Code), t.ID) + ".",
	}); err != nil {
		return out, err
	}
	if err := audit(q, "task:"+t.ID, "review-replan-adopt-branch-requested", nil, r.Change.PRURL, auditExtra{
		ProjectID: t.ProjectID, Reason: problemCode(p.Seq) + " · " + reason,
	}); err != nil {
		return out, err
	}
	if err := personLetsTaskGo(q, t.ID, t.ProjectID, adoptReplanBranch); err != nil {
		return out, err
	}
	if err := wakeTask(q, t.ID); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

// reopenedReplan: the task's last review replan finished after Fleet retired its
// PR (an earlier release closed the PR on Narrow), and that same PR is open again
// on its recorded branch. The replan's approved scope still applies to it.
func reopenedReplan(q *Request, t db.Task) (db.Problem, reviewReplan, bool, error) {
	p, r, err := reviewReplanLoad(q, t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, r, false, nil
	}
	if err != nil {
		return p, r, false, err
	}
	c := r.Change
	if !r.Finished || r.AppliedAt == nil || r.TaskID != t.ID || c.ClosedAt == "" || c.AppliedAction == reviewConvergenceCancel ||
		c.PRNumber == 0 || c.PRBranch == "" || deref(p.ProjectID) != deref(t.ProjectID) {
		return p, r, false, nil
	}
	pr, open, err := liveReviewConvergencePR(q, t.ID, deref(t.ProjectID))
	if err != nil || !open {
		return p, r, false, err
	}
	same := pr.Provider == c.PRProvider && strings.EqualFold(pr.Host, c.PRHost) && strings.EqualFold(pr.Repo, c.PRRepo) &&
		pr.Number == c.PRNumber && pr.Branch == c.PRBranch
	return p, r, same, nil
}

// reopenedReplanReady: the caller may restart the finished replan from the task
// recovery Problem p, and the task is parked outside its replan with no work.
func reopenedReplanReady(q *Request, p db.Problem, t db.Task) (db.Problem, reviewReplan, error) {
	bot, _ := problemCaller(q)
	duty, err := recoveryDutyCaller(q, p, bot)
	if err != nil {
		return db.Problem{}, reviewReplan{}, err
	}
	if duty {
		if active, err := botUnpaused(q, bot); err != nil || !active {
			if err != nil {
				return db.Problem{}, reviewReplan{}, err
			}
			return db.Problem{}, reviewReplan{}, fail(403, "The assigned duty bot is paused")
		}
	} else if bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, deref(p.ProjectID)) {
		return db.Problem{}, reviewReplan{}, recoveryAuthorityRefusal(restartReviewReplan)
	}
	if p.State != "open" || p.Source != "task-recovery" || deref(p.ProjectID) != deref(t.ProjectID) ||
		!strings.HasPrefix(p.Cause, taskRecoveryCause(t.ID, "")) {
		return db.Problem{}, reviewReplan{}, fail(409, "The Problem is not this task's open recovery Problem")
	}
	if t.State != db.TaskStateWaiting || deref(t.WaitReason) == awaitingReviewReplan || t.HeldBy != nil {
		return db.Problem{}, reviewReplan{}, fail(409, "The task is not waiting outside its review replan")
	}
	if taskStopped(t) {
		return db.Problem{}, reviewReplan{}, errOutsideTaskTurn
	}
	rp, r, ok, err := reopenedReplan(q, t)
	if err != nil {
		return db.Problem{}, reviewReplan{}, err
	}
	if !ok {
		return db.Problem{}, reviewReplan{}, fail(409, "No finished review replan has its retired pull request open again")
	}
	return rp, r, reviewReplanIdle(q, t)
}

// reopenedReplanEligibility: the restart_replan action a task recovery Problem
// lists when its task's finished replan has its PR open again; nil otherwise.
func reopenedReplanEligibility(q *Request, p db.Problem, t db.Task) (*contract.ProblemRecoveryAction, error) {
	if _, _, ok, err := reopenedReplan(q, t); err != nil || !ok {
		return nil, err
	}
	action := contract.ProblemRecoveryAction{Action: restartReviewReplan, Status: "eligible"}
	var refusal *HTTPError
	if _, _, err := reopenedReplanReady(q, p, t); errors.As(err, &refusal) && refusal.Code < 500 {
		action.Status, action.Reason = "blocked", &refusal.Msg
	} else if err != nil {
		return nil, err
	}
	return &action, nil
}

type reopenedReplanAudit struct {
	ReplanProblemID string `json:"replanProblemId"`
	PRURL           string `json:"prUrl,omitempty"`
	RetiredAt       string `json:"retiredAt"`
}

// restartReopenedReplanOp reopens the finished replan, clears its retirement
// record and puts the task back in review replan. The wake then continues the
// PR's branch under the scope already approved; no owner question is asked.
func restartReopenedReplanOp(q *Request, p db.Problem, reason string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	bot, _ := problemCaller(q)
	if bot != "" {
		if err := kitLock(q, "bot:"+bot); err != nil {
			return out, err
		}
	}
	var evidence struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(p.Data, &evidence) != nil || evidence.TaskID == "" {
		return out, fail(409, "The Problem names no task")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), evidence.TaskID); err != nil {
		return out, err
	}
	p, err := problemFindLocked(q, p.ID)
	if err != nil {
		return out, err
	}
	t, err := taskLoad(q, evidence.TaskID)
	if err != nil {
		return out, err
	}
	rp, r, err := reopenedReplanReady(q, p, t)
	if err != nil {
		return out, err
	}
	closedAt := r.Change.ClosedAt
	r.Finished = false
	r.PersonDecision, r.DecidedBy = decidesReplan(q)
	r.Change.ClosedAt, r.Change.CloseRequestID, r.Change.ClosePending, r.Change.CloseError = "", "", false, ""
	r.Change.CloseAdmissionError, r.Change.CloseAdmissionAttempts, r.Change.CloseRetryAt, r.Change.CloseRefusals = "", 0, 0, 0
	r.RestartState, r.AdoptState, r.AdoptBlocker = "", "", ""
	data, err := problemData(reviewReplanSource, Problem{Cause: rp.Cause, Data: r})
	if err != nil {
		return out, err
	}
	if err := problemReopen(q, db.ProblemReopenParams{ID: rp.ID, Text: rp.Text, Data: data, Severity: rp.Severity}); err != nil {
		return out, err
	}
	if _, err := taskTransition(q, t.ID, "blocked", awaitingReviewReplan); err != nil {
		return out, err
	}
	if err := audit(q, "task:"+t.ID, "review-replan-reopened-pr-restart", nil, reopenedReplanAudit{
		ReplanProblemID: rp.ID, PRURL: r.Change.PRURL, RetiredAt: closedAt,
	}, auditExtra{ProjectID: t.ProjectID, Reason: problemCode(p.Seq) + " · " + reason}); err != nil {
		return out, err
	}
	if err := reviewReplanNote(q, rp, "Reopened: "+firstString(r.Change.PRURL, fmt.Sprintf("#%d", r.Change.PRNumber))+
		" is open again, so the replan continues its branch under the approved scope ("+problemCode(p.Seq)+")."); err != nil {
		return out, err
	}
	if err := wakeTask(q, t.ID); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

// wakeParkedReviewReplan gives a task waiting in review replan one reconcile
// wake at coordinator start when no wake is queued, so a continuation a new
// release can take does not wait for an unrelated event.
func wakeParkedReviewReplan(q *Request, id string) error {
	t, err := taskLoad(q, id)
	if err != nil || t.State != db.TaskStateWaiting || deref(t.WaitReason) != awaitingReviewReplan || t.HeldBy != nil {
		return err
	}
	w, err := q.db().TaskWakeGet(q.ctx(), "task:"+id)
	if err == nil && w.Disposition == nil {
		return nil // a wake is already queued
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return wakeTask(q, id)
}
