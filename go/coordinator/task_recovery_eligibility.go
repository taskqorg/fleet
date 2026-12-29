package main

import (
	"errors"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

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
		if q.waitingBatch == nil || strings.TrimSpace(deref(r.SourceTaskId)) != "" || strings.TrimSpace(deref(r.PrUrl)) != "" {
			actions = append(actions, "supersede")
		}
		if p.HeldAt != nil {
			actions = []string{"retry"}
		}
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
	operatorRetry, err := recoveryOperatorRetry(q, operator, t, closedProblem)
	if err != nil {
		return nil, err
	}
	evaluated, err := evaluateRecoveryActions(q, p, t, latest, kind, actions, operator, operatorRetry,
		strings.TrimSpace(deref(r.SourceTaskId)), strings.TrimSpace(deref(r.PrUrl)), &recoveryReadinessCache{})
	if err != nil {
		return nil, err
	}
	if (r.Id != nil || r.Cause != nil) && recoveryActionsDeadEnd(evaluated) { // the waiting list reads many Problems and records none
		recordRecoveryDeadEnd(q, "eligibility_read", deref(t.ProjectID), t.ID, latest.ID, p.ID, p.Cause, "", evaluated)
	}
	return &contract.ProblemRecoveryEligibility{State: "current", Actions: evaluated}, nil
}

func evaluateRecoveryActions(q *Request, p db.Problem, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, actions []string, operator, operatorRetry bool, sourceID, prURL string, cache *recoveryReadinessCache) ([]contract.ProblemRecoveryAction, error) {
	return evaluateRecoveryActionsWith(q, p, t, latest, kind, actions, operator, operatorRetry, sourceID, prURL, cache, nil)
}

func evaluateRecoveryActionsWith(q *Request, p db.Problem, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, actions []string, operator, operatorRetry bool, sourceID, prURL string, cache *recoveryReadinessCache, check func(action string) error) ([]contract.ProblemRecoveryAction, error) {
	closedProblem := isClosedChangeProblem(p, kind)
	out := make([]contract.ProblemRecoveryAction, 0, len(actions))
	for _, action := range actions {
		item, err := evaluateOneRecoveryAction(q, p, t, latest, kind, action, operator, operatorRetry, closedProblem, sourceID, prURL, cache, check)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func evaluateOneRecoveryAction(q *Request, p db.Problem, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, action string, operator, operatorRetry, closedProblem bool, sourceID, prURL string, cache *recoveryReadinessCache, check func(action string) error) (contract.ProblemRecoveryAction, error) {
	item := contract.ProblemRecoveryAction{Action: action, Status: "eligible"}
	if action == "retry" {
		defer sendsPersonDecision(q)()
	}
	useSavepoint := q.tx != nil && (q.waitingBatch == nil || txWrites(q.tx))
	if useSavepoint {
		if err := exec(q, "SAVEPOINT recovery_action_eval"); err != nil {
			return item, err
		}
	}
	finishSavepoint := func(failed bool) error {
		if !useSavepoint {
			return nil
		}
		if failed {
			if rerr := exec(q, "ROLLBACK TO SAVEPOINT recovery_action_eval"); rerr != nil {
				return rerr
			}
		}
		return exec(q, "RELEASE SAVEPOINT recovery_action_eval")
	}
	var err error
	if check != nil {
		err = check(action)
	}
	if err == nil {
		err = recoveryControlReadyWithCache(q, t, latest, kind, action, false, operatorRetry, "", cache, false, nil)
	}
	if err == nil {
		switch action {
		case "retry":
			err = previewTaskRecoveryRetryFor(q, t, latest, kind, operatorRetry, closedProblem)
		case "offer":
			bot, _ := problemCaller(q)
			decides := (operator || bot != "" && !assignedRecoveryBot(q, p, bot)) && checkHumanAcceptance(q, t, "", true) == nil
			err = previewTaskRecoveryOffer(q, t, latest, decides)
		case "complete_with_gap":
			var plan deliveredGap
			if plan, err = planRecoveryDeliveredGapFor(q, t, cache); err == nil && unseenGap(plan.gap) {
				item.Reason = ptr(unseenRefusal().Error())
			}
		case "supersede":
			if sourceID == "" || prURL == "" {
				item.Status, item.Reason = "needs_input", ptr(recoverySupersedeInputs)
			} else {
				_, _, err = recoverySupersession(q, t, latest, sourceID, prURL)
			}
		}
	}
	if err == nil {
		if serr := finishSavepoint(false); serr != nil {
			return item, serr
		}
		return item, nil
	}
	var refusal *HTTPError
	isClientRefusal := errors.As(err, &refusal) && refusal.Code < 500
	if !isClientRefusal {
		if q.ctx().Err() != nil || retryable(err) {
			_ = finishSavepoint(true)
			return item, err
		}
		if serr := finishSavepoint(true); serr != nil {
			return item, serr
		}
		msg := err.Error()
		if refusal != nil && refusal.Msg != "" {
			msg = refusal.Msg
		}
		item.Status, item.Reason = "unknown", &msg
		return item, nil
	}
	if serr := finishSavepoint(false); serr != nil {
		return item, serr
	}
	item.Status, item.Reason = "blocked", &refusal.Msg
	switch {
	case action == "retry" && deliveryRefusalCode(refusal) == "unavailable_evidence":
		item.Status = "needs_repair"
	case errors.Is(err, errRecoveryDeliveryPending),
		errors.Is(err, errAcceptanceDeliveryProof),
		errors.Is(err, errAcceptanceLiveCheckProof),
		errors.Is(err, errRequiredRecoveryLiveCheck),
		errors.Is(err, errRequiredRecoverySiblingProof),
		errors.Is(err, errRequiredRecoverySiblingLiveCheck),
		errors.Is(err, errRequiredRecoverySiblingRollout),
		errors.Is(err, errRetainedResultReconciliation):
		item.Status = "needs_evidence"
		if _, pr, found, err := cache.loadProof(q, t); err == nil && found && action == "complete_with_gap" && openRecoveryDeliveryStage(contract.DeliveryStage(pr.Stage)) {
			item.Reason = ptr(refusal.Msg + ". Asking for the action reads the change once more from the forge")
		}
	}
	return item, nil
}

func recoveryActionsEligible(actions []contract.ProblemRecoveryAction) []string {
	var out []string
	for _, a := range actions {
		if a.Status == "eligible" {
			out = append(out, a.Action)
		}
	}
	return out
}

func recoveryActionsDeadEnd(actions []contract.ProblemRecoveryAction) bool {
	if len(actions) == 0 {
		return false
	}
	for _, a := range actions {
		if a.Status == "eligible" || a.Status == "unknown" {
			return false
		}
	}
	return true
}

func recoveryActionsHasUnknown(actions []contract.ProblemRecoveryAction) bool {
	for _, a := range actions {
		if a.Status == "unknown" {
			return true
		}
	}
	return false
}

func recordRecoveryDeadEnd(q *Request, source, projectID, taskID, executionID, problemID, cause, action string, actions []contract.ProblemRecoveryAction) {
	ctx := obs.WithRun(q.ctx(), obs.Run{
		ProjectID:   projectID,
		TaskID:      taskID,
		ExecutionID: executionID,
	})
	_, span := obs.Start(ctx, "problem.recovery.dead_end", obs.KindCheck)
	span.Set("fleet.recovery.source", source)
	if problemID != "" {
		span.Set("fleet.problem.id", problemID)
	}
	if cause != "" {
		span.Set("fleet.problem.cause", cause)
	}
	if action != "" {
		span.Set("fleet.recovery.action", action)
	}
	span.Set("fleet.recovery.actions", strconv.Itoa(len(actions)))
	span.End(nil)
}

func recordProblemRecoverRefusalDeadEnd(q *Request, p db.Problem, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, action string, duty, operator, operatorRetry bool, sourceID, prURL string) {
	actions := []string{"retry", "offer", "complete_with_gap", "fail"}
	if duty {
		actions = append(actions, "supersede")
	} else if !mayEditProject(q) {
		actions = []string{"retry"}
	}
	evaluated, err := evaluateRecoveryActions(q, p, t, latest, kind, actions, operator, operatorRetry, sourceID, prURL, &recoveryReadinessCache{})
	if err == nil && recoveryActionsDeadEnd(evaluated) {
		recordRecoveryDeadEnd(q, "problem_recover", deref(t.ProjectID), t.ID, latest.ID, p.ID, p.Cause, action, evaluated)
	}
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
	actions, err := evaluateRecoveryActions(q, p, t, latest, kind, []string{"retry", "offer", "complete_with_gap", "fail"}, false, false, "", "", nil)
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
	operatorRetry, err := recoveryOperatorRetry(q, true, t, closedProblem)
	if err != nil {
		return false
	}
	actions, err := evaluateRecoveryActions(q, p, t, latest, kind, []string{"retry"}, true, operatorRetry, "", "", nil)
	return err == nil && len(actions) == 1 && actions[0].Status == "eligible"
}

func recoveryEligibilityRefusal(state string, err error) (*contract.ProblemRecoveryEligibility, error) {
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code >= 500 {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: state, Reason: &refusal.Msg}, nil
}

func previewTaskRecoveryRetryFor(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, operatorRetry, closedProblem bool) error {
	if fresh, err := planReopenedInstalledWork(q, t, latest, operatorRetry); err != nil || fresh != nil {
		return err
	}
	s, err := taskRecoveryRetrySessionFor(q, t, latest, kind, false, true, operatorRetry, closedProblem)
	if err != nil {
		return err
	}
	if !operatorRetry {
		r, err := taskRecovery(q, t.ID)
		if err == nil {
			r, progress, err := effectiveTaskRecovery(q, r)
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
	var acceptanceLatest *db.TaskAcceptanceExecutionRow
	// The latest primary run already ranks first for ordinary acceptance
	// unless the acceptance ordering demotes it as never started.
	if !txWrites(q.tx) && latest.ID != "" && !latest.NeverStarted {
		acceptanceLatest = &latest
	}
	offer, err := planTaskRecoveryOffer(q, t, latest, operator, acceptanceLatest)
	if err != nil || offer.existing.ID != "" || !offer.task.AutoAccept {
		return err
	}
	// The apply path withdraws ancillary offers before checking which remaining
	// offers require an explicit answer. The read evaluates the same set.
	unsupported, err := q.db().TaskUnsupportedAcceptanceOffers(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	var open []db.TaskOpenAcceptancesRow
	if cached, ok := q.waitingBatch.taskOpenAcceptances(t.ID); ok {
		open = cached
	} else {
		open, err = q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
		if err != nil {
			return err
		}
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
