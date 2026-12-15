package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"fleet/contract"
	"fleet/coordinator/db"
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
		!r.Finished && !r.Escalated && r.RestartState != replanRestartPending && r.AppliedAt == nil && r.Proposal == nil &&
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
	if err := wakeTask(q, t.ID); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}
