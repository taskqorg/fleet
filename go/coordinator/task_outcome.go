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
				if check, err := taskLiveCheck(t); err == nil && (gap == "" || check != "") {
					verified, err = taskDeliveryVerified(q, t, check, pr)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		out[t.ID] = taskOutcome(t.State, delivery, t.AcceptedAt != nil || t.State == db.TaskStateCompleted,
			verified, row.WaitsForReader, gap, row.ActiveRuns)
	}
	return out, nil
}

func init() {
	op("task_unattended", func(q *Request, r *contract.TaskUnattendedRequest) (contract.TaskUnattendedReply, error) {
		out := contract.TaskUnattendedReply{Tasks: []contract.UnattendedTask{}}
		rows, err := q.db().UnattendedTasks(q.ctx(), r.ProjectId)
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			out.Tasks = append(out.Tasks, contract.UnattendedTask{
				Id: row.ID, Code: row.Code, Title: row.Title, Kind: row.Kind, Reason: row.Reason, Actor: row.Actor,
			})
		}
		return out, nil
	})
}
