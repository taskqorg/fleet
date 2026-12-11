package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type deliveredGap struct {
	delivery deliveryMergedPR
	result   taskAcceptanceResult
	check    string
	key      string
	runID    string
	gap      contract.LiveCheckGap
	detail   string
}

func checkDeliveredImplementationReport(q *Request, t db.Task, pr deliveryMergedPR) error {
	report, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{
		TaskID: &t.ID, ImplementationReport: true,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if report.Outcome == "failed" && !deliverySupersedesExecution(pr, report.EndedAt, report.Outcome) {
		return fail(409, "The worker reported incomplete work at or after merge")
	}
	return nil
}

func autoCompleteDeliveredWithGap(q *Request, t db.Task, pr deliveryMergedPR, check, key string, policy deliveryProjectPolicy, attempts []db.TaskDeliveryVerification) (bool, error) {
	plan, err := planDeliveredGap(q, t, pr, check, key, policy, attempts, false)
	var conflict *HTTPError
	if errors.As(err, &conflict) && conflict.Code == 409 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	err = completeDeliveredWithGap(q, t, plan)
	return err == nil, err
}

func planRecoveryDeliveredGap(q *Request, t db.Task) (deliveredGap, error) {
	check, err := taskLiveCheck(t)
	if err != nil {
		return deliveredGap{}, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	if err != nil {
		return deliveredGap{}, err
	}
	if deref(proof.ProjectID) != deref(t.ProjectID) {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return deliveredGap{}, err
	}
	if check == "" {
		if registeredLiveCheck(t) != nil {
			return deliveredGap{}, fail(409, "Expected a delivery live check governed by the ordinary verification policy")
		}
		if !taskDeliveryInstalled(pr) {
			return deliveredGap{}, errAcceptanceDeliveryProof
		}
		return deliveredGap{}, fail(409, "This task has no typed live check; installation already counts as verified. Use offer.")
	}
	key := taskDeliveryCheckKey(t, check, pr)
	if proof.VerificationKey != key {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), key)
	if err != nil {
		return deliveredGap{}, err
	}
	return planDeliveredGap(q, t, pr, check, key, deliveryPolicyForProject(q, deref(t.ProjectID)), attempts, true)
}

const historicalDeliveryCriterion = "Verify the historical delivery on its installed target."

func planHistoricalDeliveredGap(q *Request, t db.Task, reason string) (deliveredGap, error) {
	var none deliveredGap
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, errAcceptanceDeliveryProof
	}
	if err != nil {
		return none, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return none, err
	}
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, err
	}
	_, installed := deliveryCheckInstallation(pr)
	if deref(proof.ProjectID) != deref(t.ProjectID) || !installed || !taskDeliveryInstalled(pr) ||
		!deliveryRepositoryAllowed(policy, pr) || !taskSelectsRetainedDelivery(t, req, pr, policy) {
		return none, errAcceptanceDeliveryProof
	}
	if strings.EqualFold(pr.Repo, githubPublicRepo) {
		if err := checkHistoricalFleetInstall(q, pr); err != nil {
			return none, err
		}
	}
	check, err := taskLiveCheck(t)
	if err != nil {
		return none, err
	}
	if check != "" {
		verified, err := taskDeliveryVerified(q, t, check, pr)
		if err != nil {
			return none, err
		}
		if verified {
			return none, fail(409, "The installed delivery already has an affirmative live check")
		}
	}
	key := proof.VerificationKey
	if check == "" {
		check = historicalDeliveryCriterion
		key = taskDeliveryCheckKey(t, check, pr)
	}
	return deliveredGap{delivery: pr, check: check,
		key: key, gap: contract.LiveCheckGapUnavailableEvidence, detail: reason}, nil
}

// An exact PR can recover an older session-linked delivery outside the rolling forge snapshot.
func historicalFleetInstallation(q *Request, t db.Task, prURL string) (deliveryMergedPR, error) {
	var none deliveryMergedPR
	const prefix = "https://github.com/" + githubPublicRepo + "/pull/"
	number, err := strconv.ParseInt(strings.TrimPrefix(prURL, prefix), 10, 64)
	if err != nil || number <= 0 || prURL != prefix+strconv.FormatInt(number, 10) {
		return none, fail(400, "Expected a canonical Fleet pull request URL")
	}
	projectID := deref(t.ProjectID)
	policy := deliveryPolicyForProject(q, projectID)
	if !deliveryRepositoryAllowed(policy, deliveryMergedPR{Repo: githubPublicRepo, URL: prURL}) {
		return none, errAcceptanceDeliveryProof
	}
	raw, err := q.db().EntDeliveryPr(q.ctx(), number)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, errAcceptanceDeliveryProof
	}
	if err != nil {
		return none, err
	}
	var history contract.DeliveryPr
	if err := json.Unmarshal(raw, &history); err != nil {
		return none, err
	}
	tag := deref(history.Release)
	if history.Url != prURL || history.Number != number || !deliveryReleaseTag(tag) || !validCommitSHA(history.MergeSha) {
		return none, errAcceptanceDeliveryProof
	}
	raw, err = q.db().EntDeliveryRelease(q.ctx(), tag)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, errAcceptanceDeliveryProof
	}
	if err != nil {
		return none, err
	}
	var release contract.DeliveryRelease
	if err := json.Unmarshal(raw, &release); err != nil {
		return none, err
	}
	target, observed := "coordinator", release.Installed["coordinator"]
	if uiOnlyRelease(tag) {
		target, observed = "site", deref(release.UiOnSite)
	}
	installed, installErr := time.Parse(time.RFC3339, observed)
	merged, mergeErr := time.Parse(time.RFC3339, history.Merged)
	if installErr != nil || mergeErr != nil || installed.Before(merged) || merged.Before(t.CreatedAt) ||
		!merged.Before(historicalDeliverySnapshot) || !validCommitSHA(release.Target) {
		return none, errAcceptanceDeliveryProof
	}
	owner, repo, _ := strings.Cut(githubPublicRepo, "/")
	raw, _, err = githubRead(q.baseCtx(), q.app, projectID, "pull_get", map[string]string{
		"owner": owner, "repo": repo, "number": strconv.FormatInt(number, 10),
	})
	if err != nil {
		return none, err
	}
	var pull ghPull
	if err := json.Unmarshal(raw, &pull); err != nil {
		return none, err
	}
	forgeMerged, err := time.Parse(time.RFC3339, deref(pull.MergedAt))
	if err != nil || !forgeMerged.Equal(merged) || pull.URL != prURL || pull.Number != number ||
		!strings.EqualFold(pull.Base.Repo.FullName, githubPublicRepo) || pull.Base.Ref != "main" ||
		pull.MergeSHA != history.MergeSha || !validCommitSHA(pull.Head.SHA) {
		return none, errAcceptanceDeliveryProof
	}
	pr := deliveryMergedPR{Repo: githubPublicRepo, Number: number, URL: prURL, Branch: pull.Head.Ref,
		HeadSHA: pull.Head.SHA, MergeSHA: pull.MergeSHA, OpenedAt: pull.CreatedAt, MergedAt: forgeMerged.Format(time.RFC3339),
		Stage: string(contract.DeliveryStageInstalled), Release: tag, ReleaseTarget: release.Target,
		DeliveredAt: installed.Format(time.RFC3339), Delivered: true, ReleaseCovered: true,
		InstalledOn: []taskDeliveryHostProof{{Target: target, Version: releaseVersionOf(tag)}},
	}
	covered, err := fleetReleaseContains(q.baseCtx(), q.app, projectID, pr.MergeSHA, pr.ReleaseTarget)
	if err != nil {
		return none, err
	}
	if !covered {
		return none, errAcceptanceDeliveryProof
	}
	return pr, nil
}

func checkHistoricalTaskMatch(q *Request, t db.Task, pr deliveryMergedPR) error {
	sessions, err := q.db().TaskDeliverySessions(q.ctx(), []string{t.ID})
	if err != nil {
		return err
	}
	var sessionIDs []string
	for _, session := range sessions {
		if session.TaskID == t.ID || session.TaskID == "" && len(session.ExecTaskIds) == 1 && session.ExecTaskIds[0] == t.ID {
			sessionIDs = append(sessionIDs, session.SessionID)
		}
	}
	refs, err := q.db().TaskDeliveryForgeRefs(q.ctx(), []string{t.ID})
	if err != nil {
		return err
	}
	_, matched := matchTaskDeliveredPR(db.TaskDeliveryCandidatesRow{
		ID: t.ID, CreatedAt: t.CreatedAt, CompletionRequirements: t.CompletionRequirements,
		ResultDestination: deref(t.ResultDestination),
	}, deliveryPolicyForProject(q, deref(t.ProjectID)), sessionIDs, refs, []deliveryMergedPR{pr})
	if !matched {
		return errAcceptanceDeliveryProof
	}
	return nil
}

func checkHistoricalFleetInstall(q *Request, pr deliveryMergedPR) error {
	if !pr.ReleaseCovered || !validCommitSHA(pr.ReleaseTarget) {
		return errAcceptanceDeliveryProof
	}
	raw, err := q.db().EntDeliveryRelease(q.ctx(), pr.Release)
	if errors.Is(err, pgx.ErrNoRows) {
		return errAcceptanceDeliveryProof
	}
	if err != nil {
		return err
	}
	var release contract.DeliveryRelease
	if err := json.Unmarshal(raw, &release); err != nil {
		return err
	}
	installation := release.Installed["coordinator"]
	if uiOnlyRelease(pr.Release) {
		installation = deref(release.UiOnSite)
	}
	at, installErr := time.Parse(time.RFC3339, installation)
	merged, mergeErr := time.Parse(time.RFC3339, pr.MergedAt)
	if installErr != nil || mergeErr != nil || at.Before(merged) || release.Target != pr.ReleaseTarget {
		return errAcceptanceDeliveryProof
	}
	return nil
}

func planDeliveredGap(q *Request, t db.Task, pr deliveryMergedPR, check, key string, policy deliveryProjectPolicy, attempts []db.TaskDeliveryVerification, allowUnadmitted bool) (deliveredGap, error) {
	var none deliveredGap
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, err
	}
	if taskRequiresHuman(t) || designImpactOf(t.CompletionRequirements) == "visual" ||
		!policy.autoAccept || req.AutoAccept != nil && !*req.AutoAccept {
		return none, fail(409, "This result requires human acceptance")
	}
	if check == "" || registeredLiveCheck(t) != nil {
		return none, fail(409, "Expected a delivery live check governed by the ordinary verification policy")
	}
	_, installed := deliveryCheckInstallation(pr)
	if t.HeldBy != nil || !installed || !taskDeliveryInstalled(pr) || !deliveryRepositoryAllowed(policy, pr) ||
		!taskSelectsRetainedDelivery(t, req, pr, policy) {
		return none, errAcceptanceDeliveryProof
	}
	merged, mergeErr := time.Parse(time.RFC3339, pr.MergedAt)
	landed, landErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	if mergeErr != nil || landErr != nil || landed.Before(merged) {
		return none, errAcceptanceDeliveryProof
	}
	verified, err := taskDeliveryVerified(q, t, check, pr)
	if err != nil {
		return none, err
	}
	if verified {
		return none, fail(409, "The installed delivery already has an affirmative live check")
	}
	if err := checkDeliveredImplementationReport(q, t, pr); err != nil {
		return none, err
	}
	if offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID); err != nil {
		return none, err
	} else if len(offers) != 0 {
		return none, fail(409, "A result is already awaiting acceptance")
	}

	plan := deliveredGap{delivery: pr, check: check, key: key}
	ids := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		run, err := executionMaybe(q, attempt.ExecutionID)
		if err != nil {
			return none, err
		}
		if run == nil || run.TaskID != t.ID || run.ProjectID != deref(t.ProjectID) || !run.terminal() {
			return none, fail(409, "An admitted live-check outcome is unresolved")
		}
		ids = append(ids, run.ID)
		switch {
		case hasDeliveryGapReport(run, key):
			if run.Observation != "confirmed" {
				accepted, err := q.db().WorkerDoneAcceptedReport(q.ctx(), db.WorkerDoneAcceptedReportParams{
					ExecutionID: &run.ID, ProjectID: t.ProjectID, Report: jsonBytes(run.Report),
				})
				if err != nil {
					return none, err
				}
				if !accepted {
					return none, fail(409, "The unconfirmed check has no matching accepted worker report")
				}
			}
			plan.runID, plan.gap, plan.detail = run.ID, *run.Report.LiveCheckGap, *run.Report.Summary
		case run.Observation == "confirmed" && run.Report == nil && run.AutomaticStop == "deadline":
			// A deadline may accompany a reported gap, but does not establish one on its own.
		default:
			return none, fail(409, "An admitted check has a failure or unknown outcome without a recorded evidence gap")
		}
	}
	if plan.gap == "" && !(allowUnadmitted && len(attempts) == 0) {
		return none, fail(409, "No eligible evidence gap was recorded for the installed delivery")
	}

	allowAbandonedPublisher := minorUITask(t) && plan.gap == contract.LiveCheckGapMissingFixture && deliverySuppliesResult(t, pr)
	if needsDesignSelection(t) || minorUITask(t) {
		plan.result, err = visualPublishedResult(q, t, pr, !deliverySuppliesResult(t, pr), false, allowAbandonedPublisher)
		plan.result, err = checkInstalledArtifactRefusals(q, t, &pr, plan.result, err)
	} else {
		plan.result, err = deliveredGapResult(q, t, pr)
	}
	if err != nil {
		return none, err
	}
	rules, err := q.db().ArtTaskArtifactRules(q.ctx(), t.ID)
	if err != nil {
		return none, err
	}
	if slices.Contains(ids, plan.result.id) {
		return none, fail(409, "The verification turn does not supply the implementation result")
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, plan.result.id, pr)
	if err != nil {
		return none, err
	}
	if rejected {
		return none, fail(409, "The delivered result was previously rejected")
	}
	newer, err := q.db().TaskDeliveryGapHasNewerWork(q.ctx(), db.TaskDeliveryGapHasNewerWorkParams{
		TaskID: &t.ID, ResultID: plan.result.id, AttemptIds: ids,
		AllowDiagnostics: deliverySuppliesResult(t, pr) && !minorUITask(t) && !needsDesignSelection(t) &&
			len(jsonStrings(rules)) == 0,
		OrdinaryFollowups:  !minorUITask(t) && !needsDesignSelection(t),
		AllowMergeFollowup: allowAbandonedPublisher, Number: fmt.Sprint(pr.Number), Branch: pr.Branch, Head: pr.HeadSHA,
		InstalledAt: tsOf(&landed), MergedAt: tsOf(&merged),
	})
	if err != nil {
		return none, err
	}
	if newer {
		return none, fail(409, "Newer work needs its own result evidence")
	}
	return plan, nil
}

func deliveredGapResult(q *Request, t db.Task, pr deliveryMergedPR) (taskAcceptanceResult, error) {
	result, err := acceptanceResult(q, t.ID, true, false, true)
	var conflict *HTTPError
	if !errors.As(err, &conflict) || conflict.Code != 409 || !deliverySuppliesResult(t, pr) {
		return checkInstalledArtifactRefusals(q, t, &pr, result, err)
	}
	ref, parseErr := url.Parse(pr.URL)
	if parseErr != nil || ref.Hostname() == "" || pr.Branch == "" {
		return result, err
	}
	publisher, findErr := q.db().TaskDeliveryReviewPublisher(q.ctx(), db.TaskDeliveryReviewPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo,
		Host: ref.Hostname(), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(findErr, pgx.ErrNoRows) || findErr == nil && publisher == "" {
		return result, err
	}
	if findErr != nil {
		return taskAcceptanceResult{}, findErr
	}
	run, findErr := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publisher})
	if errors.Is(findErr, pgx.ErrNoRows) {
		return result, err
	}
	if findErr != nil {
		return taskAcceptanceResult{}, findErr
	}
	finished := run.State == db.ExecutionStateSucceeded && run.Observation == db.ObservationConfirmed
	abandoned := run.State == db.ExecutionStateFailed && run.Observation == db.ObservationUnconfirmed &&
		deref(run.Problem) == "unknown:abandoned"
	if run.Kind != db.ExecutionKindAgentRun || designStageExecution(run) || deref(run.ProjectID) != deref(t.ProjectID) ||
		run.EndedAt == nil || run.Outcome == "failed" || !finished && !abandoned {
		return result, err
	}
	return installedPublisherArtifacts(q, t, run, pr)
}

func completeDeliveredWithGap(q *Request, t db.Task, plan deliveredGap) error {
	if _, err := settleTask(q, t.ID, ""); err != nil {
		return err
	}
	if t.State == db.TaskStateFailed {
		if _, err := taskTransition(q, t.ID, "complete_with_gap", ""); err != nil {
			return err
		}
		if err := q.db().TaskDeliveryProofRekey(q.ctx(), db.TaskDeliveryProofRekeyParams{TaskID: t.ID, VerificationKey: plan.key}); err != nil {
			return err
		}
		ids, err := q.db().TaskOpenFailureTriage(q.ctx(), &t.ID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := withdrawLifecycleDecision(q, id, t.ProjectID, "Verified historical delivery"); err != nil {
				return err
			}
		}
	} else if err := acceptTaskResult(q, t.ID, deliveryActor, plan.result.artifacts); err != nil {
		return err
	}
	pr := plan.delivery
	installation := fmt.Sprintf("PR #%d was installed in %s.", pr.Number, pr.Release)
	if pr.GitLab != nil {
		installation = fmt.Sprintf("MR !%d was installed by pipeline %d.", pr.Number, pr.GitLab.Pipeline)
	}
	problemID, err := problemRaiseID(q, "delivery-verification-gap", Problem{
		Cause: deliveryGapCause(t.ID), ProjectID: deref(t.ProjectID),
		Text: fmt.Sprintf("%s completed as delivered with a verification gap. %s Unverified check: %s\nReason: %s",
			firstString(deref(t.Code), t.Title), installation, plan.check, plan.detail),
		Data: struct {
			TaskID      string                `json:"taskId"`
			TaskCode    string                `json:"taskCode"`
			ExecutionID string                `json:"executionId,omitempty"`
			Delivery    deliveryMergedPR      `json:"delivery"`
			LiveCheck   string                `json:"liveCheck"`
			Check       string                `json:"requirement"`
			Gap         contract.LiveCheckGap `json:"liveCheckGap,omitempty"`
			Reason      string                `json:"reason"`
		}{t.ID, deref(t.Code), plan.runID, pr, plan.key, plan.check, plan.gap, plan.detail},
	})
	if err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), problemID)
	if err != nil {
		return err
	}
	return audit(q, t.ID, "delivery_reconciled", nil, pr, auditExtra{
		ProjectID: t.ProjectID, Reason: "Delivered with verification gap · " + problemCode(p.Seq),
	})
}

func hasDeliveryGapReport(e *agentExecution, key string) bool {
	return e.Report != nil && e.Report.Outcome == "failed" && deref(e.Report.LiveCheck) == key &&
		strings.TrimSpace(deref(e.Report.Summary)) != "" && valueOr(e.Report.LiveCheckGap).Valid()
}
