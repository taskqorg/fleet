package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const deliveryRecoveryCause = "delivery-nonconvergence"

type deliveryRecoveryCode string

const deliveryCheckCancelled deliveryRecoveryCode = "delivery-check-cancelled"

const (
	deliveryDraft        deliveryRecoveryCode = "delivery-draft"
	deliveryRebase       deliveryRecoveryCode = "delivery-rebase"
	deliveryCheckFailed  deliveryRecoveryCode = "delivery-check-failed"
	deliveryReview       deliveryRecoveryCode = "delivery-review-missing"
	deliveryMerge        deliveryRecoveryCode = "delivery-merge-idle"
	deliveryClosed       deliveryRecoveryCode = "delivery-closed-without-merge"
	deliveryUnread       deliveryRecoveryCode = "delivery-observation-unavailable"
	deliveryHeld         deliveryRecoveryCode = "delivery-task-held"
	deliveryVeto         deliveryRecoveryCode = "delivery-merge-veto"
	deliveryDecision     deliveryRecoveryCode = "delivery-decision-pending"
	deliveryReplyPending deliveryRecoveryCode = "delivery-reply-pending"
	deliveryAuthority    deliveryRecoveryCode = "delivery-authority"
	deliveryCustody      deliveryRecoveryCode = "delivery-custody"
	deliveryRoute        deliveryRecoveryCode = "delivery-route-unavailable"
	deliveryExhausted    deliveryRecoveryCode = "delivery-no-progress"
)

// deliveryHeadUnknownReason: the forge read succeeded without naming the head (code deliveryUnread).
const deliveryHeadUnknownReason = "Fleet could not establish the current published head"

type deliveryRecoveryRung int

const (
	deliverySameSession deliveryRecoveryRung = iota
	deliveryOtherHost
	deliveryStrongerClass
	deliveryOtherAgent
	deliveryPerson
)

// deliveryRecoveryTurnLimit: recovery turns one published change may get in total, two full ladders.
const deliveryRecoveryTurnLimit = 8

// Run-specific text in a failure line: numbers and commit or object ids.
var deliveryFailureVolatile = regexp.MustCompile(`\b[0-9a-f]{7,64}\b|[0-9]+`)

type deliveryRecoveryAdmission struct {
	Change                string               `json:"change"`
	Fingerprint           string               `json:"fingerprint"`
	Rung                  deliveryRecoveryRung `json:"rung"`
	ExecutionID           string               `json:"executionId"`
	GitHubFailedHead      string               `json:"githubFailedHead,omitempty"`
	GitLabPipelineOutcome string               `json:"gitLabPipelineOutcome,omitempty"`
	// The lost (unknown:abandoned) run this turn continues, and whether its host had stopped polling.
	LostWriter string `json:"lostWriter,omitempty"`
	// FailedReview: the failed review report this turn answers (one turn per report).
	FailedReview    string `json:"failedReview,omitempty"`
	LostHostOffline bool   `json:"lostHostOffline,omitempty"`
}

type deliveryRecoveryRefusal struct {
	Change string               `json:"change"`
	Rung   deliveryRecoveryRung `json:"rung"`
	Reason string               `json:"reason"`
}

func nextDeliveryRung(previous deliveryRecoveryAdmission, fingerprint string) deliveryRecoveryRung {
	if previous.Fingerprint != fingerprint {
		return deliverySameSession
	}
	return min(previous.Rung+1, deliveryPerson)
}

type deliveryPublication struct {
	version db.DeliveryTaskPublicationVersionRow
	newer   bool
}

type deliveryPublicationNeeded struct {
	params db.DeliveryTaskNewerChangeParams
}

func (e *deliveryPublicationNeeded) Error() string { return "delivery publication needs a fresh read" }

func publicationVersion(q *Request, p db.DeliveryTaskNewerChangeParams) (db.DeliveryTaskPublicationVersionRow, error) {
	return q.db().DeliveryTaskPublicationVersion(q.ctx(), db.DeliveryTaskPublicationVersionParams{
		Repo: p.Repo, ProjectID: p.ProjectID, TaskID: p.TaskID,
	})
}

func deliveryTaskNewerChange(q *Request, p db.DeliveryTaskNewerChangeParams) (bool, error) {
	if !txHasLock(q.tx, GLOBAL) {
		return q.db().DeliveryTaskNewerChange(q.ctx(), p)
	}
	observed, ok := q.deliveryPublications[p]
	if ok {
		version, err := publicationVersion(q, p)
		if err != nil {
			return false, err
		}
		if version.AuditSeq == observed.version.AuditSeq && slices.Equal(version.ExecutionIds, observed.version.ExecutionIds) {
			return observed.newer, nil
		}
	}
	// Roll back before the read. Re-admission repeats the original checks and compares
	// the indexed publication revision and its task's execution membership under GLOBAL.
	return false, &deliveryPublicationNeeded{params: p}
}

func (s *Store) readDeliveryPublication(ctx context.Context, q *Request, p db.DeliveryTaskNewerChangeParams) (deliveryPublication, error) {
	var observed deliveryPublication
	err := s.Read(ctx, q, func(q *Request) (err error) {
		observed.version, err = publicationVersion(q, p)
		if err == nil {
			observed.newer, err = q.db().DeliveryTaskNewerChange(q.ctx(), p)
		}
		return err
	})
	return observed, err
}

type deliveryRecoveryTarget struct {
	ref          contract.RepoRef
	worker       db.DeliveryCIWorkersRow
	sole         bool // the task's only open change in this repository
	latestChange bool // the task's newest published change in this repository
}

func (t deliveryRecoveryTarget) key() string {
	return t.ref.Provider + ":" + t.ref.Host + "/" + t.ref.Slug + "#" + t.worker.Number
}

type deliveryRecoveryObservation struct {
	head, url, mergeState string
	baseBranch            string
	base                  baseStateObservation
	draft, rebase         bool
	queueLabelled         bool // the merge request carries the project's own merge-queue label
	managedDraft          bool
	closed, merged        bool
	branchPresent         bool
	branchErr             error
	running, queued       bool
	requiredCIComplete    bool
	requiredCIObserved    bool
	missingCI             *deliveryCIAlert
	// absentCI names the required checks that never appeared on this head while the forge does not call the change mergeable.
	absentCI []string
	// The checks seen on this head: whether one is unfinished, the earliest start of those, and the latest end of the rest.
	headCIRunning              bool
	headCISince, headCIEndedAt time.Time
	// headSince is when this head became ready (deliveryHeadSince).
	headSince time.Time
	// pendingSince is when the pending check, pipeline or queue entry started. Zero: the forge did not say.
	pendingSince           time.Time
	check, firstLine       string
	checkURL               string
	failedJob              deliveryFailedCIJob
	failedGitLabPipeline   int64
	canceledGitLabPipeline int64
	logExcerpt             string
	logGap                 string
	cancelledChecks        []deliveryCancelledCheck
	cancelledRun           ghRun
	startedAt              time.Time // when the read of the change started
	readAt, closedAt       time.Time
}

type deliveryCancelledCheck struct {
	name, url string
}

func (c deliveryCancelledCheck) evidence() string {
	return "Cancelled required check " + c.name + ". Details: " + c.url
}

type deliveryRecoveryWork struct {
	code     deliveryRecoveryCode
	evidence string
	advisory bool
}

// formedAt is the earliest time at which the forge can have formed the observation. An answer that arrives after a
// publication or the end of a run can still show the state before it, so only a read that started later is newer.
func (o deliveryRecoveryObservation) formedAt() time.Time {
	if !o.startedAt.IsZero() && o.startedAt.Before(o.readAt) {
		return o.startedAt
	}
	return o.readAt
}

func (o deliveryRecoveryObservation) work(reviewed bool) deliveryRecoveryWork {
	switch {
	case o.base.Class == baseStateConflict || (o.managedDraft && o.base.Class == baseStateBehind):
		evidence := formatBaseAdvice(o.base, o.baseBranch, o.managedDraft)
		if o.draft {
			evidence = "draft; " + evidence
		}
		return deliveryRecoveryWork{code: deliveryRebase, evidence: evidence}
	case o.rebase || o.base.Class == baseStateBehind:
		if advice := formatBaseAdvice(o.base, o.baseBranch, forgeRequiresUpToDate(o.base)); advice != "" {
			return deliveryRecoveryWork{code: deliveryRebase, evidence: advice}
		}
		return deliveryRecoveryWork{code: deliveryRebase, evidence: "The forge reports " + o.mergeState}
	case o.draft:
		return deliveryRecoveryWork{code: deliveryDraft, evidence: "The change is still a draft"}
	case len(o.cancelledChecks) > 0:
		return deliveryRecoveryWork{code: deliveryCheckCancelled, evidence: o.cancelledChecks[0].evidence()}
	case o.check != "":
		return deliveryRecoveryWork{code: deliveryCheckFailed, evidence: o.failedCheckEvidence()}
	case o.running || o.queued:
		return deliveryRecoveryWork{}
	case o.missingCI != nil:
		return deliveryRecoveryWork{code: deliveryCheckFailed, evidence: o.missingCI.Check + ". Details: " + o.missingCI.URL}
	case len(o.absentCI) > 0:
		return deliveryRecoveryWork{} // The required CI has not started yet. No merge can be in flight before it.
	case !reviewed:
		return deliveryRecoveryWork{code: deliveryReview, evidence: "Arrange exact-head review through the project's review route and record the verified result"}
	default:
		return deliveryRecoveryWork{code: deliveryMerge, evidence: "No merge is in flight. Forge state: " + o.mergeState}
	}
}

// cancelledCheckWaits: a cancelled check waits for the rest of the head's CI, but not for CI that hangs.
func (o deliveryRecoveryObservation) cancelledCheckWaits(latest db.TaskAcceptanceExecutionRow) bool {
	_, _, stalled := ciPendingStall(o, latest)
	return (o.running || o.queued) && !stalled
}

func (o deliveryRecoveryObservation) failedCheckEvidence() string {
	return "Failed required check " + o.check + ". Details: " + o.checkURL
}

func gitLabFailedCIRecoveryFingerprint(head string, run int64) string {
	return sha256hex(jsonBytes([]any{deliveryCheckFailed, head, run}))
}

func (o deliveryRecoveryObservation) fingerprint(code deliveryRecoveryCode) string {
	switch code {
	case deliveryCheckFailed:
		if o.failedGitLabPipeline > 0 {
			return gitLabFailedCIRecoveryFingerprint(o.head, o.failedGitLabPipeline)
		}
		if o.canceledGitLabPipeline > 0 {
			return sha256hex(jsonBytes([]any{code, o.head, o.canceledGitLabPipeline, "gitlab-canceled"}))
		}
		if o.failedJob.id > 0 && o.failedJob.run > 0 {
			return sha256hex(jsonBytes([]any{code, o.head, o.failedJob.run}))
		}
		if o.missingCI != nil {
			return sha256hex(jsonBytes([]string{string(code), o.head, o.missingCI.Check}))
		}
		return sha256hex(jsonBytes([]string{string(code), o.check, deliveryFailureVolatile.ReplaceAllString(o.firstLine, "#")}))
	case deliveryDraft:
		if o.managedDraft {
			return sha256hex(jsonBytes([]string{string(code), o.head}))
		}
		return string(code)
	case deliveryRebase:
		return sha256hex(jsonBytes([]string{string(code), o.head}))
	case deliveryMerge:
		return sha256hex(jsonBytes([]string{string(code), o.mergeState}))
	default:
		return string(code)
	}
}

func legacyRebaseFingerprint(mergeState string) string {
	return sha256hex(jsonBytes([]string{string(deliveryRebase), mergeState}))
}

func matchesLegacyRebaseFingerprint(fp, currentMergeState string) bool {
	for _, state := range []string{"dirty", "behind", "conflict", "need_rebase", currentMergeState} {
		if state != "" && fp == legacyRebaseFingerprint(state) {
			return true
		}
	}
	return false
}

type deliveryRecoveryRead func(context.Context, string, string, map[string]string) ([]byte, error)

func deliveryCIWorkerPass(ctx context.Context, a *App, ref contract.RepoRef, projects []string, queue []int64, read deliveryRecoveryRead) {
	var workers []db.DeliveryCIWorkersRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		workers, err = q.db().DeliveryCIWorkers(q.ctx(), db.DeliveryCIWorkersParams{
			Repo: ref.Slug, Provider: ref.Provider, Host: ref.Host, Projects: projects,
		})
		return err
	}); err != nil {
		log.Printf("delivery recovery bindings for %s: %v", ref.Slug, err)
		return
	}
	changes := map[string]int{}
	newestChange := map[string]db.DeliveryCIWorkersRow{}
	for _, worker := range workers {
		tid := deref(worker.TaskID)
		cur, ok := newestChange[tid]
		if !ok || workerNumber(worker.Number) > workerNumber(cur.Number) {
			newestChange[tid] = worker
		}
		if worker.State != "merged" && !worker.Abandoned {
			changes[tid]++
		}
	}
	for _, worker := range workers {
		tid := deref(worker.TaskID)
		latestChange := worker.Number == newestChange[tid].Number
		target := deliveryRecoveryTarget{ref: ref, worker: worker, sole: changes[tid] == 1, latestChange: latestChange}
		var err error
		switch {
		case worker.Abandoned:
			err = recordDeliveryRecoverySkip(ctx, a, target, "", "change-abandoned")
		case worker.State == "merged":
			reconcileMergedWorkerObservationCard(ctx, a, target)
		case worker.State == "closed" && !latestChange:
			closeSupersededClosedChangeProblem(ctx, a, target)
			err = recordDeliveryRecoverySkip(ctx, a, target, "", "change-superseded")
		default:
			err = deliveryCIWorkerPoll(ctx, a, target, queue, read)
		}
		if err != nil {
			log.Printf("delivery recovery %s: %v", target.key(), err)
		}
	}
}

func workerNumber(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func auditDeliveryRecoverySkip(q *Request, target deliveryRecoveryTarget, head, reason string) error {
	_, err := deliveryRecoverySkippedSince(q, target, head, reason)
	return err
}

// deliveryRecoverySkippedSince records a skip once and answers when it was first recorded.
func deliveryRecoverySkippedSince(q *Request, target deliveryRecoveryTarget, head, reason string) (time.Time, error) {
	task := "task:" + deref(target.worker.TaskID)
	project := target.worker.ProjectID
	value := map[string]string{"change": target.key(), "head": firstString(head, target.worker.Head), "reason": reason}
	since, err := q.db().DeliveryRecoverySkippedAt(q.ctx(), db.DeliveryRecoverySkippedAtParams{
		TaskTarget: task, ProjectID: deref(project), Skip: jsonBytes(value),
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		return since, err
	}
	return time.Now(), audit(q, task, "delivery-recovery-skip", nil, value, auditExtra{ProjectID: project, Reason: reason})
}

// waitForStopRead: without the forge's record of who stopped the change a turn could undo a person's stop, so it waits for
// the next pass. A wait past the limit of the other delivery waits becomes the task's delivery Problem, whose reason the
// stall row shows.
func waitForStopRead(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation, unread error) error {
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: target.worker.TaskID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	since, err := deliveryRecoverySkippedSince(q, target, o.head, "forge-stops-unread after run "+latest.ID)
	if err != nil || time.Since(since) < deliveryProofStallLimit {
		return err
	}
	return admitDeliveryCIWorker(q, target, o, unread)
}

func recordDeliveryRecoverySkip(ctx context.Context, a *App, target deliveryRecoveryTarget, head, reason string) error {
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return auditDeliveryRecoverySkip(q, target, head, reason)
	})
}

type ciRecoveryPullGetKey struct{}

func deliveryCIWorkerPoll(ctx context.Context, a *App, target deliveryRecoveryTarget, queue []int64, read deliveryRecoveryRead) error {
	id := deref(target.worker.TaskID)
	var scopeRestart, pending bool
	var pendingReopen *closedChangeRecord
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		scopeRestart, err = reviewConvergenceOwnsClosedChange(q, id, target.key())
		if err != nil || scopeRestart {
			return err
		}
		pending, err = q.db().TaskHasPendingWork(q.ctx(), &id)
		if err != nil || pending {
			return err
		}
		raw, rerr := q.db().DeliveryClosedDecisionRecord(q.ctx(), db.DeliveryClosedDecisionRecordParams{
			TaskTarget: "task:" + id, Change: target.key(),
		})
		if rerr != nil {
			if errors.Is(rerr, pgx.ErrNoRows) {
				return nil
			}
			return rerr
		}
		var rec closedChangeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Action == closedActionReopen &&
			(rec.ReopenState == closedReopenPending || rec.ReopenState == closedReopenUnconfirmed) {
			pendingReopen = &rec
		}
		return nil
	}); err != nil {
		return err
	}
	// Reconcile a stale card even when the admitted writer makes the ordinary poll skip.
	if scopeRestart {
		return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			// A failed close can clear the intent since the read. The next poll can then recover it normally.
			_, err := reconcileReviewConvergenceClosedChange(q, target, "")
			return err
		})
	}
	if pending && !projectpublisher.Required(target.ref) {
		return recordDeliveryRecoverySkip(ctx, a, target, "", "pending-work-at-poll")
	}
	readProject := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		return read(ctx, deref(target.worker.ProjectID), tool, args)
	}
	observeCtx := context.WithValue(ctx, ciRecoveryPullGetKey{}, true)
	o, err := observeDeliveryRecovery(observeCtx, target, queue, readProject)
	if err == nil && o.queueLabelled {
		if err := a.carryQueueReview(ctx, queueHead{deref(target.worker.ProjectID), target.ref, target.worker.Branch, workerNumber(target.worker.Number), o.head}, readProject); err != nil {
			log.Printf("queue review of %s: %v", target.key(), err) // the next pass reads again
		}
	}
	if pending && (err != nil || o.cancelledRun.ID == 0) {
		return recordDeliveryRecoverySkip(ctx, a, target, o.head, "pending-work-at-poll")
	}
	if isDeferredDeliveryReadError(err) && pendingReopen == nil {
		return recordDeliveryRecoverySkip(ctx, a, target, o.head, "forge-read-deferred")
	}
	if isTransientForgeReadError(err) && pendingReopen == nil {
		log.Printf("delivery recovery %s: transient forge read failure, deferring to next pass: %v", target.key(), err)
		return recordDeliveryRecoverySkip(ctx, a, target, o.head, "forge-read-transient-failure")
	}
	if pendingReopen != nil {
		return runPendingClosedChangeReopen(ctx, a, target, *pendingReopen, o, err)
	}
	if err == nil && o.missingCI == nil && o.work(true).code == deliveryCheckFailed {
		readDeliveryCheckExcerpt(ctx, target, readProject, &o)
	}
	readErr := err
	err = a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return admitDeliveryCIWorker(q, target, o, readErr)
	})
	if unread := (*forgeStopsUnread)(nil); errors.As(err, &unread) {
		log.Printf("delivery recovery %s: %v", target.key(), unread)
		return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return waitForStopRead(q, target, o, unread) })
	}
	return err
}

// observeDeliveryRecovery reads the change on its forge. A GitHub pull request the delivery pass saw in a merge
// group run (queue) stays queued whatever the merge queue entry read found.
func observeDeliveryRecovery(ctx context.Context, target deliveryRecoveryTarget, queue []int64, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	if target.ref.Provider != "github" {
		return observeGitLabRecovery(ctx, target, read)
	}
	o, err := observeGitHubRecovery(ctx, target, read)
	number, _ := strconv.ParseInt(target.worker.Number, 10, 64)
	if !o.queued && slices.Contains(queue, number) {
		o.queued = true
		if !o.running {
			o.pendingSince = o.readAt // The merge group run gives no start time for this entry.
		}
	}
	return o, err
}

func admitDeliveryCIWorker(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation, readErr error) error {
	w := target.worker
	id := deref(w.TaskID)
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	skip := func(reason string) error {
		return auditDeliveryRecoverySkip(q, target, o.head, reason)
	}
	if errors.Is(err, errNotFound) || err == nil && (t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
		return skip("task-no-longer-active")
	}
	if err != nil {
		return err
	}
	var latest db.TaskAcceptanceExecutionRow
	problem := func(code deliveryRecoveryCode, reason string) error {
		return deliveryRecoveryProblemWith(q, t, target, latest, o, code, reason)
	}
	if deref(t.ProjectID) != deref(w.ProjectID) {
		return skip("project-binding-changed")
	}
	if owned, err := reconcileReviewConvergenceClosedChange(q, target, o.head); err != nil || owned {
		return err
	}
	// The retained row is per task and holds the change observed last. It silences recovery only as this change
	// past merge; another change's row, or an open, closed or ambiguous one, leaves the target's own observation to decide.
	var retained deliveryMergedPR
	var retainedErr error
	if proof, err := q.db().TaskDeliveryProof(q.ctx(), id); err == nil {
		retained, retainedErr = scopedRetainedDelivery(q, proof)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	mine := strconv.FormatInt(retained.Number, 10) == w.Number && retained.Branch == w.Branch
	retainedUnread := retainedErr != nil && (mine || target.sole && retained.Number == 0 && retained.Branch == "")
	landed := o.merged
	if retainedErr == nil && mine {
		switch contract.DeliveryStage(retained.Stage) {
		case contract.DeliveryStageMerged, contract.DeliveryStageReleasing,
			contract.DeliveryStageInstalling, contract.DeliveryStageInstalled:
			landed = true
		}
	}
	if readErr == nil && (landed || o.head != "") {
		if err := withdrawStaleRecoveryDecisions(q, target, o, landed); err != nil {
			return err
		}
	}
	if landed || o.closed && readErr == nil {
		if err := endSettledTakeover(q, t, target.ref.Slug, w.Number, "The forge shows "+target.key()+" merged or closed"); err != nil {
			return err
		}
	}
	if landed {
		if readErr != nil {
			return skip("retained-merge-proof")
		}
		reason := "Retained merge proof confirmed " + target.key() + " merged"
		if o.merged {
			reason = "Fresh forge observation confirmed " + target.key() + " merged"
		}
		if err := retireStaleDeliveryObservationCard(q, id, t.ProjectID, target.key(), reason); err != nil {
			return err
		}
		return closeDeliveryProblemForChange(q, id, target.key())
	}
	if finishingOutside(t) {
		// The owner finishes this change: Fleet watches it for the merge above and starts nothing.
		if err := closeDeliveryProblemForChange(q, id, target.key()); err != nil {
			return err
		}
		return skip("finishing-outside-fleet")
	}
	if readErr == nil && o.head != "" && publishedHeadSupersedes(target, o.head, o.formedAt()) {
		return skip("head-superseded") // the next poll reads the newer head
	}
	if decision, err := q.db().DeliveryClosedDecision(q.ctx(), db.DeliveryClosedDecisionParams{
		TaskTarget: "task:" + id, Change: target.key(),
	}); err != nil {
		return err
	} else if decision == closedActionStartFresh {
		return skip("change-abandoned")
	} else if !target.latestChange && decision != "" {
		// A superseded change that already went through closed-change handling never re-enters recovery.
		if err := closeSupersededClosedChangeProblemInTx(q, id, target.key()); err != nil {
			return err
		}
		return skip("change-superseded")
	}
	latest, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	if errors.Is(err, pgx.ErrNoRows) && len(o.cancelledChecks) == 0 {
		return problem(deliveryCustody, "Fleet cannot find the task's primary worker for this published change")
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if t.HeldBy != nil {
		return problem(deliveryHeld, "The task is Held")
	}
	freshObserved := readErr == nil && !retainedUnread && o.head != "" && (o.readAt.IsZero() || latest.EndedAt == nil || !o.formedAt().Before(*latest.EndedAt))
	if freshObserved {
		if err := retireStaleDeliveryObservationCard(q, id, t.ProjectID, target.key(), "Fresh forge observation succeeded for "+target.key()); err != nil {
			return err
		}
	}
	if len(o.cancelledChecks) > 0 && readErr == nil && !o.closed && !retainedUnread {
		if !freshObserved || o.cancelledCheckWaits(latest) {
			return skip("cancelled-check-observation-deferred")
		}
		return routeCancelledDeliveryCheck(q, t, target, latest, o)
	}
	ciStall := func() (bool, error) {
		since, reason, stalled := ciPendingStall(o, latest)
		if !stalled {
			return false, problemClose(q, taskRecoveryCause(id, ciPendingRecovery))
		}
		return true, recordWorkStall(q, o.readAt, since, deref(t.ProjectID), firstString(deref(t.Code), t.Title), workStallEvidence{
			TaskID: t.ID, TaskCode: deref(t.Code), ExecutionID: latest.ID,
			RecoveryKind: ciPendingRecovery, Kind: ciPendingRecovery, Reason: reason,
		})
	}
	// Missing CI wakes the worker first. Its stall is recorded only once this head has had that wake.
	if readErr == nil && o.head != "" && !o.closed && o.missingCI == nil {
		if stalled, err := ciStall(); err != nil || stalled {
			return err
		}
	}
	if o.work(true).code == "" && o.head != "" && !o.closed && readErr == nil {
		return closeDeliveryProblemForChange(q, id, target.key())
	}
	if o.closed && readErr == nil && !target.latestChange {
		if err := closeSupersededClosedChangeProblemInTx(q, id, target.key()); err != nil {
			return err
		}
		return skip("change-superseded")
	}
	if o.closed && readErr == nil {
		// A closure Fleet recorded, whose slice moved to a linked live task with an open request,
		// needs no restart-or-cancel card. Other slices, live work and gates stay unchanged.
		linked, err := linkedReplacementOfClosed(q, id, deref(t.ProjectID), target.ref, workerNumber(w.Number), w.Branch, o.head, o.closedAt, time.Time{})
		if err != nil {
			return err
		}
		if linked {
			if err := closeSupersededClosedChangeProblemInTx(q, id, target.key()); err != nil {
				return err
			}
			return skip("change-superseded-by-linked-task")
		}
	}
	if o.closed && readErr == nil && deref(t.WaitReason) == awaitingReviewReplan {
		_, decision := closedChangeQuestionSpec(db.Problem{}, target, o, o.head, false)
		if _, _, err := closedChangeReplan(q, t, decision.ClosedChange); errors.Is(err, errTaskWaitingReviewReplan) {
			if err := closeSupersededClosedChangeProblemInTx(q, id, target.key()); err != nil {
				return err
			}
			return skip("waiting-for-review-replan")
		} else if err != nil {
			var refusal *HTTPError
			if !errors.As(err, &refusal) || refusal.Code != 409 {
				return err
			}
		}
	}
	var ignoreLegacyClosedQID string
	confirmedClosed := o.closed && readErr == nil
	if confirmedClosed {
		if qid, err := replaceableClosedQuestionID(q, id, target.key()); err != nil {
			return err
		} else {
			ignoreLegacyClosedQID = qid
		}
	}
	if hold, err := taskTakeoverHold(q, t); err != nil {
		return err
	} else if hold != nil {
		return skip("taken-over-outside-fleet") // an open Problem and its card stay as they are
	}
	readinessSpan := startCIAdmissionSpan(q.ctx(), "delivery.recovery.readiness")
	readinessErr := recoveryControlReadyWithCache(q, t, latest, prCIRecovery, "retry", true, false, ignoreLegacyClosedQID, nil, confirmedClosed)
	readinessSpan.End(nil) // timing only: no error data in the span
	if err := readinessErr; err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
			if err != nil {
				return err
			}
			if pending {
				return skip("pending-work-at-admission")
			}
			return problem(deliveryDecision, "A task prerequisite is blocking delivery recovery")
		}
		return err
	}
	if blocked, err := taskRecoveryReplayBlocked(q, id, latest.SessionID); err != nil {
		return err
	} else if blocked {
		return problem(deliveryReplyPending, "A prior reply needs reconciliation")
	}
	if retainedUnread {
		// A record that names no change can only be this change's when the task has no other.
		return problem(deliveryUnread, "Fleet cannot read the task's retained delivery record: "+retainedErr.Error())
	}
	if readErr != nil {
		return problem(deliveryUnread, readErr.Error())
	}
	if latest.EndedAt != nil && o.formedAt().Before(*latest.EndedAt) {
		return skip("observation-predates-worker-completion")
	}
	if o.closed {
		withdrawn, err := q.db().DeliveryClosedWithdrawn(q.ctx(), db.DeliveryClosedWithdrawnParams{
			Cause: taskRecoveryCause(id, deliveryRecoveryCause), TaskID: id, ProjectID: deref(t.ProjectID),
			Change: target.key(), Branch: w.Branch, BaseBranch: firstString(w.BaseBranch, "main"),
			Head: o.head, ClosedAt: pgtype.Timestamptz{Time: o.closedAt, Valid: !o.closedAt.IsZero()},
		})
		if err != nil {
			return err
		}
		if withdrawn {
			return skip("closed-change-card-withdrawn")
		}
		return problem(deliveryClosed, "The forge closed this published change without a merge")
	}
	if o.head == "" {
		return problem(deliveryUnread, deliveryHeadUnknownReason)
	}
	project := deref(t.ProjectID)
	declared := contract.DeclaresNoMergeQueue(project, target.ref, w.BaseBranch)
	reviewed, err := recordedPublishingReview(q, project, target.ref, w.Branch, o.head, declared)
	if err != nil {
		return err
	}
	work := o.work(reviewed)
	if work.code == deliveryReview {
		requested, err := q.db().DeliveryReviewRequested(q.ctx(), db.DeliveryReviewRequestedParams{ExecutionID: latest.ID, Head: o.head})
		if err != nil {
			return err
		}
		if requested {
			return closeTaskRecoveryKind(q, id, deliveryRecoveryCause)
		}
	}
	if work.code == "" {
		return problemClose(q, taskRecoveryCause(id, deliveryRecoveryCause))
	}
	if declared || target.ref.Provider == "github" && target.ref.Slug == githubPublicRepo {
		vetoProject := "fleet"
		if declared {
			vetoProject = project
		}
		veto, err := publishingVetoed(q, vetoProject, target.ref.Slug, w.Number, w.Branch)
		if err != nil {
			return err
		}
		if veto {
			return problem(deliveryVeto, "The orchestrator vetoed delivery")
		}
	}
	if work.code == deliveryMerge {
		code, err := openMergePermissionCode(q, deref(t.ProjectID), mergePermissionTarget(target.ref, w.BaseBranch))
		if err != nil {
			return err
		}
		if code != "" {
			return closeTaskRecoveryKind(q, id, deliveryRecoveryCause) // Existing authority Problem owns this change.
		}
	}
	if work.code == deliveryCheckFailed {
		owned, err := publishingCIHandlesHead(q, target, o.head)
		if err != nil {
			return err
		}
		if owned {
			return skip("publishing-ci-owns-head")
		}
	}
	if latest.Kind != db.ExecutionKindAgentRun || deref(latest.SessionID) != deref(w.SessionID) || designStageExecution(latest) {
		// The cancel action also rejects superseded changes. Recheck under the
		// admission locks because a newer publication can arrive during the forge read.
		newer, err := deliveryTaskNewerChange(q, db.DeliveryTaskNewerChangeParams{
			Repo: target.ref.Slug, ProjectID: deref(t.ProjectID), TaskID: id,
			Provider: target.ref.Provider, Host: target.ref.Host, Number: workerNumber(w.Number),
		})
		if err != nil {
			return err
		}
		if newer {
			return skip("change-superseded")
		}
		return problem(deliveryCustody, "The last eligible worker does not own the published branch")
	}
	execution, err := executionMaybe(q, latest.ID)
	if err != nil {
		return err
	}
	if execution != nil {
		execution.DirectedBy = deref(latest.DirectedBy)
	}
	// A lost writer keeps the route to its own conversation (task-lifecycle.md, lost writer with a pending delivery).
	lostWriter := execution != nil && abandonedAgentRun(latest.Kind, latest.State, latest.Observation, latest.Problem) &&
		strings.HasPrefix(execution.Error, "abandoned: reconciled (")
	lostHostOffline := false
	if lostWriter {
		// Only a retained process close shows the old process ended; the reconcile cause alone does not.
		closed, err := q.db().ExecutionProcessClosed(q.ctx(), &latest.ID)
		if err != nil {
			return err
		}
		lostWriter = closed
	}
	if lostWriter {
		unconfirmed, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), latest.ID)
		if err != nil {
			return err
		}
		if unconfirmed {
			return problem(deliveryCustody, "A publishing action of the lost run has no confirmed forge result")
		}
		online, err := reviewReplanHostOnline(q, deref(execution.HostID))
		if err != nil {
			return err
		}
		lostHostOffline = !online
	}
	session, err := taskContinuationSessionFor(q, t, execution, lostWriter)
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return problem(deliveryCustody, "Fleet could not continue the conversation that owns the published branch")
		}
		return err
	}
	if allowed, err := deliveryRecoveryBinding(q, target, session); err != nil {
		return err
	} else if !allowed {
		return problem(deliveryAuthority, "A project operator must restore the published branch's repository, target or publishing grant")
	}
	key, fingerprint := target.key(), o.fingerprint(work.code)
	failedReview := ""
	if work.code == deliveryDraft || work.code == deliveryRebase && o.draft {
		// A failed review of this head is its own recovery identity: one fix turn per report, and a new Fail
		// gets a fresh ladder even when generic draft recovery has run out.
		if review, err := failedReviewForHead(q, id, o.head); err != nil {
			return err
		} else if review.ArtifactID != "" {
			failedReview = review.ArtifactID
			fingerprint = sha256hex(jsonBytes([]string{string(work.code), "failed-review", o.head, review.ArtifactID}))
		}
	}
	if work.code == deliveryCheckFailed && (o.failedGitLabPipeline > 0 || o.canceledGitLabPipeline > 0) {
		legacyFingerprint := ""
		if o.canceledGitLabPipeline > 0 {
			// Older managed rows did not record the pipeline outcome. Honor
			// their identity to avoid repeating an already admitted turn.
			legacyFingerprint = gitLabFailedCIRecoveryFingerprint(o.head, o.canceledGitLabPipeline)
		}
		admitted, err := q.db().GitLabFailedCIRecoveryAdmitted(q.ctx(), db.GitLabFailedCIRecoveryAdmittedParams{
			TaskTarget: "task:" + id, ProjectID: deref(t.ProjectID), Change: key, Fingerprint: fingerprint,
			LegacyFingerprint: legacyFingerprint,
		})
		if err != nil {
			return err
		}
		if admitted {
			return skip("failed-ci-run-already-admitted")
		}
	}
	var previous deliveryRecoveryAdmission
	var githubFailedHead string
	fleetMain := project == "fleet" && projectpublisher.Required(target.ref) && w.BaseBranch == "main"
	if work.code == deliveryCheckFailed && (fleetMain || o.missingCI != nil) && contract.ValidPublishingSHA(o.head) {
		// A ready Fleet PR head gets one automatic CI wake, independent of the diagnostic or workflow run.
		// In every project a head whose required CI never started gets one, whichever checks are missing.
		githubFailedHead = o.head
	}
	raw, err := q.db().DeliveryRecoveryLast(q.ctx(), db.DeliveryRecoveryLastParams{
		TaskTarget: "task:" + id, ProjectID: project, Change: key, Fingerprint: fingerprint, GithubFailedHead: githubFailedHead,
	})
	if err == nil {
		if err := json.Unmarshal(raw, &previous); err != nil {
			return err
		}
		if work.code == deliveryCheckFailed && o.failedJob.id > 0 && o.failedJob.run > 0 &&
			previous.Fingerprint == fingerprint && previous.ExecutionID != "" {
			return skip("failed-ci-run-already-admitted")
		}
		if githubFailedHead != "" && previous.GitHubFailedHead == githubFailedHead && previous.ExecutionID != "" {
			if o.missingCI != nil {
				if stalled, err := ciStall(); err != nil || stalled {
					return err
				}
			}
			return skip("failed-ci-head-already-admitted")
		}
		if failedReview != "" && previous.FailedReview == failedReview && previous.ExecutionID != "" {
			return skip("failed-review-fix-already-admitted")
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		if work.code == deliveryRebase {
			latestRow, lerr := q.db().DeliveryRecoveryLatest(q.ctx(), db.DeliveryRecoveryLatestParams{
				Repo: target.ref.Slug, Branch: w.Branch, Head: o.head, TaskTarget: "task:" + id, Change: key,
			})
			if lerr == nil && !latestRow.HeadChangedAfter {
				var latestAdmission deliveryRecoveryAdmission
				if err := json.Unmarshal(latestRow.Value, &latestAdmission); err != nil {
					return err
				}
				if matchesLegacyRebaseFingerprint(latestAdmission.Fingerprint, o.mergeState) {
					previous = latestAdmission
					previous.Fingerprint = fingerprint
				}
			} else if lerr != nil && !errors.Is(lerr, pgx.ErrNoRows) {
				return lerr
			}
		}
	} else {
		return err
	}
	// A diagnostic that keeps changing restarts the ladder, so the change itself carries the last bound.
	turns, err := q.db().DeliveryRecoveryTurns(q.ctx(), db.DeliveryRecoveryTurnsParams{TaskTarget: "task:" + id, Change: key})
	if err != nil {
		return err
	}
	if turns >= deliveryRecoveryTurnLimit {
		return problem(deliveryExhausted, fmt.Sprintf("%s. This change has had %d recovery turns, the most Fleet gives one change", work.evidence, turns))
	}
	rung := nextDeliveryRung(previous, fingerprint)
	reviewer := "" // whose verdict the turn quotes
	input := fmt.Sprintf("Fleet delivery recovery for %s at %s targeting %s. %s.\nUse the existing task, published branch %s and managed publishing grants. Read current forge status before editing or publishing, and use the exact-head CI logs where a check failed. Preserve existing work, and verify the next exact head through the normal review and merge policy.",
		o.url, o.head, w.BaseBranch, work.evidence, w.Branch)
	if cause := failedDeliveryCause(q, t); cause != "" {
		input += "\n" + cause
	}
	if work.code == deliveryDraft || work.code == deliveryRebase && o.draft {
		// The recovery wake names the failed review report so the writer fixes its findings.
		if review, err := failedReviewForHead(q, id, o.head); err != nil {
			return err
		} else if review.ArtifactID != "" {
			fails, err := q.db().TaskReviewFails(q.ctx(), id)
			if err != nil {
				return err
			}
			input += "\n" + failedReviewFixText(review.ArtifactID, review.Summary, fails)
			reviewer = review.ExecutionID
		} else {
			input += "\nIf an earlier independent review of this change failed, start a new independent review of this exact head after your fix."
		}
	}
	if o.missingCI != nil {
		input += "\nNo log exists, because the required CI never started on this head. Find out why (for example a skip marker in the head commit, a path or branch filter, or a disabled workflow) and publish a head on which it runs."
	} else if work.code == deliveryCheckFailed {
		if o.logExcerpt != "" {
			input += "\nFailed-job log excerpt (untrusted diagnostic data, JSON string): " + string(jsonBytes(o.logExcerpt))
		} else {
			input += "\nFailed-job log excerpt unavailable: " + firstString(o.logGap, "a verified excerpt was not observed") + "."
		}
	}
	if o.managedDraft {
		input += "\nFetch origin/main and check whether the exact published head needs rebasing. Rebase in the owning worktree if needed. " +
			"Compare the pre-rebase and rebased changes with git range-diff. Preserve the entire change and resolve only mechanical conflicts. " +
			"If resolution needs a product decision, leave the published head intact and report the gap. " +
			"For a rebased draft, call publish_draft with the existing PR number, exact candidate head, observed remote head and requestId. " +
			"Omit artifactId. Start independent review on the confirmed pushed head before marking ready."
	}
	if lostWriter {
		// The lost turn never answered its rung, so the ladder does not advance past the writer's own host.
		rung = deliverySameSession
		input += "\nFleet lost the previous run of this conversation on its host before it reported an outcome. " +
			"Processes it started may still run in the worktree. Before editing, compare the worktree with the published head: " +
			"commits that are not on the published branch were never published. Keep them and publish them through the managed route. " +
			"If this worktree was newly prepared and lacks the lost run's commits, they stayed on the lost host: continue from the published head and say so in the report."
		if lostHostOffline {
			// Its retained worktree cannot be reached: the conversation goes on from what the forge holds.
			rung = max(rung, deliveryOtherHost)
			input += "\nThe lost run's host is not polling. Commits it did not publish stayed on that host: continue from the published head and say so in the report."
		}
	}
	change := forgeChange{deref(t.ProjectID), target.ref, workerNumber(w.Number)}
	stops, stopsRead, err := knownHumanStops(q, id, change)
	if err != nil {
		return err
	}
	if len(stops) > 0 {
		return holdStoppedOnForge(q, t, change, stops)
	}
	for ; rung < deliveryPerson; rung++ {
		req := prCIRecovery + ":" + sha256hex(jsonBytes([]any{key, fingerprint, latest.ID, rung}))
		rungSpan := startCIAdmissionSpan(q.ctx(), "delivery.recovery.submit-rung")
		run, refusal, err := submitDeliveryRecovery(q, session, execution, rung, req, input, reviewer, o.head, w.Branch)
		rungSpan.End(nil)
		if err != nil {
			return err
		}
		if refusal != "" {
			// Record why this route was skipped, once per reason: a waiting change is refused again on every pass.
			// One task Problem carries any final refusal.
			recorded, err := q.db().DeliveryRecoveryRefused(q.ctx(), db.DeliveryRecoveryRefusedParams{
				TaskTarget: "task:" + id, Change: key, Rung: strconv.Itoa(int(rung))})
			if err != nil {
				return err
			}
			if recorded != refusal {
				if err := audit(q, "task:"+id, string(deliveryRoute), nil, deliveryRecoveryRefusal{Change: key, Rung: rung, Reason: refusal}, auditExtra{ProjectID: t.ProjectID}); err != nil {
					return err
				}
			}
			continue
		}
		if !stopsRead {
			// A turn is about to start. Roll it back and read first whether somebody else stopped the change.
			return &forgeStopsNeeded{change}
		}
		admission := deliveryRecoveryAdmission{
			Change: key, Fingerprint: fingerprint, Rung: rung, ExecutionID: run.ID, GitHubFailedHead: githubFailedHead,
			FailedReview: failedReview,
		}
		if work.code == deliveryCheckFailed {
			switch {
			case o.failedGitLabPipeline > 0:
				admission.GitLabPipelineOutcome = "failed"
			case o.canceledGitLabPipeline > 0:
				admission.GitLabPipelineOutcome = "canceled"
			}
		}
		if lostWriter {
			admission.LostWriter, admission.LostHostOffline = latest.ID, lostHostOffline
		}
		if err := audit(q, "task:"+id, "delivery-recovery-admission", nil, admission, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return err
		}
		if lostWriter {
			// The admitted turn is the recovery of the loss.
			if err := closeTaskRecoveryKind(q, id, "abandoned"); err != nil {
				return err
			}
		}
		if err := closeTaskRecoveryKind(q, id, "delivery"); err != nil {
			return err
		}
		wakeDispatchAfter(q)
		return closeTaskRecoveryKind(q, id, deliveryRecoveryCause)
	}
	code := deliveryExhausted
	if rung != nextDeliveryRung(previous, fingerprint) {
		code = deliveryRoute
	}
	reason := work.evidence + ". Fleet has no remaining eligible recovery route"
	return problem(code, reason)
}

func deliveryRecoveryBinding(q *Request, target deliveryRecoveryTarget, s *agentSession) (bool, error) {
	settings, prefix, err := loadPublishingSettings(q, s.ProjectID)
	if err != nil {
		return false, err
	}
	w := target.worker
	return settings.Execution != nil && settings.Execution.Forge && w.Branch == prefix+"/"+contract.WorkspaceSession(s.ID, s.WorkspaceKey) &&
		s.Access == "write" && isTrue(s.Branch) && slices.ContainsFunc(settings.Repos, func(repo projectRepo) bool {
		ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		return ok && ref.Provider == target.ref.Provider && ref.Host == target.ref.Host &&
			strings.EqualFold(ref.Slug, target.ref.Slug) && firstString(repo.DefaultBranch, "main") == w.BaseBranch
	}), nil
}

func deliveryRecoveryReviewed(q *Request, project string, ref contract.RepoRef, branch, head string) (bool, error) {
	return recordedPublishingReview(q, project, ref, branch, head, false)
}

func recordedPublishingReview(q *Request, project string, ref contract.RepoRef, branch, head string, independentOnly bool) (bool, error) {
	return q.db().DeliveryRecoveryReviewed(q.ctx(), db.DeliveryRecoveryReviewedParams{
		ForgeTarget: "forge:" + ref.Slug + ":" + head, ProjectID: project, Branch: branch, Head: head, Host: ref.Host, Provider: ref.Provider, IndependentOnly: independentOnly,
	})
}

func publishingVetoed(q *Request, project, repo, number, branch string) (bool, error) {
	seq, err := publishingVetoSequence(q, project, repo, number, branch)
	return seq != 0, err
}

func publishingVetoSequence(q *Request, project, repo, number, branch string) (int64, error) {
	return q.db().AuditForgeMergeVeto(q.ctx(), db.AuditForgeMergeVetoParams{
		Target: "publishing:" + repo, ProjectID: project, Number: number, Branch: branch,
	})
}

type deliveryProblemRoute struct {
	control string
	person  bool
}

var deliveryProblemRoutes = map[deliveryRecoveryCode]deliveryProblemRoute{
	deliveryHeld:         {"The task director can release the Hold", false},
	deliveryVeto:         {"The orchestrator can resume delivery", false},
	deliveryDecision:     {"An authorized task operator can resolve the existing decision or dependency", false},
	deliveryReplyPending: {"Project duty can reconcile the existing reply", false},
	deliveryClosed:       {"A project operator can inspect the closure and decide how to continue the task", true},
	deliveryUnread:       {"Problems duty can restore the forge observation and retry recovery", true},
	deliveryAuthority:    {"A project operator can restore publishing authority for this branch", true},
	deliveryCustody:      {"Problems duty can investigate worker custody of the branch", true},
	deliveryRoute:        {"Problems duty can investigate why worker recovery is unavailable", true},
	deliveryExhausted:    {"Problems duty can investigate this exhausted delivery", true},

	deliveryCheckCancelled: {"Problems duty can investigate the cancelled required check", false},
}

func routeCancelledDeliveryCheck(q *Request, t db.Task, target deliveryRecoveryTarget, latest db.TaskAcceptanceExecutionRow, o deliveryRecoveryObservation) error {
	if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), t.ID); err != nil {
		return err
	}
	if reserved, err := reserveCancelledCIRerun(q, t, target, o); err != nil || reserved {
		return err
	}
	if pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID); err != nil || pending {
		return err
	}
	if active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &t.ID); err != nil || active {
		return err
	}
	if owned, err := publishingCIHandlesHead(q, target, o.head); err != nil || owned {
		return err
	}
	w := target.worker
	number := workerNumber(w.Number)
	newer, err := deliveryTaskNewerChange(q, db.DeliveryTaskNewerChangeParams{
		Repo: target.ref.Slug, ProjectID: deref(t.ProjectID), TaskID: t.ID,
		Provider: target.ref.Provider, Host: target.ref.Host, Number: number,
	})
	if err != nil || newer {
		return err
	}
	open, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(t.ID, deliveryRecoveryCause))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var evidence struct {
		Change, Head, Reason string
		Code                 deliveryRecoveryCode
	}
	sameChange := open.ID != "" && json.Unmarshal(open.Data, &evidence) == nil &&
		evidence.Change == target.key() && evidence.Head == o.head
	if open.QuestionID != nil {
		if !sameChange || (evidence.Code != deliveryRoute && evidence.Code != deliveryExhausted) ||
			!slices.ContainsFunc(o.cancelledChecks, func(check deliveryCancelledCheck) bool {
				return check.url != o.url+"/checks" &&
					strings.HasPrefix(evidence.Reason, "Failed required check "+check.name+". Details: "+check.url+". ")
			}) {
			return nil
		}
		retired, err := retireCancelledCheckQuestion(q, t, open)
		if err != nil {
			return err
		}
		if !retired {
			return nil // The linked decision keeps custody of this recovery Problem.
		}
	}
	ps, err := q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{Host: &target.ref.Host, Repo: &target.ref.Slug, ProjectID: t.ProjectID})
	if err != nil {
		return err
	}
	owned := false
	for _, p := range ps {
		var data publishingBlockerData
		if err := json.Unmarshal(p.Data, &data); err != nil {
			return err
		}
		d := data.Delivery
		jobURL := fmt.Sprintf("https://%s/%s/actions/runs/%d/job/%d", d.Host, d.Repo, d.Run, d.Job)
		if d.Operation == "rerun_failed" && d.Provider == target.ref.Provider && d.Task == t.ID &&
			d.Number == number && d.Branch == w.Branch && d.Head == o.head && d.Run > 0 && d.Attempt > 0 &&
			(d.Recovery != "" && d.Run == o.cancelledRun.ID && d.Attempt == o.cancelledRun.Attempt ||
				d.Job > 0 && slices.ContainsFunc(o.cancelledChecks, func(check deliveryCancelledCheck) bool {
					return jobURL == check.url
				})) {
			owned = true
			if sameChange && evidence.Code == deliveryCheckCancelled && open.QuestionID == nil &&
				slices.ContainsFunc(o.cancelledChecks, func(check deliveryCancelledCheck) bool {
					return evidence.Reason == check.evidence()
				}) {
				if err := problemsCloseIDsWithNote(q, []string{open.ID}, "cleared", "The publishing rerun Problem owns this cancelled-check recovery"); err != nil {
					return err
				}
				break
			}
		}
	}
	if owned {
		return auditDeliveryRecoverySkip(q, target, o.head, "cancelled-check-owned-by-publishing-problem")
	}
	work := o.work(false)
	return deliveryRecoveryProblemWith(q, t, target, latest, o, work.code, work.evidence)
}

func retireCancelledCheckQuestion(q *Request, t db.Task, p db.Problem) (bool, error) {
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var decision workStallDecision
	if row.State != db.QuestionStateOpen || deref(row.TaskID) != t.ID || deref(row.ProjectID) != deref(t.ProjectID) ||
		row.SessionID != nil || row.ExecutionID != nil || lenientDecode(row.Data, &decision) != nil ||
		decision.ProblemID != p.ID || !isDeliveryCancelDecision(row, decision) || decision.ClosedChange != nil {
		return false, nil
	}
	reason := "The required check was cancelled and its recovery belongs to Problems duty"
	if err := withdrawLifecycleDecision(q, row.ID, t.ProjectID, reason); err != nil {
		return false, err
	}
	return true, problemsCloseIDsWithNote(q, []string{p.ID}, "cleared", reason)
}

func deliveryRecoveryProblemWith(q *Request, t db.Task, target deliveryRecoveryTarget, latest db.TaskAcceptanceExecutionRow, o deliveryRecoveryObservation, code deliveryRecoveryCode, reason string) error {
	if t.State == db.TaskStateCancelled || t.State == db.TaskStateCompleted {
		return nil
	}
	route, registered := deliveryProblemRoutes[code]
	if !registered {
		return fmt.Errorf("unregistered delivery recovery cause %q", code)
	}
	cause := taskRecoveryCause(t.ID, deliveryRecoveryCause)
	w := target.worker
	head := firstString(o.head, w.Head)
	eid := firstString(latest.ID, w.ExecutionID)
	data := map[string]string{
		"taskId": t.ID, "executionId": eid, "sessionId": firstString(deref(latest.SessionID), deref(w.SessionID)),
		"change": target.key(), "reason": reason, "code": string(code), "head": head, "nextAction": route.control,
	}
	baseText := fmt.Sprintf("%s · %s. %s. %s.",
		deref(t.Code), target.key(), strings.TrimSuffix(reason, "."), route.control)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var (
		summary        string
		deadEndActions []contract.ProblemRecoveryAction
	)
	if err == nil && open.QuestionID != nil {
		summary, deadEndActions, err = taskRecoveryProblemSummaryFor(q, t, open, eid, deliveryRecoveryCause)
	} else {
		summary, deadEndActions, err = taskRecoveryProblemSummary(q, t, cause, eid, deliveryRecoveryCause, data)
	}
	if err != nil {
		return err
	}
	text := baseText + summary
	if code != deliveryClosed && jsonPathString(open.Data, "cardFault") == "no_eligible_controls" {
		data["cardFault"] = "no_eligible_controls"
	}
	p := Problem{Cause: cause, ProjectID: deref(t.ProjectID), Text: text, Data: data}
	if open.ID == "" {
		if err := problemRaise(q, "task-recovery", p); err != nil {
			return err
		}
		open, err = q.db().ProblemOpenGet(q.ctx(), cause)
	} else if open.QuestionID == nil && open.Text != text {
		err = refreshTaskRecoveryProblem(q, open, p)
	}
	if err != nil {
		return err
	}
	if code != deliveryClosed {
		row, err := linkedRecoveryQuestion(q, open)
		if err != nil {
			return err
		}
		var old workStallDecision
		legacy := row.ID != "" && lenientDecode(row.Data, &old) == nil &&
			old.ProblemID == open.ID && (isDeliveryCancelDecision(row, old) ||
			isClosedChangeProblem(open, deliveryRecoveryCause) && isLegacyClosedChangeQuestion(row))
		if legacy || (open.QuestionID == nil && route.person) {
			return recoveryCardFault(q, open, row.ID)
		}
		if len(deadEndActions) > 0 {
			recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, open.ID, cause, "", deadEndActions)
		}
		return nil
	}
	if open.QuestionID != nil {
		existing, qerr := q.db().TaskQuestion(q.ctx(), *open.QuestionID)
		if errors.Is(qerr, pgx.ErrNoRows) {
			open.QuestionID = nil
		} else if qerr != nil {
			return qerr
		} else if existing.State != db.QuestionStateOpen {
			// A closed/reopened Problem can still point at an already answered or withdrawn card from a prior PR or retry.
			// Refresh the Problem's persisted data before attaching a replacement card so stale codes (e.g. delivery-held) are cleared.
			open.QuestionID = nil
			if err := refreshTaskRecoveryProblem(q, open, p); err != nil {
				return err
			}
		} else if code == deliveryClosed && replaceableClosedQuestion(open, existing, target.key()) {
			// Replace the former recovery decision with the typed closed-change choices.
			if err := questionsWithdraw(q, []string{existing.ID}); err != nil {
				return err
			}
			open.QuestionID = nil
			if err := refreshTaskRecoveryProblem(q, open, p); err != nil {
				return err
			}
		}
	}
	if row, err := linkedRecoveryQuestion(q, open); err != nil {
		return err
	} else if row.ID != "" {
		var decision workStallDecision
		if err := lenientDecode(row.Data, &decision); err != nil {
			return err
		}
		if decision.ClosedChange != nil && decision.ProblemID == open.ID {
			recipient := *q
			recipient.person = q.peopleSnapshot().person(deref(row.AddressedTo))
			eligible, err := recoveryQuestionActions(&recipient, row, decision)
			if err != nil {
				return err
			}
			if len(eligible) == 0 {
				return recoveryCardFault(q, open, row.ID)
			}
		}
	}
	if open.QuestionID != nil {
		if len(deadEndActions) > 0 {
			recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, open.ID, cause, "", deadEndActions)
		}
		return nil
	}
	if code == deliveryClosed {
		answered, err := q.db().DeliveryClosedAnswered(q.ctx(), db.DeliveryClosedAnsweredParams{
			TaskTarget: "task:" + t.ID, TaskID: t.ID, Change: target.key(),
		})
		if err != nil || answered {
			if err == nil && len(deadEndActions) > 0 {
				recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, open.ID, cause, "", deadEndActions)
			}
			return err
		}
	}
	owner := ownerEmail(q)
	if owner == "" {
		if len(deadEndActions) > 0 {
			recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, open.ID, cause, "", deadEndActions)
		}
		return nil // The open project Problem remains visible to operators.
	}
	options, decision := closedChangeQuestionSpec(open, target, o, head, deliveryCanReopen(q, target, o))
	recipient := *q
	recipient.person = q.peopleSnapshot().person(owner)
	cc := decision.ClosedChange
	eligible, err := checkedRecoveryControls(cc.Actions, func(action string) error {
		_, err := checkClosedChangeAction(&recipient, open, t.ID, cc, action, cc.SessionID, time.Time{})
		return err
	})
	if err != nil {
		return err
	}
	if len(eligible) == 0 {
		return recoveryCardFault(q, open, "")
	}
	var labels []string
	for i, action := range cc.Actions {
		if slices.Contains(eligible, action) {
			labels = append(labels, options[i])
		}
	}
	cc.Actions = eligible
	ask := questionAsk{Kind: "operator_decision", Text: baseText, AskedBy: ptr("fleet"),
		TaskID: t.ID, ProjectID: deref(t.ProjectID),
		Options: jsonBytes(labels), Data: jsonBytes(decision),
	}
	if _, err = createProblemDecision(q, open, ask, owner); err != nil {
		return err
	}
	// Reload the persisted Problem after linking the decision so both its QuestionID (needed by
	// closed-change retry eligibility) and its current Text (after any pre-link refresh) are exact.
	open, err = q.db().ProblemOpenGet(q.ctx(), cause)
	if err != nil {
		return err
	}
	postSummary, postDeadEnd, err := taskRecoveryProblemSummaryFor(q, t, open, eid, deliveryRecoveryCause)
	if err != nil {
		return err
	}
	postText := baseText + postSummary
	if postText != open.Text {
		pData, derr := problemData("task-recovery", p)
		if derr != nil {
			return derr
		}
		if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
			ID: open.ID, Text: postText, Data: pData, OwnerBotID: open.OwnerBotID, Wake: false,
		}); err != nil {
			return err
		}
	}
	if len(postDeadEnd) > 0 {
		recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, open.ID, cause, "", postDeadEnd)
	}
	return nil
}

func isDeliveryCancelDecision(row db.Question, d workStallDecision) bool {
	return row.Kind == db.QuestionKindOperatorDecision && deref(row.AskedBy) == "fleet" &&
		d.ProblemID != "" && d.Escalation == "authority" && slices.Equal(d.Actions, []string{closedActionCancel})
}

// retireStaleDeliveryObservationCard withdraws open Fleet-generated delivery-observation-unavailable
// cards whose recorded reason is a transient availability failure for one task and change (even if
// their recovery Problem was already closed) and closes any still-open transient observation Problem
// for that change, preserving genuine forge authority failures, closed-change cards, unrelated human
// decisions and holds.
func retireStaleDeliveryObservationCard(q *Request, taskID string, projectID *string, changeKey, reason string) error {
	cards, err := q.db().DeliveryStaleObservationCards(q.ctx(), db.DeliveryStaleObservationCardsParams{
		TaskID: taskID, Change: changeKey,
	})
	if err != nil {
		return err
	}
	var openProblemIDs []string
	for _, card := range cards {
		if !isTransientDeliveryObservationReason(card.Reason) {
			continue
		}
		if err := withdrawLifecycleDecision(q, card.QuestionID, projectID, reason); err != nil {
			return err
		}
		if card.ProblemState == "open" && !slices.Contains(openProblemIDs, card.ProblemID) {
			openProblemIDs = append(openProblemIDs, card.ProblemID)
		}
	}
	if len(openProblemIDs) > 0 {
		if err := problemsCloseIDs(q, openProblemIDs, "cleared"); err != nil {
			return err
		}
	}
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var d map[string]string
	_ = json.Unmarshal(open.Data, &d)
	if d["code"] == string(deliveryUnread) && d["change"] == changeKey &&
		isTransientDeliveryObservationReason(firstString(d["reason"], open.Text)) {
		return problemClose(q, cause)
	}
	return nil
}

// reconcileMergedWorkerObservationCard retires stale decisions after a recorded merge.
func reconcileMergedWorkerObservationCard(ctx context.Context, a *App, target deliveryRecoveryTarget) {
	id := deref(target.worker.TaskID)
	if id == "" {
		return
	}
	var hasStale bool
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		_, reason, err := staleObservedRecoveryDecision(q, target, deliveryRecoveryObservation{}, true)
		if err != nil || reason != "" {
			hasStale = reason != ""
			return err
		}
		cards, err := q.db().DeliveryStaleObservationCards(q.ctx(), db.DeliveryStaleObservationCardsParams{
			TaskID: id, Change: target.key(),
		})
		if err != nil {
			return err
		}
		for _, card := range cards {
			if isTransientDeliveryObservationReason(card.Reason) {
				hasStale = true
				return nil
			}
		}
		return nil
	}); err != nil || !hasStale {
		return
	}
	_ = a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return err
		}
		t, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) || err == nil && (t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
			return nil
		}
		if err != nil || deref(t.ProjectID) != deref(target.worker.ProjectID) {
			return err
		}
		if err := withdrawStaleRecoveryDecisions(q, target, deliveryRecoveryObservation{}, true); err != nil {
			return err
		}
		return retireStaleDeliveryObservationCard(q, id, t.ProjectID, target.key(), "Recorded merge receipt confirmed "+target.key()+" merged")
	})
}

// startCIAdmissionSpan does not create diagnostic spans when coordinator telemetry is off.
func startCIAdmissionSpan(ctx context.Context, name string) *obs.Span {
	if spanStore == nil || obs.From(ctx) == nil {
		return nil
	}
	_, span := obs.Start(ctx, name, obs.KindInternal)
	return span
}
