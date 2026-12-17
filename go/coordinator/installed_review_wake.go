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
	covered, err := installedReviewWakeEvidence(q, m)
	if err != nil { // a proof or review that cannot be read is uncertain: keep the wake, never abort the pass
		return false, nil
	}
	return covered, nil
}

func installedReviewWakeEvidence(q *Request, m agentQueued) (bool, error) {
	if m.State != "queued" || m.Source != "wake" || m.SentBy != "Fleet" || m.TaskID == "" || m.ProjectID == "" ||
		!strings.HasPrefix(m.Error, taskRunBudgetReached) {
		return false, nil
	}
	id, ok := strings.CutPrefix(m.RequestID, reviewResultWake) // a stored review result's own wake id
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
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil || s == nil {
		return false, err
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
