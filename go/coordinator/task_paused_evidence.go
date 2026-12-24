package main

import (
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func checkPausedResultTail(q *Request, t db.Task, publisher db.TaskAcceptanceExecutionRow, proof db.TaskDeliveryResult, pr deliveryMergedPR, installed time.Time, verified taskProofObservation) error {
	key, keys := installedCheckKeys(t, pr)
	tail, err := q.db().TaskTurnsAfter(q.ctx(), db.TaskTurnsAfterParams{ExecutionID: publisher.ID, VerificationKey: key, CheckKeys: keys})
	if err != nil {
		return err
	}
	if slices.ContainsFunc(tail, func(turn db.TaskTurnsAfterRow) bool {
		return turn.OwesOriginal || !turn.NeverStarted && turn.SessionID != *publisher.SessionID && !turn.VerifiedCheck
	}) {
		return fail(409, "Newer work needs its own result evidence")
	}
	executions := []string{publisher.ID}
	for _, turn := range tail {
		executions = append(executions, turn.ID)
	}
	for _, id := range executions {
		if pending, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), id); err != nil || pending {
			return firstError(err, fail(409, "A publishing action has no confirmed result"))
		}
	}
	var relevant []db.TaskTurnsAfterRow
	for _, turn := range tail {
		if turn.State == string(db.ExecutionStateCancelled) && turn.Observation == string(db.ObservationConfirmed) && turn.Outcome == "" {
			unstarted, err := cancelledBeforeHandout(q, turn.ID)
			if err != nil {
				return err
			}
			if unstarted {
				continue
			}
		}
		relevant = append(relevant, turn)
	}
	if !contradictedAfterCheck(relevant, *publisher.SessionID) {
		return nil
	}
	return checkPausedExternalGap(q, t, proof, key, pr.Release, installed, verified, relevant)
}

func cancelledBeforeHandout(q *Request, executionID string) (bool, error) {
	run, err := q.db().ExecutionByID(q.ctx(), executionID)
	if err != nil || run.StartedAt != nil {
		return false, err
	}
	commands, err := q.db().CommandsOfExecution(q.ctx(), &executionID)
	if err != nil {
		return false, err
	}
	for _, item := range commands {
		if item.Kind == "stop" && item.Status == db.CommandStatusStopped {
			continue
		}
		command, err := q.db().CommandByID(q.ctx(), item.ID)
		if err != nil || command.Status != db.CommandStatusStopped || command.HandedOut == nil || *command.HandedOut {
			return false, err
		}
	}
	return true, nil
}

func checkPausedExternalGap(q *Request, t db.Task, proof db.TaskDeliveryResult, key, release string, installed time.Time, verified taskProofObservation, tail []db.TaskTurnsAfterRow) error {
	if key == "" || key != proof.VerificationKey || registeredLiveCheck(t) != nil || proof.StageSince.IsZero() {
		return errContradictingTurn
	}
	external, err := externalLiveChecks(q, t)
	if err != nil {
		return err
	}
	current := slices.ContainsFunc(external, func(check db.TaskLiveCheckAttestation) bool {
		version := strings.Fields(check.InstalledVersion)
		return check.ID == verified.id && len(version) > 0 && version[0] == release &&
			!check.CheckedAt.Before(proof.StageSince) && !check.RecordedAt.Before(proof.StageSince)
	})
	if !current {
		return errContradictingTurn
	}
	checks, err := q.db().TaskOutcomeChecks(q.ctx(), db.TaskOutcomeChecksParams{
		TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: key, InstalledAt: tsOf(&installed),
	})
	if err != nil {
		return err
	}
	for _, turn := range tail {
		if !contradictingTurn(turn) {
			continue
		}
		if !turn.Exemptible || turn.Observation != string(db.ObservationConfirmed) || !slices.ContainsFunc(checks, func(check db.TaskOutcomeChecksRow) bool {
			return check.ID == turn.ID && check.Verdict == "cannot_be_proven" && check.ObservedAt != nil && verified.at.After(*check.ObservedAt)
		}) {
			return errContradictingTurn
		}
		run, err := executionMaybe(q, turn.ID)
		if err != nil {
			return err
		}
		if run == nil || !hasDeliveryGapReport(run, key) || valueOr(run.Report.LiveCheckGap) != contract.LiveCheckGapUnavailableEvidence {
			return errContradictingTurn
		}
	}
	return nil
}
