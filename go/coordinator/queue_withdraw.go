package main

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const withdrawnBySender = "withdrawn by sender"

// queueWithdraw takes the same session lock as admission and promotion. The original
// row and message text are retained, and the state change and audit commit together.
func queueWithdraw(q *Request, r *contract.QueueWithdrawRequest) (contract.QueueWithdrawReply, error) {
	var none contract.QueueWithdrawReply
	reason := strings.TrimSpace(r.Reason)
	if !idOK(r.SessionId) || !idOK(r.MessageId) || reason == "" || len([]rune(reason)) > 500 {
		return none, fail(400, "Expected sessionId, messageId and reason")
	}
	if q.person == nil {
		return none, fail(403, "Sign in as the message sender")
	}
	session, err := sessionByID(q, r.SessionId)
	if err != nil {
		return none, err
	}
	person, err := resolvePersonLive(q, q.person.Email)
	if err != nil {
		return none, err
	}
	if !mayWriteProject(q.person) || !mayWriteProject(person) || (session.ProjectID != "" &&
		(!mayAccessProjectID(q.person, session.ProjectID) || !mayAccessProjectID(person, session.ProjectID))) {
		return none, fail(403, "Current project write access required")
	}

	raw, err := q.db().QueuedMessageForWithdrawal(q.ctx(), db.QueuedMessageForWithdrawalParams{ID: r.MessageId, SessionID: r.SessionId})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, fail(404, "Queued message not found")
	}
	if err != nil {
		return none, err
	}
	m, err := queuedOf(raw)
	if err != nil {
		return none, err
	}
	if m.ProjectID != session.ProjectID || m.TaskID != session.TaskID {
		return none, fail(409, "Message project no longer matches its session")
	}
	if m.SentBy != person.Email || (m.Source != "" && m.Source != "telegram" && m.Source != "web" && m.Source != "agent") || m.SentBy == "Fleet" {
		return none, fail(403, "Only the original sender can withdraw an ordinary message")
	}
	reply := contract.QueueWithdrawReply{MessageId: m.ID, State: m.State}
	switch m.State {
	case "steered":
		return reply, nil
	case "cancelled":
		if m.Error == withdrawnBySender {
			return reply, nil
		}
	case "steering", "steer_unknown":
		return withdrawOrphanedSteer(q, m, reason)
	case "queued":
		if m.SteerCommandID == "" {
			return withdrawQueued(q, m, reason)
		}
	}
	return none, fail(409, "Message is no longer unassigned and queued")
}

func withdrawQueued(q *Request, m agentQueued, reason string) (contract.QueueWithdrawReply, error) {
	var none contract.QueueWithdrawReply
	priorState := ""
	if m.ExecutionID != "" {
		previous, err := executionMaybe(q, m.ExecutionID)
		if err != nil {
			return none, err
		}
		if previous == nil || !previous.terminal() || previous.SessionID != m.SessionID || previous.ProjectID != m.ProjectID || previous.TaskID != m.TaskID || previous.unconfirmed() {
			return none, fail(409, "Prior assignment is active, unavailable or outside this task")
		}
		commands, err := commandsList(q, db.CommandsParams{ExecutionID: &m.ExecutionID, Kind: ptr("steer")})
		if err != nil {
			return none, err
		}
		for _, c := range commands {
			if c.Status != "completed" && c.Status != "failed" && c.Status != "stopped" {
				return none, fail(409, "Prior steering is pending or unconfirmed")
			}
		}
		priorState = previous.State
	}
	m.State = "cancelled"
	m.Error = withdrawnBySender
	if err := queuedMessagePut(q, &m); err != nil {
		return none, err
	}
	if err := audit(q, "queued-message:"+m.ID, "withdraw", nil, map[string]string{"sessionId": m.SessionID, "requestId": m.RequestID, "priorExecutionId": m.ExecutionID, "priorExecutionState": priorState}, auditExtra{ProjectID: agentOpt(m.ProjectID), Reason: reason}); err != nil {
		return none, err
	}
	return contract.QueueWithdrawReply{MessageId: m.ID, State: m.State}, nil
}

func withdrawOrphanedSteer(q *Request, m agentQueued, reason string) (contract.QueueWithdrawReply, error) {
	var none contract.QueueWithdrawReply
	assignmentRefusal := fail(409, "Prior steering lacks a confirmed end in this task")
	// Host receipts (including an unknown receipt without the session lock)
	// and polling share this execution row fence.
	e, err := q.db().ExecutionLockState(q.ctx(), m.ExecutionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, assignmentRefusal
	}
	if err != nil {
		return none, err
	}
	if e.Kind != db.ExecutionKindAgentRun || !executionEnds(string(e.State)) || e.Observation != db.ObservationConfirmed || e.EndedAt == nil {
		return none, assignmentRefusal
	}
	previous, err := q.db().ExecutionByID(q.ctx(), m.ExecutionID)
	if err != nil {
		return none, err
	}
	if previous.TombstonedAt != nil || deref(previous.SessionID) != m.SessionID ||
		deref(previous.ProjectID) != m.ProjectID || deref(previous.TaskID) != m.TaskID {
		return none, assignmentRefusal
	}
	// A receipt may have updated the message while we were taking the fence.
	row, err := q.db().QueuedMessageForWithdrawal(q.ctx(), db.QueuedMessageForWithdrawalParams{ID: m.ID, SessionID: m.SessionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, fail(409, "Steering message is no longer available")
	}
	if err != nil {
		return none, err
	}
	fresh, err := queuedOf(row)
	if err != nil {
		return none, err
	}
	if fresh.ExecutionID != m.ExecutionID || fresh.SteerCommandID != m.SteerCommandID ||
		fresh.ProjectID != m.ProjectID || fresh.TaskID != m.TaskID || fresh.SentBy != m.SentBy || fresh.Source != m.Source {
		return none, fail(409, "Steering message assignment changed")
	}
	m = fresh
	if m.State == "steered" {
		return contract.QueueWithdrawReply{MessageId: m.ID, State: m.State}, nil
	}
	if m.State != "steering" && m.State != "steer_unknown" {
		return none, fail(409, "Steering message is no longer pending")
	}

	status, err := commandStatus(q, m.SteerCommandID)
	if err != nil {
		return none, err
	}
	if status == "" {
		return none, fail(409, "Steer command is unavailable")
	}
	c, err := q.db().CommandByID(q.ctx(), m.SteerCommandID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (c.TombstonedAt != nil || c.Kind != "steer" ||
		deref(c.ExecutionID) != m.ExecutionID || deref(c.SessionID) != m.SessionID ||
		deref(c.ProjectID) != m.ProjectID || deref(c.HostID) == "" || deref(c.HostID) != deref(previous.HostID)) {
		return none, fail(409, "Steer command is unavailable or outside this assignment")
	}
	if err != nil {
		return none, err
	}

	priorState, action := m.State, "withdraw"
	if c.Status == db.CommandStatusCompleted {
		action = "steerReceiptReconciled"
		err = steeredMessage(q, &m)
	} else {
		switch c.Status {
		case db.CommandStatusPending, db.CommandStatusAccepted, db.CommandStatusStarted:
			// Retire handout without manufacturing a terminal receipt. The host
			// can still settle the command, even after sender withdrawal.
			if err := commandTransition(q, c.ID, "unknown", nil); err != nil {
				return none, err
			}
		case db.CommandStatusUnknown, db.CommandStatusFailed, db.CommandStatusStopped:
		default:
			return none, fail(409, "Steer command status is unavailable")
		}
		m.State, m.Error = "cancelled", withdrawnBySender
		err = queuedMessagePut(q, &m)
	}
	if err != nil {
		return none, err
	}
	if err := audit(q, "queued-message:"+m.ID, action, priorState, map[string]any{
		"sessionId": m.SessionID, "requestId": m.RequestID, "priorExecutionId": m.ExecutionID, "priorExecutionState": previous.State,
		"steerCommandId": c.ID, "steerCommandStatus": c.Status, "handedOut": c.HandedOut, "state": m.State,
	}, auditExtra{ProjectID: agentOpt(m.ProjectID), Reason: reason}); err != nil {
		return none, err
	}
	return contract.QueueWithdrawReply{MessageId: m.ID, State: m.State}, nil
}
