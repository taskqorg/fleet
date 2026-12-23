package main

import (
	"errors"
	"strings"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	lateStartReceiptReason = "The abandoned run's terminal start receipt arrived"
	reviewResultWake       = "wake:review-result:"
	lateStartReceiptWake   = "wake:receipt-restored:"
)

func lateStartReceiptCandidate(c agentCommand, status string) bool {
	if c.Kind != "start" || receiptRank[status] != 3 {
		return false
	}
	switch c.Status {
	case "accepted", "started", "unknown":
		return true
	case "pending":
		return isTrue(c.HandedOut)
	case "stopped":
		return isTrue(c.HandedOut) && (c.StopDetail == "abandoned" || c.StopDetail == "" && status == c.Status)
	case "completed", "failed":
		return status == c.Status
	}
	return false
}

func (e *agentExecution) restoredHistoryOnly() bool {
	return e.rest["receiptHistoryOnly"] != nil
}

// prepareLateStartReceipt runs under the execution's session and task fences.
// Stop only the automatic replacement for this loss, and only before handout.
func prepareLateStartReceipt(q *Request, e *agentExecution, c *agentCommand) error {
	if strings.HasPrefix(e.Error, "abandoned: reconciled (process_closed_no_receipt):") {
		e.rest["abandonedWithoutReceipt"] = jsonBytes(true)
	}
	e.StopRequested, e.StopDetail, e.Error, e.FinishedAt = e.TaskStopRequested, "", "", nil
	for _, key := range []string{"stopRequested", "stopDetail", "error", "finishedAt"} {
		delete(e.rest, key)
	}
	e.rest["receiptRestoredAt"] = jsonBytes(nowMs())
	closed, err := q.db().ReceiptProcessClosedAt(q.ctx(), db.ReceiptProcessClosedAtParams{ExecutionID: &e.ID, CommandID: c.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	start, _ := jsonAs[int64](e.StartedAt)
	if closed != nil && closed.UnixMilli() > 0 && closed.UnixMilli() >= start {
		e.FinishedAt = jsonBytes(closed.UnixMilli())
	}
	if e.TaskID != "" {
		t, err := taskLoad(q, e.TaskID)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if err == nil && openTask[string(t.State)] {
			replacement, err := q.db().TaskHostLossContinuation(q.ctx(), db.TaskHostLossContinuationParams{
				TaskID: t.ID, SessionID: e.SessionID, LostExecutionID: e.ID,
			})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if replacement != "" {
				if err := stopAutomaticTurnWithPolicy(q, replacement, false); err != nil {
					return err
				}
			}
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if latest.ID == e.ID {
				return closeAbandonedReceiptProblem(q, e)
			}
		}
		e.rest["receiptHistoryOnly"] = jsonBytes(true)
	}
	return closeAbandonedReceiptProblem(q, e)
}

func closeAbandonedReceiptProblem(q *Request, e *agentExecution) error {
	if e.TaskID == "" {
		return nil
	}
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(e.TaskID, "abandoned"))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || jsonPathString(p.Data, "executionId") != e.ID {
		return err
	}
	questions, err := q.db().ProblemQuestionIDs(q.ctx(), []string{p.ID})
	if err != nil {
		return err
	}
	for _, id := range questions {
		if err := withdrawLifecycleDecision(q, id, p.ProjectID, lateStartReceiptReason); err != nil {
			return err
		}
	}
	if err := problemsCloseIDs(q, []string{p.ID}, "cleared"); err != nil {
		return err
	}
	return audit(q, "problem:"+p.ID, "close", "open", "cleared",
		auditExtra{ProjectID: strPtr(e.ProjectID), Reason: lateStartReceiptReason})
}

// The receipt can confirm its own handoff but cannot take a newer turn's native
// binding or a handoff already assigned to that turn.
func restoreLateStartSession(q *Request, e *agentExecution, status string, captureNative bool) error {
	if e.SessionID == "" || e.restoredHistoryOnly() || status != "completed" || (!captureNative && e.HandoffID == "") {
		return nil
	}
	newer, err := q.db().ReceiptHasNewerSessionTurn(q.ctx(), e.ID)
	if err != nil || newer {
		return err
	}
	if captureNative {
		if err := agentCaptureNative(q, e, e.NativeSessionID); err != nil {
			return err
		}
	}
	if e.HandoffID == "" {
		return nil
	}
	h, err := handoffGet(q, e.HandoffID)
	if err != nil || h.ExecutionID != e.ID || (h.State != "pending" && h.State != "sent" && h.State != "unconfirmed") {
		return err
	}
	h.State = "delivered"
	if err := handoffPut(q, &h); err != nil {
		return err
	}
	s, err := sessionLocked(q, e.SessionID)
	if err != nil || s.PendingHandoffID != h.ID {
		return err
	}
	s.PendingHandoffID = ""
	return sessionPut(q, &s)
}

func notifyLateStartReceipt(q *Request, e *agentExecution, status string) error {
	if e.SessionID == "" {
		return nil
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil || s.CreatedBySessionID == "" {
		return err
	}
	if !detachedReview(&s) {
		return wakeRequester(q, &s, e, status, "", false)
	}
	reopened, err := q.db().ReviewResultReopen(q.ctx(), db.ReviewResultReopenParams{ExecutionID: e.ID, Status: status})
	if err != nil || reopened == 0 {
		return err
	}
	if err := kitSchedule(q, reviewResultQueue, e.ID, time.Now()); err != nil {
		return err
	}
	return kitNotify(q, reviewResultQueue)
}
