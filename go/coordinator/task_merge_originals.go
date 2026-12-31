package main

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op(representOriginalsOp, representMergeOriginals)
}

const representOriginalsOp = "task_represent_originals"

type representedOriginalsOffer struct {
	task     db.Task
	before   deliveredTaskResult
	data     questionData
	selected taskAcceptanceResult
	by       string
	deadline time.Time
	replay   bool
}

// Verify storage outside the write transaction, then recheck authority, the
// delivery, and the exact artifact records under the task lifecycle lock.
func representMergeOriginals(q *Request, r *contract.TaskRepresentOriginalsRequest) (contract.TaskDetail, error) {
	var out contract.TaskDetail
	ids, request := r.ArtifactIds, r.Evidence
	if !idOK(r.TaskId) || len(request.SourceArtifactIds) == 0 || len(ids) <= len(request.SourceArtifactIds) ||
		request.ChangeUrl == "" || !validCommitSHA(request.HeadSha) || !validCommitSHA(request.MergeSha) ||
		!idOK(request.LatestExecutionId) || slices.ContainsFunc(ids, func(id string) bool { return !idOK(id) }) {
		return out, fail(400, "Supply the task, source and recovery IDs, exact delivery, and latest primary execution")
	}
	for _, id := range request.SourceArtifactIds {
		if !slices.Contains(ids, id) {
			return out, fail(409, "The selected artifact IDs omit a source original")
		}
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	request.SourceArtifactIds = slices.Clone(request.SourceArtifactIds)
	slices.Sort(request.SourceArtifactIds)
	var files []representedOriginalRead
	var initial representedOriginalsOffer
	var replay bool
	err := q.app.store.Read(q.ctx(), q, func(sub *Request) error {
		plan, err := planRepresentedOriginals(sub, r.TaskId, ids, &request)
		if err != nil {
			return err
		}
		initial = plan
		replay = plan.replay
		files, err = readRepresentedOriginals(sub, ids, true)
		if err != nil {
			return err
		}
		if replay && sub.hubFleet == nil {
			if !slices.Equal(plan.before.RepresentedFiles, files) {
				return fail(409, "The offered originals changed. Refresh the task.")
			}
			out, err = taskDetail(sub, r.TaskId)
		}
		return err
	})
	if err != nil || replay && q.hubFleet == nil {
		return out, err
	}
	err = q.app.store.Write(q.ctx(), q, nil, func(sub *Request) error {
		if err := refreshRequestAccess(sub); err != nil {
			return err
		}
		if sub.hubFleet != nil {
			if err := sub.hubFleet.authorizeWrite(sub); err != nil {
				return err
			}
		}
		if err := sub.db().TaskLifecycleLock(sub.ctx(), r.TaskId); err != nil {
			return err
		}
		plan, err := planRepresentedOriginals(sub, r.TaskId, ids, &request)
		if err != nil {
			return err
		}
		if plan.replay {
			if !slices.Equal(plan.before.RepresentedFiles, files) {
				return fail(409, "The offered originals changed during verification")
			}
		} else {
			if plan.selected.id != initial.selected.id || plan.data.Delivery.Branch != initial.data.Delivery.Branch ||
				!sameDeliveryRef(plan.data.Delivery, initial.data.Delivery) {
				return fail(409, "The reviewed publication changed during verification")
			}
			fresh, err := readRepresentedOriginals(sub, ids, false)
			if err != nil {
				return err
			}
			if !slices.Equal(files, fresh) {
				return fail(409, "The selected originals changed during verification")
			}
			if err := retainRepresentedOriginals(sub, plan, files); err != nil {
				return err
			}
		}
		out, err = taskDetail(sub, r.TaskId)
		if err == nil && sub.hubFleet != nil {
			return recordHubFleetWrite(sub, representOriginalsOp, out)
		}
		return err
	})
	return out, err
}

func planRepresentedOriginals(q *Request, taskID string, ids []string, request *contract.TaskRepresentOriginals) (representedOriginalsOffer, error) {
	var plan representedOriginalsOffer
	t, err := taskLoad(q, taskID)
	if err != nil {
		return plan, err
	}
	if q.hubProject != "" && deref(t.ProjectID) != q.hubProject {
		return plan, errNotFound
	}
	if !mayWriteIn(q.person, deref(t.ProjectID)) || !mayDecideTask(q, t.ID) {
		return plan, fail(403, "An independent project operator must re-present originals")
	}
	if !taskCanReviewResult(t) {
		return plan, fail(409, "The task is not waiting for a result decision")
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
	if err != nil {
		return plan, err
	}
	selected, err := mergeOriginalsResult(q, t, ids, pending, nil, request)
	if err != nil {
		return plan, err
	}
	if selected.id == "" {
		return plan, fail(409, "The task has no eligible verified merge for re-presenting originals")
	}
	data := questionData{RepresentOriginals: request, EarlierResult: true, ArtifactIds: ids, Delivery: selected.delivery}
	by := actor(q, "operator")
	before, exists := deliveredTaskResultOf(t)
	plan = representedOriginalsOffer{task: t, before: before, data: data, selected: selected, by: by}
	if exists && before.PausedProof == "" && before.OfferedBy == by && before.ExecutionID == selected.id &&
		deref(t.WaitReason) == deliveredResult && before.RepresentOriginals != nil &&
		before.Delivery != nil && before.Delivery.Branch == data.Delivery.Branch && sameDeliveryRef(before.Delivery, data.Delivery) &&
		slices.Equal(before.ArtifactIds, ids) && string(jsonBytes(before.RepresentOriginals)) == string(jsonBytes(request)) {
		fresh, err := readRepresentedOriginals(q, ids, false)
		if err != nil {
			return plan, err
		}
		if !slices.Equal(before.RepresentedFiles, fresh) {
			return plan, fail(409, "The offered originals changed. Refresh the task.")
		}
		plan.replay = true
		return plan, nil
	}
	if before.ResultID != request.PreviousResultId {
		return plan, fail(409, "The delivered result changed. Refresh the task.")
	}
	if exists && before.PausedProof == "" {
		previous, err := eligibleOfferedTaskResult(q, t.ID, "", before.questionData, pending, before.OfferedBy)
		if err == nil && previous.id == before.ExecutionID && previous.matches(before.ArtifactIds) &&
			(before.EarlierResult || previous.matches(ids)) {
			return plan, fail(409, "The task already has an eligible delivered result")
		}
		var refusal *HTTPError
		if err != nil && (!errors.As(err, &refusal) || refusal.Code != 409) {
			return plan, err
		}
	}
	latest, err := mergeOriginalsExecution(q, t, request.LatestExecutionId, request)
	if err != nil {
		return plan, err
	}
	recovery, err := taskRecovery(q, t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return plan, err
	}
	plan.deadline = expiredRecoveryLease(time.Now(), t, recovery, latest)
	if plan.deadline.IsZero() {
		return plan, fail(409, "The task has no expired recovery lease")
	}
	return plan, nil
}

func retainRepresentedOriginals(q *Request, plan representedOriginalsOffer, files []representedOriginalRead) error {
	t := plan.task
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	const summary = "Verified source originals re-presented with the retained recovery files. Their historical relationship is unknown. Review the files and decide this offer separately."
	plan.data.RepresentedFiles = files
	if err := retainDeliveredResult(q, t.ID, plan.selected.id, summary, plan.by, jsonBytes(plan.data), open); err != nil {
		return err
	}
	current, err := taskLoad(q, t.ID)
	if err != nil {
		return err
	}
	offer, ok := deliveredTaskResultOf(current)
	if !ok || offer.ResultID == plan.before.ResultID || !sameOffer(offer.questionData, plan.data) {
		return fail(409, "Fleet could not retain the fresh offer")
	}
	evidence := struct {
		Offer        deliveredTaskResult `json:"offer"`
		LeaseExpired time.Time           `json:"leaseExpiredAt"`
		Relationship string              `json:"historicalRelationship"`
	}{offer, plan.deadline, "unknown"}
	var prior *deliveredTaskResult
	if plan.before.ResultID != "" {
		prior = &plan.before
	}
	return audit(q, "task:"+t.ID, "originals_represented", prior, evidence, auditExtra{ProjectID: t.ProjectID})
}

type representedOriginalRead struct {
	ArtifactID  string `json:"artifactId"`
	ExecutionID string `json:"executionId"`
	Name        string `json:"name"`
	SHA256      string `json:"sha256"`
	Bytes       int64  `json:"bytes"`
}

func readRepresentedOriginals(q *Request, ids []string, stream bool) ([]representedOriginalRead, error) {
	ctx := fleetScreenshotReadContext(q.ctx(), fleetScreenshotReader(q.person))
	files := make([]representedOriginalRead, 0, len(ids))
	for _, id := range ids {
		unavailable := fail(409, "A selected original is unavailable from verified storage. Check its storage status before offering a result.")
		x, err := readableArtifactRow(ctx, q.app, id)
		if err != nil {
			return nil, unavailable
		}
		files = append(files, representedOriginalRead{id, deref(x.ExecutionID), x.Name, x.ContentHash, x.Size})
		if !stream {
			continue
		}
		open, err := artifactReadStored(ctx, q.app, x, nil, requestDatabaseScope(q), true)
		if err != nil {
			return nil, unavailable
		}
		body, err := open()
		if err != nil {
			return nil, unavailable
		}
		hash := sha256.New()
		n, readErr := io.Copy(hash, body)
		closeErr := body.Close()
		if readErr != nil || closeErr != nil || n != x.Size || fmt.Sprintf("%x", hash.Sum(nil)) != x.ContentHash {
			return nil, fail(409, "A selected original no longer matches its verified content. Verify the retained original in storage before offering a result.")
		}
	}
	return files, nil
}

// Keep the ordinary result reconciliation signal for callers that do not
// explicitly re-present originals.
func mergeOriginalsRefusal(represent *contract.TaskRepresentOriginals, message string) error {
	if represent == nil {
		return errRetainedResultReconciliation
	}
	return &HTTPError{Code: 409, kind: errRetainedResultReconciliation, Msg: message, deliveryReason: "represented_originals_conflict"}
}

// mergeOriginalsResult reconciles explicitly selected originals under their
// producing runs, with the reviewed publisher as the result execution.
func mergeOriginalsResult(q *Request, t db.Task, ids []string, pending bool, expected *deliveryMergedPR, represent *contract.TaskRepresentOriginals) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	if pending || t.HeldBy != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused ||
		needsDesignSelection(t) || minorUITask(t) || len(ids) < 2 || t.ProjectID == nil {
		return none, nil
	}
	if represent != nil && designImpactOf(t.CompletionRequirements) != "nonvisual" {
		return none, fail(409, "Re-presenting originals requires an explicitly nonvisual task")
	}
	if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
		return none, cmp.Or(err, mergeOriginalsRefusal(represent, "The task has a blocking question or dependency. Resolve it before re-presenting originals."))
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, err
	}
	pr, err := requestedAcceptanceDelivery(q, t, req, deliveryPolicyForProject(q, *t.ProjectID))
	if err != nil {
		return none, err
	}
	if pr == nil || !taskDeliveryEndsAtMerge(*pr) {
		return none, nil
	}
	if pr.Branch == "" || urlHost(pr.URL) == "" || expected != nil && (!sameDeliveryRef(pr, expected) || pr.Branch != expected.Branch) {
		return none, mergeOriginalsRefusal(represent, "The retained merge does not identify the exact publication. Refresh the task and compare its merge with the managed publication.")
	}
	if represent != nil && (pr.URL != represent.ChangeUrl || pr.HeadSHA != represent.HeadSha || pr.MergeSHA != represent.MergeSha) {
		return none, fail(409, "The verified delivery changed. Refresh the task and delivery status.")
	}
	host, number := urlHost(pr.URL), fmt.Sprint(pr.Number)
	publication, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: *t.ProjectID, TaskID: t.ID, Host: host, Repo: pr.Repo, Number: number, Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, mergeOriginalsRefusal(represent, "There is no managed publication receipt for the exact merge. Compare the branch and head in the task's delivery and publishing history.")
	}
	if err != nil {
		return none, err
	}
	publisher, err := mergeOriginalsExecution(q, t, publication.ExecutionID, represent)
	if err != nil {
		return none, err
	}
	review, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: *t.ProjectID, TaskID: t.ID, Host: host, Repo: pr.Repo, Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: deref(publisher.SessionID),
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !review {
		return none, mergeOriginalsRefusal(represent, "The exact publication lacks a matching independent review record. Check the review on that head in the task's publishing history.")
	}
	if err != nil {
		return none, err
	}

	merged, _ := time.Parse(time.RFC3339, pr.MergedAt) // validated by taskDeliveryEndsAtMerge
	source, recovery, err := mergeOriginalProducers(q, t, ids, publisher, merged, represent)
	if err != nil {
		return none, err
	}
	for _, id := range []string{source, publisher.ID, recovery} {
		rejected, err := deliveryRejectedEarlier(q, t.ID, id, *pr)
		if err != nil || rejected {
			return none, cmp.Or(err, mergeOriginalsRefusal(represent, "This delivery or one of its result turns was rejected. Review the prior decision before offering a result."))
		}
	}
	if err := guardOwedResult(q, t.ID); err != nil {
		return none, err
	}
	earlierRequired, err := q.db().TaskHasEarlierRequiredOriginal(q.ctx(), db.TaskHasEarlierRequiredOriginalParams{TaskID: &t.ID, ExecutionID: source})
	if err != nil || earlierRequired {
		return none, cmp.Or(err, mergeOriginalsRefusal(represent, "Required originals precede the selected source turn. Reconcile those earlier originals before offering a result."))
	}
	latest, err := acceptanceExecution(q, t.ID, false, nil)
	if err != nil {
		return none, err
	}
	if represent != nil && latest.ID != represent.LatestExecutionId {
		return none, fail(409, "The latest primary execution changed. Refresh the task.")
	}
	origin, err := mergeOriginalsExecution(q, t, source, represent)
	if err != nil {
		return none, err
	}
	continued, err := q.db().TaskSessionContinuesPublisher(q.ctx(), db.TaskSessionContinuesPublisherParams{
		PublisherID: source, LatestID: latest.ID, PublishedAt: tsOf(origin.StartedAt),
		Repo: pr.Repo, Host: host, Number: number, Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if err != nil || !continued.Continued || source != publisher.ID && !slices.Contains(continued.InterveningIds, publisher.ID) {
		return none, cmp.Or(err, mergeOriginalsRefusal(represent, "The work between the source and latest turn does not establish a continuation of the exact reviewed publication. Check successful turn order and look for another branch or head in publishing history."))
	}
	if represent != nil && recovery != latest.ID && !slices.Contains(continued.InterveningIds, recovery) {
		return none, mergeOriginalsRefusal(represent, "The recovery turn is outside the confirmed continuation. Select originals from the eligible recovery turn.")
	}

	selected := taskAcceptanceResult{id: publisher.ID, delivery: pr, requireHuman: true, remainderThrough: latest.ID}
	for _, id := range append(append([]string{source}, continued.InterveningIds...), latest.ID) {
		run, err := mergeOriginalsExecution(q, t, id, represent)
		if err != nil {
			return none, err
		}
		if run.SessionID == nil || deref(run.SessionID) != deref(publisher.SessionID) {
			return none, mergeOriginalsRefusal(represent, "The run is outside the reviewed publisher's conversation. Check the source and recovery turns in that conversation.")
		}
		upload, err := q.db().ReservationDeliveryOriginalUpload(q.ctx(), db.ReservationDeliveryOriginalUploadParams{
			ExecutionID: &id, ProjectID: t.ProjectID, TaskID: t.ID,
		})
		if err != nil || upload.Pending || upload.StalledArtifactID != "" {
			return none, cmp.Or(err, mergeOriginalsRefusal(represent, "An original upload is unresolved. Check its storage status before offering a result."))
		}
		required, err := installedContinuationOriginals(q, t, id)
		if err != nil {
			return none, err
		}
		if id != source && id != recovery && len(required) != 0 {
			return none, mergeOriginalsRefusal(represent, "Another continuation has required originals. Reconcile them before offering a result.")
		}
		if id == recovery && represent != nil {
			// No historical link distinguishes a required copy from another
			// optional original of this turn. Keep the entire recovery set.
			originals, err := q.db().TaskAcceptanceArtifacts(q.ctx(), db.TaskAcceptanceArtifactsParams{TaskID: &t.ID, ExecutionID: &id})
			if err != nil {
				return none, err
			}
			selected.required = append(selected.required, originals...)
		} else if id == source || id == recovery {
			result, err := acceptanceExecutionResult(q, t, run, false, "")
			if err != nil {
				return none, err
			}
			if represent != nil && (len(result.required) != len(represent.SourceArtifactIds) ||
				!result.matches(represent.SourceArtifactIds)) {
				return none, mergeOriginalsRefusal(represent, "The source selection differs from that turn's required originals. Refresh the artifact records and select the complete required source set.")
			}
			selected.required = append(selected.required, result.required...)
		}
	}
	selected.artifacts = selected.required
	if represent != nil {
		selected.artifacts = ids
	}
	if !selected.matches(ids) || represent == nil && len(ids) != len(selected.required) {
		return none, mergeOriginalsRefusal(represent, "The selection omits a required source or a retained recovery original. Refresh the artifact records and include the complete sets.")
	}
	if represent != nil {
		// Even an optional historic recovery copy is mandatory on this offer.
		selected.required = ids
	}
	return checkDeliveredArtifactRefusals(q, t, selected)
}

func mergeOriginalsExecution(q *Request, t db.Task, id string, represent *contract.TaskRepresentOriginals) (db.TaskAcceptanceExecutionRow, error) {
	const ineligibleTurn = "A turn is unavailable or is not confirmed successful work for this task. Check the task's execution history before offering a result."
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &id})
	if errors.Is(err, pgx.ErrNoRows) {
		return run, mergeOriginalsRefusal(represent, ineligibleTurn)
	}
	if err != nil {
		return run, err
	}
	if run.Kind != db.ExecutionKindAgentRun || run.State != db.ExecutionStateSucceeded || run.Observation != db.ObservationConfirmed ||
		(run.Outcome != "" && run.Outcome != "succeeded") || run.SessionID == nil || run.StartedAt == nil ||
		run.EndedAt == nil || run.EndedAt.Before(*run.StartedAt) || deref(run.ProjectID) != deref(t.ProjectID) || designStageExecution(run) {
		return run, mergeOriginalsRefusal(represent, ineligibleTurn)
	}
	return run, nil
}

func mergeOriginalProducers(q *Request, t db.Task, ids []string, publisher db.TaskAcceptanceExecutionRow, merged time.Time, represent *contract.TaskRepresentOriginals) (string, string, error) {
	type content struct {
		name, hash string
		size       int64
	}
	type originals struct {
		run   string
		files map[content]int
	}
	source, recovery := originals{files: map[content]int{}}, originals{files: map[content]int{}}
	seen := make(map[string]bool, len(ids))
	names := make(map[string]content, len(ids))
	unavailable := "A selected original is unavailable on this task. Refresh the artifact records and recover any missing required originals before offering a result."
	for _, id := range ids {
		a, err := q.db().ArtByID(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", mergeOriginalsRefusal(represent, unavailable)
		}
		if err != nil {
			return "", "", err
		}
		if a.ExecutionID == nil || a.State != "stored" || a.Role != "original" || a.DeletedAt != nil ||
			deref(a.ProjectID) != deref(t.ProjectID) || a.TaskID != nil && *a.TaskID != t.ID {
			return "", "", mergeOriginalsRefusal(represent, unavailable)
		}
		run, err := mergeOriginalsExecution(q, t, *a.ExecutionID, represent)
		if err != nil {
			return "", "", err
		}
		if deref(run.SessionID) != deref(publisher.SessionID) || run.ID == publisher.ID && represent == nil {
			return "", "", mergeOriginalsRefusal(represent, "A selected original comes from outside the reviewed publisher's conversation. Check the source and recovery turns in that conversation.")
		}
		later := run.ID != publisher.ID && run.EndedAt.After(*publisher.StartedAt)
		name := a.Name
		if represent != nil {
			// Compare content only as a consistency check. The explicit source set and
			// the recovery set stay independent, with no file-to-file mapping.
			isSource := slices.Contains(represent.SourceArtifactIds, id)
			if seen[a.ID] || a.Scope != "prod" || !validDigest(a.ContentHash) || diagnosticFile(a.Name) ||
				later && (a.DerivedFromArtifactID != nil || a.PreviousArtifactID != nil) {
				return "", "", mergeOriginalsRefusal(represent, "A selected original has incompatible metadata or lineage, or was selected twice. Refresh its artifact record and check both sets.")
			}
			if isSource == later {
				return "", "", mergeOriginalsRefusal(represent, "An original is selected on the wrong side of the reviewed publication. Select the required source originals and all originals from the recovery turn.")
			}
			value := content{hash: a.ContentHash, size: a.Size}
			if prior, ok := names[a.Name]; ok && prior != value {
				return "", "", fail(409, "The selected originals contain conflicting contents under one name")
			}
			names[a.Name] = value
			seen[a.ID] = true
			name = ""
		}
		group := &source
		if later {
			if run.StartedAt.Before(*publisher.EndedAt) || run.StartedAt.Before(merged) {
				return "", "", mergeOriginalsRefusal(represent, "The recovery turn started before the publication completed or before the merge. Check the recovery turn against the retained merge time.")
			}
			group = &recovery
		}
		if group.run != "" && group.run != run.ID {
			return "", "", mergeOriginalsRefusal(represent, "One set contains originals from multiple turns. Check the artifact records for the source and recovery turns.")
		}
		copies, err := q.db().ArtCopyStates(q.ctx(), a.ID)
		if err != nil {
			return "", "", err
		}
		if !slices.ContainsFunc(copies, func(c db.ArtCopyStatesRow) bool { return c.State == "verified" }) {
			return "", "", mergeOriginalsRefusal(represent, "A selected original has no verified storage copy. Check its storage status before offering a result.")
		}
		group.run = run.ID
		key := content{name, a.ContentHash, a.Size}
		if represent != nil {
			group.files[key] = 1
		} else {
			group.files[key]++
		}
	}
	if source.run == "" || recovery.run == "" {
		return "", "", mergeOriginalsRefusal(represent, "The selection does not identify both a source turn and a recovery turn. Refresh the selected artifact records.")
	}
	if !maps.Equal(source.files, recovery.files) {
		return "", "", mergeOriginalsRefusal(represent, "The retained digest or size differs between the source and recovery originals. Check that both complete sets contain the same bytes.")
	}
	return source.run, recovery.run, nil
}
