package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

type deliveryRecoveryTelemetry struct {
	ReasonCode       string `json:"reasonCode,omitempty"`
	GapRefusalReason string `json:"gapRefusalReason,omitempty"`
	Blocked          *blockedCheck
}

// blockedCheck: why the live check could not run (one stable key, so that tasks with the same item share one repair), the
// run that was refused, who removes the item and what resumes the task. The task's delivery Problem stores all four.
type blockedCheck struct{ Missing, Run, Remover, Resumes string }

func deliveryRefusal(reason, message string) error {
	return &HTTPError{Code: 409, Msg: message, deliveryReason: reason}
}

func deliveryRefusalCode(refusal *HTTPError) string {
	return firstString(refusal.deliveryReason, "other_refusal")
}

func deliveryWakeSpan(q *Request) *obs.Span {
	if span := obs.From(q.ctx()); span != nil && span.Name == "work."+taskWakeQueue {
		return span
	}
	return nil
}

func traceDeliveryGapRefusal(q *Request, reason string) {
	span := deliveryWakeSpan(q)
	span.Set("fleet.delivery_verify.decision", "gap_refused")
	span.Set("fleet.delivery_gap.refusal_reason", reason)
}

type deliveredGap struct {
	delivery   deliveryMergedPR
	result     taskAcceptanceResult
	check      string
	key        string
	runID      string
	gap        contract.LiveCheckGap
	detail     string
	kind       string
	autoAccept bool
	unseen     []string // what nobody saw live, for the acceptance record
}

const notSeenLive = "not seen live: "

// sayUnseen: the check could not see an event that has not happened yet. A plain sentence is enough to close the task
// (docs/contracts/task-lifecycle.md, Not seen live).
func (p *deliveredGap) sayUnseen(sentence string) {
	if p.eventNotSeen() {
		p.unseen = []string{notSeenLive + sentence}
	}
}

func (p deliveredGap) eventNotSeen() bool {
	return p.gap == contract.LiveCheckGapMissingFixture || p.gap == contract.LiveCheckGapExpiredObservationWindow
}

const (
	gapRequiredOriginal  = "required_original"
	gapHistoricalFailure = "historical_failure"
	gapCheckNotAdmitted  = "live_check_not_admitted"
	gapStoredOriginal    = "stored_original"
	gapChangeClosed      = "change_closed_unmerged"
)

const installedRequiredOriginalGap = "No eligible result supplies the required originals for the installed head."
const pendingInstalledOriginal = "waiting for required installed original upload"

var errPendingInstalledOriginal = errors.New(pendingInstalledOriginal)

const stalledInstalledOriginalPrefix = "installed original reservation stalled:"

type stalledInstalledOriginal string

func (id stalledInstalledOriginal) Error() string { return stalledInstalledOriginalPrefix + string(id) }

func retainedTaskInstallation(q *Request, t db.Task, cache *recoveryReadinessCache) (db.TaskDeliveryResult, deliveryMergedPR, bool, error) {
	proof, pr, found, err := cache.loadProof(q, t)
	if err != nil || !found || deref(proof.ProjectID) != deref(t.ProjectID) {
		return proof, pr, false, err
	}
	if !taskDeliveryInstalled(pr) {
		// A change to GitLab's deployment policy does not undo a retained install.
		pr, err = retainedDelivery(proof)
	}
	return proof, pr, err == nil && taskDeliveryInstalled(pr), err
}

func deliveryGapExecutions(q *Request, attempts []db.TaskDeliveryVerification) (map[string]db.Execution, error) {
	if len(attempts) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		ids = append(ids, attempt.ExecutionID)
	}
	rows, err := q.db().ExecutionsByID(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	runs := make(map[string]db.Execution, len(rows))
	for _, run := range rows {
		runs[run.ID] = run
	}
	return runs, nil
}

func evaluateDeliveryGapAttempts(q *Request, t db.Task, key string, attempts []db.TaskDeliveryVerification, runs map[string]db.Execution) (runID string, gap contract.LiveCheckGap, detail string, ids []string, err error) {
	ids = make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		row, found := runs[attempt.ExecutionID]
		if !found {
			return "", "", "", nil, deliveryRefusal("attempt_unresolved", "An admitted live-check outcome is unresolved")
		}
		run, err := executionAs[agentExecution](row)
		if err != nil {
			return "", "", "", nil, err
		}
		if run.TaskID != t.ID || run.ProjectID != deref(t.ProjectID) || !run.terminal() {
			return "", "", "", nil, deliveryRefusal("attempt_unresolved", "An admitted live-check outcome is unresolved")
		}
		ids = append(ids, run.ID)
		if run.Observation == "confirmed" && run.Report == nil && run.AutomaticStop == "deadline" {
			// A deadline may accompany a reported gap, but does not establish one on its own.
			continue
		}
		if err := checkDeliveryGapReport(q, t, &run, key); err != nil {
			return "", "", "", nil, err
		}
		runID, gap, detail = run.ID, *run.Report.LiveCheckGap, *run.Report.Summary
		deliveryWakeSpan(q).Set("fleet.delivery_verify.gap", string(gap))
	}
	return runID, gap, detail, ids, nil
}

func installedDispositionReady(q *Request, t db.Task) error {
	d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
	if err != nil {
		return err
	}
	if err := d.ready(); err != nil {
		return err
	}
	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	if len(offers) != 0 || len(t.DeliveredResult) != 0 {
		return fail(409, "A result is already awaiting acceptance")
	}
	return nil
}

func checkRecoveryOriginalUpload(q *Request, t db.Task, pr deliveryMergedPR) error {
	err := checkInstalledOriginalUpload(q, t, pr)
	var stalled stalledInstalledOriginal
	if errors.Is(err, errPendingInstalledOriginal) || errors.As(err, &stalled) {
		return fail(409, err.Error())
	}
	return err
}

func planHistoricalDeliveryGap(q *Request, t db.Task, cache *recoveryReadinessCache) (deliveredGap, error) {
	proof, pr, installed, err := retainedTaskInstallation(q, t, cache)
	if err != nil {
		return deliveredGap{}, err
	}
	if !installed {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	if err := installedDispositionReady(q, t); err != nil {
		return deliveredGap{}, err
	}
	if err := checkDeliveredImplementationReport(q, t, pr); err != nil {
		return deliveredGap{}, err
	}
	if err := checkRecoveryOriginalUpload(q, t, pr); err != nil {
		return deliveredGap{}, err
	}
	plan := deliveredGap{delivery: pr, kind: gapHistoricalFailure}
	check, err := taskLiveCheck(t)
	if err != nil && !errors.Is(err, errUnconfiguredObservation) {
		return plan, err
	}
	if check == "" || proof.VerificationKey != deliveryCheckKey(t.ID, check, pr) {
		return plan, nil
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), proof.VerificationKey)
	if err != nil {
		return plan, err
	}
	if len(attempts) == 0 {
		verified, err := taskDeliveryVerified(q, t, check, pr)
		if err != nil || verified {
			return plan, err
		}
		plan.check, plan.key = check, proof.VerificationKey
		return plan, nil
	}
	runs, err := deliveryGapExecutions(q, attempts)
	if err != nil {
		return deliveredGap{}, err
	}
	runID, gap, detail, _, err := evaluateDeliveryGapAttempts(q, t, proof.VerificationKey, attempts, runs)
	if err != nil {
		return deliveredGap{}, err
	}
	if gap == "" {
		return deliveredGap{}, deliveryRefusal("no_eligible_gap", "No eligible evidence gap was recorded for the installed delivery")
	}
	return deliveredGap{
		delivery: pr, check: check, key: proof.VerificationKey,
		runID: runID, gap: gap, kind: string(gap), detail: detail,
	}, nil
}

func completeDeliveredWithGap(q *Request, t db.Task, plan deliveredGap) error {
	if err := experimentRefusal(q, t.ID, nil); err != nil {
		return err
	}
	if plan.kind == gapStoredOriginal {
		if _, err := settleTask(q, t.ID, ""); err != nil {
			return err
		}
		return acceptTaskResult(q, t.ID, deliveryActor, plan.result.artifacts, acceptanceBasis{
			executionID: plan.result.id, policy: "stored report with a recorded gap: " + plan.detail, gap: true, gapDetail: plan.detail,
		})
	}
	autoAccept := gapAutoAcceptance(q, t, plan.delivery)
	if taskDeliveryInstalled(plan.delivery) {
		d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
		if err != nil {
			return err
		}
		if err := d.ready(); err != nil {
			return err
		}
		autoAccept = d.autoAccept(false)
		if d.delivery.URL == "" || !sameDeliveryRef(&d.delivery, &plan.delivery) {
			return errAcceptanceDeliveryProof
		}
	}
	if plan.autoAccept && autoAccept {
		// This is the existing automatic acceptance path. The ordinary result
		// selection and acceptance policy have already qualified this result.
		if _, err := settleTask(q, t.ID, ""); err != nil {
			return err
		}
		if err := acceptTaskResult(q, t.ID, deliveryActor, plan.result.artifacts, acceptanceBasis{
			executionID: plan.result.id, delivery: &plan.delivery, policy: "installed delivery with a recorded verification gap", gap: true,
			gapDetail: plan.detail, unseenEvent: plan.eventNotSeen(), reviewed: plan.unseen,
		}); err != nil {
			return err
		}
		return recordDeliveredGap(q, t, plan)
	}
	if t.State == db.TaskStateFailed || autoAccept {
		if plan.kind == gapRequiredOriginal {
			plan.detail += " The task is complete. If the originals are still needed, track the missing evidence in a follow-up for this head."
		}
		if _, err := taskTransition(q, t.ID, "delivered_with_gap", plan.detail); err != nil {
			return err
		}
		// A task that Fleet may accept by itself records that here, or the tasks after it never start. A change closed
		// without a merge delivered nothing.
		if plan.kind != gapChangeClosed && autoAccept {
			missing, err := taskSiteProofMissing(q, t, plan.result.id)
			if err != nil {
				return err
			}
			rejected, err := deliveryRejectedEarlier(q, t.ID, plan.result.id, plan.delivery) // a rejected result stays rejected
			if err != nil {
				return err
			}
			if !missing && !rejected {
				basis := acceptanceBasis{executionID: plan.result.id, delivery: &plan.delivery, policy: "installed delivery with a recorded verification gap", reviewed: plan.unseen}
				evidence, err := basis.record(q, deliveryActor)
				if err != nil {
					return err
				}
				if err := q.db().TaskAccept(q.ctx(), db.TaskAcceptParams{ID: t.ID, AcceptedBy: ptr(deliveryActor), ArtifactIds: plan.result.artifacts,
					Evidence: jsonBytes(storedTaskAcceptance{TaskAcceptanceEvidence: evidence, Gap: plan.detail}),
				}); err != nil {
					return err
				}
			}
		}
		if err := queueYoutrackOutcome(q, t.ID, plan.detail); err != nil {
			return err
		}
	}
	return recordDeliveredGap(q, t, plan)
}

// checkInstalledOriginalUpload binds the upload to the publisher of the exact change at its last stage.
func checkInstalledOriginalUpload(q *Request, t db.Task, pr deliveryMergedPR) error {
	host := urlHost(pr.URL)
	if !taskDeliveryInstalled(pr) && !taskDeliveryEndsAtMerge(pr) || t.ProjectID == nil || host == "" || pr.Branch == "" {
		return nil
	}
	publisher, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: *t.ProjectID, TaskID: t.ID, Repo: pr.Repo, Host: host,
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	upload, err := q.db().ReservationDeliveryOriginalUpload(q.ctx(), db.ReservationDeliveryOriginalUploadParams{
		ExecutionID: &publisher.ExecutionID, ProjectID: t.ProjectID, TaskID: t.ID,
	})
	if err != nil {
		return err
	}
	if upload.Pending {
		return errPendingInstalledOriginal
	}
	if upload.StalledArtifactID != "" {
		return stalledInstalledOriginal(upload.StalledArtifactID)
	}
	return nil
}

func checkDeliveredImplementationReport(q *Request, t db.Task, pr deliveryMergedPR, checkRuns ...string) error {
	report, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{
		TaskID: &t.ID, ImplementationReport: true,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if report.Outcome == "failed" && !slices.Contains(checkRuns, report.ID) && !deliverySupersedesExecution(pr, report.EndedAt, report.Outcome) {
		// A later passing check of the delivered change clears an earlier failure.
		if requirement, err := taskLiveCheck(t); err != nil {
			return err
		} else if requirement != "" && report.EndedAt != nil {
			milestone, err := taskDeliveryMilestoneRecord(q, t, requirement, pr)
			if err != nil || milestone.VerifiedAt != nil && milestone.VerifiedAt.After(*report.EndedAt) {
				return err
			}
		}
		return deliveryRefusal("latest_turn_failed", "The worker reported incomplete work at or after merge")
	}
	return nil
}

func gapAutoAcceptance(q *Request, t db.Task, pr deliveryMergedPR) bool {
	return acceptancePolicyView(t).autoAccept(pr) && deliveryPolicyForProject(q, deref(t.ProjectID)).autoAccept
}

// retainDeliveredGap records the gap of a check whose result a person accepts anyway. Any other task goes to its
// delivery recovery: a gap never completes a task by itself.
func retainDeliveredGap(q *Request, t db.Task, pr deliveryMergedPR, check, key string, policy deliveryProjectPolicy, attempts []db.TaskDeliveryVerification) (bool, string, error) {
	plan, err := planDeliveredGap(q, t, pr, check, key, policy, attempts, false)
	var conflict *HTTPError
	if errors.As(err, &conflict) && conflict.Code == 409 {
		reason := deliveryRefusalCode(conflict)
		traceDeliveryGapRefusal(q, reason)
		return false, reason, nil
	}
	if err != nil || plan.autoAccept {
		return false, "", err
	}
	if err := recordDeliveredGap(q, t, plan); err != nil {
		return false, "", err
	}
	deliveryWakeSpan(q).Set("fleet.delivery_verify.decision", "gap_recorded")
	return true, "", nil
}

const requiredCheckUnproven = "required_check_unproven"

func botGapRefusal(missing string) error {
	return deliveryRefusal(requiredCheckUnproven, missing+" Retry the check, use a host that can run it, or link a repair. If you cannot supply the proof, hand this Problem up once with problem_escalate (kind coordinator). Only a project operator or the coordinator can decide the gap.")
}

func planProblemRecoveryGap(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, cache *recoveryReadinessCache) (deliveredGap, error) {
	plan, err := planRecoveryDeliveredGapFor(q, t, cache)
	bot, _ := problemCaller(q)
	if bot == "" {
		return plan, err
	}
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.deliveryReason == "unavailable_evidence" {
			return deliveredGap{}, botGapRefusal(refusal.Msg + ".")
		}
		return plan, err
	}
	if plan.eventNotSeen() {
		if t.State == db.TaskStateFailed {
			// A historical failure does not certify the implementation or its originals.
			plan.result, err = selectGapImplementation(q, t, plan)
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code == 409 {
				missing := refusal.Msg
				if patterns := taskArtifactPatterns(t.CompletionRequirements); len(patterns) != 0 {
					missing += ". Required originals: " + strings.Join(patterns, ", ") + "."
				}
				return deliveredGap{}, botGapRefusal(missing)
			}
			if err != nil {
				return deliveredGap{}, err
			}
			missing, err := taskSiteProofMissing(q, t, plan.result.id)
			if err != nil {
				return deliveredGap{}, err
			}
			if missing {
				return deliveredGap{}, botGapRefusal("The installed result lacks required browser-session proof.")
			}
		}
		return plan, nil
	}
	missing := plan.detail
	switch plan.kind {
	case gapStoredOriginal:
		missing = "The stored original does not prove that the required checks were completed."
		if check, err := taskLiveCheck(t); err == nil && check != "" {
			missing += " Required live check: " + check + "."
		}
		if latest.ID != "" {
			summary, err := failedTurnSummary(q, latest)
			if err != nil {
				return deliveredGap{}, err
			}
			missing += " Latest turn: " + summary
		}
	case gapCheckNotAdmitted, gapHistoricalFailure:
		missing = "The installed result has no eligible proof of the required outcome."
		if plan.check != "" {
			missing = "The required live check was not admitted: " + plan.check + "."
		}
	}
	return deliveredGap{}, botGapRefusal(missing)
}

func planRecoveryDeliveredGapFor(q *Request, t db.Task, cache *recoveryReadinessCache) (deliveredGap, error) {
	if wait, err := scheduledStallObservation(q, t, time.Now()); err != nil {
		return deliveredGap{}, err
	} else if wait.Reason != "" {
		return deliveredGap{}, fail(409, wait.Reason)
	}
	if t.State == db.TaskStateFailed {
		return planHistoricalDeliveryGap(q, t, cache)
	}
	var proof db.TaskDeliveryResult
	var err error
	if row, berr, ok := q.waitingBatch.proof(t.ID); ok {
		proof, err = row, berr
	} else {
		proof, err = q.db().TaskDeliveryProof(q.ctx(), t.ID)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return deliveredGap{}, err
	}
	if err != nil || deref(proof.ProjectID) != deref(t.ProjectID) {
		// Without a delivery to reconcile, a waiting task completes on its stored original.
		return planStoredOriginalGap(q, t)
	}
	check, err := taskLiveCheck(t)
	if err != nil {
		return deliveredGap{}, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return deliveredGap{}, err
	}
	if pr.Stage == "closed" && !pr.Delivered && pr.MergedAt == "" {
		// A change closed without a merge delivered nothing and has no installation to wait for: the gap is that closure.
		return deliveredGap{delivery: pr, kind: gapChangeClosed,
			detail: "The linked change was closed without a merge, so nothing was delivered."}, nil
	}
	if taskDeliveryInstalled(pr) {
		// Select only after the upload probe so a newly verified receipt
		// participates in ordinary selection, including on locked apply.
		if err := checkRecoveryOriginalUpload(q, t, pr); err != nil {
			return deliveredGap{}, err
		}
		_, _, selectionErr := selectDeliveredResult(q, t, pr, false)
		var refusal *HTTPError
		if check == "" && !errors.Is(selectionErr, errRetainedResultReconciliation) &&
			errors.As(selectionErr, &refusal) && refusal.Code == 409 {
			// The ordinary offer can select a different turn than installed
			// result selection. Recognize its missing-original refusal too.
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return deliveredGap{}, err
			}
			_, offerErr := planTaskRecoveryOffer(q, t, latest, true, nil)
			if errors.Is(offerErr, errRetainedResultReconciliation) {
				req, err := taskAcceptancePolicy(t)
				if err != nil {
					return deliveredGap{}, err
				}
				if taskSelectsRetainedDelivery(t, req, pr, deliveryPolicyForProject(q, deref(t.ProjectID))) {
					selectionErr = offerErr
				}
			} else if offerErr != nil && (!errors.As(offerErr, &refusal) || refusal.Code >= 500) {
				return deliveredGap{}, offerErr
			}
		}
		if errors.Is(selectionErr, errRetainedResultReconciliation) {
			if err := installedDispositionReady(q, t); err != nil {
				return deliveredGap{}, err
			}
			if check == "" && designImpactOf(t.CompletionRequirements) == "nonvisual" {
				if err := guardRetainedOriginalGap(q, t); err != nil {
					return deliveredGap{}, err
				}
			}
			return deliveredGap{delivery: pr, kind: gapRequiredOriginal, detail: installedRequiredOriginalGap}, nil
		}
		if selectionErr != nil && (!errors.As(selectionErr, &refusal) || refusal.Code >= 500) {
			return deliveredGap{}, selectionErr
		}
	}
	if check == "" {
		if !taskDeliveryInstalled(pr) {
			return deliveredGap{}, errAcceptanceDeliveryProof
		}
		return deliveredGap{}, fail(409, "This task has no typed live check; installation already counts as verified. Use offer.")
	}
	key := deliveryCheckKey(t.ID, check, pr)
	if proof.VerificationKey != key {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), key)
	if err != nil {
		return deliveredGap{}, err
	}
	return planDeliveredGap(q, t, pr, check, key, deliveryPolicyForProject(q, deref(t.ProjectID)), attempts, true)
}

// Retained files are a reason to reconcile, even when their relation to this
// installed head is unknown. In that case only an independent operator can choose the gap.
func guardRetainedOriginalGap(q *Request, t db.Task) error {
	bot, _ := problemCaller(q)
	if bot == "" && mayDecideTask(q, t.ID) {
		return nil
	}
	latest, err := acceptanceExecution(q, t.ID, false, nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	retained, err := taskHasEarlierRequiredOriginal(q, t.ID, latest.ID)
	if err == nil && retained {
		return &HTTPError{Code: 409, kind: errRetainedResultReconciliation, Msg: "Earlier required originals remain stored on this task. Reconcile them against the installed head or ask an independent project operator to decide the recorded gap."}
	}
	return err
}

// planStoredOriginalGap completes a waiting task that has no delivery proof from
// its stored original report; the recorded gap text says what was not proved.
// confirmNoOpenChange decides beside it, on the forge, when somebody asks for it.
func planStoredOriginalGap(q *Request, t db.Task) (deliveredGap, error) {
	if t.State != db.TaskStateWaiting {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	if t.HeldBy != nil {
		return deliveredGap{}, fail(409, "The task is paused or Held")
	}
	if own, open, err := taskOwnChange(q, t); err != nil {
		return deliveredGap{}, err
	} else if own == "open" && open.number == 0 {
		return deliveredGap{}, fail(409, fmt.Sprintf("Fleet knows branch %q of %s only from a review of this task, without a change that it could read on the forge", open.branch, open.repo))
	}
	var originals []db.TaskOriginalArtifactsRow
	if cached, ok := q.waitingBatch.taskOriginals(t.ID); ok {
		originals = cached
	} else {
		var err error
		originals, err = q.db().TaskOriginalArtifacts(q.ctx(), &t.ID)
		if err != nil {
			return deliveredGap{}, err
		}
	}
	if len(originals) == 0 {
		return deliveredGap{}, errAcceptanceDeliveryProof
	}
	plan := deliveredGap{kind: gapStoredOriginal}
	for _, a := range originals {
		plan.result.artifacts = append(plan.result.artifacts, a.ID)
	}
	return plan, nil
}

// forgeChangeRead: what one read of a change on the forge said. at is the start of the read; err says why it said nothing.
type forgeChangeRead struct {
	pr  deliveryMergedPR // Stage: "open", "merged" or "closed"
	at  time.Time
	err error
}

// forgeReadNeeded asks Store.write to roll back, read the change outside the transaction and run it again.
type forgeReadNeeded struct{ change forgeChange }

func (e *forgeReadNeeded) Error() string { return "the change must be read on the forge" }

func readForgeChange(ctx context.Context, a *App, c forgeChange) forgeChangeRead {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out := forgeChangeRead{at: time.Now().UTC()}
	read, connection, keyed, err := forgeChangeReader(ctx, a, c)
	if err == nil && !keyed {
		err = fmt.Errorf("connection %s has no active key", connection)
	}
	if err == nil {
		out.pr, err = forgeChangeState(ctx, c, read)
	}
	out.err = err
	return out
}

func forgeChangeState(ctx context.Context, c forgeChange, read gitLabDeliveryRead) (deliveryMergedPR, error) {
	tool, arg, path := "delivery_mr", "mr_iid", "/-/merge_requests/"
	if c.ref.Provider == "github" {
		tool, arg, path = "pull_get", "number", "/pull/"
	}
	number := strconv.FormatInt(c.number, 10)
	var m struct { // GitLab's fields and GitHub's
		State     string     `json:"state"`
		MergeSHA  string     `json:"merge_commit_sha"`
		SquashSHA string     `json:"squash_commit_sha"`
		CreatedAt string     `json:"created_at"`
		MergedAt  *string    `json:"merged_at"`
		ClosedAt  string     `json:"closed_at"`
		WebURL    string     `json:"web_url"`
		HTMLURL   string     `json:"html_url"`
		Source    string     `json:"source_branch"`
		SHA       string     `json:"sha"`
		Head      ghPullHead `json:"head"`

		Pipeline *glMRPipeline `json:"head_pipeline"`
	}
	if err := readGitLabDelivery(ctx, read, tool, map[string]string{arg: number}, &m); err != nil {
		return deliveryMergedPR{}, err
	}
	pr := deliveryMergedPR{Repo: c.ref.Slug, Number: c.number, URL: firstString(m.HTMLURL, m.WebURL), Branch: firstString(m.Head.Ref, m.Source),
		HeadSHA: firstString(m.Head.SHA, m.SHA), OpenedAt: deliveryTimestamp(m.CreatedAt), ClosedAt: deliveryTimestamp(m.ClosedAt)}
	if m.Pipeline != nil && m.Pipeline.SHA == pr.HeadSHA {
		pr.checks = m.Pipeline.Status
	}
	switch {
	case !strings.EqualFold(pr.URL, "https://"+c.ref.Host+"/"+c.ref.Slug+path+number):
		return pr, errors.New("the forge answered for another change")
	case m.MergedAt != nil || m.State == "merged":
		pr.Stage = "merged"
		pr.MergedAt = deliveryTimestamp(deref(m.MergedAt))
		pr.MergeSHA = m.MergeSHA
		if c.ref.Provider == "gitlab" && pr.MergeSHA == "" {
			pr.MergeSHA = firstString(m.SquashSHA, pr.HeadSHA)
		}
	case m.State == "closed":
		pr.Stage = "closed"
	case m.State == "open" || m.State == "opened" || m.State == "locked":
		pr.Stage = "open"
	default:
		return pr, fmt.Errorf("the forge answered with the unknown state %q", m.State)
	}
	return pr, nil
}

// retainClosedProof replaces a stored proof that says open by the closure that was read, for the change that t publishes now.
func retainClosedProof(q *Request, t db.Task, read forgeChangeRead) error {
	current, err := q.db().DeliveryReplacementPublications(q.ctx(), []string{deref(t.ProjectID)})
	if err != nil {
		return err
	}
	for _, p := range current {
		if p.TaskID == t.ID && (p.Number != read.pr.Number || !strings.EqualFold(p.Repo, read.pr.Repo) || !strings.EqualFold(p.Host, urlHost(read.pr.URL))) {
			return fail(409, fmt.Sprintf("The task now publishes change %d of %s, but its delivery proof is still about change %d of %s", p.Number, p.Repo, read.pr.Number, read.pr.Repo))
		}
	}
	return retainTaskDelivery(q, t, read.pr, read.at)
}

func proofForgeChange(proof db.TaskDeliveryResult, pr deliveryMergedPR) forgeChange {
	return proofChange(pr).forge(deref(proof.ProjectID))
}

func proofChange(pr deliveryMergedPR) changeSeen {
	provider := contract.PublishingProviderGithub
	if isGitLabDelivery(pr) {
		provider = contract.PublishingProviderGitlab
	}
	return changeSeen{provider: string(provider), host: urlHost(pr.URL), repo: pr.Repo, branch: pr.Branch, number: pr.Number}
}

// confirmNoOpenChange refuses to complete t beside its open change. What Fleet last saw can be old: a person closes a
// change on the forge and no later pass reads it. So each change it holds for open is read there first, and only a closure
// lets the completion go on. A merge is recorded by a delivery pass only, which compares it with what the task published.
// A branch that only a review names, without a change, is no open change here: planStoredOriginalGap decides about it.
// It returns the closures that were read, for the record: Fleet can learn of a merge or a closure while the forge is read.
func confirmNoOpenChange(q *Request, t db.Task) ([]forgeChangeRead, error) {
	own, open, err := taskOwnChange(q, t)
	if err != nil || own != "open" || open.number == 0 {
		return slices.DeleteFunc(slices.Collect(maps.Values(q.forgeReads)), func(r forgeChangeRead) bool { return r.err != nil || r.pr.Stage != "closed" }), err
	}
	c, name := open.forge(deref(t.ProjectID)), fmt.Sprintf("change %d of %s", open.number, open.repo)
	read, ok := q.forgeReads[c]
	switch {
	case !ok:
		return nil, &forgeReadNeeded{c}
	case read.err != nil:
		return nil, fail(409, fmt.Sprintf("Fleet last saw %s open and could not read it on the forge now: %s. Try again before completing with a gap", name, truncateRunes(read.err.Error(), 300)))
	case read.pr.Stage == "merged":
		return nil, fail(409, fmt.Sprintf("The forge shows %s merged. The ordinary delivery records the merge; the task is not completed with a gap", name))
	}
	return nil, fail(409, fmt.Sprintf("The forge shows %s open. Merge or close it before completing with a gap", name))
}

// changeSeen: what one source saw of a change, and when. state is open, closed (without a merge) or merged.
type changeSeen struct {
	provider, host, repo, branch, state string
	number                              int64
	at                                  time.Time
}

func (c changeSeen) repoKey() string {
	return deliveryBlocker{Provider: c.provider, Host: strings.ToLower(c.host), Repo: c.repo}.repositoryKey()
}

func (c changeSeen) forge(project string) forgeChange {
	return forgeChange{project, contract.RepoRef{Provider: c.provider, Host: strings.ToLower(c.host), Slug: c.repo}, c.number}
}

// taskOwnChange: "open" when the task has an open change, with that change; "merged" when it has a merged or delivered one
// and none is open; "" when it has none. One closed without merging is none. It reads every source: the retained proof, the
// publishing records and receipts, the closures, the last forge read and the review references. A merge is final. Otherwise
// the newest observation of a change decides (for a read of the forge, its start), and where the order is unknown the change
// counts as open: to complete a task beside its open change is the worse mistake.
func taskOwnChange(q *Request, t db.Task) (string, changeSeen, error) {
	project, newest := deref(t.ProjectID), map[string]changeSeen{}
	see := func(c changeSeen) {
		key := c.repoKey() + "#" + strconv.FormatInt(c.number, 10)
		old, known := newest[key]
		later := c.at.After(old.at)
		if c.at.IsZero() || old.at.IsZero() || c.at.Equal(old.at) {
			later = c.state != "closed"
		}
		if c.state == "merged" || old.state == "merged" {
			c.state, later = "merged", true
		}
		if !known || later {
			c.branch = firstString(c.branch, old.branch)
			newest[key] = c
		}
	}
	stateOf := func(state, stage string) string {
		switch {
		case strings.EqualFold(state, "merged") || deliveryLanded(contract.DeliveryStage(stage)):
			return "merged"
		case strings.EqualFold(state, "closed"):
			return "closed"
		}
		return "open"
	}

	var proof db.TaskDeliveryResult
	var err error
	if row, berr, ok := q.waitingBatch.proof(t.ID); ok {
		proof, err = row, berr
	} else {
		proof, err = q.db().TaskDeliveryProof(q.ctx(), t.ID)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", changeSeen{}, err
	}
	if err == nil {
		pr, err := retainedDelivery(proof)
		if err != nil || pr.Delivered || pr.MergedAt != "" {
			return "merged", changeSeen{}, err
		}
		c := proofChange(pr)
		c.state, c.at = stateOf(pr.Stage, pr.Stage), proof.StageSince
		if c.state == "closed" {
			if observed := deliveryProofObservedAt(proof); !observed.IsZero() {
				c.at = observed
			}
		}
		see(c)
	}
	var receipts []db.TaskPublishingStatusReceiptsRow
	if cached, ok := q.waitingBatch.taskReceipts(t.ID, project); ok {
		receipts = cached
	} else {
		receipts, err = q.db().TaskPublishingStatusReceipts(q.ctx(), db.TaskPublishingStatusReceiptsParams{TaskID: t.ID, ProjectIds: []string{project}})
		if err != nil {
			return "", changeSeen{}, err
		}
	}
	for _, row := range receipts {
		if r, ok := decodeRetainedPublishingEntry(row.Value, row.Field, row.At, row.TimeUnknown, row.Superseded); ok {
			if r.observedAt.IsZero() {
				r.observedAt = row.At // it was seen before it was recorded
			}
			see(changeSeen{string(r.Provider), r.Host, r.Repo, deref(r.Branch), stateOf(deref(r.State), r.Stage), r.Number, r.observedAt})
		}
	}

	// The coordinator's memory: its publishing records and the last forge read, linked by session branch or source run.
	var records []cachedPublishingRecord
	var branches, sources []string
	pubMu.Lock()
	for _, r := range pubRecords {
		if r.ProjectId == project {
			records = append(records, r)
			branches, sources = append(branches, deref(r.Branch)), append(sources, deref(r.SourceExecutionId))
		}
	}
	pubMu.Unlock()
	deliveryMu.Lock()
	last := deliveryLast
	deliveryMu.Unlock()
	for _, repo := range last.repos {
		for _, it := range repo.items {
			branches = append(branches, deref(it.Branch))
		}
	}
	byBranch, err := branchTasks(q, branches)
	if err != nil {
		return "", changeSeen{}, err
	}
	bySource, err := sourceTasks(q, slices.DeleteFunc(sources, func(id string) bool { return id == "" }))
	if err != nil {
		return "", changeSeen{}, err
	}
	for _, r := range records {
		if firstString(byBranch[branchSession(deref(r.Branch))], bySource[deref(r.SourceExecutionId)][1]) == t.ID {
			see(changeSeen{string(r.Provider), r.Host, r.Repo, deref(r.Branch), stateOf(deref(r.State), r.Stage), r.Number, r.observedAt})
		}
	}
	for _, repo := range last.repos {
		for _, it := range repo.items {
			if byBranch[branchSession(deref(it.Branch))] == t.ID {
				see(changeSeen{deref(it.Provider), firstString(deref(it.Host), urlHost(it.Url)), it.Repo, deref(it.Branch), stateOf("", string(it.Stage)), it.Number, repo.ci.OpenListStartedAt})
			}
		}
	}
	var refs []db.TaskDeliveryForgeRefsRow
	if cached, ok := q.waitingBatch.taskForgeRefs(t.ID); ok {
		refs = cached
	} else {
		refs, err = q.db().TaskDeliveryForgeRefs(q.ctx(), []string{t.ID})
		if err != nil {
			return "", changeSeen{}, err
		}
	}
	for _, ref := range refs {
		link := ""
		if ref.Host != "" {
			link = "https://" + ref.Host + "/"
		}
		for key, repo := range last.repos {
			if !changeForgeKey(key, ref.Repo, link, last.repos) {
				continue
			}
			c := changeSeen{provider: string(contract.PublishingProviderGithub), host: "github.com", repo: ref.Repo, branch: ref.Branch, state: "open"}
			if path, gitlab := strings.CutPrefix(key, "gitlab:"); gitlab {
				c.provider = string(contract.PublishingProviderGitlab)
				c.host, _, _ = strings.Cut(path, "/")
			}
			for number, revision := range repo.ci.Changes {
				if c.number, c.at = number, repo.ci.OpenListStartedAt; revision.Closed {
					c.at = time.Unix(0, 1) // closed or merged: the other sources say which
				}
				if ref.Branch != "" && revision.Branch == ref.Branch {
					see(c)
				}
			}
		}
	}

	// Later publications and closures of these changes, whoever made them.
	history, changes := []retainedPublishingHistoryKey{}, []changeSeen{}
	for _, c := range newest {
		history = append(history, retainedPublishingHistoryKey{ProjectID: project, Provider: c.provider, Host: c.host, Repo: c.repo, Number: strconv.FormatInt(c.number, 10)})
		changes = append(changes, c)
	}
	var rows []db.RetainedPublishingDisplayHistoryRow
	if len(history) > 0 {
		if cached, ok := q.waitingBatch.taskPubHistory(history); ok {
			rows = cached
		} else {
			rows, err = q.db().RetainedPublishingDisplayHistory(q.ctx(), jsonBytes(history))
			if err != nil {
				return "", changeSeen{}, err
			}
		}
	}
	for _, row := range rows {
		var body contract.PublishingHostRecord
		_ = json.Unmarshal(row.Value, &body)
		c := changes[row.Candidate-1]
		c.at, c.state = publishingObservationTime(body.Result), stateOf(body.State, "")
		if c.at.IsZero() || c.at.After(row.At.Time) || row.TimeUnknown {
			c.at = row.At.Time
		}
		if row.Field == "retirement" {
			c.state = "closed"
		}
		see(c)
	}
	own := ""
	for _, c := range newest {
		if seen := forgeObservationAt(last.repos[c.repoKey()], project, c.number, c.at); c.state != "merged" && seen.state != "" {
			c.state = seen.state
		}
		if read, ok := q.forgeReads[c.forge(project)]; ok && read.err == nil && read.pr.Stage == "closed" && c.state != "merged" {
			c.state = "closed"
		}
		switch c.state {
		case "closed":
		case "merged":
			own = "merged"
		default:
			return "open", c, nil
		}
	}

	// A review reference has no number: it counts by its branch, and as open unless that change is decided above.
	for _, ref := range refs {
		if !slices.ContainsFunc(slices.Collect(maps.Values(newest)), func(c changeSeen) bool {
			return c.branch != "" && c.branch == ref.Branch && strings.EqualFold(c.repo, ref.Repo) && (ref.Host == "" || strings.EqualFold(c.host, ref.Host))
		}) {
			return "open", changeSeen{provider: ref.Provider, host: ref.Host, repo: ref.Repo, branch: ref.Branch}, nil
		}
	}
	return own, changeSeen{}, nil
}

func planDeliveredGap(q *Request, t db.Task, pr deliveryMergedPR, check, key string, policy deliveryProjectPolicy, attempts []db.TaskDeliveryVerification, allowUnadmitted bool) (deliveredGap, error) {
	var none deliveredGap
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, err
	}
	autoAccept := acceptancePolicyView(t).autoAccept(pr) && policy.autoAccept
	if allowUnadmitted && !autoAccept {
		return none, fail(409, "This result requires human acceptance")
	}
	if check == "" {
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
	if wait, err := scheduledStallObservation(q, t, time.Now()); err != nil {
		return none, err
	} else if wait.Reason != "" {
		return none, fail(409, wait.Reason)
	}
	verified, err := taskDeliveryVerified(q, t, check, pr)
	if err != nil {
		return none, err
	}
	if verified {
		return none, fail(409, "The installed delivery already has an affirmative live check")
	}
	if offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID); err != nil {
		return none, err
	} else if len(offers) != 0 {
		return none, fail(409, "A result is already awaiting acceptance")
	}

	plan := deliveredGap{delivery: pr, check: check, key: key, autoAccept: autoAccept}
	// The check's reports: its admitted turns and every gap report. Any other failed turn is a failure and blocks.
	reported, err := q.db().TaskDeliveryGapReports(q.ctx(), db.TaskDeliveryGapReportsParams{TaskID: t.ID, Key: key})
	if err != nil {
		return none, err
	}
	for _, id := range reported {
		if !slices.ContainsFunc(attempts, func(a db.TaskDeliveryVerification) bool { return a.ExecutionID == id }) {
			attempts = append(attempts, db.TaskDeliveryVerification{ExecutionID: id})
		}
	}
	runs, err := deliveryGapExecutions(q, attempts)
	if err != nil {
		return none, err
	}
	runID, gap, detail, ids, err := evaluateDeliveryGapAttempts(q, t, key, attempts, runs)
	if err != nil {
		return none, err
	}
	if gap == contract.LiveCheckGapUnavailableEvidence {
		return none, deliveryRefusal("unavailable_evidence", "The check had no access or no tool. Repair it, then retry the check")
	}
	// The check's own reports say nothing about unbuilt work.
	if err := checkDeliveredImplementationReport(q, t, pr, ids...); err != nil {
		return none, err
	}
	if gap != "" {
		plan.runID, plan.gap, plan.detail, plan.kind = runID, gap, detail, string(gap)
		plan.detail = "Delivered, not observed: " + detail
	}
	if plan.gap == "" && !(allowUnadmitted && len(attempts) == 0) {
		return none, deliveryRefusal("no_eligible_gap", "No eligible evidence gap was recorded for the installed delivery")
	}

	if plan.kind == "" {
		plan.kind = gapCheckNotAdmitted
	}
	allowAbandonedPublisher := minorUITask(t) && plan.gap == contract.LiveCheckGapMissingFixture && deliverySuppliesResult(t, pr)
	plan.result, err = selectGapImplementation(q, t, plan)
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
	newer, err := q.db().TaskDeliveryGapHasNewerWork(q.ctx(), db.TaskDeliveryGapHasNewerWorkParams{
		TaskID: &t.ID, ResultID: plan.result.id, AttemptIds: ids,
		AllowDiagnostics: deliverySuppliesResult(t, pr) && !minorUITask(t) && !needsDesignSelection(t) &&
			len(taskArtifactPatterns(rules)) == 0,
		OrdinaryFollowups:  !minorUITask(t) && !needsDesignSelection(t),
		AllowMergeFollowup: allowAbandonedPublisher, Number: fmt.Sprint(pr.Number), Branch: pr.Branch, Head: pr.HeadSHA,
		InstalledAt: tsOf(&landed), MergedAt: tsOf(&merged),
	})
	if err != nil {
		return none, err
	}
	if newer {
		return none, deliveryRefusal("newer_work", "Newer work needs its own result evidence")
	}
	return plan, nil
}

func selectGapImplementation(q *Request, t db.Task, plan deliveredGap) (taskAcceptanceResult, error) {
	pr := plan.delivery
	var result taskAcceptanceResult
	var err error
	if needsDesignSelection(t) || minorUITask(t) {
		supplied := deliverySuppliesResult(t, pr)
		allowAbandoned := minorUITask(t) && plan.gap == contract.LiveCheckGapMissingFixture && supplied
		result, err = visualPublishedResult(q, t, pr, !supplied, false, allowAbandoned)
		result, err = checkInstalledArtifactRefusals(q, t, &pr, result, err)
	} else {
		result, err = deliveredGapResult(q, t, pr)
	}
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, result.id, pr)
	if rejected {
		return taskAcceptanceResult{}, deliveryRefusal("result_rejected", "The delivered result was previously rejected")
	}
	return result, err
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
	outside := false
	if errors.Is(findErr, pgx.ErrNoRows) || findErr == nil && publisher == "" {
		publisher, findErr = finishedOutsidePublisher(q, t, pr)
		outside = publisher != ""
		if findErr == nil && !outside {
			return result, err
		}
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
		run.EndedAt == nil {
		return result, err
	}
	if outside {
		// A person finished the change after this run, so the run's own end says nothing about the delivered result.
		if run.Observation != db.ObservationConfirmed {
			return result, err
		}
	} else if run.Outcome == "failed" || !finished && !abandoned {
		return result, err
	}
	return installedPublisherArtifacts(q, t, run, pr)
}

// finishedOutsidePublisher: the last run that published the delivered change, when a person then answered that the task
// finishes outside Fleet (a withdrawn question is no such answer) and the task names exactly this request as its result; "" otherwise. Fleet has no publication or review
// receipt for the final head of such a change (DeliveryReplacementPublications links its merge by the same two facts).
func finishedOutsidePublisher(q *Request, t db.Task, pr deliveryMergedPR) (string, error) {
	if pr.URL == "" || strings.TrimSpace(deref(t.ResultDestination)) != pr.URL {
		return "", nil
	}
	change, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !publishedChangeIs(change, pr) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	outside, err := q.db().TaskFinishedOutside(q.ctx(), db.TaskFinishedOutsideParams{TaskID: t.ID, PublisherID: change.SourceExecutionID, Answer: "Keep the full outcome; finish outside Fleet"})
	if err != nil || !outside {
		return "", err
	}
	return change.SourceExecutionID, nil
}

func recordDeliveredGap(q *Request, t db.Task, plan deliveredGap) error {
	pr := plan.delivery
	current, err := taskLoad(q, t.ID)
	if err != nil {
		return err
	}
	blockers, err := q.db().OpenDeliveryVerificationBlockers(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	_, inRecovery := taskDeliveryRecoveryBlocker(blockers)
	terminal := !openTask[string(current.State)]
	settled := terminal || inRecovery
	open, err := q.db().LatestDeliveryVerificationGap(q.ctx(), deliveryGapCause(t.ID))
	if err == nil && open.State == "open" && inRecovery && !terminal {
		busy, err := deliveryGapHasWork(q, open)
		if err != nil {
			return err
		}
		settled = !busy
	}
	if err == nil && jsonPathString(open.Data, "delivery.headSha") == pr.HeadSHA &&
		jsonPathString(open.Data, "delivery.mergeSha") == pr.MergeSHA &&
		jsonPathString(open.Data, "delivery.deliveredAt") == pr.DeliveredAt &&
		jsonPathString(open.Data, "liveCheck") == plan.key &&
		jsonPathString(open.Data, "gapKind") == plan.kind && jsonPathString(open.Data, "reason") == plan.detail &&
		(open.State == "open" || settled) {
		if settled && open.State == "open" {
			return problemsClear(q, []string{open.ID}, "The gap is retained in task delivery history.")
		}
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	installation := installedChangeLabel(pr)
	if plan.kind == gapChangeClosed {
		installation = fmt.Sprintf("PR #%d was closed without a merge.", pr.Number)
	} else if pr.GitLab != nil {
		installation += fmt.Sprintf(" Pipeline %d installed it.", pr.GitLab.Pipeline)
	}
	gap := plan.check
	if gap == "" {
		switch plan.kind {
		case "human_acceptance":
			gap = "a person accepted with unverified items"
		case "agent_review":
			gap = "an independent agent accepted with unverified items"
		case gapRequiredOriginal:
			gap = "required originals are missing"
		case gapHistoricalFailure:
			gap = "installation was confirmed after the task failed"
		case gapChangeClosed:
			gap = "the change closed before installation"
		default:
			gap = "verification is incomplete"
		}
	}
	problemID, err := problemRaiseID(q, deliveryGapSource, Problem{
		Cause: deliveryGapCause(t.ID), ProjectID: deref(t.ProjectID), RefreshText: true,
		Text: fmt.Sprintf("%s was delivered with a verification gap. %s Gap: %s\nReason: %s",
			firstString(deref(t.Code), t.Title), installation, gap, plan.detail),
		Data: struct {
			TaskID      string                `json:"taskId"`
			TaskCode    string                `json:"taskCode"`
			ExecutionID string                `json:"executionId,omitempty"`
			Delivery    deliveryMergedPR      `json:"delivery"`
			LiveCheck   string                `json:"liveCheck"`
			Check       string                `json:"requirement"`
			Gap         contract.LiveCheckGap `json:"liveCheckGap,omitempty"`
			Kind        string                `json:"gapKind,omitempty"`
			Reason      string                `json:"reason"`
		}{t.ID, deref(t.Code), plan.runID, pr, plan.key, plan.check, plan.gap, plan.kind, plan.detail},
	})
	if err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), problemID)
	if err != nil {
		return err
	}
	if err := audit(q, t.ID, "delivery_reconciled", nil, pr, auditExtra{
		ProjectID: t.ProjectID, Reason: "Delivered with verification gap · " + problemCode(p.Seq),
	}); err != nil {
		return err
	}
	if settled {
		return problemsClear(q, []string{p.ID}, "The gap is retained in task delivery history.")
	}
	return nil
}

func hasDeliveryGapReport(e *agentExecution, key string) bool {
	return e.Report != nil && e.Report.Outcome == "failed" && deref(e.Report.LiveCheck) == key &&
		strings.TrimSpace(deref(e.Report.Summary)) != "" && valueOr(e.Report.LiveCheckGap).Valid()
}

func checkDeliveryGapReport(q *Request, t db.Task, run *agentExecution, key string) error {
	if !hasDeliveryGapReport(run, key) {
		return deliveryRefusal("attempt_failed_without_gap", "An admitted check has a failure or unknown outcome without a recorded evidence gap")
	}
	if run.Observation == "confirmed" {
		return nil
	}
	accepted, err := q.db().WorkerDoneAcceptedReport(q.ctx(), db.WorkerDoneAcceptedReportParams{
		ExecutionID: &run.ID, ProjectID: t.ProjectID, Report: jsonBytes(run.Report),
	})
	if err != nil {
		return err
	}
	if !accepted {
		return fail(409, "The unconfirmed check has no matching accepted worker report")
	}
	return nil
}
