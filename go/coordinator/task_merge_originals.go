package main

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// mergeOriginalsResult reconciles explicitly selected originals under their
// producing runs, with the reviewed publisher as the result execution.
func mergeOriginalsResult(q *Request, t db.Task, ids []string, pending bool, expected *deliveryMergedPR) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	var refused error = errRetainedResultReconciliation
	if pending || t.HeldBy != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused ||
		needsDesignSelection(t) || minorUITask(t) || len(ids) < 2 || t.ProjectID == nil {
		return none, nil
	}
	if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
		return none, cmp.Or(err, refused)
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
		return none, refused
	}
	host, number := urlHost(pr.URL), fmt.Sprint(pr.Number)
	publication, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: *t.ProjectID, TaskID: t.ID, Host: host, Repo: pr.Repo, Number: number, Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, refused
	}
	if err != nil {
		return none, err
	}
	publisher, err := mergeOriginalsExecution(q, t, publication.ExecutionID)
	if err != nil {
		return none, err
	}
	review, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: *t.ProjectID, TaskID: t.ID, Host: host, Repo: pr.Repo, Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: deref(publisher.SessionID),
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !review {
		return none, refused
	}
	if err != nil {
		return none, err
	}

	merged, _ := time.Parse(time.RFC3339, pr.MergedAt) // validated by taskDeliveryEndsAtMerge
	source, recovery, err := mergeOriginalProducers(q, t, ids, publisher, merged)
	if err != nil {
		return none, err
	}
	for _, id := range []string{source, publisher.ID, recovery} {
		rejected, err := deliveryRejectedEarlier(q, t.ID, id, *pr)
		if err != nil || rejected {
			return none, cmp.Or(err, refused)
		}
	}
	if err := guardOwedResult(q, t.ID); err != nil {
		return none, err
	}
	earlierRequired, err := q.db().TaskHasEarlierRequiredOriginal(q.ctx(), db.TaskHasEarlierRequiredOriginalParams{TaskID: &t.ID, ExecutionID: source})
	if err != nil || earlierRequired {
		return none, cmp.Or(err, refused)
	}
	latest, err := acceptanceExecution(q, t.ID, false, nil)
	if err != nil {
		return none, err
	}
	origin, err := mergeOriginalsExecution(q, t, source)
	if err != nil {
		return none, err
	}
	continued, err := q.db().TaskSessionContinuesPublisher(q.ctx(), db.TaskSessionContinuesPublisherParams{
		PublisherID: source, LatestID: latest.ID, PublishedAt: tsOf(origin.StartedAt),
		Repo: pr.Repo, Host: host, Number: number, Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if err != nil || !continued.Continued || !slices.Contains(continued.InterveningIds, publisher.ID) {
		return none, cmp.Or(err, refused)
	}

	selected := taskAcceptanceResult{id: publisher.ID, delivery: pr, requireHuman: true, remainderThrough: latest.ID}
	for _, id := range append(append([]string{source}, continued.InterveningIds...), latest.ID) {
		run, err := mergeOriginalsExecution(q, t, id)
		if err != nil {
			return none, err
		}
		if run.SessionID == nil || deref(run.SessionID) != deref(publisher.SessionID) {
			return none, refused
		}
		upload, err := q.db().ReservationDeliveryOriginalUpload(q.ctx(), db.ReservationDeliveryOriginalUploadParams{
			ExecutionID: &id, ProjectID: t.ProjectID, TaskID: t.ID,
		})
		if err != nil || upload.Pending || upload.StalledArtifactID != "" {
			return none, cmp.Or(err, refused)
		}
		required, err := installedContinuationOriginals(q, t, id)
		if err != nil {
			return none, err
		}
		if id != source && id != recovery && len(required) != 0 {
			return none, refused
		}
		if id == source || id == recovery {
			result, err := acceptanceExecutionResult(q, t, run, false, "")
			if err != nil {
				return none, err
			}
			selected.required = append(selected.required, result.required...)
		}
	}
	selected.artifacts = selected.required
	if len(ids) != len(selected.required) || !selected.matches(ids) {
		return none, refused
	}
	return checkDeliveredArtifactRefusals(q, t, selected)
}

func mergeOriginalsExecution(q *Request, t db.Task, id string) (db.TaskAcceptanceExecutionRow, error) {
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &id})
	if errors.Is(err, pgx.ErrNoRows) {
		return run, errRetainedResultReconciliation
	}
	if err != nil {
		return run, err
	}
	if run.Kind != db.ExecutionKindAgentRun || run.State != db.ExecutionStateSucceeded || run.Observation != db.ObservationConfirmed ||
		(run.Outcome != "" && run.Outcome != "succeeded") || run.SessionID == nil || run.StartedAt == nil ||
		run.EndedAt == nil || run.EndedAt.Before(*run.StartedAt) || deref(run.ProjectID) != deref(t.ProjectID) || designStageExecution(run) {
		return run, errRetainedResultReconciliation
	}
	return run, nil
}

func mergeOriginalProducers(q *Request, t db.Task, ids []string, publisher db.TaskAcceptanceExecutionRow, merged time.Time) (string, string, error) {
	type content struct {
		name, hash string
		size       int64
	}
	type originals struct {
		run   string
		files map[content]int
	}
	source, recovery := originals{files: map[content]int{}}, originals{files: map[content]int{}}
	for _, id := range ids {
		a, err := q.db().ArtByID(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", errRetainedResultReconciliation
		}
		if err != nil {
			return "", "", err
		}
		if a.ExecutionID == nil || a.State != "stored" || a.Role != "original" || a.DeletedAt != nil ||
			deref(a.ProjectID) != deref(t.ProjectID) || a.TaskID != nil && *a.TaskID != t.ID {
			return "", "", errRetainedResultReconciliation
		}
		run, err := mergeOriginalsExecution(q, t, *a.ExecutionID)
		if err != nil {
			return "", "", err
		}
		if deref(run.SessionID) != deref(publisher.SessionID) || run.ID == publisher.ID {
			return "", "", errRetainedResultReconciliation
		}
		group := &source
		if run.EndedAt.After(*publisher.StartedAt) {
			if run.StartedAt.Before(*publisher.EndedAt) || run.StartedAt.Before(merged) {
				return "", "", errRetainedResultReconciliation
			}
			group = &recovery
		}
		if group.run != "" && group.run != run.ID {
			return "", "", errRetainedResultReconciliation
		}
		copies, err := q.db().ArtCopyStates(q.ctx(), a.ID)
		if err != nil {
			return "", "", err
		}
		if !slices.ContainsFunc(copies, func(c db.ArtCopyStatesRow) bool { return c.State == "verified" }) {
			return "", "", errRetainedResultReconciliation
		}
		group.run = run.ID
		group.files[content{a.Name, a.ContentHash, a.Size}]++
	}
	if source.run == "" || recovery.run == "" || !maps.Equal(source.files, recovery.files) {
		return "", "", errRetainedResultReconciliation
	}
	return source.run, recovery.run, nil
}
