package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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
	OldText   string              // replan: the text the owner first approved, kept when an edit already replaced it
	Source    string              // decision that added the NextText rows
	Observed  []string            // what an unproven closure observed; recorded on open rows
	Auto      bool                // automatic acceptance: its proof covers the result, not each row
	Settle    map[string][]contract.TaskRequirementEvidence // row id -> its own matching evidence, with the time it was observed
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
		if s := strings.TrimSpace(strings.Join(cur, " ")); s != "" {
			items = append(items, s)
		}
		cur = nil
	}
	skip := false // a delivery control and its continuation lines
	for _, line := range strings.Split(outcome, "\n") {
		switch {
		case strings.TrimSpace(line) == "":
			flush()
			skip = false
		case reqControlLine.MatchString(strings.TrimSpace(reqListLine.ReplaceAllString(line, ""))):
			flush()
			skip = true
		case reqListLine.MatchString(line):
			flush()
			skip = false
			cur = append(cur, reqListLine.ReplaceAllString(line, ""))
		case skip:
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
	index := map[string]bool{}
	for _, r := range rows {
		index[r.Id] = true
	}
	name := firstString(deref(t.Code), t.ID)
	for _, add := range []struct {
		text, source string
	}{
		{deref(t.ExpectedOutcome), "task:" + name + " expected outcome"},
		{c.OldText, "task:" + name + " expected outcome (before the replan)"},
		{c.NextText, firstString(c.Source, "task:"+name+" review replan")},
	} {
		for _, text := range requirementTexts(add.text) {
			if id := requirementID(text); !index[id] {
				index[id] = true
				rows = append(rows, contract.TaskRequirement{Id: id, Text: text, SourceDecision: add.source, Disposition: reqOpen, Evidence: []contract.TaskRequirementEvidence{}})
			}
		}
	}
	// Automatic acceptance proves the result, not any one requirement: it settles no row (a person's acceptance,
	// or proof for the row itself, does).
	proven, gap := c.Proven, c.Gap
	if c.Auto && len(proven) > 0 {
		proven, gap = nil, firstString(gap, "automatic acceptance proved the result, not each requirement")
	}
	changed := len(rows) != len(taskRequirementRowsOf(t))
	var settled []requirementSettled
	for i := range rows {
		r := &rows[i]
		before := fmt.Sprint(*r)
		if r.Disposition == reqSatisfied || r.Disposition == reqWaived {
			continue
		}
		refs := c.Settle[r.Id]
		if len(refs) == 0 && c.Trigger == "accepted" && r.Disposition == reqOpen {
			for _, ref := range proven {
				refs = append(refs, contract.TaskRequirementEvidence{Ref: ref})
			}
		}
		switch {
		case c.Waive[r.Id] != "":
			r.Disposition, r.Waiver = reqWaived, strPtr(c.Waive[r.Id])
			r.Assignee, r.Readback, r.Successor = nil, nil, nil
		case len(refs) > 0:
			requirementSettle(r, refs, at)
			for _, o := range r.Origins {
				settled = append(settled, requirementSettled{o, r.Evidence})
			}
		case c.Trigger == "transfer" && c.Successor != nil:
			by, err := carryRequirement(q, *c.Successor, t, *r)
			if err != nil {
				return nil, err
			}
			if len(by) > 0 { // the successor already proved this requirement
				requirementSettle(r, by, at)
				break
			}
			r.Disposition, r.Successor = reqTransferred, strPtr(c.Successor.ID)
			r.Assignee, r.Readback = strPtr(requirementAssignee(*c.Successor)), strPtr(requirementReadback(*c.Successor, r.Id))
		case c.Trigger == "accepted" || c.Trigger == "gap" || c.Trigger == "cancel":
			// Unproven at closure: open and tracked, never dropped, with what was observed.
			if gap != "" {
				r.Note = strPtr(gap)
			}
			for _, ref := range c.Observed {
				if !slices.ContainsFunc(r.Evidence, func(e contract.TaskRequirementEvidence) bool { return e.Ref == ref }) {
					r.Evidence = append(r.Evidence, contract.TaskRequirementEvidence{Ref: ref, CheckedAt: at})
				}
			}
		}
		if r.Disposition == reqOpen && (r.Assignee == nil || r.Readback == nil) {
			r.Assignee, r.Readback = strPtr(requirementAssignee(t)), strPtr(requirementReadback(t, r.Id))
		}
		if fmt.Sprint(*r) != before {
			changed = true
		}
	}
	if changed {
		if err := q.db().TaskSetRequirementRows(q.ctx(), db.TaskSetRequirementRowsParams{ID: t.ID, Rows: jsonBytes(rows)}); err != nil {
			return nil, err
		}
	}
	// A successor's proof settles the predecessors' linked rows only.
	for _, o := range settled {
		pred, err := taskLoad(q, o.TaskId)
		if err != nil {
			return nil, err
		}
		if _, err := reconcileTaskRequirements(q, pred, requirementClosure{Trigger: "settle", At: c.At,
			Settle: map[string][]contract.TaskRequirementEvidence{o.RowId: o.evidence}}); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

type requirementSettled struct {
	contract.TaskRequirementOrigin
	evidence []contract.TaskRequirementEvidence
}

func requirementSettle(r *contract.TaskRequirement, refs []contract.TaskRequirementEvidence, at string) {
	for _, e := range refs {
		if e.CheckedAt == "" {
			e.CheckedAt = at
		}
		r.Evidence = append(r.Evidence, e)
	}
	r.Disposition = reqSatisfied
	r.Assignee, r.Readback, r.Successor, r.Note = nil, nil, nil, nil
}

// carryRequirement adds the open row to the successor, linked to its origin, or links the equal row already there. It
// answers the proof refs when that row is already satisfied: the predecessor row settles on them.
func carryRequirement(q *Request, successor, from db.Task, r contract.TaskRequirement) ([]contract.TaskRequirementEvidence, error) {
	successor, err := taskLoad(q, successor.ID) // rows another carry just wrote
	if err != nil {
		return nil, err
	}
	rows := taskRequirementRowsOf(successor)
	origin := contract.TaskRequirementOrigin{TaskId: from.ID, RowId: r.Id}
	set := func() error {
		return q.db().TaskSetRequirementRows(q.ctx(), db.TaskSetRequirementRowsParams{ID: successor.ID, Rows: jsonBytes(rows)})
	}
	for i := range rows {
		if rows[i].Id != r.Id {
			continue
		}
		if rows[i].Disposition == reqSatisfied {
			return rows[i].Evidence, nil // the proof keeps its own check times
		}
		if !slices.Contains(rows[i].Origins, origin) {
			rows[i].Origins = append(rows[i].Origins, origin)
		}
		return nil, set()
	}
	rows = append(rows, contract.TaskRequirement{
		Id: r.Id, Text: r.Text, SourceDecision: r.SourceDecision + " (transferred from " + firstString(deref(from.Code), from.ID) + ")",
		Disposition: reqOpen, Evidence: []contract.TaskRequirementEvidence{}, Origins: []contract.TaskRequirementOrigin{origin},
		Assignee: strPtr(requirementAssignee(successor)), Readback: strPtr(requirementReadback(successor, r.Id)),
	})
	return nil, set()
}

func reqTime(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// recordTaskRequirements stores the rows of the text now in force, so a later edit cannot lose an original requirement.
func recordTaskRequirements(q *Request, id string) error {
	t, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	_, err = reconcileTaskRequirements(q, t, requirementClosure{Trigger: "record"})
	return err
}
