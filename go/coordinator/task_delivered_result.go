package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

type deliveredTaskResult struct {
	questionData
	ResultID        string                        `json:"resultId"`
	ExecutionID     string                        `json:"executionId"`
	OfferedBy       string                        `json:"offeredBy"`
	Summary         string                        `json:"summary"`
	At              time.Time                     `json:"at"`
	PausedProof     string                        `json:"pausedProof,omitempty"`
	PausedSelection string                        `json:"pausedSelection,omitempty"`
	PausedLiveProof string                        `json:"pausedLiveProof,omitempty"`
	PausedSources   *pausedResultSources          `json:"pausedSources,omitempty"`
	PausedExternal  *externalDeliveryConfirmation `json:"pausedExternal,omitempty"`
}

type acceptanceBasis struct {
	delivery    *deliveryMergedPR
	policy      string
	liveCheck   string
	executionID string
	resultID    string
	gap         bool // the close records a verification gap: requirement rows stay open
	gapDetail   string
	named       []string                           // requirement rows the acceptance names
	observed    []contract.TaskRequirementEvidence // what the gap check observed (check key, execution), kept on the open rows
	paused      *pausedAcceptanceRecord
}

func (b acceptanceBasis) record(q *Request, by string) contract.TaskAcceptanceEvidence {
	decided := q != nil && q.person != nil && (by == q.person.Email && answersInPerson(q) || b.policy == "" && by == actor(q, q.person.Email))
	out := contract.TaskAcceptanceEvidence{Actor: by, Checked: []string{}, ResultId: strPtr(b.resultID)}
	if b.delivery != nil {
		p := b.delivery
		fact := fmt.Sprintf("delivery proof for %s #%d (%s)", p.Repo, p.Number, p.Stage)
		if p.Release != "" {
			fact += ", release " + p.Release
		}
		out.Checked = append(out.Checked, fact)
	}
	if b.liveCheck != "" {
		out.Checked = append(out.Checked, "live check "+b.liveCheck)
	}
	if b.paused != nil {
		out.Checked = append(out.Checked, "published head "+b.delivery.HeadSHA, "merged commit "+b.delivery.MergeSHA, "release commit "+b.delivery.ReleaseTarget)
		if b.paused.LiveProofID != "" {
			out.Checked = append(out.Checked, "live-check evidence "+b.paused.LiveProofID)
		}
		if ext := b.paused.External; ext != nil && b.paused.Receipt != nil {
			out.Checked = append(out.Checked, "external delivery head "+ext.DeliveredHead+" confirmed apart from unchanged Fleet receipt head "+b.paused.Receipt.HeadSHA)
			if f := ext.Verified; f != nil {
				out.Checked = append(out.Checked, "reviewed and delivered patch "+f.DeliveredPatch+" against base "+f.PatchBase,
					"PR CI on "+f.CIHead+" finished "+f.CIDone, "merge queue run "+strconv.FormatInt(f.QueueRun, 10))
			}
		}
		if src := b.paused.Sources; src != nil {
			out.Checked = append(out.Checked, "publication execution "+src.PublisherID, "independent review artifact "+src.ReviewArtifactID)
			if src.ConfirmedBy != "" {
				out.Checked = append(out.Checked, "confirming execution "+src.ConfirmedBy)
			}
			if src.ProducerID != "" {
				out.Checked = append(out.Checked, "original producer execution "+src.ProducerID)
			}
		}
	}
	if b.policy != "" {
		out.Checked = append(out.Checked, "policy "+b.policy)
	}
	if len(out.Checked) == 0 {
		out.Checked = append(out.Checked, "nothing")
	}
	if !decided && b.paused == nil { // nobody, person or agent, asked for this acceptance
		out.AutomaticBy = strPtr(firstString(b.policy, by))
	}
	return out
}

func taskAcceptanceEvidenceFor(t db.Task) *contract.TaskAcceptanceEvidence {
	var out contract.TaskAcceptanceEvidence
	if json.Unmarshal(t.AcceptanceEvidence, &out) == nil && out.Actor != "" {
		return &out
	}
	by := deref(t.AcceptedBy)
	if by == "" {
		return nil
	}
	out = contract.TaskAcceptanceEvidence{Actor: by, Checked: []string{"unknown (legacy record)"}}
	if strings.HasPrefix(by, "fleet") || strings.HasPrefix(by, "bot:") || strings.HasPrefix(by, "execution:") || !strings.Contains(by, "@") {
		out.AutomaticBy = strPtr(by)
	}
	return &out
}

func deliveredTaskResultOf(t db.Task) (deliveredTaskResult, bool) {
	var offer deliveredTaskResult
	err := json.Unmarshal(t.DeliveredResult, &offer)
	return offer, err == nil && offer.ResultID != ""
}

func matchesRejectedResult(row db.TaskDeliveryRejectionsRow, executionID string, artifactIDs []string) bool {
	if row.ExecutionID != executionID {
		return false
	}
	if executionID != "" {
		return true
	}
	var data questionData
	if json.Unmarshal(row.Data, &data) != nil || len(artifactIDs) != len(data.ArtifactIds) {
		return false
	}
	slices.Sort(data.ArtifactIds)
	candidate := slices.Clone(artifactIDs)
	slices.Sort(candidate)
	return slices.Equal(data.ArtifactIds, candidate)
}

func maySettleDeliveredResult(q *Request, t db.Task, requireHuman bool) bool {
	return q.person != nil && !isViewer(q.person) && mayAccessProjectID(q.person, deref(t.ProjectID)) &&
		checkHumanAcceptance(q, t, q.person.Email, requireHuman) == nil
}

// noChangeOffer: the delivered result is a judgement of a no-change report (noChangeResult). Whoever may access the
// task's project settles it, the coordinator's login and other agents included, but not the task's own runs (mayDecideTask),
// not a viewer, and no machine login when the task asks for a person (checkHumanAcceptance).
func noChangeOffer(q *Request, t db.Task, offer deliveredTaskResult) bool {
	_, judge, err := noChangeResult(q, t, offer.ExecutionID)
	return err == nil && judge
}

func mayJudgeNoChange(q *Request, t db.Task) bool {
	return mayDecideTask(q, t.ID) && maySettleDeliveredResult(q, t, false)
}

func deliveredTaskResultFor(q *Request, t db.Task) *contract.TaskDeliveredResult {
	offer, ok := deliveredTaskResultOf(t)
	if !ok || !(deref(t.WaitReason) == deliveredResult && offer.PausedProof == "" || ordinaryPausedTask(t) && offer.PausedProof != "") {
		return nil
	}
	canSettle := maySettleDeliveredResult(q, t, true)
	if offer.PausedProof == "" && noChangeOffer(q, t, offer) {
		canSettle = mayJudgeNoChange(q, t)
	}
	if offer.PausedProof != "" {
		canSettle = mayOperatePausedResult(q, t) && maySettleDeliveredResult(q, t, false)
	}
	return &contract.TaskDeliveredResult{
		ResultId: offer.ResultID, ExecutionId: strPtr(offer.ExecutionID), At: timeText(offer.At), Summary: offer.Summary,
		ArtifactIds: append([]string{}, offer.ArtifactIds...), CanSettle: canSettle,
	}
}

func retainDeliveredResult(q *Request, taskID, executionID, summary, askedBy string, raw json.RawMessage, legacy []db.TaskOpenAcceptancesRow) error {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	var data questionData
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	before, exists := deliveredTaskResultOf(t)
	if exists && before.EarlierResult && (before.FailedCheckExecutionID == "" || data.FailedCheckExecutionID == "") {
		return nil
	}
	rejected, err := q.db().TaskDeliveryRejections(q.ctx(), taskID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(rejected, func(r db.TaskDeliveryRejectionsRow) bool {
		return matchesRejectedResult(r, executionID, data.ArtifactIds)
	}) {
		return fail(409, "The selected result was previously reopened")
	}
	offer := deliveredTaskResult{questionData: data, ResultID: newID(), ExecutionID: executionID,
		OfferedBy: askedBy, Summary: summary, At: time.Now().UTC()}
	if exists && before.ExecutionID == executionID && string(jsonBytes(before.questionData)) == string(jsonBytes(data)) {
		offer = before
	} else if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: taskID, Result: jsonBytes(offer)}); err != nil {
		return err
	}
	for _, old := range legacy {
		if err := withdrawLifecycleDecision(q, old.ID, t.ProjectID, "result moved to Delivered"); err != nil {
			return err
		}
	}
	if deref(t.WaitReason) != deliveredResult {
		if _, err := taskTransition(q, taskID, "blocked", deliveredResult); err != nil {
			return err
		}
		_, err := unscoped(q, func() (struct{}, error) { return struct{}{}, wakeBlocker(q, taskID) })
		return errors.Join(err, closeTaskRecoveryKind(q, taskID, recoveryExhaustedStall))
	}
	return nil
}

func settleDeliveredResult(q *Request, r *contract.TaskSettleResultRequest, reopen bool) (contract.TaskDetail, error) {
	var empty contract.TaskDetail
	if !idOK(r.TaskId) {
		return empty, fail(400, "Expected taskId")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
		return empty, err
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return empty, err
	}
	if t.State == db.TaskStatePaused {
		return settlePausedTaskResult(q, t, r, reopen)
	}
	judged := false
	if current, ok := deliveredTaskResultOf(t); ok && current.PausedProof == "" && deref(t.WaitReason) == deliveredResult {
		judged = noChangeOffer(q, t, current)
	}
	if judged && !mayJudgeNoChange(q, t) || !judged && !maySettleDeliveredResult(q, t, reopen) {
		return empty, fail(403, "This actor cannot settle the delivered result")
	}
	if !reopen && t.AcceptedAt != nil {
		previous := taskAcceptanceEvidenceFor(t)
		if previous != nil && deref(previous.ResultId) == r.ResultId &&
			(r.ArtifactIds == nil || slices.Equal(r.ArtifactIds, t.AcceptedArtifactIds)) {
			var stored storedTaskAcceptance
			if err := json.Unmarshal(t.AcceptanceEvidence, &stored); err != nil {
				return empty, err
			}
			if stored.Paused != nil {
				if !mayOperatePausedResult(q, t) || !maySettleDeliveredResult(q, t, false) {
					return empty, fail(403, "This actor cannot settle the delivered result")
				}
				if !slices.Equal(slices.Sorted(slices.Values(r.RequirementIds)), stored.Paused.RequirementIDs) {
					return empty, fail(409, "The accepted requirements do not match this request")
				}
			}
			return taskDetail(q, t.ID)
		}
	}
	offer, ok := deliveredTaskResultOf(t)
	if !ok || offer.PausedProof != "" || offer.ResultID != r.ResultId || t.State != db.TaskStateWaiting || deref(t.WaitReason) != deliveredResult {
		return empty, fail(409, "The delivered result changed. Refresh the task.")
	}
	if reopen {
		if err := audit(q, "task:"+t.ID, "result_reopened", nil, offer, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return empty, err
		}
		if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: t.ID}); err != nil {
			return empty, err
		}
		if _, err := taskTransition(q, t.ID, "blocked", awaitingRecovery); err != nil {
			return empty, err
		}
		return taskDetail(q, t.ID)
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
	if err != nil {
		return empty, err
	}
	selected, err := eligibleOfferedTaskResult(q, t.ID, "", offer.questionData, pending, offer.OfferedBy)
	if err != nil {
		return empty, err
	}
	if err := checkHumanAcceptance(q, t, q.person.Email, selected.requireHuman || offer.FailedCheckExecutionID != ""); err != nil {
		return empty, err
	}
	if selected.id != offer.ExecutionID || !selected.matches(offer.ArtifactIds) {
		return empty, fail(409, "The delivered result no longer matches eligible evidence")
	}
	ids := offer.ArtifactIds
	if r.ArtifactIds != nil {
		ids = r.ArtifactIds
		if !selected.matches(ids) || slices.ContainsFunc(ids, func(id string) bool { return !slices.Contains(offer.ArtifactIds, id) }) {
			return empty, fail(409, "Acceptance must select offered originals and retain required artifacts")
		}
	}
	basis, err := checkedAcceptanceBasis(q, t, offer.Delivery, "", offer.FailedCheckExecutionID != "")
	if err != nil {
		return empty, err
	}
	basis.resultID = offer.ResultID
	basis.failedCheck(q, offer.FailedCheckExecutionID, offer.Summary)
	if len(r.RequirementIds) > 0 { // a task created before requirement rows gets them now, so its acceptance can name one
		if err := recordTaskRequirements(q, t.ID); err != nil {
			return empty, err
		}
		if t, err = taskLoad(q, t.ID); err != nil {
			return empty, err
		}
	}
	known := map[string]bool{}
	for _, row := range taskRequirementRowsOf(t) {
		known[row.Id] = true
	}
	for _, id := range r.RequirementIds {
		if !known[id] {
			return empty, fail(400, "Unknown requirement row "+id)
		}
	}
	basis.executionID = selected.id
	basis.named = r.RequirementIds
	if err := acceptTaskResult(q, t.ID, actor(q, q.person.Email), ids, basis); err != nil {
		return empty, err
	}
	return taskDetail(q, t.ID)
}

func checkedAcceptanceBasis(q *Request, t db.Task, pr *deliveryMergedPR, policy string, gap bool) (acceptanceBasis, error) {
	basis := acceptanceBasis{delivery: pr, policy: policy}
	if pr == nil || gap {
		return basis, nil
	}
	key, err := taskLiveCheck(t)
	if err != nil || key == "" {
		return basis, err
	}
	// Offers serialize the delivery reference without its verified state.
	// Read current retained proof before recording the live check on acceptance.
	if !pr.Delivered {
		current, err := offeredDelivery(q, t, pr)
		if err != nil {
			return basis, err
		}
		basis.delivery = current
		basis.liveCheck = key
		return basis, nil
	}
	ok, err := taskDeliveryVerified(q, t, key, *pr)
	if ok {
		basis.liveCheck = key
	}
	return basis, err
}

func isEvidenceOnlyResult(t db.Task, policy deliveryProjectPolicy, noChange bool) bool {
	req, err := taskAcceptancePolicy(t)
	impact := designImpactOf(t.CompletionRequirements)
	return err == nil && impact != "visual" && impact != "unknown" && impact != minorUIImpact && !taskRequiresHuman(t) && (req.AutoAccept == nil || *req.AutoAccept) &&
		(!policy.autoAcceptConfigured || policy.autoAccept) &&
		!taskRequiresPR(t, req) && req.LiveCheck == nil &&
		!needsDesignSelection(t) && !minorUITask(t) &&
		(req.ResultOnly || strings.TrimSpace(deref(t.ResultDestination)) != "" || noChange && reportOnlyTask(t))
}

// Convert valid pre-cutover cards through the same result checks and audited
// withdrawal as fresh delivery. Leave active work and genuine blockers alone.
func adoptLegacyDeliveredResult(q *Request, t db.Task) (bool, error) {
	if t.State != db.TaskStateInProgress && !taskCanReviewResult(t) {
		return false, nil
	}
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil || len(open) == 0 {
		return false, err
	}
	for _, row := range open {
		question, err := q.db().TaskQuestion(q.ctx(), row.ID)
		if err != nil {
			return false, err
		}
		var data questionData
		if json.Unmarshal(row.Data, &data) != nil {
			continue
		}
		result, err := answerableOffer(q, question, data)
		var conflict *HTTPError
		if errors.As(err, &conflict) && conflict.Code == 409 {
			continue
		}
		if err != nil {
			return false, err
		}
		return true, retainDeliveredResult(q, t.ID, result.id, question.Text, deref(row.AskedBy), row.Data, open)
	}
	return false, nil
}

// reconcileAcceptedRequirements: a clean acceptance proves every unsettled row only when the task's live check is met
// (or it declares none); a gap close or an unproven live check leaves the rows open (task_requirements.go).
func reconcileAcceptedRequirements(q *Request, id, by string, basis acceptanceBasis) error {
	if err := recordTaskRequirements(q, id); err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	rec := basis.record(q, by)
	c := requirementClosure{Trigger: "accepted", Observed: basis.observed}
	check, met := basis.liveCheckMet(t)
	switch {
	case basis.gap:
		c.Gap = firstString(basis.gapDetail, basis.policy)
	case !met:
		c.Gap = liveCheckUnproven + check
	default:
		// A row settles on proof that names it: the run's own statement, and a person's naming of it here.
		c.Gap = "no work report or acceptance states that it was built"
		stated, err := requirementAccount(q, id, basis.executionID)
		if err != nil {
			return err
		}
		c.Settle = map[string][]contract.TaskRequirementEvidence{}
		for row, s := range stated {
			if s.evidence != "" {
				c.Settle[row] = []contract.TaskRequirementEvidence{{Ref: s.evidence}}
			}
		}
		// The only requirement of a task is what its accepted result is.
		rows := obligations(t)
		if len(rows) == 1 {
			c.Settle[rows[0].Id] = []contract.TaskRequirementEvidence{{Ref: "accepted result " + firstString(basis.executionID, by)}}
		}
		ev := []contract.TaskRequirementEvidence{{Ref: "accepted by " + by + ", naming this requirement"}}
		for _, f := range rec.Checked {
			if f != "nothing" {
				ev = append(ev, contract.TaskRequirementEvidence{Ref: f})
			}
		}
		for _, row := range basis.named {
			c.Settle[row] = ev
		}
		// But not while the report says it is not built, whoever names it.
		if len(rows) == 1 && stated[rows[0].Id].unbuilt() {
			delete(c.Settle, rows[0].Id)
		}
	}
	_, err = reconcileTaskRequirements(q, t, c)
	return err
}

const liveCheckUnproven = "accepted with the live check unproven: "

func (b acceptanceBasis) liveCheckMet(t db.Task) (string, bool) {
	check, _ := taskLiveCheck(t)
	return check, check == "" && registeredLiveCheck(t) == nil || b.liveCheck != ""
}

// recordedGap: what this acceptance leaves unproven, "" when nothing is. A person who accepts a result has looked at it;
// for an agent and an automatic acceptance the evidence counts, so an unproven live check stays a gap there.
func (b acceptanceBasis) recordedGap(q *Request, id string, evidence contract.TaskAcceptanceEvidence) (string, error) {
	if b.gap {
		return firstString(b.gapDetail, b.policy, "a check was not completed"), nil
	}
	if evidence.AutomaticBy == nil && answersInPerson(q) {
		return "", nil
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return "", err
	}
	if check, met := b.liveCheckMet(t); !met {
		return liveCheckUnproven + check, nil
	}
	return "", nil
}

// failedCheck: an offer after a failed check closes with that check's gap on the rows (every acceptance route).
func (b *acceptanceBasis) failedCheck(q *Request, executionID, summary string) {
	if executionID == "" {
		return
	}
	b.gap, b.gapDetail = true, summary
	b.observed = []contract.TaskRequirementEvidence{{Ref: "execution " + executionID + " live check: " + summary, CheckedAt: executionFinishedText(q, executionID)}}
}
