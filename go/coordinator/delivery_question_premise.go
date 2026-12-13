package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	supersededClosedQuestion   = "A newer published change has superseded this closed change"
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
	premise := retainedRecoveryPremise(card)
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
	var decision workStallDecision
	if lenientDecode(row.Data, &decision) != nil || (decision.DeliveryPremise == nil &&
		decision.ClosedChange == nil && !isDeliveryCancelDecision(row, decision)) {
		return "", nil
	}
	if keep, err := q.db().FailureAuthorityDecisionOpen(q.ctx(), row.ID); err != nil || keep {
		return "", err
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
	premise := retainedRecoveryPremise(row)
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
		if reason, err := premise.recordedInvalidation(q, row, closed); err != nil || reason != "" {
			return reason, err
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

// Generic duty cards carry the premise without taking over typed recovery actions.
func recoveryDecisionPremise(data []byte) deliveryQuestionPremise {
	fields := recOf(json.RawMessage(data))
	for _, key := range []string{"deliveryPremise", "closedChange", "recoveryPremise"} {
		raw := fields[key]
		var premise deliveryQuestionPremise
		if json.Unmarshal(raw, &premise) == nil && premise.Change != "" {
			if premise.Number == "" {
				_, premise.Number, _ = strings.Cut(premise.Change, "#")
			}
			return premise
		}
	}
	var legacy deliveryQuestionPremise
	_ = json.Unmarshal(data, &legacy)
	if legacy.Number == "" {
		_, legacy.Number, _ = strings.Cut(legacy.Change, "#")
	}
	return legacy
}

func currentRecoveryPremise(p db.Problem) deliveryQuestionPremise {
	var premise deliveryQuestionPremise
	_ = json.Unmarshal(p.Data, &premise)
	_, premise.Number, _ = strings.Cut(premise.Change, "#")
	return premise
}

var (
	decisionHeadToken   = regexp.MustCompile(`\b[a-f0-9]{40}\b`)
	decisionChangeToken = regexp.MustCompile(`\b[a-z0-9]+:[a-z0-9.-]+/[a-zA-Z0-9_./-]+#[0-9]+\b`)
)

func retainedRecoveryPremise(row db.Question) deliveryQuestionPremise {
	premise := recoveryDecisionPremise(row.Data)
	if premise.Change != "" {
		return premise
	}
	// Older cards can prove what they asked through their retained text.
	changes := decisionChangeToken.FindAllString(row.Text, -1)
	if len(changes) != 1 {
		return premise
	}
	premise.Change = changes[0]
	_, premise.Number, _ = strings.Cut(premise.Change, "#")
	if heads := decisionHeadToken.FindAllString(row.Text, -1); len(heads) == 1 {
		premise.Head = heads[0]
	}
	return premise
}

func exactRecoveryPremise(p deliveryQuestionPremise) bool {
	return p.hasChange() && len(p.Head) == 40 && decisionHeadToken.MatchString(p.Head)
}

func recoveryDecisionEnded(row db.Question) bool {
	if row.State == db.QuestionStateAnswered {
		return true
	}
	var withdrawal struct {
		Actor     string `json:"actor"`
		Automatic bool   `json:"automatic"`
	}
	return row.State == db.QuestionStateWithdrawn &&
		json.Unmarshal(recOf(json.RawMessage(row.Data))["withdrawal"], &withdrawal) == nil &&
		withdrawal.Actor != "" && withdrawal.Actor != "fleet" && !withdrawal.Automatic
}

func recoveryPremiseAtAsk(q *Request, row db.Question, task string) (deliveryQuestionPremise, error) {
	premise := retainedRecoveryPremise(row)
	if premise.Head != "" {
		return premise, nil
	}
	raw, err := q.db().RecoveryDecisionAuditPremise(q.ctx(), db.RecoveryDecisionAuditPremiseParams{
		TaskID: task, QuestionID: row.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return premise, nil
	}
	if err != nil {
		return premise, err
	}
	retained := recoveryDecisionPremise(raw)
	if !exactRecoveryPremise(retained) || (premise.Change != "" && premise.Change != retained.Change) {
		return premise, nil
	}
	return retained, nil
}

func wasClosedChangeDecision(row db.Question) bool {
	if recOf(json.RawMessage(row.Data))["closedChange"] != nil {
		return true
	}
	text := strings.ToLower(row.Text)
	return deref(row.AskedBy) == "fleet" &&
		(strings.Contains(text, "closed this published change without a merge") || strings.Contains(text, "closed without merge"))
}

func genericRecoveryDecision(data map[string]json.RawMessage) bool {
	for _, key := range []string{"blocker", "deliveryAuthority", "deliveryPremise", "closedChange", "reviewConvergence", "productChoice", "siteAccessKeys"} {
		if data[key] != nil {
			return false
		}
	}
	return true
}

func currentSpecificRecoveryDecision(q *Request, row db.Question) (bool, error) {
	problemID := jsonPathString(row.Data, "problemId")
	if problemID == "" {
		return true, nil
	}
	p, err := q.db().ProblemGet(q.ctx(), problemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || p.State != "open" || deref(p.QuestionID) != row.ID {
		return false, err
	}
	if retainedRecoveryPremise(row).displacedBy(p) != "" {
		return false, nil
	}
	reason, err := staleDeliveryQuestionReason(q, row)
	return reason == "" && err == nil, err
}

func yieldGenericRecoveryDecision(q *Request, p db.Problem, specificID string) error {
	row, err := linkedRecoveryQuestion(q, p)
	if err != nil || row.ID == "" || row.ID == specificID || !genericRecoveryDecision(recOf(json.RawMessage(row.Data))) {
		return err
	}
	if err := withdrawLifecycleDecision(q, row.ID, row.ProjectID, "A specific decision already owns this task's recovery"); err != nil {
		return err
	}
	if deref(p.QuestionID) == row.ID {
		return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true})
	}
	return nil
}

func prepareTaskRecoveryDecision(q *Request, p db.Problem, ask *questionAsk) (string, error) {
	if p.Source != "task-recovery" {
		return "", nil
	}
	task, err := q.db().RecoveryProblemTask(q.ctx(), p.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	ask.TaskID = task.ID
	if err := q.db().TaskLifecycleLock(q.ctx(), task.ID); err != nil {
		return "", err
	}
	if err := checkQuestionAdmission(q, *ask); err != nil {
		return "", err
	}
	data, err := recordMap(ask.Data)
	if err != nil {
		return "", err
	}
	premise := recoveryDecisionPremise(ask.Data)
	if genericRecoveryDecision(data) {
		rows, err := q.db().SpecificTaskRecoveryDecisions(q.ctx(), db.SpecificTaskRecoveryDecisionsParams{
			TaskID: task.ID, QuestionID: p.QuestionID,
		})
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			current, err := currentSpecificRecoveryDecision(q, row)
			if err != nil {
				return "", err
			}
			if current {
				return row.ID, yieldGenericRecoveryDecision(q, p, row.ID)
			}
		}
		premise = currentRecoveryPremise(p)
		if premise.Change != "" && premise.Head != "" {
			data["recoveryPremise"] = jsonBytes(premise)
			ask.Data = jsonBytes(data)
		}
	}
	if !exactRecoveryPremise(premise) {
		return "", nil
	}
	history, err := q.db().PriorRecoveryDecisions(q.ctx(), db.PriorRecoveryDecisionsParams{
		TaskID: task.ID, Cause: p.Cause, ProblemID: p.ID, QuestionID: p.QuestionID,
		Change: premise.Change, LegacyClosed: data["closedChange"] != nil,
	})
	if err != nil {
		return "", err
	}
	closedAt, _ := time.Parse(time.RFC3339Nano, firstString(jsonPathString(ask.Data, "forgeClosedAt"), jsonPathString(p.Data, "forgeClosedAt")))
	for _, prior := range history {
		row := prior.Question
		if !recoveryDecisionEnded(row) || (data["closedChange"] != nil && closedAt.After(row.AskedAt)) {
			continue
		}
		priorPremise, err := recoveryPremiseAtAsk(q, row, task.ID)
		if err != nil {
			return "", err
		}
		if priorPremise.Change != premise.Change || priorPremise.Head != premise.Head {
			continue
		}
		if data["closedChange"] != nil && !wasClosedChangeDecision(row) {
			continue
		}
		return row.ID, nil
	}
	for _, prior := range history {
		card := prior.Question
		if card.State != db.QuestionStateOpen {
			continue
		}
		old := retainedRecoveryPremise(card)
		if !exactRecoveryPremise(old) || old.Change == premise.Change && old.Head == premise.Head {
			continue
		}
		reason := changedDeliveryHead
		if old.Change != premise.Change {
			reason = "The delivery recovery Problem now concerns a different published change"
		}
		if err := withdrawLifecycleDecision(q, card.ID, card.ProjectID, reason); err != nil {
			return "", err
		}
	}
	return "", nil
}
