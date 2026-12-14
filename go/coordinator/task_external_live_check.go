package main

import (
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func init() {
	op("task_attach_live_check", taskAttachLiveCheckOp)
}

// taskAttachLiveCheckOp records a live check done outside Fleet. It counts as
// the live-check proof only when it is affirmative and names the delivered release tag or a merge commit prefix (7+ characters).
func taskAttachLiveCheckOp(q *Request, r *contract.TaskAttachLiveCheckRequest) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	if !idOK(r.TaskId) {
		return none, fail(400, "Expected taskId")
	}
	by, observed, version := strings.TrimSpace(deref(r.CheckedBy)), strings.TrimSpace(deref(r.Observed)), strings.TrimSpace(deref(r.InstalledVersion))
	if len(observed) > 4000 || len(by) > 200 || len(version) > 200 {
		return none, fail(400, "checkedBy, observed or installedVersion is too long")
	}
	// An incomplete observation is retained as evidence and verifies nothing.
	checkedAt, timeErr := time.Parse(time.RFC3339, deref(r.CheckedAt))
	complete := by != "" && observed != "" && version != "" && timeErr == nil && !checkedAt.After(time.Now().Add(time.Minute))
	if timeErr != nil || checkedAt.After(time.Now().Add(time.Minute)) {
		checkedAt = time.Time{} // Kept as unknown: it never stands in for the check time.
	}
	affirmative := r.Affirmative != nil && *r.Affirmative
	if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
		return none, err
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return none, err
	}
	if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) || !mayWriteProject(q.person) {
		return none, fail(403, "Attaching a live check needs write access to the project")
	}
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" {
		return none, fail(409, "The task has no required live check")
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, fail(409, "The task has no installed delivery")
	}
	if err != nil {
		return none, err
	}
	pr, err := retainedDelivery(proof)
	if err != nil || !taskDeliveryInstalled(pr) || deref(proof.ProjectID) != deref(t.ProjectID) {
		return none, fail(409, "The task has no installed delivery")
	}
	key := taskDeliveryCheckKey(t, requirement, pr)
	deliveredAt, deliveredErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	// Only an eligible observation counts: current retained key, no registered check, after installation.
	eligible := proof.VerificationKey == key && registeredLiveCheck(t) == nil && deliveredErr == nil && !checkedAt.Before(deliveredAt) &&
		deliveryRepositoryAllowed(deliveryPolicyForProject(q, deref(t.ProjectID)), pr)
	matches := eligible && complete && affirmative && (version == key || version == pr.Release || len(version) >= 7 && strings.HasPrefix(pr.MergeSHA, version))
	id := newID()
	if err := q.db().TaskExternalLiveCheckInsert(q.ctx(), db.TaskExternalLiveCheckInsertParams{
		ID: id, TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: key,
		Matches: matches, Affirmative: affirmative, CheckedBy: by, CheckedAt: timePtr(checkedAt),
		Observed: observed, InstalledVersion: version, RecordedBy: actor(q, "operator"),
	}); err != nil {
		return none, err
	}
	if err := audit(q, "task:"+t.ID, "external_live_check", nil, id, auditExtra{ProjectID: t.ProjectID,
		Note: "checked by " + by + " at " + formatCheckedAt(checkedAt) + " on " + version + ": " + observed}); err != nil {
		return none, err
	}
	if matches {
		// Proof observed after the latest matching gap clears that gap.
		gaps, err := q.db().TaskOutcomeGaps(q.ctx(), db.TaskOutcomeGapsParams{
			TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: key, InstalledAt: pgtype.Timestamptz{Time: deliveredAt, Valid: true},
		})
		if err != nil {
			return none, err
		}
		if !slices.ContainsFunc(gaps, func(g db.TaskOutcomeGapsRow) bool { return g.ObservedAt.Time.After(checkedAt) }) {
			if err := problemClose(q, deliveryGapCause(t.ID)); err != nil {
				return none, err
			}
		}
		if err := wakeTask(q, t.ID); err != nil {
			return none, err
		}
	}
	return taskDetail(q, t.ID)
}

func externalLiveChecks(q *Request, t db.Task) ([]contract.TaskExternalLiveCheck, error) {
	rows, err := q.db().TaskExternalLiveChecks(q.ctx(), t.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	// Counted means the acceptance gate counts it: current key, observed after installation.
	var key string
	var installed time.Time
	if requirement, err := taskLiveCheck(t); err == nil && requirement != "" && registeredLiveCheck(t) == nil {
		if proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID); err == nil {
			if pr, err := retainedDelivery(proof); err == nil && taskDeliveryInstalled(pr) {
				key = taskDeliveryCheckKey(t, requirement, pr)
				installed, _ = time.Parse(time.RFC3339, pr.DeliveredAt)
			}
		}
	}
	var out []contract.TaskExternalLiveCheck
	for _, x := range rows {
		out = append(out, contract.TaskExternalLiveCheck{
			Id: x.ID, CheckedBy: x.CheckedBy, CheckedAt: formatCheckedAt(derefTime(x.CheckedAt)), Observed: x.Observed,
			InstalledVersion: x.InstalledVersion, Affirmative: x.Affirmative,
			Counted:    x.Matches && key != "" && x.VerificationKey == key && x.CheckedAt != nil && !x.CheckedAt.Before(installed),
			RecordedBy: x.RecordedBy, RecordedAt: x.RecordedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

func formatCheckedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func derefTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
