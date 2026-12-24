package main

import (
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// S0 entered main at this instant. Tasks already created retain their lifecycle labels.
var taskOutcomeSince = time.Date(2026, 12, 11, 8, 25, 40, 0, time.UTC)

type taskProofObservation struct {
	id, verdict, reason string
	at                  time.Time
}

func latestTaskProof(observations []taskProofObservation) taskProofObservation {
	latest := taskProofObservation{verdict: "not_yet_proven"}
	for _, observation := range observations {
		// At the same recorded instant a negative observation takes precedence.
		// IDs make the choice of reason stable when equally ranked records tie.
		if observation.at.After(latest.at) ||
			observation.at.Equal(latest.at) && (observation.verdict < latest.verdict ||
				observation.verdict == latest.verdict && observation.id > latest.id) {
			latest = observation
		}
	}
	return latest
}

// projectTaskOutcome: startWait is why the task's only open run has no host (taskStartWait), "" when nothing waits so.
func projectTaskOutcome(t db.Task, delivery string, waitsForViewer bool, startWait string, proof taskProofObservation) *contract.TaskOutcomeFacts {
	out := contract.TaskOutcomeFacts{State: "moving", Delivery: delivery}
	switch {
	case delivery == "installed":
		out.State = "delivered"
	case delivery == "not_delivered" && t.State == db.TaskStateCompleted:
		// A stored and accepted report keeps its observed lifecycle.
		return nil
	case t.State == db.TaskStateFailed || t.State == db.TaskStateCancelled:
		out.State = "lost"
	case waitsForViewer:
		out.State = "waiting_for_you"
	case startWait != "":
		out.State = "waiting"
	}
	if delivery != "not_delivered" {
		out.Proof = &proof.verdict
		out.ProofReason = strPtr(proof.reason)
	}
	if out.State != "delivered" {
		reason := deref(scheduledWait(t))
		if t.State == db.TaskStatePaused {
			if t.HeldBy != nil || deref(t.PauseReason) == "held" {
				reason = firstString(reason, "Held")
				if heldFromForge(t) {
					reason = "Held: " + deref(t.HoldReason)
				}
			} else {
				reason = firstString(reason, deref(t.PauseReason), "Paused")
			}
		}
		if out.State == "waiting" {
			reason = startWait
		}
		out.Reason = strPtr(reason)
	}
	return &out
}

// taskStartWait: the text of the stall list (preparingStallReason) for a run that no host has taken for
// executionDispatchWaitLimit, so the task and Live name one reason.
func taskStartWait(row db.TaskOutcomeInputsRow, showDetail bool) string {
	if !row.StartWaits {
		return ""
	}
	return preparingStallReason(db.WorkStallsViewRow{Reason: row.StartWaitKind, WaitDetail: row.StartWaitDetail,
		QuotaWait: row.StartQuotaWait, PlacementCode: row.StartPlacementCode}, db.ExecutionUnhandedStartsRow{}, nowMs(), showDetail)
}

// taskOutcomes is shared by the read operations. Proof reconciliation and
// operational signals are owned by the delivery and Problem lifecycles.
func taskOutcomes(q *Request, ids []string) (map[string]contract.TaskOutcomeFacts, error) {
	out := make(map[string]contract.TaskOutcomeFacts)
	if len(ids) == 0 {
		return out, nil
	}
	var viewer string
	if q.person != nil {
		viewer = q.person.Email
	}
	rows, err := q.db().TaskOutcomeInputs(q.ctx(), db.TaskOutcomeInputsParams{
		TaskIds: ids, Viewer: viewer, Since: pgtype.Timestamptz{Time: taskOutcomeSince, Valid: true},
		DispatchWaitSecs: executionDispatchWaitLimit.Seconds(),
	})
	if err != nil {
		return nil, err
	}
	showDetail := scopeOf(q.person) == nil // a refusal can name host-local paths, as in work_stalls_view
	policies := make(map[string]deliveryProjectPolicy)
	policyOf := func(projectID string) deliveryProjectPolicy {
		if p, ok := policies[projectID]; ok {
			return p
		}
		p := deliveryPolicyForProject(q, projectID)
		policies[projectID] = p
		return p
	}
	// A scheduled observation can hold a proof, and few tasks have one: ask for all rows at once.
	tasks := make([]db.Task, len(rows))
	for i, row := range rows {
		tasks[i] = row.Task
	}
	schedules, err := q.db().TaskStallObservationSchedules(q.ctx(), observationScheduleParams(tasks))
	if err != nil {
		return nil, err
	}
	scheduled := make(map[string]bool, len(schedules))
	for _, s := range schedules {
		scheduled[s.TaskID] = true
	}
	for _, row := range rows {
		delivery, proof, err := taskOutcomeDeliveryWithPolicy(q, row, policyOf, scheduled[row.Task.ID])
		if err != nil {
			return nil, err
		}
		if facts := projectTaskOutcome(row.Task, delivery, row.WaitsForViewer, taskStartWait(row, showDetail), proof); facts != nil {
			out[row.Task.ID] = *facts
		}
	}
	return out, nil
}

func taskOutcomeDeliveryWithPolicy(q *Request, row db.TaskOutcomeInputsRow, policyOf func(string) deliveryProjectPolicy, scheduled bool) (string, taskProofObservation, error) {
	pending := taskProofObservation{verdict: "not_yet_proven"}
	t := row.Task
	retained := db.TaskDeliveryResult{TaskID: t.ID, ProjectID: t.ProjectID, Proof: row.Proof, VerificationKey: row.VerificationKey}
	delivery, pr, installed, err := taskOutcomeInstallationWithPolicy(q, t, retained, policyOf)
	if err != nil || delivery != "installed" {
		return delivery, pending, err
	}
	proof, err := taskOutcomeVerification(q, t, retained, pr, installed, scheduled)
	return delivery, proof, err
}

// Spending needs the same installation decision and milestone without the separate live-check verdict.
func taskOutcomeInstallation(q *Request, t db.Task, retained db.TaskDeliveryResult) (string, deliveryMergedPR, time.Time, error) {
	return taskOutcomeInstallationWithPolicy(q, t, retained, nil)
}

func taskOutcomeInstallationWithPolicy(q *Request, t db.Task, retained db.TaskDeliveryResult, policyOf func(string) deliveryProjectPolicy) (string, deliveryMergedPR, time.Time, error) {
	if len(retained.Proof) == 0 {
		return "not_delivered", deliveryMergedPR{}, time.Time{}, nil
	}
	pr, err := scopedRetainedDelivery(q, retained)
	if err != nil {
		return "", pr, time.Time{}, err
	}
	req, reqErr := taskAcceptancePolicy(t)
	var policy deliveryProjectPolicy
	if policyOf != nil {
		policy = policyOf(deref(t.ProjectID))
	} else {
		policy = deliveryPolicyForProject(q, deref(t.ProjectID))
	}
	merged, mergeErr := time.Parse(time.RFC3339Nano, pr.MergedAt)
	if reqErr != nil || mergeErr != nil || pr.Stage == "ambiguous" || pr.Number <= 0 ||
		!validCommitSHA(pr.HeadSHA) || !validCommitSHA(pr.MergeSHA) ||
		!deliveryRepositoryAllowed(policy, pr) || !taskSelectsRetainedDelivery(t, req, pr, policy) {
		return "not_delivered", pr, time.Time{}, nil
	}
	installed, installErr := time.Parse(time.RFC3339Nano, pr.DeliveredAt)
	if _, verified := deliveryCheckInstallation(pr); !verified || installErr != nil || installed.Before(merged) {
		return "merged", pr, time.Time{}, nil
	}
	return "installed", pr, installed, nil
}

// taskOutcomeVerification: scheduled is false only when a read of the task's observation schedules found none.
func taskOutcomeVerification(q *Request, t db.Task, retained db.TaskDeliveryResult, pr deliveryMergedPR, installed time.Time, scheduled bool) (taskProofObservation, error) {
	pending := taskProofObservation{verdict: "not_yet_proven", reason: "Waiting for the required live check"}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return taskProofObservation{verdict: pending.verdict}, nil
	}
	if scheduled {
		if wait, err := scheduledStallObservation(q, t, time.Now()); err != nil {
			return pending, err
		} else if wait.Reason != "" {
			return taskProofObservation{verdict: "not_yet_proven", reason: wait.Reason}, nil
		}
	}
	registration := registeredLiveCheck(t)
	if requirement == "" && registration == nil {
		return taskProofObservation{verdict: "proven"}, nil
	}
	if retained.VerificationKey != taskDeliveryCheckKey(t, requirement, pr) {
		return pending, nil
	}
	var registeredExecution *string
	if registration != nil {
		current, err := registeredLiveCheckCurrent(q, t, *registration, retained, pr, requirement)
		if err != nil || !current {
			return pending, err
		}
		registeredExecution = strPtr(registration.activeReceipt().ExecutionId)
	}
	at := pgtype.Timestamptz{Time: installed, Valid: true}
	params := db.TaskOutcomeChecksParams{
		TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: retained.VerificationKey, InstalledAt: at,
		RegisteredExecution: registeredExecution,
	}
	checks, err := q.db().TaskOutcomeChecks(q.ctx(), params)
	if err != nil {
		return pending, err
	}
	if registration != nil && registration.Recheck != nil {
		// A registered recheck changes the active key for the same installation.
		// Its admission alone does not supersede the original observed gap.
		params.VerificationKey = registration.Receipt.LiveCheck
		params.RegisteredExecution = &registration.Receipt.ExecutionId
		original, err := q.db().TaskOutcomeChecks(q.ctx(), params)
		if err != nil {
			return pending, err
		}
		for _, check := range original {
			if check.Verdict == "cannot_be_proven" {
				checks = append(checks, check)
			}
		}
	}
	gaps, err := q.db().TaskOutcomeGaps(q.ctx(), db.TaskOutcomeGapsParams{
		TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: retained.VerificationKey, InstalledAt: at,
	})
	if err != nil {
		return pending, err
	}
	var external []db.TaskLiveCheckAttestation
	if registration == nil {
		if external, err = externalLiveChecks(q, t); err != nil {
			return pending, err
		}
	}
	if len(checks) == 0 && len(gaps) == 0 && len(external) == 0 {
		return pending, nil
	}
	observations := make([]taskProofObservation, 0, len(checks)+len(gaps)+len(external))
	for _, check := range checks {
		observation := taskProofObservation{id: check.ID, at: *check.ObservedAt, verdict: check.Verdict}
		switch check.Verdict {
		case "cannot_be_proven":
			observation.reason = check.Summary
		case "not_yet_proven":
			observation.reason = "The required live check failed."
		}
		observations = append(observations, observation)
	}
	for _, a := range external {
		observations = append(observations, taskProofObservation{id: a.ID, at: *a.CheckedAt, verdict: "proven"})
	}
	for _, gap := range gaps {
		observations = append(observations, taskProofObservation{id: gap.ID, at: gap.ObservedAt.Time, verdict: "cannot_be_proven", reason: gap.Reason})
	}
	return latestTaskProof(observations), nil
}
