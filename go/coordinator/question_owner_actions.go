package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	promoteVisualImpact    = "promote_visual_impact"
	approveVisualPromotion = "Promote to full design"
	declineOwnerAction     = "Decline"
)

type ownerQuestionOptions struct {
	OwnerAction *contract.QuestionOwnerAction `json:"ownerAction"`
	Choices     []string                      `json:"choices"`
}

func ownerActionOf(options json.RawMessage) *contract.QuestionOwnerAction {
	var value ownerQuestionOptions
	if json.Unmarshal(options, &value) != nil {
		return nil
	}
	return value.OwnerAction
}

func configureOwnerQuestionAction(q *Request, action contract.QuestionOwnerAction, ask *questionAsk) (string, error) {
	if string(action.Kind) != promoteVisualImpact || string(action.VisualImpact) != "visual" {
		return "", fail(400, "Expected promote_visual_impact with visualImpact visual")
	}
	if ask.ExecutionID == nil || ask.TaskID == "" || ask.ProjectID != "fleet" {
		return "", fail(400, "Visual promotion requires an execution bound to a Fleet task")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), ask.TaskID); err != nil {
		return "", err
	}
	if err := checkTaskLaunchQuestion(q, ask.TaskID, ask.ProjectID); err != nil {
		return "", err
	}
	task, err := taskLoad(q, ask.TaskID)
	if err != nil {
		return "", err
	}
	if action.BlockerQuestionId != nil {
		blocker, data, err := ownerActionBlocker(q, ask.TaskID, *action.BlockerQuestionId)
		if err != nil {
			return "", err
		}
		allowed, err := technicalBlockerMayWithdrawOrEscalate(q, blocker, data)
		if err != nil {
			return "", err
		}
		if !allowed {
			return "", fail(403, "Only the technical blocker's authorized routing recipient or Fleet owner can escalate it for an owner action")
		}
	}
	holder := ownerEmail(q)
	if holder == "" {
		return "", fail(409, "Fleet owner unavailable")
	}
	reason := ask.Text
	ask.Data = jsonBytes(struct {
		HumanOnly bool   `json:"humanOnly"`
		Reason    string `json:"ownerActionReason"`
	}{true, reason})
	ask.Text = fmt.Sprintf("Promote %s to full visual design?\n\nApproval retires earlier implementation writers and requires a new design selection.", deref(task.Code))
	if action.BlockerQuestionId != nil {
		ask.Text += " Approval also closes the originating technical blocker."
	}
	ask.Text += "\n\n" + reason
	ask.DirectToOwner = true
	ask.Options = jsonBytes(ownerQuestionOptions{OwnerAction: &action, Choices: []string{approveVisualPromotion, declineOwnerAction}})
	return holder, nil
}

func ownerActionBlocker(q *Request, task, id string) (db.Question, questionData, error) {
	row, err := q.db().TaskQuestionForAnswer(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, questionData{}, fail(409, "The originating technical blocker is unavailable")
	}
	if err != nil {
		return row, questionData{}, err
	}
	data, err := taskBlockerDataOf(row)
	if err == nil && (row.State != db.QuestionStateOpen || deref(row.TaskID) != task ||
		deref(row.ProjectID) != "fleet" || data.Blocker != "technical") {
		err = fail(409, "The originating technical blocker must be open on this task")
	}
	return row, data, err
}

func applyOwnerQuestionAction(q *Request, row db.Question, action contract.QuestionOwnerAction) error {
	task := deref(row.TaskID)
	if string(action.Kind) != promoteVisualImpact || string(action.VisualImpact) != "visual" || task == "" || deref(row.ProjectID) != "fleet" {
		return fail(409, "This question has an unsupported owner action")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
		return err
	}
	var blocker db.Question
	if action.BlockerQuestionId != nil {
		var err error
		blocker, _, err = ownerActionBlocker(q, task, *action.BlockerQuestionId)
		if err != nil {
			return err
		}
	}
	if err := declareDesignImpact(q, task, string(action.VisualImpact), true); err != nil {
		return err
	}
	if blocker.ID != "" {
		reason := "Resolved by approved visual promotion " + deref(row.Code)
		withdrawal := jsonBytes(struct {
			Reason string `json:"reason"`
			Actor  string `json:"actor"`
			At     int64  `json:"at"`
		}{reason, actor(q, "operator"), nowMs()})
		moved, err := questionTransition(q, blocker.ID, questionEvent{To: "withdrawn", Withdrawal: withdrawal})
		if err != nil {
			return err
		}
		if !moved {
			return fail(409, "The originating technical blocker was already closed")
		}
		if err := audit(q, "question:"+blocker.ID, "state", "open", "withdrawn", auditExtra{ProjectID: row.ProjectID, Reason: reason}); err != nil {
			return err
		}
	}
	return audit(q, "question:"+row.ID, "ownerAction", nil, action, auditExtra{ProjectID: row.ProjectID, Reason: "Approved for task " + task})
}
