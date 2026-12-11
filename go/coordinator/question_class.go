package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	questionClassOwnerAction   = "owner_action"
	questionClassOwnerDecision = "owner_decision"
	questionClassInformation   = "information"

	awaitingDelivered = "delivered"
)

// classifyQuestion assigns the declared class stored on every question row (owner decision 2026-12-09, T-FLT-756).
// Only owner_action and owner_decision reach the owner's inbox and Telegram; information goes to the task and daily summary.
func classifyQuestion(explicit, kind, askedBy string, options, data []byte) string {
	// Mandatory classifications that cannot be elevated to owner inbox/Telegram:
	// acceptance is a task state, never an open question; technical blockers route to bots/PMs;
	// task recovery prompts and operational alerts stay passive/informational.
	if kind == "acceptance" {
		return questionClassInformation
	}
	var m map[string]json.RawMessage
	if len(data) > 0 {
		_ = json.Unmarshal(data, &m)
	}
	strField := func(k string) string {
		var s string
		if raw, ok := m[k]; ok {
			_ = json.Unmarshal(raw, &s)
		}
		return s
	}
	boolField := func(k string) bool {
		var b bool
		if raw, ok := m[k]; ok {
			_ = json.Unmarshal(raw, &b)
		}
		return b
	}
	hasAny := func(keys ...string) bool {
		for _, k := range keys {
			if raw, ok := m[k]; ok && len(raw) > 0 && string(raw) != "null" {
				return true
			}
		}
		return false
	}

	blocker := strField("blocker")
	if blocker == "technical" {
		return questionClassInformation
	}
	if hasAny("taskRecovery") || boolField("idle") || hasAny("cause") {
		return questionClassInformation
	}
	if explicit == questionClassInformation {
		return questionClassInformation
	}

	escalation := strField("escalation")
	if kind == "secret" ||
		hasAny("access", "siteAccessKeys", "budgetAsk", "budget", "approval", "ownerAction", "peopleFile", "appsEdge", "projectApp", "serviceGrant") ||
		escalation == "only-you" ||
		blocker == "access" || blocker == "authority" {
		return questionClassOwnerAction
	}

	if hasAny("designOffer", "unsealedDesign", "productChoice", "deliveryAuthority", "taskFailureTriage", "stallEscalation", "problemId") ||
		escalation == "product" || escalation == "authority" || escalation == "work-stall" || escalation == "closed-change" ||
		blocker == "product" || kind == "rating" {
		return questionClassOwnerDecision
	}

	if askedBy == "fleet" && kind == "operator_decision" {
		return questionClassInformation
	}
	if kind == "operator_decision" || kind == "agent_question" {
		if len(tgChoices(options)) >= 2 {
			return questionClassOwnerDecision
		}
		return questionClassInformation
	}
	return questionClassInformation
}

// isTechnicalQuestionData reports whether raw question data marks a technical blocker.
func isTechnicalQuestionData(data []byte) bool {
	var d struct {
		Blocker string `json:"blocker"`
	}
	return len(data) > 0 && json.Unmarshal(data, &d) == nil && d.Blocker == "technical"
}

// preventTechnicalOwnerRouting enforces owner-question-routing at creation/addressing time:
// technical questions go to a party that can act on them (project PM or duty bot), never to the owner by default.
func preventTechnicalOwnerRouting(q *Request, holder string, data []byte, projectID string) (string, error) {
	if !isTechnicalQuestionData(data) {
		return holder, nil
	}
	if strings.HasPrefix(holder, "bot:") {
		return holder, nil
	}
	// Never allow a technical blocker to be addressed to the owner or left unaddressed (which defaults to owner).
	if holder == "" || strings.EqualFold(holder, ownerEmail(q)) {
		duties, err := problemDuties(q)
		if err == nil {
			if botID := nextRunningDutyBot(q, duties, projectID, ""); botID != "" {
				return "bot:" + botID, nil
			}
		}
		return "", fail(409, "Technical questions cannot be routed to the owner; assign a project PM or duty bot, or record via task recovery")
	}
	return holder, nil
}

// taskAcceptanceEvidence records who accepted a task and what was checked (EGM 2026-12-09).
type taskAcceptanceEvidence struct {
	Actor         string   `json:"actor"`
	ByPerson      bool     `json:"byPerson"`
	PolicyOrBot   string   `json:"policyOrBot,omitempty"`
	Checked       []string `json:"checked"`
	DeliveryProof string   `json:"deliveryProof,omitempty"`
	LiveCheck     string   `json:"liveCheck,omitempty"`
	PolicySource  string   `json:"policySource,omitempty"`
	Display       string   `json:"display,omitempty"`
}

func isPersonActor(q *Request, by string) bool {
	if strings.HasPrefix(by, "fleet") || strings.HasPrefix(by, "bot:") || strings.HasPrefix(by, "execution:") || by == "site-agents" || by == "" {
		return false
	}
	if q != nil {
		return checkHumanAcceptance(q, db.Task{}, by, true) == nil
	}
	return strings.Contains(by, "@") && !strings.HasPrefix(by, "fleet-machine-")
}

func formatDeliveryProofFact(d *deliveryMergedPR) string {
	if d == nil {
		return ""
	}
	stage := firstString(d.Stage, "delivered")
	if d.Release != "" {
		return fmt.Sprintf("PR #%d (%s) %s (%s)", d.Number, d.Repo, stage, d.Release)
	}
	return fmt.Sprintf("PR #%d (%s) %s", d.Number, d.Repo, stage)
}

func buildAcceptanceEvidence(q *Request, by, policyOrBot string, delivery *deliveryMergedPR, liveCheck, policySource string, extraChecked ...string) taskAcceptanceEvidence {
	byPerson := isPersonActor(q, by)
	var checked []string
	dp := formatDeliveryProofFact(delivery)
	if dp != "" {
		checked = append(checked, "delivery proof ("+dp+")")
	}
	if lc := strings.TrimSpace(liveCheck); lc != "" {
		checked = append(checked, "live check ("+lc+")")
	}
	if ps := strings.TrimSpace(policySource); ps != "" {
		checked = append(checked, "policy source ("+ps+")")
	}
	for _, ex := range extraChecked {
		if ex = strings.TrimSpace(ex); ex != "" {
			checked = append(checked, ex)
		}
	}
	if len(checked) == 0 {
		checked = []string{"nothing"}
	}
	ev := taskAcceptanceEvidence{
		Actor:         firstString(by, "fleet"),
		ByPerson:      byPerson,
		PolicyOrBot:   policyOrBot,
		Checked:       checked,
		DeliveryProof: dp,
		LiveCheck:     strings.TrimSpace(liveCheck),
		PolicySource:  strings.TrimSpace(policySource),
	}
	if !byPerson {
		who := firstString(policyOrBot, by, "fleet")
		ev.PolicyOrBot = who
		ev.Display = fmt.Sprintf("accepted automatically by %s: checked %s", who, strings.Join(checked, ", "))
	}
	return ev
}

func acceptanceRecordOut(raw []byte, acceptedBy *string) *contract.TaskAcceptanceRecord {
	if len(raw) > 0 && string(raw) != "null" {
		var ev taskAcceptanceEvidence
		if json.Unmarshal(raw, &ev) == nil && ev.Actor != "" {
			out := &contract.TaskAcceptanceRecord{
				Actor:    ev.Actor,
				ByPerson: ev.ByPerson,
				Checked:  ev.Checked,
			}
			if len(out.Checked) == 0 {
				out.Checked = []string{"nothing"}
			}
			if ev.PolicyOrBot != "" {
				out.PolicyOrBot = ptr(ev.PolicyOrBot)
			}
			if ev.DeliveryProof != "" {
				out.DeliveryProof = ptr(ev.DeliveryProof)
			}
			if ev.LiveCheck != "" {
				out.LiveCheck = ptr(ev.LiveCheck)
			}
			if ev.PolicySource != "" {
				out.PolicySource = ptr(ev.PolicySource)
			}
			if ev.Display != "" {
				out.Display = ptr(ev.Display)
			} else if !ev.ByPerson {
				who := firstString(ev.PolicyOrBot, ev.Actor, "fleet")
				out.Display = ptr(fmt.Sprintf("accepted automatically by %s: checked %s", who, strings.Join(out.Checked, ", ")))
			}
			return out
		}
	}
	if acceptedBy == nil || *acceptedBy == "" {
		return nil
	}
	// Legacy accepted task without stored acceptance_evidence: report "nothing" honestly rather than fabricating checks.
	by := *acceptedBy
	byPerson := isPersonActor(nil, by)
	out := &contract.TaskAcceptanceRecord{
		Actor:    by,
		ByPerson: byPerson,
		Checked:  []string{"nothing"},
	}
	if !byPerson {
		out.PolicyOrBot = ptr(by)
		out.Display = ptr(fmt.Sprintf("accepted automatically by %s: checked nothing", by))
	}
	return out
}

// taskDeliveredState is stored on task.delivered_state when a finished result awaits optional owner accept or reopen
// in the Delivered list (not as an open question, with no wait or reminder).
type taskDeliveredState struct {
	At                     time.Time         `json:"at"`
	ExecutionID            string            `json:"executionId,omitempty"`
	ArtifactIds            []string          `json:"artifactIds,omitempty"`
	Summary                string            `json:"summary,omitempty"`
	AskedBy                string            `json:"askedBy,omitempty"`
	EarlierResult          bool              `json:"earlierResult,omitempty"`
	Delivery               *deliveryMergedPR `json:"delivery,omitempty"`
	FailedCheckExecutionID string            `json:"failedCheckExecutionId,omitempty"`
	FailedCheckSummary     string            `json:"failedCheckSummary,omitempty"`
}

func deliveredStateOut(raw []byte) *contract.TaskDeliveredState {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var ds taskDeliveredState
	if json.Unmarshal(raw, &ds) != nil || ds.At.IsZero() {
		return nil
	}
	arts := ds.ArtifactIds
	if arts == nil {
		arts = []string{}
	}
	out := &contract.TaskDeliveredState{
		At:          ds.At.UTC().Format(time.RFC3339Nano),
		ArtifactIds: arts,
	}
	if ds.ExecutionID != "" {
		out.ExecutionId = ptr(ds.ExecutionID)
	}
	if ds.Summary != "" {
		out.Summary = ptr(ds.Summary)
	}
	if ds.Delivery != nil {
		if ds.Delivery.URL != "" {
			out.DeliveryUrl = ptr(ds.Delivery.URL)
		}
		if ds.Delivery.Repo != "" {
			out.DeliveryRepo = ptr(ds.Delivery.Repo)
		}
		if ds.Delivery.Number > 0 {
			out.DeliveryNumber = ptr(ds.Delivery.Number)
		}
		if ds.Delivery.Release != "" {
			out.DeliveryRelease = ptr(ds.Delivery.Release)
		}
	}
	if ds.FailedCheckSummary != "" {
		out.FailedCheckSummary = ptr(ds.FailedCheckSummary)
	}
	return out
}

func markTaskDelivered(q *Request, taskID, executionID string, artifacts []string, summary, askedBy string, earlierResult bool, delivery *deliveryMergedPR, failedExecID, failedSummary string) error {
	ds := taskDeliveredState{
		At:                     time.Now().UTC(),
		ExecutionID:            executionID,
		ArtifactIds:            append([]string{}, artifacts...),
		Summary:                summary,
		AskedBy:                askedBy,
		EarlierResult:          earlierResult,
		Delivery:               delivery,
		FailedCheckExecutionID: failedExecID,
		FailedCheckSummary:     failedSummary,
	}
	return q.db().TaskSetDelivered(q.ctx(), db.TaskSetDeliveredParams{
		ID:             taskID,
		DeliveredState: jsonBytes(ds),
	})
}

// canAutoAcceptEvidenceOrDiagnosticTask reports whether a finished non-PR, non-visual, non-live-check task
// without explicit human-acceptance requirements can complete without an acceptance step (Q-CBZ-442).
func canAutoAcceptEvidenceOrDiagnosticTask(t db.Task, run db.TaskAcceptanceExecutionRow) bool {
	if run.Kind != db.ExecutionKindAgentRun ||
		run.State != db.ExecutionStateSucceeded || run.Observation != db.ObservationConfirmed || run.Outcome != "succeeded" {
		return false
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil || taskRequiresHuman(t) || req.AutoAccept != nil && !*req.AutoAccept {
		return false
	}
	if impact := designImpactOf(t.CompletionRequirements); impact != "" && impact != "nonvisual" {
		return false
	}
	check, err := taskLiveCheck(t)
	return err == nil && check == "" && !landingWaitPattern.MatchString(deref(t.ExpectedOutcome)) &&
		!taskRequiresPR(t, req)
}

func init() {
	op("task_accept", func(q *Request, r *contract.TaskAcceptRequest) (contract.TaskAcceptReply, error) {
		var none contract.TaskAcceptReply
		id, err := resolveTaskID(q, r.TaskId)
		if err != nil {
			return none, err
		}
		if err := acquireTxLock(q, "task:"+id); err != nil {
			return none, err
		}
		t, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
			return none, fail(403, "Accepting a task requires project write access")
		}
		by := actor(q, "operator")
		var ds taskDeliveredState
		hasDelivered := len(t.DeliveredState) > 0 && json.Unmarshal(t.DeliveredState, &ds) == nil && !ds.At.IsZero()
		if !hasDelivered {
			return none, fail(409, "Task is not in delivered state")
		}
		if ds.ExecutionID != "" && by == "execution:"+ds.ExecutionID {
			return none, fail(403, "The producing execution cannot accept its own result")
		}
		forceHuman := ds.FailedCheckExecutionID != ""
		if err := checkHumanAcceptance(q, t, by, forceHuman); err != nil {
			return none, err
		}
		pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
		if err != nil {
			return none, err
		}
		if pending {
			return none, fail(409, "Task has pending work")
		}
		var selected taskAcceptanceResult
		if ds.FailedCheckExecutionID != "" && ds.Delivery != nil {
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
			if err != nil {
				return none, err
			}
			if latest.ID != ds.FailedCheckExecutionID {
				return none, fail(409, "The delivered result has been superseded by a newer verification turn")
			}
			var ok bool
			selected, ok, err = installedDeliveryFailedCheckResult(q, t, latest, pending, ds.Delivery)
			if err != nil {
				return none, err
			}
			if !ok {
				return none, fail(409, "The delivered result is no longer eligible for acceptance")
			}
		} else if ds.EarlierResult && ds.Delivery != nil && ds.AskedBy == deliveryActor {
			var earlier bool
			selected, earlier, err = selectDeliveredResult(q, t, *ds.Delivery, pending)
			if err != nil {
				return none, err
			}
			if !earlier {
				return none, fail(409, "The delivered result is no longer eligible for acceptance")
			}
		} else {
			selected, err = eligibleTaskResult(q, t.ID, ds.EarlierResult, pending, false, ds.Delivery)
			if err != nil {
				return none, err
			}
		}
		if ds.ExecutionID != "" && selected.id != ds.ExecutionID {
			return none, fail(409, "The delivered result has been superseded by newer work")
		}
		if !selected.matches(ds.ArtifactIds) {
			return none, fail(409, "The delivered artifacts are no longer eligible for acceptance")
		}
		artifacts := ds.ArtifactIds
		delivery := ds.Delivery
		if selected.delivery != nil {
			delivery = selected.delivery
		}
		// Withdraw any legacy open acceptance offers for this task.
		if open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID); err == nil && len(open) > 0 {
			ids := make([]string, 0, len(open))
			for _, o := range open {
				ids = append(ids, o.ID)
			}
			if err := questionsWithdrawReason(q, ids, "Task accepted directly from delivered state"); err != nil {
				return none, err
			}
		}
		liveCheck := ""
		if lc, err := taskLiveCheck(t); err == nil && lc != "" {
			if hasDelivered && ds.FailedCheckExecutionID != "" {
				liveCheck = "not checked: " + ds.FailedCheckSummary
			} else if delivery != nil {
				liveCheck = "verified"
			}
		}
		ev := buildAcceptanceEvidence(q, by, "", delivery, liveCheck, "")
		if err := acceptTaskResultWithEvidence(q, t.ID, by, artifacts, ev); err != nil {
			return none, err
		}
		return taskDetail(q, t.ID)
	})

	op("task_reopen", func(q *Request, r *contract.TaskReopenRequest) (contract.TaskReopenReply, error) {
		var none contract.TaskReopenReply
		id, err := resolveTaskID(q, r.TaskId)
		if err != nil {
			return none, err
		}
		if err := acquireTxLock(q, "task:"+id); err != nil {
			return none, err
		}
		t, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
			return none, fail(403, "Reopening a task requires project write access")
		}
		var ds taskDeliveredState
		if len(t.DeliveredState) == 0 || string(t.DeliveredState) == "null" || json.Unmarshal(t.DeliveredState, &ds) != nil || ds.At.IsZero() {
			return none, fail(409, "Task is not in delivered state")
		}
		if err := q.db().TaskClearDelivered(q.ctx(), t.ID); err != nil {
			return none, err
		}
		// Withdraw any legacy open acceptance offers as well.
		if open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID); err == nil && len(open) > 0 {
			ids := make([]string, 0, len(open))
			for _, o := range open {
				ids = append(ids, o.ID)
			}
			if err := questionsWithdrawReason(q, ids, "Task reopened by operator"); err != nil {
				return none, err
			}
		}
		reason := strings.TrimSpace(deref(r.Reason))
		if reason == "" {
			reason = "Reopened from delivered list"
		}
		reopenRec := struct {
			ExecutionID string            `json:"executionId,omitempty"`
			Delivery    *deliveryMergedPR `json:"delivery,omitempty"`
			Reason      string            `json:"reason"`
		}{ExecutionID: ds.ExecutionID, Delivery: ds.Delivery, Reason: reason}
		if err := audit(q, t.ID, "task_reopened", nil, reopenRec, auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
			return none, err
		}
		if err := wakeTask(q, t.ID); err != nil {
			return none, err
		}
		return taskDetail(q, t.ID)
	})
}

func homeDeliveredTasks(q *Request, projectIDs, excludeIDs []string) ([]contract.HomeDeliveredTask, error) {
	p := db.HomeDeliveredTasksParams{}
	if len(projectIDs) > 0 {
		p.Scoped = true
		p.Projects, p.IncludeOutside = projectSplit(projectIDs)
	}
	if len(excludeIDs) > 0 {
		p.Excluded, p.ExcludeOutside = projectSplit(excludeIDs)
	}
	rows, err := q.db().HomeDeliveredTasks(q.ctx(), p)
	if err != nil {
		return nil, err
	}
	out := make([]contract.HomeDeliveredTask, 0, len(rows))
	for _, row := range rows {
		var ds taskDeliveredState
		if len(row.DeliveredState) == 0 || json.Unmarshal(row.DeliveredState, &ds) != nil {
			continue
		}
		at := row.UpdatedAt
		if !ds.At.IsZero() {
			at = ds.At
		}
		item := contract.HomeDeliveredTask{
			Id:          row.ID,
			Code:        row.Code,
			ProjectId:   row.ProjectID,
			Title:       row.Title,
			DeliveredAt: at.UnixMilli(),
		}
		if ds.Summary != "" {
			item.Summary = ptr(ds.Summary)
		}
		if ds.Delivery != nil {
			if ds.Delivery.URL != "" {
				item.DeliveryUrl = ptr(ds.Delivery.URL)
			}
			if ds.Delivery.Repo != "" {
				item.DeliveryRepo = ptr(ds.Delivery.Repo)
			}
			if ds.Delivery.Number > 0 {
				item.DeliveryNumber = ptr(ds.Delivery.Number)
			}
			if ds.Delivery.Release != "" {
				item.DeliveryRelease = ptr(ds.Delivery.Release)
			}
		}
		if q.person != nil && !isViewer(q.person) && mayAccessProjectID(q.person, deref(row.ProjectID)) {
			item.CanControl = ptr(true)
		}
		out = append(out, item)
	}
	return out, nil
}

// resolveTaskID accepts a task UUID or human code (e.g. T-FLT-42).
func resolveTaskID(q *Request, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fail(400, "Expected taskId")
	}
	if strings.HasPrefix(strings.ToUpper(ref), "T-") {
		found, err := resolveCodes(q, []string{strings.ToUpper(ref)})
		if err != nil {
			return "", err
		}
		if hit, ok := found[strings.ToUpper(ref)]; ok && hit.Id != "" {
			return hit.Id, nil
		}
		return "", errNotFound
	}
	return ref, nil
}
