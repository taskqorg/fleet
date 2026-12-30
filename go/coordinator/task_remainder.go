package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The remainder of a closing task (docs/contracts/task-lifecycle.md, Remainder): only the parts a work report names as
// missing go on, to the open task the report names or to one follow-up. The daily summary says so once.
const remainderField = "task_remainder" // audit field the daily summary reads

// namedPart: one part a work report names as missing, under the reporter's own id.
type namedPart struct {
	id      string
	missing string
	tasks   []string // every task named as carrying it
}

// namedParts: what the succeeded work reports up to the accepted run upTo ("": all) still name as missing.
func namedParts(q *Request, taskID, upTo string) ([]namedPart, error) {
	rows, err := q.db().TaskReportedRequirements(q.ctx(), db.TaskReportedRequirementsParams{TaskID: taskID, UpTo: upTo})
	if err != nil {
		return nil, err
	}
	reports := make([][]contract.WorkerRequirement, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row.Requirements, &reports[i]); err != nil {
			return nil, err
		}
	}
	return mergeNamedParts(reports), nil
}

// mergeNamedParts: the entries of one report about one part add up; a later report replaces them, so a part it states as
// built is gone. A part nobody names as missing does not exist.
func mergeNamedParts(reports [][]contract.WorkerRequirement) []namedPart {
	said := map[string]namedPart{}
	for _, entries := range reports {
		now := map[string]namedPart{}
		for _, e := range entries {
			p := now[e.Id]
			p.id, p.missing = e.Id, firstString(p.missing, strings.TrimSpace(deref(e.Missing)))
			if ref := strings.TrimSpace(deref(e.TaskId)); ref != "" {
				p.tasks = append(p.tasks, ref)
			}
			now[e.Id] = p
		}
		maps.Copy(said, now)
	}
	var out []namedPart
	for _, id := range slices.Sorted(maps.Keys(said)) {
		if said[id].missing != "" {
			out = append(out, said[id])
		}
	}
	return out
}

// taskRemainder is what the owner is told: the closed task, the parts it closed without and who carries each.
type taskRemainder struct {
	Task  string                       `json:"task"`
	Parts []contract.TaskRemainderPart `json:"parts"`
}

// lines: one daily summary line per part, so a long part never pushes another out.
func (r taskRemainder) lines() []contract.DailySummaryStopped {
	out := make([]contract.DailySummaryStopped, len(r.Parts))
	for i, p := range r.Parts {
		out[i] = contract.DailySummaryStopped{Title: dailySummaryCleanLine(r.Task),
			Reason: dailySummaryCleanLine("Closed without this part, now in " + p.Carrier + ": " + p.Text)}
	}
	return out
}

// carryRemainder runs in the transaction that completes the task: each named part goes to the first open task a report
// named for it, the others to one new follow-up.
func carryRemainder(q *Request, id, upTo string) error {
	parts, err := namedParts(q, id, upTo)
	if err != nil || len(parts) == 0 {
		return err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	told := taskRemainder{Task: firstString(deref(t.Code), t.ID) + " " + t.Title}
	var unnamed []string
	for _, p := range parts {
		var carrier *db.Task
		for _, ref := range p.tasks {
			if carrier, err = remainderCarrier(q, t, ref); err != nil {
				return err
			}
			if carrier != nil {
				break
			}
		}
		if carrier == nil {
			unnamed = append(unnamed, p.missing)
			continue
		}
		told.Parts = append(told.Parts, contract.TaskRemainderPart{Text: truncateRunes(p.missing, 80), Carrier: firstString(deref(carrier.Code), carrier.ID)})
	}
	if len(unnamed) > 0 {
		follow, err := remainderFollowUp(q, t, unnamed)
		if err != nil {
			return err
		}
		for _, text := range unnamed {
			told.Parts = append(told.Parts, contract.TaskRemainderPart{Text: truncateRunes(text, 80), Carrier: firstString(deref(follow.Code), follow.ID)})
		}
	}
	return audit(q, "task:"+t.ID, remainderField, nil, told, auditExtra{ProjectID: t.ProjectID})
}

// remainderCarrier: the named task when it is another open task of the same project, else nil.
func remainderCarrier(q *Request, t db.Task, ref string) (*db.Task, error) {
	id := ref
	if code := strings.ToUpper(ref); strings.HasPrefix(code, "T-") && codePattern.FindString(code) == code {
		found, err := resolveCodes(q, []string{code})
		if err != nil {
			return nil, err
		}
		id = found[code].Id
	}
	successor, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if successor.ID == t.ID || deref(successor.ProjectID) != deref(t.ProjectID) || !openTask[string(successor.State)] {
		return nil, nil
	}
	if !includesTaskPlacement(taskPlacementOf(successor.Placement), taskPlacementOf(t.Placement)) {
		return nil, nil
	}
	if held, err := holdYoutrackIssue(q, t.ID, successor.ID); err != nil || !held {
		return nil, err
	}
	return &successor, nil
}

// holdYoutrackIssue keeps the closed task's issue open on the carrier: false when the carrier belongs to another issue.
func holdYoutrackIssue(q *Request, closed, carrier string) (bool, error) {
	link, err := q.db().YoutrackTaskByID(q.ctx(), closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	own, err := q.db().YoutrackTaskByID(q.ctx(), carrier)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, q.db().YoutrackFollowUpInsert(q.ctx(), db.YoutrackFollowUpInsertParams{TaskID: carrier, BindingID: link.BindingID, IssueID: link.IssueID, ProjectID: link.ProjectID})
	}
	return err == nil && own.BindingID == link.BindingID && own.IssueID == link.IssueID, err
}

func remainderFollowUp(q *Request, t db.Task, parts []string) (db.Task, error) {
	name := firstString(deref(t.Code), t.ID)
	outcome := "Background: agreed in " + name + ", which closed without these parts.\n\n- " + strings.Join(parts, "\n- ") + "\n"
	requirements := rawObject{}
	if impact := designImpactOf(t.CompletionRequirements); impact != "" {
		requirements["visualImpact"] = jsonBytes(impact)
	}
	id, err := insertTask(q, newTask{ProjectID: t.ProjectID, Title: truncateRunes("Remainder of "+name+": "+t.Title, 500), ExpectedOutcome: &outcome,
		CompletionRequirements: jsonBytes(requirements), Priority: &t.Priority, RepositoryID: t.RepositoryID, Placement: taskPlacementOf(t.Placement),
		CreatedBy: "fleet", DirectedBy: deref(t.DirectedBy), Carries: true})
	if err != nil {
		return db.Task{}, err
	}
	// The YouTrack issue of the closed task stays open until the follow-up closes too.
	if _, err := holdYoutrackIssue(q, t.ID, id); err != nil {
		return db.Task{}, err
	}
	return taskLoad(q, id)
}
