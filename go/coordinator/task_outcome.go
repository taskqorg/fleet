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

// S0 entered main at this instant. Tasks already created retain their lifecycle labels.
var taskOutcomeSince = time.Date(2026, 12, 11, 8, 25, 40, 0, time.UTC)

type taskProofObservation struct {
	id, verdict, reason string
	by                  string // who attached this pass; "" for the record of a run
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
		if t.State == db.TaskStatePaused && (reason == "" || t.HoldReason != nil) {
			reason = "Paused: " + pauseWhy(t)
			if t.HeldBy != nil || deref(t.PauseReason) == "held" {
				reason = "Held: " + pauseWhy(t)
			}
		}
		if out.State == "waiting" {
			reason = startWait
		}
		out.Reason = strPtr(reason)
	}
	return &out
}

// taskStartWait gives the task page and Live the same reason for a run with no host.
func taskStartWait(row db.TaskOutcomeInputsRow, showDetail bool) string {
	if !row.StartWaits {
		return ""
	}
	if row.StartWaitKind == string(RefusalPlacementTaskCapability) {
		reason, _, _ := strings.Cut(row.StartWaitDetail, hostRefusalSeparator)
		reason = strings.TrimPrefix(reason, deref(row.Task.Code)+": ")
		return strings.TrimSuffix(reason, ".") + ". " + taskCapabilityResume
	}
	if !showDetail && jsonGiven(row.Task.Placement) && row.StartWaitKind == string(RefusalHostDiskBudget) {
		return "No host assigned · Waiting for free disk space on an eligible host"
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
	for _, row := range rows {
		delivery, proof, err := taskOutcomeDeliveryWithPolicy(q, row, policyOf)
		if err != nil {
			return nil, err
		}
		if facts := projectTaskOutcome(row.Task, delivery, row.WaitsForViewer, taskStartWait(row, showDetail), proof); facts != nil {
			if facts.State == "waiting" {
				facts.WaitKind = strPtr(row.StartWaitKind)
			}
			out[row.Task.ID] = *facts
		}
	}
	return out, nil
}

func taskOutcomeDeliveryWithPolicy(q *Request, row db.TaskOutcomeInputsRow, policyOf func(string) deliveryProjectPolicy) (string, taskProofObservation, error) {
	pending := taskProofObservation{verdict: "not_yet_proven"}
	t := row.Task
	retained := db.TaskDeliveryResult{TaskID: t.ID, ProjectID: t.ProjectID, Proof: row.Proof, VerificationKey: row.VerificationKey}
	delivery, pr, installed, err := taskOutcomeInstallationWithPolicy(q, t, retained, policyOf)
	if err != nil || delivery != "installed" {
		return delivery, pending, err
	}
	proof, err := taskOutcomeVerification(q, t, retained, pr, installed)
	return delivery, proof, err
}

// Spending needs the same installation decision and milestone without the separate live-check verdict.
func taskOutcomeInstallation(q *Request, t db.Task, retained db.TaskDeliveryResult) (string, deliveryMergedPR, time.Time, error) {
	return taskOutcomeInstallationWithPolicy(q, t, retained, nil)
}

// taskMergedChange reads the task's retained merge even after the repository
// leaves the recent Delivery list.
func taskMergedChange(q *Request, id string, project *string) (*contract.TaskMergedChange, error) {
	if project == nil || q.hubProject != "" && *project != q.hubProject {
		return nil, nil
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && deref(proof.ProjectID) != *project {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, err := taskLoad(q, id)
	if err != nil || deref(t.ProjectID) != *project {
		return nil, err
	}
	state, pr, _, err := taskOutcomeInstallation(q, t, proof)
	if err != nil || state != "merged" && state != "installed" || pr.URL == "" {
		return nil, err
	}
	return &contract.TaskMergedChange{ChangeUrl: pr.URL, HeadSha: pr.HeadSHA, MergeSha: pr.MergeSHA}, nil
}

func taskOutcomeInstallationWithPolicy(q *Request, t db.Task, retained db.TaskDeliveryResult, policyOf func(string) deliveryProjectPolicy) (string, deliveryMergedPR, time.Time, error) {
	if len(retained.Proof) == 0 {
		return "not_delivered", deliveryMergedPR{}, time.Time{}, nil
	}
	pr, err := shownDelivery(q, t, retained)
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

func taskOutcomeVerification(q *Request, t db.Task, retained db.TaskDeliveryResult, pr deliveryMergedPR, installed time.Time) (taskProofObservation, error) {
	pending := taskProofObservation{verdict: "not_yet_proven", reason: "Waiting for the required live check"}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return taskProofObservation{verdict: pending.verdict}, nil
	}
	if wait, err := scheduledStallObservation(q, t, time.Now()); err != nil {
		return pending, err
	} else if wait.Reason != "" {
		return taskProofObservation{verdict: "not_yet_proven", reason: wait.Reason}, nil
	}
	if requirement == "" {
		return taskProofObservation{verdict: "not_checked", reason: "No live check is configured for this task."}, nil
	}
	if retained.VerificationKey != deliveryCheckKey(t.ID, requirement, pr) {
		return pending, nil
	}
	return latestInstalledTaskProof(q, t, pr, retained.VerificationKey, installed)
}

func latestInstalledTaskProof(q *Request, t db.Task, pr deliveryMergedPR, key string, installed time.Time) (taskProofObservation, error) {
	pending := taskProofObservation{verdict: "not_yet_proven", reason: "Waiting for the required live check"}
	observations, err := taskCheckObservations(q, t, pr, key, installed)
	if err != nil {
		return pending, err
	}
	gaps, err := q.db().TaskOutcomeGaps(q.ctx(), db.TaskOutcomeGapsParams{
		TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: key,
		InstalledAt: pgtype.Timestamptz{Time: installed, Valid: true},
	})
	if err != nil {
		return pending, err
	}
	for _, gap := range gaps {
		observations = append(observations, taskProofObservation{id: gap.ID, at: gap.ObservedAt.Time, verdict: "cannot_be_proven", reason: gap.Reason})
	}
	if len(observations) == 0 {
		return pending, nil
	}
	return latestTaskProof(observations), nil
}

// installedCheckVerdict: the last verdict that a check of this installation recorded, empty when none did. A check that could
// not run records none, so it does not cover an earlier failure. A failure counts under every text the check has had, so an
// edit does not hide it; a failed check attached from outside counts too. An attached pass lifts a failure only when neither
// the task's own work nor whoever decides now (q) attached it; that pass is the verdict, also when they attached a later one.
func installedCheckVerdict(q *Request, t db.Task, pr deliveryMergedPR, installed time.Time) (none taskProofObservation, _ error) {
	present := ""
	if check, err := taskLiveCheck(t); err != nil {
		return none, err
	} else if check != "" {
		present = deliveryCheckKey(t.ID, check, pr)
	}
	keys, err := q.db().TaskInstalledCheckKeys(q.ctx(), db.TaskInstalledCheckKeysParams{TaskID: t.ID, InstalledAt: pgtype.Timestamptz{Time: installed, Valid: true}})
	if err != nil {
		return none, err
	}
	if present != "" && !slices.Contains(keys, present) {
		keys = append(keys, present) // an attached check has no run
	}
	var observations []taskProofObservation
	for _, key := range keys {
		found, err := taskCheckObservations(q, t, pr, key, installed)
		if err != nil {
			return none, err
		}
		found = slices.DeleteFunc(found, func(o taskProofObservation) bool { return o.verdict == "cannot_be_proven" })
		if key == present {
			observations = append(observations, found...)
		} else if last := latestTaskProof(found); len(found) > 0 && last.verdict == "not_yet_proven" {
			observations = append(observations, last)
		}
	}
	attached, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil {
		return none, err
	}
	for _, a := range attached {
		at := a.RecordedAt
		if a.CheckedAt != nil {
			at = *a.CheckedAt
		}
		if a.Outcome == "failed" && !at.Before(installed) {
			observations = append(observations, taskProofObservation{id: a.ID, at: at, verdict: "not_yet_proven"})
		}
	}
	if len(observations) == 0 {
		return none, nil
	}
	last := latestTaskProof(observations)
	independent := slices.DeleteFunc(observations, func(o taskProofObservation) bool {
		run, isRun := strings.CutPrefix(o.by, "execution:")
		return isRun && workOfTask(q, run, t.ID) || o.by != "" && q.person != nil && (o.by == q.person.Email || o.by == actor(q, ""))
	})
	if len(independent) > 0 {
		return latestTaskProof(independent), nil
	}
	return last, nil
}

// currentInstalledCheck: installedCheckVerdict of the installation that the task retains now.
func currentInstalledCheck(q *Request, t db.Task) (none taskProofObservation, _ deliveryMergedPR, installed bool, _ error) {
	_, pr, installed, err := retainedTaskInstallation(q, t, nil)
	if err != nil || !installed {
		return none, pr, false, err
	}
	at, err := time.Parse(time.RFC3339Nano, pr.DeliveredAt)
	if err != nil {
		return none, pr, false, nil
	}
	check, err := installedCheckVerdict(q, t, pr, at)
	return check, pr, true, err
}

// taskCheckObservations reads the recognized execution and external checks for an installation.
func taskCheckObservations(q *Request, t db.Task, pr deliveryMergedPR, key string, installed time.Time) ([]taskProofObservation, error) {
	checks, err := q.db().TaskOutcomeChecks(q.ctx(), db.TaskOutcomeChecksParams{
		TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: key,
		InstalledAt: pgtype.Timestamptz{Time: installed, Valid: true},
	})
	if err != nil {
		return nil, err
	}
	external, err := externalLiveChecks(q, t, pr, key)
	if err != nil {
		return nil, err
	}
	observations := make([]taskProofObservation, 0, len(checks)+len(external))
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
		observations = append(observations, taskProofObservation{id: a.ID, at: *a.CheckedAt, verdict: "proven", by: a.RecordedBy})
	}
	return observations, nil
}
