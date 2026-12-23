package main

import (
	"errors"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Execution age (state deadlines, S3). Clocks start no earlier than the
// coordinator's start (limitClockStart) and one pass opens at most
// limitPassCap new age stalls. A live run no longer hides its task:
// a run placed on a host that sends no event within executionHandoffLimit is
// a handoff stall, and a running run with no event for executionSilentLimit
// (both in state_limits.go)
// is a silent stall. Only the handoff stall cancels anything, and only a run
// that never started; a silent run is reported to the stall ladder and never
// stopped by Fleet.
const (
	handoffStall       = "handoff"
	silentStall        = "silent"
	deliveryProofStall = "delivery_proof"
	handoffLimitStop   = "handoff-limit"
	handoffRetry       = "stall-retry-handoff"
)

func taskStallSignalParams(now time.Time, taskID *string) db.TaskStallSignalsParams {
	return db.TaskStallSignalsParams{NowAt: tsOf(&now), TaskID: taskID, Started: tsOf(&coordinatorStart),
		HandoffSecs: executionHandoffLimit.Seconds(), SilentSecs: executionSilentLimit.Seconds(),
		QuestionSecs: questionStallLimit.Seconds(), DeliveryProofSecs: deliveryProofStallLimit.Seconds()}
}

func executionStartHandout(q *Request, e *agentExecution, now time.Time) (*contract.ExecutionStartHandout, error) {
	if e.State != "preparing" || e.HostID == nil {
		return nil, nil
	}
	starts, err := executionUnhandedStarts(q, []string{e.ID})
	if err != nil || len(starts) == 0 {
		return nil, err
	}
	cmd := starts[0]
	placedAt := cmd.PlacedAt.Time
	clockStart := placedAt
	if coordinatorStart.After(clockStart) {
		clockStart = coordinatorStart
	}
	recorded := firstString(deref(cmd.StopDetail), e.WaitDetail)
	return &contract.ExecutionStartHandout{
		HostId: *e.HostID, Since: placedAt.UTC().Format(time.RFC3339Nano),
		Stalled: cmd.Status == "stopped" || !now.Before(clockStart.Add(executionHandoffLimit)),
		Reason:  firstString(viewerWait(q, recorded, db.WorkStallsViewRow{HostID: *e.HostID, WaitDetail: e.WaitDetail}, cmd), "Fleet has no recorded hand-out blocker."),
	}, nil
}

// Commands can lack a project even when the caller can see the execution.
// Accept only execution IDs already read in the caller's scope.
func executionUnhandedStarts(q *Request, ids []string) ([]db.ExecutionUnhandedStartsRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return unscoped(q, func() ([]db.ExecutionUnhandedStartsRow, error) {
		return q.db().ExecutionUnhandedStarts(q.ctx(), db.ExecutionUnhandedStartsParams{
			ExecutionIds: ids, CoordinatorStarted: tsOf(&coordinatorStart),
		})
	})
}

// settleHandoffExpiry cancels a placed run that sent no event within its
// handoff limit and, once the cancellation is confirmed, retries the task once
// per session. It answers whether a retry was admitted and the refusal that
// the stall carries to its next actor otherwise.
var errHandoffPlacementChanged = errors.New("handoff placement changed before expiry settlement")

func settleHandoffExpiry(q *Request, s db.TaskStallSignalsRow, now time.Time) (bool, string, error) {
	run, err := executionMaybe(q, s.ExecutionID)
	if err != nil || run == nil {
		return false, "", err
	}
	// Retry admission locks the session before the task and execution.
	if run.SessionID != "" {
		if err := kitLock(q, "session:"+run.SessionID); err != nil {
			return false, "", err
		}
	}
	// The pass's earlier signal may refer to a placement taken back on Pause, or to a different
	// placement of the same execution. Validate the exact clock under the locks shared by dispatch and poll.
	if err := lockExecutionTask(q, run.ID); err != nil {
		return false, "", err
	}
	if err := q.db().DispExecLock(q.ctx(), run.ID); err != nil {
		return false, "", err
	}
	current, err := workStallSignals(q, s.TaskID, now)
	if err != nil {
		return false, "", err
	}
	if len(current) == 0 || current[0].StallKind != handoffStall ||
		current[0].ExecutionID != s.ExecutionID || !current[0].Since.Time.Equal(s.Since.Time) {
		return false, "", errHandoffPlacementChanged
	}
	if run, err = executionMaybe(q, s.ExecutionID); err != nil || run == nil {
		return false, "", err
	}
	if !run.terminal() {
		if run.State != "preparing" || isTrue(run.StopRequested) {
			return false, "", nil
		}
		// Events reach Fleet through the host outbox, so a handed-out start
		// with no event may be running behind a stuck outbox. Only a start the
		// host never took is cancelled; a handed-out one is reported only.
		if err := cancelUnhandedStart(q, run.ID, handoffLimitStop); err != nil {
			return false, stallRetryRefusal(err), stallRetryError(err)
		}
		if run, err = executionMaybe(q, run.ID); err != nil || run == nil || !run.terminal() {
			return false, "", err
		}
	}
	if run.State != "cancelled" || run.unconfirmed() || run.AutomaticStop != handoffLimitStop || run.SessionID == "" {
		return false, "", nil
	}
	if refused, reason, err := retainedTaskRetryRefusal(q, s.TaskID, run.ID); err != nil || refused {
		return false, reason, err
	}
	seen, err := q.db().WorkStallRetrySeen(q.ctx(), db.WorkStallRetrySeenParams{
		Target: "task:" + s.TaskID, Field: handoffRetry, Signature: jsonBytes(run.SessionID),
	})
	if err != nil || seen {
		return false, "", err
	}
	t, err := taskLoad(q, s.TaskID)
	if err != nil {
		return false, "", err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && latest.ID != run.ID {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if _, err := retryTaskRecovery(q, t, latest, "stalled", "", ""); err != nil {
		refusal := stallRetryRefusal(err)
		if refusal != "" {
			return false, refusal, taskRecoveryProblem(q, t, run.ID, run.SessionID, refusal, recoveryRetryRefused)
		}
		return false, "", err
	}
	if err := audit(q, "task:"+t.ID, handoffRetry, nil, run.SessionID, auditExtra{ProjectID: t.ProjectID,
		Reason: "The run never started on its host within " + executionHandoffLimit.String()}); err != nil {
		return false, "", err
	}
	return true, "", clearSupersededTaskRecovery(q, t.ID)
}
