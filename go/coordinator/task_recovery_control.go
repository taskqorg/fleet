package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("problem_recover", problemRecoverOp)
}

func problemRecoverOp(q *Request, r *contract.ProblemRecoverRequest) (contract.ProblemRecoverReply, error) {
	var out contract.ProblemRecoverReply
	reason := strings.TrimSpace(r.Reason)
	if reason == "" || len([]rune(reason)) > 4000 {
		return out, fail(400, "Expected a reason of 1 to 4000 characters")
	}
	action := string(r.Action)
	if action == "supersede" {
		if strings.TrimSpace(deref(r.SourceTaskId)) == "" || strings.TrimSpace(deref(r.PrUrl)) == "" {
			return out, fail(400, "Superseding a duplicate requires sourceTaskId and prUrl")
		}
	} else if r.SourceTaskId != nil || r.PrUrl != nil {
		return out, fail(400, "sourceTaskId and prUrl apply only to supersede")
	}
	if err := kitLock(q, DISPATCH); err != nil {
		return out, err
	}
	p, err := problemFind(q, r.Id, "")
	if err != nil {
		return out, err
	}
	bot, _ := problemCaller(q)
	if bot == "" || bot != deref(p.OwnerBotID) || !mayAccessProjectID(q.person, deref(p.ProjectID)) {
		return out, fail(403, "Only the assigned duty bot with access to this project can recover the task")
	}
	if err := kitLock(q, "bot:"+bot); err != nil {
		return out, err
	}
	if p.StallStage == nil {
		duty, err := problemOwner(q, deref(p.ProjectID))
		if err != nil {
			return out, err
		}
		if bot != deref(duty) {
			return out, fail(403, "The bot no longer holds recovery duty for this project")
		}
	}
	var evidence struct {
		TaskID      string `json:"taskId"`
		ExecutionID string `json:"executionId"`
	}
	if p.Source != "task-recovery" || p.State != "open" ||
		json.Unmarshal(p.Data, &evidence) != nil || evidence.TaskID == "" {
		return out, fail(409, "Expected an open task recovery Problem")
	}
	if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), evidence.TaskID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = errNotFound
		}
		return out, err
	}
	t, err := taskLoad(q, evidence.TaskID)
	if err != nil {
		return out, err
	}
	kind, matches := strings.CutPrefix(p.Cause, taskRecoveryCause(t.ID, ""))
	if !matches || deref(t.ProjectID) != deref(p.ProjectID) || !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return out, fail(409, "The Problem no longer matches an open, unpaused task")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if evidence.ExecutionID != "" && latest.ID != evidence.ExecutionID {
		return out, fail(409, "The Problem describes an earlier execution")
	}
	if err := recoveryControlReady(q, t, latest, kind, action); err != nil {
		return out, err
	}
	switch action {
	case "retry":
		out.ExecutionId, err = retryTaskRecovery(q, t, latest, kind, true)
	case "offer":
		out.QuestionId, err = offerTaskRecoveryResult(q, t, latest)
	case "fail":
		if t.State == db.TaskStateQueued && kind != "dependency" {
			return out, fail(409, "The task is queued for work")
		}
		_, err = taskTransition(q, t.ID, "recovery_fail", "")
	case "supersede":
		reason, err = supersedeTaskRecovery(q, t, latest, strings.TrimSpace(*r.SourceTaskId), strings.TrimSpace(*r.PrUrl), reason)
	default:
		return out, fail(400, "Expected retry, offer, fail or supersede")
	}
	if err != nil {
		return out, err
	}
	if err := audit(q, "task:"+t.ID, "recovery", nil, action,
		auditExtra{ProjectID: t.ProjectID, Reason: problemCode(p.Seq) + " · " + reason}); err != nil {
		return out, err
	}
	if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Note: &reason}); err != nil {
		return out, err
	}
	if err := problemClose(q, p.Cause); err != nil {
		return out, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	if err == nil {
		out.Problem = problemOut(q, p)
	}
	return out, err
}

func supersedeTaskRecovery(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, sourceID, prURL, reason string) (string, error) {
	if latest.ID != "" && (latest.Observation != db.ObservationConfirmed || deref(latest.Problem) == "unknown:abandoned") {
		return "", fail(409, "The previous execution's outcome is unconfirmed")
	}
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
		if err == nil {
			err = fail(409, "An unreconciled receipt prevents supersession")
		}
		return "", err
	}
	if err := requireNoTaskRecoveryDeliveryEvidence(q, t.ID); err != nil {
		return "", err
	}
	if code := strings.ToUpper(sourceID); strings.HasPrefix(code, "T-") && codePattern.FindString(code) == code {
		found, err := resolveCodes(q, []string{code})
		if err != nil {
			return "", err
		}
		if found[code].Id == "" {
			return "", errNotFound
		}
		sourceID = found[code].Id
	}
	source, err := taskLoad(q, sourceID)
	if err != nil {
		return "", err
	}
	if source.ID == t.ID || t.ProjectID == nil || deref(source.ProjectID) != *t.ProjectID || source.State != db.TaskStateCompleted {
		return "", fail(409, "Expected a different completed task in the same project")
	}
	pr, err := verifiedSupersedingDelivery(q, t, source, prURL)
	if err != nil {
		return "", err
	}
	// Cancel through the normal transition. A superseded task has no accepted result of its own.
	if _, err := taskTransition(q, t.ID, "cancel", ""); err != nil {
		return "", err
	}
	evidence := struct {
		TaskID   string           `json:"taskId"`
		Delivery deliveryMergedPR `json:"delivery"`
	}{source.ID, pr}
	if err := audit(q, "task:"+t.ID, "superseded_by", nil, evidence,
		auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
		return "", err
	}
	return fmt.Sprintf("Superseded by %s (%s). %s", firstString(deref(source.Code), source.ID), pr.URL, reason), nil
}

func recoveryControlReady(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind, action string) error {
	linked, err := q.db().TaskRecoveryProblems(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	for _, item := range linked {
		if item.QuestionID == nil {
			continue
		}
		open, err := q.db().ProblemQuestionOpen(q.ctx(), *item.QuestionID)
		if err != nil {
			return err
		}
		if open {
			return fail(409, "A human decision is pending on this task's recovery")
		}
	}
	pending, err := unscoped(q, func() (bool, error) {
		if pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID); err != nil || pending {
			return pending, err
		}
		active, err := q.db().TaskCancelLinkedExecutions(q.ctx(), &t.ID)
		return len(active) != 0, err
	})
	if err != nil {
		return err
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: latest.SessionID})
	if err != nil {
		return err
	}
	if pending || reply {
		return fail(409, "Task work or an answer continuation is pending")
	}
	if kind == "stalled" {
		offering := false
		if action == "offer" {
			_, err := q.db().TaskBotAcceptance(q.ctx(), &t.ID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			offering = err == nil
		}
		pending, err := q.db().TaskLivenessWakePending(q.ctx(), db.TaskLivenessWakePendingParams{TaskID: t.ID, Offering: offering})
		if err != nil {
			return err
		}
		if pending {
			return fail(409, "A task lifecycle wake is pending")
		}
	}
	if action != "offer" && kind != prCIRecovery {
		stages, err := taskDeliveryStages(q, []string{t.ID})
		if err != nil {
			return err
		}
		if deliveryInFlight(stages[t.ID]) {
			return fail(409, "The task's delivery is still pending")
		}
	}
	blocked, err := waitReason(q, t.ID)
	if err != nil {
		return err
	}
	if blocked != "" && !(blocked == "dependency" && kind == "dependency" && action == "fail") {
		return fail(409, "The task has an unresolved "+blocked)
	}
	if kind == "dependency" {
		failed, err := unscoped(q, func() (bool, error) { return q.db().TaskUnresolvableDependency(q.ctx(), t.ID) })
		if err != nil {
			return err
		}
		if !failed {
			return fail(409, "The failed dependency is no longer current")
		}
	}
	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	if len(offers) > 0 && action != "offer" {
		return fail(409, "A result is already awaiting acceptance")
	}
	return nil
}

func requireNoTaskRecoveryDeliveryEvidence(q *Request, taskID string) error {
	if _, err := q.db().TaskDeliveryProof(q.ctx(), taskID); !errors.Is(err, pgx.ErrNoRows) {
		if err == nil {
			err = fail(409, "The task already has scoped delivery evidence to reconcile")
		}
		return err
	}
	refs, err := q.db().TaskDeliveryForgeRefs(q.ctx(), []string{taskID})
	if err == nil && len(refs) != 0 {
		return fail(409, "The task already has scoped delivery evidence to reconcile")
	}
	return err
}

func taskRecoveryRetrySession(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, lock, dutyRetry bool) (*agentSession, error) {
	abandonedRetry := dutyRetry && kind == "abandoned" && latest.State == db.ExecutionStateFailed &&
		deref(latest.Problem) == "unknown:abandoned"
	switch kind {
	case "missing_result", "run_failed", "worker_incomplete", "stalled", "problem_unblocked", recoveryContinuationBlocked:
	default:
		if !abandonedRetry {
			return nil, fail(409, "This recovery cause does not authorize a retry")
		}
	}
	if latest.Kind != db.ExecutionKindAgentRun ||
		(!abandonedRetry && (latest.Observation != db.ObservationConfirmed || deref(latest.Problem) == "unknown:abandoned")) {
		return nil, fail(409, "The previous agent turn must have a confirmed terminal observation")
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
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return nil, err
	}
	if e != nil {
		e.DirectedBy = deref(latest.DirectedBy)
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
	if reason, err := taskRecoveryConnectionBlock(q, t.ID, e, s); err != nil {
		return nil, err
	} else if reason != "" {
		return nil, fail(409, reason)
	}
	return s, nil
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

// Check only external connection access that the worker identified as necessary for remaining work.
// Use the same grant expansion and tool catalogue as dispatch, without minting a token.
func taskRecoveryConnectionBlock(q *Request, taskID string, e *agentExecution, s *agentSession) (string, error) {
	if e == nil || !e.terminal() || e.Observation != "confirmed" || e.Report == nil ||
		e.Report.Outcome != "failed" || e.Report.BlockedConnection == nil || e.SessionID == "" {
		return "", nil
	}
	blocked := e.Report.BlockedConnection
	if slices.Contains(contract.ExecutorMCPServers, blocked.Connection) {
		return "", nil
	}
	if s == nil {
		var err error
		s, err = sessionMaybe(q, e.SessionID)
		if err != nil || s == nil {
			return "", err
		}
	}
	if s.ProjectID != e.ProjectID || s.TaskID != taskID || s.PipelineRunID != "" || s.BotID != "" {
		return "", nil
	}
	run := mintRun{DirectedBy: strPtr(s.DirectedBy), ProjectID: strPtr(s.ProjectID)}
	project := firstString(s.ProjectID, "(no project)")
	need := blocked.Connection
	if blocked.Tool != nil {
		need += "/" + *blocked.Tool
	}
	scope := fmt.Sprintf("The worker needs %s in project %s.", need, project)
	conn, err := apiConnectionMaybe(q, "connection:"+blocked.Connection)
	if err != nil {
		return "", err
	}
	switch {
	case conn == nil:
		return scope + " The connection is missing.", nil
	case !runConnectionAllowed(q, *conn, run):
		return scope + " The task session has no grant for this connection.", nil
	case conn.Intake != "all":
		return scope + " The connection intake is paused.", nil
	}
	var profile dispatchAgentProfile
	if jsonIsObject(s.AgentConfig) {
		if err := lenientDecode(s.AgentConfig, &profile); err != nil {
			return "", err
		}
	}
	requested, err := accessExpand(q, run, runConnections(jsonStrings(profile.Connections)))
	if err != nil {
		return "", err
	}
	if !slices.Contains(requested, conn.Name) {
		return scope + " The session profile does not request this connection.", nil
	}
	if blocked.Tool != nil {
		tool, offered := gatewayProviders[conn.Provider].Tools[*blocked.Tool]
		if !offered || tool.CoordinatorRequires != nil || !slices.Contains(conn.Tools, *blocked.Tool) {
			return scope + " The current connection grant does not offer this tool.", nil
		}
	}
	return "", nil
}

func retryTaskRecovery(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, kind string, dutyRetry bool) (*string, error) {
	s, err := taskRecoveryRetrySession(q, t, latest, kind, true, dutyRetry)
	if err != nil {
		return nil, err
	}
	return retryTaskRecoveryInSession(q, t, s)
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
	s, err := taskResultRetryReady(q, t, latest, "missing_result")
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
	if _, err := retryTaskRecoveryInSession(q, t, s); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return fail(refusal.Code, refusal.Msg+" Inspect the retained task session and resolve this prerequisite before retrying.")
		}
		return err
	}
	return errors.Join(closeTaskRecoveryKind(q, t.ID, "missing_result"),
		closeTaskRecoveryKind(q, t.ID, recoveryContinuationBlocked), closeTaskRecoveryKind(q, t.ID, recoveryRetryRefused))
}

func retryTaskRecoveryInSession(q *Request, t db.Task, s *agentSession) (*string, error) {
	r, err := q.db().TaskRecoveryGet(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	now := time.Now()
	r, progress, err := taskRecoveryBudget(q, now, t, r)
	if err != nil {
		return nil, err
	}
	if stop := recoveryStopReason(now, r, progress); stop != "" {
		return nil, fail(409, stop)
	}
	continued, err := admitTaskRecoveryTurn(q, t, s, r, progress)
	if err != nil {
		return nil, err
	}
	if continued == nil {
		return nil, fail(409, "The task session is busy")
	}
	return &continued.ID, nil
}

func offerTaskRecoveryResult(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow) (*string, error) {
	existing, err := q.db().TaskBotAcceptance(q.ctx(), &t.ID)
	if err == nil {
		var data questionData
		if json.Unmarshal(existing.Data, &data) != nil {
			return nil, fail(409, "The acceptance has invalid result data")
		}
		selected, err := eligibleOfferedTaskResult(q, t.ID, data, false, deref(existing.AskedBy))
		if err != nil {
			return nil, err
		}
		if selected.id != deref(existing.ExecutionID) || !selected.matches(data.ArtifactIds) {
			return nil, fail(409, "The acceptance no longer matches the eligible result")
		}
		moved, err := returnBotAcceptance(q, existing.ID, existing.ProjectID, existing.AddressedTo, "The duty bot handed the existing acceptance to people.")
		if err != nil {
			return nil, err
		}
		if !moved {
			return nil, fail(409, "The acceptance changed while recovery was in progress")
		}
		return &existing.ID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	earlier := idleExecutionNeedsDecision(latest)
	result, err := eligibleTaskResult(q, t.ID, earlier, false, false, nil)
	if err != nil {
		return nil, err
	}
	if result.id == "" {
		return nil, fail(409, "There is no retained execution result")
	}
	rejected, err := q.db().TaskDeliveryRejections(q.ctx(), &t.ID)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(rejected, func(r db.TaskDeliveryRejectionsRow) bool { return r.ExecutionID == result.id }) {
		return nil, fail(409, "The retained result was already rejected")
	}
	var autoAccept bool
	var delivery *deliveryMergedPR
	if !earlier && !result.humanOnly {
		autoAccept, delivery, err = requestedAutoAcceptance(q, t)
		if err != nil {
			return nil, err
		}
	}
	id, err := requestAcceptanceWithDelivery(q, acceptTask{
		ID: t.ID, Title: t.Title, ProjectID: t.ProjectID, EarlierResult: earlier, HumanOnly: !autoAccept, AutoAccept: autoAccept,
	}, result.artifacts, nil, actor(q, "fleet"), delivery)
	return &id, err
}
