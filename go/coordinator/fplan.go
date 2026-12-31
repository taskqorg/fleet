package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("fplan_get", fplanGet)
	op("fplan_apply", fplanApply)
}

type fplanEvidence struct {
	contract.FplanCheck
	Actor     string    `json:"actor"`
	Role      string    `json:"role"`
	CheckedAt time.Time `json:"checkedAt"`
}

type fplanItem struct {
	contract.FplanItem
	Version         int32          `json:"version"`
	ReportedBy      string         `json:"reportedBy,omitempty"`
	ReportedVersion string         `json:"reportedVersion,omitempty"`
	Evidence        *fplanEvidence `json:"evidence,omitempty"`
	Status          string         `json:"status"`
	StatusReason    string         `json:"statusReason,omitempty"` // why recorded evidence no longer counts
}

type fplanSnapshot struct {
	TaskID                   string                              `json:"taskId"`
	Revision                 int32                               `json:"revision"`
	AgreementVersion         int32                               `json:"agreementVersion"`
	RoundID                  string                              `json:"roundId"`
	RoundCode                string                              `json:"roundCode"`
	RoundAnswer              string                              `json:"roundAnswer"`
	Responsible              string                              `json:"responsible"`
	Goal                     string                              `json:"goal"`
	GoalCheck                string                              `json:"goalCheck"`
	GoalEvidenceRequirements []contract.FplanEvidenceRequirement `json:"goalEvidenceRequirements,omitempty"`
	Items                    []fplanItem                         `json:"items"`
	GoalVersion              int32                               `json:"goalVersion"`
	GoalEvidence             *fplanEvidence                      `json:"goalEvidence,omitempty"`
	GoalStatusReason         string                              `json:"goalStatusReason,omitempty"`
	goalConfirmed            bool
	Confirmed                bool   `json:"confirmed"`
	SummaryIssue             string `json:"summaryIssue,omitempty"`
	Handoff                  bool   `json:"handoff"`
	SeparateCheck            bool   `json:"separateCheck"`
	RequestSummary           bool   `json:"requestSummary"`
}

func fplanTask(q *Request, id string) (db.Task, error) {
	if !idOK(id) {
		return db.Task{}, fail(400, "Expected taskId")
	}
	task, err := taskLoad(q, id)
	if err == nil && (deref(task.ProjectID) == "" || q.hubProject != "" && q.hubProject != deref(task.ProjectID) ||
		q.checkProject != "" && q.checkProject != deref(task.ProjectID)) {
		err = errNotFound
	}
	return task, err
}

const fplanAmendmentVersion = "fplanAmendmentVersion"

// An amendment is pinned to the accepted decisions. Reports and verifications
// may advance the plan revision while its agreement version stays current.
func fplanAmendmentAllowed(q *Request, plan *fplanSnapshot, version int32) (bool, error) {
	if version <= 0 || version != plan.AgreementVersion {
		return false, nil
	}
	if err := fplanProjectStatus(q, plan); err != nil {
		return false, err
	}
	return !plan.goalConfirmed, nil
}

func fplanRoundVersion(row db.Question, task db.Task) int32 {
	if row.Kind != db.QuestionKindOperatorDecision || row.TombstonedAt != nil ||
		deref(row.TaskID) != task.ID || deref(row.ProjectID) != deref(task.ProjectID) || task.ProjectID == nil {
		return 0
	}
	version, _ := jsonAs[int32](recOf(row.Data)[fplanAmendmentVersion])
	return version
}

func currentFplanAgreement(q *Request, taskID string) (fplanSnapshot, error) {
	var plan fplanSnapshot
	latest, err := q.db().FplanLatest(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return plan, nil
	}
	if err != nil {
		return plan, err
	}
	err = json.Unmarshal(latest.Snapshot, &plan)
	return plan, err
}

func keepCompletedFplanRound(q *Request, row db.Question, task db.Task) (bool, error) {
	version := fplanRoundVersion(row, task)
	if version <= 0 {
		return false, nil
	}
	plan, err := currentFplanAgreement(q, task.ID)
	if err != nil {
		return false, err
	}
	return fplanAmendmentAllowed(q, &plan, version)
}

func prepareFplanRound(q *Request, r *contract.QuestionAskRequest) (int32, error) {
	id := deref(r.TaskId)
	if !idOK(id) {
		return 0, fail(400, "Expected taskId")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return 0, err
	}
	task, err := fplanTask(q, id)
	if err != nil {
		return 0, err
	}
	if deref(task.ProjectID) != r.ProjectId {
		return 0, errNotFound
	}
	if !mayDecideTask(q, id) {
		return 0, fail(403, "A task controller must record the agreement round")
	}
	if task.State == db.TaskStateCancelled {
		return 0, fail(409, "A cancelled anchor cannot start an agreement round")
	}
	plan, err := currentFplanAgreement(q, id)
	if err != nil {
		return 0, err
	}
	if plan.AgreementVersion == 0 && deref(task.HoldReason) != holdReasonFplan {
		return 0, fail(409, "The explicit anchor has no agreement")
	}
	if r.Choice == nil || len(r.Choice.UnsealedArtifacts) == 0 {
		allowed, err := fplanAmendmentAllowed(q, &plan, plan.AgreementVersion)
		if err != nil {
			return 0, err
		}
		if allowed {
			return plan.AgreementVersion, nil
		}
	}
	if task.State == db.TaskStateCompleted {
		return 0, fail(409, "A completed anchor requires an amendment of its current unconfirmed goal")
	}
	return 0, nil
}

func fplanGet(q *Request, r *contract.FplanGetRequest) (contract.FplanGetReply, error) {
	reply := contract.FplanGetReply{Plans: []json.RawMessage{}}
	task, err := fplanTask(q, r.TaskId)
	if err != nil {
		return reply, err
	}
	anchors, err := q.db().FplanAnchorsForTask(q.ctx(), db.FplanAnchorsForTaskParams{
		ProjectID: deref(task.ProjectID), LinkedTask: task.ID,
	})
	if err != nil {
		return reply, err
	}
	inherited := map[string][]fplanRemainderView{}
	sources, err := taskRemainderSources(q, task.ID, task.ProjectID)
	if err != nil {
		return reply, err
	}
	for _, source := range sources {
		for _, entry := range source.Agreement {
			inherited[entry.AnchorTaskID] = append(inherited[entry.AnchorTaskID], fplanRemainderView{
				SourceTaskID: source.TaskID, SourceTask: source.Task, remainderAgreement: entry,
			})
			if !slices.Contains(anchors, entry.AnchorTaskID) {
				anchors = append(anchors, entry.AnchorTaskID)
			}
		}
	}
	slices.Sort(anchors)
	for _, id := range anchors {
		if _, err := fplanTask(q, id); errors.Is(err, errNotFound) {
			continue
		} else if err != nil {
			return reply, err
		}
		rows, err := q.db().FplanHistory(q.ctx(), id)
		if err != nil {
			return reply, err
		}
		if len(rows) == 0 {
			continue
		}
		var plan fplanSnapshot
		if err := json.Unmarshal(rows[0].Snapshot, &plan); err != nil {
			return reply, err
		}
		if err := fplanProjectStatus(q, &plan); err != nil {
			return reply, err
		}
		view := map[string]any{"current": &plan}
		if remainder := inherited[id]; len(remainder) != 0 {
			view["remainder"] = remainder
		}
		anchor, err := fplanTask(q, id)
		if err != nil {
			return reply, err
		}
		if err := addFplanTrackerPreview(q, anchor, plan, view); err != nil {
			return reply, err
		}
		snapshots, err := signPlan(q, rows, &plan)
		if err != nil {
			return reply, err
		}
		if isTrue(r.History) {
			history := make([]map[string]any, 0, len(rows))
			for i, revision := range rows {
				history = append(history, map[string]any{
					"revision": revision.Revision, "recordedBy": revision.RecordedBy, "recordedAt": revision.RecordedAt,
					"snapshot": snapshots[i],
				})
			}
			view["history"] = history
		}
		reply.Plans = append(reply.Plans, jsonBytes(view))
	}
	return reply, nil
}

// signPlan names who acted in a plan and in its stored revisions, newest first, and returns the revisions' snapshots. Each
// signature is that of the time of the act: a report or a check counts from the first revision that holds it. The stored
// snapshots keep the actor, which the check of the verifier compares.
func signPlan(q *Request, rows []db.FplanHistoryRow, plan *fplanSnapshot) ([]fplanSnapshot, error) {
	first := map[string]time.Time{}
	var stored []*string
	var entries []contract.HistoryEntry
	add := func(by *string, act string, at time.Time) {
		if *by == "" {
			return
		}
		if _, known := first[act]; !known {
			first[act] = at
		}
		stored, entries = append(stored, by), append(entries, contract.HistoryEntry{Actor: by, At: float64(first[act].UnixMilli())})
	}
	addPlan := func(p *fplanSnapshot, at time.Time) {
		check := func(item string, e *fplanEvidence) {
			if e != nil {
				add(&e.Actor, "check "+item+string(jsonBytes(e)), at)
			}
		}
		check("", p.GoalEvidence)
		for i := range p.Items {
			item := &p.Items[i]
			add(&item.ReportedBy, "report "+item.Id+" "+item.ReportedBy+" "+item.ReportedVersion, at)
			check(item.Id, item.Evidence)
		}
	}
	snapshots := make([]fplanSnapshot, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		if err := json.Unmarshal(rows[i].Snapshot, &snapshots[i]); err != nil {
			return nil, err
		}
		add(&rows[i].RecordedBy, fmt.Sprint("revision ", rows[i].Revision), rows[i].RecordedAt)
		addPlan(&snapshots[i], rows[i].RecordedAt)
	}
	addPlan(plan, time.Now())
	err := resolveHistoryActors(q, entries)
	for i, e := range entries {
		*stored[i] = deref(e.Actor)
	}
	return snapshots, err
}

func fplanApply(q *Request, r *contract.FplanApplyRequest) (contract.FplanApplyReply, error) {
	var reply contract.FplanApplyReply
	if strings.TrimSpace(r.RequestId) == "" || q.caller != nil || q.person == nil || isViewer(q.person) {
		return reply, fail(403, "An authorized caller and requestId are required")
	}
	if r.Action == "revise" && idOK(r.TaskId) {
		if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
			return reply, err
		}
	}
	task, err := fplanTask(q, r.TaskId)
	if err != nil {
		return reply, err
	}
	switch r.Action {
	case "implement", "revise":
		if !mayDecideTask(q, task.ID) {
			return reply, fail(403, "Only a task controller outside its work can change an agreement")
		}
		if r.Agreement == nil || r.ItemId != nil || r.Evidence != nil || r.Version != nil {
			return reply, fail(400, "Supply the complete agreement")
		}
	case "report", "verify":
		if r.Agreement != nil || (r.Action == "verify") != (r.Evidence != nil) || (r.Action == "report") != (r.Version != nil) {
			return reply, fail(400, "Report supplies an item ID. Verify supplies evidence and an optional item ID")
		}
	default:
		return reply, fail(400, "Expected implement, revise, report or verify")
	}

	latest, err := q.db().FplanLatest(q.ctx(), task.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return reply, err
	}
	var plan fplanSnapshot
	if latest.Revision > 0 {
		if err := json.Unmarshal(latest.Snapshot, &plan); err != nil {
			return reply, err
		}
	}
	request := jsonBytes(r)
	prior, err := q.db().FplanRequest(q.ctx(), db.FplanRequestParams{TaskID: task.ID, RequestID: r.RequestId})
	if err == nil {
		var previous contract.FplanApplyRequest
		if err := json.Unmarshal(prior.Request, &previous); err != nil {
			return reply, err
		}
		if !bytes.Equal(request, jsonBytes(previous)) {
			return reply, fail(409, "Request identity conflict")
		}
		return fplanReply(q, plan)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return reply, err
	}
	if r.Action == "implement" && latest.Revision > 0 {
		raw, err := q.db().FplanImplementRequest(q.ctx(), task.ID)
		if err != nil {
			return reply, err
		}
		var original contract.FplanApplyRequest
		if err := json.Unmarshal(raw, &original); err != nil {
			return reply, err
		}
		if r.BaseRevision == 0 && reflect.DeepEqual(original.Agreement, r.Agreement) {
			return fplanReply(q, plan)
		}
		return reply, fail(409, "This agreement is already implemented. Read it and use revise")
	}
	if int64(latest.Revision) != r.BaseRevision || latest.Revision == 0 && r.Action != "implement" {
		return reply, fail(409, "Read the current plan before changing it")
	}
	plan.Revision = latest.Revision + 1
	who := fplanActor(q)
	if r.Agreement != nil {
		if task.State == db.TaskStateCancelled {
			return reply, fail(409, "A cancelled anchor cannot change its agreement")
		}
		if err := changeFplanAgreement(q, task, &plan, r.Agreement); err != nil {
			return reply, err
		}
	} else if err := recordFplanProgress(q, task, &plan, r, who); err != nil {
		return reply, err
	}
	if err := fplanProjectStatus(q, &plan); err != nil {
		return reply, err
	}
	if err := q.db().FplanRecord(q.ctx(), db.FplanRecordParams{
		TaskID: task.ID, ProjectID: deref(task.ProjectID), Revision: plan.Revision, RequestID: r.RequestId,
		Request: request, Snapshot: jsonBytes(plan), RecordedBy: who,
	}); err != nil {
		return reply, err
	}
	if r.Action == "implement" {
		if deref(task.HoldReason) != holdReasonFplan {
			return reply, fail(409, "Implement requires a task held for fplan")
		}
		if _, err := taskTransition(q, task.ID, "release", ""); err != nil {
			return reply, err
		}
	}
	if err := queueFplanTracker(q, task, plan); err != nil {
		return reply, err
	}
	return signedPlanReply(q, plan)
}

func signedPlanReply(q *Request, plan fplanSnapshot) (contract.FplanApplyReply, error) {
	rows, err := q.db().FplanHistory(q.ctx(), plan.TaskID)
	if err == nil {
		_, err = signPlan(q, rows, &plan)
	}
	return contract.FplanApplyReply{Plan: jsonBytes(plan)}, err
}

func fplanReply(q *Request, plan fplanSnapshot) (contract.FplanApplyReply, error) {
	if err := fplanProjectStatus(q, &plan); err != nil {
		return contract.FplanApplyReply{}, err
	}
	return signedPlanReply(q, plan)
}

var fplanItemID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func changeFplanAgreement(q *Request, task db.Task, plan *fplanSnapshot, a *contract.FplanAgreement) error {
	if !nonemptyFplanFields(a.Goal, a.GoalCheck, a.Responsible) || len(a.Items) == 0 {
		return fail(400, "Supply a goal, goal check, responsible party and accepted items")
	}
	round, err := q.db().TaskQuestion(q.ctx(), a.RoundId)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	if deref(round.TaskID) != task.ID || deref(round.ProjectID) != deref(task.ProjectID) ||
		round.Kind != db.QuestionKindOperatorDecision || round.State != db.QuestionStateAnswered || !nonemptyFplanFields(deref(round.Answer), deref(round.AnsweredBy)) {
		return fail(409, "Use an answered agreement question on this task")
	}
	proposal, ok := jsonAs[contract.FplanAgreement](recOf(round.Data)["fplanAgreement"])
	if !ok || fplanReplyKeepsHold(deref(round.Answer)) || !sameFplanDecisions(proposal, *a) {
		return fail(409, "Use the complete proposal from an agreement round answered implement")
	}
	completedAmendment := task.State == db.TaskStateCompleted
	previousGoalRequirements := fplanRequirements(task.ID, "", plan.GoalEvidenceRequirements)
	if completedAmendment {
		allowed, err := fplanAmendmentAllowed(q, plan, fplanRoundVersion(round, task))
		if err != nil {
			return err
		}
		if !allowed {
			return fail(409, "A completed anchor requires a new round for its current agreement with an unconfirmed goal")
		}
		if !sameFplanAmendment(proposal, *a) {
			return fail(409, "Submit the full approved amendment proposal")
		}
	}
	if a.SummaryIssue != nil && !youtrackIssueKey.MatchString(*a.SummaryIssue) {
		return fail(400, "Expected a YouTrack issue key")
	}
	goalRequirements := fplanRequirements(task.ID, "", a.GoalEvidenceRequirements)
	if err := fplanValidateRequirements(goalRequirements); err != nil {
		return err
	}
	goalRequirementsChanged := !reflect.DeepEqual(previousGoalRequirements, goalRequirements)
	if completedAmendment && len(previousGoalRequirements) > 0 && len(a.GoalEvidenceRequirements) == 0 {
		return fail(409, "Retain explicit evidence requirements for the goal")
	}
	requirementsChanged := goalRequirementsChanged
	previous, current := make(map[string]fplanItem), make(map[string]fplanItem)
	for _, item := range plan.Items {
		item.EvidenceRequirements = fplanRequirements(task.ID, item.Id, item.EvidenceRequirements)
		previous[item.Id] = item
	}
	items := make([]fplanItem, 0, len(a.Items))
	for _, entry := range a.Items {
		if !fplanItemID.MatchString(entry.Id) || !nonemptyFplanFields(entry.Outcome, entry.AcceptedOption, entry.Check, entry.Responsible, entry.Verifier, entry.NextStep) {
			return fail(400, "Every item needs an ID, accepted outcome and option, check, responsible party, verifier and next step")
		}
		if _, exists := current[entry.Id]; exists {
			return fail(400, "Duplicate outcome ID")
		}
		if completedAmendment && len(previous[entry.Id].EvidenceRequirements) > 0 && len(entry.EvidenceRequirements) == 0 {
			return fail(409, "Retain explicit evidence requirements for "+entry.Id)
		}
		entry.EvidenceRequirements = fplanRequirements(task.ID, entry.Id, entry.EvidenceRequirements)
		if err := fplanValidateRequirements(entry.EvidenceRequirements); err != nil {
			return err
		}
		slices.Sort(entry.TaskIds)
		entry.TaskIds = slices.Compact(entry.TaskIds)
		for _, id := range entry.TaskIds {
			linked, err := fplanTask(q, id)
			if err != nil {
				return err
			}
			if deref(linked.ProjectID) != deref(task.ProjectID) {
				return errNotFound
			}
		}
		old := previous[entry.Id]
		requirementsChanged = requirementsChanged || !reflect.DeepEqual(old.EvidenceRequirements, entry.EvidenceRequirements)
		if deref(old.ReplacedBy) != "" && deref(old.ReplacedBy) != deref(entry.ReplacedBy) {
			return fail(409, "Retain the recorded replacement on "+entry.Id)
		}
		item := fplanItem{FplanItem: entry, Version: plan.Revision}
		oldDefinition, newDefinition := old.FplanItem, entry
		oldDefinition.Responsible, oldDefinition.Verifier, oldDefinition.NextStep = "", "", ""
		newDefinition.Responsible, newDefinition.Verifier, newDefinition.NextStep = "", "", ""
		if reflect.DeepEqual(oldDefinition, newDefinition) {
			item.Version, item.ReportedBy, item.ReportedVersion, item.Evidence = old.Version, old.ReportedBy, old.ReportedVersion, old.Evidence
		}
		current[entry.Id] = item
		items = append(items, item)
	}
	for id := range previous {
		if _, exists := current[id]; !exists {
			return fail(409, "Retain or explicitly replace outcome "+id)
		}
	}
	for _, item := range items {
		seen := map[string]bool{item.Id: true}
		for next := deref(item.ReplacedBy); next != ""; next = deref(current[next].ReplacedBy) {
			if successor, exists := current[next]; !exists || seen[next] || successor.Id == "" {
				return fail(400, "Replacement must lead to a current outcome without a cycle")
			}
			if len(previous[item.Id].EvidenceRequirements) > 0 && len(current[next].EvidenceRequirements) == 0 {
				return fail(409, "A structured outcome requires a successor with evidence requirements")
			}
			seen[next] = true
		}
	}
	if plan.AgreementVersion != 0 && (requirementsChanged || completedAmendment) {
		previousRound, err := q.db().TaskQuestion(q.ctx(), plan.RoundID)
		if err != nil {
			return err
		}
		if round.AnsweredAt == nil || previousRound.AnsweredAt == nil || !round.AnsweredAt.After(*previousRound.AnsweredAt) {
			return fail(409, "This amendment needs a newly answered round")
		}
	}
	if plan.AgreementVersion != 0 && plan.RoundID == a.RoundId {
		if plan.Goal != a.Goal || plan.GoalCheck != a.GoalCheck || len(previous) != len(items) {
			return fail(409, "A change to accepted outcomes needs a newly answered round")
		}
		for _, item := range items {
			old := previous[item.Id]
			if old.Outcome != item.Outcome || old.AcceptedOption != item.AcceptedOption || old.Check != item.Check ||
				deref(old.ReplacedBy) != deref(item.ReplacedBy) {
				return fail(409, "A change to accepted outcomes needs a newly answered round")
			}
		}
	}
	affectsGoal := plan.Goal != a.Goal || plan.GoalCheck != a.GoalCheck || goalRequirementsChanged || len(previous) != len(items) ||
		slices.ContainsFunc(items, func(item fplanItem) bool { return item.Version == plan.Revision })
	plan.TaskID, plan.RoundID, plan.RoundCode, plan.RoundAnswer = task.ID, round.ID, deref(round.Code), deref(round.Answer)
	plan.Goal, plan.GoalCheck, plan.Responsible, plan.Items = a.Goal, a.GoalCheck, a.Responsible, items
	plan.GoalEvidenceRequirements = goalRequirements
	plan.AgreementVersion = plan.Revision
	if affectsGoal {
		plan.GoalVersion, plan.GoalEvidence = plan.Revision, nil
	}
	plan.SummaryIssue = deref(a.SummaryIssue)
	plan.Handoff, plan.SeparateCheck, plan.RequestSummary = isTrue(a.Handoff), isTrue(a.SeparateCheck), isTrue(a.RequestSummary)
	return nil
}

func sameFplanAmendment(proposal, submitted contract.FplanAgreement) bool {
	proposal.RoundId = submitted.RoundId
	byID := func(a, b contract.FplanItem) int { return strings.Compare(a.Id, b.Id) }
	proposal.Items, submitted.Items = slices.Clone(proposal.Items), slices.Clone(submitted.Items)
	slices.SortFunc(proposal.Items, byID)
	slices.SortFunc(submitted.Items, byID)
	return reflect.DeepEqual(proposal, submitted)
}

// The controller interprets free text before calling implement. These structured
// replies resolve proposals only and cannot serve as the decision to start.
var fplanPartialReply = regexp.MustCompile(`^(accept except [0-9]+|принять кроме [0-9]+|[0-9]+ ?[abcабв]|[0-9]+ (no|нет))$`)

func fplanReplyKeepsHold(answer string) bool {
	answer = strings.Join(strings.Fields(strings.ToLower(answer)), " ")
	answer = strings.TrimRight(answer, ".!")
	switch answer {
	case "accept", "принять", "no", "нет", "не реализуй", "do not implement", strings.ToLower(designRework):
		return true
	default:
		return fplanPartialReply.MatchString(answer)
	}
}

func sameFplanDecisions(proposed, submitted contract.FplanAgreement) bool {
	if proposed.Goal != submitted.Goal || proposed.GoalCheck != submitted.GoalCheck || len(proposed.Items) != len(submitted.Items) ||
		!reflect.DeepEqual(proposed.GoalEvidenceRequirements, submitted.GoalEvidenceRequirements) {
		return false
	}
	items := make(map[string]contract.FplanItem, len(proposed.Items))
	for _, item := range proposed.Items {
		items[item.Id] = item
	}
	if len(items) != len(proposed.Items) {
		return false
	}
	for _, item := range submitted.Items {
		source, ok := items[item.Id]
		if !ok || item.Outcome != source.Outcome || item.Check != source.Check ||
			!reflect.DeepEqual(item.EvidenceRequirements, source.EvidenceRequirements) ||
			item.AcceptedOption != source.AcceptedOption || item.Verifier != source.Verifier || deref(item.ReplacedBy) != deref(source.ReplacedBy) {
			return false
		}
	}
	return true
}

func nonemptyFplanFields(values ...string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return false
		}
	}
	return true
}

func recordFplanProgress(q *Request, task db.Task, plan *fplanSnapshot, r *contract.FplanApplyRequest, who string) error {
	index := slices.IndexFunc(plan.Items, func(item fplanItem) bool { return item.Id == deref(r.ItemId) })
	if index < 0 && (r.Action == "report" || r.ItemId != nil) {
		return fail(404, "Agreement item not found")
	}
	var item *fplanItem
	if index >= 0 {
		item = &plan.Items[index]
		if deref(item.ReplacedBy) != "" {
			return fail(409, "This outcome was replaced")
		}
	}
	role := firstString(strings.Join(q.person.Roles, ", "), "person")
	if q.person.Owner {
		role = "owner"
	}
	if q.hubFleet != nil {
		role = "outside-agent"
	}
	var session agentSession
	if execution, ok := strings.CutPrefix(q.agent, "execution:"); ok {
		e, err := getExecution(q, execution)
		if err != nil {
			return err
		}
		session, err = sessionByID(q, e.SessionID)
		if err != nil {
			return err
		}
		role = session.Role
	}
	if r.Action == "report" {
		if !mayDecideTask(q, task.ID) && session.TaskID != task.ID && !slices.Contains(item.TaskIds, session.TaskID) {
			return fail(403, "Reporting requires a linked worker or task controller")
		}
		if !nonemptyFplanFields(deref(r.Version)) {
			return fail(400, "Report the version produced")
		}
		if item.ReportedVersion == deref(r.Version) {
			return nil
		}
		item.ReportedBy, item.ReportedVersion = who, deref(r.Version)
		if item.Evidence == nil || item.Evidence.Version != item.ReportedVersion {
			item.Evidence, plan.GoalEvidence = nil, nil
		}
		return nil
	}
	independent := q.agent == "" && q.host == nil && mayDecideTask(q, task.ID)
	if detachedReview(&session) && session.ProjectID == deref(task.ProjectID) {
		target := session.ReviewTaskID
		role = firstString(session.Role, "reviewer")
		independent = target == task.ID || item != nil && slices.Contains(item.TaskIds, target)
	}
	reportedByVerifier := item != nil && fplanParty(item.ReportedBy) == fplanParty(who)
	if item == nil {
		reportedByVerifier = slices.ContainsFunc(plan.Items, func(i fplanItem) bool { return fplanParty(i.ReportedBy) == fplanParty(who) })
	}
	if !independent || reportedByVerifier {
		return fail(403, "Verification requires an independent reviewer")
	}
	check := r.Evidence
	if !fplanEvidenceLink(check.Link) ||
		!nonemptyFplanFields(check.Version, check.Observation) || check.Outcome != "passed" && check.Outcome != "failed" {
		return fail(400, "Supply a pass or failure, version, observation and HTTPS evidence link")
	}
	if item != nil && item.ReportedVersion != "" && item.ReportedVersion != check.Version {
		return fail(409, "Evidence version differs from the current work report")
	}
	version, itemID, requirements := plan.GoalVersion, "", plan.GoalEvidenceRequirements
	if item != nil {
		version, itemID, requirements = item.Version, item.Id, item.EvidenceRequirements
	}
	observed, err := time.Parse(time.RFC3339, check.ObservedAt)
	if err != nil || observed.After(time.Now()) || check.AgreementVersion != int64(version) {
		return fail(409, "Use the observed time and current agreement version for this check")
	}
	since, err := q.db().FplanRevisionRecordedAt(q.ctx(), db.FplanRevisionRecordedAtParams{TaskID: task.ID, Revision: version})
	if err != nil {
		return err
	}
	if observed.Before(since) {
		return fail(409, "The observation predates the applicable agreement version")
	}
	if check.Outcome == "passed" {
		if gap := fplanEvidenceGap(fplanRequirements(task.ID, itemID, requirements), check); gap != "" {
			return fail(409, gap)
		}
	}
	evidence := &fplanEvidence{FplanCheck: *check, Actor: who, Role: role, CheckedAt: observed}
	if item == nil {
		plan.GoalEvidence = evidence
	} else {
		item.Evidence = evidence
	}
	return nil
}

func fplanProjectStatus(q *Request, plan *fplanSnapshot) error {
	plan.GoalEvidenceRequirements = fplanRequirements(plan.TaskID, "", plan.GoalEvidenceRequirements)
	plan.GoalStatusReason = ""
	plan.goalConfirmed = plan.GoalEvidence != nil && plan.GoalEvidence.Outcome == "passed" &&
		plan.GoalEvidence.AgreementVersion == int64(plan.GoalVersion)
	if plan.goalConfirmed {
		plan.GoalStatusReason = fplanEvidenceGap(plan.GoalEvidenceRequirements, &plan.GoalEvidence.FplanCheck)
		plan.goalConfirmed = plan.GoalStatusReason == ""
	}
	allItemsConfirmed := true
	type workState struct {
		unavailable bool
		startedAt   *time.Time
	}
	work := map[string]workState{}
	for i := range plan.Items {
		item := &plan.Items[i]
		item.EvidenceRequirements = fplanRequirements(plan.TaskID, item.Id, item.EvidenceRequirements)
		item.Status, item.StatusReason = "awaiting_work", ""
		if deref(item.ReplacedBy) != "" {
			item.Status = "replaced"
			continue
		}
		if item.ReportedBy != "" {
			item.Status = "unverified"
		}
		valid := item.Evidence != nil && item.Evidence.AgreementVersion == int64(item.Version)
		if valid && item.Evidence.Outcome == "passed" {
			item.StatusReason = fplanEvidenceGap(item.EvidenceRequirements, &item.Evidence.FplanCheck)
			valid = item.StatusReason == ""
		}
		for _, id := range item.TaskIds {
			state, read := work[id]
			if !read {
				linked, err := fplanTask(q, id)
				if err != nil && !errors.Is(err, errNotFound) {
					return err
				}
				state.unavailable = err != nil || linked.State == db.TaskStateCancelled
				if !state.unavailable {
					latest, err := acceptanceExecution(q, id, false, nil)
					if err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
					state.startedAt = latest.StartedAt
				}
				work[id] = state
			}
			// The reason names the check, not the run: a further run must not change the summary and send it again.
			switch {
			case !valid:
			case state.unavailable:
				valid, item.StatusReason = false, "A work task was cancelled or is not available"
			case state.startedAt != nil && state.startedAt.After(item.Evidence.CheckedAt):
				valid, item.StatusReason = false, "A work task ran again after the check of "+item.Evidence.CheckedAt.UTC().Format("2 January, 15:04 UTC")
			}
			if plan.goalConfirmed && (state.unavailable || state.startedAt != nil && state.startedAt.After(plan.GoalEvidence.CheckedAt)) {
				plan.goalConfirmed = false
			}
		}
		if valid {
			item.Status = "failed"
			if item.Evidence.Outcome == "passed" {
				item.Status = "confirmed"
			}
		}
		allItemsConfirmed = allItemsConfirmed && item.Status == "confirmed"
	}
	plan.Confirmed = allItemsConfirmed && plan.goalConfirmed
	return nil
}

func fplanActor(q *Request) string {
	if q.hubFleet != nil {
		return q.hubFleet.session()
	}
	return actor(q, "")
}

// fplanParty: whose act it is for the independence of a check. All sessions of one outside connection are one party; an
// actor stored before plans named the session has the connection only.
func fplanParty(by string) string {
	if strings.HasPrefix(by, outsideSessionPrefix) {
		by, _, _ = strings.Cut(by, "/")
	}
	return by
}

func wakeFplanTaskChange(q *Request, task db.Task) error {
	if task.ProjectID == nil {
		return nil
	}
	anchors, err := q.db().FplanAnchorsForTask(q.ctx(), db.FplanAnchorsForTaskParams{ProjectID: *task.ProjectID, LinkedTask: task.ID})
	if err != nil {
		return err
	}
	for _, id := range anchors {
		if err := kitWake(q, fplanTrackerQueue, id, time.Now().Add(fplanSummaryQuiet)); err != nil {
			return err
		}
	}
	return nil
}

// A remainder links to the agreement version it received. It is a read path only, independent of item.TaskIds.
type remainderAgreement struct {
	AnchorTaskID     string `json:"anchorTaskId"`
	Revision         int32  `json:"revision"`
	AgreementVersion int32  `json:"agreementVersion"`
	ItemID           string `json:"itemId"`
	ItemVersion      int32  `json:"itemVersion"`
	Criterion        string `json:"criterion"`
	Disposition      string `json:"disposition"`
	Reason           string `json:"reason,omitempty"`
	EvidenceLink     string `json:"evidenceLink,omitempty"`
	EvidenceVersion  string `json:"evidenceVersion,omitempty"`
}

type fplanRemainderView struct {
	SourceTaskID string `json:"sourceTaskId"`
	SourceTask   string `json:"sourceTask"`
	remainderAgreement
}

func fplanRemainderAgreement(q *Request, source db.Task) ([]remainderAgreement, error) {
	if deref(source.ProjectID) == "" {
		return nil, nil
	}
	anchors, err := q.db().FplanAnchorsForTask(q.ctx(), db.FplanAnchorsForTaskParams{
		ProjectID: *source.ProjectID, LinkedTask: source.ID,
	})
	if err != nil {
		return nil, err
	}
	var entries []remainderAgreement
	for _, anchor := range anchors {
		if _, err := fplanTask(q, anchor); errors.Is(err, errNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		row, err := q.db().FplanLatest(q.ctx(), anchor)
		if err != nil {
			return nil, err
		}
		var plan fplanSnapshot
		if err := json.Unmarshal(row.Snapshot, &plan); err != nil {
			return nil, err
		}
		plan.Items = slices.DeleteFunc(plan.Items, func(item fplanItem) bool {
			return !slices.Contains(item.TaskIds, source.ID) && !(source.ID == anchor && len(item.TaskIds) == 0)
		})
		if err := fplanProjectStatus(q, &plan); err != nil {
			return nil, err
		}
		for _, item := range plan.Items {
			entry := remainderAgreement{AnchorTaskID: anchor, Revision: row.Revision, AgreementVersion: plan.AgreementVersion,
				ItemID: item.Id, ItemVersion: item.Version, Criterion: item.Check, Disposition: "carried",
				Reason: "Use this criterion to assess the named missing work. The source agreement owns the acceptance decision."}
			switch item.Status {
			case "confirmed":
				entry.Disposition, entry.Reason = "accepted_evidence", ""
				entry.EvidenceLink, entry.EvidenceVersion = item.Evidence.Link, item.Evidence.Version
			case "replaced":
				entry.Disposition, entry.Reason = "excluded", "Replaced by agreement item "+deref(item.ReplacedBy)+"."
			}
			entries = append(entries, entry)
		}
	}
	prior, err := taskRemainderSources(q, source.ID, source.ProjectID)
	if err != nil {
		return nil, err
	}
	for _, handoff := range prior {
		for _, entry := range handoff.Agreement {
			if !slices.ContainsFunc(entries, func(e remainderAgreement) bool {
				return e.AnchorTaskID == entry.AnchorTaskID && e.ItemID == entry.ItemID && e.Revision == entry.Revision
			}) {
				entries = append(entries, entry)
			}
		}
	}
	return entries, nil
}
