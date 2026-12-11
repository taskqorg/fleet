package main

import (
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func taskOutcome(state db.TaskState, delivery string, accepted, verified, waitsForReader bool, gap string, active int64) contract.TaskOutcomeFacts {
	facts := contract.TaskOutcomeFacts{
		Delivery: delivery, Proof: "not_yet_proven", State: "moving", ActiveRuns: active,
		Paused: ptr(state == db.TaskStatePaused),
	}
	switch {
	case verified || accepted && gap == "":
		facts.Proof = "proven"
	case gap != "":
		facts.Proof = "cannot_be_proven"
		facts.ProofReason = &gap
	}
	switch {
	case accepted || delivery != "not_delivered":
		facts.State = "delivered"
	case state == db.TaskStateFailed || state == db.TaskStateCancelled:
		facts.State = "lost"
	case waitsForReader || state == db.TaskStatePaused:
		facts.State = "waiting_for_you"
	}
	return facts
}

func taskOutcomes(q *Request, ids []string) (map[string]contract.TaskOutcomeFacts, error) {
	out := make(map[string]contract.TaskOutcomeFacts, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	reader := ""
	if q.person != nil {
		reader = q.person.Email
	}
	rows, err := q.db().TaskOutcomeEvidence(q.ctx(), db.TaskOutcomeEvidenceParams{TaskIds: ids, Actor: reader})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		t := row.Task
		delivery := "not_delivered"
		verified := false
		gap := row.GapReason
		var active int64
		if t.State == db.TaskStatePaused {
			active, err = unscoped(q, func() (int64, error) {
				return q.db().TaskActiveLinkedExecutionCount(q.ctx(), &t.ID)
			})
			if err != nil {
				return nil, err
			}
		}
		if len(row.Proof) > 0 {
			pr, err := scopedRetainedDelivery(q, db.TaskDeliveryResult{
				TaskID: t.ID, ProjectID: t.ProjectID, Proof: row.Proof, VerificationKey: row.VerificationKey,
			})
			if err != nil {
				return nil, err
			}
			if _, err := time.Parse(time.RFC3339, pr.MergedAt); err == nil && validCommitSHA(pr.MergeSHA) {
				delivery = "merged"
			}
			if taskDeliveryInstalled(pr) {
				delivery = "installed"
			}
			if delivery == "installed" && (t.AcceptedAt == nil || gap != "") {
				if check, err := taskLiveCheck(t); err == nil {
					if check == "" && gap != "" && row.GapRequirement == historicalDeliveryCriterion {
						check = row.GapRequirement
					}
					if gap == "" || check != "" && taskDeliveryCheckKey(t, check, pr) == row.VerificationKey {
						verified, err = taskDeliveryVerified(q, t, check, pr)
						if err != nil {
							return nil, err
						}
					}
				}
			}
		}
		facts := taskOutcome(t.State, delivery, t.AcceptedAt != nil || t.State == db.TaskStateCompleted,
			verified, row.WaitsForReader, gap, active)
		if facts.State == "delivered" && facts.Proof == "not_yet_proven" {
			check, _ := taskLiveCheck(t)
			if check != "" || registeredLiveCheck(t) != nil {
				facts.ProofReason = ptr("Waiting for the required live check")
			}
		}
		out[t.ID] = facts
	}
	return out, nil
}
