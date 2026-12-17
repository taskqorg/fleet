package main

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

const installedReviewWakeNote = "reviewed head installed"

// installedReviewWake settles only the system notice for the passed review of
// this task's installed head. Only a wake the run budget already refused is looked up; every other wake keeps the
// normal path. Unknown or incomplete evidence keeps the wake.
func installedReviewWake(q *Request, m agentQueued) (bool, error) {
	// ordinary messages and wakes the budget never refused return before any database work
	if m.State != "queued" || m.Source != "wake" || m.SentBy != "Fleet" || m.TaskID == "" || m.ProjectID == "" ||
		!strings.HasPrefix(m.Error, taskRunBudgetReached) {
		return false, nil
	}
	var covered bool
	// A savepoint keeps a failed read (e.g. a statement timeout) from aborting the promotion transaction.
	err := withSavepoint(q, func(sub *Request) (err error) {
		covered, err = installedReviewWakeEvidence(sub, m)
		return err
	})
	if err != nil { // a proof or review that cannot be read is uncertain: keep the wake, never abort the pass
		return false, nil
	}
	return covered, nil
}

func installedReviewWakeEvidence(q *Request, m agentQueued) (bool, error) {
	id, ok := strings.CutPrefix(m.RequestID, reviewResultWake) // a stored review result's own wake id
	if !ok {                                                   // a late terminal receipt delivers the same report under its own prefix
		id, ok = strings.CutPrefix(m.RequestID, lateStartReceiptWake)
	}
	if !ok {
		id, ok = strings.CutPrefix(m.RequestID, "wake:")
	}
	if !ok || id == "" {
		return false, nil
	}
	work, err := q.db().ReviewResultGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !work.ArtifactStored || work.ArtifactID == nil || work.ReviewHead == nil || work.Verdict == nil || *work.Verdict != reviewPass {
		return false, nil
	}
	e, err := executionMaybe(q, id)
	if err != nil || e == nil {
		return false, err
	}
	if e.ProjectID != m.ProjectID || e.SessionID == "" || e.TaskID != "" && e.TaskID != m.TaskID { // an explicit binding to another task keeps the wake
		return false, nil
	}
	row, err := q.db().ExecutionByID(q.ctx(), id)
	if err != nil {
		return false, err
	}
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil || s == nil {
		return false, err
	}
	// a detached review bound to another task (execution or session binding) keeps the wake
	if bound := deref(row.ReviewTaskID); bound != "" && bound != m.TaskID || s.ReviewTaskID != "" && s.ReviewTaskID != m.TaskID {
		return false, nil
	}
	if s.CreatedBySessionID != m.SessionID {
		return false, nil
	}
	task, err := reviewResultTask(q, s, e.ProjectID, nil)
	if err != nil || task == nil || *task != m.TaskID {
		return false, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), m.TaskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if deref(proof.ProjectID) != m.ProjectID {
		return false, nil
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return false, err
	}
	return validCommitSHA(*work.ReviewHead) && taskDeliveryInstalled(pr) && strings.EqualFold(*work.ReviewHead, pr.HeadSHA), nil
}
