package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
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

type deliveryRecoveryTarget struct {
	ref               contract.RepoRef
	worker            db.DeliveryCIWorkersRow
	listedHead        string
	listedAt          time.Time
	openAt            time.Time
	closedAt          time.Time
	exactAt           time.Time
	proofHead         string
	proofAt           time.Time
	activeHead        string
	sole              bool // the task's only open change in this repository
	latestChange      bool // the task's newest published change in this repository
	checkSourceBranch bool
}

func (t deliveryRecoveryTarget) key() string {
	return t.ref.Provider + ":" + t.ref.Host + "/" + t.ref.Slug + "#" + t.worker.Number
}

func (t deliveryRecoveryTarget) supersedes(o deliveryRecoveryObservation) bool {
	return !o.stateReadAt.IsZero() && o.stateReadAt.Before(t.openAt) &&
		(o.closed || o.merged || o.head != t.listedHead)
}

func deliveryRecoveryPastMerge(stage contract.DeliveryStage) bool {
	switch stage {
	case contract.DeliveryStageMerged, contract.DeliveryStageReleasing, contract.DeliveryStageInstalling, contract.DeliveryStageInstalled:
		return true
	}
	return false
}

// Apply confirmed terminal evidence even if a terminal publishing receipt already
// removed the change from the open worker bindings.
func settleTerminalDeliveryRecovery(q *Request, task db.Task, pr deliveryMergedPR) error {
	if pr.Stage != "closed" && !deliveryRecoveryPastMerge(contract.DeliveryStage(pr.Stage)) {
		return nil
	}
	ref, ok := recoveryProofRef(pr)
	if !ok {
		return nil
	}
	return settleDeliveryRecoveryProblem(q, task, deliveryRecoveryTarget{
		ref: ref, worker: db.DeliveryCIWorkersRow{Number: strconv.FormatInt(pr.Number, 10)},
	}, true, deliveryRecoveryPastMerge(contract.DeliveryStage(pr.Stage)))
}

func recoveryProofRef(pr deliveryMergedPR) (contract.RepoRef, bool) {
	u, err := url.Parse(pr.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || pr.Number <= 0 {
		return contract.RepoRef{}, false
	}
	ref := contract.RepoRef{Provider: "github", Host: u.Hostname(), Slug: pr.Repo}
	if strings.Contains(u.Path, "/-/merge_requests/") {
		ref.Provider = "gitlab"
	}
	return ref, strings.EqualFold(pr.URL, publishingGCURL(ref, pr.Number))
}

type deliveryRecoveryObservation struct {
	head, url, mergeState string
	baseBranch            string
	base                  baseStateObservation
	draft, rebase         bool
	open, closed, merged  bool
	headMoved             bool
	branchPresent         bool
	branchErr             error
	running, queued       bool
	activityUnknown       bool
	check, firstLine      string
	checkURL              string
	readAt, idleReadAt    time.Time
	activeAt              time.Time
	stateReadAt           time.Time
}

func (o deliveryRecoveryObservation) revisionReadAt() time.Time {
	if !o.stateReadAt.IsZero() {
		return o.stateReadAt
	}
	return o.readAt
}

type deliveryQueueHead struct {
	number int64
	head   string
}

// A queue ref identifies the request. Its generated merge commit's second
// parent identifies the source head, as in the queue's CI reuse check.
func githubQueueHead(run ghRun) (deliveryQueueHead, bool) {
	if run.Event != "merge_group" || !validCommitSHA(run.QueueSourceHead) {
		return deliveryQueueHead{}, false
	}
	match := queueBranch.FindStringSubmatch(run.Branch)
	if match == nil {
		return deliveryQueueHead{}, false
	}
	number := workerNumber(match[1])
	return deliveryQueueHead{number, run.QueueSourceHead}, number > 0
}

func githubResolveQueueHeads(ctx context.Context, runs []ghRun, read gitLabDeliveryRead) {
	heads := map[string]string{}
	for i := range runs {
		run := &runs[i]
		if run.Event != "merge_group" || !validCommitSHA(run.HeadSHA) || !queueBranch.MatchString(run.Branch) {
			continue
		}
		head, readBefore := heads[run.HeadSHA]
		if !readBefore {
			var commit struct {
				SHA     string
				Parents []struct{ SHA string }
			}
			err := readGitLabDelivery(ctx, read, "delivery_queue_commit", map[string]string{"sha": run.HeadSHA}, &commit)
			if err == nil && commit.SHA == run.HeadSHA && len(commit.Parents) == 2 && validCommitSHA(commit.Parents[1].SHA) {
				head = commit.Parents[1].SHA
			}
			heads[run.HeadSHA] = head
		}
		run.QueueSourceHead = head
	}
}

type deliveryRecoveryActivity struct {
	mergeQueue    map[deliveryQueueHead]bool
	pipelineHeads map[deliveryQueueHead]bool
	pipelineRefs  map[string]bool
	workflowHeads map[string]bool
	confirmIdle   func(context.Context, contract.DeliveryItem, bool) deliveryActivityEnd
	observeBranch deliveryRecoveryRead
}

func (activity deliveryRecoveryActivity) active(item contract.DeliveryItem, head string) bool {
	branch := deref(item.Branch)
	return activity.mergeQueue[deliveryQueueHead{item.Number, head}] ||
		activity.gitLabRunning(item.Number, branch, head) || activity.workflowHeads[branch+":"+head]
}

func gitLabPipelineRefs(number int64, branch string) [5]string {
	mr := "refs/merge-requests/" + strconv.FormatInt(number, 10) + "/"
	return [5]string{branch, "refs/heads/" + branch, mr + "head", mr + "merge", mr + "train"}
}

func (activity deliveryRecoveryActivity) gitLabRunning(number int64, branch, head string) bool {
	if activity.pipelineHeads[deliveryQueueHead{number, head}] {
		return true
	}
	for _, ref := range gitLabPipelineRefs(number, branch) {
		if activity.pipelineRefs[ref+":"+head] {
			return true
		}
	}
	return false
}

func githubRecoveryActivity(runs []ghRun) deliveryRecoveryActivity {
	activity := deliveryRecoveryActivity{mergeQueue: map[deliveryQueueHead]bool{}, workflowHeads: map[string]bool{}}
	for _, run := range runs {
		if run.HeadSHA != "" && (run.Event == "pull_request" || run.Event == "workflow_dispatch") {
			activity.workflowHeads[run.Branch+":"+run.HeadSHA] = true
		}
		if key, ok := githubQueueHead(run); ok {
			activity.mergeQueue[key] = true
		}
	}
	return activity
}

func githubRecoveryActivitySince(running, queued []ghRun, runningAt, queuedAt, since time.Time) deliveryRecoveryActivity {
	var runs []ghRun
	if runningAt.After(since) {
		runs = append(runs, running...)
	}
	if queuedAt.After(since) {
		runs = append(runs, queued...)
	}
	return githubRecoveryActivity(runs)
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
	case o.check != "":
		return deliveryRecoveryWork{code: deliveryCheckFailed, evidence: "Failed required check " + o.check + ". Details: " + o.checkURL}
	case o.running || o.queued:
		return deliveryRecoveryWork{}
	case !reviewed:
		return deliveryRecoveryWork{code: deliveryReview, evidence: "Arrange exact-head review through the project's review route and record the verified result"}
	default:
		return deliveryRecoveryWork{code: deliveryMerge, evidence: "No merge is in flight. Forge state: " + o.mergeState}
	}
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

func deliveryCIWorkerPass(ctx context.Context, a *App, ref contract.RepoRef, projects []string, activity deliveryRecoveryActivity, open deliveryRecoveryOpenList, read deliveryRecoveryRead) deliveryRecoveryOpenList {
	open = open.withActivity(ctx, activity)
	var workers []db.DeliveryCIWorkersRow
	cause := "missing-binding"
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		workers, err = q.db().DeliveryCIWorkers(q.ctx(), db.DeliveryCIWorkersParams{
			Repo: ref.Slug, Provider: ref.Provider, Host: ref.Host, Projects: projects,
		})
		return err
	}); err != nil {
		log.Printf("delivery recovery bindings for %s: %v", ref.Slug, err)
		workers = nil
		cause = "binding-read-error"
	}
	var proofs map[string]recoveryOpenProof
	if read == nil || cause == "binding-read-error" {
		var err error
		proofs, err = deliveryRecoveryOpenProofs(ctx, a, ref, projects)
		if err != nil {
			log.Printf("delivery recovery %s retained proof: %v", ref.Slug, err)
		}
	}
	var terminalHeads map[int64]deliveryRecoveryIdle
	for _, worker := range workers {
		if worker.State != "merged" && (read != nil || worker.State != "closed" && !worker.Abandoned) {
			continue
		}
		target := open.target(ref, worker).withOpenProof(proofs[deliveryRecoveryHeadKey(worker)])
		var terminalCause string
		switch {
		case worker.State == "merged":
			terminalCause = "forge-merged"
		case read == nil && worker.Abandoned:
			terminalCause = "closed-change-abandoned"
		case read == nil && target.knownClosed():
			terminalCause = "forge-closed"
			if proofs == nil {
				terminalCause = "recovery-error"
			}
		}
		if terminalCause != "" {
			if err := target.skipPass(ctx, a, "", terminalCause); err != nil {
				log.Printf("delivery recovery %s: %v", target.key(), err)
			}
		}
		if terminalCause == "forge-merged" || terminalCause == "forge-closed" {
			number, at := workerNumber(worker.Number), recoveryBindingObservedAt(worker)
			if number > 0 && at.After(open.ClosedHeads[number].At) {
				if terminalHeads == nil {
					terminalHeads = maps.Clone(open.ClosedHeads)
					if terminalHeads == nil {
						terminalHeads = make(map[int64]deliveryRecoveryIdle)
					}
				}
				if at.After(terminalHeads[number].At) {
					terminalHeads[number] = deliveryRecoveryIdle{Head: worker.Head, At: at}
				}
			}
		}
	}
	if terminalHeads != nil {
		open.ClosedHeads = terminalHeads
	}
	open = open.withExactFacts(deliveryRecoveryBranchFacts(ctx, a, ref, projects, open, workers, activity))
	if (read == nil || cause == "binding-read-error") && len(open.ClosedHeads) > 0 {
		if err := deliveryRecoveryBranchSkips(ctx, a, ref, projects, open, workers, proofs, ""); err != nil {
			log.Printf("delivery recovery %s audit closed branch: %v", ref.Slug, err)
		}
	}
	if read == nil {
		tasks, err := deliveryRecoveryUnavailableSkips(ctx, a, ref, projects, open, workers, proofs, "missing-recovery-key")
		if err != nil {
			log.Printf("keyless delivery recovery %s: %v", ref.Slug, err)
		}
		if err == nil || len(tasks) > 0 {
			open.KeylessTasks = tasks
		}
		return open
	}
	if cause == "binding-read-error" {
		if _, err := deliveryRecoveryUnavailableSkips(ctx, a, ref, projects, open, nil, proofs, cause); err != nil {
			log.Printf("delivery recovery %s audit after failed binding read: %v", ref.Slug, err)
		}
		return open
	}
	if len(open.Items) > 0 {
		if err := deliveryRecoveryBranchSkips(ctx, a, ref, projects, open, workers, proofs, cause); err != nil {
			log.Printf("delivery recovery branch skips for %s: %v", ref.Slug, err)
		}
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
	// Bounded samples and failed reads preserve the last exact observation.
	exact := open.Exact
	for _, worker := range workers {
		tid := deref(worker.TaskID)
		latestChange := worker.Number == newestChange[tid].Number
		target := open.target(ref, worker)
		target.sole = changes[tid] == 1
		target.latestChange = latestChange
		target.checkSourceBranch = a.closedChangeReopen != nil
		if worker.State == "merged" {
			continue // The terminal receipt was audited before polling the open bindings.
		}
		if worker.Abandoned {
			if err := target.skipPass(ctx, a, "", "closed-change-abandoned"); err != nil {
				log.Printf("delivery recovery %s: %v", target.key(), err)
			}
			continue
		}
		if worker.State == "closed" && !latestChange {
			closeSupersededClosedChangeProblem(ctx, a, target)
			if err := target.skipPass(ctx, a, "", "closed-change-superseded"); err != nil {
				log.Printf("delivery recovery %s: %v", target.key(), err)
			}
			continue
		}
		key := deliveryRecoveryHeadKey(worker)
		previous := open.Exact[key]
		if previous.TaskID != "" && previous.Branch == worker.Branch {
			exact[key] = previous
		}
		observe := func(o deliveryRecoveryObservation, readErr error) {
			exact[key] = exact[key].observed(worker, o, readErr)
		}
		if err := deliveryCIWorkerPoll(ctx, a, target, activity, read, observe); err != nil {
			log.Printf("delivery recovery %s: %v", target.key(), err)
		}
	}
	return open.withExactFacts(exact)
}

func workerNumber(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func (fact deliveryRecoveryHead) observed(worker db.DeliveryCIWorkersRow, o deliveryRecoveryObservation, readErr error) deliveryRecoveryHead {
	fact.Branch, fact.TaskID = worker.Branch, deref(worker.TaskID)
	fact.ProjectID = deref(worker.ProjectID)
	fact.Busy = readErr != nil || o.running || o.queued || o.activityUnknown
	revisionAt := o.revisionReadAt()
	currentHead := o.head != "" && !revisionAt.IsZero() && !revisionAt.Before(fact.ReadAt)
	fact.IdleAt = time.Time{}
	if currentHead {
		changedHead := fact.Head != o.head
		fact.Head, fact.ReadAt = o.head, revisionAt
		if changedHead || o.open || o.closed || o.merged {
			fact.Open = o.open && !o.closed && !o.merged
			fact.Closed = o.closed || o.merged
		}
		if fact.Closed {
			fact.Busy = false
		}
		if changedHead || !fact.Open || !o.idleReadAt.IsZero() {
			fact.Active = false
			fact.ActiveAt = time.Time{}
		}
		fact.Active = fact.Open && (fact.Active || o.running || o.queued)
		if fact.Active && o.activeAt.After(fact.ActiveAt) {
			fact.ActiveAt = o.activeAt
		}
		if !o.idleReadAt.IsZero() && !fact.Busy && !o.closed && !o.merged {
			fact.IdleAt = o.readAt
			if o.idleReadAt.Before(fact.IdleAt) {
				fact.IdleAt = o.idleReadAt
			}
		}
	}
	return fact
}

func deliveryCIWorkerPoll(ctx context.Context, a *App, target deliveryRecoveryTarget, activity deliveryRecoveryActivity, read deliveryRecoveryRead, observe func(deliveryRecoveryObservation, error)) error {
	id := deref(target.worker.TaskID)
	var pending bool
	var pendingReopen *closedChangeRecord
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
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
		return errors.Join(err, target.skipPass(ctx, a, "", "recovery-error"))
	}
	if pending {
		return target.skipPass(ctx, a, "", "task-work-pending")
	}
	readProject := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
		return read(ctx, deref(target.worker.ProjectID), tool, args)
	}
	o, err := observeDeliveryRecovery(ctx, target, activity, readProject)
	// A newer exact state read can establish open custody again. Cached
	// check times and failed reads cannot override terminal state evidence.
	if pendingReopen == nil && !target.closedAt.IsZero() && o.stateReadAt.Before(target.closedAt) {
		if observe != nil {
			observe(deliveryRecoveryObservation{head: target.listedHead, closed: true, stateReadAt: target.closedAt}, nil)
		}
		return target.skipPass(ctx, a, "", "forge-closed")
	}
	// The exact cache can predate a newer open-list or exact open observation.
	// A superseded closure or head cannot authorize a decision or turn.
	if target.supersedes(o) {
		return target.skipPass(ctx, a, "", "forge-observation-superseded")
	}
	if observe != nil {
		observe(o, err)
	}
	target.exactAt = o.revisionReadAt()
	var deferred *providerPollDeferred
	if errors.As(err, &deferred) && pendingReopen == nil {
		return target.skipPass(ctx, a, o.head, "forge-read-deferred")
	}
	if pendingReopen != nil {
		if reopenErr := runPendingClosedChangeReopen(ctx, a, target, *pendingReopen, o, err); reopenErr != nil {
			return errors.Join(reopenErr, target.skipPass(ctx, a, o.head, "recovery-error"))
		}
		return nil
	}
	admitErr := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		return admitDeliveryCIWorker(q, target, o, err)
	})
	if admitErr != nil {
		return errors.Join(admitErr, target.skipPass(ctx, a, o.head, "recovery-error"))
	}
	return nil
}

// A running pipeline or merge group seen by the repository pass remains
// active evidence alongside the individual request read.
func observeDeliveryRecovery(ctx context.Context, target deliveryRecoveryTarget, activity deliveryRecoveryActivity, read gitLabDeliveryRead) (deliveryRecoveryObservation, error) {
	var o deliveryRecoveryObservation
	var err error
	if target.ref.Provider != "github" {
		o, err = observeGitLabRecovery(ctx, target, read)
		o.running = o.running || activity.gitLabRunning(workerNumber(target.worker.Number), target.worker.Branch, o.head)
	} else {
		o, err = observeGitHubRecovery(ctx, target, read)
		o.running = o.running || activity.workflowHeads[target.worker.Branch+":"+o.head]
	}
	o.queued = o.queued || activity.mergeQueue[deliveryQueueHead{workerNumber(target.worker.Number), o.head}]
	if o.head != "" && o.head == target.activeHead {
		o.running = true
	}
	if o.running || o.queued || o.activityUnknown {
		o.idleReadAt = time.Time{}
	}
	return o, err
}

func admitDeliveryCIWorker(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation, readErr error) error {
	target.exactAt = o.revisionReadAt()
	w := target.worker
	id := deref(w.TaskID)
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return target.skip(q, o.head, "task-missing")
	}
	if err != nil {
		return err
	}
	var latest db.TaskAcceptanceExecutionRow
	problem := func(code deliveryRecoveryCode, reason string) error {
		return deliveryRecoveryProblemWith(q, t, target, latest, o, code, reason)
	}
	if deref(t.ProjectID) != deref(w.ProjectID) {
		return target.skip(q, o.head, "binding-project-changed")
	}
	if t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting {
		return target.skip(q, o.head, "task-ineligible-state")
	}
	closeWithSkip := func(cause string) error {
		landed := cause == "forge-merged" || cause == "retained-past-merge"
		if err := settleDeliveryRecoveryProblem(q, t, target, true, landed); err != nil {
			return err
		}
		return target.skip(q, o.head, cause)
	}
	if o.merged {
		return closeWithSkip("forge-merged")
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
	retainedURLMatches := strings.EqualFold(retained.URL, publishingGCURL(target.ref, retained.Number))
	mine := strconv.FormatInt(retained.Number, 10) == w.Number && retained.Branch == w.Branch &&
		(retained.URL == "" || retainedURLMatches)
	if retainedErr == nil && mine && retainedURLMatches && strings.EqualFold(retained.Repo, target.ref.Slug) &&
		deliveryRecoveryPastMerge(contract.DeliveryStage(retained.Stage)) {
		return closeWithSkip("retained-past-merge")
	}
	if decision, err := q.db().DeliveryClosedDecision(q.ctx(), db.DeliveryClosedDecisionParams{
		TaskTarget: "task:" + id, Change: target.key(),
	}); err != nil {
		return err
	} else if decision == closedActionStartFresh {
		return target.skip(q, o.head, "closed-change-abandoned")
	} else if !target.latestChange && decision != "" {
		// A superseded change that already went through closed-change handling never re-enters recovery.
		return errors.Join(closeSupersededClosedChangeProblemInTx(q, id, target.key()), target.skip(q, o.head, "closed-change-superseded"))
	}
	latest, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	if errors.Is(err, pgx.ErrNoRows) {
		return problem(deliveryCustody, "Fleet cannot find the task's primary worker for this published change")
	}
	if err != nil {
		return err
	}
	if t.HeldBy != nil {
		return problem(deliveryHeld, "The task is Held")
	}
	if (o.running || o.queued) && o.head != "" && !o.closed && readErr == nil {
		return closeWithSkip("forge-work-in-progress")
	}
	if o.closed && readErr == nil && !target.latestChange {
		return errors.Join(closeSupersededClosedChangeProblemInTx(q, id, target.key()), target.skip(q, o.head, "closed-change-superseded"))
	}
	var ignoreLegacyClosedQID string
	if o.closed && readErr == nil {
		if qid, err := legacyClosedQuestionID(q, id); err != nil {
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
				return target.skip(q, o.head, "task-work-pending")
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
	if retainedErr != nil && (mine || target.sole && retained.Number == 0 && retained.Branch == "") {
		// A record that names no change can only be this change's when the task has no other.
		return problem(deliveryUnread, "Fleet cannot read the task's retained delivery record: "+retainedErr.Error())
	}
	if readErr != nil {
		return problem(deliveryUnread, readErr.Error())
	}
	if latest.EndedAt != nil && o.readAt.Before(*latest.EndedAt) {
		return target.skip(q, o.head, "observation-before-worker-ended")
	}
	if o.closed {
		return problem(deliveryClosed, "The forge closed this published change without a merge")
	}
	if o.head == "" {
		return problem(deliveryUnread, "Fleet could not establish the current published head")
	}
	if o.activityUnknown && !o.draft && !o.rebase {
		return target.skip(q, o.head, "forge-activity-unknown")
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
			if err := target.skip(q, o.head, "exact-head-review-in-progress"); err != nil {
				return err
			}
			return closeDeliveryRecoveryProblem(q, t, target, false)
		}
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
			if err := target.skip(q, o.head, "merge-authority-problem"); err != nil {
				return err
			}
			return closeDeliveryRecoveryProblem(q, t, target, false)
		}
	}
	if work.code == deliveryCheckFailed {
		owned, err := publishingCIHandlesHead(q, target, o.head)
		if err != nil {
			return err
		}
		if owned {
			return target.skip(q, o.head, "publishing-ci-owns-head")
		}
	}
	if latest.Kind != db.ExecutionKindAgentRun || deref(latest.SessionID) != deref(w.SessionID) || designStageExecution(latest) {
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
		return closeDeliveryRecoveryProblem(q, t, target, false)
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

var deliveryProblemRoutes = map[deliveryRecoveryCode]string{
	deliveryHeld:         "The task director can release the Hold",
	deliveryVeto:         "The orchestrator can resume delivery",
	deliveryDecision:     "An authorized task operator can resolve the existing decision or dependency",
	deliveryReplyPending: "Project duty can reconcile the existing reply",
	deliveryClosed:       "A project operator can inspect the closure and decide how to continue the task",
	deliveryUnread:       "A project operator can restore the forge observation and retry the task",
	deliveryAuthority:    "A project operator can restore publishing authority for this branch",
	deliveryCustody:      "A project operator can restore an authorized worker's custody of the branch",
	deliveryRoute:        "A project operator can restore an eligible worker route or take over the task",
	deliveryExhausted:    "A project operator can take over this delivery",
}

type deliveryRecoveryDecision struct {
	workStallDecision
	DeliveryRecovery bool `json:"deliveryRecovery"`
}

func deliveryRecoveryProblemMatches(p db.Problem, target deliveryRecoveryTarget) bool {
	var data struct{ Change string }
	if json.Unmarshal(p.Data, &data) == nil && data.Change != "" {
		return data.Change == target.key()
	}
	// Existing delivery Problems named their change in the first line.
	_, text, ok := strings.Cut(p.Text, " · ")
	return ok && strings.HasPrefix(text, target.key()+". ")
}

func closeDeliveryRecoveryProblem(q *Request, task db.Task, target deliveryRecoveryTarget, withdraw bool) error {
	return settleDeliveryRecoveryProblem(q, task, target, withdraw, false)
}

func settleDeliveryRecoveryProblem(q *Request, task db.Task, target deliveryRecoveryTarget, withdraw, merged bool) error {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(task.ID, deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !deliveryRecoveryProblemMatches(p, target) || !withdraw && p.QuestionID != nil {
		return err
	}
	mergedChange := ""
	if merged {
		mergedChange = target.key()
	}
	decision, err := deliveryRecoveryOwnedDecision(q, task.ID, p, mergedChange)
	if err != nil {
		return err
	}
	if p.QuestionID != nil && decision.ID == "" {
		return nil
	}
	if decision.ID != "" {
		if err := withdrawDeliveryRecoveryDecision(q, task, decision, "The change no longer needs delivery recovery"); err != nil {
			return err
		}
	}
	return problemsCloseIDs(q, []string{p.ID}, "cleared")
}

func deliveryRecoveryOwnedDecision(q *Request, taskID string, p db.Problem, mergedChange string) (db.Question, error) {
	var none db.Question
	if p.QuestionID == nil {
		return none, nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	var data deliveryRecoveryDecision
	if deref(row.AskedBy) != "fleet" || deref(row.TaskID) != taskID || row.State != db.QuestionStateOpen ||
		json.Unmarshal(row.Data, &data) != nil || data.ProblemID != p.ID || data.Problem != problemCode(p.Seq) {
		return none, nil
	}
	legacy := data.Escalation == "authority" && !data.StallEscalation && row.SessionID == nil && row.ExecutionID == nil
	obsoleteClosedChoice := mergedChange != "" && data.Escalation == "closed-change" &&
		data.ClosedChange != nil && data.ClosedChange.Change == mergedChange
	if !data.DeliveryRecovery && !legacy && !obsoleteClosedChoice {
		return none, nil
	}
	return row, nil
}

func withdrawDeliveryRecoveryDecision(q *Request, t db.Task, decision db.Question, reason string) error {
	question, err := q.db().TaskQuestionForAnswer(q.ctx(), decision.ID)
	if err != nil || question.State != db.QuestionStateOpen {
		return err
	}
	if err := questionsWithdraw(q, []string{decision.ID}); err != nil {
		return err
	}
	if err := problemAnswerAfter(q, decision.ID, decision.Data, true); err != nil {
		return err
	}
	return audit(q, "question:"+decision.ID, "state", "open", "withdrawn", auditExtra{ProjectID: t.ProjectID, Reason: reason})
}

func deliveryRecoveryProblem(q *Request, t db.Task, target deliveryRecoveryTarget, head string, code deliveryRecoveryCode, reason string) error {
	return deliveryRecoveryProblemWith(q, t, target, db.TaskAcceptanceExecutionRow{}, deliveryRecoveryObservation{head: head}, code, reason)
}

func deliveryRecoveryProblemWith(q *Request, t db.Task, target deliveryRecoveryTarget, latest db.TaskAcceptanceExecutionRow, o deliveryRecoveryObservation, code deliveryRecoveryCode, reason string) error {
	if t.State == db.TaskStateCancelled {
		return nil
	}
	head := firstString(o.head, target.worker.Head)
	control, registered := deliveryProblemRoutes[code]
	if !registered {
		return fmt.Errorf("unregistered delivery recovery cause %q", code)
	}
	cause := taskRecoveryCause(t.ID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if open.ID != "" && !deliveryRecoveryProblemMatches(open, target) &&
		!(code == deliveryClosed && legacyDeliveryClosedProblem(open)) {
		return target.skip(q, head, "another-change-problem")
	}
	ownDecision, ownErr := deliveryRecoveryOwnedDecision(q, t.ID, open, "")
	if ownErr != nil {
		return ownErr
	}
	if open.QuestionID != nil && ownDecision.ID == "" {
		existing, readErr := q.db().TaskQuestion(q.ctx(), *open.QuestionID)
		switch {
		case readErr != nil && !errors.Is(readErr, pgx.ErrNoRows):
			return readErr
		case errors.Is(readErr, pgx.ErrNoRows) || existing.State != db.QuestionStateOpen:
			open.QuestionID = nil
		case code == deliveryClosed && isLegacyClosedChangeQuestion(existing):
			if err := questionsWithdraw(q, []string{existing.ID}); err != nil {
				return err
			}
			open.QuestionID = nil
		default:
			return target.skip(q, head, "independent-decision-pending")
		}
	}
	owner := ownerEmail(q)
	if latest.ID == "" {
		var latestErr error
		latest, latestErr = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
		if latestErr != nil && !errors.Is(latestErr, pgx.ErrNoRows) {
			return latestErr
		}
	}
	blocked, evalErr := deliveryRecoveryOperatorBlock(q, t, latest, owner, ownDecision.ID, code == deliveryUnread)
	if evalErr != nil {
		if ownDecision.ID != "" {
			return target.skip(q, head, "owner-decision-pending")
		}
		log.Printf("delivery recovery %s operator eligibility: %v", target.key(), evalErr)
		blocked = "Fleet could not establish an eligible operator recovery control"
	}
	// An owner decision fences the recovery controls, so ask only when none is eligible.
	if ownDecision.ID != "" && (blocked == "" || code == deliveryClosed) {
		if err := withdrawDeliveryRecoveryDecision(q, t, ownDecision, "A delivery recovery control is now eligible"); err != nil {
			return err
		}
		open.QuestionID = nil
		if code == deliveryDecision {
			reason = "The recovery prerequisite has cleared"
			control = "An authorized operator can act on this Problem"
		}
	}
	if blocked != "" {
		control = blocked + ". " + control
	}
	text := fmt.Sprintf("%s · %s. %s. %s.",
		deref(t.Code), target.key(), strings.TrimSuffix(reason, "."), control)
	p := Problem{Cause: cause, ProjectID: deref(t.ProjectID), Text: text, Data: map[string]string{
		"taskId": t.ID, "executionId": firstString(latest.ID, target.worker.ExecutionID), "sessionId": firstString(deref(latest.SessionID), deref(target.worker.SessionID)),
		"reason": reason, "code": string(code), "change": target.key(),
		"head": firstString(head, target.listedHead, target.worker.Head), "nextAction": control,
	}}
	unchangedDecision := ownDecision.ID != "" && open.QuestionID != nil && open.Text == text
	if open.ID == "" {
		if err := problemRaise(q, "task-recovery", p); err != nil {
			return err
		}
		open, err = q.db().ProblemOpenGet(q.ctx(), cause)
	} else {
		err = refreshTaskRecoveryProblem(q, open, p)
	}
	if err != nil || (blocked == "" && code != deliveryClosed) {
		return err
	}
	if open.QuestionID != nil {
		existing, err := q.db().TaskQuestion(q.ctx(), *open.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if existing.State == db.QuestionStateOpen {
			if unchangedDecision {
				return target.skip(q, head, "owner-decision-pending")
			}
			return nil
		}
	}
	if owner == "" {
		return nil // The open project Problem remains visible to operators.
	}
	by := "fleet"
	ask := questionAsk{Kind: "operator_decision", Text: text,
		AskedBy: &by, TaskID: t.ID, ProjectID: deref(t.ProjectID), DirectToOwner: true,
		PreserveTaskState: t.HeldBy != nil,
		Data: jsonBytes(deliveryRecoveryDecision{
			workStallDecision: workStallDecision{ProblemID: open.ID, Problem: problemCode(open.Seq), Escalation: "authority"},
			DeliveryRecovery:  true,
		}),
	}
	if code == deliveryClosed {
		answered, err := q.db().DeliveryClosedAnswered(q.ctx(), db.DeliveryClosedAnsweredParams{
			TaskTarget: "task:" + t.ID, TaskID: t.ID, Change: target.key(),
		})
		if err != nil || answered {
			return err
		}
		canReopen := deliveryCanReopen(q, target, o)
		options, decision := closedChangeQuestionSpec(open, target, o, head, canReopen)
		ask.Options = jsonBytes(options)
		ask.Data = jsonBytes(decision)
	}
	_, err = createProblemDecision(q, open, ask, owner)
	return err
}

func deliveryRecoveryOperatorBlock(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, owner, ignoreQuestion string, unread bool) (string, error) {
	if t.HeldBy != nil {
		return "No operator recovery control is eligible while the task is Held", nil
	}
	operator := *q
	operator.person = q.peopleSnapshot().person(owner)
	controls := []string{"retry", "offer", "complete_with_gap", "fail"}
	var reasons []string
	if unread {
		controls = controls[1:]
		reasons = append(reasons, "retry (The exact delivery observation is unavailable)")
	}
	actions, err := evaluateRecoveryActions(&operator, db.Problem{}, t, latest, deliveryRecoveryCause,
		controls, true, operatorMayExtendRecovery(t, deliveryRecoveryCause), "", "", ignoreQuestion, nil)
	if err != nil {
		return "", err
	}
	for _, action := range actions {
		if action.Status == "eligible" {
			return "", nil
		}
		reasons = append(reasons, action.Action+" ("+strings.TrimSuffix(deref(action.Reason), ".")+")")
	}
	return "No operator recovery control is eligible. " + strings.Join(reasons, ", "), nil
}
