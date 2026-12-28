package main

import (
	"errors"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const requestReviewAgain = "request_review_again"

func missingReviewReportProblem(p db.Problem) bool {
	data, _ := openObject(p.Data)
	run := rawText(data["executionId"])
	return p.Source == reviewResultQueue && run != "" && p.Cause == reviewResultCause(run) &&
		rawText(data["unstoredReportId"]) != ""
}

func reviewRetryEligibility(q *Request, p db.Problem) (*contract.ProblemRecoveryEligibility, error) {
	_, err := reviewRetryRequester(q, p)
	action := contract.ProblemRecoveryAction{Action: requestReviewAgain, Status: "eligible"}
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code < 500 {
		action.Status, action.Reason = "blocked", &refusal.Msg
	} else if err != nil {
		return nil, err
	}
	return &contract.ProblemRecoveryEligibility{State: "current", Actions: []contract.ProblemRecoveryAction{action}}, nil
}

func reviewRetryRequester(q *Request, p db.Problem) (string, error) {
	if !missingReviewReportProblem(p) || p.State != "open" {
		return "", fail(409, "Expected an open missing review report Problem")
	}
	bot, _ := problemCaller(q)
	project := deref(p.ProjectID)
	if duty, err := recoveryDutyCaller(q, p, bot); err != nil {
		return "", err
	} else if !duty && (bot != "" || !mayEditProject(q) || !mayAccessProjectID(q.person, project)) {
		return "", fail(403, "Only assigned duty or a project operator can request this review again")
	}
	data, _ := openObject(p.Data)
	run := rawText(data["executionId"])
	work, err := q.db().ReviewResultGet(q.ctx(), run)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (work.DeliveredAt == nil || work.ArtifactStored) {
		return "", fail(409, "The review result is available or its delivery has changed")
	}
	if err != nil {
		return "", err
	}
	execution, err := getExecution(q, run)
	if err != nil {
		return "", err
	}
	if !execution.terminal() || execution.SessionID != rawText(data["sessionId"]) {
		return "", fail(409, "The original review execution has changed")
	}
	report, err := q.db().ArtByID(q.ctx(), rawText(data["unstoredReportId"]))
	if err == nil && report.State == "stored" {
		return "", fail(409, "The original review report is now stored")
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	review, err := sessionMaybe(q, rawText(data["sessionId"]))
	if err != nil {
		return "", err
	}
	if review == nil || review.ProjectID != project || !detachedReview(review) ||
		review.CreatedBySessionID != rawText(data["requesterSessionId"]) {
		return "", fail(409, "The original review has no current requester")
	}
	superseded, err := reviewResultSuperseded(q, review, &execution)
	if err != nil {
		return "", err
	}
	if superseded {
		return "", fail(409, "The review was superseded by an applied replan")
	}
	requester, err := sessionMaybe(q, review.CreatedBySessionID)
	if err != nil {
		return "", err
	}
	if requester == nil || requester.ProjectID != project || requester.ArchivedAt != nil ||
		requester.PendingTransition != nil || requester.DirectorAccessRevokedAt != nil {
		return "", fail(409, "The original requester cannot continue in this project")
	}
	if !fullAccess(q.person) {
		if err := checkNewTurnAccess(q, *requester); err != nil {
			return "", err
		}
	}
	if ended, err := boardSessionParentTerminal(q, requester.ID); err != nil {
		return "", err
	} else if ended {
		return "", fail(409, "The requester's board work has ended")
	}
	if id := firstString(requester.DeliveryID, requester.TaskID); id != "" {
		task, err := taskLoad(q, id)
		if err != nil {
			return "", err
		}
		if !openTask[string(task.State)] || task.State == db.TaskStatePaused || task.HeldBy != nil {
			return "", fail(409, "The requesting task is held, paused or terminal")
		}
		if err := taskDesignAllowsSessionTurn(q, requester, id); err != nil {
			return "", err
		}
		blocked, err := q.db().TaskHasOpenDependency(q.ctx(), id)
		if err != nil || blocked {
			if err == nil {
				err = fail(409, "The requesting task has an open dependency")
			}
			return "", err
		}
		decision, err := q.db().TaskHasOpenBlockingQuestion(q.ctx(), &id)
		if err != nil || decision {
			if err == nil {
				err = fail(409, "The requesting task has an open decision")
			}
			return "", err
		}
	}
	return requester.ID, nil
}

func requestReviewAgainOp(q *Request, p db.Problem, reason string, takeover *string) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	if !missingReviewReportProblem(p) {
		return out, fail(409, "Expected a missing review report Problem")
	}
	data, _ := openObject(p.Data)
	locks, err := hostReceiptEntityLocks(q, rawText(data["executionId"]))
	if err != nil {
		return out, err
	}
	if err := kitLock(q, locks...); err != nil {
		return out, err
	}
	if _, err := sessionLocked(q, rawText(data["requesterSessionId"])); err != nil && !errors.Is(err, errNotFound) {
		return out, err
	}
	if id := rawText(data["taskId"]); id != "" {
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return out, err
		}
	}
	p, err = problemFindLocked(q, p.ID)
	if err != nil {
		return out, err
	}
	requester, err := reviewRetryRequester(q, p)
	if err != nil {
		return out, err
	}
	if err := checkProblemTakeover(q, p, takeover, false); err != nil {
		return out, err
	}
	if err := recordProblemTakeover(q, p, takeover, "recover", ""); err != nil {
		return out, err
	}
	defer sendsPersonDecision(q)()
	wake, err := agentSubmit(q, &contract.MessageSendRequest{
		SessionId: &requester, RequestId: ptr("review-retry:" + p.ID),
		Text: ptr("Fleet: " + problemCode(p.Seq) + " has no retained review report. Check current delivery and use ordinary review admission to request the review again if it is still needed."),
	}, "wake", fleetFor(q, fleetReview))
	if err != nil {
		return out, err
	}
	if wake.execution != nil {
		out.ExecutionId = &wake.execution.ID
	}
	if err := audit(q, "problem:"+p.ID, "recovery", nil, requestReviewAgain, auditExtra{ProjectID: p.ProjectID, Reason: reason}); err != nil {
		return out, err
	}
	if err := problemClose(q, p.Cause); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}
