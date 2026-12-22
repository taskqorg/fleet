package main

import (
	"encoding/json"
	"errors"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// replaceRejectedTaskResume runs under the terminal receipt's task, session and execution locks.
// The retained rejection proves the request never reached the turn: Codex refused thread/resume and Fleet wrote no
// turn/start, so the app-server had nothing to run. The bundled close proves that the old writer is gone (no cleanup
// doubt, no owned process left). It does not need stdout EOF: on a pre-turn refusal the executor stops reading stdout
// right after protocol.failed and closes the harness input, so it reports stdoutClosed false (executor_process.go
// readStdout, worker.go). Output Codex wrote after the refusal can hold no turn.
func replaceRejectedTaskResume(q *Request, e *agentExecution, c *agentCommand, closeEvent *contract.HostEvent) (bool, error) {
	if closeEvent == nil || e.Dispatch == nil || isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) ||
		deref(agentView[contract.StartPayload](c.Payload).NativeSessionId) == "" {
		return false, nil
	}
	var closed contract.ProcessClosed
	if err := json.Unmarshal(closeEvent.Data, &closed); err != nil || closed.CleanupUnknown ||
		closed.TurnCompleted == nil || *closed.TurnCompleted ||
		closed.ObservedOwnedProcessesRemaining == nil || *closed.ObservedOwnedProcessesRemaining {
		return false, nil
	}
	id, err := q.db().ExecutionTaskOf(q.ctx(), e.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || id == nil {
		return false, err
	}
	rejected, err := q.db().TaskResumeRejectedBeforeTurn(q.ctx(), db.TaskResumeRejectedBeforeTurnParams{
		ExecutionID: e.ID, CommandID: c.ID, CloseSeq: closeEvent.Seq,
	})
	if err != nil || !isTrue(rejected) {
		return false, err
	}
	t, err := taskLoad(q, *id)
	if err != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return false, err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || latest.ID != e.ID {
		return false, err
	}
	if retired, err := designRetiredSession(q, t, e.SessionID); err != nil || retired {
		return false, err
	}
	if blocked, err := waitReason(q, *id); err != nil || blocked != "" {
		return false, err
	}
	if _, err := checkTaskContinuationSession(q, t, e, false, false); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return false, taskRecoveryProblem(q, t, e.ID, e.SessionID, refusal.Msg, recoveryContinuationBlocked)
		}
		return false, err
	}
	if err := exec(q, "SAVEPOINT native_resume_replacement"); err != nil {
		return false, err
	}
	if err := forgetRejectedNative(q, e.ID, true); err != nil {
		return false, err
	}
	if err := q.db().ExecutionMarkNativeLaunchRejected(q.ctx(), e.ID); err != nil {
		return false, err
	}
	s, err := sessionLocked(q, e.SessionID)
	if err != nil {
		return false, err
	}
	var payload map[string]json.RawMessage
	if len(e.Dispatch.Payload) > 0 {
		if err := json.Unmarshal(e.Dispatch.Payload, &payload); err != nil {
			return false, err
		}
	}
	next, err := agentEnqueue(q, &s, e.Dispatch.Input, "native-reset:"+e.ID, payload,
		rawObject{"nativeResumeOf": jsonBytes(e.ID)}, deref(e.Dispatch.Host), &agentProvenance{Source: "wake", AutomationSource: "native-resume"})
	if err != nil {
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code >= 500 {
			return false, err
		}
		if err := exec(q, "ROLLBACK TO SAVEPOINT native_resume_replacement"); err != nil {
			return false, err
		}
		if err := exec(q, "RELEASE SAVEPOINT native_resume_replacement"); err != nil {
			return false, err
		}
		return false, taskRecoveryProblem(q, t, e.ID, e.SessionID, refusal.Msg, recoveryContinuationBlocked)
	}
	if err := exec(q, "RELEASE SAVEPOINT native_resume_replacement"); err != nil {
		return false, err
	}
	// Move the existing counters and lease to the replacement. No new recovery or verification attempt is admitted.
	if err := q.db().TaskResumeReplaceRecovery(q.ctx(), db.TaskResumeReplaceRecoveryParams{Replacement: next.ID, TaskID: *id, Rejected: e.ID}); err != nil {
		return false, err
	}
	if err := q.db().TaskResumeReplaceVerification(q.ctx(), db.TaskResumeReplaceVerificationParams{Replacement: next.ID, TaskID: *id, Rejected: e.ID}); err != nil {
		return false, err
	}
	e.ResumeReplacedBy = next.ID
	e.rest["nativeLaunchRejected"] = jsonBytes(true) // the caller writes e again
	return true, nil
}
