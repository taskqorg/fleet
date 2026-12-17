package main

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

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
	if m.State != "queued" || m.SteerCommandID != "" {
		return none, fail(409, "Message is no longer unassigned and queued")
	}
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
	m.Error = "withdrawn by sender"
	if err := queuedMessagePut(q, &m); err != nil {
		return none, err
	}
	if err := audit(q, "queued-message:"+m.ID, "withdraw", nil, map[string]string{"sessionId": m.SessionID, "requestId": m.RequestID, "priorExecutionId": m.ExecutionID, "priorExecutionState": priorState}, auditExtra{ProjectID: agentOpt(m.ProjectID), Reason: reason}); err != nil {
		return none, err
	}
	return contract.QueueWithdrawReply{MessageId: m.ID, State: m.State}, nil
}
