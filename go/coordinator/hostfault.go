package main

// Host faults (T-FLT-994): a start that fails before the agent runs, for a host or environment cause (git fetch,
// checkout, workspace, host files, readiness, executor start), moves the run to another host instead of failing it.
//
// The failed start becomes an attempt: a failed copy of the execution that keeps the start command and its events and
// carries data.hostFaultOf. It is marked replaced (data.resumeReplacedBy) and task_primary_attempt skips it, so it does
// not count against the task. The execution itself returns to the dispatch queue with no host.
//
// The failed start is an input of route health (routehealth.go), not a mark of its own: one failure makes the route
// suspect (half its share of work), two with one cause in a row make it down.
//
// Lost runs (T-FLT-1003): a run abandoned on its host (unknown:abandoned: the host lost track of it, stopped reporting
// it or went away) marks that host for the same work too, from data.hostLostSeq written at abandonment. The agent may
// have started there, so a start proves nothing: the mark clears only when a run whose start command was created after
// the loss succeeds on that host. Abandonment does not change; only the next placement of the work is affected.

import (
	"fmt"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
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
	if strings.HasPrefix(problem, "preparation failed: working directory unavailable") {
		return "host-checkout" // the checkout directory the start names is gone: a run without one does not meet it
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

func hostLostPlacementCause(host string) string { return "host:" + host + ":lost" }

// markHostLoss: e, an agent run being abandoned on its host, takes its place in the sequence so placement can tell
// a later start on that host from an earlier one.
func markHostLoss(q *Request, e *agentExecution) error {
	if deref(e.HostID) == "" {
		return nil
	}
	seq, err := q.db().HostLostSeq(q.ctx())
	if err != nil {
		return err
	}
	if e.rest == nil {
		e.rest = recordRest{}
	}
	e.rest["hostLostSeq"] = jsonBytes(seq)
	return nil
}

// requeueHostFault: the failed start of e (command c) becomes an attempt and e goes back to the queue. It reports
// whether it did; false leaves the receipt to its ordinary failure handling.
func (a *App) requeueHostFault(q *Request, e *agentExecution, c *agentCommand, reported string) (bool, error) {
	row, err := q.db().ExecutionByID(q.ctx(), e.ID)
	if err != nil {
		return false, err
	}
	if row.Kind != db.ExecutionKindAgentRun || row.StartedAt != nil || row.PipelineID != nil || e.Dispatch == nil || deref(row.HostID) != c.HostID ||
		isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) || e.ResumeReplacedBy != "" {
		return false, nil
	}
	problem := firstString(deref(row.Problem), reported)
	cause := hostFaultKind(problem)
	if cause == "" {
		return false, nil
	}
	// A failed command can be the only durable evidence of the requirement after coordinator rollback.
	// Read it before moving the command to its archived attempt.
	verifyCheckoutOrigin, _ := jsonBool(recOf(c.Payload)["verifyCheckoutOrigin"])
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
	if verifyCheckoutOrigin {
		if d.Dispatch == nil {
			return false, fmt.Errorf("marked checkout origin start %s has no dispatch record", c.ID)
		}
		d.Dispatch.VerifyCheckoutOrigin = true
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

type hostFaultMark struct {
	Host, Cause string
	Lost        bool // the host lost a run of this work; otherwise it failed preparing it
}

// placementSkip: the refusal, reason and cause the mark gives its host in placement.
func (m hostFaultMark) placementSkip() (RefusalCode, string, string) {
	if m.Lost {
		return RefusalHostLost, m.Host + " lost the last run of this work", hostLostPlacementCause(m.Host)
	}
	return RefusalHostPreparation, fmt.Sprintf("%s failed preparing this work (%s)", m.Host, m.Cause), "host:" + m.Host + ":preparation"
}

// hostFaultMarks: the hosts that lost a run of a queued execution's work and on which no later run succeeded; the mark
// skips the host in placement. A pre-agent preparation failure is no mark: it is an input of route health (routehealth.go).
func hostFaultMarks(q *Request, executionID string) ([]hostFaultMark, error) {
	lost, err := hostLostMarks(q, executionID)
	if err != nil {
		return nil, err
	}
	out := make([]hostFaultMark, 0, len(lost))
	for _, h := range lost {
		out = append(out, hostFaultMark{Host: h, Cause: "lost", Lost: true})
	}
	return out, nil
}

// hostLostMarks reads with deleted rows shown, for this lookup only: a run that succeeded clears a loss whether or not
// its project was deleted since, while a preparation mark keeps its ordinary visibility.
func hostLostMarks(q *Request, executionID string) ([]string, error) {
	vis, err := q.db().TxVisibility(q.ctx())
	if err != nil {
		return nil, err
	}
	if vis.Deleted != "on" {
		if err := q.db().TxShowDeleted(q.ctx(), "on"); err != nil {
			return nil, err
		}
		defer func() { _ = q.db().TxShowDeleted(q.ctx(), vis.Deleted) }()
	}
	return q.db().HostLostMarks(q.ctx(), executionID)
}

// hostFaultReplay: a replay of the failed receipt of a start that a host fault moved to an attempt. The execution no
// longer belongs to the reporting host, so the ordinary ownership check would refuse a retry of an outbox entry whose
// reply was lost; the receipt was applied once and changes nothing.
func hostFaultReplay(q *Request, b *contract.Receipt) (bool, error) {
	return q.db().HostFaultReplay(q.ctx(), db.HostFaultReplayParams{CommandID: b.CommandId, HostID: b.HostId, ExecutionID: b.ExecutionId})
}
