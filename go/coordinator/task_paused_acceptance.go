package main

import (
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type pausedAcceptanceRecord struct {
	Proof          string               `json:"proof"`
	Selection      string               `json:"selection"`
	LiveProofID    string               `json:"liveProofId,omitempty"`
	RequirementIDs []string             `json:"requirementIds,omitempty"`
	Sources        *pausedResultSources `json:"sources,omitempty"`
	// External is the separate confirmation of a delivery whose head differs from the Fleet receipt; Receipt is the receipt, unchanged.
	External *externalDeliveryConfirmation `json:"externalDelivery,omitempty"`
	Receipt  *fleetReceiptCopy             `json:"fleetReceipt,omitempty"`
}

type storedTaskAcceptance struct {
	contract.TaskAcceptanceEvidence
	Gap    string                  `json:"gap,omitempty"` // what the acceptance left unproven; a linked YouTrack card then stays open
	Paused *pausedAcceptanceRecord `json:"pausedAcceptance,omitempty"`
}

func ordinaryPausedTask(t db.Task) bool {
	return t.State == db.TaskStatePaused && deref(t.PauseReason) == "" && t.HeldBy == nil && t.HoldReason == nil
}

func mayOperatePausedResult(q *Request, t db.Task) bool {
	return q.person != nil && !isViewer(q.person) && mayAccessProjectID(q.person, deref(t.ProjectID))
}

// Both callers hold TaskLifecycleLock, the task row lock shared by admission and handout.
func pausedTaskResult(q *Request, t db.Task, selectedIDs []string, external *externalDeliveryConfirmation) (taskAcceptanceResult, acceptanceBasis, error) {
	var result taskAcceptanceResult
	var basis acceptanceBasis
	if !ordinaryPausedTask(t) || deref(t.WaitReason) == awaitingReviewReplan {
		return result, basis, fail(409, "Acceptance requires an ordinary pause without a pending review replan")
	}
	if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
		if err == nil {
			err = fail(409, "Task has an unresolved "+reason)
		}
		return result, basis, err
	}
	unsettled := fail(409, "Task has pending work or an unresolved acceptance offer")
	if pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID); err != nil || pending {
		return result, basis, firstError(err, unsettled)
	}
	if active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &t.ID); err != nil || active {
		return result, basis, firstError(err, unsettled)
	}
	if active, err := q.db().TaskPausedDetachedReviewActive(q.ctx(), db.TaskPausedDetachedReviewActiveParams{
		TaskID: t.ID, ProjectID: deref(t.ProjectID),
	}); err != nil || active {
		return result, basis, firstError(err, unsettled)
	}
	if offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID); err != nil || len(offers) != 0 {
		return result, basis, firstError(err, unsettled)
	}
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, nil); err != nil || blocked {
		return result, basis, firstError(err, unsettled)
	}
	if pending, err := q.db().TaskPausedPendingRequiredReservation(q.ctx(), db.TaskPausedPendingRequiredReservationParams{
		TaskID: t.ID, ProjectID: deref(t.ProjectID),
	}); err != nil || pending {
		return result, basis, firstError(err, fail(409, "A required artifact reservation is unresolved"))
	}
	if err := experimentRefusal(q, t.ID, nil); err != nil {
		return result, basis, err
	}
	if needsDesignSelection(t) || minorUITask(t) {
		return result, basis, fail(409, "Design and visual delivery use their existing verification path")
	}
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return result, basis, err
	}
	pr, err := requestedAcceptanceDelivery(q, t, req, policy)
	if err != nil {
		return result, basis, externalEarlyRefusal(q, t, nil, external, err)
	}
	if pr == nil || !strings.EqualFold(pr.Repo, githubPublicRepo) || !installedSupersedingDelivery(*pr, policy) {
		return result, basis, externalEarlyRefusal(q, t, pr, external, fail(409, "The task has no verified native release installation"))
	}
	publication, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
	noPublication := fail(409, "The latest managed publication does not match the installed head")
	if errors.Is(err, pgx.ErrNoRows) {
		return result, basis, externalEarlyRefusal(q, t, pr, external, noPublication)
	}
	if err != nil {
		return result, basis, err
	}
	reviewHead := pr.HeadSHA
	if external != nil && publication.HeadSha != pr.HeadSHA {
		reviewHead = publication.HeadSha // the Fleet receipt stays the premise; the confirmation covers the delivered head
	}
	if publication.Provider != "github" || publication.Host != "github.com" || !strings.EqualFold(publication.Repo, pr.Repo) ||
		publication.Number != pr.Number || publication.Branch != pr.Branch || publication.HeadSha != reviewHead || publication.SourceExecutionID == "" {
		return result, basis, externalEarlyRefusal(q, t, pr, external, noPublication)
	}
	publisher, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publication.SourceExecutionID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (publisher.Kind != db.ExecutionKindAgentRun || publisher.SessionID == nil || deref(publisher.ProjectID) != deref(t.ProjectID)) {
		return result, basis, externalEarlyRefusal(q, t, pr, external, fail(409, "The exact publication has no primary publisher for this task"))
	}
	if err != nil {
		return result, basis, err
	}
	review, err := q.db().TaskPausedIndependentReview(q.ctx(), db.TaskPausedIndependentReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: publication.Host,
		Branch: pr.Branch, HeadSha: reviewHead, SessionID: *publisher.SessionID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return result, basis, err
	}
	var receipt *fleetReceiptCopy
	if reviewHead != pr.HeadSHA {
		reviewFound := err == nil
		claimed := *external
		claimed.Verified = nil // only Fleet's own reads count, at the offer and again at acceptance
		facts, err := readExternalDeliveryFacts(q, deref(t.ProjectID), *pr, claimed)
		if err != nil {
			return result, basis, err
		}
		claimed.Verified = &facts
		external = &claimed
		accounted, err := accountedTask(q, t, publication.SourceExecutionID)
		if err != nil {
			return result, basis, err
		}
		gaps := externalDeliveryGaps(*pr, publication, reviewFound, taskRequirementRowsOf(accounted), claimed, facts)
		if len(gaps) > 0 {
			return result, basis, fail(409, "External delivery is not proven: "+strings.Join(gaps, "; "))
		}
		c := receiptCopyOf(publication, review)
		receipt = &c
	} else if errors.Is(err, pgx.ErrNoRows) {
		return result, basis, fail(409, "No independent managed review matches the installed head")
	} else {
		external = nil
	}
	if err := checkDeliveredImplementationReport(q, t, *pr); err != nil {
		return result, basis, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil {
		return result, basis, err
	}
	installedAt, err := time.Parse(time.RFC3339Nano, pr.DeliveredAt)
	if err != nil {
		return result, basis, errAcceptanceDeliveryProof
	}
	verified, err := taskOutcomeVerification(q, t, proof, *pr, installedAt)
	if err != nil || verified.verdict != "proven" {
		return result, basis, firstError(err, errAcceptanceLiveCheckProof)
	}
	if publisher.State != db.ExecutionStateSucceeded || publisher.Observation != db.ObservationConfirmed ||
		(publisher.Outcome != "" && publisher.Outcome != "succeeded") || designStageExecution(publisher) {
		return result, basis, fail(409, "The exact publisher has no confirmed successful result")
	}
	producer := publisher
	var sources *pausedResultSources
	var earlier bool
	if len(selectedIDs) > 0 {
		first, err := q.db().ArtByID(q.ctx(), selectedIDs[0])
		if errors.Is(err, pgx.ErrNoRows) {
			return result, basis, fail(409, "A selected original is no longer available")
		}
		if err != nil {
			return result, basis, err
		}
		earlier = deref(first.ExecutionID) != publisher.ID
	}
	if earlier {
		result, producer, sources, err = reconcilePausedOriginals(q, t, *pr, publication, publisher, review, selectedIDs)
	} else {
		if publisher.Outcome != "succeeded" && (!deliverySuppliesResult(t, *pr) || !deliveryRequirementsKnown(t)) {
			return result, basis, errMissingSuccessfulWorkReport
		}
		result, err = installedPublisherArtifacts(q, t, publisher, *pr)
		if err == nil {
			ids := selectedIDs
			if ids == nil {
				ids = result.artifacts
			}
			if !result.matches(ids) {
				return result, basis, fail(409, "Acceptance must select stored originals and include all required artifacts")
			}
			sources = pausedReviewSources(publisher.ID, review)
			err = bindPausedPublisherOriginals(q, t, sources, ids)
		}
	}
	if err != nil {
		return result, basis, err
	}
	if err := guardInstalledOriginal(q, t, publisher.ID, *pr); err != nil {
		return result, basis, err
	}
	if err := checkPausedResultTail(q, t, producer, proof, *pr, installedAt, verified); err != nil {
		return result, basis, err
	}
	basis, err = checkedAcceptanceBasis(q, t, pr, "", false)
	if err != nil {
		return result, basis, err
	}
	delivery := []any{pr.Repo, pr.Number, pr.URL, pr.Branch, pr.HeadSHA, pr.MergeSHA, pr.Stage, pr.Release, pr.ReleaseTarget, pr.DeliveredAt}
	type requirementIdentity struct {
		ID, Text, SourceDecision string
		Origins                  []contract.TaskRequirementOrigin
	}
	var requirements []requirementIdentity
	for _, row := range taskRequirementRowsOf(t) {
		requirements = append(requirements, requirementIdentity{row.Id, row.Text, row.SourceDecision, row.Origins})
	}
	slices.SortFunc(requirements, func(a, b requirementIdentity) int { return strings.Compare(a.ID, b.ID) })
	state := []any{t.StateAt, t.ProjectID, t.Title, t.ExpectedOutcome, t.ResultDestination, rawJSON(t.CompletionRequirements),
		requirements, delivery, result.id, slices.Sorted(slices.Values(result.required)), proof.VerificationKey, sources}
	if external != nil { // an ordinary offer keeps its pre-existing hash
		state = append(state, external, receipt)
	}
	selection := frameHash(state)
	basis.paused = &pausedAcceptanceRecord{Proof: frameHash([]any{selection, rawJSON(t.RequirementRows), verified.id}), Selection: selection,
		LiveProofID: verified.id, Sources: sources, External: external, Receipt: receipt}
	basis.executionID = result.id
	return result, basis, nil
}

func offerPausedTaskResult(q *Request, t db.Task, r *contract.TaskRequestAcceptanceRequest) (contract.TaskDetail, error) {
	var empty contract.TaskDetail
	if !mayOperatePausedResult(q, t) {
		return empty, fail(403, "This actor cannot offer a paused result")
	}
	if ordinaryPausedTask(t) {
		if err := recordTaskRequirements(q, t.ID); err != nil {
			return empty, err
		}
		var err error
		if t, err = taskLoad(q, t.ID); err != nil {
			return empty, err
		}
	}
	result, basis, err := pausedTaskResult(q, t, r.ArtifactIds, externalDeliveryOf(r.Rest))
	if err != nil {
		return empty, err
	}
	ids := result.artifacts
	if r.ArtifactIds != nil {
		ids = r.ArtifactIds
	}
	if !result.matches(ids) {
		return empty, fail(409, "Acceptance must select stored originals and include all required artifacts")
	}
	before, exists := deliveredTaskResultOf(t)
	auditField := "paused_result_offered"
	var previous *deliveredTaskResult
	if exists {
		sameIDs := slices.Equal(before.ArtifactIds, ids)
		if before.PausedProof == basis.paused.Proof && sameIDs {
			return settleVerifiedExternalOffer(q, t.ID, before, basis)
		}
		if before.PausedSelection != basis.paused.Selection || before.ExecutionID != result.id || !sameIDs ||
			basis.paused.LiveProofID == "" || before.PausedLiveProof == basis.paused.LiveProofID {
			return empty, fail(409, "The task already has a different result offer")
		}
		auditField, previous = "paused_result_reoffered", &before
	}
	summary := firstString(deref(r.Text), t.Title)
	offer := deliveredTaskResult{questionData: questionData{ArtifactIds: append([]string{}, ids...), Delivery: basis.delivery},
		ResultID: newID(), ExecutionID: result.id, OfferedBy: actor(q, "operator"), Summary: string([]rune(summary)[:min(len([]rune(summary)), 2000)]),
		At: time.Now().UTC(), PausedProof: basis.paused.Proof, PausedSelection: basis.paused.Selection,
		PausedLiveProof: basis.paused.LiveProofID, PausedSources: basis.paused.Sources, PausedExternal: basis.paused.External}
	if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: t.ID, Result: jsonBytes(offer)}); err != nil {
		return empty, err
	}
	if err := audit(q, "task:"+t.ID, auditField, previous, offer, auditExtra{ProjectID: t.ProjectID}); err != nil {
		return empty, err
	}
	if basis.paused.External != nil && previous == nil { // separate append-only record, once per offer; the Fleet receipt copy is the original as stored
		if err := audit(q, "task:"+t.ID, "external_delivery_confirmed", nil, struct {
			Confirmation *externalDeliveryConfirmation `json:"confirmation"`
			Receipt      *fleetReceiptCopy             `json:"fleetReceipt"`
		}{basis.paused.External, basis.paused.Receipt}, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return empty, err
		}
	}
	return settleVerifiedExternalOffer(q, t.ID, offer, basis)
}

// settleVerifiedExternalOffer accepts a fully verified external delivery in the same call, with no further click
// (FLT-114 decision 3A), when the offering actor may settle it. A task whose acceptance is reserved to a person keeps
// the offer for that person. Any refusal of the settle rolls the whole request back.
func settleVerifiedExternalOffer(q *Request, taskID string, offer deliveredTaskResult, basis acceptanceBasis) (contract.TaskDetail, error) {
	if basis.paused == nil || basis.paused.External == nil {
		return taskDetail(q, taskID)
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return contract.TaskDetail{}, err
	}
	if taskRequiresHuman(t) || !maySettleDeliveredResult(q, t, false) {
		return taskDetail(q, taskID) // a task reserved to a person keeps the offer for that person, whoever requested it
	}
	return settlePausedTaskResult(q, t, &contract.TaskSettleResultRequest{TaskId: taskID, ResultId: offer.ResultID}, false)
}

func settlePausedTaskResult(q *Request, t db.Task, r *contract.TaskSettleResultRequest, reopen bool) (contract.TaskDetail, error) {
	var empty contract.TaskDetail
	if !mayOperatePausedResult(q, t) || !maySettleDeliveredResult(q, t, reopen) {
		return empty, fail(403, "This actor cannot settle a paused result")
	}
	offer, ok := deliveredTaskResultOf(t)
	if !ordinaryPausedTask(t) || !ok || offer.PausedProof == "" || offer.ResultID != r.ResultId {
		return empty, fail(409, "The paused result changed. Refresh the task.")
	}
	if reopen {
		if err := audit(q, "task:"+t.ID, "result_reopened", nil, offer, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return empty, err
		}
		if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: t.ID}); err != nil {
			return empty, err
		}
		return taskDetail(q, t.ID)
	}
	result, basis, err := pausedTaskResult(q, t, offer.ArtifactIds, offer.PausedExternal)
	if err != nil {
		return empty, err
	}
	if offer.PausedProof != basis.paused.Proof || result.id != offer.ExecutionID || !result.matches(offer.ArtifactIds) {
		return empty, fail(409, "The paused result changed. Refresh the task and request acceptance again.")
	}
	ids := offer.ArtifactIds
	if r.ArtifactIds != nil {
		ids = r.ArtifactIds
		if !result.matches(ids) || slices.ContainsFunc(ids, func(id string) bool { return !slices.Contains(offer.ArtifactIds, id) }) {
			return empty, fail(409, "Acceptance must select offered originals and retain required artifacts")
		}
	}
	accounted, err := accountedTask(q, t, basis.executionID)
	if err != nil {
		return empty, err
	}
	if err := checkPausedRequirements(accounted, r.RequirementIds, maySettleDeliveredResult(q, t, true)); err != nil {
		return empty, err
	}
	basis.resultID, basis.named = offer.ResultID, r.RequirementIds
	basis.paused.RequirementIDs = slices.Sorted(slices.Values(r.RequirementIds))
	by := actor(q, "operator")
	if err := audit(q, "task:"+t.ID, "paused_result_accepted", offer, struct {
		Evidence       contract.TaskAcceptanceEvidence `json:"evidence"`
		ArtifactIDs    []string                        `json:"artifactIds"`
		RequirementIDs []string                        `json:"requirementIds"`
	}{basis.record(q, by), ids, basis.paused.RequirementIDs}, auditExtra{ProjectID: t.ProjectID}); err != nil {
		return empty, err
	}
	if err := acceptTaskResult(q, t.ID, by, ids, basis); err != nil {
		return empty, err
	}
	return taskDetail(q, t.ID)
}

func checkPausedRequirements(t db.Task, named []string, human bool) error {
	rows := taskRequirementRowsOf(t)
	for _, id := range named {
		if !slices.ContainsFunc(rows, func(row contract.TaskRequirement) bool { return row.Id == id }) {
			return fail(400, "Unknown requirement row "+id)
		}
	}
	for _, row := range obligations(t) {
		if row.Disposition != reqSatisfied && row.Disposition != reqWaived &&
			(row.Disposition != reqOpen || !slices.Contains(named, row.Id)) {
			return fail(409, "The task has an unsettled requirement "+row.Id)
		}
		if row.Disposition == reqOpen && !human {
			return fail(403, "An unproven requirement needs human acceptance")
		}
	}
	for _, requirement := range requirementTexts(deref(t.ExpectedOutcome)) {
		if !slices.ContainsFunc(rows, func(row contract.TaskRequirement) bool { return row.Id == requirementID(requirement) }) {
			return fail(409, "The task has an unrecorded requirement")
		}
	}
	return nil
}

func firstError(first, fallback error) error {
	if first != nil {
		return first
	}
	return fallback
}

// externalEarlyRefusal names every external-delivery gap Fleet can read when the delivery, live-check or installation
// check refuses before the chain is checked, so one refusal lists the review, patch, CI, queue and requirement gaps
// too. The refusal stands whatever the gaps are; an ordinary request, or one with no retained delivery of the task,
// keeps its refusal unchanged.
func externalEarlyRefusal(q *Request, t db.Task, pr *deliveryMergedPR, external *externalDeliveryConfirmation, refusal error) error {
	var he *HTTPError
	if external == nil || !errors.As(refusal, &he) || he.Code != 409 {
		return refusal
	}
	missingProof := ""
	if pr == nil {
		proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
		switch {
		case errors.Is(err, pgx.ErrNoRows), err == nil && deref(proof.ProjectID) != deref(t.ProjectID):
			// No retained delivery to read: the other links are still named, next to this gap.
			missingProof = "delivery: the task has no retained delivery proof"
			pr = &deliveryMergedPR{}
		case err != nil:
			return err
		default:
			retained, err := scopedRetainedDelivery(q, proof)
			if err != nil {
				return err
			}
			pr = &retained
		}
	}
	var pub db.TaskLatestPublishedPRRow
	reviewFound := false
	if p, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID); err == nil {
		pub = p
		publisher, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &p.SourceExecutionID})
		if err == nil && publisher.SessionID != nil {
			_, err = q.db().TaskPausedIndependentReview(q.ctx(), db.TaskPausedIndependentReviewParams{
				ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: p.Repo, Host: p.Host,
				Branch: p.Branch, HeadSha: p.HeadSha, SessionID: *publisher.SessionID,
			})
			reviewFound = err == nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	claimed := *external
	claimed.Verified = nil
	facts, err := readExternalDeliveryFacts(q, deref(t.ProjectID), *pr, claimed)
	if err != nil {
		return err
	}
	accounted, err := accountedTask(q, t, pub.SourceExecutionID)
	if err != nil {
		return err
	}
	gaps := externalDeliveryGaps(*pr, pub, reviewFound, taskRequirementRowsOf(accounted), claimed, facts)
	if missingProof != "" {
		gaps = append([]string{missingProof}, gaps...)
	}
	// A required live check is verified on the installed delivery: without one it has nothing to be proven on.
	if check, _ := taskLiveCheck(t); check != "" && (missingProof != "" || !pr.Delivered) {
		gaps = append(gaps, "live check: the required check has no installed delivery to be verified on")
	}
	if len(gaps) == 0 {
		return refusal
	}
	return fail(409, he.Msg+". External delivery is not proven: "+strings.Join(gaps, "; "))
}
