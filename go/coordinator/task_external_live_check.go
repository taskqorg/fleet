package main

import (
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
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
	by, observed, version := strings.TrimSpace(r.CheckedBy), strings.TrimSpace(r.Observed), strings.TrimSpace(r.InstalledVersion)
	checkedAt, err := time.Parse(time.RFC3339, r.CheckedAt)
	if by == "" || observed == "" || version == "" || err != nil || len(observed) > 4000 || len(by) > 200 || len(version) > 200 {
		return none, fail(400, "Expected checkedBy, checkedAt (RFC 3339), observed and installedVersion")
	}
	if checkedAt.After(time.Now().Add(time.Minute)) {
		return none, fail(400, "checkedAt is in the future")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
		return none, err
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return none, err
	}
	if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) || !mayEditProject(q) {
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
	matches := r.Affirmative && (version == pr.Release && version != "" || len(version) >= 7 && strings.HasPrefix(pr.MergeSHA, version))
	id := newID()
	if err := q.db().TaskExternalLiveCheckInsert(q.ctx(), db.TaskExternalLiveCheckInsertParams{
		ID: id, TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: taskDeliveryCheckKey(t, requirement, pr),
		Matches: matches, Affirmative: r.Affirmative, CheckedBy: by, CheckedAt: checkedAt,
		Observed: observed, InstalledVersion: version, RecordedBy: actor(q, "operator"),
	}); err != nil {
		return none, err
	}
	if err := audit(q, "task:"+t.ID, "external_live_check", nil, id, auditExtra{ProjectID: t.ProjectID,
		Note: "checked by " + by + " at " + r.CheckedAt + " on " + version + ": " + observed}); err != nil {
		return none, err
	}
	if matches {
		if err := wakeTask(q, t.ID); err != nil {
			return none, err
		}
	}
	return taskDetail(q, t.ID)
}

func externalLiveChecks(q *Request, t db.Task) ([]contract.TaskExternalLiveCheck, error) {
	rows, err := q.db().TaskExternalLiveChecks(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	var out []contract.TaskExternalLiveCheck
	for _, x := range rows {
		out = append(out, contract.TaskExternalLiveCheck{
			Id: x.ID, CheckedBy: x.CheckedBy, CheckedAt: x.CheckedAt.UTC().Format(time.RFC3339), Observed: x.Observed,
			InstalledVersion: x.InstalledVersion, Affirmative: x.Affirmative, Counted: x.Matches,
			RecordedBy: x.RecordedBy, RecordedAt: x.RecordedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}
