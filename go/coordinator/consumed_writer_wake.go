package main

import (
	"strings"

	"fleet/coordinator/db"
)

const consumedWriterWakeNote = "single writer authorization already used by a completed run"

// settleConsumedWriterWake never claims that the message was delivered. It retires only the
// coordinator's specific authorization notice after the personally authorized turn succeeded.
func settleConsumedWriterWake(q *Request, m *agentQueued) (bool, error) {
	if m.State != "queued" || m.Source != "wake" || m.SentBy != "Fleet" || m.TaskID == "" || m.ProjectID == "" || m.SessionID == "" || m.ExecutionID != "" || m.SteerCommandID != "" {
		return false, nil
	}
	id, ok := strings.CutPrefix(m.RequestID, "reply:")
	if !ok || !idOK(id) {
		return false, nil
	}
	var covered bool
	err := withSavepoint(q, func(sub *Request) (err error) {
		covered, err = sub.db().ConsumedWriterReply(sub.ctx(), db.ConsumedWriterReplyParams{SessionID: m.SessionID, QuestionID: id, TaskID: m.TaskID, ProjectID: m.ProjectID})
		return err
	})
	if err != nil || !covered {
		return false, nil
	}
	oldError := m.Error
	m.State, m.Error = "cancelled", consumedWriterWakeNote
	if err := queuedMessagePut(q, m); err != nil {
		return false, err
	}
	if err := audit(q, "queued-message:"+m.ID, "consumed-writer-notice", nil, map[string]string{"questionId": id, "sessionId": m.SessionID, "previousError": oldError}, auditExtra{ProjectID: &m.ProjectID, Reason: consumedWriterWakeNote}); err != nil {
		return false, err
	}
	return true, nil
}
