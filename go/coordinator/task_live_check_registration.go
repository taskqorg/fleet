package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func init() {
	op("task_reconcile_live_check", reconcileOmittedLiveCheck)
}

type liveCheckRegistration struct {
	Request contract.TaskReconcileLiveCheckRequest `json:"request"`
	Target  string                                 `json:"target"`
	Receipt contract.TaskReconcileLiveCheckReply   `json:"receipt"`
	Recheck *liveCheckRecheck                      `json:"recheck,omitempty"`
}

type liveCheckRegistrationPolicy struct {
	LiveCheck    string                 `json:"liveCheck"`
	Registration *liveCheckRegistration `json:"liveCheckRegistration"`
}

func registeredLiveCheck(t db.Task) *liveCheckRegistration {
	var policy liveCheckRegistrationPolicy
	_ = json.Unmarshal(t.CompletionRequirements, &policy)
	if r := policy.Registration; r != nil && r.Request.TaskId == t.ID && r.Receipt.ExecutionId != "" {
		return r
	}
	return nil
}

func briefHasLiveCriterion(brief, criterion string) bool {
	return slices.ContainsFunc(strings.Split(brief, "\n"), func(line string) bool {
		return strings.TrimSpace(line) == criterion
	})
}

func installedCheckTarget(pr deliveryMergedPR) string {
	return frameHash([]string{pr.URL, pr.Branch, pr.HeadSHA, pr.MergeSHA, pr.Stage, pr.Release, pr.ReleaseTarget, pr.DeliveredAt})
}

func taskDeliveryCheckKey(t db.Task, requirement string, pr deliveryMergedPR) string {
	if registration := registeredLiveCheck(t); registration != nil {
		key := registration.key(t.ID, requirement, pr)
		if registration.Recheck != nil {
			return fixtureRecheckKey(key)
		}
		return key
	}
	return deliveryCheckKey(t.ID, requirement, pr)
}

func (r liveCheckRegistration) activeReceipt() contract.TaskReconcileLiveCheckReply {
	if r.Recheck != nil {
		return r.Recheck.Receipt
	}
	return r.Receipt
}

func (r liveCheckRegistration) key(taskID, requirement string, pr deliveryMergedPR) string {
	return frameHash([]string{deliveryCheckKey(taskID, requirement, pr), installedCheckTarget(pr),
		r.Request.DesignSelectionId, r.Request.PublisherExecutionId})
}

func reconcileOmittedLiveCheck(q *Request, r *contract.TaskReconcileLiveCheckRequest) (contract.TaskReconcileLiveCheckReply, error) {
	var out contract.TaskReconcileLiveCheckReply
	if !idOK(r.TaskId) || !idOK(r.BriefMessageId) || !idOK(r.PublisherExecutionId) || !idOK(r.DesignSelectionId) ||
		r.Criterion == "" || strings.TrimSpace(r.Criterion) != r.Criterion || utf8.RuneCountInString(r.Criterion) > 4000 {
		return out, fail(400, "Expected task, brief message, publisher, selection and a verbatim live criterion")
	}
	if err := kitLock(q, DISPATCH); err != nil {
		return out, err
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return out, err
	}
	if isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
		return out, fail(403, "Live-check registration requires project access with write permission")
	}
	if q.agent == "execution:"+r.PublisherExecutionId {
		return out, fail(403, "The publishing execution cannot register its own live check")
	}
	if out, recorded, err := liveCheckRegistrationReceipt(t, *r); recorded {
		return out, err
	}
	publisher, err := registrationPublisher(q, t, r.PublisherExecutionId)
	if err != nil {
		return out, err
	}
	sessionID := *publisher.SessionID
	// A message takes the session lock before acquiring its task share lock.
	if err := kitLock(q, "session:"+sessionID); err != nil {
		return out, err
	}
	if _, err := sessionLocked(q, sessionID); err != nil {
		return out, err
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return out, err
	}
	t, err = taskLoad(q, t.ID)
	if err != nil {
		return out, err
	}
	if out, recorded, err := liveCheckRegistrationReceipt(t, *r); recorded {
		return out, err
	}
	pr, proof, err := omittedLiveCheckTarget(q, t, r, publisher)
	if err != nil {
		return out, err
	}
	s, err := omittedLiveCheckSession(q, t, sessionID)
	if err != nil {
		return out, err
	}
	registration := liveCheckRegistration{Request: *r, Target: installedCheckTarget(pr)}
	key := registration.key(t.ID, r.Criterion, pr)
	input := deliveryCheckInput(t, pr, r.Criterion, key, true) +
		fmt.Sprintf(" Preserve the retained publication and selected design. Use only an already authorized isolated fixture running the exact release target %s. Retain the live originals and name their result codes in your report.", pr.ReleaseTarget)
	out, err = admitRegisteredLiveCheck(q, t, s, key, input)
	if err != nil {
		return out, err
	}
	registration.Receipt = out
	if err := audit(q, "task:"+t.ID, "live_check_registered", proof.VerificationKey, registration, auditExtra{ProjectID: t.ProjectID}); err != nil {
		return out, err
	}
	return out, persistRegisteredLiveCheck(q, t, registration)
}

func admitRegisteredLiveCheck(q *Request, t db.Task, s *agentSession, key, input string) (contract.TaskReconcileLiveCheckReply, error) {
	var out contract.TaskReconcileLiveCheckReply
	requestID := "verify-delivery:" + key
	deadline := time.Now().Add(deliveryCheckWindow)
	receipt, conflicting, err := questionReplyReceipt(q, s.ID, requestID, input)
	if err != nil {
		return out, err
	}
	if conflicting || receipt != "" {
		return out, fail(409, "The verification request already has an unreconciled message receipt")
	}
	defer sendsPersonDecision(q)()
	start := *q
	start.taskStartNew = true // an operator asks for this check
	continued, err := submitTaskContinuation(&start, s, requestID, input)
	if err != nil {
		return out, err
	}
	if continued == nil {
		return out, fail(409, "The publisher's conversation is busy")
	}
	out = contract.TaskReconcileLiveCheckReply{ExecutionId: continued.ID, LiveCheck: key}
	return out, q.db().TaskDeliveryVerificationAdmit(q.ctx(), db.TaskDeliveryVerificationAdmitParams{
		TaskID: t.ID, ProjectID: t.ProjectID, VerificationKey: key, ExecutionID: continued.ID, Deadline: deadline, Attempt: 1,
	})
}

func persistRegisteredLiveCheck(q *Request, t db.Task, registration liveCheckRegistration) error {
	policy := liveCheckRegistrationPolicy{LiveCheck: registration.Request.Criterion, Registration: &registration}
	if err := q.db().TaskRegisterLiveCheck(q.ctx(), db.TaskRegisterLiveCheckParams{TaskID: t.ID, Registration: jsonBytes(policy)}); err != nil {
		return err
	}
	if err := q.db().TaskDeliveryProofRekey(q.ctx(), db.TaskDeliveryProofRekeyParams{
		TaskID: t.ID, VerificationKey: registration.activeReceipt().LiveCheck,
	}); err != nil {
		return err
	}
	return wakeTask(q, t.ID)
}

func liveCheckRegistrationReceipt(t db.Task, request contract.TaskReconcileLiveCheckRequest) (contract.TaskReconcileLiveCheckReply, bool, error) {
	prior := registeredLiveCheck(t)
	if prior == nil {
		return contract.TaskReconcileLiveCheckReply{}, false, nil
	}
	if prior.Request != request {
		return contract.TaskReconcileLiveCheckReply{}, true, fail(409, "The task already has a live-check registration")
	}
	return prior.Receipt, true, nil
}

func registrationPublisher(q *Request, t db.Task, publisherID string) (db.TaskAcceptanceExecutionRow, error) {
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publisherID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (run.Kind != db.ExecutionKindAgentRun || designStageExecution(run) ||
		deref(run.SessionID) == "" || deref(run.ProjectID) != deref(t.ProjectID)) {
		return run, fail(409, "Expected a managed publisher in this task")
	}
	return run, err
}

func omittedLiveCheckTarget(q *Request, t db.Task, r *contract.TaskReconcileLiveCheckRequest, publisher db.TaskAcceptanceExecutionRow) (deliveryMergedPR, db.TaskDeliveryResult, error) {
	var none deliveryMergedPR
	var empty db.TaskDeliveryResult
	if t.State != db.TaskStateWaiting || t.HeldBy != nil || t.AcceptedAt != nil || !needsDesignSelection(t) {
		return none, empty, fail(409, "Expected an idle installed Fleet visual task")
	}
	var policyFields rawObject
	if json.Unmarshal(t.CompletionRequirements, &policyFields) != nil || policyFields == nil ||
		policyFields["liveCheck"] != nil || landingCheckLine(deref(t.ExpectedOutcome)) != "" ||
		!briefHasLiveCriterion(deref(t.ExpectedOutcome), r.Criterion) {
		return none, empty, fail(409, "The criterion must be present in the brief and omitted from live-check policy")
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, empty, fail(409, "The task has no retained installed delivery")
	}
	if err != nil {
		return none, empty, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return none, empty, err
	}
	project := deliveryPolicyForProject(q, deref(t.ProjectID))
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, empty, err
	}
	if deref(proof.ProjectID) != deref(t.ProjectID) || !strings.EqualFold(pr.Repo, githubPublicRepo) ||
		!installedSupersedingDelivery(pr, project) || !taskSelectsRetainedDelivery(t, req, pr, project) ||
		pr.URL != fmt.Sprintf("https://github.com/%s/pull/%d", githubPublicRepo, pr.Number) ||
		pr.URL != r.PrUrl || pr.HeadSHA != r.HeadSha || pr.MergeSHA != r.MergeSha || pr.Release != r.Release ||
		pr.ReleaseTarget != r.ReleaseTarget || proof.VerificationKey != deliveryCheckKey(t.ID, "", pr) {
		return none, empty, fail(409, "The requested scope does not match the retained unkeyed installation")
	}
	mergedAt, _ := time.Parse(time.RFC3339, pr.MergedAt) // Validated by installedSupersedingDelivery.
	originalBrief, err := q.db().TaskPreMergeBriefMessage(q.ctx(), db.TaskPreMergeBriefMessageParams{
		TaskID: t.ID, MessageID: r.BriefMessageId, MergedAt: pgtype.Timestamptz{Time: mergedAt, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !briefHasLiveCriterion(originalBrief, r.Criterion) {
		return none, empty, fail(409, "The retained pre-merge brief does not establish this criterion")
	}
	if err != nil {
		return none, empty, err
	}
	used, err := q.db().TaskHasDeliveryVerification(q.ctx(), t.ID)
	if err != nil {
		return none, empty, err
	}
	if used {
		return none, empty, fail(409, "A delivery verification was already admitted for this task")
	}
	if err := checkRegistrationPublication(q, t, r, publisher, pr); err != nil {
		return none, empty, err
	}
	return pr, proof, nil
}

func checkRegistrationPublication(q *Request, t db.Task, r *contract.TaskReconcileLiveCheckRequest, publisher db.TaskAcceptanceExecutionRow, pr deliveryMergedPR) error {
	publication, err := q.db().TaskLatestVisualPublication(q.ctx(), &t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (publication.Execution != publisher.ID ||
		publication.Number != fmt.Sprint(pr.Number) || publication.Head != pr.HeadSHA || publication.Branch != pr.Branch) {
		return fail(409, "The requested publisher is not the current exact managed publication")
	}
	if err != nil {
		return err
	}
	reviewed, err := q.db().TaskRegistrationHasManagedReview(q.ctx(), db.TaskRegistrationHasManagedReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: "github.com", Branch: pr.Branch, HeadSha: pr.HeadSHA,
		PublisherID: publisher.ID, PublisherSessionID: deref(publisher.SessionID),
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !reviewed {
		return fail(409, "The exact publisher has no matching managed review")
	}
	if err != nil {
		return err
	}
	selection, err := designSelection(q, t)
	if err != nil {
		return err
	}
	if selection.ID != r.DesignSelectionId {
		return fail(409, "The requested design selection is no longer current")
	}
	if _, err := visualResultAdmissions(q, t, publisher.ID); err != nil {
		return err
	}
	if publisher.Outcome == "failed" || !(publisher.State == db.ExecutionStateSucceeded && publisher.Observation == db.ObservationConfirmed ||
		deref(publisher.Problem) == "unknown:abandoned" && publisher.Observation == db.ObservationUnconfirmed &&
			deliverySupersedesExecution(pr, publisher.EndedAt, "failed")) {
		return fail(409, "The publisher lacks a confirmed result or pre-merge abandonment evidence")
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, publisher.ID, pr)
	if err == nil && rejected {
		return fail(409, "The current published result was rejected")
	}
	return err
}

func omittedLiveCheckSession(q *Request, t db.Task, sessionID string) (*agentSession, error) {
	if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
		if err == nil {
			err = fail(409, "The task has an unresolved "+reason)
		}
		return nil, err
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
	if err != nil {
		return nil, err
	}
	active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &t.ID)
	if err != nil {
		return nil, err
	}
	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return nil, err
	}
	if pending || active || len(offers) > 0 {
		return nil, fail(409, "The task has pending work or an acceptance offer")
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: &sessionID})
	if err != nil {
		return nil, err
	}
	blocked, err := taskRecoveryReplayBlocked(q, t.ID, &sessionID)
	if err != nil {
		return nil, err
	}
	if reply || blocked {
		return nil, fail(409, "A retained reply still requires reconciliation")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, SessionID: &sessionID})
	if err != nil {
		return nil, err
	}
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return nil, err
	}
	s, err := taskContinuationSession(q, t, e)
	if err == nil && s.PendingTransition != nil {
		return nil, fail(409, "The publisher's session has a pending transition")
	}
	return s, err
}

// A changed brief, publication or selection leaves the original receipt intact and unusable.
func registeredLiveCheckCurrent(q *Request, t db.Task, registration liveCheckRegistration, proof db.TaskDeliveryResult, pr deliveryMergedPR, requirement string) (bool, error) {
	r := registration.Request
	if r.TaskId != t.ID || requirement == "" || requirement != r.Criterion ||
		!briefHasLiveCriterion(deref(t.ExpectedOutcome), requirement) || landingCheckLine(deref(t.ExpectedOutcome)) != "" ||
		!pr.Delivered || pr.RollbackConfirmed || installedCheckTarget(pr) != registration.Target ||
		registration.Receipt.LiveCheck != registration.key(t.ID, requirement, pr) ||
		deref(proof.ProjectID) != deref(t.ProjectID) || proof.VerificationKey != registration.activeReceipt().LiveCheck ||
		proof.VerificationKey != taskDeliveryCheckKey(t, requirement, pr) {
		return false, nil
	}
	req, err := taskAcceptancePolicy(t)
	project := deliveryPolicyForProject(q, deref(t.ProjectID))
	if err != nil || !installedSupersedingDelivery(pr, project) || !taskSelectsRetainedDelivery(t, req, pr, project) {
		return false, nil
	}
	publisher, err := registrationPublisher(q, t, r.PublisherExecutionId)
	if err == nil {
		err = checkRegistrationPublication(q, t, &r, publisher, pr)
	}
	var conflict *HTTPError
	if errors.As(err, &conflict) && conflict.Code == 409 {
		return false, nil
	}
	if err == nil && registration.Recheck != nil {
		return fixtureRecheckRolloutCurrent(q, pr)
	}
	return err == nil, err
}
