// Reading and requesting a delivery check from outside the automatic route (docs/contracts/task-lifecycle.md,
// Requested check). The admission, the verifier, the budget and the result rules are the automatic route's own.
package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("task_delivery_check", taskDeliveryCheck)
	op("task_delivery_check_request", taskDeliveryCheckRequest)
}

const (
	deliveryReportShown       = 4000
	deliveryMeasurementsShown = 50

	// TaskDeliveryCheckView.status and .decision (contracts/ops-tasks.schema.json).
	deliveryCheckEligible      = "eligible"
	deliveryCheckRunning       = "running"
	deliveryCheckReported      = "reported"
	deliveryCheckVerified      = "verified"
	deliveryCheckBlocked       = "blocked"
	deliveryAccepted           = "accepted"
	deliveryAwaitingAcceptance = "awaiting_acceptance"
	deliveryNotDecided         = "not_decided"
)

// deliveryCheckCase: one reading of a task's check, with what an eligible request admits.
type deliveryCheckCase struct {
	view      contract.TaskDeliveryCheckView
	task      db.Task
	pr        deliveryMergedPR
	gap       *agentExecution
	verifier  deliveryVerifier
	placement deliveryCheckPlacement
	reads     []string
	attempts  int
	replay    bool // a signals_read gap: an outside Hub reader observes it, no run starts
}

func taskDeliveryCheck(q *Request, r *contract.TaskDeliveryCheckRequest) (contract.TaskDeliveryCheckReply, error) {
	c, err := deliveryCheckRead(q, r.TaskId, time.Now())
	project := deref(c.task.ProjectID)
	if err == nil && c.view.CheckKey != nil && !isViewer(q.person) && mayWriteIn(q.person, project) &&
		q.person.Email == deref(c.task.DirectedBy) && (!byAgent(q) || firstString(q.hubProject, q.agentRunProject) == project) {
		c.view.RefusedCheck, err = readRefusedDeliveryCheck(q, c.task, *c.view.CheckKey)
	}
	return c.view, err
}

func taskDeliveryCheckRequest(q *Request, r *contract.TaskDeliveryCheckRequestRequest) (contract.TaskDeliveryCheckRequestReply, error) {
	var none contract.TaskDeliveryCheckRequestReply
	if !idOK(r.TaskId) || strings.TrimSpace(r.CheckKey) == "" {
		return none, fail(400, "Expected taskId and the checkKey that task_delivery_check returned")
	}
	// The global write lock of this operation and these two serialize requests with each other and with the automation.
	if err := kitLock(q, DISPATCH); err != nil {
		return none, err
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
		return none, err
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return none, err
	}
	if !mayWriteIn(q.person, deref(t.ProjectID)) {
		return none, fail(403, "This actor cannot request a delivery check")
	}
	now := time.Now()
	c, err := deliveryCheckRead(q, r.TaskId, now)
	if err != nil {
		return none, err
	}
	if c.view.CheckKey == nil || *c.view.CheckKey != r.CheckKey {
		return none, fail(409, "The delivery or its criterion changed. Read task_delivery_check again.")
	}
	switch c.view.Status {
	case deliveryCheckBlocked:
		return none, fail(409, c.view.Reason+" Responsible: "+c.view.Responsible+".")
	case deliveryCheckEligible:
	default:
		return c.view, nil // running, reported or verified: the same run, nothing new
	}
	admit := func() error { return admitRequestedDeliveryCheck(q, now, c, r.CheckKey) }
	if c.replay {
		admit = func() error { return startSignalReplay(q, now, c) }
	}
	if err := admit(); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return none, fail(409, strings.TrimSuffix(refusal.Msg, ".")+". Responsible: task director "+deref(c.task.DirectedBy)+".")
		}
		return none, err
	}
	c, err = deliveryCheckRead(q, r.TaskId, now)
	return c.view, err
}

// admitRequestedDeliveryCheck acts as Fleet, as the automatic pass does: the run belongs to the task's director, and
// the requester gets no right from it.
func admitRequestedDeliveryCheck(q *Request, now time.Time, c deliveryCheckCase, key string) error {
	return unscopedNoVal(q, func() error {
		fleet := *q
		fleet.person, fleet.agent, fleet.hubFleet, fleet.hubProject = nil, "", nil, ""
		signature := deliveryRoleSignature(c.reads)
		requirement := deref(c.view.Criterion)
		input, err := deliveryCheckInput(&fleet, c.task, c.pr, requirement, key)
		if err != nil {
			return err
		}
		run, err := admitRoleDeliveryCheck(&fleet, c.task, c.gap, "verify-delivery:"+key+":corrected:"+signature,
			input, key, c.reads, c.verifier, c.placement)
		if err != nil {
			return err
		}
		if run == nil {
			return fail(409, "The task's conversation cannot take the check now. Read task_delivery_check again later.")
		}
		if err := fleet.db().TaskDeliveryCheckBreakerOpen(fleet.ctx(), db.TaskDeliveryCheckBreakerOpenParams{
			TaskID: c.task.ID, ProjectID: c.task.ProjectID, Signature: signature, VerificationKey: key, ExecutionID: c.gap.ID,
		}); err != nil {
			return err
		}
		return recordCorrectedDeliveryCheck(&fleet, now, c.task, key, signature, run.ID, c.attempts+1)
	})
}

// deliveryCheckRead reads the task under the caller's scope, then the check records of that one task.
func deliveryCheckRead(q *Request, taskID string, now time.Time) (deliveryCheckCase, error) {
	var c deliveryCheckCase
	if !idOK(taskID) {
		return c, fail(400, "Expected taskId")
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return c, err
	}
	if q.person != nil && !mayAccessProjectID(q.person, deref(t.ProjectID)) || q.hubProject != "" && deref(t.ProjectID) != q.hubProject {
		return c, errNotFound
	}
	dependents, err := deliveryCheckDependents(q, t)
	if err != nil {
		return c, err
	}
	err = unscopedNoVal(q, func() error {
		c, err = deliveryCheckState(q, t, now)
		return err
	})
	c.view.Dependents = dependents
	return c, err
}

// deliveryCheckDependents: the tasks that wait for this one, as far as the caller may see them.
func deliveryCheckDependents(q *Request, t db.Task) ([]contract.TaskDeliveryCheckDependent, error) {
	out := []contract.TaskDeliveryCheckDependent{}
	rows, err := q.db().TaskDependencyDownstream(q.ctx(), t.ID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		d, err := taskLoad(q, row.TaskID)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		waits, err := waitReason(q, d.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, contract.TaskDeliveryCheckDependent{TaskId: d.ID, TaskCode: d.Code, State: string(d.State),
			Ready: waits == "", WaitsFor: optStr(waits)})
	}
	return out, nil
}

func deliveryCheckState(q *Request, t db.Task, now time.Time) (deliveryCheckCase, error) {
	c := deliveryCheckCase{task: t}
	v := &c.view
	director := "task director " + deref(t.DirectedBy)
	*v = contract.TaskDeliveryCheckView{TaskId: t.ID, TaskCode: t.Code, MaxAttempts: deliveryCheckMaxAttempts,
		Measurements: []contract.TaskDeliveryCheckMeasurement{}, Decision: deliveryNotDecided,
		CountedReason: "No result of this check has counted.", Responsible: director}
	blocked := func(reason, next string) (deliveryCheckCase, error) {
		v.Status, v.Reason, v.NextAction = deliveryCheckBlocked, reason, next
		return c, nil
	}
	const resolve = "Resolve the reason, then read task_delivery_check again."

	if err := deliveryCheckDecision(q, t, v); err != nil {
		return c, err
	}
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" {
		return blocked("The task has no required live check that Fleet can read.", resolve)
	}
	v.Criterion = &requirement
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (proof.VerificationKey == "" || deref(proof.ProjectID) != deref(t.ProjectID)) {
		return deliveryCheckUndelivered(q, c)
	}
	if err != nil {
		return c, err
	}
	pr, err := shownDelivery(q, t, proof)
	if err != nil {
		return c, err
	}
	c.pr = pr
	key := proof.VerificationKey
	v.CheckKey, v.PullRequest, v.Release, v.MergeSha = &key, optStr(pr.URL), optStr(pr.Release), optStr(pr.MergeSHA)
	if key != deliveryCheckKey(t.ID, requirement, pr) {
		return blocked("The criterion or the delivery changed after the delivery was recorded.", resolve)
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), key)
	if err != nil {
		return c, err
	}
	c.attempts, v.Attempts = len(attempts), int64(len(attempts))

	// The run of record is the last admitted one.
	var last *agentExecution
	var check *deliveryCheckSession
	if len(attempts) > 0 {
		if last, err = executionMaybe(q, attempts[len(attempts)-1].ExecutionID); err != nil {
			return c, err
		}
	}
	if last != nil {
		s, err := sessionMaybe(q, last.SessionID)
		if err != nil {
			return c, err
		}
		if s != nil {
			check = deliveryCheckOf(s.rest)
		}
		v.ExecutionId, v.ExecutionState = &last.ID, ptr(string(last.State))
		if last.Report != nil {
			v.Report = optStr(clipRunes(deref(last.Report.Summary), deliveryReportShown))
		}
		if check != nil {
			v.Reads = check.Reads
			if s.Role != "" {
				v.VerifierRole = &s.Role
			}
		}
	}
	if err := deliveryCheckMeasurements(q, t.ID, key, v); err != nil {
		return c, err
	}

	verified, _, err := taskDeliveryVerification(q, t, requirement, pr)
	if err != nil {
		return c, err
	}
	if verified {
		v.Status, v.Counted = deliveryCheckVerified, true
		v.Reason = "The live check of this installation is verified."
		v.CountedReason = "An affirmative result of this delivery and criterion counted."
		switch v.Decision {
		case deliveryAccepted:
			v.NextAction, v.Responsible = "None.", "none"
		case deliveryAwaitingAcceptance:
			v.NextAction = "A person accepts or rejects the offered result."
		default:
			v.NextAction = "Fleet settles acceptance by the project's rules. Read task_delivery_check again."
		}
		return c, nil
	}
	if last != nil && !last.terminal() {
		v.Status, v.Reason = deliveryCheckRunning, "A check run of this delivery is not finished."
		v.NextAction, v.CountedReason = "Wait, then read task_delivery_check again.", "The check is still running."
		if v.VerifierRole != nil {
			v.Responsible = "verifier role " + *v.VerifierRole
		}
		return c, nil
	}
	if check != nil && check.Key == key {
		v.Status = deliveryCheckReported
		v.Reason = "The requested check ended and its result did not count."
		v.CountedReason = deliveryNotCounted(last, key)
		v.NextAction = "Read the report and the recovery Problem. This gap gets no further check turn; the director decides with problem_recover."
		return c, nil
	}

	if t.AcceptedAt != nil || !openTask[string(t.State)] {
		return blocked("The task is closed.", "None.")
	}
	if taskStopped(t) || scheduledAhead(t, now) {
		return blocked("The task is paused, held, scheduled for later or being finished outside Fleet.", resolve)
	}
	waits, err := waitReason(q, t.ID)
	if err != nil {
		return c, err
	}
	if waits != "" {
		return blocked("The task waits for a "+waits+".", resolve)
	}
	if !deliveryRepositoryAllowed(deliveryPolicyForProject(q, deref(t.ProjectID)), pr) {
		return blocked("The retained delivery repository is no longer allowed for the project.", resolve)
	}
	if _, installed := deliveryCheckInstallation(pr); !installed || !taskDeliveryInstalled(pr) {
		return blocked("The delivery is not verified as installed.", resolve)
	}
	disposition, err := evaluateInstalledDisposition(q, t, nil, now)
	if err != nil {
		return c, err
	}
	if disposition.blocked != "" {
		return blocked(disposition.blocked, resolve)
	}

	row, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	latest, err := executionMaybe(q, row.ID)
	if err != nil {
		return c, err
	}
	gap, err := deliveryUnavailableCheck(q, latest, key, attempts)
	if err != nil {
		return c, err
	}
	if gap == nil {
		return blocked("No telemetry or Problem read gap is recorded for this delivery; the automatic check owns it.", "Wait for the automatic check.")
	}
	c.gap = gap
	if v.Report == nil {
		v.Report = optStr(clipRunes(deref(gap.Report.Summary), deliveryReportShown))
	}
	v.CountedReason = "The last check report is a gap: the run could not observe the result."
	if deliveryReplayGap(t, deref(gap.Report.Summary)) {
		if err := checkDeliveryGapReport(q, t, gap, key); err != nil {
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code == 409 {
				return blocked(refusal.Msg, resolve)
			}
			return c, err
		}
		err := signalReplayState(q, &c)
		return c, err
	}
	if missing := deliveryWorkReportGap(t, deref(gap.Report.Summary)); missing != "" {
		return blocked(deliveryWorkReportUnavailable+" Reported: "+missing+".",
			"Follow the recovery Problem: a scoped check and its saved evidence are required.")
	}
	c.reads = deliveryRoleReads(t, deref(gap.Report.Summary))
	if c.reads == nil {
		return blocked("The recorded gap is not only a missing telemetry or Problem read, or the task is visual.",
			"Follow the recovery Problem: its own rules apply to this gap.")
	}
	v.Reads = c.reads
	pending, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &t.ID})
	if err != nil {
		return c, err
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: row.SessionID})
	if err != nil {
		return c, err
	}
	if pending || reply {
		return blocked("The task has an active run, linked work or an answer that is not delivered yet.", resolve)
	}
	breaker, err := q.db().TaskDeliveryCheckBreaker(q.ctx(), db.TaskDeliveryCheckBreakerParams{TaskID: t.ID, Signature: deliveryRoleSignature(c.reads)})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	if breaker.ResumedBy != nil {
		return blocked("This task already had its one corrected check for these reads.",
			"The director decides with problem_recover.")
	}
	if len(attempts) >= deliveryCheckMaxAttempts {
		return blocked("The delivery verification retry budget is exhausted.", "The director decides with problem_recover.")
	}
	refused, err := taskRetryRefused(q, t.ID, gap.ID)
	if err != nil {
		return c, err
	}
	replay, err := taskRecoveryReplayBlocked(q, t.ID, strPtr(gap.SessionID))
	if err != nil {
		return c, err
	}
	if refused || replay {
		return blocked("A retry prerequisite or an unreconciled reply blocks another turn.", "Settle the recovery Problem first.")
	}
	if err := checkDeliveryGapReport(q, t, gap, key); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return blocked(refusal.Msg, resolve)
		}
		return c, err
	}
	verifier, refusal, err := deliveryCheckVerifier(q, t, gap, c.reads)
	if err != nil {
		return c, err
	}
	if refusal != "" {
		return blocked(refusal, "Map a role whose profile has Fleet operations, or restore the director's access.")
	}
	c.verifier, v.VerifierRole = verifier, &verifier.role
	if c.placement, err = deliveryRolePlacement(q, t, gap, requirement); err != nil {
		return c, err
	}
	v.Status = deliveryCheckEligible
	v.Reason = "Role " + verifier.role + " can run one corrected check. A host is chosen when it starts."
	v.NextAction = "Call task_delivery_check_request with this taskId and checkKey."
	v.Responsible = director + " or any person with write access to the project"
	return c, nil
}

// deliveryCheckUndelivered: before publication the reading says who could run the named Fleet reads, or why nobody can.
func deliveryCheckUndelivered(q *Request, c deliveryCheckCase) (deliveryCheckCase, error) {
	v := &c.view
	v.Status, v.Reason = deliveryCheckBlocked, "Fleet retains no delivery of this task."
	v.NextAction = "Resolve the reason, then read task_delivery_check again."
	row, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &c.task.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	// The author is the task's last run, before the first one the profile of the worker role.
	author := &agentExecution{SessionID: deref(row.SessionID)}
	if row.ID != "" {
		e, err := executionMaybe(q, row.ID)
		if err != nil {
			return c, err
		}
		if e != nil {
			author = e
		}
	} else if profile := roleProfile(q, presetSettingsOf(projectSettingsOf(q, deref(c.task.ProjectID))).Roles["worker"]); profile != nil {
		author.AgentConfig = jsonBytes(profile)
	}
	ahead, err := deliveryVerifierAhead(q, c.task, author)
	if err != nil || ahead.reads == nil {
		return c, err
	}
	v.Reads = ahead.reads
	v.Reason += " " + ahead.message
	if ahead.role == "" {
		v.NextAction = "Map a role whose profile has Fleet operations, or restore the director's access. Publication is not blocked."
		return c, nil
	}
	v.VerifierRole = &ahead.role
	v.NextAction = "Publish and install the change; the check starts by its own rules."
	return c, nil
}

// deliveryNotCounted says why the finished check's report is not a result.
func deliveryNotCounted(e *agentExecution, key string) string {
	switch {
	case e.Report == nil:
		return "The check run ended without a report."
	case hasDeliveryGapReport(e, key):
		return "The check reported a gap (" + string(*e.Report.LiveCheckGap) + "): the result was not observed."
	case e.Report.Outcome != "succeeded":
		return "The check reported a failure."
	}
	return "The report does not count for the current installation and criterion."
}

// deliveryCheckDecision: the acceptance decision and the open delivery recovery Problem.
func deliveryCheckDecision(q *Request, t db.Task, v *contract.TaskDeliveryCheckView) error {
	if t.AcceptedAt != nil {
		v.Decision = deliveryAccepted
	} else {
		open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			v.Decision = deliveryAwaitingAcceptance
		}
	}
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(t.ID, "delivery"))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	v.ProblemId, v.ProblemReason = &p.ID, optStr(clipRunes(jsonPathString(p.Data, "reason"), deliveryReportShown))
	return nil
}

// deliveryCheckMeasurements: the saved facts, without samples (telemetry_query {measurementId} reads those).
func deliveryCheckMeasurements(q *Request, taskID, key string, v *contract.TaskDeliveryCheckView) error {
	rows, err := q.db().TelemetryCheckReadByCheck(q.ctx(), db.TelemetryCheckReadByCheckParams{TaskID: taskID, CheckKey: key})
	if err != nil {
		return err
	}
	if len(rows) > deliveryMeasurementsShown {
		rows = rows[len(rows)-deliveryMeasurementsShown:]
	}
	for _, row := range rows {
		var f telemetryMeasurementFacts
		if err := json.Unmarshal(row.Facts, &f); err != nil {
			return err
		}
		v.Measurements = append(v.Measurements, contract.TaskDeliveryCheckMeasurement{Id: row.ID, ExecutionId: row.ExecutionID,
			Complete: f.Complete, Reason: f.Reason, Count: f.Count, Unit: optStr(f.Unit), ObservedAt: deref(f.ObservedAt),
			From: f.From, To: f.To, Release: f.Release})
	}
	return nil
}
