package main

import (
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
	"strings"
)

func liveReviewConvergencePR(q *Request, taskID, projectID string) (db.TaskLatestPublishedPRRow, bool, error) {
	pr, err := taskLatestPublishedPRForEligibility(q, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.TaskLatestPublishedPRRow{}, false, nil
	}
	if err != nil {
		return db.TaskLatestPublishedPRRow{}, false, err
	}
	if pr.Number <= 0 {
		return db.TaskLatestPublishedPRRow{}, false, nil
	}
	pr, closed, err := observedReviewConvergencePR(q, projectID, pr)
	return pr, !closed, err
}

func observedReviewConvergencePR(q *Request, projectID string, pr db.TaskLatestPublishedPRRow) (db.TaskLatestPublishedPRRow, bool, error) {
	defer q.questionListTiming.start(questionListPublicationObservation)()
	var observed db.TaskReviewChangeStateRow
	var err error
	if row, berr, ok := q.waitingBatch.taskReviewChangeState(waitingReviewChangeKey{
		ProjectID: projectID, Provider: pr.Provider, ForgeHost: pr.Host, Repo: pr.Repo, Number: pr.Number, Branch: pr.Branch,
	}); ok {
		observed, err = row, berr
	} else {
		observed, err = q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{
			ProjectID: projectID, Provider: pr.Provider, ForgeHost: pr.Host, Repo: pr.Repo, Number: pr.Number, Branch: pr.Branch,
		})
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return pr, false, err
	}
	pr.State = firstString(observed.State, pr.State)
	pr.HeadSha = firstString(observed.Head, pr.HeadSha)
	observedAt := observed.ObservedAt.Time
	if observedAt.IsZero() {
		observedAt = pr.PublishedAt
	}
	// Retained publishing and retirement receipts share an observation clock with live reads.
	pubMu.Lock()
	rec := pubRecords[publishingRecordKey(projectID, contract.PublishingRecord{
		Provider: contract.PublishingProvider(pr.Provider), Host: pr.Host, Repo: pr.Repo, Number: pr.Number,
	})]
	pubMu.Unlock()
	if deref(rec.Branch) == pr.Branch && rec.observedAt.After(observedAt) {
		pr.HeadSha = firstString(deref(rec.HeadSha), pr.HeadSha)
		pr.State = firstString(deref(rec.State), pr.State)
		observedAt = rec.observedAt
	}
	deliveryMu.Lock()
	for _, dr := range deliveryLast.repos {
		for _, it := range dr.items {
			if it.ProjectId != projectID || !strings.EqualFold(it.Repo, pr.Repo) || it.Number != pr.Number ||
				deref(it.Provider) != pr.Provider || !strings.EqualFold(deref(it.Host), pr.Host) || deref(it.Branch) != pr.Branch {
				continue
			}
			at := dr.ci.ReadAt
			if it.Stage != contract.DeliveryStageMerged {
				at = dr.ci.OpenListStartedAt
			}
			if at.After(observedAt) && deref(it.HeadSha) != "" {
				switch {
				case it.Stage == contract.DeliveryStageMerged:
					pr.HeadSha, pr.State, observedAt = *it.HeadSha, "MERGED", at
				case openRecoveryDeliveryStage(it.Stage):
					pr.HeadSha, pr.State, observedAt = *it.HeadSha, "OPEN", at
				}
			}
			break
		}
	}
	deliveryMu.Unlock()
	closed := strings.EqualFold(pr.State, "CLOSED") || strings.EqualFold(pr.State, "MERGED")
	return pr, closed, nil
}
