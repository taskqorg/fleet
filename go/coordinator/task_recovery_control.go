package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const reconcileDeliveryProof = "reconcile_delivery_proof"

const recoverySupersedeInputs = "Superseding a duplicate requires sourceTaskId and prUrl"

func init() {
	op("problem_recover", func(q *Request, r *contract.ProblemRecoverRequest) (contract.ProblemRecoverReply, error) {
		out, err := problemRecoverOp(q, r)
		if err == nil {
			out.Problem, err = hubProblem(q, out.Problem)
		}
		return out, err
	})
}

func problemRecoverOp(q *Request, r *contract.ProblemRecoverRequest) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	reason := strings.TrimSpace(r.Reason)
	if reason == "" || len([]rune(reason)) > 4000 {
		return out, fail(400, "Expected a reason of 1 to 4000 characters")
	}
	action := string(r.Action)
	authorityRef := strings.TrimSpace(deref(r.AuthorityQuestionId))
	if r.AuthorityQuestionId != nil && (action != "fail" || !idOK(authorityRef)) {
		return out, fail(400, "authorityQuestionId requires a question ID or code and action fail")
	}
	if action == "supersede" {
		if strings.TrimSpace(deref(r.SourceTaskId)) == "" || strings.TrimSpace(deref(r.PrUrl)) == "" {
			return out, fail(400, recoverySupersedeInputs)
		}
	} else if r.SourceTaskId != nil || r.PrUrl != nil {
		return out, fail(400, "sourceTaskId and prUrl apply only to supersede")
	}
	if len(r.NotOccurred) > 0 && action != "complete_with_gap" {
		return out, fail(400, "notOccurred applies only to complete_with_gap")
	}
	if err := kitLock(q, DISPATCH); err != nil {
		return out, err
	}
	p, err := problemFind(q, r.Id, "")
	if err != nil {
		return out, err
	}
	if bot, _ := problemCaller(q); bot != "" {
		if err := callerRunLives(q); err != nil {
			return out, err
		}
		if err := problemTaken(p); err != nil {
			return out, err
		}
		if p.HeldAt != nil && action != "retry" && action != requestReviewAgain {
			return out, fail(409, "This Problem is handed up: you may still retry it. How it ends is the coordinator's decision.")
		}
	}
	if action == requestReviewAgain {
		return requestReviewAgainOp(q, p, reason, r.Takeover)
	}
	if p.Source != "task-recovery" {
		return out, otherProblemRecoverRefusal(q, p)
	}
	bot, _ := problemCaller(q)
	duty := assignedRecoveryBot(q, p, bot)
	operator := false
	if duty {
		if err := kitLock(q, "bot:"+bot); err != nil {
			return out, err
		}
		if err := checkRecoveryDuty(q, p, bot); err != nil {
			return out, err
		}
	} else {
		allowed, err := recoveryOperatorAllowed(q, p, action == "retry")
		if err != nil {
			return out, err
		}
		if !allowed || action == "supersede" {
			return out, recoveryAuthorityRefusal(action)
		}
		operator = bot == ""
	}
	var retrySource string
	if action == "retry" {
		defer sendsPersonDecision(q)()
		_, latest, _, err := recoveryTarget(q, p, false)
		if err != nil {
			return out, err
		}
		retrySource = latest.ID
		// Message admission locks its session before taking a share of the task.
		if sid := deref(latest.SessionID); sid != "" {
			if err := kitLock(q, "session:"+sid); err != nil {
				return out, err
			}
			if _, err := sessionLocked(q, sid); err != nil && !errors.Is(err, errNotFound) {
				return out, err
			}
		}
	}
	t, latest, kind, err := recoveryTarget(q, p, true)
	if err != nil {
		return out, err
	}
	if r.Takeover != nil {
		current, err := problemFindLocked(q, p.ID)
		if err != nil {
			return out, err
		}
		if err := checkProblemTakeover(q, current, r.Takeover, false); err != nil {
			return out, err
		}
		// Do not apply eligibility read from superseded recovery evidence.
		if current.Cause != p.Cause || !bytes.Equal(current.Data, p.Data) {
			return out, fail(409, "The Problem evidence changed. Read problem_get before acting.")
		}
		if err := recordProblemTakeover(q, current, r.Takeover, "recover", ""); err != nil {
			return out, err
		}
		p = current
	}
	if action == "retry" {
		if !duty && !mayEditProject(q) && !recoveryDirectorAllowed(q, t) {
			return out, recoveryAuthorityRefusal(action)
		}
		if latest.ID != retrySource {
			return out, fail(409, "The worker turn is no longer current")
		}
	}
	closedProblem := isClosedChangeProblem(p, kind)
	operatorRetry, err := recoveryOperatorRetry(q, operator, t, closedProblem)
	if err != nil {
		return out, err
	}
	recordRefusal := func(err error) error {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			recordProblemRecoverRefusalDeadEnd(q, p, t, latest, kind, action, duty, operator, operatorRetry,
				strings.TrimSpace(deref(r.SourceTaskId)), strings.TrimSpace(deref(r.PrUrl)))
		}
		return err
	}
	var reads []forgeChangeRead
	if action == "complete_with_gap" { // before the control below, which refuses a pending delivery
		if reads, err = confirmNoOpenChange(q, t); err != nil {
			return out, recordRefusal(err)
		}
	}
	var draftMarker string
	if err := recoveryControlReadyWithCache(q, t, latest, kind, action, true, operatorRetry, "", nil, false, &draftMarker); err != nil {
		return out, recordRefusal(err)
	}
	var authorityDecision, auditNote string
	var waits bool // the task stays open, and its Problem comes back at the next look
	if authorityRef != "" {
		// A system Problem can be linked to this work even when the operator
		// cannot read system questions. Resolve only the caller's nominated decision.
		authorityDecision, err = unscoped(q, func() (string, error) {
			questionID := authorityRef
			if code := strings.ToUpper(authorityRef); strings.HasPrefix(code, "Q-") && codePattern.FindString(code) == code {
				found, err := resolveCodes(q, []string{code})
				if err != nil {
					return "", err
				}
				questionID = found[code].Id
			}
			return q.db().TaskRecoveryAuthorityDecision(q.ctx(), db.TaskRecoveryAuthorityDecisionParams{
				QuestionID: questionID, ProjectID: t.ProjectID, TaskID: t.ID, ExecutionID: latest.ID,
			})
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return out, fail(409, "Expected an open authority decision linked to the current task work")
		}
		if pgCode(err) == "55P03" {
			return out, fail(409, "The authority decision is changing. Recheck the current decision.")
		}
		if err != nil {
			return out, err
		}
		auditNote = "Open retry prerequisite: " + authorityDecision
	}
	switch action {
	case "retry":
		fresh, freshErr := planReopenedInstalledWork(q, t, latest, operatorRetry)
		if freshErr != nil {
			return out, freshErr
		}
		if fresh != nil {
			out.ExecutionId, err = startReopenedInstalledWork(q, t, p, *fresh, reason)
			auditNote = "Reopened work on a fresh branch"
			break
		}
		var operatorRequestID string
		if operatorRetry {
			operatorRequestID = fmt.Sprintf("recover:operator:%s:%d", p.ID, p.Reopened)
		}
		out.ExecutionId, err = retryTaskRecoveryFor(q, t, latest, kind, reason, operatorRequestID, closedProblem, draftMarker)
		if kind == recoveryExhaustedStall {
			auditNote = recoveryExhaustedStall
		}
	case "offer":
		decides := !duty && checkHumanAcceptance(q, t, "", true) == nil
		out.QuestionId, err = offerTaskRecoveryResult(q, t, latest, decides)
	case "complete_with_gap":
		var plan deliveredGap
		plan, err = planRecoveryDeliveredGapFor(q, t, nil)
		if err == nil && unseenGap(plan.gap) {
			plan.events, waits, err = unseenEvents(q, t, &contract.TaskSettleResultRequest{NotOccurred: r.NotOccurred}, plan.gap)
		} else if err == nil && len(r.NotOccurred) > 0 {
			err = fail(409, "notOccurred belongs to a check that reported missing_fixture or expired_observation_window")
		}
		if err == nil && len(plan.events) > 0 && !gapAutoAcceptance(q, t, plan.delivery) {
			err = fail(409, "A rule brings back only an accepted result, and Fleet does not accept this one itself. Give nextLookAt instead of rule.")
		}
		if err != nil || waits {
			break
		}
		for _, read := range reads {
			if err == nil && read.pr.URL == plan.delivery.URL {
				err = retainClosedProof(q, t, read) // not earlier: its wake would refuse the control above
			}
		}
		if err == nil {
			if plan.detail == "" {
				plan.detail = reason
				if plan.key != "" {
					plan.detail = "No live check was admitted. " + reason
				}
			}
			for _, read := range reads {
				plan.detail += fmt.Sprintf(" The forge shows change %d of %s %s.", read.pr.Number, read.pr.Repo, read.pr.Stage)
			}
			err = completeDeliveredWithGap(q, t, plan)
			for _, read := range reads {
				if err == nil && plan.kind == gapStoredOriginal { // as a delivery pass records a closure that it reads
					err = retainTaskDelivery(q, t, read.pr, read.at)
				}
			}
		}
	case "fail":
		err = failTaskRecovery(q, t, latest, kind, reason, authorityDecision != "", operatorRetry, closedProblem)
	case "supersede":
		reason, out.RewiredTaskIds, err = supersedeTaskRecovery(q, t, latest, strings.TrimSpace(*r.SourceTaskId), strings.TrimSpace(*r.PrUrl), reason)
	default:
		return out, fail(400, "Expected retry, offer, complete_with_gap, fail or supersede")
	}
	if err != nil {
		return out, recordRefusal(err)
	}
	if err := audit(q, "task:"+t.ID, "recovery", nil, action,
		auditExtra{ProjectID: t.ProjectID, Reason: problemCode(p.Seq) + " · " + reason, Note: auditNote}); err != nil {
		return out, err
	}
	if !waits {
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Note: &reason}); err != nil {
			return out, err
		}
		if err := problemClose(q, p.Cause); err != nil {
			return out, err
		}
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

func failTaskRecovery(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, reason string, authorityBlocked, operatorRetry, closedProblem bool) error {
	// The fail control already checked shared recovery fences under the task lock.
	// Check retry-specific eligibility while the task is still open.
	var retryErr error
	if t.State == db.TaskStateWaiting && deref(t.WaitReason) == awaitingResult {
		retryErr = protectRetainedRecoveryResult(q, t.ID, latest, false)
	}
	if retryErr == nil {
		retryErr = previewTaskRecoveryRetryFor(q, t, latest, kind, operatorRetry, closedProblem)
	}
	var refusal *HTTPError
	if retryErr != nil && (!errors.As(retryErr, &refusal) || refusal.Code >= 500) {
		return retryErr
	}
	if _, err := taskTransition(q, t.ID, "recovery_fail", reason); err != nil {
		return err
	}
	if retryErr == nil && !authorityBlocked {
		return recordTaskFailure(q, t, reason)
	}
	return nil
}

// otherProblemRecoverRefusal: task recovery actions apply to task-recovery
// Problems only. The refusal names the control and actor that do apply, so a
// caller is handed on instead of meeting a dead end (state deadlines, S2).
func otherProblemRecoverRefusal(q *Request, p db.Problem) error {
	code := problemCode(p.Seq)
	if p.State != "open" {
		return fail(409, code+" is closed")
	}
	next := "Fleet hands it to the Problems duty or the project's bot after " + problemOwnerLimit.String() + " without an actor. Until then, and without such a bot, it waits on the coordinator's list (problems_list waiting)."
	if p.OwnerBotID != nil {
		next = "Its owner bot " + *p.OwnerBotID + " acts on it with problem_update or problem_escalate."
	}
	if p.QuestionID != nil {
		if row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID); err == nil && row.State == db.QuestionStateOpen {
			next = "Its decision " + firstString(deref(row.Code), row.ID) + " is open for the owner."
		}
	}
	return fail(409, code+" is a "+p.Source+" Problem: task recovery actions do not apply. "+next)
}

func recoveryAuthorityRefusal(action string) error {
	if action == "supersede" {
		return fail(403, "Only the assigned duty bot with access to this project can supersede the task")
	}
	return fail(403, "Only the assigned duty bot or a person with authority over the task can apply this recovery action")
}

func recoveryOperatorAllowed(q *Request, p db.Problem, directorRetry bool) (bool, error) {
	if deref(p.ProjectID) == "" || !mayWriteIn(q.person, *p.ProjectID) || p.Source != "task-recovery" {
		return false, nil
	}
	var evidence struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(p.Data, &evidence) != nil || evidence.TaskID == "" {
		return false, nil
	}
	task, err := taskLoad(q, evidence.TaskID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	allowed := mayEditProject(q) || directorRetry && recoveryDirectorAllowed(q, task)
	return err == nil && allowed && deref(task.ProjectID) == deref(p.ProjectID) &&
		strings.HasPrefix(p.Cause, taskRecoveryCause(task.ID, "")), err
}

func recoveryDirectorAllowed(q *Request, t db.Task) bool {
	return mayWriteIn(q.person, deref(t.ProjectID)) && taskAwaitingRecovery(t) &&
		deref(t.DirectedBy) == q.person.Email
}

// recoveryOperatorRetry: an operator's retry of a task that waits for recovery, whose change is closed, or whose
// delivery stage failed (pr_failed, mq_failed): the delivery observer has nothing left to prove there.
func recoveryOperatorRetry(q *Request, operator bool, t db.Task, closedProblem bool) (bool, error) {
	if !operator {
		return false, nil
	}
	if taskAwaitingRecovery(t) || closedProblem {
		return true, nil
	}
	stage, err := pendingRecoveryDeliveryStage(q, t)
	return failedRecoveryDeliveryStage(stage), err
}

func taskAwaitingRecovery(t db.Task) bool {
	return t.State == db.TaskStateWaiting && deref(t.WaitReason) == awaitingRecovery
}

func assignedRecoveryBot(q *Request, p db.Problem, bot string) bool {
	return bot != "" && bot == deref(p.OwnerBotID) && mayAccessProjectID(q.person, deref(p.ProjectID))
}

// recoveryDutyCaller: the calling bot applies a Problem's own recovery control as duty. That is the Problem's
// owner bot while it holds the duty, or a bot with the system Problems duty whose director can act in the
// Problem's project: a control listed as eligible never depends on which duty bot got the row.
func recoveryDutyCaller(q *Request, p db.Problem, bot string) (bool, error) {
	if assignedRecoveryBot(q, p, bot) {
		return true, checkRecoveryDuty(q, p, bot)
	}
	if bot == "" || !mayAccessProjectID(q.person, deref(p.ProjectID)) {
		return false, nil
	}
	duties, err := problemDuties(q)
	return slices.ContainsFunc(duties, func(d problemDuty) bool { return d.bot == bot && d.system }), err
}

func checkRecoveryDuty(q *Request, p db.Problem, bot string) error {
	if p.StallStage != nil {
		return nil
	}
	duties, err := problemDuties(q)
	if err != nil {
		return err
	}
	projectID := deref(p.ProjectID)
	if projectProblemDuty(duties, projectID) != "" {
		for _, d := range duties {
			if d.bot == bot && slices.Contains(d.projects, projectID) {
				return nil
			}
		}
		return fail(403, "The bot no longer holds recovery duty for this project")
	}
	for _, d := range duties {
		if d.bot == bot && d.system {
			return nil
		}
	}
	return fail(403, "The bot no longer holds recovery duty for this project")
}

func recoveryTarget(q *Request, p db.Problem, lock bool) (db.Task, db.TaskAcceptanceExecutionRow, string, error) {
	var t db.Task
	var latest db.TaskAcceptanceExecutionRow
	var evidence struct {
		TaskID      string `json:"taskId"`
		ExecutionID string `json:"executionId"`
	}
	if p.Source != "task-recovery" || p.State != "open" ||
		json.Unmarshal(p.Data, &evidence) != nil || evidence.TaskID == "" {
		return t, latest, "", fail(409, "Expected an open task recovery Problem")
	}
	if lock {
		if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), evidence.TaskID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				err = errNotFound
			}
			return t, latest, "", err
		}
	}
	t, err := taskLoad(q, evidence.TaskID)
	if err != nil {
		return t, latest, "", err
	}
	kind, matches := strings.CutPrefix(p.Cause, taskRecoveryCause(t.ID, ""))
	if !matches || deref(t.ProjectID) != deref(p.ProjectID) || !openTask[string(t.State)] && t.State != db.TaskStateFailed || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return t, latest, "", fail(409, "The Problem no longer matches an open, unpaused task")
	}
	closedProblem := isClosedChangeProblem(p, kind)
	if !lock {
		if row, berr, ok := q.waitingBatch.latestExec(t.ID); ok {
			latest, err = row, berr
		} else {
			latest, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
		}
	} else {
		latest, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return t, latest, "", err
	}
	if evidence.ExecutionID != "" && latest.ID != evidence.ExecutionID && !closedProblem && t.State != db.TaskStateFailed {
		return t, latest, "", fail(409, "The Problem describes an earlier execution")
	}
	return t, latest, kind, nil
}

func supersedeTaskRecovery(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, sourceID, prURL, reason string) (string, []string, error) {
	source, pr, err := recoverySupersession(q, t, latest, sourceID, prURL)
	if err != nil {
		return "", nil, err
	}
	visible, err := q.db().TaskDependencyDownstream(q.ctx(), t.ID)
	if err != nil {
		return "", nil, err
	}
	if err := rewireSupersededDependencies(q, t.ID, source.ID, reason); err != nil {
		return "", nil, err
	}
	var rewired, sameProject []string
	for _, dependent := range visible {
		rewired = append(rewired, dependent.TaskID)
		if deref(dependent.ProjectID) == deref(t.ProjectID) {
			sameProject = append(sameProject, dependent.TaskID)
		}
	}
	// Cancel through the normal transition. A superseded task has no accepted result of its own.
	if _, err := taskTransition(q, t.ID, "cancel", reason); err != nil {
		return "", nil, err
	}
	evidence := struct {
		TaskID         string           `json:"taskId"`
		Delivery       deliveryMergedPR `json:"delivery"`
		RewiredTaskIDs []string         `json:"rewiredTaskIds"`
	}{source.ID, pr, sameProject}
	if err := audit(q, "task:"+t.ID, "superseded_by", nil, evidence,
		auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("Task %s already delivered this work (%s). %s", firstString(deref(source.Code), source.ID), pr.URL, reason), rewired, nil
}

func rewireSupersededDependencies(q *Request, duplicate, source, reason string) error {
	// An existing edge authorizes the coordinator to follow the predecessor's
	// replacement in the same project, including for cross-project dependents.
	return unscopedNoVal(q, func() error {
		dependents, err := q.db().TaskDependencyDownstream(q.ctx(), duplicate)
		if err != nil {
			return err
		}
		for _, dependent := range dependents {
			if err := q.db().TaskLifecycleLock(q.ctx(), dependent.TaskID); err != nil {
				return err
			}
			if err := changeTaskDependency(q, dependent.TaskID, dependent.ProjectID, duplicate, source, reason); err != nil {
				// A cycle path can identify tasks outside the caller's scope.
				var conflict *HTTPError
				if errors.As(err, &conflict) && conflict.Code == 409 {
					return fail(409, "Cannot rewire the duplicate's dependencies. Check for a cycle or a changed link.")
				}
				return err
			}
		}
		return nil
	})
}

func recoverySupersession(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, sourceID, prURL string) (source db.Task, pr deliveryMergedPR, err error) {
	if latest.ID != "" && (latest.Observation != db.ObservationConfirmed || deref(latest.Problem) == "unknown:abandoned") {
		return source, pr, fail(409, "The previous execution's outcome is unconfirmed")
	}
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
		if err == nil {
			err = fail(409, "An unreconciled receipt prevents supersession")
		}
		return source, pr, err
	}
	if err := requireNoTaskRecoveryDeliveryEvidence(q, t.ID); err != nil {
		return source, pr, err
	}
	if code := strings.ToUpper(sourceID); strings.HasPrefix(code, "T-") && codePattern.FindString(code) == code {
		found, err := resolveCodes(q, []string{code})
		if err != nil {
			return source, pr, err
		}
		if found[code].Id == "" {
			return source, pr, errNotFound
		}
		sourceID = found[code].Id
	}
	source, err = taskLoad(q, sourceID)
	if err != nil {
		return source, pr, err
	}
	if source.ID == t.ID || t.ProjectID == nil || deref(source.ProjectID) != *t.ProjectID || source.State != db.TaskStateCompleted {
		return source, pr, fail(409, "Expected a different completed task in the same project")
	}
	pr, err = verifiedSupersedingDelivery(q, t, source, prURL)
	return source, pr, err
}

func recoveryControlReady(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, action string, lock, operatorRetry bool) error {
	return recoveryControlReadyFor(q, t, latest, kind, action, lock, operatorRetry, "")
}

type recoveryReadinessCache struct {
	linkedChecked   bool
	openQuestions   map[string]bool
	pendingChecked  bool
	pendingWork     bool
	livenessChecked [2]bool
	livenessPending [2]bool
	proofChecked    bool
	hasProof        bool
	proof           db.TaskDeliveryResult
	pr              deliveryMergedPR
	waitReasons     map[string]string
	depChecked      bool
	depFailed       bool
	offersChecked   bool
	hasOffers       bool
}

func (c *recoveryReadinessCache) loadProof(q *Request, t db.Task) (db.TaskDeliveryResult, deliveryMergedPR, bool, error) {
	if c != nil && c.proofChecked {
		return c.proof, c.pr, c.hasProof, nil
	}
	var proof db.TaskDeliveryResult
	var err error
	if row, berr, ok := q.waitingBatch.proof(t.ID); ok {
		proof, err = row, berr
	} else {
		proof, err = q.db().TaskDeliveryProof(q.ctx(), t.ID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if c != nil {
			c.proofChecked = true
		}
		return db.TaskDeliveryResult{}, deliveryMergedPR{}, false, nil
	}
	if err != nil {
		return db.TaskDeliveryResult{}, deliveryMergedPR{}, false, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return db.TaskDeliveryResult{}, deliveryMergedPR{}, false, err
	}
	if c != nil {
		c.proofChecked, c.hasProof, c.proof, c.pr = true, true, proof, pr
	}
	return proof, pr, true, nil
}

func checkTaskFailureDelivery(q *Request, t db.Task, cache *recoveryReadinessCache) error {
	d, err := evaluateInstalledDisposition(q, t, cache, time.Now())
	if err == nil && d.delivery.URL != "" {
		return fail(409, installedChangeLabel(d.delivery)+" Review the installed change and any missing evidence.")
	}
	return err
}

func recoveryControlReadyFor(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, action string, lock, operatorRetry bool, ignoreQuestionID string) error {
	return recoveryControlReadyWithCache(q, t, latest, kind, action, lock, operatorRetry, ignoreQuestionID, nil, false, nil)
}

func recoveryControlReadyWithCache(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, action string, lock, operatorRetry bool, ignoreQuestionID string, cache *recoveryReadinessCache, confirmedClosed bool, draftRetryMarker *string) error {
	if t.State == db.TaskStateFailed && action != "complete_with_gap" {
		return fail(409, "Only delivery gap recovery can change a failed task")
	}
	if action == "retry" && scheduledAhead(t, time.Now()) {
		// Scheduled start (task-lifecycle.md): no recovery turn before notBefore; task_update moves the time.
		return fail(409, "Task is "+scheduledUntil(*t.NotBefore)+"; change notBefore with task_update to start it earlier")
	}
	if action == "retry" && latest.ID != "" {
		if err := recoveryUnavailableEvidence(q, t, latest.ID, cache); err != nil {
			return err
		}
	}
	// A stored original with no delivery proof completes the task whatever its wait reason,
	// once no run, queued work or answer continuation is live (checked below).
	storedGap := false
	if action == "complete_with_gap" && t.State == db.TaskStateWaiting {
		if _, _, hasProof, perr := cache.loadProof(q, t); perr != nil {
			return perr
		} else if !hasProof {
			if _, err := planStoredOriginalGap(q, t); err == nil {
				storedGap = true
			}
		}
	}
	if cache != nil && cache.linkedChecked {
		for qid := range cache.openQuestions {
			if ignoreQuestionID != "" && qid == ignoreQuestionID {
				continue
			}
			return fail(409, "A human decision is pending on this task's recovery")
		}
	} else if batchLinked, ok := q.waitingBatch.taskRecoveryProbs(t.ID); ok {
		openQuestions := map[string]bool{}
		for _, item := range batchLinked {
			if item.QuestionID == nil || !item.QuestionBlocksRecovery {
				continue
			}
			qid := *item.QuestionID
			if cache == nil && ignoreQuestionID != "" && qid == ignoreQuestionID {
				continue
			}
			if cache == nil {
				return fail(409, "A human decision is pending on this task's recovery")
			}
			openQuestions[qid] = true
		}
		if cache != nil {
			cache.linkedChecked, cache.openQuestions = true, openQuestions
			for qid := range openQuestions {
				if ignoreQuestionID != "" && qid == ignoreQuestionID {
					continue
				}
				return fail(409, "A human decision is pending on this task's recovery")
			}
		}
	} else {
		linked, err := q.db().TaskRecoveryProblems(q.ctx(), t.ID)
		if err != nil {
			return err
		}
		openQuestions := map[string]bool{}
		for _, item := range linked {
			if item.QuestionID == nil {
				continue
			}
			qid := *item.QuestionID
			if cache == nil && ignoreQuestionID != "" && qid == ignoreQuestionID {
				continue
			}
			if openQuestions[qid] {
				continue
			}
			open, err := q.db().ProblemQuestionBlocksRecovery(q.ctx(), qid)
			if err != nil {
				return err
			}
			if open {
				if cache == nil {
					return fail(409, "A human decision is pending on this task's recovery")
				}
				openQuestions[qid] = true
			}
		}
		if cache != nil {
			cache.linkedChecked, cache.openQuestions = true, openQuestions
			for qid := range openQuestions {
				if ignoreQuestionID != "" && qid == ignoreQuestionID {
					continue
				}
				return fail(409, "A human decision is pending on this task's recovery")
			}
		}
	}
	var pendingWork bool
	if cache != nil && !lock && cache.pendingChecked {
		pendingWork = cache.pendingWork
	} else {
		var pending bool
		var err error
		if flags, ok := q.waitingBatch.unscoped(t.ID); !lock && !txWrites(q.tx) && q.questionListTiming == nil && ok {
			pending = flags.PendingWork
		} else {
			pending, err = unscoped(q, func() (bool, error) {
				if !lock && !txWrites(q.tx) && q.questionListTiming == nil {
					return q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{
						TaskID: &t.ID, IncludeReplies: true, IncludeLinked: true,
					})
				}
				finishPending := q.startQuestionListGenericStall(questionListGenericStallPendingBeforeLinked)
				pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
				finishPending()
				if err != nil || pending {
					return pending, err
				}
				if !lock {
					finish := q.questionListTiming.startActiveLinkedExecutions()
					active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &t.ID)
					finish(active, err)
					return active, err
				}
				active, err := q.db().TaskCancelLinkedExecutions(q.ctx(), db.TaskCancelLinkedExecutionsParams{TaskID: &t.ID})
				return len(active) != 0, err
			})
		}
		if err != nil {
			return err
		}
		var reply bool
		if cachedReply, ok := q.waitingBatch.wakePendingReply(t.ID, latest.SessionID); ok {
			reply = cachedReply
		} else {
			reply, err = q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: latest.SessionID})
			if err != nil {
				return err
			}
		}
		pendingWork = pending || reply
		if cache != nil && !lock {
			cache.pendingChecked, cache.pendingWork = true, pendingWork
		}
	}
	if pendingWork {
		if storedGap {
			return fail(409, "A run is running or queued, or an answer continuation is pending. Complete with a gap after it ends.")
		}
		return fail(409, "Task work or an answer continuation is pending")
	}
	if storedGap {
		return nil
	}
	// A confirmed closure releases the publication prerequisite for ordinary recovery.
	if action == "retry" && !confirmedClosed {
		if wait, err := taskStallPrerequisite(q, t, time.Now()); err != nil {
			return err
		} else if wait.Reason != "" {
			return fail(409, wait.Reason)
		}
	}
	if kind == "stalled" || kind == "result" {
		slot := 0
		if action == "offer" {
			slot = 1
		}
		var livenessPending bool
		if cache != nil && cache.livenessChecked[slot] {
			livenessPending = cache.livenessPending[slot]
		} else {
			offering := false
			if action == "offer" {
				var err error
				if _, berr, ok := q.waitingBatch.taskBotAcceptance(t.ID); ok {
					err = berr
				} else {
					_, err = q.db().TaskBotAcceptance(q.ctx(), &t.ID)
				}
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				offering = err == nil
			}
			if cached, ok := q.waitingBatch.liveness(t.ID, offering); ok {
				livenessPending = cached
			} else {
				var err error
				livenessPending, err = q.db().TaskLivenessWakePending(q.ctx(), db.TaskLivenessWakePendingParams{TaskID: t.ID, Offering: offering})
				if err != nil {
					return err
				}
			}
			if cache != nil {
				cache.livenessChecked[slot], cache.livenessPending[slot] = true, livenessPending
			}
		}
		if livenessPending {
			return fail(409, "A task lifecycle wake is pending")
		}
	}
	var priorInstall bool
	if kind != prCIRecovery {
		_, pr, hasProof, err := cache.loadProof(q, t)
		if err != nil {
			return err
		}
		if hasProof && gitLabMerge(pr) && pr.Stage == string(contract.DeliveryStageInstalling) {
			if action == "complete_with_gap" {
				_, _, priorInstall, err = retainedTaskInstallation(q, t, cache)
				if err != nil {
					return err
				}
			}
			if !priorInstall {
				return errRecoveryDeliveryPending
			}
		}
	}
	// A fresh proof correction can replace the observation that made a
	// change pending. This control does not accept a result or start work.
	if action != "offer" && action != reconcileDeliveryProof && kind != prCIRecovery {
		stage, err := retainedRecoveryActionStageWithCache(q, t, action, cache)
		if err == nil && action == "retry" && (stage == contract.DeliveryStagePrOpen || stage == contract.DeliveryStagePrCi) {
			var marker string
			if marker, err = explicitDraftRecoveryMarker(q, t, latest, operatorRetry); marker != "" {
				stage = ""
				if draftRetryMarker != nil {
					*draftRetryMarker = marker
				}
			}
		}
		if err != nil {
			return err
		} else if taskDeliveryPending(stage) && !(priorInstall && stage == contract.DeliveryStageInstalling) ||
			((action == "retry" || action == "fail") && openRecoveryDeliveryStage(stage) &&
				!(action == "retry" && failedRecoveryDeliveryStage(stage))) {
			return errRecoveryDeliveryPending
		}
	}
	var blocked string
	if cache != nil && cache.waitReasons != nil {
		if cached, ok := cache.waitReasons[ignoreQuestionID]; ok {
			blocked = cached
		} else {
			var err error
			blocked, err = waitReasonIgnoring(q, t.ID, ignoreQuestionID)
			if err != nil {
				return err
			}
			cache.waitReasons[ignoreQuestionID] = blocked
		}
	} else {
		var err error
		blocked, err = waitReasonIgnoring(q, t.ID, ignoreQuestionID)
		if err != nil {
			return err
		}
		if cache != nil {
			cache.waitReasons = map[string]string{ignoreQuestionID: blocked}
		}
	}
	if blocked != "" && !(blocked == "dependency" && kind == "dependency" && action == "fail") {
		return fail(409, "The task has an unresolved "+blocked)
	}
	if kind == "dependency" {
		var failed bool
		if cache != nil && cache.depChecked {
			failed = cache.depFailed
		} else {
			var err error
			failed, err = unscoped(q, func() (bool, error) { return q.db().TaskUnresolvableDependency(q.ctx(), t.ID) })
			if err != nil {
				return err
			}
			if cache != nil {
				cache.depChecked, cache.depFailed = true, failed
			}
		}
		if !failed {
			return fail(409, "The failed dependency is no longer current")
		}
	}
	var hasOffers bool
	if cache != nil && cache.offersChecked {
		hasOffers = cache.hasOffers
	} else {
		var offers []db.TaskOpenAcceptancesRow
		if cached, ok := q.waitingBatch.taskOpenAcceptances(t.ID); ok {
			offers = cached
		} else {
			var err error
			offers, err = q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
			if err != nil {
				return err
			}
		}
		hasOffers = len(offers) > 0
		if cache != nil {
			cache.offersChecked, cache.hasOffers = true, hasOffers
		}
	}
	if hasOffers && action != "offer" {
		return fail(409, "A result is already awaiting acceptance")
	}
	if (action == "retry" || action == "fail") && t.State == db.TaskStateWaiting && deref(t.WaitReason) == awaitingResult {
		if err := protectRetainedRecoveryResult(q, t.ID, latest, action == "fail"); err != nil {
			return err
		}
	}
	if action == "fail" {
		if err := checkTaskFailureDelivery(q, t, cache); err != nil {
			return err
		}
	}
	if action == "fail" && t.State == db.TaskStateQueued && kind != "dependency" {
		return fail(409, "The task is queued for work")
	}
	return nil
}

func retainedRecoveryActionStageWithCache(q *Request, t db.Task, action string, cache *recoveryReadinessCache) (contract.DeliveryStage, error) {
	if action == "retry" || action == "fail" {
		proof, pr, hasProof, err := cache.loadProof(q, t)
		if err != nil {
			return "", err
		}
		if !hasProof || deref(proof.ProjectID) != deref(t.ProjectID) {
			pr = deliveryMergedPR{}
		}
		return taskRecoveryDeliveryStage(q, t, proof, pr)
	}
	stages, err := taskDeliveryActivity(q, []string{t.ID})
	if err != nil {
		return "", err
	}
	if deliveryInFlight(stages[t.ID]) {
		return stages[t.ID], nil
	}
	proof, pr, hasProof, err := cache.loadProof(q, t)
	if err != nil {
		return "", err
	}
	if hasProof && deref(proof.ProjectID) == deref(t.ProjectID) && deliveryInFlight(contract.DeliveryStage(pr.Stage)) {
		return contract.DeliveryStage(pr.Stage), nil
	}
	return "", nil
}

// unfinishedDraftChange: the task's change is an open draft on the latest run's own branch and that run did not
// report success, so the run itself marked the work unfinished. Such a draft is not a pending delivery: a
// continuation resumes on its branch.
func unfinishedDraftChange(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow) (bool, error) {
	if !recoveryTurnUnfinished(latest) || latest.SessionID == nil {
		return false, nil
	}
	c, err := pendingRecoveryDeliveryChange(q, t)
	if err != nil {
		return false, err
	}
	c = c.currentDraftObservation()
	return c.stage == contract.DeliveryStagePrOpen && c.draft && branchSession(c.branch) == *latest.SessionID, nil
}

// An explicit retry is eligible only while the original writer's exact draft
// is confirmed. The accepted identity is carried into the start check.
func explicitDraftRecoveryMarker(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, person bool) (string, error) {
	change, err := pendingRecoveryDeliveryChange(q, t)
	if err != nil {
		return "", err
	}
	change = change.currentDraftObservation()
	if change.stage != contract.DeliveryStagePrOpen {
		return "", nil
	}
	if !change.draft || !recoveryTurnUnfinished(latest) {
		return "", errRecoveryDeliveryPending
	}
	if latest.SessionID == nil || branchSession(change.branch) != *latest.SessionID {
		return "", fail(409, "The open draft does not belong to the original worker session")
	}
	proof, err := taskDeliveryProof(q, t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	marker, err := confirmDraftRecoveryStart(q, t, proof, selectedDraftRecoveryMarker(change))
	if err != nil {
		return "", err
	}
	if _, _, err := taskRecoveryOOMSource(q, t, latest, person); err != nil {
		return "", err
	}
	return marker, nil
}

func failedRetryOfOpenChange(t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR, change selectedDeliveryChange) bool {
	return failedRecoveryDeliveryStage(change.stage) && proof.TaskID == t.ID && deref(proof.ProjectID) == deref(t.ProjectID) &&
		pr.Stage == string(contract.DeliveryStagePrOpen) && !pr.Delivered && validCommitSHA(pr.HeadSHA) &&
		change.number == pr.Number && strings.EqualFold(change.repo, pr.Repo) && strings.EqualFold(change.url, pr.URL) &&
		change.branch == pr.Branch && change.head == pr.HeadSHA
}

// The observer may persist the already selected failure after this retry was
// admitted. Accept either delivery key for that one revision during the handoff.
func failedRetryDeliveryProgress(q *Request, t db.Task, progress []string) ([]string, error) {
	proof, pr, exists, err := (*recoveryReadinessCache)(nil).loadProof(q, t)
	if err != nil || !exists || pr.Stage != string(contract.DeliveryStagePrOpen) {
		return progress, err
	}
	change, err := taskRecoveryDeliveryChange(q, t, proof, pr)
	if err != nil || !failedRetryOfOpenChange(t, proof, pr, change) {
		return progress, err
	}
	pr.Stage = string(change.stage)
	requirement, _ := taskLiveCheck(t)
	return append(progress, "delivery:"+deliveryCheckKey(t.ID, requirement, pr)), nil
}

func recoveryTurnUnfinished(latest db.TaskAcceptanceExecutionRow) bool {
	return latest.ID != "" && (latest.State != db.ExecutionStateSucceeded || latest.Outcome != "succeeded")
}

func pendingRecoveryDeliveryStage(q *Request, t db.Task) (contract.DeliveryStage, error) {
	c, err := pendingRecoveryDeliveryChange(q, t)
	return c.stage, err
}

// pendingRecoveryDeliveryChange: the recovery delivery stage and the exact change holding it, from the one selector.
func pendingRecoveryDeliveryChange(q *Request, t db.Task) (selectedDeliveryChange, error) {
	proof, err := taskDeliveryProof(q, t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return selectedDeliveryChange{}, err
	}
	var pr deliveryMergedPR
	if err == nil && deref(proof.ProjectID) == deref(t.ProjectID) {
		pr, err = scopedRetainedDelivery(q, proof)
		if err != nil {
			return selectedDeliveryChange{}, err
		}
	}
	return taskRecoveryDeliveryChange(q, t, proof, pr)
}

func protectRetainedRecoveryResult(q *Request, taskID string, latest db.TaskAcceptanceExecutionRow, allowReconciliation bool) error {
	earlier := idleExecutionNeedsDecision(latest)
	result, err := eligibleTaskResult(q, taskID, earlier, false, false, nil)
	if err != nil {
		if errors.Is(err, errRetainedResultReconciliation) {
			if allowReconciliation {
				return nil
			}
			return err
		}
		var conflict *HTTPError
		if errors.As(err, &conflict) && conflict.Code == 409 {
			return nil
		}
		return err
	}
	// Optional originals from a reportless turn may only describe the blocker.
	if result.id == "" || (!earlier && latest.Outcome != "succeeded" && len(result.required) == 0) {
		return nil
	}
	rejected, err := taskResultRejected(q, taskID, result.id)
	if err == nil && !rejected {
		return fail(409, "An eligible retained result is available. Offer it to settle the task.")
	}
	return err
}

func requireNoTaskRecoveryDeliveryEvidence(q *Request, taskID string) error {
	if _, err := taskDeliveryProof(q, taskID); !errors.Is(err, pgx.ErrNoRows) {
		if err == nil {
			err = fail(409, "This task already has a linked change. Review its current merge and installation status.")
		}
		return err
	}
	refs, err := taskDeliveryForgeRefs(q, taskID)
	if err == nil && len(refs) != 0 {
		return fail(409, "This task already has a linked change. Review its current merge and installation status.")
	}
	return err
}

// installedWithoutReport: the task's change is installed, and result selection refuses it only for the missing work report.
func installedWithoutReport(q *Request, t db.Task) (bool, error) {
	proof, err := taskDeliveryProof(q, t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || deref(proof.ProjectID) != deref(t.ProjectID) {
		return false, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !taskDeliveryInstalled(pr) {
		return false, err
	}
	_, err = eligibleTaskResult(q, t.ID, false, false, false, nil)
	if errors.Is(err, errMissingSuccessfulWorkReport) {
		return true, nil
	}
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code == 409 {
		return false, nil
	}
	return false, err
}

// recoverHostLostTask runs under the same locks and transaction as abandonment.
// An existing custodian (including the delivery reducer) keeps its normal wake.
func recoverHostLostTask(q *Request, loss db.DispLostCandidatesRow, starts []agentCommand) error {
	id, err := q.db().ExecutionTaskOf(q.ctx(), loss.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || id == nil {
		return err
	}
	t, err := taskLoad(q, *id)
	if err != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: id})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && latest.ID != loss.ID {
		return nil
	}
	if err != nil {
		return err
	}
	if retired, err := designRetiredSession(q, t, deref(latest.SessionID)); err != nil || retired {
		return err
	}
	if owned, err := q.db().TaskDeliveryVerificationOwnsExecution(q.ctx(), loss.ID); err != nil || owned {
		return err
	}
	if installed, err := installedDeliverySupersedesStall(q, *id, loss.ID); err != nil || installed {
		return err
	}
	if pending, err := q.db().TaskHasPendingWork(q.ctx(), id); err != nil || pending {
		return err
	}
	if blocked, err := waitReason(q, *id); err != nil || blocked != "" {
		return err
	}

	duty := func(reason string) error {
		return taskRecoveryProblem(q, t, loss.ID, deref(latest.SessionID), "Host loss: "+reason, "abandoned")
	}
	refused := func(reason string) error { // the refusal can need the owner
		return taskRecoveryProblem(q, t, loss.ID, deref(latest.SessionID), "Host loss: "+reason, "abandoned")
	}
	fenced := func(err error) error {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return refused(refusal.Msg)
		}
		return err
	}
	// The existing retry checks protect retained replies, forge references,
	// eligible results, current authority and linked work.
	if err := recoveryControlReady(q, t, latest, "abandoned", "retry", false, false); err != nil {
		return fenced(err)
	}
	if err := protectRetainedRecoveryResult(q, t.ID, latest, false); err != nil {
		return fenced(err)
	}
	publishingUnconfirmed, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), loss.ID)
	if err != nil {
		return err
	}
	if publishingUnconfirmed {
		return duty("A linked publishing action has no confirmed forge result")
	}
	if untrackedForgeGrant(starts) {
		return duty("The lost run could publish outside the Fleet App without a durable handout")
	}
	s, err := taskRecoveryRetrySession(q, t, latest, "abandoned", true, true, false)
	if err != nil {
		return fenced(err)
	}
	if loss.Cause == "host_offline" {
		if loss.ReportedOutboxPending {
			return duty("The host outbox may still contain requests with unconfirmed effects")
		}
		// No process close is recorded: the host never reported one. Fence the lost run's publishing tickets so a late
		// push cannot reach the task branch once the replacement starts; its late receipts reach a terminal run.
		if err := fenceFreshWriterPublishing(q, deref(t.ProjectID), t.ID); err != nil {
			return fenced(err)
		}
	} else {
		if !loss.OutboxCoversClose {
			return duty("The last host outbox observation does not cover the process close")
		}
		if loss.CleanupUnconfirmed {
			return duty("The lost run's owned-process cleanup is unconfirmed")
		}
		if hostLossOutboxUncertain(loss) {
			return duty("The host outbox may still contain requests with unconfirmed effects")
		}
	}
	r, err := taskRecovery(q, *id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now := time.Now()
	r, progress, err := taskRecoveryBudget(q, now, t, r)
	if err != nil {
		return err
	}
	if reason := recoveryStopReason(now, r, progress); reason != "" {
		return duty(reason)
	}
	input := "Fleet lost the previous run on its host. Continue this task from the retained conversation, results and worktree. " +
		"Read back the state of any prior external action before repeating it, and leave it untouched if its outcome remains unknown."
	if err := exec(q, "SAVEPOINT host_loss_continuation"); err != nil {
		return err
	}
	continued, err := admitBudgetedTaskContinuation(q, t, s, "recover:host-loss:"+loss.ID, input, progress, r.Turns, false)
	if err != nil {
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code >= 500 {
			return err
		}
		if err := exec(q, "ROLLBACK TO SAVEPOINT host_loss_continuation"); err != nil {
			return err
		}
		if err := refused(refusal.Msg); err != nil {
			return err
		}
	}
	if err := exec(q, "RELEASE SAVEPOINT host_loss_continuation"); err != nil || continued == nil {
		return err
	}
	return closeTaskRecoveryKind(q, t.ID, "abandoned")
}

func untrackedForgeGrant(starts []agentCommand) bool {
	for _, command := range starts {
		var start contract.StartPayload
		if json.Unmarshal(command.Payload, &start) != nil {
			return true
		}
		var settings runSettings
		if lenientDecode(jsonBytes(start.Project), &settings) != nil {
			return true
		}
		if isTrue(start.ReadOnly) || settings.Execution == nil || !settings.Execution.Forge {
			continue
		}
		profileID, _ := jsonText(start.AgentConfig["id"])
		if len(settings.Execution.Profiles) != 0 && !slices.Contains(settings.Execution.Profiles, profileID) {
			continue
		}
		ref, ok := forgeSelectedRepoRef(settings, command.HostID)
		if deref(start.ProjectId) != "fleet" || !ok || !projectpublisher.Required(ref) {
			return true
		}
	}
	return false
}

func hostLossOutboxUncertain(loss db.DispLostCandidatesRow) bool {
	var outbox contract.OutboxSnapshot
	if json.Unmarshal([]byte(loss.Outbox), &outbox) != nil || outbox.Executions == nil {
		return true
	}
	for _, run := range outbox.Executions {
		if run.ExecutionId == loss.ID {
			return run.Depth != 1 || !run.TerminalQueued
		}
	}
	return false
}

func taskRecoveryRetrySession(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, lock, dutyRetry, operatorRetry bool) (*agentSession, error) {
	return taskRecoveryRetrySessionFor(q, t, latest, kind, lock, dutyRetry, operatorRetry, false)
}

func taskRecoveryRetrySessionFor(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, lock, dutyRetry, operatorRetry, closedProblem bool) (*agentSession, error) {
	abandonedRetry := dutyRetry && kind == "abandoned" && latest.State == db.ExecutionStateFailed &&
		deref(latest.Problem) == "unknown:abandoned"
	if !operatorRetry {
		switch kind {
		case "missing_result", "run_failed", "worker_incomplete", "stalled", "problem_unblocked", recoveryContinuationBlocked:
		case recoveryExhaustedStall:
			if !dutyRetry {
				return nil, fail(409, "This recovery cause requires an explicit retry")
			}
		case "result":
			if !dutyRetry || t.State != db.TaskStateWaiting || deref(t.WaitReason) != awaitingResult {
				return nil, fail(409, "This recovery cause does not authorize a retry")
			}
		case deliveryRecoveryCause:
			// A failed delivery stage (pr_failed, mq_failed) or an unfinished draft wakes the worker, like a closed change.
			allowed := closedProblem
			if dutyRetry && !allowed {
				stage, err := pendingRecoveryDeliveryStage(q, t)
				if err != nil {
					return nil, err
				}
				allowed = failedRecoveryDeliveryStage(stage)
			}
			if dutyRetry && !allowed {
				var err error
				allowed, err = unfinishedDraftChange(q, t, latest)
				if err != nil {
					return nil, err
				}
			}
			if !dutyRetry || !allowed {
				return nil, fail(409, "This recovery cause does not authorize a retry")
			}
		case "delivery", deliveryProofStall:
			unfinished := false
			if dutyRetry {
				var err error
				unfinished, err = unfinishedDraftChange(q, t, latest)
				if err != nil {
					return nil, err
				}
			}
			if !dutyRetry || !unfinished {
				return nil, fail(409, "This recovery cause does not authorize a retry")
			}
		default:
			if !abandonedRetry {
				return nil, fail(409, "This recovery cause does not authorize a retry")
			}
		}
	}
	if latest.Kind != db.ExecutionKindAgentRun ||
		(!abandonedRetry && (latest.Observation != db.ObservationConfirmed || deref(latest.Problem) == "unknown:abandoned")) {
		return nil, fail(409, "The previous agent turn must have a confirmed terminal observation")
	}
	if dutyRetry && deref(t.WaitReason) == awaitingResult {
		if designStageExecution(latest) {
			return nil, fail(409, "The design needs an authorized selection before implementation")
		}
		rejected, err := taskResultRejected(q, t.ID, latest.ID)
		if err != nil {
			return nil, err
		}
		if rejected {
			return nil, fail(409, "The latest result was rejected. Inspect the recorded decision before retrying.")
		}
		// A failed or confirmed closed change is the reason for retrying.
		if stage, serr := pendingRecoveryDeliveryStage(q, t); serr != nil {
			return nil, serr
		} else if !closedProblem && !failedRecoveryDeliveryStage(stage) {
			if err := requireNoTaskRecoveryDeliveryEvidence(q, t.ID); err != nil {
				// Delivery that is in but has no work report cannot be reconciled without one: a retry gets the report.
				silent, serr := installedWithoutReport(q, t)
				if serr != nil {
					return nil, serr
				}
				if !silent {
					return nil, err
				}
			}
		}
	}
	if dutyRetry && !operatorRetry {
		refused, err := taskRetryRefused(q, t.ID, latest.ID)
		if err != nil {
			return nil, err
		}
		if refused {
			return nil, fail(409, "The retained retry refusal requires a task operator's review.")
		}
	}
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
		if err == nil {
			err = fail(409, "An unreconciled receipt prevents retry")
		}
		return nil, err
	}
	if abandonedRetry {
		if err := requireNoTaskRecoveryDeliveryEvidence(q, t.ID); err != nil {
			return nil, err
		}
	}
	if err := checkDeliveryRetry(q, t, latest.ID, operatorRetry && kind == "delivery"); err != nil {
		return nil, err
	}
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return nil, err
	}
	s, err := checkTaskContinuationSession(q, t, e, lock, abandonedRetry)
	if err != nil {
		return nil, err
	}
	if s.PendingTransition != nil {
		return nil, fail(409, "A session transition is pending")
	}
	if problem, err := executionMergePermissionBlock(q, e); err != nil || problem != "" {
		if err == nil {
			err = fail(409, "Publishing is waiting for "+problem)
		}
		return nil, err
	}
	if block, err := taskRecoveryConnectionBlock(q, t.ID, e, s); err != nil {
		return nil, err
	} else if block.reason != "" {
		return nil, fail(409, block.reason)
	}
	return s, nil
}

func checkDeliveryRetry(q *Request, t db.Task, latestID string, operatorDeliveryRetry bool) error {
	proof, err := taskDeliveryProof(q, t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || deref(proof.ProjectID) != deref(t.ProjectID) {
		return err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !pr.Delivered {
		return err
	}
	_, installed := deliveryCheckInstallation(pr)
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" || proof.VerificationKey != deliveryCheckKey(t.ID, requirement, pr) {
		return nil
	}
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	req, err := taskAcceptancePolicy(t)
	// As in delivery reconciliation, unrelated malformed acceptance metadata
	// does not release a verification fence for the retained exact check.
	if !deliveryRepositoryAllowed(policy, pr) || (err == nil && !taskSelectsRetainedDelivery(t, req, pr, policy)) {
		return nil
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), proof.VerificationKey)
	if err != nil {
		return err
	}
	if err := refuseUnavailableDeliveryRetry(q, latestID, proof.VerificationKey, attempts); err != nil {
		return err
	}
	if operatorDeliveryRetry || !installed {
		return nil
	}
	_, exhausted := deliveryCheckBudget(time.Now(), installed, attempts)
	if !exhausted && !deliveryCheckRetryUnavailable(installed, attempts, latestID) {
		return nil
	}
	verified, err := taskDeliveryVerified(q, t, requirement, pr)
	if err != nil || verified {
		return err
	}
	if exhausted {
		return fail(409, "The required delivery live check exhausted its verification budget.")
	}
	return fail(409, "The latest worker turn is outside the required delivery live check.")
}

func taskRecoveryDutyStatus(q *Request, projectID string) (string, error) {
	owner, err := problemOwner(q, projectID)
	if err != nil {
		return "", err
	}
	if owner == nil {
		return " Problems duty has no assigned bot. Ask a Fleet owner to assign duty for this task.", nil
	}
	bot, err := unscoped(q, func() (botFull, error) { return readBotFull(q, *owner) })
	if err != nil {
		return "", err
	}
	if !mayAccessProjectID(q.peopleSnapshot().person(bot.Director), projectID) {
		return " The configured duty bot's director lacks project access. Ask a Fleet owner to restore the grant or assign an eligible duty bot.", nil
	}
	if bot.Paused {
		return " The configured duty bot is paused. Ask its director to resume it.", nil
	}
	return "", nil
}

type recoveryConnectionBlock struct {
	reason          string
	profileOmission bool
	missing         bool // the named connection does not exist yet
}

// Check only external connection access that the worker identified as necessary for remaining work.
// Use the same grant expansion and tool catalogue as dispatch, without minting a token.
func taskRecoveryConnectionBlock(q *Request, taskID string, e *agentExecution, s *agentSession) (recoveryConnectionBlock, error) {
	var block recoveryConnectionBlock
	if e == nil || !e.terminal() || e.Observation != "confirmed" || e.Report == nil ||
		e.Report.Outcome != "failed" || e.Report.BlockedConnection == nil || e.SessionID == "" {
		return block, nil
	}
	blocked := e.Report.BlockedConnection
	if slices.Contains(contract.ExecutorMCPServers, blocked.Connection) {
		return block, nil
	}
	if s == nil {
		var err error
		s, err = sessionMaybe(q, e.SessionID)
		if err != nil || s == nil {
			return block, err
		}
	}
	if s.ProjectID != e.ProjectID || s.TaskID != taskID || s.PipelineRunID != "" || s.BotID != "" {
		return block, nil
	}
	run := mintRun{DirectedBy: strPtr(s.DirectedBy), ProjectID: strPtr(s.ProjectID), SessionRole: s.Role, ReadOnly: s.Access == "read"}
	project := firstString(s.ProjectID, "(no project)")
	need := blocked.Connection
	if blocked.Tool != nil {
		need += "/" + *blocked.Tool
	}
	scope := fmt.Sprintf("The worker needs %s in project %s.", need, project)
	conn, err := apiConnectionMaybe(q, "connection:"+blocked.Connection)
	if err != nil {
		return block, err
	}
	switch {
	case conn == nil:
		return recoveryConnectionBlock{reason: scope + " The connection is missing.", missing: true}, nil
	case !runConnectionAllowed(q, *conn, run):
		return recoveryConnectionBlock{reason: scope + " The task session has no grant for this connection."}, nil
	case conn.Intake != "all":
		return recoveryConnectionBlock{reason: scope + " The connection intake is paused."}, nil
	}
	if blocked.Tool != nil {
		tool, offered := gatewayProviders[conn.Provider].Tools[*blocked.Tool]
		if !offered || tool.CoordinatorRequires != nil || !slices.Contains(conn.Tools, *blocked.Tool) {
			return recoveryConnectionBlock{reason: scope + " The current connection grant does not offer this tool."}, nil
		}
	}
	var profile dispatchAgentProfile
	if jsonIsObject(s.AgentConfig) {
		if err := lenientDecode(s.AgentConfig, &profile); err != nil {
			return block, err
		}
	}
	run.SessionProfile = profile.ID
	granted, err := mintSpecs(q, run, runConnections(jsonStrings(profile.Connections)))
	if err != nil {
		return block, err
	}
	if !slices.Contains(granted.names, conn.Name) {
		if granted.projectWorker && conn.Name == bugsinkConn {
			return recoveryConnectionBlock{reason: scope + " The project has no scoped Bugsink grant."}, nil
		}
		return recoveryConnectionBlock{
			reason:          scope + " The session profile does not request this connection.",
			profileOmission: true,
		}, nil
	}
	return block, nil
}

func retryTaskRecovery(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, dutyReason, operatorRequestID string) (*string, error) {
	return retryTaskRecoveryFor(q, t, latest, kind, dutyReason, operatorRequestID, false, "")
}

func retryTaskRecoveryFor(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, dutyReason, operatorRequestID string, closedProblem bool, draftMarker string) (*string, error) {
	s, err := taskRecoveryRetrySessionFor(q, t, latest, kind, true, dutyReason != "", operatorRequestID != "", closedProblem)
	if err != nil {
		return nil, err
	}
	return retryTaskRecoveryInSession(q, t, latest, s, dutyReason, operatorRequestID, draftMarker)
}

func legacyTaskResultRetry(row db.Question, data questionData) bool {
	return row.Kind == db.QuestionKindOperatorDecision && data.Idle && data.TaskRecovery == "missing_result" &&
		deref(row.AskedBy) == "fleet" && slices.Contains(jsonStrings(row.Options), idleRetryResult)
}

func lockLegacyTaskResultRetry(q *Request, questionID string) (string, error) {
	row, err := q.db().TaskQuestion(q.ctx(), questionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil || row.State != db.QuestionStateOpen {
		return "", err
	}
	var data questionData
	if err := json.Unmarshal(row.Data, &data); err != nil || !legacyTaskResultRetry(row, data) {
		return "", nil
	}
	t, err := taskRecoveryOperator(q, deref(row.TaskID))
	if err != nil {
		return "", err
	}
	if err := kitLock(q, DISPATCH); err != nil {
		return "", err
	}
	link, err := q.db().TaskExecutionLink(q.ctx(), deref(row.ExecutionID))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var sid string
	if deref(link.TaskID) == t.ID && deref(link.ProjectID) == deref(t.ProjectID) {
		sid = deref(link.SessionID)
	}
	// A send locks its session and takes a share of its task before settling questions.
	// Acquire these locks before locking the question row, even if another session sends to the task.
	if sid != "" {
		if err := kitLock(q, "session:"+sid); err != nil {
			return "", err
		}
		if _, err := sessionLocked(q, sid); err != nil && !errors.Is(err, errNotFound) {
			return "", err
		}
	}
	_, err = q.db().TaskRecoveryTaskLock(q.ctx(), t.ID)
	return sid, err
}

func applyLegacyTaskResultRetry(q *Request, t db.Task, decision db.Question, lockedSession string) error {
	// Renewing the budget can remove a deadline-stopped turn from latest-run selection.
	// Resolve the decision's target first, then apply it in the answer transaction.
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (latest.ID != deref(decision.ExecutionID) || deref(latest.SessionID) != lockedSession ||
		decision.SessionID != nil && deref(decision.SessionID) != deref(latest.SessionID)) {
		return taskRecoveryProblem(q, t, latest.ID, "", "The retry decision no longer matches the task's latest execution.", recoveryRetryRefused)
	}
	if err != nil {
		return err
	}
	if designStageExecution(latest) {
		return taskRecoveryProblem(q, t, latest.ID, "", "The previous run was a design run. Ask the designer to supply a proposal if the task has no design decision. An authorized selection is required before implementation.", recoveryRetryRefused)
	}
	rejected, err := taskResultRejected(q, t.ID, latest.ID)
	if err != nil {
		return err
	}
	if rejected {
		return taskRecoveryProblem(q, t, latest.ID, "", "The latest result was rejected. Inspect the recorded decision before offering an eligible result.", recoveryRetryRefused)
	}
	if latest.Outcome == "succeeded" {
		// The task wake reconciles a successful completion report and its result.
		return nil
	}
	s, err := taskResultRetryReady(q, t, latest, "missing_result", decision.ID)
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return taskRecoveryProblem(q, t, latest.ID, "", refusal.Msg, recoveryRetryRefused)
		}
		return err
	}
	if err := reauthorizeTaskRecovery(q, t); err != nil {
		return err
	}
	if _, err := retryTaskRecoveryInSession(q, t, latest, s, "", "", ""); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return fail(refusal.Code, refusal.Msg+" Inspect the retained task session and resolve this prerequisite before retrying.")
		}
		return err
	}
	return errors.Join(closeTaskRecoveryKind(q, t.ID, "missing_result"),
		closeTaskRecoveryKind(q, t.ID, recoveryContinuationBlocked), closeTaskRecoveryKind(q, t.ID, recoveryRetryRefused))
}

func retryTaskRecoveryInSession(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, s *agentSession, dutyReason, operatorRequestID, draftMarker string) (*string, error) {
	r, err := taskRecovery(q, t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	now := time.Now()
	if dutyReason != "" && r.TaskID == "" {
		// Match the audit's inference for legacy waits without a persisted episode.
		r.Deadline = expiredRecoveryLease(now, t, r, latest)
	}
	r, progress, err := taskRecoveryBudget(q, now, t, r)
	if err != nil {
		return nil, err
	}
	stop := recoveryBudgetStopReason(r, progress)
	if dutyReason == "" {
		stop = recoveryStopReason(now, r, progress)
	}
	if operatorRequestID == "" && stop != "" {
		return nil, fail(409, stop)
	}
	if draftMarker == "" {
		draftMarker, err = explicitDraftRecoveryMarker(q, t, latest, operatorRequestID != "")
		if err != nil {
			return nil, err
		}
	}
	if draftMarker != "" {
		progress = append(progress, draftMarker)
	} else if dutyReason != "" {
		progress, err = failedRetryDeliveryProgress(q, t, progress)
		if err != nil {
			return nil, err
		}
	}
	defer sendsPersonDecision(q)()
	continued, err := admitTaskRecoveryTurn(q, t, s, r, progress, dutyReason, operatorRequestID)
	if err != nil {
		return nil, err
	}
	if continued == nil {
		return nil, fail(409, "The task session is busy")
	}
	return &continued.ID, nil
}

type taskRecoveryOffer struct {
	existing     db.TaskBotAcceptanceRow
	task         acceptTask
	result       taskAcceptanceResult
	delivery     *deliveryMergedPR
	text         *string
	installedGap string
}

func planTaskRecoveryOffer(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, operator bool, acceptanceLatest *db.TaskAcceptanceExecutionRow) (taskRecoveryOffer, error) {
	offer, err := planOrdinaryRecoveryOffer(q, t, latest, operator, acceptanceLatest)
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code >= 500 {
		return offer, err
	}
	pr, gap, gapErr := installedHumanOffer(q, t, false)
	if gapErr != nil {
		return offer, gapErr
	}
	if gap == "" {
		return offer, err
	}
	return taskRecoveryOffer{delivery: &pr, installedGap: gap}, nil
}

func planOrdinaryRecoveryOffer(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, operator bool, acceptanceLatest *db.TaskAcceptanceExecutionRow) (taskRecoveryOffer, error) {
	var offer taskRecoveryOffer
	var existing db.TaskBotAcceptanceRow
	var err error
	if row, berr, ok := q.waitingBatch.taskBotAcceptance(t.ID); ok {
		existing, err = row, berr
	} else {
		existing, err = q.db().TaskBotAcceptance(q.ctx(), &t.ID)
	}
	if err == nil {
		var data questionData
		if json.Unmarshal(existing.Data, &data) != nil {
			return offer, fail(409, "The acceptance has invalid result data")
		}
		selected, err := eligibleOfferedTaskResult(q, t.ID, existing.ID, data, false, deref(existing.AskedBy))
		if err != nil {
			return offer, err
		}
		if selected.id != deref(existing.ExecutionID) || !selected.matches(data.ArtifactIds) {
			return offer, fail(409, "The acceptance no longer matches the eligible result")
		}
		offer.existing = existing
		return offer, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return offer, err
	}
	if result, ok, err := installedDeliveryFailedCheckResult(q, t, latest, false, nil); err != nil {
		return offer, err
	} else if ok {
		if !operator {
			return offer, fail(403, "The task's own run cannot offer an installed delivery after a failed verification turn")
		}
		summary, err := failedTurnSummary(q, latest)
		if err != nil {
			return offer, err
		}
		pr := *result.delivery
		offerText := installedChangeLabel(pr) + " Review the result of " + t.Title + ". The live check reported: " + summary
		offer.task = acceptTask{ID: t.ID, Title: t.Title, ProjectID: t.ProjectID, EarlierResult: true, FailedCheckExecutionID: latest.ID, FailedCheckSummary: summary}
		offer.result = result
		offer.delivery = result.delivery
		offer.text = &offerText
		return offer, nil
	}
	earlier := idleExecutionNeedsDecision(latest)
	result, err := eligibleTaskResultWithLatest(q, t.ID, earlier, false, false, nil, acceptanceLatest)
	if err != nil {
		return offer, err
	}
	if result.id == "" {
		return offer, fail(409, "There is no retained execution result")
	}
	rejected, err := taskResultRejected(q, t.ID, result.id)
	if err != nil {
		return offer, err
	}
	if rejected {
		return offer, fail(409, "The retained result was already rejected")
	}
	var autoAccept bool
	if !earlier {
		autoAccept, offer.delivery, err = requestedAutoAcceptance(q, t)
		if err != nil {
			return offer, err
		}
	}
	offer.task = acceptTask{ID: t.ID, Title: t.Title, ProjectID: t.ProjectID, EarlierResult: earlier, AutoAccept: autoAccept}
	offer.result = result
	return offer, nil
}

func offerTaskRecoveryResult(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, operator bool) (*string, error) {
	offer, err := planTaskRecoveryOffer(q, t, latest, operator, nil)
	if err != nil {
		return nil, err
	}
	if offer.installedGap != "" {
		return nil, retainInstalledHumanOffer(q, t, *offer.delivery, offer.installedGap, actor(q, "fleet"))
	}
	if existing := offer.existing; existing.ID != "" {
		moved, err := returnBotAcceptance(q, existing.ID, existing.ProjectID, existing.AddressedTo, "Recovery returned the existing acceptance to people.")
		if err != nil {
			return nil, err
		}
		if !moved {
			return nil, fail(409, "The acceptance changed while recovery was in progress")
		}
		return &existing.ID, nil
	}
	_, err = requestAcceptanceWithDelivery(q, offer.task, offer.result.artifacts, offer.text, actor(q, "fleet"), offer.delivery)
	return nil, err
}
