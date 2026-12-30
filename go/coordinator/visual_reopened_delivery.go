package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The scope of this proof is one installed visual change. Primary-attempt
// selection still governs ordinary task work, retries and detached results.
func reopenedVisualPublishedResult(q *Request, t db.Task, pr deliveryMergedPR, publisher string) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	rejected, err := deliveryRejectedEarlier(q, t.ID, publisher, pr)
	if err != nil {
		return none, err
	}
	if rejected {
		return none, fail(409, "The delivered result was previously rejected.")
	}
	writer, err := q.db().TaskReopenedVisualWriter(q.ctx(), db.TaskReopenedVisualWriterParams{TaskID: t.ID, ExecutionID: publisher})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, fail(409, "No recorded fresh implementation handoff after Reopen matches the publisher of the installed head")
	}
	if err != nil {
		return none, err
	}
	person := q.peopleSnapshot().person(writer.ReopenActor)
	if writer.ReopenTransition != "reopened_in_person" &&
		(writer.ReopenTransition != "" || person == nil || person.machine()) {
		return none, fail(409, "The earlier installation has no recorded in-person Reopen")
	}
	var previous deliveryMergedPR
	if err := json.Unmarshal(writer.PreviousDelivery, &previous); err != nil {
		return none, err
	}
	oldID := writer.PreviousExecution
	if oldID == "" {
		oldID, err = exactVisualPublisher(q, t, previous)
		if err != nil {
			return none, err
		}
	}
	old, err := q.db().ExecutionByID(q.ctx(), oldID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil &&
		(old.Kind != db.ExecutionKindAgentRun || old.TombstonedAt != nil || deref(old.SessionID) != writer.PreviousSessionID ||
			deref(old.ProjectID) != deref(t.ProjectID) || deref(old.TaskID) != t.ID) {
		return none, fail(409, "The reopened installation has no result or publication from the original writer's conversation")
	}
	if err != nil {
		return none, err
	}
	publishedBy, err := getExecution(q, publisher)
	if err != nil {
		return none, err
	}
	if pr.Branch == previous.Branch || pr.Branch != publicationExecutionBranch(branchPrefix(pr.Branch), publishedBy) {
		return none, fail(409, "The installed branch does not match the fresh writer's managed branch")
	}
	superseded, err := q.db().SessionPublishingSuperseded(q.ctx(), db.SessionPublishingSupersededParams{
		TaskID: t.ID, ProjectID: deref(t.ProjectID), SessionID: writer.SessionID,
	})
	if err != nil {
		return none, err
	}
	if superseded {
		return none, fail(409, "A newer writer superseded the installed change's implementation session")
	}
	reviewed, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: "github.com",
		Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: writer.SessionID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if !reviewed {
		return none, fail(409, "The fresh writer has no independent review of the installed head")
	}
	if _, err := visualResultAdmissions(q, t, publisher); err != nil {
		return none, err
	}
	check, key, err := reopenedVisualInstallationCheck(q, t, pr)
	if err != nil {
		return none, err
	}
	observations, err := q.db().TaskInstalledObservations(q.ctx(), db.TaskInstalledObservationsParams{
		TaskID: &t.ID, DeliveredAt: tsOf(&check.installedAt),
	})
	if err != nil {
		return none, err
	}
	primary, err := q.db().TaskTurnsAfter(q.ctx(), db.TaskTurnsAfterParams{
		ExecutionID: writer.OriginID, VerificationKey: key, CheckKeys: []string{key},
	})
	if err != nil {
		return none, err
	}
	// A passing installed check can supersede an earlier attempt of that
	// check in the replaced conversation. Other primary work needs its own result.
	for _, turn := range primary {
		if turn.NeverStarted || turn.VerifiedCheck || turn.ID == check.id || slices.Contains(observations, turn.ID) {
			continue
		}
		if turn.Exemptible && turn.SessionID == writer.PreviousSessionID && turn.Observation == string(db.ObservationConfirmed) {
			attempt, err := q.db().ExecutionByID(q.ctx(), turn.ID)
			if err != nil {
				return none, err
			}
			if attempt.StartedAt != nil && !attempt.StartedAt.Before(check.installedAt) &&
				attempt.EndedAt != nil && attempt.EndedAt.Before(check.at) {
				continue
			}
		}
		return none, fail(409, "Newer primary work needs its own result evidence")
	}

	turns, err := q.db().TaskReopenedVisualWriterTurns(q.ctx(), db.TaskReopenedVisualWriterTurnsParams{
		TaskID: t.ID, SessionID: writer.SessionID, OriginID: writer.OriginID,
	})
	if err != nil {
		return none, err
	}
	var reporting db.TaskAcceptanceExecutionRow
	foundPublication := false
	for _, turn := range turns {
		if !turn.SameOrigin || turn.State != db.ExecutionStateSucceeded || turn.Observation != db.ObservationConfirmed ||
			turn.StartedAt == nil || turn.EndedAt == nil || turn.EndedAt.Before(*turn.StartedAt) ||
			(turn.Outcome != "" && turn.Outcome != "succeeded") {
			return none, fail(409, "The fresh writer has an unconfirmed or contradictory implementation turn")
		}
		foundPublication = foundPublication || turn.ID == publisher
		if foundPublication && turn.Outcome == "succeeded" && turn.LiveCheck == "" {
			reporting = db.TaskAcceptanceExecutionRow{ID: turn.ID, Kind: db.ExecutionKindAgentRun, State: turn.State,
				Observation: turn.Observation, Outcome: turn.Outcome, ProfileID: turn.ProfileID}
		}
	}
	if reporting.ID == "" {
		return none, fail(409, "The fresh writer has no confirmed successful implementation report for the installed publication")
	}
	reportedBy, err := getExecution(q, reporting.ID)
	if err != nil {
		return none, err
	}
	if pr.Branch != publicationExecutionBranch(branchPrefix(pr.Branch), reportedBy) {
		return none, fail(409, "The implementation report belongs to a different managed branch")
	}
	if reporting.ID != publisher {
		rejected, err := deliveryRejectedEarlier(q, t.ID, reporting.ID, pr)
		if err != nil {
			return none, err
		}
		if rejected {
			return none, fail(409, "The delivered result was previously rejected.")
		}
	}
	result, err := acceptanceExecutionResult(q, t, reporting, true, pr.HeadSHA)
	if err != nil {
		return none, err
	}
	for _, turn := range turns {
		if turn.ID != reporting.ID {
			if err := addReopenedVisualOriginals(q, t, &result, turn.ID); err != nil {
				return none, err
			}
		}
	}
	if err := addReopenedVisualOriginals(q, t, &result, check.id); err != nil {
		return none, err
	}
	result.delivery = &pr
	return result, nil
}

func exactVisualPublisher(q *Request, t db.Task, pr deliveryMergedPR) (string, error) {
	published, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: urlHost(pr.URL),
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return published.ExecutionID, err
}

func addReopenedVisualOriginals(q *Request, t db.Task, result *taskAcceptanceResult, execution string) error {
	originals, err := installedContinuationOriginals(q, t, execution)
	if err == nil {
		for _, id := range originals {
			if !slices.Contains(result.artifacts, id) {
				result.artifacts = append(result.artifacts, id)
				result.required = append(result.required, id)
			}
		}
	}
	return err
}

type reopenedVisualCheck struct {
	taskProofObservation
	installedAt time.Time
}

func reopenedVisualInstallationCheck(q *Request, t db.Task, pr deliveryMergedPR) (none reopenedVisualCheck, _ string, _ error) {
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return none, "", err
	}
	native, installed := deliveryCheckInstallation(pr)
	if !native || !installed || requirement == "" {
		return none, "", fail(409, "The replacement needs a passing live check of its exact Fleet installation")
	}
	key := deliveryCheckKey(t.ID, requirement, pr)
	at, _ := time.Parse(time.RFC3339, pr.DeliveredAt) // checked in deliveryCheckInstallation
	check, err := installedCheckVerdict(q, t, pr, at)
	if err != nil {
		return none, "", err
	}
	if check.verdict != "proven" || check.by != "" {
		return none, "", fail(409, fmt.Sprintf("The replacement needs a passing live-check run for installed PR #%d", pr.Number))
	}
	return reopenedVisualCheck{taskProofObservation: check, installedAt: at}, key, nil
}
