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
	Trigger   string                                        // accepted | gap | cancel | replan | transfer | settle
	At        time.Time                                     // check time
	Gap       string                                        // why rows stay open
	Successor *db.Task                                      // transfer: the task that carries the open rows
	NextText  string                                        // replan: the rewritten expected outcome
	Source    string                                        // decision that added the NextText rows
	Observed  []contract.TaskRequirementEvidence            // what an unproven closure observed, with when; recorded on open rows
	Settle    map[string][]contract.TaskRequirementEvidence // row id -> its own matching evidence, with the time it was observed
	Waive     map[string]string                             // row id -> the named owner decision
}

var (
	reqListLine    = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
	reqControlLine = regexp.MustCompile(`(?i)^(landing|stop condition|time box|limits|background|context|facts)\b\s*[:—-]`)
	reqBackground  = regexp.MustCompile(`(?i)^(facts|background|context|limits|observed|problem|evidence)\b`)
	// One sentence that names the decision and its item, such as "Owner decision of 2 May (YouTrack X-1), item 7."
	reqCitation = regexp.MustCompile(`(?i)^owner (decision|request)\b[^.:]*\bitems? \d[^.:]*\.$`)
)

func requirementID(text string) string {
	return sha256hex([]byte(strings.ToLower(strings.Join(strings.Fields(text), " "))))[:12]
}

// requirementTexts: one item per list line, else per paragraph. Headings, delivery controls, limits, background and a
// line that only cites the owner decision are not requirements: a paragraph or list that names one of those, and a
// section under such a capital or # heading.
func requirementTexts(outcome string) []string {
	var items []string
	var cur []string
	item := false                            // inside a list item
	background := false                      // inside a background section
	under := -1                              // a skipped line ending in a colon, such as "Limits:", covers list items indented this far
	list, skip, blank := false, false, false // skip: inside a delivery control; blank: a blank line just ended a block
	flush := func() {
		s := strings.TrimSpace(strings.Join(cur, " "))
		// A paragraph that ends with a colon introduces what follows; it asks for nothing itself.
		if s != "" && !background && (item || !strings.HasSuffix(s, ":") && !reqCitation.MatchString(s)) {
			items = append(items, s)
		}
		item, cur = false, nil
	}
	for _, line := range strings.Split(outcome, "\n") {
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		indented := indent > 0
		list = reqListLine.MatchString(line)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			blank = true
			continue
		}
		if blank && !(indented && !list && (item || skip)) { // a block ends at a blank line unless an indented line continues it
			flush()
			skip = false
		}
		blank = false
		bare := strings.TrimSpace(reqListLine.ReplaceAllString(line, ""))
		switch {
		case !list && reqHeading(trimmed):
			flush()
			skip, under = false, -1
			background = reqBackground.MatchString(strings.TrimLeft(trimmed, "# "))
		case list && under >= 0 && indent >= under:
			flush()
			skip = true
		case reqControlLine.MatchString(bare):
			flush()
			skip, under = true, -1
			if strings.HasSuffix(bare, ":") {
				under = indent
				if list { // an item covers what is nested in it, not its siblings
					under++
				}
			}
		case list:
			flush()
			skip, item, under = false, true, -1
			cur = append(cur, reqListLine.ReplaceAllString(line, ""))
		case skip:
		default:
			under = -1
			cur = append(cur, trimmed)
		}
	}
	flush()
	return items
}

// reqHeading: a # line, or a short line in capitals such as FACTS or RESULT.
func reqHeading(s string) bool {
	return strings.HasPrefix(s, "#") ||
		len(strings.Fields(s)) <= 4 && strings.ToUpper(s) == s && strings.ToLower(s) != s && !strings.HasSuffix(s, ".")
}

// obligations: the task's rows without those an earlier split made of a heading, a limit or background of the present
// text. A row of an edited or replanned text stays: an edit never removes a requirement. Fleet's own reader-watch
// tasks carry a generated list of Problems, not an agreed plan.
func obligations(t db.Task) []contract.TaskRequirement {
	if deref(t.CreatedBy) == "fleet" && problemTaskTitle(t.Title) {
		return nil
	}
	outcome := strings.Join(strings.Fields(deref(t.ExpectedOutcome)), " ")
	current := map[string]bool{}
	for _, text := range requirementTexts(deref(t.ExpectedOutcome)) {
		current[requirementID(text)] = true
	}
	return slices.DeleteFunc(taskRequirementRowsOf(t), func(r contract.TaskRequirement) bool {
		return !current[r.Id] && strings.Contains(outcome, strings.Join(strings.Fields(r.Text), " "))
	})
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
	rows, settled, changed, err := applyRequirementClosure(t, c, at, func(r contract.TaskRequirement) ([]contract.TaskRequirementEvidence, error) {
		return carryRequirement(q, *c.Successor, t, r)
	})
	if err != nil {
		return nil, err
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

// applyRequirementClosure is the store-free part of reconcileTaskRequirements: the task's rows after closure c, the
// predecessor rows a proof settles, and whether anything changed. carry moves one open row to c.Successor (transfer
// only) and answers the successor's proof when it already has one.
func applyRequirementClosure(t db.Task, c requirementClosure, at string, carry func(contract.TaskRequirement) ([]contract.TaskRequirementEvidence, error)) ([]contract.TaskRequirement, []requirementSettled, bool, error) {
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
		{c.NextText, firstString(c.Source, "task:"+name+" review replan")},
	} {
		for _, text := range requirementTexts(add.text) {
			if id := requirementID(text); !index[id] {
				index[id] = true
				rows = append(rows, contract.TaskRequirement{Id: id, Text: text, SourceDecision: add.source, Disposition: reqOpen, Evidence: []contract.TaskRequirementEvidence{}})
			}
		}
	}
	gap := c.Gap
	changed := len(rows) != len(taskRequirementRowsOf(t))
	var settled []requirementSettled
	for i := range rows {
		r := &rows[i]
		before := fmt.Sprint(*r)
		if r.Disposition == reqSatisfied || r.Disposition == reqWaived {
			continue
		}
		refs := c.Settle[r.Id]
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
			by, err := carry(*r)
			if err != nil {
				return nil, nil, false, err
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
			for _, o := range c.Observed {
				if !slices.ContainsFunc(r.Evidence, func(e contract.TaskRequirementEvidence) bool { return e.Ref == o.Ref }) {
					r.Evidence = append(r.Evidence, o)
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
	return rows, settled, changed, nil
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
	if err := recordTaskRequirements(q, successor.ID); err != nil { // the successor's own rows and sources first
		return nil, err
	}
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
		if !slices.Contains(rows[i].Origins, origin) {
			rows[i].Origins = append(rows[i].Origins, origin)
		}
		if err := set(); err != nil {
			return nil, err
		}
		if rows[i].Disposition == reqSatisfied {
			return rows[i].Evidence, nil // the proof keeps its own check times
		}
		return nil, nil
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

// executionFinishedText is the retained finish time of an execution (ended_at), or "" when it has none.
func executionFinishedText(q *Request, id string) string {
	if e, err := q.db().ExecutionByID(q.ctx(), id); err == nil && e.EndedAt != nil {
		return timeText(e.EndedAt.UTC())
	}
	return ""
}
