package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The remainder of a closing task (docs/contracts/task-lifecycle.md, Requirement rows). A task that completes hands
// every requirement nobody stated as built to a task that carries it on, and the daily summary says so once.
const (
	remainderField         = "task_remainder" // audit field the daily summary reads
	requirementAccountCode = "requirement_account_missing"
)

// requirementStated: what a work report said of one row.
type requirementStated struct {
	evidence, missing string
	tasks             []string // every task named as carrying it
}

// requirementAccount: per row what the task's succeeded work reports last said, up to the accepted run upTo ("": all).
// The entries of one report about one row add up. A task with one requirement has one place for a missing part: one
// named under an id the task does not have is said of that row.
func requirementAccount(q *Request, taskID, upTo string) (map[string]requirementStated, error) {
	reports, err := q.db().TaskReportedRequirements(q.ctx(), db.TaskReportedRequirementsParams{TaskID: taskID, UpTo: upTo})
	if err != nil {
		return nil, err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return nil, err
	}
	rows := obligations(t)
	out := map[string]requirementStated{}
	for _, report := range reports {
		var entries []contract.WorkerRequirement
		if json.Unmarshal(report.Requirements, &entries) != nil {
			continue
		}
		said := map[string]requirementStated{}
		for _, e := range entries {
			s, row := stated(report.ID, e), e.Id
			if len(rows) == 1 && s.unbuilt() {
				row = rows[0].Id
			}
			said[row] = said[row].and(s)
		}
		maps.Copy(out, said)
	}
	return out, nil
}

// unbuilt: the entry names a missing part, or the open task that carries one.
func (s requirementStated) unbuilt() bool { return s.missing != "" || len(s.tasks) > 0 }

// and: what two entries say of one row. A missing part or a carrying task in either stands, and then nothing is proof.
func (s requirementStated) and(o requirementStated) requirementStated {
	out := requirementStated{evidence: firstString(s.evidence, o.evidence), missing: firstString(s.missing, o.missing), tasks: slices.Concat(s.tasks, o.tasks)}
	if out.unbuilt() {
		out.evidence = ""
	}
	return out
}

// stated: one report entry; an entry that names something missing is never proof.
func stated(executionID string, e contract.WorkerRequirement) requirementStated {
	s := requirementStated{missing: strings.TrimSpace(deref(e.Missing))}
	if ref := strings.TrimSpace(deref(e.TaskId)); ref != "" {
		s.tasks = []string{ref}
	}
	if evidence := strings.TrimSpace(deref(e.Evidence)); evidence != "" && !s.unbuilt() {
		s.evidence = "execution " + executionID + " report: " + truncateRunes(evidence, 300)
	}
	return s
}

// remainderRows: every obligation the closure left open, whether unbuilt or built without its proof.
func remainderRows(t db.Task) []contract.TaskRequirement {
	return slices.DeleteFunc(obligations(t), func(r contract.TaskRequirement) bool { return r.Disposition != reqOpen })
}

// writerRequirementsUnstated asks the task's writer once for the rows its report leaves without a word. A second report
// is accepted as it is: what it does not state moves to a follow-up at closure, so an older host never loops.
func writerRequirementsUnstated(q *Request, sessionID, executionID string, incoming []contract.WorkerRequirement) (string, error) {
	link, err := q.db().AgentExecutionLink(q.ctx(), executionID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && deref(link.TaskID) == "" {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	s, err := sessionMaybe(q, sessionID)
	if err != nil || s == nil || s.CreatedBySessionID != "" && s.Branch != nil && !*s.Branch { // a review or a read-only helper
		return "", err
	}
	asked, err := q.db().WorkerDoneRejectedAs(q.ctx(), db.WorkerDoneRejectedAsParams{ExecutionID: executionID, Code: requirementAccountCode})
	if err != nil || asked {
		return "", err
	}
	return requirementsUnstated(q, *link.TaskID, incoming)
}

// requirementsUnstated: the refusal of a writer's success report that leaves open rows without a word, "" when none.
func requirementsUnstated(q *Request, taskID string, incoming []contract.WorkerRequirement) (string, error) {
	if err := recordTaskRequirements(q, taskID); err != nil {
		return "", err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return "", err
	}
	account, err := requirementAccount(q, taskID, "")
	if err != nil {
		return "", err
	}
	for _, e := range incoming {
		account[e.Id] = stated("", e)
	}
	all := obligations(t)
	if len(all) < 2 {
		return "", nil
	}
	var rows []string
	for _, r := range all {
		if _, ok := account[r.Id]; !ok && r.Disposition == reqOpen {
			rows = append(rows, r.Id+" \""+truncateRunes(r.Text, 80)+"\"")
		}
	}
	if len(rows) == 0 {
		return "", nil
	}
	return "Report worker_done again with `requirements`, one entry per row: {id, evidence} when built, {id, missing} when not" +
		", and taskId when an open task already carries it. Rows: " + strings.Join(rows, "; "), nil
}

// requirementBrief lists the open row ids in the writer's brief, so its first worker_done can account for them.
func requirementBrief(t db.Task) string {
	var rows []string
	all := obligations(t)
	for _, r := range all {
		if r.Disposition == reqOpen {
			rows = append(rows, r.Id+" \""+truncateRunes(r.Text, 60)+"\"")
		}
	}
	if len(rows) == 0 {
		return ""
	}
	return "\nIf you write this task's result, give worker_done `requirements`, one entry per row: {id, evidence} when built," +
		" {id, missing} when not (with taskId when an open task already carries it).\nRows: " + strings.Join(rows, "; ") + "\n"
}

// taskRemainder is what the owner is told: the closed task, the parts it closed without and who carries each.
type taskRemainder struct {
	Task  string          `json:"task"`
	Parts []remainderPart `json:"parts"`
}

type remainderPart struct {
	Text    string `json:"text"`
	Carrier string `json:"carrier"`
}

// lines: one daily summary line per part, so a long part never pushes another out.
func (r taskRemainder) lines() []contract.DailySummaryStopped {
	out := make([]contract.DailySummaryStopped, len(r.Parts))
	for i, p := range r.Parts {
		out[i] = contract.DailySummaryStopped{Title: dailySummaryCleanLine(r.Task),
			Reason: dailySummaryCleanLine("Closed without proof of this part, now in " + p.Carrier + ": " + p.Text)}
	}
	return out
}

// carryRemainder runs in the transaction that completes the task, after its rows were reconciled: it links the task a
// report named or creates one follow-up, marks the rows transferred and records what the owner is told. The follow-up
// starts by itself only when a report named a part missing; otherwise it is held, because someone has to look at what
// was built before a run starts.
func carryRemainder(q *Request, id, upTo string) error {
	t, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	rest := remainderRows(t)
	if len(rest) == 0 {
		return nil
	}
	account, err := requirementAccount(q, id, upTo)
	if err != nil {
		return err
	}
	why := func(r contract.TaskRequirement) string {
		return firstString(account[r.Id].missing, deref(r.Note), "no work report states that it was built")
	}
	carriers := map[string]db.Task{} // row id -> the named open task that carries it
	var unnamed []contract.TaskRequirement
	for _, r := range rest {
		for _, ref := range account[r.Id].tasks {
			successor, err := remainderCarrier(q, t, ref)
			if err != nil {
				return err
			}
			if successor != nil {
				carriers[r.Id] = *successor
				break
			}
		}
		if _, ok := carriers[r.Id]; !ok {
			unnamed = append(unnamed, r)
		}
	}
	if len(unnamed) > 0 {
		missing := slices.ContainsFunc(unnamed, func(r contract.TaskRequirement) bool { return account[r.Id].missing != "" })
		reasons := make([]string, len(unnamed))
		for i, r := range unnamed {
			reasons[i] = truncateRunes(r.Text, 40) + " — " + truncateRunes(strings.Join(strings.Fields(why(r)), " "), 200)
		}
		follow, err := remainderFollowUp(q, t, unnamed, reasons, !missing)
		if err != nil {
			return err
		}
		for _, r := range unnamed {
			carriers[r.Id] = follow
		}
	}
	told := taskRemainder{Task: firstString(deref(t.Code), t.ID) + " " + t.Title}
	rows := taskRequirementRowsOf(t)
	for i := range rows {
		r := &rows[i]
		successor, ok := carriers[r.Id]
		if !ok {
			continue
		}
		by, err := carryRequirement(q, successor, t, *r)
		if err != nil {
			return err
		}
		if len(by) > 0 { // the named task already proved this requirement
			requirementSettle(r, by, timeText(time.Now().UTC()))
			continue
		}
		r.Disposition, r.Successor = reqTransferred, strPtr(successor.ID)
		r.Assignee, r.Readback = strPtr(requirementAssignee(successor)), strPtr(requirementReadback(successor, r.Id))
		r.Note = strPtr(why(*r))
		told.Parts = append(told.Parts, remainderPart{Text: truncateRunes(r.Text, 80), Carrier: firstString(deref(successor.Code), successor.ID)})
	}
	if err := q.db().TaskSetRequirementRows(q.ctx(), db.TaskSetRequirementRowsParams{ID: t.ID, Rows: jsonBytes(rows)}); err != nil {
		return err
	}
	if len(told.Parts) == 0 {
		return nil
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

func remainderFollowUp(q *Request, t db.Task, rows []contract.TaskRequirement, reasons []string, held bool) (db.Task, error) {
	name := firstString(deref(t.Code), t.ID)
	outcome := "Background: agreed in " + name + ", which closed without these parts. Why: " + strings.Join(reasons, "; ") + "\n\n"
	for _, r := range rows {
		outcome += "- " + r.Text + "\n"
	}
	requirements := rawObject{}
	if impact := designImpactOf(t.CompletionRequirements); impact != "" {
		requirements["visualImpact"] = jsonBytes(impact)
	}
	id, err := insertTask(q, newTask{ProjectID: t.ProjectID, Title: truncateRunes("Remainder of "+name+": "+t.Title, 500), ExpectedOutcome: &outcome,
		CompletionRequirements: jsonBytes(requirements), Priority: &t.Priority, RepositoryID: t.RepositoryID,
		CreatedBy: "fleet", DirectedBy: deref(t.DirectedBy), Held: held, Carries: true})
	if err != nil {
		return db.Task{}, err
	}
	// The YouTrack issue of the closed task stays open until the follow-up closes too.
	if _, err := holdYoutrackIssue(q, t.ID, id); err != nil {
		return db.Task{}, err
	}
	return taskLoad(q, id)
}
