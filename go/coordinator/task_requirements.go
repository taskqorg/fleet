package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement rows (T-FLT-985, docs/contracts/task-lifecycle.md "Requirement rows"). Every distinct requirement of a
// task's expected outcome keeps one row in task.requirement_rows, next to acceptance_evidence. One function,
// reconcileTaskRequirements, computes them for every closure path: automatic and manual acceptance (acceptTaskResult),
// complete_with_gap and a gap close (taskTransition delivered_with_gap), review replan (reviewReplanApply), and
// replacement (supersedeTaskRecovery). A closure never drops a row: an unproven one stays open with an assignee and a
// readback pointer. Terminal cleanup (closeTerminalTaskLinks) closes questions and Problems only and never reads rows.
const (
	reqSatisfied   = "satisfied"
	reqOpen        = "open"
	reqTransferred = "transferred"
	reqWaived      = "waived"
)

type requirementClosure struct {
	Trigger   string              // accepted | gap | cancel | replan | transfer | settle
	Proven    []string            // evidence that proves every unsettled row (clean acceptance with its live check met)
	At        time.Time           // check time
	Gap       string              // why rows stay open
	Successor *db.Task            // transfer: the task that carries the open rows
	NextText  string              // replan: the rewritten expected outcome
	Settle    map[string][]string // row id -> its own matching evidence
	Waive     map[string]string   // row id -> the named owner decision
}

var (
	reqListLine    = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
	reqControlLine = regexp.MustCompile(`(?i)^(landing|stop condition|time box)\b\s*[:—-]`)
)

func requirementID(text string) string {
	return sha256hex([]byte(strings.ToLower(strings.Join(strings.Fields(text), " "))))[:12]
}

// requirementTexts: one item per list line, else per paragraph; delivery controls are not requirements.
func requirementTexts(outcome string) []string {
	var items []string
	var cur []string
	flush := func() {
		if s := strings.TrimSpace(strings.Join(cur, " ")); s != "" && !reqControlLine.MatchString(s) {
			items = append(items, s)
		}
		cur = nil
	}
	for _, line := range strings.Split(outcome, "\n") {
		switch {
		case strings.TrimSpace(line) == "":
			flush()
		case reqListLine.MatchString(line):
			flush()
			cur = append(cur, reqListLine.ReplaceAllString(line, ""))
		default:
			cur = append(cur, strings.TrimSpace(line))
		}
	}
	flush()
	return items
}

func taskRequirementRowsOf(t db.Task) []contract.TaskRequirement {
	var rows []contract.TaskRequirement
	if json.Unmarshal(t.RequirementRows, &rows) != nil {
		return nil
	}
	return rows
}

func requirementAssignee(t db.Task) string {
	return firstString(deref(t.DirectedBy), deref(t.CreatedBy), "fleet-pm")
}

func requirementReadback(t db.Task, id string) string {
	return fmt.Sprintf("task:%s/requirements/%s", firstString(deref(t.Code), t.ID), id)
}

// reconcileTaskRequirements computes the task's rows for a closure and stores them. It never removes a row.
func reconcileTaskRequirements(q *Request, t db.Task, c requirementClosure) ([]contract.TaskRequirement, error) {
	at := timeText(reqTime(c.At, time.Now().UTC()))
	rows := taskRequirementRowsOf(t)
	index := map[string]int{}
	for i, r := range rows {
		index[r.Id] = i
	}
	source := "task:" + firstString(deref(t.Code), t.ID) + " expected outcome"
	for _, text := range append(requirementTexts(deref(t.ExpectedOutcome)), requirementTexts(c.NextText)...) {
		id := requirementID(text)
		if _, ok := index[id]; !ok {
			index[id] = len(rows)
			rows = append(rows, contract.TaskRequirement{Id: id, Text: text, SourceDecision: source, Disposition: reqOpen, Evidence: []contract.TaskRequirementEvidence{}})
		}
	}
	changed := len(rows) != len(taskRequirementRowsOf(t))
	var settledOrigins []contract.TaskRequirementOrigin
	for i := range rows {
		r := &rows[i]
		before := *r
		if r.Disposition == reqSatisfied || r.Disposition == reqWaived {
			continue
		}
		refs := c.Settle[r.Id]
		if len(refs) == 0 && c.Trigger == "accepted" && len(c.Proven) > 0 && r.Disposition == reqOpen {
			refs = c.Proven
		}
		switch {
		case c.Waive[r.Id] != "":
			r.Disposition, r.Waiver = reqWaived, strPtr(c.Waive[r.Id])
			r.Assignee, r.Readback, r.Successor = nil, nil, nil
		case len(refs) > 0:
			for _, ref := range refs {
				r.Evidence = append(r.Evidence, contract.TaskRequirementEvidence{Ref: ref, CheckedAt: at})
			}
			r.Disposition = reqSatisfied
			r.Assignee, r.Readback, r.Successor = nil, nil, nil
			if r.Origin != nil {
				settledOrigins = append(settledOrigins, *r.Origin)
			}
		case c.Trigger == "transfer" && c.Successor != nil:
			r.Disposition, r.Successor = reqTransferred, strPtr(c.Successor.ID)
			r.Assignee, r.Readback = strPtr(requirementAssignee(*c.Successor)), strPtr(requirementReadback(*c.Successor, r.Id))
			if err := carryRequirement(q, *c.Successor, t, *r); err != nil {
				return nil, err
			}
		case c.Trigger == "accepted" || c.Trigger == "gap" || c.Trigger == "cancel":
			// Unproven at closure: open and tracked, never dropped.
			r.Disposition = reqOpen
			r.Assignee, r.Readback = strPtr(requirementAssignee(t)), strPtr(requirementReadback(t, r.Id))
			if c.Gap != "" {
				r.Note = strPtr(c.Gap)
			}
		}
		if fmt.Sprint(*r) != fmt.Sprint(before) {
			changed = true
		}
	}
	if changed {
		if err := q.db().TaskSetRequirementRows(q.ctx(), db.TaskSetRequirementRowsParams{ID: t.ID, Rows: jsonBytes(rows)}); err != nil {
			return nil, err
		}
	}
	// A successor's proof settles the predecessor's linked row only.
	for _, o := range settledOrigins {
		pred, err := taskLoad(q, o.TaskId)
		if err != nil {
			return nil, err
		}
		if _, err := reconcileTaskRequirements(q, pred, requirementClosure{Trigger: "settle", At: c.At,
			Settle: map[string][]string{o.RowId: {"settled by successor " + firstString(deref(t.Code), t.ID)}}}); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// carryRequirement adds the open row to the successor, linked to its origin; an equal requirement already there is linked.
func carryRequirement(q *Request, successor, from db.Task, r contract.TaskRequirement) error {
	successor, err := taskLoad(q, successor.ID) // rows another carry just wrote
	if err != nil {
		return err
	}
	rows := taskRequirementRowsOf(successor)
	origin := &contract.TaskRequirementOrigin{TaskId: from.ID, RowId: r.Id}
	for i := range rows {
		if rows[i].Id == r.Id {
			rows[i].Origin = origin
			return q.db().TaskSetRequirementRows(q.ctx(), db.TaskSetRequirementRowsParams{ID: successor.ID, Rows: jsonBytes(rows)})
		}
	}
	rows = append(rows, contract.TaskRequirement{
		Id: r.Id, Text: r.Text, SourceDecision: r.SourceDecision + " (transferred from " + firstString(deref(from.Code), from.ID) + ")",
		Disposition: reqOpen, Evidence: []contract.TaskRequirementEvidence{}, Origin: origin,
		Assignee: strPtr(requirementAssignee(successor)), Readback: strPtr(requirementReadback(successor, r.Id)),
	})
	return q.db().TaskSetRequirementRows(q.ctx(), db.TaskSetRequirementRowsParams{ID: successor.ID, Rows: jsonBytes(rows)})
}

func reqTime(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}
