package main

import (
	"encoding/json"
	"errors"
	"fmt"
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
	id       string
	missing  string
	evidence string
	tasks    []string // every task named as carrying it
}

// namedParts: what the succeeded work reports up to the accepted run upTo ("": all) still name as missing.
func namedParts(q *Request, taskID, upTo string) ([]namedPart, error) {
	all, err := reportedParts(q, taskID, upTo)
	return missingParts(all), err
}

func reportedParts(q *Request, taskID, upTo string) ([]namedPart, error) {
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
	return mergeReportedParts(reports), nil
}

// mergeNamedParts: the entries of one report about one part add up; a later report replaces them, so a part it states as
// built is gone. A part nobody names as missing does not exist.
func mergeNamedParts(reports [][]contract.WorkerRequirement) []namedPart {
	return missingParts(mergeReportedParts(reports))
}

func missingParts(parts []namedPart) []namedPart {
	return slices.DeleteFunc(parts, func(p namedPart) bool { return p.missing == "" })
}

func mergeReportedParts(reports [][]contract.WorkerRequirement) []namedPart {
	said := map[string]namedPart{}
	for _, entries := range reports {
		now := map[string]namedPart{}
		for _, e := range entries {
			p := now[e.Id]
			p.id, p.missing = e.Id, firstString(p.missing, strings.TrimSpace(deref(e.Missing)))
			p.evidence = firstString(p.evidence, strings.TrimSpace(deref(e.Evidence)))
			if ref := strings.TrimSpace(deref(e.TaskId)); ref != "" {
				p.tasks = append(p.tasks, ref)
			}
			now[e.Id] = p
		}
		maps.Copy(said, now)
	}
	var out []namedPart
	for _, id := range slices.Sorted(maps.Keys(said)) {
		out = append(out, said[id])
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

type remainderCondition struct {
	Condition   string   `json:"condition"`
	Disposition string   `json:"disposition"`
	Detail      string   `json:"detail"`
	Evidence    []string `json:"evidence,omitempty"`
}

type remainderSource struct {
	TaskID     string               `json:"taskId"`
	Task       string               `json:"task"`
	Conditions []remainderCondition `json:"conditions"`
	Agreement  []remainderAgreement `json:"agreement,omitempty"`
}

const remainderSourceField = "task_remainder_source"

func taskRemainderSources(q *Request, t db.Task) ([]remainderSource, error) {
	rows, err := q.db().TaskRemainderSources(q.ctx(), db.TaskRemainderSourcesParams{
		Target: "task:" + t.ID, ProjectID: t.ProjectID,
	})
	if err != nil {
		return nil, err
	}
	out := make([]remainderSource, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// carryRemainder runs under the source task's closure lock. The source audit is also the receipt for the entire move.
func carryRemainder(q *Request, id, upTo, checkedLive string) error {
	if _, err := q.db().TaskRemainderTold(q.ctx(), "task:"+id); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	reported, err := reportedParts(q, id, upTo)
	if err != nil {
		return err
	}
	parts := missingParts(slices.Clone(reported))
	if len(parts) == 0 {
		return nil
	}
	t, err := q.db().TaskGet(q.ctx(), id)
	if err != nil {
		return err
	}
	policy := remainderRequirements(t, checkedLive)
	agreement, err := fplanRemainderAgreement(q, t)
	if err != nil {
		return err
	}
	name := firstString(deref(t.Code), t.ID)
	told := taskRemainder{Task: name + " " + t.Title}
	carried := map[string][]namedPart{}
	for _, p := range parts {
		carrierID := ""
		for _, ref := range p.tasks {
			carrier, err := remainderCarrier(q, t, policy, ref)
			if err != nil {
				return err
			}
			if carrier != nil {
				carrierID = carrier.ID
				break
			}
		}
		carried[carrierID] = append(carried[carrierID], p)
	}
	for _, carrierID := range slices.Sorted(maps.Keys(carried)) {
		assigned := carried[carrierID]
		source := remainderSource{TaskID: t.ID, Task: name, Agreement: agreement}
		for _, p := range assigned {
			source.Conditions = append(source.Conditions, remainderCondition{Condition: p.id, Disposition: "carried", Detail: p.missing})
		}
		for _, p := range reported {
			if p.missing == "" && p.evidence != "" {
				source.Conditions = append(source.Conditions, remainderCondition{Condition: p.id, Disposition: "reported_evidence",
					Detail: "The source report records evidence for this part.", Evidence: []string{p.evidence}})
			}
		}
		source.Conditions = append(source.Conditions, policy.conditions...)
		var carrier db.Task
		if carrierID == "" {
			carrier, err = remainderFollowUp(q, t, policy, source, assigned)
		} else {
			carrier, err = taskLoad(q, carrierID)
		}
		if err != nil {
			return err
		}
		if err := audit(q, "task:"+carrier.ID, remainderSourceField, nil, source, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return err
		}
		for _, p := range assigned {
			told.Parts = append(told.Parts, contract.TaskRemainderPart{Text: truncateRunes(p.missing, 80), Carrier: firstString(deref(carrier.Code), carrier.ID)})
		}
	}
	return audit(q, "task:"+t.ID, remainderField, nil, told, auditExtra{ProjectID: t.ProjectID})
}

// remainderCarrier accepts existing work only when it already meets the source's carried restrictions.
func remainderCarrier(q *Request, t db.Task, policy remainderPolicy, ref string) (*db.Task, error) {
	id := ref
	if code := strings.ToUpper(ref); strings.HasPrefix(code, "T-") && codePattern.FindString(code) == code {
		found, err := resolveCodes(q, []string{code})
		if err != nil {
			return nil, err
		}
		id = found[code].Id
	}
	if id == t.ID {
		return nil, nil
	}
	successor, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if deref(successor.ProjectID) != deref(t.ProjectID) || !openTask[string(successor.State)] {
		return nil, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return nil, err
	}
	successor, err = q.db().TaskGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !openTask[string(successor.State)] || deref(successor.ProjectID) != deref(t.ProjectID) ||
		!sameText(successor.RepositoryID, t.RepositoryID) ||
		!includesTaskPlacement(taskPlacementOf(successor.Placement), taskPlacementOf(t.Placement)) ||
		!policy.accepts(t, successor) {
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

func remainderFollowUp(q *Request, t db.Task, policy remainderPolicy, source remainderSource, parts []namedPart) (db.Task, error) {
	var outcome strings.Builder
	fmt.Fprintf(&outcome, "Background: agreed in %s, which closed without these parts.\n\n", source.Task)
	for _, p := range parts {
		fmt.Fprintf(&outcome, "- %s\n", p.missing)
	}
	if len(policy.conditions) != 0 {
		outcome.WriteString("\nConditions from the source task\n")
		for _, c := range policy.conditions {
			fmt.Fprintf(&outcome, "- %s (%s): %s\n", c.Condition, c.Disposition, strings.Join(strings.Fields(c.Detail), " "))
		}
	}
	for _, a := range source.Agreement {
		fmt.Fprintf(&outcome, "\nSource agreement item %s, version %d (revision %d, %s). Read the agreement for its criterion and evidence.\n",
			a.ItemID, a.ItemVersion, a.Revision, a.Disposition)
	}
	id, err := insertTask(q, newTask{ProjectID: t.ProjectID, Title: truncateRunes("Remainder of "+source.Task+": "+t.Title, 500), ExpectedOutcome: ptr(outcome.String()),
		CompletionRequirements: jsonBytes(policy.requirements), Priority: &t.Priority, RepositoryID: t.RepositoryID, Placement: taskPlacementOf(t.Placement),
		CreatedBy: "fleet", DirectedBy: deref(t.DirectedBy), Carries: true, Held: policy.hold != "", HoldReason: policy.hold})
	if err != nil {
		return db.Task{}, err
	}
	if _, err := holdYoutrackIssue(q, t.ID, id); err != nil {
		return db.Task{}, err
	}
	return taskLoad(q, id)
}

// Only task requirements travel here. Deliveries, receipts, and access grants stay on their original task.
type remainderPolicy struct {
	requirements rawObject
	conditions   []remainderCondition
	hold         string
}

func (p *remainderPolicy) carry(key string, value any, detail string) {
	p.requirements[key] = jsonBytes(value)
	p.conditions = append(p.conditions, remainderCondition{Condition: key, Disposition: "carried", Detail: detail})
}

func remainderRequirements(t db.Task, checkedLive string) remainderPolicy {
	p := remainderPolicy{requirements: rawObject{}}
	if impact := designImpactOf(t.CompletionRequirements); impact != "" {
		p.carry("visualImpact", impact, impact)
	}
	if t.RepositoryID != nil {
		p.conditions = append(p.conditions, remainderCondition{Condition: "repository", Disposition: "carried", Detail: *t.RepositoryID})
	}
	if placement := taskPlacementOf(t.Placement); placement != nil {
		p.conditions = append(p.conditions, remainderCondition{Condition: "placement", Disposition: "carried", Detail: taskPlacementLabel(placement)})
	}
	if taskRequiresHuman(t) {
		p.carry("acceptance", "human", "A person must accept the remaining result.")
	}
	if req, err := taskAcceptancePolicy(t); err == nil && req.AutoAccept != nil && !*req.AutoAccept {
		p.carry("autoAccept", false, "Automatic acceptance is disabled on the source task.")
	}
	check, err := taskLiveCheck(t)
	caps := taskRequiredCapabilities(t)
	if err == nil && check != "" && check == checkedLive {
		caps = slices.DeleteFunc(caps, func(name string) bool {
			if !slices.Contains(deliveryReads, name) {
				return false
			}
			p.conditions = append(p.conditions, remainderCondition{Condition: name, Disposition: "excluded",
				Detail: "This verifier read was for the accepted live check."})
			return true
		})
	}
	if len(caps) != 0 {
		p.carry("requiredCapabilities", caps, strings.Join(caps, ", "))
	}
	switch {
	case err != nil:
		p.hold = "The source live check needs correction before this remainder runs."
		p.conditions = append(p.conditions, remainderCondition{Condition: "liveCheck", Disposition: "held", Detail: err.Error()})
	case check != "" && check == checkedLive:
		proof := taskAcceptanceEvidenceFor(t)
		c := remainderCondition{Condition: "liveCheck", Disposition: "accepted_evidence", Detail: check}
		if proof != nil {
			c.Evidence = proof.Checked
		}
		p.conditions = append(p.conditions, c)
	case check != "":
		p.carry("liveCheck", check, check)
		if site := taskSiteTargetOf(t.CompletionRequirements); site != "" {
			p.carry("siteTargetId", site, site)
		}
	}
	var source rawObject
	if normalized, err := normalizeCompletionRequirements(t.CompletionRequirements); err == nil {
		_ = json.Unmarshal(normalized, &source)
	}
	for _, key := range slices.Sorted(maps.Keys(source)) {
		if _, carried := p.requirements[key]; carried ||
			key == "liveCheck" && (check != "" || p.hold != "") ||
			key == "requiredCapabilities" && len(taskRequiredCapabilities(t)) != 0 {
			continue
		}
		reason := "This setting belongs to the source task. The carrier uses its own result and delivery settings."
		if key == "siteTargetId" {
			reason = "The carrier has no outstanding typed live check bound to this site."
			if p.hold != "" {
				reason = "Site applicability awaits correction of the source live check."
			}
		}
		p.conditions = append(p.conditions, remainderCondition{Condition: key, Disposition: "excluded", Detail: reason})
	}
	return p
}

func (p remainderPolicy) accepts(source, carrier db.Task) bool {
	if p.hold != "" {
		return false
	}
	var have rawObject
	if cr, err := normalizeCompletionRequirements(carrier.CompletionRequirements); err == nil {
		_ = json.Unmarshal(cr, &have)
	}
	for key, want := range p.requirements {
		switch key {
		case "liveCheck":
			check, err := taskLiveCheck(carrier)
			expected, _ := jsonString(want)
			if err != nil || check != expected {
				return false
			}
		case "siteTargetId":
			expected, _ := jsonString(want)
			if !sameText(source.DirectedBy, carrier.DirectedBy) || taskSiteTargetOf(carrier.CompletionRequirements) != expected {
				return false
			}
		case "requiredCapabilities":
			caps := taskRequiredCapabilities(carrier)
			for _, capability := range jsonStrings(want) {
				if !slices.Contains(caps, capability) {
					return false
				}
			}
		case "acceptance":
			if !taskRequiresHuman(carrier) {
				return false
			}
		case "autoAccept":
			req, err := taskAcceptancePolicy(carrier)
			if err != nil || !taskRequiresHuman(carrier) && (req.AutoAccept == nil || *req.AutoAccept) {
				return false
			}
		default:
			if string(have[key]) != string(want) {
				return false
			}
		}
	}
	return true
}
