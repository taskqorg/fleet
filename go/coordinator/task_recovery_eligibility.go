package main

import (
	"errors"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var errRecoveryDeliveryPending = fail(409, "The task's delivery is still pending")

// The recovery read shares the recovery policy in a read-only snapshot. Apply still
// rechecks under its locks and performs the normal admission and transitions.
func problemRecoveryEligibility(q *Request, p db.Problem, r *contract.ProblemGetRequest) (*contract.ProblemRecoveryEligibility, error) {
	bot, _ := problemCaller(q)
	actions := []string{"retry", "offer", "complete_with_gap", "fail"}
	operator := false
	if assignedRecoveryBot(q, p, bot) {
		if err := checkRecoveryDuty(q, p, bot); err != nil {
			return recoveryEligibilityRefusal("unauthorized", err)
		}
		actions = append(actions, "supersede")
	} else {
		allowed, err := recoveryOperatorAllowed(q, p, true)
		if err != nil || !allowed {
			return nil, err
		}
		operator = bot == ""
		if !mayEditProject(q) {
			actions = []string{"retry"}
		}
	}
	t, latest, kind, err := recoveryTarget(q, p, false)
	if err != nil {
		state := "stale"
		if p.State == "closed" {
			state = "closed"
		}
		return recoveryEligibilityRefusal(state, err)
	}
	closedProblem := isClosedChangeProblem(p, kind)
	operatorRetry := operator && (operatorMayExtendRecovery(t, kind) || closedProblem)
	evaluated, err := evaluateRecoveryActions(q, p, t, latest, kind, actions, operator, operatorRetry,
		strings.TrimSpace(deref(r.SourceTaskId)), strings.TrimSpace(deref(r.PrUrl)), "", &recoveryReadinessCache{})
	if err != nil {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: "current", Actions: evaluated}, nil
}

func evaluateRecoveryActions(q *Request, p db.Problem, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, actions []string, operator, operatorRetry bool, sourceID, prURL, ignoreQuestion string, cache *recoveryReadinessCache) ([]contract.ProblemRecoveryAction, error) {
	closedProblem := isClosedChangeProblem(p, kind)
	out := make([]contract.ProblemRecoveryAction, 0, len(actions))
	for _, action := range actions {
		item := contract.ProblemRecoveryAction{Action: action, Status: "eligible"}
		ignoreQuestionID := ignoreQuestion
		if action == "retry" && closedProblem {
			if qid, qerr := closedChangeProblemQuestionID(q, p); qerr == nil {
				ignoreQuestionID = qid
			}
		}
		err := recoveryControlReadyWithCache(q, t, latest, kind, action, false, operator, ignoreQuestionID, cache)
		if err == nil {
			switch action {
			case "retry":
				err = previewTaskRecoveryRetryFor(q, t, latest, kind, operatorRetry, closedProblem)
			case "offer":
				humanOperator := operator && checkHumanAcceptance(q, t, "", true) == nil
				err = previewTaskRecoveryOffer(q, t, latest, humanOperator)
			case "complete_with_gap":
				_, err = planRecoveryDeliveredGap(q, t)
			case "supersede":
				if sourceID == "" || prURL == "" {
					item.Status, item.Reason = "needs_input", ptr(recoverySupersedeInputs)
				} else {
					_, _, err = recoverySupersession(q, t, latest, sourceID, prURL)
				}
			}
		}
		if err != nil {
			var refusal *HTTPError
			if !errors.As(err, &refusal) || refusal.Code >= 500 {
				return nil, err
			}
			item.Status, item.Reason = "blocked", &refusal.Msg
			switch err {
			case errRecoveryDeliveryPending, errAcceptanceDeliveryProof, errAcceptanceLiveCheckProof,
				errRequiredRecoveryLiveCheck, errRequiredRecoverySiblingProof, errRequiredRecoverySiblingLiveCheck, errRequiredRecoverySiblingRollout:
				item.Status = "needs_evidence"
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// evaluateTaskRecoveryAllBlocked checks a current task-recovery Problem (under system scope) and returns
// its evaluated actions when every action is blocked or needs_evidence (zero eligible actions).
func evaluateTaskRecoveryAllBlocked(q *Request, p db.Problem) ([]contract.ProblemRecoveryAction, bool, error) {
	if p.Source != "task-recovery" || p.State != "open" {
		return nil, false, nil
	}
	t, latest, kind, err := recoveryTarget(q, p, false)
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return nil, false, nil
		}
		return nil, false, err
	}
	actions, err := evaluateRecoveryActions(q, p, t, latest, kind, []string{"retry", "offer", "complete_with_gap", "fail"}, false, false, "", "", "", nil)
	if err != nil {
		return nil, false, err
	}
	if len(actions) == 0 {
		return nil, false, nil
	}
	for _, a := range actions {
		if a.Status != "blocked" && a.Status != "needs_evidence" {
			return nil, false, nil
		}
	}
	return actions, true, nil
}

func problemRecoveryRetryEligible(q *Request, p db.Problem) bool {
	if p.Source != "task-recovery" || p.State != "open" {
		return false
	}
	allowed, err := recoveryOperatorAllowed(q, p, true)
	if err != nil || !allowed {
		return false
	}
	t, latest, kind, err := recoveryTarget(q, p, false)
	if err != nil {
		return false
	}
	closedProblem := isClosedChangeProblem(p, kind)
	operatorRetry := operatorMayExtendRecovery(t, kind) || closedProblem
	actions, err := evaluateRecoveryActions(q, p, t, latest, kind, []string{"retry"}, true, operatorRetry, "", "", "", nil)
	return err == nil && len(actions) == 1 && actions[0].Status == "eligible"
}

func recoveryEligibilityRefusal(state string, err error) (*contract.ProblemRecoveryEligibility, error) {
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code >= 500 {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: state, Reason: &refusal.Msg}, nil
}

func previewTaskRecoveryRetry(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, operatorRetry bool) error {
	return previewTaskRecoveryRetryFor(q, t, latest, kind, operatorRetry, false)
}

func previewTaskRecoveryRetryFor(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, operatorRetry, closedProblem bool) error {
	s, err := taskRecoveryRetrySessionFor(q, t, latest, kind, false, true, operatorRetry, closedProblem)
	if err != nil {
		return err
	}
	if !operatorRetry {
		r, err := q.db().TaskRecoveryGet(q.ctx(), t.ID)
		if err == nil {
			progress, err := q.db().TaskRecoveryProgress(q.ctx(), &t.ID)
			if err != nil {
				return err
			}
			if stop := recoveryBudgetStopReason(r, progress); stop != "" {
				return fail(409, stop)
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	if busy, err := taskSessionBusy(q, s.ID); err != nil {
		return err
	} else if busy {
		return fail(409, "The task session is busy")
	}
	return nil
}

func previewTaskRecoveryOffer(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, operator bool) error {
	offer, err := planTaskRecoveryOffer(q, t, latest, operator)
	if err != nil || offer.existing.ID != "" || !offer.task.AutoAccept {
		return err
	}
	// The apply path withdraws ancillary offers before checking which remaining
	// offers require an explicit answer. The read evaluates the same set.
	unsupported, err := q.db().TaskUnsupportedAcceptanceOffers(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	ignored := make(map[string]bool, len(unsupported))
	for _, row := range unsupported {
		ignored[row.ID] = true
	}
	for _, row := range open {
		if !ignored[row.ID] {
			if err := automaticOfferMaySupersede(row.Data); err != nil {
				return err
			}
		}
	}
	if t.State == db.TaskStateWaiting && !taskCanReviewResult(t) {
		return fail(409, "Task is still blocked")
	}
	return nil
}
