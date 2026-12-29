package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	supersededDeliveryQuestion = "A newer published change has superseded this delivery decision"
	mergedDeliveryQuestion     = "The published change has merged"
	changedDeliveryHead        = "The published head has changed since this delivery decision"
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
		return changedDeliveryHead
	}
	return ""
}

// A fresh forge observation may invalidate the head or closure named by
// the current card even while other conditions still block delivery recovery.
func withdrawStaleRecoveryDecisions(q *Request, target deliveryRecoveryTarget, observation deliveryRecoveryObservation, merged bool) error {
	card, reason, err := staleObservedRecoveryDecision(q, target, observation, merged)
	if err != nil || reason == "" {
		return err
	}
	return withdrawLifecycleDecision(q, card.ID, card.ProjectID, reason)
}

func staleObservedRecoveryDecision(q *Request, target deliveryRecoveryTarget, observation deliveryRecoveryObservation, merged bool) (db.Question, string, error) {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(deref(target.worker.TaskID), deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Question{}, "", nil
	}
	if err != nil {
		return db.Question{}, "", err
	}
	card, err := linkedRecoveryQuestion(q, p)
	if err != nil || card.ID == "" {
		return card, "", err
	}
	var decision workStallDecision
	if lenientDecode(card.Data, &decision) != nil || decision.ProblemID != p.ID ||
		(decision.DeliveryPremise == nil && decision.ClosedChange == nil && !isDeliveryCancelDecision(card, decision)) {
		return card, "", nil
	}
	premise := deliveryPremiseOf(decision, p)
	if premise.Change != target.key() || (!observation.readAt.IsZero() && observation.readAt.Before(card.AskedAt)) {
		return card, "", nil
	}
	switch {
	case merged:
		return card, mergedDeliveryQuestion, nil
	case decision.ClosedChange != nil && !observation.closed:
		return card, "The published change is no longer closed", nil
	case observation.head != "" && premise.Head != "" && observation.head != premise.Head:
		return card, changedDeliveryHead, nil
	}
	return card, "", nil
}

func (premise deliveryQuestionPremise) recordedInvalidation(q *Request, row db.Question, closed bool) (string, error) {
	if !premise.hasChange() {
		return "", nil
	}
	p := premise.publication()
	record, err := q.db().DeliveryQuestionPublication(q.ctx(), db.DeliveryQuestionPublicationParams{
		TaskID: deref(row.TaskID), ProjectID: deref(row.ProjectID), Repo: p.Repo,
		Provider: p.Provider, Host: p.Host, Number: strconv.FormatInt(p.Number, 10),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if record.State == "merged" {
		return mergedDeliveryQuestion, nil
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), deref(row.TaskID))
	if err == nil {
		pr, decodeErr := retainedDelivery(proof)
		changePath := "/pull/"
		if p.Provider == "gitlab" {
			changePath = "/-/merge_requests/"
		}
		url := fmt.Sprintf("https://%s/%s%s%d", p.Host, p.Repo, changePath, p.Number)
		if decodeErr == nil && pr.URL == url && !publishingOpenStage(contract.DeliveryStage(pr.Stage), "") {
			return mergedDeliveryQuestion, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if record.At.After(row.AskedAt) {
		if closed && (record.State == "open" || record.State == "opened") {
			return "The published change is no longer closed", nil
		}
		if record.Head != "" && premise.Head != "" && record.Head != premise.Head {
			return changedDeliveryHead, nil
		}
	}
	return "", nil
}

func staleDeliveryQuestionReason(q *Request, row db.Question) (string, error) {
	if head := ownerMergeHead(row); head != "" {
		_, over, _, err := ownerMergeState(q, deref(row.ProjectID), deref(row.TaskID), head)
		return over, err
	}
	var decision workStallDecision
	if lenientDecode(row.Data, &decision) != nil || (decision.DeliveryPremise == nil &&
		decision.ClosedChange == nil && !isDeliveryCancelDecision(row, decision)) {
		return "", nil
	}
	closed := decision.ClosedChange != nil
	const notCurrent = "The delivery recovery decision is no longer current"
	if closed {
		return "This closed-change decision is retired. Use task recovery.", nil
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
			return supersededDeliveryQuestion, nil
		}
		if reason, err := premise.recordedInvalidation(q, row, closed); err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// questionPublicationRead holds only the stored publication. Provider observations
// and every eligibility check run again at their original call sites.
type questionPublicationRead struct {
	tx         pgx.Tx
	person     *Person
	agent      string
	caller     *appCaller
	hubFleet   *hubFleetCall
	taskID     string
	visibility db.TxVisibilityRow
	row        db.TaskLatestPublishedPRRow
	err        error
	loaded     bool
	stallProbe *stallPublicationProbe
}

func withQuestionPublicationRead(q *Request) *Request {
	if _, ok := txLockStates.Load(q.tx); !ok || txWrites(q.tx) {
		return q
	}
	sub := *q
	sub.questionPublication = &questionPublicationRead{tx: q.tx, person: q.person, agent: q.agent, caller: q.caller, hubFleet: q.hubFleet}
	return &sub
}

func (read *questionPublicationRead) matches(q *Request) bool {
	return read != nil && read.tx == q.tx && !txWrites(q.tx) &&
		read.person == q.person && read.agent == q.agent && read.caller == q.caller && read.hubFleet == q.hubFleet
}

func taskLatestPublishedPRForEligibility(q *Request, taskID string) (db.TaskLatestPublishedPRRow, error) {
	defer q.questionListTiming.start(questionListPublicationObservation)()
	if row, err, ok := q.waitingBatch.taskLatestPublishedPR(taskID); ok {
		return row, err
	}
	queries, ctx := q.db(), q.ctx()
	read := q.questionPublication
	if !read.matches(q) {
		return queries.TaskLatestPublishedPR(ctx, taskID)
	}
	// An eligibility check can temporarily change the transaction's view.
	visibility, scopeErr := queries.TxVisibility(ctx)
	if scopeErr == nil && read.loaded && read.taskID == taskID && read.visibility == visibility {
		return read.row, read.err
	}
	row, err := queries.TaskLatestPublishedPR(ctx, taskID)
	if scopeErr == nil && (err == nil || errors.Is(err, pgx.ErrNoRows)) {
		read.taskID, read.visibility, read.row, read.err, read.loaded = taskID, visibility, row, err, true
	}
	return row, err
}
