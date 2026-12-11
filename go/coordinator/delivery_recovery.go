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

	"github.com/jackc/pgx/v5"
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
	Change      string               `json:"change"`
	Fingerprint string               `json:"fingerprint"`
	Rung        deliveryRecoveryRung `json:"rung"`
	ExecutionID string               `json:"executionId"`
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
	sole         bool              // the task's only open change in this repository
	latestChange bool              // the task's newest published change in this repository
	evidence     *deliverySnapRepo // qualified evidence from this poll, before its snapshot is stored
}

func (t deliveryRecoveryTarget) key() string {
	return t.ref.Provider + ":" + t.ref.Host + "/" + t.ref.Slug + "#" + t.worker.Number
}

type deliveryRecoveryObservation struct {
	head, url, mergeState string
	baseBranch            string
	base                  baseStateObservation
	draft, rebase         bool
	closed, merged        bool
	branchPresent         bool
	branchErr             error
	running, queued       bool
	check, firstLine      string
	checkURL              string
	cancelledChecks       []deliveryCancelledCheck
	readAt                time.Time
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

func (o deliveryRecoveryObservation) work(reviewed bool) deliveryRecoveryWork {
	switch {
	case o.base.Class == baseStateConflict:
		evidence := formatBaseAdvice(o.base, o.baseBranch, false)
		if o.draft {
			evidence = "draft; " + evidence
		}
		return deliveryRecoveryWork{code: deliveryRebase, evidence: evidence}
	case o.draft:
		return deliveryRecoveryWork{code: deliveryDraft, evidence: "The change is still a draft"}
	case o.rebase || o.base.Class == baseStateBehind:
		if advice := formatBaseAdvice(o.base, o.baseBranch, forgeRequiresUpToDate(o.base)); advice != "" {
			return deliveryRecoveryWork{code: deliveryRebase, evidence: advice}
		}
		return deliveryRecoveryWork{code: deliveryRebase, evidence: "The forge reports " + o.mergeState}
	case len(o.cancelledChecks) > 0:
		return deliveryRecoveryWork{code: deliveryCheckCancelled, evidence: o.cancelledChecks[0].evidence()}
	case o.check != "":
		return deliveryRecoveryWork{code: deliveryCheckFailed, evidence: o.failedCheckEvidence()}
	case o.running || o.queued:
		return deliveryRecoveryWork{}
	case !reviewed:
		return deliveryRecoveryWork{code: deliveryReview, evidence: "Arrange exact-head review through the project's review route and record the verified result"}
	default:
		return deliveryRecoveryWork{code: deliveryMerge, evidence: "No merge is in flight. Forge state: " + o.mergeState}
	}
}

func (o deliveryRecoveryObservation) failedCheckEvidence() string {
	return "Failed required check " + o.check + ". Details: " + o.checkURL
}

func (o deliveryRecoveryObservation) fingerprint(code deliveryRecoveryCode) string {
	switch code {
	case deliveryCheckFailed:
		return sha256hex(jsonBytes([]string{string(code), o.check, deliveryFailureVolatile.ReplaceAllString(o.firstLine, "#")}))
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
	deliveryCIWorkerPassWithEvidence(ctx, a, ref, projects, queue, read, nil, nil)
}

func deliveryCIWorkerPassWithEvidence(ctx context.Context, a *App, ref contract.RepoRef, projects []string, queue []int64, read deliveryRecoveryRead, evidence *deliverySnapRepo, previous map[int64]deliveryRevision) {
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
		if evidence != nil {
			number := workerNumber(worker.Number)
			prior, listed := previous[number], evidence.CI.Changes[number]
			// Keep newer observations over cached list entries. An omitted open request
			// supplies no open evidence, while a known closure survives omission.
			if prior.Closed && !prior.ObservedAt.IsZero() && !prior.ObservedAt.Before(listed.ObservedAt) ||
				listed.Head != "" && prior.ObservedAt.After(listed.ObservedAt) {
				evidence.CI.Changes[number] = prior
			}
		}
		target := deliveryRecoveryTarget{ref: ref, worker: worker, sole: changes[tid] == 1, latestChange: latestChange, evidence: evidence}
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
	task := "task:" + deref(target.worker.TaskID)
	project := target.worker.ProjectID
	value := map[string]string{"change": target.key(), "head": firstString(head, target.worker.Head), "reason": reason}
	recorded, err := q.db().DeliveryRecoverySkipRecorded(q.ctx(), db.DeliveryRecoverySkipRecordedParams{
		TaskTarget: task, ProjectID: deref(project), Skip: jsonBytes(value),
	})
	if err != nil || recorded {
		return err
	}
	return audit(q, task, "delivery-recovery-skip", nil, value, auditExtra{ProjectID: project, Reason: reason})
}

func recordDeliveryRecoverySkip(ctx context.Context, a *App, target deliveryRecoveryTarget, head, reason string) error {
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return auditDeliveryRecoverySkip(q, target, head, reason)
	})
}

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
	if pending {
		return recordDeliveryRecoverySkip(ctx, a, target, "", "pending-work-at-poll")
	}
	readProject := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		return read(ctx, deref(target.worker.ProjectID), tool, args)
	}
	o, err := observeDeliveryRecovery(ctx, target, queue, readProject)
	if target.evidence != nil && o.head != "" && !o.readAt.IsZero() {
		number := workerNumber(target.worker.Number)
		previous := target.evidence.CI.Changes[number]
		closed := o.closed || o.merged
		if !closed && o.base.Head == o.head && !o.readAt.After(previous.ObservedAt) &&
			(previous.Closed || previous.Head != o.head) {
			return recordDeliveryRecoverySkip(ctx, a, target, o.head, "open-observation-predates-revision")
		}
		if (closed || o.base.Head == o.head) && (o.readAt.After(previous.ObservedAt) || closed && o.readAt.Equal(previous.ObservedAt)) {
			target.evidence.CI.Changes[number] = deliveryRevision{
				Branch: target.worker.Branch, Head: o.head, Closed: closed, Merged: o.merged,
				ObservedAt: o.readAt, ManagedMerge: o.merged,
			}
		}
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
	return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return admitDeliveryCIWorker(q, target, o, err)
	})
}

// observeDeliveryRecovery reads the change on its forge. A GitHub pull request the delivery pass saw in a merge
// group run (queue) stays queued whatever the merge queue entry read found.
func observeDeliveryRecovery(ctx context.Context, target deliveryRecoveryTarget, queue []int64, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	if target.ref.Provider != "github" {
		return observeGitLabRecovery(ctx, target, read)
	}
	o, err := observeGitHubRecovery(ctx, target, read)
	number, _ := strconv.ParseInt(target.worker.Number, 10, 64)
	o.queued = o.queued || slices.Contains(queue, number)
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
	// GitHub records the base observation only after matching the open PR's
	// repository, branch and head. Subsequent check reads can fail independently.
	observedOpen := o.head != "" && o.base.Head == o.head
	retainedOpen := o.head == "" && readErr != nil && isForgeAuthorityObservationReason(readErr.Error())
	if target.ref == fleetDeliveryRepo && !o.closed && !o.merged && (observedOpen || retainedOpen) {
		head := firstString(o.head, w.Head)
		superseded, err := supersededRecoveryRevision(q, t, target.key(), w.Branch, head, retainedOpen, target.evidence)
		if err != nil {
			return err
		}
		if superseded {
			if err := clearSupersededRecovery(q, t, target.key(), head); err != nil {
				return err
			}
			return skip("change-superseded")
		}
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
	freshObserved := readErr == nil && !retainedUnread && o.head != "" && (o.readAt.IsZero() || latest.EndedAt == nil || !o.readAt.Before(*latest.EndedAt))
	if freshObserved {
		if err := retireStaleDeliveryObservationCard(q, id, t.ProjectID, target.key(), "Fresh forge observation succeeded for "+target.key()); err != nil {
			return err
		}
	}
	if len(o.cancelledChecks) > 0 && readErr == nil && !o.closed && !retainedUnread {
		if !freshObserved || o.running || o.queued {
			return skip("cancelled-check-observation-deferred")
		}
		return routeCancelledDeliveryCheck(q, t, target, latest, o)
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
	var ignoreLegacyClosedQID string
	if o.closed && readErr == nil {
		if qid, err := replaceableClosedQuestionID(q, id, target.key()); err != nil {
			return err
		} else {
			ignoreLegacyClosedQID = qid
		}
	}
	if err := recoveryControlReadyFor(q, t, latest, prCIRecovery, "retry", true, false, ignoreLegacyClosedQID); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
			if err != nil {
				return err
			}
			if pending {
				return skip("pending-work-at-admission")
			}
			return problem(deliveryDecision, refusal.Msg)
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
	if latest.EndedAt != nil && o.readAt.Before(*latest.EndedAt) {
		return skip("observation-predates-worker-completion")
	}
	if o.closed {
		return problem(deliveryClosed, "The forge closed this published change without a merge")
	}
	if o.head == "" {
		return problem(deliveryUnread, "Fleet could not establish the current published head")
	}
	reviewed, err := deliveryRecoveryReviewed(q, deref(t.ProjectID), target.ref, w.Branch, o.head)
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
	if target.ref.Provider == "github" && target.ref.Slug == githubPublicRepo {
		veto, err := q.db().AuditFleetRepublishVeto(q.ctx(), db.AuditFleetRepublishVetoParams{Number: w.Number, Branch: w.Branch})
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
	session, err := taskContinuationSession(q, t, execution)
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return problem(deliveryCustody, refusal.Msg)
		}
		return err
	}
	if allowed, err := deliveryRecoveryBinding(q, target, session); err != nil {
		return err
	} else if !allowed {
		return problem(deliveryAuthority, "A project operator must restore the published branch's repository, target or publishing grant")
	}
	key, fingerprint := target.key(), o.fingerprint(work.code)
	var previous deliveryRecoveryAdmission
	raw, err := q.db().DeliveryRecoveryLast(q.ctx(), db.DeliveryRecoveryLastParams{TaskTarget: "task:" + id, Change: key, Fingerprint: fingerprint})
	if err == nil {
		if err := json.Unmarshal(raw, &previous); err != nil {
			return err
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
	input := fmt.Sprintf("Fleet delivery recovery for %s at %s targeting %s. %s.\nUse the existing task, published branch %s and managed publishing grants. Read current forge status before editing or publishing, and use the exact-head CI logs where a check failed. Preserve existing work, and verify the next exact head through the normal review and merge policy.",
		o.url, o.head, w.BaseBranch, work.evidence, w.Branch)
	var refusals []string
	for ; rung < deliveryPerson; rung++ {
		req := prCIRecovery + ":" + sha256hex(jsonBytes([]any{key, fingerprint, latest.ID, rung}))
		run, refusal, err := submitDeliveryRecovery(q, session, execution, rung, req, input, o.head, w.Branch)
		if err != nil {
			return err
		}
		if refusal != "" {
			refusals = append(refusals, refusal)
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
		admission := deliveryRecoveryAdmission{Change: key, Fingerprint: fingerprint, Rung: rung, ExecutionID: run.ID}
		if err := audit(q, "task:"+id, "delivery-recovery-admission", nil, admission, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return err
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
	if len(refusals) > 0 {
		reason += ". " + strings.Join(refusals, ". ")
	}
	return problem(code, reason)
}

func deliveryRecoveryBinding(q *Request, target deliveryRecoveryTarget, s *agentSession) (bool, error) {
	settings, prefix, err := loadPublishingSettings(q, s.ProjectID)
	if err != nil {
		return false, err
	}
	w := target.worker
	return settings.Execution != nil && settings.Execution.Forge && w.Branch == prefix+"/"+s.ID &&
		s.Access == "write" && isTrue(s.Branch) && slices.ContainsFunc(settings.Repos, func(repo projectRepo) bool {
		ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		return ok && ref.Provider == target.ref.Provider && ref.Host == target.ref.Host &&
			strings.EqualFold(ref.Slug, target.ref.Slug) && firstString(repo.DefaultBranch, "main") == w.BaseBranch
	}), nil
}

func deliveryRecoveryReviewed(q *Request, project string, ref contract.RepoRef, branch, head string) (bool, error) {
	return q.db().DeliveryRecoveryReviewed(q.ctx(), db.DeliveryRecoveryReviewedParams{
		ForgeTarget: "forge:" + ref.Slug + ":" + head, ProjectID: project, Branch: branch, Head: head, Host: ref.Host, Provider: ref.Provider,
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
	deliveryUnread:       {"A project operator can restore the forge observation and retry the task", true},
	deliveryAuthority:    {"A project operator can restore publishing authority for this branch", true},
	deliveryCustody:      {"A project operator can restore an authorized worker's custody of the branch", true},
	deliveryRoute:        {"A project operator can restore an eligible worker route or take over the task", true},
	deliveryExhausted:    {"A project operator can take over this delivery", true},

	deliveryCheckCancelled: {"Problems duty can investigate the cancelled required check", false},
}

func routeCancelledDeliveryCheck(q *Request, t db.Task, target deliveryRecoveryTarget, latest db.TaskAcceptanceExecutionRow, o deliveryRecoveryObservation) error {
	if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), t.ID); err != nil {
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
			d.Number == number && d.Branch == w.Branch && d.Head == o.head && d.Run > 0 && d.Attempt > 0 && d.Job > 0 &&
			slices.ContainsFunc(o.cancelledChecks, func(check deliveryCancelledCheck) bool {
				return jobURL == check.url
			}) {
			owned = true
			if sameChange && evidence.Code == deliveryCheckCancelled && open.QuestionID == nil &&
				slices.ContainsFunc(o.cancelledChecks, func(check deliveryCancelledCheck) bool {
					return jobURL == check.url && evidence.Reason == check.evidence()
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

func deliveryRecoveryProblem(q *Request, t db.Task, target deliveryRecoveryTarget, head string, code deliveryRecoveryCode, reason string) error {
	return deliveryRecoveryProblemWith(q, t, target, db.TaskAcceptanceExecutionRow{}, deliveryRecoveryObservation{head: head}, code, reason)
}

func deliveryRecoveryProblemWith(q *Request, t db.Task, target deliveryRecoveryTarget, latest db.TaskAcceptanceExecutionRow, o deliveryRecoveryObservation, code deliveryRecoveryCode, reason string) error {
	if t.State == db.TaskStateCancelled {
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
	if code == deliveryDecision && open.QuestionID != nil {
		if err := addDeliveryCancelChoice(q, open, target.key()); err != nil {
			return err
		}
	}
	if !route.person {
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
	by := "fleet"
	ask := questionAsk{Kind: "operator_decision", Text: baseText,
		AskedBy: &by, TaskID: t.ID, ProjectID: deref(t.ProjectID), DirectToOwner: true,
		Options: jsonBytes([]string{closedChangeCancel}),
		Data:    jsonBytes(workStallDecision{ProblemID: open.ID, Problem: problemCode(open.Seq), Escalation: "authority", Actions: []string{closedActionCancel}}),
	}
	if code == deliveryClosed {
		canReopen := deliveryCanReopen(q, target, o)
		options, decision := closedChangeQuestionSpec(open, target, o, head, canReopen)
		ask.Options = jsonBytes(options)
		ask.Data = jsonBytes(decision)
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

func addDeliveryCancelChoice(q *Request, p db.Problem, change string) error {
	var evidence struct {
		Change string `json:"change"`
	}
	if json.Unmarshal(p.Data, &evidence) != nil || evidence.Change != change ||
		isClosedChangeProblem(p, deliveryRecoveryCause) {
		return nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !isLegacyClosedChangeQuestion(row) {
		return err
	}
	var d workStallDecision
	if lenientDecode(row.Data, &d) != nil || d.Escalation != "authority" || d.ProblemID != p.ID {
		return nil
	}
	d.Actions = []string{closedActionCancel}
	return q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
		ID: row.ID, Text: row.Text, Options: jsonBytes([]string{closedChangeCancel}), Data: jsonBytes(d),
	})
}

func checkDeliveryCancel(q *Request, row db.Question, d workStallDecision, lock bool) (db.Problem, error) {
	id := deref(row.TaskID)
	if lock {
		if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), id); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				err = errNotFound
			}
			return db.Problem{}, err
		}
	}
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if err != nil {
		return p, err
	}
	if id == "" || p.State != "open" || p.Source != "task-recovery" || deref(p.QuestionID) != row.ID ||
		p.Cause != taskRecoveryCause(id, deliveryRecoveryCause) {
		return p, fail(409, "The delivery recovery decision is no longer current")
	}
	t, err := taskRecoveryOperator(q, id)
	if err != nil {
		return p, err
	}
	if deref(t.ProjectID) != deref(p.ProjectID) || deref(t.ProjectID) != deref(row.ProjectID) ||
		(t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
		return p, fail(409, "The delivery recovery decision is no longer current")
	}
	var evidence struct {
		Change string `json:"change"`
		Head   string `json:"head"`
	}
	if err := json.Unmarshal(p.Data, &evidence); err != nil {
		return p, err
	}
	repository, numberText, _ := strings.Cut(evidence.Change, "#")
	provider, remote, _ := strings.Cut(repository, ":")
	host, repo, _ := strings.Cut(remote, "/")
	number := workerNumber(numberText)
	if provider == "" || host == "" || repo == "" || number <= 0 {
		return p, fail(409, "The delivery recovery decision has no verified change")
	}
	if provider == fleetDeliveryRepo.Provider && host == fleetDeliveryRepo.Host && repo == fleetDeliveryRepo.Slug {
		superseded, err := supersededRecoveryRevision(q, t, evidence.Change, "", evidence.Head, false, nil)
		if err != nil {
			return p, err
		}
		if superseded {
			return p, fail(409, "The installed delivery selection superseded this delivery decision")
		}
	}
	newer, err := deliveryTaskNewerChange(q, db.DeliveryTaskNewerChangeParams{
		Repo: repo, ProjectID: deref(t.ProjectID), TaskID: id, Provider: provider, Host: host, Number: number,
	})
	if err != nil {
		return p, err
	}
	if newer {
		return p, fail(409, "A newer published change has superseded this delivery decision")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return p, err
	}
	return p, recoveryControlReadyFor(q, t, latest, prCIRecovery, closedActionCancel, lock, false, row.ID)
}

func applyDeliveryCancelAnswer(q *Request, row db.Question, d workStallDecision, answer string) error {
	if answer != closedChangeCancel || !slices.Contains(tgChoices(row.Options), answer) {
		return fail(400, "Choose the listed delivery recovery action")
	}
	p, err := checkDeliveryCancel(q, row, d, true)
	if err != nil {
		return err
	}
	if err := cancelTask(q, deref(row.TaskID)); err != nil {
		return err
	}
	return problemClose(q, p.Cause)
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

// reconcileMergedWorkerObservationCard retires an orphaned transient delivery-observation-unavailable
// card when the latest publishing receipt for the change already recorded state "merged".
func reconcileMergedWorkerObservationCard(ctx context.Context, a *App, target deliveryRecoveryTarget) {
	id := deref(target.worker.TaskID)
	if id == "" {
		return
	}
	var hasStale bool
	if err := a.store.Read(ctx, nil, func(q *Request) error {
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
		return retireStaleDeliveryObservationCard(q, id, t.ProjectID, target.key(), "Recorded merge receipt confirmed "+target.key()+" merged")
	})
}
