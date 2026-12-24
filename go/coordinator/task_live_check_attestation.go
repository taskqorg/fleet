package main

import (
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// External live-check proof (docs/contracts/task-lifecycle.md, External live-check proof).
// The stored row is raw evidence. liveCheckAttestationCounts is the single eligibility predicate;
// every consumer reads through externalLiveChecks or taskLiveCheckAttestationFacts.

type liveCheckSubject struct {
	installedAt time.Time
	now         time.Time
}

func liveCheckAttestationCounts(a db.TaskLiveCheckAttestation, s liveCheckSubject) bool {
	return a.Outcome == "affirmative" && a.Complete &&
		strings.TrimSpace(a.RecordedBy) != "" &&
		strings.TrimSpace(a.Observed) != "" &&
		strings.TrimSpace(a.InstalledVersion) != "" &&
		a.CheckedAt != nil && !a.CheckedAt.After(s.now) &&
		!s.installedAt.IsZero() && !a.CheckedAt.Before(s.installedAt)
}

func liveCheckSubjectFor(q *Request, t db.Task) (liveCheckSubject, bool, error) {
	retained, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return liveCheckSubject{}, false, nil
	}
	if err != nil {
		return liveCheckSubject{}, false, err
	}
	state, _, installed, err := taskOutcomeInstallation(q, t, retained)
	if err != nil || state != "installed" {
		return liveCheckSubject{}, false, err
	}
	return liveCheckSubject{installedAt: installed, now: time.Now()}, true, nil
}

// externalLiveChecks returns eligible attestations for the task's currently selected installed delivery, earliest check first.
func externalLiveChecks(q *Request, t db.Task) ([]db.TaskLiveCheckAttestation, error) {
	// Most tasks have no attestation: the subject, which reads the delivery and the project, is only for those that do.
	rows, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	s, ok, err := liveCheckSubjectFor(q, t)
	if err != nil || !ok {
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

func taskLiveCheckAttestationFacts(q *Request, t db.Task) ([]contract.TaskLiveCheckAttestation, error) {
	rows, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	s, have, err := liveCheckSubjectFor(q, t)
	if err != nil {
		return nil, err
	}
	out := make([]contract.TaskLiveCheckAttestation, 0, len(rows))
	for _, a := range rows {
		f := contract.TaskLiveCheckAttestation{
			Id: a.ID, RecordedBy: a.RecordedBy, RecordedAt: a.RecordedAt.Format(time.RFC3339Nano),
			Observed: a.Observed, InstalledVersion: a.InstalledVersion, Outcome: a.Outcome, Complete: a.Complete,
			Counted: have && liveCheckAttestationCounts(a, s),
		}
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
		if !idOK(r.TaskId) || strings.TrimSpace(r.Observed) == "" || strings.TrimSpace(r.InstalledVersion) == "" {
			return none, fail(400, "Expected taskId, observed and installedVersion")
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
		if errors.Is(err, pgx.ErrNoRows) {
			return none, fail(409, "The task has no installed delivery")
		}
		if err != nil {
			return none, err
		}
		pr, err := scopedRetainedDelivery(q, proof)
		if err != nil || !taskDeliveryInstalled(pr) {
			return none, fail(409, "The task has no installed delivery")
		}
		row := db.TaskLiveCheckAttestationInsertParams{
			ID:               newID(),
			TaskID:           t.ID,
			ProjectID:        t.ProjectID,
			Outcome:          string(r.Outcome),
			Complete:         r.Complete,
			Observed:         strings.TrimSpace(r.Observed),
			InstalledVersion: strings.TrimSpace(r.InstalledVersion),
			RecordedBy:       actor(q, "operator"),
		}
		// Unparseable checkedAt is kept as NULL: stored as raw evidence, never counted.
		if at, perr := time.Parse(time.RFC3339Nano, strings.TrimSpace(r.CheckedAt)); perr == nil {
			row.CheckedAt = &at
		}
		if err := q.db().TaskLiveCheckAttestationInsert(q.ctx(), row); err != nil {
			return none, err
		}
		s, have, err := liveCheckSubjectFor(q, t)
		if err != nil {
			return none, err
		}
		counted := have && liveCheckAttestationCounts(db.TaskLiveCheckAttestation{
			ID: row.ID, TaskID: row.TaskID, ProjectID: row.ProjectID, Outcome: row.Outcome,
			Complete: row.Complete, Observed: row.Observed, InstalledVersion: row.InstalledVersion,
			CheckedAt: row.CheckedAt, RecordedBy: row.RecordedBy,
		}, s)
		summary := struct {
			Outcome          string     `json:"outcome"`
			Complete         bool       `json:"complete"`
			Observed         string     `json:"observed"`
			InstalledVersion string     `json:"installedVersion"`
			CheckedAt        *time.Time `json:"checkedAt"`
			RecordedBy       string     `json:"recordedBy"`
			Counted          bool       `json:"counted"`
		}{
			Outcome:          row.Outcome,
			Complete:         row.Complete,
			Observed:         truncateRunes(row.Observed, 500),
			InstalledVersion: truncateRunes(row.InstalledVersion, 120),
			CheckedAt:        row.CheckedAt,
			RecordedBy:       truncateRunes(row.RecordedBy, 120),
			Counted:          counted,
		}
		if len(r.RequirementIds) > 0 {
			if err := settleAttestedRequirements(q, t, r, row.ID, counted); err != nil {
				return none, err
			}
		}
		if err := audit(q, "task:"+t.ID, "live_check_attached", nil, summary, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return none, err
		}
		if err := wakeTask(q, t.ID); err != nil {
			return none, err
		}
		return taskDetail(q, t.ID)
	})
}

// truncateRunes keeps the History summary inside the activity payload limit; the stored row keeps the full text.
func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// settleAttestedRequirements: an affirmative, complete, counted check settles the rows it names and no other; any other
// observation is retained by the attestation alone.
func settleAttestedRequirements(q *Request, t db.Task, r *contract.TaskLiveCheckAttachRequest, attestationID string, counted bool) error {
	if !counted || r.Outcome != "affirmative" || !r.Complete {
		return nil
	}
	if err := recordTaskRequirements(q, t.ID); err != nil { // a task created before requirement rows gets them now
		return err
	}
	t, err := taskLoad(q, t.ID)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, row := range taskRequirementRowsOf(t) {
		known[row.Id] = true
	}
	ev := contract.TaskRequirementEvidence{Ref: "live check attestation " + attestationID + ": " + truncateRunes(strings.TrimSpace(r.Observed), 200), CheckedAt: r.CheckedAt}
	settle := map[string][]contract.TaskRequirementEvidence{}
	for _, id := range r.RequirementIds {
		if !known[id] { // an unknown or stale id never refuses the retained observation
			continue
		}
		settle[id] = []contract.TaskRequirementEvidence{ev}
	}
	_, err = reconcileTaskRequirements(q, t, requirementClosure{Trigger: "settle", Settle: settle})
	return err
}
