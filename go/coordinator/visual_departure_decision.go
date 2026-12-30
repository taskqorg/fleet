package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func visualDepartureDigest(offer deliveredTaskResult) string {
	if offer.Departure == "" {
		return ""
	}
	return sha256hex([]byte(offer.Departure))
}

func checkVisualDecisionAuthority(q *Request, t db.Task, offer deliveredTaskResult, review *contract.TaskVisualReview) error {
	view := acceptancePolicyView(t)
	call := q.hubFleet
	if view.err != nil || !view.visual || view.human || visualByPerson(q, t) ||
		call == nil || call.auth == nil || call.auth.connID == "" || call.auth.run != "" || call.sessionID == "" ||
		!personRequests(q) || !q.person.Owner || q.hubProject != contract.ProductionBrowserProject ||
		deref(t.ProjectID) != q.hubProject {
		return fail(403, "This decision requires an independent outside agent on the Fleet owner's authenticated Hub connection and a visual result eligible for agent acceptance.")
	}
	d := review.OwnerDecision
	if !d.AcceptDeparture || !d.CheckedWhole || strings.TrimSpace(d.Instruction) == "" || strings.TrimSpace(review.Checked) == "" ||
		strings.TrimSpace(deref(review.Departure)) != "" || offer.HumanOnly && strings.TrimSpace(review.NotChecked) == "" {
		return fail(400, "Explicitly accept the retained departure, record the owner's instruction and give the independent review evidence and any unchecked items.")
	}
	if offer.Departure == "" || d.DepartureDigest != visualDepartureDigest(offer) {
		return fail(409, "The retained design departure changed or is missing. Refresh the result.")
	}
	return nil
}

func delegatedVisualReview(q *Request, t db.Task, offer deliveredTaskResult, selected *deliveryMergedPR, review *contract.TaskVisualReview) ([]string, string, error) {
	d := review.OwnerDecision
	check, pr, installed, err := currentInstalledCheck(q, t)
	if err != nil {
		return nil, "", err
	}
	if !installed || selected == nil || !sameDeliveryRef(selected, &pr) || selected.ReleaseTarget != pr.ReleaseTarget ||
		selected.DeliveredAt != pr.DeliveredAt || offer.DepartureOf != installedChangeRef(pr) ||
		d.HeadSha != pr.HeadSHA || d.MergeSha != pr.MergeSHA || d.Release != pr.Release ||
		pr.Release == "" || !validCommitSHA(pr.ReleaseTarget) || d.InstalledRevision != pr.ReleaseTarget {
		return nil, "", fail(409, "The decision does not identify the exact current installation of the offered result.")
	}
	key, err := taskLiveCheck(t)
	if err != nil {
		return nil, "", err
	}
	if offer.FailedCheckExecutionID != "" || key == "" || check.verdict != "proven" || check.by != "" {
		return nil, "", fail(409, "The current installation needs a counted passing live-check run.")
	}
	if verified, err := taskDeliveryVerified(q, t, key, pr); err != nil || !verified {
		if err != nil {
			return nil, "", err
		}
		return nil, "", fail(409, "The passing live check no longer counts for this installation.")
	}
	design, err := visualReviewDesign(q, t)
	if err != nil {
		return nil, "", err
	}
	subject := visualReviewSubject{design: design}
	if design.ID == "" || d.DesignId != design.ID || !departureMatchesDesign(offer, subject) {
		return nil, "", fail(409, "The departure decision does not identify the current approved design.")
	}
	chosen, err := subject.chosen(q)
	if err != nil {
		return nil, "", err
	}
	publisher, err := visualDecisionPublisher(q, t, pr)
	if err != nil {
		return nil, "", err
	}
	reviewed := []string{"approved design " + chosen, "conditions: " + deliveryPolicyForProject(q, deref(t.ProjectID)).visualConditions,
		"original departure: " + offer.Departure, "checked: " + review.Checked,
		"live check: passed (execution " + check.id + ")", "installed release: " + pr.Release + " at " + pr.DeliveredAt}
	if review.NotChecked != "" {
		reviewed = append(reviewed, "not checked: "+review.NotChecked)
	}
	if offer.HumanOnly {
		link, err := visualPartialDelivery(q, t, pr, publisher, deref(d.ReopenedResultId))
		if err != nil {
			return nil, "", err
		}
		reviewed = append(reviewed, link, "retained delivery gap: "+offer.InstalledGap)
	} else if d.ReopenedResultId != nil {
		return nil, "", fail(409, "This offer has no partial-delivery gap.")
	}
	return reviewed, key, nil
}

func departureMatchesDesign(offer deliveredTaskResult, s visualReviewSubject) bool {
	if offer.DepartureDesign != "" {
		return offer.DepartureDesign == s.design.ID
	}
	// Legacy reports wrote the chosen design in the attribution suffix.
	i := strings.LastIndex(offer.Departure, " (reported by ")
	if i < 0 {
		return false
	}
	attribution, _, _ := strings.Cut(offer.Departure[i:], "; conditions: ")
	_, design, ok := strings.Cut(attribution, "; approved design ")
	return ok && strings.HasPrefix(design, s.name()+", chosen by ")
}

// Use the task's exact publishing receipt and stored independent review, including for a correction
// whose source turn is not eligible as the task's main result.
func visualDecisionPublisher(q *Request, t db.Task, pr deliveryMergedPR) (agentExecution, error) {
	var none agentExecution
	id, err := exactVisualPublisher(q, t, pr)
	if err != nil {
		return none, err
	}
	if id == "" {
		return none, fail(409, "The installed change has no exact task publishing receipt.")
	}
	publisher, err := getExecution(q, id)
	if err != nil {
		return none, err
	}
	if publisher.ActingSession == actingSession(q) {
		return none, fail(403, "The publishing agent cannot accept its own work.")
	}
	reviewed, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: urlHost(pr.URL),
		Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: publisher.SessionID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if !reviewed {
		return none, fail(409, "The exact published head has no retained independent review.")
	}
	return publisher, nil
}

func visualPartialDelivery(q *Request, t db.Task, correction deliveryMergedPR, publisher agentExecution, reopenedID string) (string, error) {
	rejections, err := q.db().TaskDeliveryRejections(q.ctx(), t.ID)
	if err != nil {
		return "", err
	}
	var previous deliveredTaskResult
	var reopenedAt time.Time
	for _, row := range rejections {
		var old deliveredTaskResult
		if row.AnsweredAt != nil && row.AnsweredAt.After(reopenedAt) &&
			json.Unmarshal(row.Data, &old) == nil && old.ResultID != "" {
			previous, reopenedAt = old, *row.AnsweredAt
		}
	}
	original := previous.Delivery
	if reopenedID == "" || previous.ResultID != reopenedID || original == nil ||
		original.Repo != githubPublicRepo || correction.Repo != original.Repo ||
		original.Stage != string(contract.DeliveryStageInstalled) || original.DeliveredAt == "" ||
		original.Number == correction.Number || original.Branch == correction.Branch ||
		!validCommitSHA(original.MergeSHA) || original.MergeSHA == correction.HeadSHA {
		return "", fail(409, "Name the latest reopened installed main result and its distinct correction.")
	}
	main, err := visualDecisionPublisher(q, t, *original)
	if err != nil {
		return "", err
	}
	if _, err := visualResultAdmissions(q, t, main.ID); err != nil {
		return "", err
	}
	fresh, err := sessionByID(q, publisher.SessionID)
	if err != nil {
		return "", err
	}
	published, err := q.db().ExecutionByID(q.ctx(), publisher.ID)
	if err != nil {
		return "", err
	}
	if fresh.TaskID != t.ID || fresh.ProjectID != deref(t.ProjectID) || fresh.Role != "worker" || fresh.Access != "write" ||
		fresh.CreatedByExecutionID == "" || fresh.CreatedByExecutionID != deref(published.ParentExecutionID) ||
		fresh.CreatedBySessionID != main.SessionID || fresh.ID == main.SessionID {
		return "", fail(409, "The correction has no recorded lineage from the main delivery's conversation.")
	}
	origin, err := q.db().ExecutionByID(q.ctx(), fresh.CreatedByExecutionID)
	if err != nil {
		return "", err
	}
	if deref(origin.TaskID) != t.ID || deref(origin.ProjectID) != deref(t.ProjectID) || deref(origin.SessionID) != main.SessionID ||
		origin.Kind != db.ExecutionKindAgentRun || origin.TombstonedAt != nil || origin.StartedAt == nil ||
		origin.StartedAt.Before(reopenedAt) || origin.State != db.ExecutionStateSucceeded || origin.Observation != db.ObservationConfirmed {
		return "", fail(409, "The correction's origin is not a confirmed continuation after this Reopen.")
	}
	if by := jsonPathString(origin.Data, "actingSession"); by != "" && by == actingSession(q) {
		return "", fail(403, "The agent that produced the correction cannot settle it.")
	}
	contains, err := fleetReleaseContains(q.ctx(), q.app, deref(t.ProjectID), original.MergeSHA, correction.HeadSHA)
	if err != nil || !contains {
		return "", fail(409, "GitHub did not confirm the main delivery as an ancestor of the correction head.")
	}
	return fmt.Sprintf("main delivery: %s (reopened result %s, publisher %s); targeted correction: %s (publisher %s, origin %s); independent exact-head reviews retained for both; GitHub compare confirmed %s is an ancestor of %s",
		installedChangeLabel(*original), reopenedID, main.ID, installedChangeLabel(correction), publisher.ID, origin.ID, original.MergeSHA, correction.HeadSHA), nil
}
