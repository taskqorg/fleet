package main

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

const (
	supersededClosedQuestion   = "A newer published change has superseded this closed change"
	supersededDeliveryQuestion = "A newer published change has superseded this delivery decision"
)

type deliveryQuestionPremise struct {
	Change string `json:"change"`
	Number string `json:"number"`
	Head   string `json:"head"`
}

func (target deliveryRecoveryTarget) questionPremise(head string) *deliveryQuestionPremise {
	return &deliveryQuestionPremise{Change: target.key(), Number: target.worker.Number, Head: head}
}

func deliveryPremiseOf(d workStallDecision, p db.Problem) deliveryQuestionPremise {
	if d.DeliveryPremise != nil {
		return *d.DeliveryPremise
	}
	if cc := d.ClosedChange; cc != nil {
		return deliveryQuestionPremise{Change: cc.Change, Number: cc.Number, Head: cc.Head}
	}
	// Older Cancel cards carried their premise only on the Problem.
	var premise deliveryQuestionPremise
	_ = json.Unmarshal(p.Data, &premise)
	_, premise.Number, _ = strings.Cut(premise.Change, "#")
	return premise
}

func (premise deliveryQuestionPremise) publication() db.DeliveryTaskNewerChangeParams {
	repository, _, _ := strings.Cut(premise.Change, "#")
	provider, remote, _ := strings.Cut(repository, ":")
	host, repo, _ := strings.Cut(remote, "/")
	return db.DeliveryTaskNewerChangeParams{Repo: repo, Provider: provider, Host: host, Number: workerNumber(premise.Number)}
}

func (premise deliveryQuestionPremise) hasChange() bool {
	p := premise.publication()
	return p.Repo != "" && p.Provider != "" && p.Host != "" && p.Number > 0
}

func (premise deliveryQuestionPremise) superseded(q *Request, row db.Question) (bool, error) {
	if !premise.hasChange() {
		return false, nil
	}
	p := premise.publication()
	p.ProjectID, p.TaskID = deref(row.ProjectID), deref(row.TaskID)
	return deliveryTaskNewerChange(q, p)
}

func (premise deliveryQuestionPremise) displacedBy(p db.Problem) string {
	var current deliveryQuestionPremise
	if json.Unmarshal(p.Data, &current) != nil || premise.Change == "" || current.Change == "" {
		return ""
	}
	if current.Change != premise.Change {
		return "The delivery recovery Problem now concerns a different published change"
	}
	if current.Head != "" && premise.Head != "" && current.Head != premise.Head {
		return "The published head has changed since this delivery decision"
	}
	return ""
}

// A fresh forge observation may invalidate the head or closure named by
// the current card even while other conditions still block delivery recovery.
func withdrawStaleRecoveryDecisions(q *Request, target deliveryRecoveryTarget, observation deliveryRecoveryObservation, merged bool) error {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(deref(target.worker.TaskID), deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) || err == nil && p.QuestionID == nil {
		return nil
	}
	if err != nil {
		return err
	}
	card, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && card.State != db.QuestionStateOpen {
		return nil
	}
	if err != nil {
		return err
	}
	var decision workStallDecision
	if lenientDecode(card.Data, &decision) != nil || decision.ProblemID != p.ID ||
		(decision.DeliveryPremise == nil && decision.ClosedChange == nil) {
		return nil
	}
	premise := deliveryPremiseOf(decision, p)
	if premise.Change != target.key() || (!observation.readAt.IsZero() && observation.readAt.Before(card.AskedAt)) {
		return nil
	}
	switch {
	case merged:
		return withdrawLifecycleDecision(q, card.ID, card.ProjectID, "The published change has merged")
	case decision.ClosedChange != nil && !observation.closed:
		return withdrawLifecycleDecision(q, card.ID, card.ProjectID, "The published change is no longer closed")
	case observation.head != "" && premise.Head != "" && observation.head != premise.Head:
		return withdrawLifecycleDecision(q, card.ID, card.ProjectID, "The published head has changed since this delivery decision")
	}
	return nil
}

func staleDeliveryQuestionReason(q *Request, row db.Question) (string, error) {
	var decision workStallDecision
	if lenientDecode(row.Data, &decision) != nil || (decision.DeliveryPremise == nil &&
		decision.ClosedChange == nil && !isDeliveryCancelDecision(row, decision)) {
		return "", nil
	}
	closed := decision.ClosedChange != nil
	notCurrent, superseded := "The delivery recovery decision is no longer current", supersededDeliveryQuestion
	if closed {
		notCurrent, superseded = "The closed-change decision is no longer current", supersededClosedQuestion
	}
	p, err := q.db().ProblemGet(q.ctx(), decision.ProblemID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	premise := deliveryPremiseOf(decision, p)
	if p.State != "open" || deref(p.QuestionID) != row.ID {
		return notCurrent, nil
	}
	if reason := premise.displacedBy(p); reason != "" {
		return reason, nil
	}
	if premise.hasChange() {
		newer, err := premise.superseded(q, row)
		if err != nil {
			return "", err
		}
		if newer {
			return superseded, nil
		}
	}
	if closed && premise.Change != "" {
		owned, err := reviewConvergenceOwnsClosedChange(q, deref(row.TaskID), premise.Change)
		if err != nil {
			return "", err
		}
		if owned {
			return "The review-convergence decision already owns recovery for this closed change", nil
		}
	}
	return "", nil
}
