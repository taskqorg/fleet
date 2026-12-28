package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func problemDecisionOf(row db.Question) *contract.ProblemDecision {
	data, _ := jsonAs[struct {
		Decision *contract.ProblemDecision `json:"problemDecision"`
	}](row.Data)
	return data.Decision
}

func latestProblemDecision(q *Request, p db.Problem) (db.Question, error) {
	rows, err := q.db().ProblemDecisionQuestions(q.ctx(), []string{p.ID})
	if len(rows) == 0 || err != nil {
		return db.Question{}, err
	}
	return rows[0], nil
}

func problemDecisionReceipt(p db.Problem, row db.Question) *contract.ProblemDecisionReceipt {
	if row.ID == "" {
		return nil
	}
	out := &contract.ProblemDecisionReceipt{
		QuestionId: row.ID, QuestionCode: deref(row.Code), Status: string(row.State), Answer: row.Answer,
	}
	d := problemDecisionOf(row)
	cycle, _ := jsonAs[struct {
		Cycle *int32 `json:"notifyCycle"`
	}](row.Data)
	if cycle.Cycle == nil || *cycle.Cycle != p.Reopened || p.State != "open" {
		out.Status = "historical"
	} else if d == nil {
		out.Status = "legacy"
	} else if status := jsonPathString(row.Data, "problemDecisionStatus"); status != "" {
		out.Status = status
	}
	if d != nil {
		out.Scope = &d.Scope
		if i := slices.IndexFunc(d.Choices, func(c contract.ProblemDecisionChoice) bool { return c.Label == deref(row.Answer) }); i >= 0 {
			out.Selected = &d.Choices[i]
		}
	}
	return out
}

// Delegated callers read scoped receipts only through problem_get, which
// checks the current assignment instead of inheriting question visibility.
func delegatedProblemDecisionRead(q *Request) bool {
	return q.agent != "" || q.hubFleet != nil || q.caller != nil
}

func outsideQuestionProject(q *Request) *string {
	if q.hubFleet != nil {
		return &q.hubProject
	}
	return nil
}

func problemDecisionReader(q *Request, p db.Problem) bool {
	if q.agent != "" {
		bot, _ := problemCaller(q)
		return bot != "" && problemMayAct(q, p) == nil
	}
	return q.person != nil && fullAccess(q.person) && q.hubFleet == nil && q.caller == nil && q.host == nil
}

func decisionLine(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && !strings.ContainsAny(s, "\t\r\n")
}

func decisionSet(set []string) bool {
	slices.Sort(set)
	return len(set) > 0 && len(slices.Compact(slices.Clone(set))) == len(set) &&
		!slices.ContainsFunc(set, func(s string) bool { return !decisionLine(s) })
}

func sameDecisionScope(a, b contract.ProblemDecisionScope) bool {
	return a.Action == b.Action && slices.Equal(a.Targets, b.Targets) && slices.Equal(a.Conditions, b.Conditions)
}

func sameDecisionResult(a, b contract.ProblemDecisionChoice) bool {
	return a.Outcome == b.Outcome && slices.Equal(a.Targets, b.Targets)
}

func normalizeProblemDecision(d *contract.ProblemDecision) ([]string, error) {
	if !decisionLine(d.Scope.Action) || !decisionSet(d.Scope.Targets) || !decisionSet(d.Scope.Conditions) {
		return nil, fail(400, "Give the exact action, distinct targets and current conditions")
	}
	if len(d.Choices) < 2 || len(d.Choices) > 4 {
		return nil, fail(400, "Give two to four decision choices including approval and denial")
	}
	var labels []string
	allow, deny := false, false
	for i := range d.Choices {
		c := &d.Choices[i]
		if !decisionLine(c.Label) || slices.Contains(labels, c.Label) || !decisionSet(c.Targets) ||
			slices.ContainsFunc(c.Targets, func(target string) bool { return !slices.Contains(d.Scope.Targets, target) }) {
			return nil, fail(400, "Give distinct choice labels and exact targets from the decision scope")
		}
		switch c.Outcome {
		case "allow":
			allow = true
		case "deny":
			if !slices.Equal(c.Targets, d.Scope.Targets) {
				return nil, fail(400, "The denial must cover the complete target set")
			}
			deny = true
		default:
			return nil, fail(400, "Each choice must allow or deny the named action")
		}
		if slices.ContainsFunc(d.Choices[:i], func(previous contract.ProblemDecisionChoice) bool {
			return sameDecisionResult(previous, *c)
		}) {
			return nil, fail(400, "Each choice must have a distinct result")
		}
		labels = append(labels, c.Label)
	}
	if !allow || !deny {
		return nil, fail(400, "Include approval and denial")
	}
	return labels, nil
}

func decisionScopeText(s contract.ProblemDecisionScope) string {
	return fmt.Sprintf("Action: %s\nTargets: %s\nConditions: %s", s.Action, jsonBytes(s.Targets), jsonBytes(s.Conditions))
}

// Called under the Problem lock. A card is immutable after delivery, so an
// index on a Telegram button retains its original meaning.
func askScopedProblemDecision(q *Request, p db.Problem, r *contract.ProblemEscalateRequest, ask questionAsk) (contract.ProblemEscalateReply, error) {
	var out contract.ProblemEscalateReply
	labels, err := normalizeProblemDecision(r.Decision)
	if err != nil {
		return out, err
	}
	previous, err := latestProblemDecision(q, p)
	if err != nil {
		return out, err
	}
	d := r.Decision
	receipt := problemDecisionReceipt(p, previous)
	if receipt != nil {
		if receipt.Status == "legacy" && (p.HeldAt == nil || q.agent != "" || !problemDecisionReader(q, p)) {
			return out, escalationConflict(previous.ID, "A legacy decision needs scope reconciliation by the coordinator")
		}
		if receipt.Scope != nil && sameDecisionScope(*receipt.Scope, d.Scope) {
			switch receipt.Status {
			case "applied":
				return contract.ProblemEscalateReply{Problem: problemOut(q, p), QuestionId: previous.ID, Reused: ptr(true), Decision: receipt}, nil
			case "answered":
				if receipt.Selected != nil && slices.ContainsFunc(d.Choices, func(c contract.ProblemDecisionChoice) bool {
					return sameDecisionResult(*receipt.Selected, c)
				}) {
					return contract.ProblemEscalateReply{Problem: problemOut(q, p), QuestionId: previous.ID, Reused: ptr(true), Decision: receipt}, nil
				}
			case "open":
				out, err = ensureProblemEscalationLink(q, p, previous.ID)
				out.Reused, out.Decision = ptr(true), receipt
				return out, err
			}
		}
	}
	rows, err := openProblemQuestions(q, p)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		if ownerDeadlineCard(row) {
			continue
		}
		if jsonPathString(row.Data, "problemId") != p.ID || deref(row.ProjectID) != deref(p.ProjectID) || problemDecisionOf(row) == nil {
			return out, escalationConflict(row.ID, "An open decision needs scope reconciliation by the coordinator")
		}
		if err := withdrawLifecycleDecision(q, row.ID, row.ProjectID, "Replaced by a new scoped decision. Answer the new card."); err != nil {
			return out, err
		}
	}
	if err := withdrawReplacedCards(q, p, rows); err != nil {
		return out, err
	}
	var card strings.Builder
	card.WriteString(decisionScopeText(d.Scope))
	for _, c := range d.Choices {
		fmt.Fprintf(&card, "\n%s: %s for %s", c.Label, c.Outcome, jsonBytes(c.Targets))
	}
	if receipt != nil {
		fmt.Fprintf(&card, "\n\nPrevious decision %s (%s)", receipt.QuestionCode, receipt.Status)
		if receipt.Scope != nil {
			card.WriteString("\n" + decisionScopeText(*receipt.Scope))
		}
		if c := receipt.Selected; c != nil {
			fmt.Fprintf(&card, "\nPrevious outcome: %s for %s", c.Outcome, jsonBytes(c.Targets))
		}
	}
	owner := ownerEmail(q)
	if owner == "" {
		return out, fail(409, "The Fleet owner is unavailable")
	}
	fields, err := recordMap(ask.Data)
	if err != nil {
		return out, err
	}
	fields["problemDecision"] = jsonBytes(d)
	ask.Text = card.String() + "\n\n" + ask.Text
	ask.Data, ask.Options = jsonBytes(fields), jsonBytes(labels)
	// The answer belongs to the Problem, not to a task or the asking session.
	ask.TaskID, ask.SessionID, ask.ProjectID, ask.AddressedTo = "", nil, deref(p.ProjectID), &owner
	out, err = insertProblemDecision(q, p, ask, owner, false)
	if err != nil {
		return out, err
	}
	row, err := q.db().TaskQuestion(q.ctx(), out.QuestionId)
	if err == nil {
		out.Decision = problemDecisionReceipt(p, row)
	}
	return out, err
}

func settleProblemDecision(q *Request, p db.Problem, settlement contract.ProblemDecisionSettlement, note string) error {
	if strings.TrimSpace(note) == "" {
		return fail(400, "Record the observed completion or reason for revocation in note")
	}
	row, err := latestProblemDecision(q, p)
	if err != nil {
		return err
	}
	d := problemDecisionReceipt(p, row)
	if d == nil || d.Selected == nil || (d.QuestionId != settlement.Question && d.QuestionCode != settlement.Question) {
		return fail(409, "The selected decision is no longer current. Read problem_get.")
	}
	switch settlement.Status {
	case "applied":
		if d.Selected.Outcome != "allow" || (d.Status != "answered" && d.Status != "applied") {
			return fail(409, "Only a current approval can be reported as applied")
		}
	case "revoked":
		if !answersInPerson(q) || !q.person.Owner {
			return fail(403, "Only the Fleet owner in person can revoke a decision")
		}
		if d.Status != "answered" && d.Status != "revoked" {
			return fail(409, "Only a current answer can be revoked")
		}
	default:
		return fail(400, "Use applied or revoked")
	}
	if d.Status == settlement.Status {
		return nil
	}
	if err := q.db().ProblemDecisionSettle(q.ctx(), db.ProblemDecisionSettleParams{ID: row.ID, Status: settlement.Status}); err != nil {
		return err
	}
	return audit(q, "question:"+row.ID, "problemDecisionStatus", d.Status, settlement.Status, auditExtra{ProjectID: p.ProjectID, Reason: note})
}

// The owner answers exactly the card they saw. A reopen, supersession or
// changed Problem link invalidates the old action even if the card is open.
func staleScopedProblemDecision(q *Request, row db.Question) (string, error) {
	p, err := q.db().ProblemLock(q.ctx(), jsonPathString(row.Data, "problemId"))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	receipt := problemDecisionReceipt(p, row)
	if p.ID == "" || deref(p.ProjectID) != deref(row.ProjectID) || deref(p.QuestionID) != row.ID || receipt.Status != "open" {
		return "The Problem decision changed. Read the current Problem and answer its current card.", nil
	}
	return "", nil
}
