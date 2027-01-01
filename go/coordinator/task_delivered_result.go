package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type deliveredTaskResult struct {
	questionData
	ResultID        string    `json:"resultId"`
	ExecutionID     string    `json:"executionId"`
	OfferedBy       string    `json:"offeredBy"`
	Summary         string    `json:"summary"`
	At              time.Time `json:"at"`
	PausedProof     string    `json:"pausedProof,omitempty"` // marks a historical offer
	Departure       string    `json:"departure,omitempty"`   // from the approved design, as an agent reported it: a person decides
	DepartureOf     string    `json:"departureOf,omitempty"` // the installed change it was seen on
	DepartureDesign string    `json:"departureDesign,omitempty"`
}

var errResumeBeforeAcceptance = fail(409, "The task is paused. Resume first.")

type storedTaskAcceptance struct {
	contract.TaskAcceptanceEvidence
	Gap string `json:"gap,omitempty"` // A linked YouTrack card stays open when acceptance has a gap.
}

// UnmarshalJSON also reads the old form, in which checked is one string. Every reader of the stored acceptance uses it.
func (s *storedTaskAcceptance) UnmarshalJSON(b []byte) error {
	type plain storedTaskAcceptance
	stored := struct {
		*plain
		Checked json.RawMessage `json:"checked"`
	}{plain: (*plain)(s)}
	if err := json.Unmarshal(b, &stored); err != nil || len(stored.Checked) == 0 {
		return err
	}
	if stored.Checked[0] == '"' {
		s.Checked = []string{""}
		return json.Unmarshal(stored.Checked, &s.Checked[0])
	}
	return json.Unmarshal(stored.Checked, &s.Checked)
}

type acceptanceBasis struct {
	delivery         *deliveryMergedPR
	policy           string
	liveCheck        string
	executionID      string
	remainderThrough string
	resultID         string
	gap              bool // the close records a verification gap
	gapDetail        string
	unseenEvent      bool     // recovery qualified the gap as a live event that has yet to occur
	reviewed         []string // the design, conditions and findings of an agent's acceptance, and what was not seen live
	ownerDecision    *contract.TaskVisualOwnerDecision
}

func (b *acceptanceBasis) addNote(note string) {
	if note != "" {
		b.reviewed = append(b.reviewed, note)
	}
}

// record is what the task keeps of its acceptance: who acted, as the signature of now, and what was checked. The row's
// accepted_by and the audit keep the login by; an older record has the login as its actor.
func (b acceptanceBasis) record(q *Request, by string) (contract.TaskAcceptanceEvidence, error) {
	who := by
	if by == actor(q, by) {
		who = actingNow(q, by)
	}
	signed, err := signedAs(q, who, 0)
	if err != nil {
		return contract.TaskAcceptanceEvidence{}, err
	}
	if signed != nil {
		who = firstString(signed.Text, by) // never empty: youtrackOutcome reads that as a completion outside Fleet
	}
	decided := q.person != nil && (by == q.person.Email && answersInPerson(q) || b.policy == "" && by == actor(q, q.person.Email))
	out := contract.TaskAcceptanceEvidence{Actor: who, Checked: []string{}, ResultId: strPtr(b.resultID)}
	if b.ownerDecision != nil {
		out.OwnerDecision = b.ownerDecision
		out.OnBehalfOf = ptr(q.person.Email)
	}
	if b.delivery != nil {
		p := b.delivery
		fact := fmt.Sprintf("%s change #%d, %s", p.Repo, p.Number, p.Stage)
		if p.Stage == string(contract.DeliveryStageInstalled) {
			fact = installedChangeLabel(*p)
		}
		if p.Release != "" {
			fact += ", release " + p.Release
		}
		out.Checked = append(out.Checked, fact)
	}
	if b.liveCheck != "" {
		out.Checked = append(out.Checked, "live check "+b.liveCheck)
	}
	if b.policy != "" {
		out.Checked = append(out.Checked, "policy "+b.policy)
	}
	out.Checked = append(out.Checked, b.reviewed...)
	if len(out.Checked) == 0 {
		out.Checked = append(out.Checked, "nothing")
	}
	if !decided { // nobody, person or agent, asked for this acceptance
		out.AutomaticBy = strPtr(firstString(b.policy, who))
	}
	return out, nil
}

func taskAcceptanceEvidenceFor(t db.Task) *contract.TaskAcceptanceEvidence {
	var stored storedTaskAcceptance
	if json.Unmarshal(t.AcceptanceEvidence, &stored) == nil && stored.Actor != "" {
		return &stored.TaskAcceptanceEvidence
	}
	by := deref(t.AcceptedBy)
	if by == "" {
		return nil
	}
	out := contract.TaskAcceptanceEvidence{Actor: by, Checked: []string{"unknown (legacy record)"}}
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

// maySettleDeliveredResult: whoever may write in the task's project settles its delivered result. requireIndependent keeps
// out the task's own runs (mayDecideTask); a visual result always does.
func maySettleDeliveredResult(q *Request, t db.Task, requireIndependent bool) bool {
	return mayWriteIn(q.person, deref(t.ProjectID)) &&
		checkHumanAcceptance(q, t, q.person.Email, requireIndependent) == nil
}

// noChangeOffer: the delivered result is a judgement of a no-change report (noChangeResult). Whoever may access the
// task's project settles it, the coordinator's login and other agents included, but not the task's own runs (mayDecideTask),
// not a viewer, and no machine login when the task asks for a person (checkHumanAcceptance).
func noChangeOffer(q *Request, t db.Task, offer deliveredTaskResult) bool {
	_, judge, err := noChangeResult(q, t, offer.ExecutionID)
	return err == nil && judge
}

// Read current proof as older offers do not always carry a gap marker.
func checkVisualGapAuthority(q *Request, t db.Task, executionID string, offer questionData) error {
	if answersInPerson(q) {
		return nil
	}
	gap, err := visualResultGap(q, t, executionID, offer)
	if err != nil || !gap {
		return err
	}
	return fail(403, "An independent person must decide the visual result with incomplete evidence.")
}

// visualResultGap: a visual result whose evidence is incomplete, so only a person decides it, whoever asks.
func visualResultGap(q *Request, t db.Task, executionID string, offer questionData) (bool, error) {
	if designImpactOf(t.CompletionRequirements) != "visual" {
		return false, nil
	}
	if offer.HumanOnly || offer.FailedCheckExecutionID != "" {
		return true, nil
	}
	missing, err := taskSiteProofMissing(q, t, executionID)
	if err != nil {
		return false, err
	}
	if missing && offer.Delivery != nil {
		// An installed check in its own session can carry the browser proof.
		// The fresh writer's report remains the implementation result.
		_, handoffErr := q.db().TaskReopenedVisualWriter(q.ctx(), db.TaskReopenedVisualWriterParams{TaskID: t.ID, ExecutionID: executionID})
		switch {
		case errors.Is(handoffErr, pgx.ErrNoRows):
		case handoffErr != nil:
			return false, handoffErr
		default:
			check, pr, installed, err := currentInstalledCheck(q, t)
			if err != nil {
				return false, err
			}
			if installed && sameDeliveryRef(offer.Delivery, &pr) && check.verdict == "proven" && check.by == "" {
				missing, err = taskSiteProofMissing(q, t, check.id)
				if err != nil {
					return false, err
				}
			}
		}
	}
	if missing {
		return true, nil
	}
	// A pass that counts for the task can still leave a failure to whoever attached it.
	if last, _, _, err := currentInstalledCheck(q, t); err != nil || last.verdict == "not_yet_proven" || offer.Delivery != nil {
		return last.verdict == "not_yet_proven", err
	}
	check, err := taskLiveCheck(t)
	if err != nil || check == "" {
		return false, err
	}
	_, judge, err := noChangeResult(q, t, executionID)
	return judge, err
}

type visualReviewSubject struct {
	design     db.Question // no ID: a person decides
	conditions string
	change     string // the installed change that a departure belongs to
	checked    bool   // the task's live check passed on this installation
	attachedBy string // who attached that pass, "" when a run of the check recorded it
	checkID    string // the record of that pass
}

func (s visualReviewSubject) name() string { return firstString(deref(s.design.Code), s.design.ID) }

// chosen: the design's name and the signature of who chose it.
func (s visualReviewSubject) chosen(q *Request) (string, error) {
	by, err := answererOf(q, s.design.ID, deref(s.design.AnsweredBy))
	return s.name() + ", chosen by " + by, err
}

func installedChangeRef(pr deliveryMergedPR) string { return pr.URL + "@" + pr.MergeSHA }

func visualReviewDesign(q *Request, t db.Task) (db.Question, error) {
	design, err := designSelection(q, t)
	if err != nil || !hasDesignSelection(design) || strings.HasPrefix(deref(design.AnsweredBy), "execution:") {
		return db.Question{}, err
	}
	if ok, err := designChosenWithAuthority(q, deref(design.AnsweredBy)); err != nil || !ok {
		return db.Question{}, err
	}
	return design, nil
}

// visualReviewOf: the approved design that an independent agent compares the installed result with, and the project's
// conditions (integration.visualAcceptance, visualConditions). A person decides without such a design, when an execution
// chose it, after a reported departure or a failed check, and when the project or the task asks for a person.
func visualReviewOf(q *Request, t db.Task, offer deliveredTaskResult) (none visualReviewSubject, _ error) {
	view := acceptancePolicyView(t)
	if view.err != nil || !view.visual || view.human || offer.Departure != "" || offer.FailedCheckExecutionID != "" {
		return none, nil
	}
	project := deliveryPolicyForProject(q, deref(t.ProjectID))
	if project.visualByPerson {
		return none, nil
	}
	if offer.HumanOnly && offer.Delivery != nil {
		publisher, err := exactVisualPublisher(q, t, *offer.Delivery)
		if err != nil {
			return none, err
		}
		if publisher != "" {
			_, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publisher})
			if errors.Is(err, pgx.ErrNoRows) {
				return none, fail(409, "Request a current offer for the installed implementation. "+offer.InstalledGap)
			}
			if err != nil {
				return none, err
			}
		}
	}
	check, pr, installed, err := currentInstalledCheck(q, t)
	if err != nil || !installed || check.verdict == "not_yet_proven" {
		return none, err
	}
	design, err := visualReviewDesign(q, t)
	if err != nil || design.ID == "" {
		return none, err
	}
	return visualReviewSubject{design: design, conditions: project.visualConditions, change: installedChangeRef(pr),
		checked: check.verdict == "proven", attachedBy: check.by, checkID: check.id}, nil
}

// A required check that is missing also needs a decision when the result was offered.
func checkBotOfferedGap(q *Request, offer questionData, visualGap bool) error {
	if !visualGap && !offer.HumanOnly && offer.FailedCheckExecutionID == "" {
		return nil
	}
	return checkBotAcceptanceGap(q, firstString(offer.InstalledGap, offer.FailedCheckSummary, "The offered result lacks required check evidence."))
}

func checkBotAcceptanceGap(q *Request, detail string) error {
	if bot, _ := problemCaller(q); bot != "" {
		return botGapRefusal(detail)
	}
	return nil
}

// checkVisualReview answers what an agent's acceptance of a visual result records: the design, the conditions it was made
// under, what the agent checked and what nobody did (task-lifecycle.md, visual acceptance).
func checkVisualReview(q *Request, t db.Task, offer deliveredTaskResult, r *contract.TaskVisualReview) (s visualReviewSubject, out []string, err error) {
	gap, err := visualResultGap(q, t, offer.ExecutionID, offer.questionData)
	if err != nil {
		return s, nil, err
	}
	// Reporting a departure leaves the result open for a decision.
	if r == nil || strings.TrimSpace(deref(r.Departure)) == "" {
		if err := checkBotOfferedGap(q, offer.questionData, gap); err != nil {
			return s, nil, err
		}
	}
	if s, err = visualReviewOf(q, t, offer); err != nil || s.design.ID == "" && r == nil && !gap {
		return s, nil, err
	}
	if s.design.ID == "" {
		return s, nil, fail(403, "A person must decide this visual result: the project or the task asks for one, or it has no approved design or a failed check that no independent pass lifted.")
	}
	if (gap || r != nil) && !mayEditProject(q) {
		return s, nil, fail(403, "An independent project operator must review the visual result.")
	}
	if r == nil && gap || r != nil && (strings.TrimSpace(r.Checked) == "" || gap && strings.TrimSpace(r.NotChecked) == "") {
		return s, nil, fail(409, "The evidence is incomplete. Give visualReview: what you checked against "+s.name()+" and what was not checked.")
	}
	chosen, err := s.chosen(q)
	if err = errors.Join(err, signText(q, &s.attachedBy)); err != nil {
		return s, nil, err
	}
	out = []string{"approved design " + chosen, "conditions: " + s.conditions}
	if r != nil {
		out = append(out, "checked: "+r.Checked)
		if r.NotChecked != "" {
			out = append(out, "not checked: "+r.NotChecked)
		}
	}
	if !s.checked {
		out = append(out, "live check: not checked")
	} else if s.attachedBy != "" {
		out = append(out, "live check: passed, attached by "+s.attachedBy+" (record "+s.checkID+")")
	}
	return s, out, nil
}

// deliveredDecision names who decides the offered result and what they check first. It grants nothing:
// task_accept and task_reopen check the actor and the evidence again.
func deliveredDecision(q *Request, t db.Task, outcome *contract.TaskOutcomeFacts) *contract.TaskNextAction {
	offer, ok := deliveredTaskResultOf(t)
	if !ok {
		return nil
	}
	person := offer.HumanOnly && minorUITask(t) || offer.Departure != "" || taskRequiresHuman(t) || visualByPerson(q, t)
	if offer.Departure != "" && !taskRequiresHuman(t) && !visualByPerson(q, t) {
		return &contract.TaskNextAction{Kind: contract.TaskNextActionKindAcceptance, Owner: firstString(ownerEmail(q), "coordinator"), Reference: offer.ResultID,
			ReleaseCondition: "The owner decides the retained design departure. An independent outside agent on the owner's Hub connection can carry the owner's explicit decision with task_accept visualReview.ownerDecision."}
	}
	if !person {
		// Evidence that cannot be read is incomplete, as for canSettle; task_get still answers.
		gap, err := visualResultGap(q, t, offer.ExecutionID, offer.questionData)
		person = gap || err != nil
	}
	if review, err := visualReviewOf(q, t, offer); err == nil && review.design.ID != "" {
		if chosen, err := review.chosen(q); err == nil {
			return &contract.TaskNextAction{Kind: contract.TaskNextActionKindAcceptance, Owner: "coordinator", Reference: offer.ResultID,
				ReleaseCondition: "An independent agent compares the installed version with approved design " + chosen +
					", and accepts with visualReview: what was checked and what was not (deliveredResult.summary names the unverified items). " +
					"It reports a departure there, and a person decides it. What has not happened yet goes into notOccurred as one sentence. Conditions of this project: " + review.conditions}
		}
	}
	owner, actor := "coordinator", "An independent authorized reviewer"
	if person {
		owner, actor = firstString(ownerEmail(q), "coordinator"), "An independent authorized person"
	}
	release := actor + " checks the offered result and accepts or reopens it."
	if offer.HumanOnly || offer.FailedCheckExecutionID != "" {
		release = actor + " reviews the unverified items in deliveredResult.summary, then accepts with those gaps or reopens it."
	}
	if outcome != nil && deref(outcome.ProofReason) != "" {
		release += " The evidence still missing is in outcome.proofReason."
	}
	return &contract.TaskNextAction{Kind: contract.TaskNextActionKindAcceptance, Owner: owner,
		Reference: offer.ResultID, ReleaseCondition: release}
}

func deliveredTaskResultFor(q *Request, t db.Task) *contract.TaskDeliveredResult {
	offer, ok := deliveredTaskResultOf(t)
	if !ok || (deref(t.WaitReason) != deliveredResult && (t.State != db.TaskStatePaused || offer.PausedProof == "")) {
		return nil
	}
	canSettle := maySettleDeliveredResult(q, t, true) && (!offer.HumanOnly || offer.Delivery != nil && mayAcceptInstalledGap(q, t, *offer.Delivery))
	if offer.PausedProof == "" && noChangeOffer(q, t, offer) {
		canSettle = maySettleDeliveredResult(q, t, true)
	}
	canSettle = canSettle && t.State != db.TaskStatePaused && offer.PausedProof == "" && checkVisualGapAuthority(q, t, offer.ExecutionID, offer.questionData) == nil &&
		(offer.Departure == "" || answersInPerson(q))
	var humanOnly *bool
	if offer.HumanOnly {
		humanOnly = ptr(true)
	}
	summary := offer.Summary
	if designImpactOf(t.CompletionRequirements) == "visual" {
		if design, err := designSelection(q, t); err == nil && hasDesignSelection(design) {
			if chosen, err := (visualReviewSubject{design: design}).chosen(q); err == nil {
				summary += "\n\nApproved design " + chosen + "."
			}
		}
	}
	if offer.Departure != "" {
		summary += "\n\nDeparture from the approved design: " + offer.Departure
	}
	return &contract.TaskDeliveredResult{
		ResultId: offer.ResultID, ExecutionId: strPtr(offer.ExecutionID), At: timeText(offer.At), Summary: summary,
		ArtifactIds: append([]string{}, offer.ArtifactIds...), CanSettle: canSettle, HumanOnly: humanOnly,
		DepartureDigest: strPtr(visualDepartureDigest(offer)),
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
	if exists && !data.HumanOnly && data.RepresentOriginals == nil && before.EarlierResult && (before.FailedCheckExecutionID == "" || data.FailedCheckExecutionID == "") {
		return nil
	}
	rejected, err := q.db().TaskDeliveryRejections(q.ctx(), taskID)
	if err != nil {
		return err
	}
	if data.HumanOnly && data.Delivery != nil {
		// A gap offer identifies the installed change, not an execution.
		if rejected, err := deliveryRejectedEarlier(q, taskID, "", *data.Delivery); err != nil || rejected {
			if err != nil {
				return err
			}
			return fail(409, "This installed change was previously reopened.")
		}
	} else if slices.ContainsFunc(rejected, func(r db.TaskDeliveryRejectionsRow) bool {
		return matchesRejectedResult(r, executionID, data.ArtifactIds)
	}) {
		return fail(409, "The selected result was previously reopened")
	}
	offer := deliveredTaskResult{questionData: data, ResultID: newID(), ExecutionID: executionID,
		OfferedBy: askedBy, Summary: summary, At: time.Now().UTC()}
	if before.Departure != "" {
		if _, pr, _, err := retainedTaskInstallation(q, t, nil); err != nil {
			return err
		} else if installedChangeRef(pr) == before.DepartureOf {
			offer.Departure, offer.DepartureOf, offer.DepartureDesign = before.Departure, before.DepartureOf, before.DepartureDesign
		}
	}
	if exists && before.ExecutionID == executionID && sameOffer(before.questionData, data) {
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

// sameOffer leaves out InstalledOn, the version each host runs now: every release of Fleet changes it, and a new result
// id then refused the person who had read the same result (T-FLT-1539). Acceptance reads the installation again itself.
func sameOffer(a, b questionData) bool {
	for _, data := range []*questionData{&a, &b} {
		if data.Delivery != nil {
			pr := *data.Delivery
			pr.InstalledOn = nil
			data.Delivery = &pr
		}
	}
	return string(jsonBytes(a)) == string(jsonBytes(b))
}

type representedAcceptanceRead struct {
	resultID string
	files    []representedOriginalRead
}

// Recheck the bytes before acquiring the task acceptance write lock. The
// acceptance transaction binds this observation to the current offer and rows.
func prepareRepresentedAcceptance(q *Request, taskID, resultID string) error {
	q.representedAcceptance = nil
	if !idOK(taskID) || !idOK(resultID) {
		return nil
	}
	return q.app.store.Read(q.ctx(), q, func(sub *Request) error {
		if err := authorizeOp(sub, "task_accept"); err != nil {
			return err
		}
		t, err := taskLoad(sub, taskID)
		if err != nil {
			return err
		}
		offer, ok := deliveredTaskResultOf(t)
		if !ok || offer.RepresentOriginals == nil || offer.ResultID != resultID || offer.PausedProof != "" ||
			t.State != db.TaskStateWaiting || deref(t.WaitReason) != deliveredResult {
			return nil
		}
		if !maySettleDeliveredResult(sub, t, true) {
			return fail(403, "This actor cannot settle the delivered result")
		}
		files, err := readRepresentedOriginals(sub, offer.ArtifactIds, true)
		if err != nil {
			return err
		}
		q.representedAcceptance = &representedAcceptanceRead{resultID: resultID, files: files}
		return nil
	})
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
		return empty, errResumeBeforeAcceptance
	}
	// The task's own run neither accepts nor reopens its result, the rule canSettle shows.
	if !maySettleDeliveredResult(q, t, true) {
		return empty, fail(403, "This actor cannot settle the delivered result")
	}
	var ownerDecision *contract.TaskVisualOwnerDecision
	if r.VisualReview != nil {
		if reopen || answersInPerson(q) {
			return empty, fail(400, "visualReview belongs to an agent's task_accept")
		}
		ownerDecision = r.VisualReview.OwnerDecision
	}
	if !reopen && t.AcceptedAt != nil {
		previous := taskAcceptanceEvidenceFor(t)
		if previous != nil && deref(previous.ResultId) == r.ResultId &&
			ownerDecision == nil && (previous.OwnerDecision == nil || answersInPerson(q)) &&
			(r.ArtifactIds == nil || slices.Equal(r.ArtifactIds, t.AcceptedArtifactIds)) {
			return taskDetail(q, t.ID)
		}
	}
	offer, ok := deliveredTaskResultOf(t)
	if !ok || offer.PausedProof != "" || offer.ResultID != r.ResultId || t.State != db.TaskStateWaiting || deref(t.WaitReason) != deliveredResult {
		return empty, fail(409, "The delivered result changed. Refresh the task.")
	}
	if offer.RepresentOriginals != nil && (r.VisualReview != nil || strings.TrimSpace(deref(r.NotOccurred)) != "") {
		return empty, fail(409, "A re-presented result requires ordinary acceptance with every verified original")
	}
	if offer.Departure != "" && !answersInPerson(q) && ownerDecision == nil {
		return empty, fail(403, "A person must decide the reported departure from the approved design.")
	}
	var reviewed []string
	if ownerDecision != nil {
		if err := checkVisualDecisionAuthority(q, t, offer, r.VisualReview); err != nil {
			return empty, err
		}
	} else if !reopen && !answersInPerson(q) {
		review, record, err := checkVisualReview(q, t, offer, r.VisualReview)
		if err != nil {
			return empty, err
		}
		reviewed = record
		if r.VisualReview != nil && strings.TrimSpace(deref(r.VisualReview.Departure)) != "" {
			by, err := actingAs(q)
			if err != nil {
				return empty, err
			}
			offer.Departure = strings.TrimSpace(*r.VisualReview.Departure) + " (reported by " + by + "; " + strings.Join(reviewed, "; ") + ")"
			offer.DepartureOf = review.change
			offer.DepartureDesign = review.design.ID
			if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: t.ID, Result: jsonBytes(offer)}); err != nil {
				return empty, err
			}
			if err := audit(q, "task:"+t.ID, "design_departure", nil, offer.Departure, auditExtra{ProjectID: t.ProjectID}); err != nil {
				return empty, err
			}
			return taskDetail(q, t.ID)
		}
	} else if err := checkVisualGapAuthority(q, t, offer.ExecutionID, offer.questionData); err != nil {
		return empty, err
	}
	if offer.HumanOnly && !reopen && reviewed == nil && (offer.Delivery == nil || !mayAcceptInstalledGap(q, t, *offer.Delivery)) {
		return empty, fail(403, "An independent project operator must decide this offer. Only the Fleet owner, or an agent acting for the owner, can waive minor-UI evidence.")
	}
	if reopen {
		transition := "reopened_by_agent"
		if answersInPerson(q) {
			transition = "reopened_in_person"
		}
		if err := audit(q, "task:"+t.ID, "result_reopened", nil, offer, auditExtra{ProjectID: t.ProjectID, Transition: transition}); err != nil {
			return empty, err
		}
		if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: t.ID}); err != nil {
			return empty, err
		}
		if _, err := taskTransition(q, t.ID, "blocked", awaitingRecovery); err != nil {
			return empty, err
		}
		if offer.HumanOnly && offer.Delivery != nil {
			reason := installedChangeLabel(*offer.Delivery) + " A person reopened the result. Retry from a fresh branch if the previous turn cannot be continued."
			if err := taskRecoveryProblem(q, t, "", "", reason, "delivery"); err != nil {
				return empty, err
			}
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
	delivery := offer.Delivery
	if offer.HumanOnly {
		delivery = selected.delivery
	}
	basis, err := checkedAcceptanceBasis(q, t, delivery, "", offer.FailedCheckExecutionID != "" || offer.HumanOnly)
	if err != nil {
		return empty, err
	}
	basis.resultID = offer.ResultID
	basis.failedCheck(offer.FailedCheckExecutionID, offer.Summary)
	basis.executionID = selected.id
	basis.remainderThrough = selected.remainderThrough
	if ownerDecision != nil {
		reviewed, basis.liveCheck, err = delegatedVisualReview(q, t, offer, selected.delivery, r.VisualReview)
		if err != nil {
			return empty, err
		}
		basis.ownerDecision = ownerDecision
	}
	if offer.HumanOnly {
		basis.gap, basis.gapDetail = true, offer.InstalledGap
	}
	if basis.reviewed = reviewed; r.VisualReview != nil && r.VisualReview.NotChecked != "" {
		basis.gap, basis.gapDetail = true, strings.TrimSpace(basis.gapDetail+" Not checked by the accepting agent: "+r.VisualReview.NotChecked)
	}
	if offer.RepresentOriginals != nil {
		files, err := readRepresentedOriginals(q, offer.ArtifactIds, false)
		if err != nil {
			return empty, err
		}
		observed := q.representedAcceptance
		if len(ids) != len(offer.ArtifactIds) || observed == nil || observed.resultID != offer.ResultID ||
			!slices.Equal(observed.files, files) || !slices.Equal(offer.RepresentedFiles, files) {
			return empty, fail(409, "Acceptance needs the complete, unchanged set of re-presented originals")
		}
		basis.reviewed = append(basis.reviewed, "re-presented originals verified, historical relationship unknown")
	}
	if unseen := strings.TrimSpace(deref(r.NotOccurred)); unseen != "" {
		basis.reviewed = append(basis.reviewed, notSeenLive+unseen)
	}
	basis.addNote(selected.carriedNote)
	if err := acceptTaskResult(q, t.ID, actor(q, q.person.Email), ids, basis); err != nil {
		return empty, err
	}
	if ownerDecision != nil {
		decision := struct {
			ResultID string                            `json:"resultId"`
			Decision *contract.TaskVisualOwnerDecision `json:"decision"`
			Evidence []string                          `json:"evidence"`
		}{offer.ResultID, ownerDecision, reviewed}
		if err := audit(q, "task:"+t.ID, "visual_departure_accepted", nil, decision, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return empty, err
		}
	}
	if offer.HumanOnly {
		if err := recordDeliveredGap(q, t, deliveredGap{delivery: *selected.delivery, kind: gapDecider(q), detail: basis.gapDetail}); err != nil {
			return empty, err
		}
	}
	return taskDetail(q, t.ID)
}

// gapDecider: who accepted a result with unverified items, a person or an independent agent.
func gapDecider(q *Request) string {
	if answersInPerson(q) {
		return "human_acceptance"
	}
	return "agent_review"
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

const liveCheckUnproven = "accepted with the live check unproven: "

func (b acceptanceBasis) liveCheckMet(t db.Task) (string, bool) {
	check, _ := taskLiveCheck(t)
	return check, check == "" || b.liveCheck != ""
}

// recordedGap: what this acceptance leaves unproven, "" when nothing is. A person who accepts a result has looked at it;
// for an agent and an automatic acceptance the evidence counts, so an unproven live check stays a gap there.
func (b acceptanceBasis) recordedGap(q *Request, id string, evidence contract.TaskAcceptanceEvidence) (string, error) {
	if b.gap {
		detail := firstString(b.gapDetail, b.policy, "a check was not completed")
		if b.unseenEvent {
			return detail, nil
		}
		return detail, checkBotAcceptanceGap(q, detail)
	}
	if evidence.AutomaticBy == nil && answersInPerson(q) {
		return "", nil
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return "", err
	}
	if check, met := b.liveCheckMet(t); !met {
		return liveCheckUnproven + check, checkBotAcceptanceGap(q, "Required live check is unproven: "+check+".")
	}
	return "", nil
}

// failedCheck: an offer after a failed check closes with that check's gap (every acceptance route).
func (b *acceptanceBasis) failedCheck(executionID, summary string) {
	if executionID == "" {
		return
	}
	b.gap, b.gapDetail = true, summary
}
