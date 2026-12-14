package main

import (
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// External live-check proof (docs/contracts/task-lifecycle.md, External live-check proof).
// The stored row is raw evidence. liveCheckAttestationCounts is the only place that decides
// whether it counts; every consumer goes through externalLiveChecks.

type liveCheckSubject struct {
	installedAt time.Time
	key         string
	registered  bool
	now         time.Time
}

func liveCheckAttestationCounts(a db.TaskLiveCheckAttestation, s liveCheckSubject) bool {
	return a.Outcome == "affirmative" && a.Complete && !s.registered &&
		a.CheckedAt != nil && !a.CheckedAt.After(s.now) && !a.CheckedAt.Before(s.installedAt) &&
		s.key != "" && a.VerificationKey == s.key
}

func liveCheckSubjectFor(t db.Task, requirement string, pr deliveryMergedPR) (liveCheckSubject, bool) {
	installed, err := time.Parse(time.RFC3339Nano, pr.DeliveredAt)
	if err != nil || requirement == "" {
		return liveCheckSubject{}, false
	}
	return liveCheckSubject{installedAt: installed, key: taskDeliveryCheckKey(t, requirement, pr),
		registered: registeredLiveCheck(t) != nil, now: time.Now()}, true
}

// externalLiveChecks returns the counted attestations of the task's current delivery, earliest check first.
func externalLiveChecks(q *Request, t db.Task, requirement string, pr deliveryMergedPR) ([]db.TaskLiveCheckAttestation, error) {
	s, ok := liveCheckSubjectFor(t, requirement, pr)
	if !ok {
		return nil, nil
	}
	rows, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	var out []db.TaskLiveCheckAttestation
	for _, a := range rows {
		if liveCheckAttestationCounts(a, s) {
			out = append(out, a)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].CheckedAt.Before(*out[j-1].CheckedAt); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// earliestExternalLiveCheck is the verified-at time supplied by attestations.
func earliestExternalLiveCheck(q *Request, t db.Task, requirement string, pr deliveryMergedPR) (*time.Time, error) {
	counted, err := externalLiveChecks(q, t, requirement, pr)
	if err != nil || len(counted) == 0 {
		return nil, err
	}
	return counted[0].CheckedAt, nil
}

func taskLiveCheckAttestationFacts(q *Request, t db.Task) ([]contract.TaskLiveCheckAttestation, error) {
	rows, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	var s liveCheckSubject
	var have bool
	if requirement, reqErr := taskLiveCheck(t); reqErr == nil {
		if proof, perr := q.db().TaskDeliveryProof(q.ctx(), t.ID); perr == nil {
			if pr, rerr := scopedRetainedDelivery(q, proof); rerr == nil && taskDeliveryInstalled(pr) {
				s, have = liveCheckSubjectFor(t, requirement, pr)
			}
		}
	}
	out := make([]contract.TaskLiveCheckAttestation, 0, len(rows))
	for _, a := range rows {
		f := contract.TaskLiveCheckAttestation{Id: a.ID, RecordedBy: a.RecordedBy, RecordedAt: a.RecordedAt.Format(time.RFC3339Nano),
			Observed: a.Observed, InstalledVersion: a.InstalledVersion, Outcome: a.Outcome, Complete: a.Complete,
			Counted: have && liveCheckAttestationCounts(a, s)}
		if a.CheckedAt != nil {
			f.CheckedAt = strPtr(a.CheckedAt.Format(time.RFC3339Nano))
		}
		out = append(out, f)
	}
	return out, nil
}

func init() {
	op("task_live_check_attach", func(q *Request, r *contract.TaskLiveCheckAttachRequest) (contract.TaskDetail, error) {
		var none contract.TaskDetail
		if !idOK(r.TaskId) || strings.TrimSpace(r.Observed) == "" || strings.TrimSpace(r.InstalledVersion) == "" || strings.TrimSpace(r.Key) == "" {
			return none, fail(400, "Expected taskId, observed, installedVersion and key")
		}
		if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
			return none, err
		}
		t, err := taskLoad(q, r.TaskId)
		if err != nil {
			return none, err
		}
		if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
			return none, fail(403, "This actor cannot attach a live check")
		}
		proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
		if err != nil {
			return none, fail(409, "The task has no installed delivery")
		}
		pr, err := scopedRetainedDelivery(q, proof)
		if err != nil || !taskDeliveryInstalled(pr) {
			return none, fail(409, "The task has no installed delivery")
		}
		row := db.TaskLiveCheckAttestationInsertParams{
			ID: newID(), TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: strings.TrimSpace(r.Key), Outcome: string(r.Outcome),
			Complete: r.Complete, Observed: strings.TrimSpace(r.Observed), InstalledVersion: strings.TrimSpace(r.InstalledVersion),
			RecordedBy: actor(q, "operator"),
		}
		// An invalid or future instant is kept as NULL: recorded, never counted.
		if at, perr := time.Parse(time.RFC3339Nano, r.CheckedAt); perr == nil && !at.After(time.Now()) {
			row.CheckedAt = &at
		}
		if err := q.db().TaskLiveCheckAttestationInsert(q.ctx(), row); err != nil {
			return none, err
		}
		if err := audit(q, "task:"+t.ID, "live_check_attached", nil, row, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return none, err
		}
		if err := wakeTask(q, t.ID); err != nil {
			return none, err
		}
		return taskDetail(q, t.ID)
	})
}
