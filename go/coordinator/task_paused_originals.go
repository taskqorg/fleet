package main

import (
	"cmp"
	"errors"
	"slices"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type pausedOriginal struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type pausedResultSources struct {
	PublisherID      string           `json:"publisherExecutionId"`
	ConfirmedBy      string           `json:"confirmingExecutionId,omitempty"`
	ProducerID       string           `json:"originalProducerExecutionId,omitempty"`
	ReviewSourceID   string           `json:"reviewSourceExecutionId"`
	ReviewExecution  string           `json:"reviewExecutionId"`
	ReviewSequence   int64            `json:"reviewAuditSequence"`
	ReviewArtifactID string           `json:"reviewArtifactId"`
	ReviewSHA256     string           `json:"reviewArtifactSha256"`
	Originals        []pausedOriginal `json:"originals,omitempty"`
}

func pausedReviewSources(publisherID string, review db.TaskPausedIndependentReviewRow) *pausedResultSources {
	return &pausedResultSources{
		PublisherID: publisherID, ReviewSourceID: review.SourceExecutionID, ReviewExecution: deref(review.ReviewerExecutionID),
		ReviewSequence: review.Seq, ReviewArtifactID: review.ArtifactID, ReviewSHA256: review.ContentHash,
	}
}

// The explicit choice authorizes using these originals as work evidence. The
// independently reviewed publication proves the change, separate from the originals.
func reconcilePausedOriginals(q *Request, t db.Task, pr deliveryMergedPR, publication db.TaskLatestPublishedPRRow, publisher db.TaskAcceptanceExecutionRow,
	review db.TaskPausedIndependentReviewRow, ids []string,
) (taskAcceptanceResult, db.TaskAcceptanceExecutionRow, *pausedResultSources, error) {
	var none taskAcceptanceResult
	var producer db.TaskAcceptanceExecutionRow
	project := deref(t.ProjectID)
	if review.SourceExecutionID == publisher.ID || review.At.Before(publication.PublishedAt) {
		return none, producer, nil, fail(409, "No later confirming run owns the exact independent review")
	}
	confirmer, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &review.SourceExecutionID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (confirmer.Kind != db.ExecutionKindAgentRun || designStageExecution(confirmer) ||
		deref(confirmer.ProjectID) != project || deref(confirmer.SessionID) != review.SessionID ||
		confirmer.State != db.ExecutionStateSucceeded || confirmer.Observation != db.ObservationConfirmed || confirmer.Outcome != "succeeded" ||
		confirmer.StartedAt == nil || confirmer.EndedAt == nil || publisher.EndedAt == nil ||
		confirmer.StartedAt.Before(*publisher.EndedAt) || review.At.Before(*confirmer.StartedAt) || review.At.After(*confirmer.EndedAt)) {
		return none, producer, nil, fail(409, "The exact independent review source has no eligible successful work report")
	}
	if err != nil {
		return none, producer, nil, err
	}
	sources := pausedReviewSources(publisher.ID, review)
	sources.ConfirmedBy = confirmer.ID
	selected := map[string]bool{}
	for _, id := range ids {
		a, err := q.db().ArtByID(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (a.State != "stored" || a.DeletedAt != nil || a.Role != "original" ||
			deref(a.ProjectID) != project || deref(a.TaskID) != t.ID || a.ExecutionID == nil || !shaPattern.MatchString(a.ContentHash) ||
			selected[a.ID] || sources.ProducerID != "" && sources.ProducerID != *a.ExecutionID) {
			return none, producer, nil, fail(409, "The originals must come from one source execution of this task")
		}
		if err != nil {
			return none, producer, nil, err
		}
		stores, err := q.db().ArtReadableStores(q.ctx(), a.ID)
		if err != nil || len(stores) == 0 {
			return none, producer, nil, firstError(err, fail(409, "A selected original has no verified readable copy"))
		}
		selected[a.ID] = true
		sources.ProducerID = *a.ExecutionID
		sources.Originals = append(sources.Originals, pausedOriginal{ID: a.ID, SHA256: a.ContentHash, Size: a.Size})
	}
	producer, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &sources.ProducerID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (producer.Kind != db.ExecutionKindAgentRun ||
		deref(producer.ProjectID) != project || deref(producer.SessionID) != review.SessionID || producer.ID == publisher.ID ||
		publisher.StartedAt == nil || producer.EndedAt == nil || producer.EndedAt.After(*publisher.StartedAt)) {
		return none, producer, nil, fail(409, "The originals have no eligible earlier producer in this task conversation")
	}
	if err != nil {
		return none, producer, nil, err
	}
	result, err := acceptanceExecutionResult(q, t, producer, false, "")
	if err != nil {
		return none, producer, nil, err
	}
	if len(result.required) == 0 || !result.matches(ids) {
		return none, producer, nil, fail(409, "The earlier result needs all its required originals")
	}
	rules, err := q.db().ArtTaskArtifactRules(q.ctx(), t.ID)
	if err != nil {
		return none, producer, nil, err
	}
	patterns := jsonStrings(rules)
	other, err := q.db().TaskPausedOtherOriginalWork(q.ctx(), db.TaskPausedOtherOriginalWorkParams{
		TaskID: t.ID, ProjectID: project, ProducerID: producer.ID, CheckNames: len(patterns) > 0,
	})
	if err != nil {
		return none, producer, nil, err
	}
	if other.Owed || slices.ContainsFunc(patterns, func(pattern string) bool {
		return slices.ContainsFunc(other.Names, glob(pattern).MatchString)
	}) {
		return none, producer, nil, fail(409, "Other original evidence or an unresolved reservation needs reconciliation")
	}
	for _, id := range []string{producer.ID, publisher.ID, confirmer.ID} {
		if rejected, err := deliveryRejectedEarlier(q, t.ID, id, pr); err != nil || rejected {
			return none, producer, nil, firstError(err, fail(409, "The delivered result was previously rejected"))
		}
	}
	if err := guardInstalledOriginal(q, t, producer.ID, pr); err != nil {
		return none, producer, nil, err
	}
	slices.SortFunc(sources.Originals, func(a, b pausedOriginal) int { return cmp.Compare(a.ID, b.ID) })
	result.id, result.delivery = confirmer.ID, &pr
	result.artifacts, result.required = slices.Clone(ids), slices.Clone(ids)
	return result, producer, sources, nil
}

func bindPausedPublisherOriginals(q *Request, t db.Task, sources *pausedResultSources, ids []string) error {
	for _, id := range ids {
		a, err := q.db().ArtByID(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (a.State != "stored" || a.DeletedAt != nil || a.Role != "original" ||
			deref(a.ExecutionID) != sources.PublisherID || deref(a.ProjectID) != deref(t.ProjectID) ||
			a.TaskID != nil && *a.TaskID != t.ID || !shaPattern.MatchString(a.ContentHash)) {
			return fail(409, "A selected publisher original is no longer available")
		}
		if err != nil {
			return err
		}
		sources.ProducerID = sources.PublisherID
		sources.Originals = append(sources.Originals, pausedOriginal{ID: a.ID, SHA256: a.ContentHash, Size: a.Size})
	}
	slices.SortFunc(sources.Originals, func(a, b pausedOriginal) int { return cmp.Compare(a.ID, b.ID) })
	return nil
}
