package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// acceptedReviewDelivery proves the same managed revision was both reviewed and accepted
// after this confirmed pre-start failure. Ambiguous or historical unbound reviews stay open.
func acceptedReviewDelivery(q *Request, project, run string) (db.ReviewAcceptedDeliveryRow, deliveryMergedPR, bool, error) {
	var pr deliveryMergedPR
	var none db.ReviewAcceptedDeliveryRow
	row, err := q.db().ReviewAcceptedDelivery(q.ctx(), db.ReviewAcceptedDeliveryParams{ProjectID: project, ExecutionID: run})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, pr, false, nil
	}
	if err != nil {
		return none, pr, false, err
	}
	if err := json.Unmarshal(row.Delivery, &pr); err != nil {
		return none, pr, false, nil
	}
	// The accepted-delivery audit omits the in-memory Delivered flag.
	pr.Delivered = true
	if !taskDeliveryInstalled(pr) || !pr.ReleaseCovered || len(pr.InstalledOn) == 0 ||
		pr.Number <= 0 || !validForgeRepoSlug(pr.Repo) ||
		pr.URL != fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repo, pr.Number) {
		return none, pr, false, nil
	}
	writer, err := getExecution(q, row.WriterID)
	if errors.Is(err, errNotFound) {
		return none, pr, false, nil
	}
	if err != nil {
		return none, pr, false, err
	}
	var snapshot projectSnapshot
	if !jsonGiven(writer.ProjectSnapshot) || json.Unmarshal(writer.ProjectSnapshot, &snapshot) != nil || !jsonIsObject(snapshot.Settings) {
		return none, pr, false, nil
	}
	_, prefix, err := forgeProjectSettings(q, writer, project)
	return row, pr, err == nil && publicationExecutionBranch(prefix, writer) == pr.Branch, err
}

func reconcileAcceptedReviewResult(q *Request, project, run, problemID string) (bool, error) {
	if project == "" || run == "" {
		return false, nil
	}
	row, pr, matched, err := acceptedReviewDelivery(q, project, run)
	if err != nil || !matched {
		return false, err
	}
	ids, err := q.db().ReviewResultProblemsForExecution(q.ctx(), db.ReviewResultProblemsForExecutionParams{
		ProjectID: project, TaskID: row.TaskID, ExecutionID: run, ProblemID: optStr(problemID),
	})
	if err != nil {
		return false, err
	}
	note := fmt.Sprintf("%s accepted %s at %s with an independent review", firstString(deref(row.TaskCode), row.TaskID), pr.URL, pr.HeadSHA)
	for _, id := range ids {
		if err := problemsCloseIDsWithNote(q, []string{id}, "cleared", note); err != nil {
			return false, err
		}
		if err := audit(q, "problem:"+id, "close", "open", "cleared", auditExtra{ProjectID: &project, Reason: note}); err != nil {
			return false, err
		}
	}
	return problemID == "" || len(ids) != 0, nil
}

// The result queue uses the same evidence before waking the requester or raising a Problem.
func settleAcceptedReviewResult(q *Request, s *agentSession, e *agentExecution) (bool, error) {
	if (e.State != "failed" && e.State != "cancelled") || jsonGiven(e.StartedAt) {
		return false, nil
	}
	resolved, err := reconcileAcceptedReviewResult(q, s.ProjectID, e.ID, "")
	if err != nil || !resolved {
		return false, err
	}
	return true, q.db().ReviewResultDelivered(q.ctx(), e.ID)
}

func reconcileAcceptedReviewProblems(ctx context.Context, a *App, limit int) error {
	return runPassItems(ctx, a, "accepted-review-problems", &a.acceptedReviewCursor, limit, nil,
		func(q *Request, page *passCursor) ([]db.ReviewAcceptedDeliveryProblemsRow, error) {
			if page.after == 0 {
				through, err := q.db().ProblemSweepEnd(q.ctx())
				if err != nil {
					return nil, err
				}
				page.through = through
			}
			return q.db().ReviewAcceptedDeliveryProblems(q.ctx(), db.ReviewAcceptedDeliveryProblemsParams{
				AfterSeq: page.after, ThroughSeq: page.through, Lim: int32(limit),
			})
		},
		func(row db.ReviewAcceptedDeliveryProblemsRow) (int64, string) { return row.Seq, row.ID },
		func(q *Request, row db.ReviewAcceptedDeliveryProblemsRow) error {
			_, err := reconcileAcceptedReviewResult(q, deref(row.ProjectID), row.ExecutionID, row.ID)
			return err
		})
}

func reconcileAcceptedReviewEscalation(q *Request, p db.Problem) (bool, error) {
	if p.Source != reviewResultQueue || p.State != "open" {
		return false, nil
	}
	run := jsonPathString(p.Data, "executionId")
	if run == "" || (p.Cause != reviewResultCause(run) && p.Cause != reviewRequesterCause(run)) {
		return false, nil
	}
	return reconcileAcceptedReviewResult(q, deref(p.ProjectID), run, p.ID)
}
