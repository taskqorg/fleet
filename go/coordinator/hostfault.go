package main

// Host faults (T-FLT-994): a start that fails before the agent runs, for a host or environment cause (git fetch,
// checkout, workspace, host files, readiness, executor start), moves the run to another host instead of failing it.
//
// The failed start becomes an attempt: a failed copy of the execution that keeps the start command and its events and
// carries data.hostFaultOf. It is marked replaced (data.resumeReplacedBy) and task_primary_attempt skips it, so it does
// not count against the task. The execution itself returns to the dispatch queue with no host.
//
// The marks are derived, not stored: a host is skipped for a task while the task has an attempt that failed on it and
// no run started on that host after the attempt ended ("a genuinely later successful preparation"). A mark blocks
// placement for hostFaultProbe, then lets one start through as the probe: its failure makes a fresh attempt. A replayed
// or stale receipt starts nothing, so it cannot clear a mark. One Problem per host and cause (dispatchStallsSet) names
// the tasks that wait on it.

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// hostFaultKind: the vocabulary cause of a pre-agent failure that belongs to the host or its environment; "" for any
// other failure (invalid input, a busy session, a forge permission, a subscription login stay failures).
func hostFaultKind(problem string) string {
	if !strings.HasPrefix(problem, "preparation failed") {
		return ""
	}
	if strings.HasPrefix(problem, "preparation failed: executor error before the harness started") ||
		strings.HasPrefix(problem, "preparation failed: harness did not start") ||
		strings.HasPrefix(problem, "preparation failed: workspace") {
		return "preparation"
	}
	f := contract.PlainCause(problem, problem)
	if f == nil {
		return ""
	}
	switch f.Cause {
	case "host-checkout", "host-remote", "host-not-ready", "host-files":
		return f.Cause
	}
	return ""
}

var hostFaultCause = regexp.MustCompile(`^host:([^:]+):preparation$`)

func hostFaultPlacementCause(host string) string { return "host:" + host + ":preparation" }

// requeueHostFault: the failed start of e (command c) becomes an attempt and e goes back to the queue. It reports
// whether it did; false leaves the receipt to its ordinary failure handling.
func (a *App) requeueHostFault(q *Request, e *agentExecution, c *agentCommand, reported string) (bool, error) {
	row, err := q.db().ExecutionByID(q.ctx(), e.ID)
	if err != nil {
		return false, err
	}
	if row.Kind != db.ExecutionKindAgentRun || row.StartedAt != nil || e.Dispatch == nil || deref(row.HostID) != c.HostID ||
		isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) || e.ResumeReplacedBy != "" {
		return false, nil
	}
	problem := firstString(deref(row.Problem), reported)
	cause := hostFaultKind(problem)
	if cause == "" {
		return false, nil
	}
	attempt := e.ID + ":attempt:" + newID()
	now := nowMs()
	if err := executionHostFaultAttempt(q, db.ExecutionHostFaultAttemptParams{
		AttemptID: attempt, Problem: problem, Cause: cause, FinishedAt: now, ExecutionID: e.ID}); err != nil {
		return false, err
	}
	// The attempt keeps the failed start and its events; the next host numbers its events from the start.
	if err := q.db().HostFaultMoveCommand(q.ctx(), db.HostFaultMoveCommandParams{AttemptID: attempt, CommandID: c.ID}); err != nil {
		return false, err
	}
	if err := q.db().HostFaultMoveEvents(q.ctx(), db.HostFaultMoveEventsParams{AttemptID: attempt, ExecutionID: e.ID}); err != nil {
		return false, err
	}
	d, err := executionGetAs[dispatchExecution](q, e.ID)
	if err != nil {
		return false, err
	}
	d.HostID, d.EffectiveAccount, d.HandoffPlacedAt, d.State = nil, nil, 0, "preparing"
	delete(d.rest, "effectiveAccount")
	if err := executionPut(q, &d); err != nil {
		return false, err
	}
	if err := q.db().HostFaultRequeued(q.ctx(), e.ID); err != nil {
		return false, err
	}
	if err := q.db().HostFaultMarkSeq(q.ctx(), db.HostFaultMarkSeqParams{ExecutionID: e.ID, AttemptID: attempt}); err != nil {
		return false, err
	}
	if err := audit(q, "execution:"+e.ID, "host-fault", nil, cause, auditExtra{ProjectID: strPtr(e.ProjectID),
		Reason: fmt.Sprintf("%s failed preparing; attempt %s: %s", c.HostID, attempt, problem)}); err != nil {
		return false, err
	}
	if failed, err := q.db().ExecutionByID(q.ctx(), attempt); err != nil {
		return false, err
	} else if err := ingestRunOutcome(q, failed); err != nil {
		return false, err
	}
	afterCommit(q, a.wakeDispatch)
	return true, nil
}

type hostFaultMark struct{ Host, Cause string }

// hostFaultMarks: the hosts a queued execution's work failed preparing on and that no run started on since. Blocking
// marks skip the host in placement; a lapsed mark lets one probe start through.
func hostFaultMarks(q *Request, executionID string) ([]hostFaultMark, error) {
	rows, err := q.db().HostFaultMarks(q.ctx(), executionID)
	if err != nil {
		return nil, err
	}
	out := make([]hostFaultMark, 0, len(rows))
	for _, r := range rows {
		out = append(out, hostFaultMark{Host: r.Host, Cause: r.Cause})
	}
	return out, nil
}

// hostFaultWaiters: the codes of the tasks (or run ids) that wait for a placement and carry an unrecovered attempt on host.
func hostFaultWaiters(q *Request, host string) ([]string, error) {
	return q.db().HostFaultWaiters(q.ctx(), host)
}

// hostFaultProblemText: the one Problem of a host and cause names the work waiting on it.
func hostFaultProblemText(q *Request, host string) (string, error) {
	waiters, err := hostFaultWaiters(q, host)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Work is waiting: %s failed preparing it. Waiting: %s. Fleet places it on another host, and on this one again after a run starts there.",
		host, strings.Join(waiters, ", ")), nil
}

// hostFaultProblems: the Problem of every host that work waits on, one per host and cause. They are system Problems:
// the waiting work can belong to several projects.
func hostFaultProblems(q *Request) ([]Problem, error) {
	hosts, err := q.db().HostFaultHosts(q.ctx())
	if err != nil {
		return nil, err
	}
	out := make([]Problem, 0, len(hosts))
	for _, h := range hosts {
		text, err := hostFaultProblemText(q, h)
		if err != nil {
			return nil, err
		}
		out = append(out, Problem{Cause: hostFaultPlacementCause(h), Text: text, RefreshText: true})
	}
	return out, nil
}

// hostFaultRefresh: an open host Problem names the work waiting now, not the work it opened for.
func hostFaultRefresh(q *Request, current []Problem) error {
	for _, p := range current {
		text, err := q.db().HostFaultOpenText(q.ctx(), p.Cause)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if text != p.Text {
			if err := problemRaise(q, "", p); err != nil {
				return err
			}
		}
	}
	return nil
}

// hostFaultRetry: whether a failed task may be retried because its latest run failed before the agent started, for a
// host or environment cause. The operation and the task view share it: a run that started, or any older history, gives
// no Retry.
func hostFaultRetry(q *Request, taskID string) (bool, string, error) {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return false, "", err
	}
	if t.State != db.TaskStateFailed {
		return false, "", nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
	if err != nil {
		return false, "", nil // no run: nothing to retry
	}
	if latest.Kind != db.ExecutionKindAgentRun || latest.State != db.ExecutionStateFailed || latest.StartedAt != nil {
		return false, "", nil
	}
	cause := hostFaultKind(deref(latest.Problem))
	return cause != "", latest.ID, nil
}

// canRetryTask: the task view's Retry control, from the eligibility the operation applies.
func canRetryTask(q *Request, taskID string) *bool {
	if q.person == nil || isViewer(q.person) {
		return ptr(false)
	}
	ok, _, err := hostFaultRetry(q, taskID)
	return ptr(err == nil && ok)
}

// retryHostFaultTask: a failed task whose latest run failed before the agent started, for a host or environment cause,
// runs again: the same session gets a new run, placed by the ordinary dispatch. Refused for any other history.
func retryHostFaultTask(q *Request, id string) error {
	if err := kitLock(q, DISPATCH); err != nil {
		return err
	}
	ok, runID, err := hostFaultRetry(q, id)
	if err != nil {
		return err
	}
	if !ok {
		return fail(409, "Only a failed task whose latest run failed before the agent started, on a host or environment cause, can be retried")
	}
	prev, err := executionGetAs[agentExecution](q, runID)
	if err != nil {
		return err
	}
	if err := kitLock(q, "session:"+prev.SessionID); err != nil {
		return err
	}
	s, err := sessionLocked(q, prev.SessionID)
	if err != nil {
		return err
	}
	if prev.Dispatch == nil {
		return fail(409, "The failed run has no recorded placement to repeat")
	}
	if _, err := taskTransition(q, id, "retry", ""); err != nil {
		return err
	}
	var payload map[string]json.RawMessage
	if len(prev.Dispatch.Payload) > 0 {
		if err := json.Unmarshal(prev.Dispatch.Payload, &payload); err != nil {
			return err
		}
	}
	if _, err := agentEnqueue(q, &s, prev.Dispatch.Input, "host-fault-retry:"+newID(), payload,
		rawObject{"deliveryId": jsonBytes(id)}, deref(prev.Dispatch.Host), &agentProvenance{Source: "wake", AutomationSource: "host-fault-retry"}); err != nil {
		return err
	}
	return nil
}

// hostFaultReplay: a replay of the failed receipt of a start that a host fault moved to an attempt. The execution no
// longer belongs to the reporting host, so the ordinary ownership check would refuse a retry of an outbox entry whose
// reply was lost; the receipt was applied once and changes nothing.
func hostFaultReplay(q *Request, b *contract.Receipt) (bool, error) {
	return q.db().HostFaultReplay(q.ctx(), db.HostFaultReplayParams{CommandID: b.CommandId, HostID: b.HostId, ExecutionID: b.ExecutionId})
}
