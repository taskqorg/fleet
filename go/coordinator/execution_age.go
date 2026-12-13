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
// (both in stateLimits, state_limits.go)
// is a silent stall. Only the handoff stall cancels anything, and only a run
// that never started; a silent run is reported to the stall ladder and never
// stopped by Fleet.
const (
	handoffStall     = "handoff"
	silentStall      = "silent"
	handoffLimitStop = "handoff-limit"
	handoffRetry     = "stall-retry-handoff"
)

func taskStallSignalParams(now time.Time, taskID *string) db.TaskStallSignalsParams {
	return db.TaskStallSignalsParams{NowAt: tsOf(&now), TaskID: taskID, Started: tsOf(&coordinatorStart),
		HandoffSecs: executionHandoffLimit.Seconds(), SilentSecs: executionSilentLimit.Seconds(),
		QuestionSecs: questionStallLimit.Seconds()}
}

func executionStartHandout(q *Request, e *agentExecution, now time.Time) (*contract.ExecutionStartHandout, error) {
	if e.State != "preparing" || e.HostID == nil {
		return nil, nil
	}
	// Commands can lack a project even when the caller can see the execution.
	// The caller has already resolved that exact execution under its own scope.
	cmd, err := unscoped(q, func() (db.ExecutionUnhandedStartRow, error) {
		return q.db().ExecutionUnhandedStart(q.ctx(), db.ExecutionUnhandedStartParams{
			ExecutionID: e.ID, CoordinatorStarted: tsOf(&coordinatorStart),
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	placedAt := cmd.PlacedAt.Time
	clockStart := placedAt
	if coordinatorStart.After(clockStart) {
		clockStart = coordinatorStart
	}
	return &contract.ExecutionStartHandout{
		HostId: *e.HostID, Since: placedAt.UTC().Format(time.RFC3339Nano),
		Stalled: cmd.Status == "stopped" || !now.Before(clockStart.Add(executionHandoffLimit)),
		Reason:  firstString(deref(cmd.StopDetail), e.WaitDetail, "Fleet has no recorded hand-out blocker."),
	}, nil
}

// settleHandoffExpiry cancels a placed run that sent no event within its
// handoff limit and, once the cancellation is confirmed, retries the task once
// per session. It answers whether a retry was admitted and the refusal that
// the stall carries to its next actor otherwise.
func settleHandoffExpiry(q *Request, s db.TaskStallSignalsRow) (bool, string, error) {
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
