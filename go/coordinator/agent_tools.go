// Agent tools: /api/hosts/agent-tools MCP server, tool binding, director/focus scoping, and agent-callable operations.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"

	"github.com/jackc/pgx/v5"
)

func agentAsk(q *Request, r *contract.AskRequest) (contract.AskReply, error) {
	eid := deref(r.ExecutionId)
	if eid == "" {
		return nil, fail(400, "Expected executionId")
	}
	e, err := getExecution(q, eid)
	if err != nil {
		return nil, err
	}
	if rid := deref(r.Resume); rid != "" {
		if r.Question != nil || r.RequestId != nil || r.TaskId != nil || r.Options != nil || r.TaskLaunch != nil {
			return nil, fail(400, "Use question + requestId for a fresh ask, or resume=<questionId> alone to read an existing answer; resume is not continuation prose")
		}
		row, err := q.db().TaskAskerQuestion(q.ctx(), rid)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound
		}
		if err != nil {
			return nil, err
		}
		qu, err := agentQuestionOf(row)
		if err != nil {
			return nil, err
		}
		if qu.ExecutionID != e.ID && qu.SessionID != e.SessionID {
			return nil, fail(403, "Question belongs to another session")
		}
		if qu.State == "answered" {
			if err := kitLock(q, "session:"+qu.SessionID); err != nil {
				return nil, err
			}
			if err := q.db().TaskWakeAnswer(q.ctx(), rid); err != nil {
				return nil, err
			}
			if err := q.db().TaskWakeClaimAnswerRead(q.ctx(), db.TaskWakeClaimAnswerReadParams{
				ID: "reply:" + rid, ExecutionID: e.ID, SessionID: qu.SessionID,
			}); err != nil {
				return nil, err
			}
			if err := kitNotify(q, taskWakeQueue); err != nil {
				return nil, err
			}
		}
		return recOf(qu), nil
	}
	rid := deref(r.RequestId)
	if rid == "" {
		return nil, fail(400, "Expected requestId")
	}
	question := deref(r.Question)
	taskLaunch := isTrue(r.TaskLaunch)
	link, err := q.db().AgentExecutionLink(q.ctx(), eid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	taskID, projectID := deref(link.TaskID), deref(link.ProjectID)
	explicit := r.TaskId != nil || bodyKeys(q)["taskId"]
	if explicit {
		tid := deref(r.TaskId)
		if tid == "" {
			return nil, fail(400, "Expected taskId")
		}
		t, err := taskRow(q, tid)
		if err != nil {
			return nil, err
		}
		tp := agentView[struct {
			ProjectID string `json:"project_id"`
		}](t).ProjectID
		if !mayAccessProjectID(q.person, tp) {
			return nil, fail(403, "Task project is outside caller grants")
		}
		if (taskID != "" && taskID != tid) || (projectID != "" && projectID != tp) {
			return nil, fail(409, "Question task conflicts with the execution task or project")
		}
		taskID, projectID = tid, tp
	}
	if taskID != "" {
		if err := q.db().TaskLifecycleLock(q.ctx(), taskID); err != nil {
			return nil, err
		}
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return nil, err
	}
	if projectID == "" {
		projectID = s.ProjectID
	}
	if strings.TrimSpace(question) == "" {
		return nil, refuseEmptyQuestion(q, "agent", taskID, projectID, "execution:"+eid)
	}
	if old, err := agentQuestionsList(q, db.AgentQuestionsParams{ExecutionID: &eid, RequestID: &rid}); err != nil {
		return nil, err
	} else if len(old) > 0 {
		if old[0].Question != question || deref(old[0].TaskID) != taskID || !slices.Equal(old[0].Options, r.Options) ||
			old[0].TaskLaunch != taskLaunch {
			return nil, fail(409, "Question identity conflict")
		}
		return recOf(old[0]), nil
	}

	options, err := questionOptions(r.Options)
	if err != nil {
		return nil, err
	}
	existing, err := reusableTaskDecision(q, questionAsk{
		TaskID: taskID, ProjectID: projectID, TaskLaunch: taskLaunch, Text: question, Options: options,
	}, true)
	if err != nil {
		return nil, err
	}
	if existing.ID != "" {
		joined, err := agentQuestionOf(existing)
		if err != nil {
			return nil, err
		}
		joined.rest = nil
		out := recOf(joined)
		out["reused"], out["code"], out["addressedTo"] = jsonBytes(true), jsonBytes(existing.Code), jsonBytes(existing.AddressedTo)
		return out, nil
	}
	if taskLaunch {
		if err := checkTaskLaunchQuestion(q, taskID, projectID); err != nil {
			return nil, err
		}
	}
	if explicit {
		if err := withdrawIdleDecision(q, taskID); err != nil {
			return nil, err
		}
	}
	qu := agentQuestion{ID: newID(), ExecutionID: eid, SessionID: e.SessionID, ProjectID: agentOpt(projectID), TaskID: agentOpt(taskID), RequestID: rid, Question: question, Options: r.Options, State: "open", CreatedAt: nowMs(), TaskLaunch: taskLaunch}
	if err := agentQuestionPut(q, &qu); err != nil {
		return nil, err
	}
	out := recOf(qu) // a fresh question shows its missing project and task as null
	out["projectId"], out["taskId"] = agentNullText(projectID), agentNullText(taskID)
	return out, nil
}

// agentReplyTo: an answer to an agent's question delivered to its session (the reply tool, a task decision's answer).
func agentReplyTo(q *Request, r *contract.ReplyRequest) (contract.ReplyReply, error) {
	qid := deref(r.QuestionId)
	if qid == "" {
		return nil, fail(400, "Expected questionId")
	}
	qu, err := agentQuestionGet(q, qid)
	if err != nil {
		return nil, err
	}
	answer, _ := jsonText(r.Answer)
	if answer == "" {
		return nil, fail(400, "Expected answer")
	}
	if _, err := answerQuestion(q, qid, answer, actor(q, "operator"), nil); err != nil {
		return nil, err
	}
	qu, err = agentQuestionGet(q, qid)
	return recOf(qu), err
}

func questionReplyText(qid, question, answer string) string {
	return fmt.Sprintf("Fleet reply to your question %s (\"%s\"):\n%s", qid, question, answer)
}

func questionAskerSession(question db.Question) string {
	if eid := deref(question.ExecutionID); eid != "" && deref(question.AskedBy) == "execution:"+eid {
		return deref(question.SessionID)
	}
	return ""
}

func questionReplyOwnedByProblem(question db.Question) bool {
	return jsonPathString(question.Data, "problemId") != ""
}

// wakeQuestionReply retains the semantic receipt in the answer transaction.
func wakeQuestionReply(q *Request, question db.Question) error {
	// problemAnswerAfter wakes the problem owner. A linked task is context for
	// that decision and must not send its answer to an unrelated task worker.
	if questionReplyOwnedByProblem(question) {
		return nil
	}
	if question.TaskID != nil && jsonGiven(recOf(question.Data)[fplanAmendmentVersion]) {
		task, err := q.db().TaskGet(q.ctx(), *question.TaskID)
		if err != nil {
			return err
		}
		if task.State == db.TaskStateCompleted {
			return nil
		}
	}
	if questionAskerSession(question) == "" && deref(question.TaskID) == "" {
		return nil
	}
	if err := q.db().TaskWakeAnswer(q.ctx(), question.ID); err != nil {
		return err
	}
	return kitNotify(q, taskWakeQueue)
}

type workerDonePayload struct {
	Action    string                 `json:"action"`
	At        *int64                 `json:"at,omitempty"`
	Code      *string                `json:"code,omitempty"`
	Duplicate *bool                  `json:"duplicate,omitempty"`
	Reason    *string                `json:"reason,omitempty"`
	Report    *contract.WorkerReport `json:"report,omitempty"`
}

var workerConnectionTool = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func workerDone(q *Request, b *contract.WorkerDoneRequest) (contract.WorkerDoneReply, error) {
	var none contract.WorkerDoneReply
	eid := b.ExecutionId
	if eid == "" {
		return none, fail(400, "Expected executionId")
	}
	if q.agent != "execution:"+eid {
		return none, fail(403, "Worker completion requires the reporting execution")
	}
	if err := lockExecutionTask(q, eid); err != nil {
		return none, err
	}
	locked, err := q.db().ExecutionLockState(q.ctx(), eid)
	if err != nil {
		return none, err
	}
	e, err := getExecution(q, eid)
	if err != nil {
		return none, err
	}
	record := func(r contract.WorkerDoneReply) (contract.WorkerDoneReply, error) {
		if deref(r.Id) == "" {
			return r, fmt.Errorf("worker-done record without an id")
		}
		p := workerDonePayload{Action: r.Action, At: r.At, Code: r.Code, Duplicate: r.Duplicate, Reason: r.Reason, Report: r.Report}
		return r, q.db().WorkerDonePut(q.ctx(), db.WorkerDonePutParams{
			ID: *r.Id, ExecutionID: strPtr(r.ExecutionId), ProjectID: strPtr(e.ProjectID), Payload: jsonBytes(p),
		})
	}
	reject := func(code, reason string) (contract.WorkerDoneReply, error) {
		id, at := newID(), nowMs()
		return record(contract.WorkerDoneReply{Id: &id, ExecutionId: eid, Action: "rejected", Code: &code, Reason: &reason, At: &at})
	}
	var outcome string
	json.Unmarshal(b.Outcome, &outcome) // a non-string outcome is rejected below, as before
	var summary *string
	json.Unmarshal(b.Summary, &summary) // a non-string summary is stored as null
	if outcome != "succeeded" && outcome != "failed" {
		return reject("invalid_outcome", "worker_done requires outcome=succeeded or outcome=failed.")
	}
	if blocked := b.BlockedConnection; blocked != nil &&
		(outcome != "failed" || !connName.MatchString(blocked.Connection) ||
			blocked.Tool != nil && !workerConnectionTool.MatchString(*blocked.Tool)) {
		return reject("invalid_blocked_connection", "blockedConnection requires a failed outcome and a connection name, with an optional tool name.")
	}
	es, err := agentExecutions(q, e.SessionID)
	if err != nil {
		return none, err
	}
	superseded := es[len(es)-1].ID != eid
	abandoned := abandonedAgentRun(locked.Kind, locked.State, locked.Observation, locked.Problem)
	if e.rest["hostOfflineLost"] != nil {
		// The host stopped polling and the run was reclaimed: its report cannot bind the task, replaced or not.
		return reject("stale_dispatch", fmt.Sprintf("Execution %s was lost when its host went offline.", eid))
	}
	lateReport := e.rest["receiptRestoredAt"] != nil || abandoned
	if superseded && !lateReport {
		return reject("stale_dispatch", fmt.Sprintf("Execution %s is superseded by %s.", eid, es[len(es)-1].ID))
	}
	if r := e.Report; r != nil {
		if r.Outcome == outcome && (r.Summary == nil) == (summary == nil) && deref(r.Summary) == deref(summary) &&
			deref(r.Verdict) == deref(b.Verdict) && deref(r.LiveCheck) == deref(b.LiveCheck) && valueOr(r.LiveCheckGap) == valueOr(b.LiveCheckGap) &&
			sameBlockedConnection(r.BlockedConnection, b.BlockedConnection) && slices.EqualFunc(r.Requirements, b.Requirements, func(x, y contract.WorkerRequirement) bool { return string(jsonBytes(x)) == string(jsonBytes(y)) }) {
			report, yes := *r, true
			return contract.WorkerDoneReply{Action: "accepted", ExecutionId: eid, Report: &report, Duplicate: &yes}, nil
		}
		return reject("already_reported", "A different worker_done was already accepted for this execution.")
	}
	if n := deref(b.NativeSessionId); n != "" {
		known, err := agentKnownNative(q, &e, nil)
		if err != nil {
			return none, err
		}
		if known != "" && known != n {
			return reject("native_identity_conflict", "Reported native session differs from the captured one.")
		}
	}
	if b.LiveCheckGap != nil && (outcome != "failed" || strings.TrimSpace(deref(summary)) == "" || !validDigest(deref(b.LiveCheck))) {
		return reject("invalid_live_check", "A live-check gap needs a failed outcome, an evidence summary and the exact check key.")
	}
	if b.LiveCheckGap == nil && b.LiveCheck != nil && (outcome != "succeeded" || firstString(deref(b.Verdict), "pass") != "pass" || strings.TrimSpace(deref(summary)) == "" || !validDigest(*b.LiveCheck)) {
		return reject("invalid_live_check", "A live check needs a successful outcome, no verdict below pass, evidence summary and exact check key.")
	}
	if b.LiveCheck != nil {
		key := *b.LiveCheck
		link, err := q.db().AgentExecutionLink(q.ctx(), eid)
		if err != nil {
			return none, err
		}
		attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), key)
		if err != nil {
			return none, err
		}
		taskID, projectID := deref(link.TaskID), deref(link.ProjectID)
		issued := slices.ContainsFunc(attempts, func(attempt db.TaskDeliveryVerification) bool {
			return attempt.ExecutionID == eid && attempt.TaskID == taskID && deref(attempt.ProjectID) == projectID
		})
		if !issued && taskID != "" { // a retried check gets the task's current key without an admission
			proof, err := q.db().TaskDeliveryProof(q.ctx(), taskID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return none, err
			}
			issued = proof.VerificationKey == key && deref(proof.ProjectID) == projectID
		}
		if !issued {
			return reject("invalid_live_check", "This key matches neither this execution's live-check admission nor its task's current delivery. Use the key issued for the authorized verification run.")
		}
		if b.LiveCheckGap == nil {
			refusal, err := deliveryCheckWriteRefusal(q, eid, key, deref(summary))
			if err != nil {
				return none, err
			}
			if refusal != "" {
				return reject("invalid_live_check", refusal)
			}
		}
	}
	if outcome == "succeeded" {
		link, err := q.db().AgentExecutionLink(q.ctx(), eid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if taskID := deref(link.TaskID); taskID != "" {
			if !lateReport { // nobody is left to correct a late one
				if reason, err := verdictRefusal(q, taskID, b); err != nil {
					return none, err
				} else if reason != "" {
					return reject("invalid_verdict", reason)
				}
			}
			incoming := deref(summary) // the report being submitted, never an earlier one
			var refused *HTTPError
			if err := experimentRefusal(q, taskID, &incoming); errors.As(err, &refused) && refused.Code == 409 {
				return reject(experimentVerdictCode, refused.Msg+" Add them to the worker_done summary.")
			} else if err != nil {
				return none, err
			}
		}
	}
	// The decision request becomes a question while the turn is still active, even when the completion is refused below.
	if link, err := q.db().AgentExecutionLink(q.ctx(), eid); err == nil {
		if taskID := deref(link.TaskID); taskID != "" && !superseded {
			if err := recordWriterDecision(q, eid, taskID, deref(link.ProjectID), summary); err != nil {
				return none, err
			}
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	var completionAdvice string
	if outcome == "succeeded" && b.LiveCheck == nil && !lateReport {
		blocker, err := workerDeliveryCompletion(q, eid)
		if err != nil {
			return none, err
		}
		if blocker.code != "" {
			if blocker.advisory {
				completionAdvice = blocker.evidence
			} else {
				return reject(string(blocker.code), blocker.evidence)
			}
		}
	}

	report := contract.WorkerReport{
		Outcome: outcome, Summary: summary, At: nowMs(),
		LiveCheck: b.LiveCheck, LiveCheckGap: b.LiveCheckGap, BlockedConnection: b.BlockedConnection, Requirements: b.Requirements, Verdict: b.Verdict,
	}
	e.Report = &report
	if err := executionPut(q, &e); err != nil {
		return none, err
	}
	if outcome == "failed" && q.app != nil {
		afterCommit(q, q.app.wakeTaskStalls)
	}
	if e.terminal() && !e.restoredHistoryOnly() && !(superseded && abandoned) {
		link, err := q.db().AgentExecutionLink(q.ctx(), eid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if taskID := deref(link.TaskID); taskID != "" && superseded {
			// A superseded, undispatched replacement is not the task's
			// primary run. A real later turn retains task custody.
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return none, err
			}
			if latest.ID != eid {
				link.TaskID = nil
			}
		}
		if taskID := deref(link.TaskID); taskID != "" {
			if err := wakeTask(q, taskID); err != nil {
				return none, err
			}
			if _, err := settleIdleTask(q, taskID); err != nil {
				return none, err
			}
		}
	}
	id, at := newID(), nowMs()
	return record(contract.WorkerDoneReply{Id: &id, ExecutionId: eid, Action: "accepted", Reason: optStr(completionAdvice), Report: &report, At: &at})
}

// verdictRefusal: what a succeeded report still has to say about its check; "" when nothing. A task that completes on the
// report alone needs the verdict as a value, and a verdict below pass needs its parts by name: Fleet reads no prose, so a
// failure that stands only there is lost when the task closes.
func verdictRefusal(q *Request, taskID string, b *contract.WorkerDoneRequest) (string, error) {
	switch deref(b.Verdict) {
	case "pass":
		earlier, err := namedParts(q, taskID, "")
		var unsaid []string
		for _, p := range earlier {
			if !slices.ContainsFunc(b.Requirements, func(r contract.WorkerRequirement) bool { return r.Id == p.id }) {
				unsaid = append(unsaid, p.id)
			}
		}
		if err != nil || len(unsaid) == 0 {
			return "", err
		}
		return "An earlier report names these parts as missing: " + strings.Join(unsaid, ", ") + ". Send each one in requirements under the same id: {id, evidence} when it is built now, else {id, missing}, which goes to a follow-up task.", nil
	case "partial", "fail":
		if len(mergeNamedParts([][]contract.WorkerRequirement{b.Requirements})) > 0 {
			return "", nil
		}
		return "Name each part that failed or was not done in requirements as {id, missing}: Fleet then gives it to a follow-up task.", nil
	case "":
		t, err := taskLoad(q, taskID)
		if err != nil {
			return "", err
		}
		policy := deliveryPolicyForProject(q, deref(t.ProjectID))
		if !isEvidenceOnlyResult(t, policy, true) { // a bot's task can still close on its report and a file (autoAcceptNonPRBotResult)
			bot, err := q.db().TaskManagingBot(q.ctx(), t.ID)
			done := db.TaskAcceptanceExecutionRow{Kind: db.ExecutionKindAgentRun, State: db.ExecutionStateSucceeded, Observation: db.ObservationConfirmed, Outcome: "succeeded"}
			if errors.Is(err, pgx.ErrNoRows) || err == nil && !canAutoAcceptNonPRBotResult(t, done, bot, policy.autoAccept) {
				return "", nil
			}
			if err != nil {
				return "", err
			}
		}
	}
	return "Send verdict: pass, partial or fail. For partial or fail, also name each part that failed or was not done in requirements as {id, missing}.", nil
}

func sameBlockedConnection(a, b *contract.WorkerBlockedConnection) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Connection == b.Connection && deref(a.Tool) == deref(b.Tool)
}

// agentTable: an operation the coordinator binds to the calling session for a host agent (agent: bound:session in
// contracts/ops-*.schema.json; boundArguments). The same operations serve /api/ops and /api/tools unbound.
func agentTable(name string) bool {
	_, ok := operations[name]
	return ok && contract.Operations[name].Agent == "bound:session"
}

// bindAgentProject retains the project scope and task only after proving the execution's task and project binding.
func bindAgentProject(q *Request, run db.Execution, sessionTask, sessionProject string) error {
	project := deref(run.ProjectID)
	if run.Kind == db.ExecutionKindAgentRun && deref(run.TaskID) == sessionTask && project == sessionProject {
		q.agentRunProject, q.agentRunTask = project, sessionTask
		return nil
	}
	if (project != "" || sessionProject != "") && q.person != nil && q.person.MachineProjects != nil {
		return fail(403, "The run and conversation project or task binding do not match")
	}
	return nil
}

// hostAgentPerson checks the host against the serving login and resolves the run's actor separately.
func hostAgentPerson(q *Request, director, takenFrom string, effectiveAccount json.RawMessage) (*Person, error) {
	actor := firstString(takenFrom, director)
	person := q.peopleSnapshot().person(actor)
	if person == nil {
		return nil, fail(403, "Director "+actor+" is not a person of this Fleet")
	}
	var host authHost
	if q.host != nil {
		host = *q.host
	}
	account := agentView[resolvedAccount](effectiveAccount)
	holder := firstString(account.Holder, director)
	if owner := q.peopleSnapshot().person(host.Holder); holder != host.Holder && (owner == nil || !owner.Owner) {
		return nil, fail(403, "Host "+host.HostID+" is held by "+host.Holder+", not the serving holder "+holder)
	}
	return person, nil
}

func init() {
	// /api/hosts/agent-tools: an executor's agent calls a tool (mcpserve); every call is bound to the calling execution's
	// session and runs through runOp, under the director's person gate.
	hostRoute(contract.RouteAgentTools, func(q *Request, b *contract.AgentToolsRequest) (any, error) {
		executionID := ""
		if b.ExecutionId != nil {
			executionID = *b.ExecutionId
		}
		rpc := mcpserve.Parse(b.Request)
		// The director's rights, the execution as actor (docs/designs/fleet-pm-agent.md §1).
		q.agent, q.toolKey = "execution:"+executionID, deref(b.AgentToolKey)
		q.r = q.r.WithContext(context.WithValue(q.ctx(), actorKey{}, q.agent))
		var focus []string                   // nil: no focus or "*"
		sessionProject, focused := "", false // the calling session's own project; whether it has any focus
		designer := false
		var sessionCheck *deliveryCheckSession
		prove := func() error {
			sessionCheck = nil
			q.agentRunProject, q.agentRunTask, q.checkProject = "", "", ""
			q.checkWorkReport = false
			var e agentExecution
			var row db.Execution
			var sessionDirector, sessionTask string
			if executionID != "" {
				var err error
				row, err = q.db().ExecutionByID(q.ctx(), executionID)
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound
				}
				if err != nil {
					return err
				}
				if deref(row.HostID) != b.HostId {
					return fail(403, "Execution rejected")
				}
				if e, err = executionAs[agentExecution](row); err != nil {
					return err
				}
			}
			c, err := commandGet(q, b.CommandId)
			if err != nil {
				return err
			}
			if c.ExecutionID != executionID || c.HostID != b.HostId {
				return fail(403, "Command rejected")
			}
			profile, _ := profileOf(e.AgentConfig)
			designer = fleetDesigner(e.dispatchProject(), profile.ID)
			if rpc.Method == "tools/call" {
				if designer && !contract.FleetDesignerAgentTool(rpc.Params.Name) {
					return fail(403, "Operation is outside the Fleet designer grant")
				}
				bindToolHTTPSpan(q, executionID, e.ProjectID, rpc.Params.Name)
			}
			q.botHome, q.botReads = "", false
			if rpc.Method == "tools/call" && executionID != "" {
				home, err := generalBotHome(q, executionID, e.ProjectID)
				if err != nil {
					return err
				}
				if home != "" {
					if err := q.bindGeneralBot(home, rpc.Params.Name, rpc.Params.Arguments); err != nil {
						return err
					}
				}
			}
			if sid := e.SessionID; sid != "" {
				if s, err := sessionMaybe(q, sid); err != nil {
					return err
				} else if s != nil {
					focus, sessionProject, focused = focusIDsOf(s.Focus), s.ProjectID, s.Focus != nil
					sessionDirector = s.DirectedBy
					sessionTask = s.TaskID
					sessionCheck = deliveryCheckOf(s.rest)
					if check := sessionCheck; check != nil {
						// Its start offers only the named reads; no other Problem operation runs for it either.
						q.checkProject = s.ProjectID
						q.checkWorkReport = slices.Contains(check.Reads, workReportOperation)
						if rpc.Method == "tools/call" && !workReportCheckOp(check, rpc.Params.Name) {
							return fail(403, "The work-report check has only its named read and completion")
						}
						if name := rpc.Params.Name; strings.HasPrefix(name, "problem") && !slices.Contains(check.Reads, name) {
							return fail(403, "A delivery check run has only the Problem reads it was started with")
						}
					}
					bindToolCallerSpan(q, deref(row.TaskID), s.Role)
					if s.BotID != "" {
						if _, err := storedBotAuthority(q, s.BotID); err != nil {
							return err
						}
					}
				}
			}
			// A call without an execution (initialize, tools/list) acts for the host's holder; never an implicit owner.
			holder := ""
			if q.host != nil {
				holder = q.host.Holder
			}
			q.person, err = hostAgentPerson(q, firstString(e.DirectedBy, sessionDirector, holder), e.TakenFrom, e.EffectiveAccount)
			if err != nil {
				return err
			}
			if rpc.Method == "tools/call" && readsPastFocus(profile.ID, q.person, rpc.Params.Name, rpc.Params.Arguments) {
				q.botReads = true
			}
			return bindAgentProject(q, row, sessionTask, sessionProject)
		}
		if name := rpc.Params.Name; rpc.Method == "tools/call" && !agentTable(name) {
			if agentDenied(name) {
				return nil, fail(403, "This operation is unavailable in model context")
			}
			if executionID == "" {
				return nil, fail(403, "Execution rejected")
			}
		}
		isReadOp := func(name string) bool {
			reg, ok := operations[name]
			return ok && reg.read && longOperations[name] == nil
		}
		receipt := func(payload any) *toolReceipt {
			return &toolReceipt{key: b.AgentToolKey, execution: executionID, payload: payload}
		}
		focusBound := func() []string {
			if q.botReads {
				return nil
			}
			if focused && focus != nil {
				return focus
			}
			if !focused && sessionProject != "" {
				return []string{sessionProject}
			}
			return nil
		}
		checkBoundProjectID := func(bound []string, raw json.RawMessage) error {
			pid, ok := jsonText(raw)
			if !ok || !slices.Contains(bound, pid) {
				return fail(403, "Project outside the session focus")
			}
			return nil
		}
		// prepareTable: bind agent-table arguments to the caller's own session inside the proof read transaction.
		prepareTable := func(q *Request, name string, raw json.RawMessage) (json.RawMessage, *toolReceipt, error) {
			// The designer's own executionId is dropped below, not refused.
			var also []string
			if name == "design_offer" {
				also = []string{"executionId"}
			}
			if err := refuseUnknownFields(name, raw, also...); err != nil {
				return nil, nil, err
			}
			var args map[string]json.RawMessage
			json.Unmarshal(raw, &args)
			var err error
			args, err = agentBoundArguments(q, name, args, executionID)
			if err != nil {
				return nil, nil, err
			}
			bound := jsonValue(jsonBytes(args))
			return json.RawMessage(js(bound)), receipt(bound), nil
		}
		// prepareOp: validate and bind focus/project arguments for a non-table operation inside the proof read transaction.
		prepareOp := func(q *Request, name string, raw json.RawMessage) (json.RawMessage, error) {
			if isResourceRead(name) && !resourceReadsEnabled {
				return nil, fail(503, "Prepared project reads disabled")
			}
			if !agentMay(q.person, name) {
				return nil, fail(400, "Unknown agent tool")
			}
			if err := refuseUnknownFields(name, raw); err != nil {
				return nil, err
			}
			var a map[string]json.RawMessage
			json.Unmarshal(raw, &a)
			if a == nil {
				a = map[string]json.RawMessage{}
			}
			if name == "queue_withdraw" { // the run may withdraw only in sessions it owns or may manage
				var err error
				if a, err = agentBoundArguments(q, name, a, executionID); err != nil {
					return nil, err
				}
			}
			if designer {
				switch name {
				case "design_review_get", "design_unsealed_get", "question_ask":
					link, err := q.db().TaskExecutionLink(q.ctx(), executionID)
					if err != nil {
						return nil, err
					}
					task := deref(link.TaskID)
					supplied, _ := jsonText(a["taskId"])
					if task == "" || jsonGiven(a["taskId"]) && supplied != task {
						return nil, fail(403, "Fleet Design tools require the execution's own task")
					}
					a["taskId"] = jsonBytes(task)
					if name == "question_ask" && !jsonGiven(a["blocker"]) {
						var choice contract.ProductChoice
						if json.Unmarshal(a["choice"], &choice) != nil || len(choice.UnsealedArtifacts) == 0 {
							return nil, fail(403, "Fleet Design questions require draft evidence or a task blocker")
						}
					}
				}
			}
			if name == "task_page" && focus != nil {
				var f map[string]json.RawMessage
				json.Unmarshal(a["filter"], &f) // a filter that is not an object reads as none
				if f == nil || !jsonGiven(f["projectId"]) {
					if f == nil {
						f = map[string]json.RawMessage{}
					}
					f["projectId"] = jsonBytes(focus) // focus filters reads without a project (§2)
					a["filter"] = jsonBytes(f)
				}
			}
			if name == "analytics_query" {
				if bound := focusBound(); bound != nil {
					if len(bound) == 0 {
						return nil, fail(403, "Project outside the session focus")
					}
					if jsonGiven(a["projectId"]) {
						if err := checkBoundProjectID(bound, a["projectId"]); err != nil {
							return nil, err
						}
					}
					var f map[string]json.RawMessage
					json.Unmarshal(a["filters"], &f)
					for _, fk := range []string{"project", "projectId"} {
						if raw, ok := f[fk]; ok && jsonGiven(raw) {
							for _, pid := range jsonStrings(raw) {
								if !slices.Contains(bound, pid) {
									return nil, fail(403, "Project outside the session focus")
								}
							}
						}
					}
					if !jsonGiven(a["projectId"]) && len(jsonStrings(f["project"])) == 0 && len(jsonStrings(f["projectId"])) == 0 {
						if f == nil {
							f = map[string]json.RawMessage{}
						}
						f["projectId"] = jsonBytes(bound)
						a["filters"] = jsonBytes(f)
					}
				}
			}
			if name == "spend_summary" {
				if bound := focusBound(); bound != nil {
					if len(bound) == 0 {
						return nil, fail(403, "Project outside the session focus")
					}
					if jsonGiven(a["projectId"]) {
						if err := checkBoundProjectID(bound, a["projectId"]); err != nil {
							return nil, err
						}
					}
					if jsonGiven(a["configuration"]) {
						var comparison map[string]json.RawMessage
						if err := json.Unmarshal(a["configuration"], &comparison); err != nil {
							return nil, fail(400, "Invalid configuration comparison")
						}
						if err := checkBoundProjectID(bound, comparison["projectId"]); err != nil {
							return nil, err
						}
					}
					var pids []string
					if jsonGiven(a["projectIds"]) {
						var xs []json.RawMessage
						if err := json.Unmarshal(a["projectIds"], &xs); err != nil {
							return nil, fail(400, "Invalid projectIds")
						}
						pids = jsonStrings(a["projectIds"])
						if len(pids) != len(xs) {
							return nil, fail(400, "Invalid projectIds")
						}
						for _, pid := range pids {
							if !slices.Contains(bound, pid) {
								return nil, fail(403, "Project outside the session focus")
							}
						}
					}
					if !jsonGiven(a["projectId"]) && len(pids) == 0 {
						a["projectIds"] = jsonBytes(bound)
					}
				}
			}
			// An operation that requires projectId, called without the key, gets the one focus project, or the session's
			// own project when it has no focus (§2). Optional projectIds stay absent (scope-wide reads), an explicit null
			// stays null, and the operation's own gates still refuse a project the director cannot reach.
			if _, given := a["projectId"]; !given && projectRequired[name] {
				if len(focus) == 1 {
					a["projectId"] = jsonBytes(focus[0])
				} else if !focused && sessionProject != "" {
					a["projectId"] = jsonBytes(sessionProject)
				}
			}
			switch name {
			case "analytics_series", "analytics_series_expand", liveIndicesOperation, "analytics_task_time", "live_host_history", "live_delivery_history", "hosts_resource_queue":
				q.seriesProjects = focusBound()
			case "spend_configurations":
				if bound := focusBound(); bound != nil {
					if err := checkBoundProjectID(bound, a["projectId"]); err != nil {
						return nil, err
					}
				}
			}
			if name == "task_create" && !jsonGiven(a["projectId"]) && len(focus) == 1 {
				a["projectId"] = jsonBytes(focus[0]) // one focus project is the default (§2)
			}
			if pid, _ := jsonText(a["projectId"]); isResourceRead(name) && pid != "" && !mayAccessProjectID(q.person, pid) {
				return nil, fail(404, "Unknown project")
			}
			if name == "publishing_capabilities" || name == "publishing_status" {
				if bound := focusBound(); bound != nil {
					if len(bound) == 0 {
						return nil, fail(403, "Project outside the session focus")
					}
					if jsonGiven(a["projectId"]) {
						if err := checkBoundProjectID(bound, a["projectId"]); err != nil {
							return nil, err
						}
					}
					if jsonGiven(a["projectIds"]) {
						var xs []json.RawMessage
						if err := json.Unmarshal(a["projectIds"], &xs); err != nil {
							return nil, fail(400, "Invalid projectIds")
						}
						pids := jsonStrings(a["projectIds"])
						if len(pids) != len(xs) {
							return nil, fail(400, "Invalid projectIds")
						}
						for _, pid := range pids {
							if !slices.Contains(bound, pid) {
								return nil, fail(403, "Project outside the session focus")
							}
						}
					} else if !jsonGiven(a["projectId"]) && name == "publishing_status" {
						a["projectIds"] = jsonBytes(bound)
					}
				}
				if !jsonGiven(a["projectId"]) && !jsonGiven(a["projectIds"]) {
					if len(focus) == 1 {
						a["projectId"] = jsonBytes(focus[0])
					} else if !focused && sessionProject != "" {
						a["projectId"] = jsonBytes(sessionProject)
					}
				}
			}
			pipelineRecovery := name == "pipeline_get" && a["requestId"] != nil
			if pipelineRecovery && a["projectId"] != nil && rawText(a["projectId"]) == "" {
				return nil, fail(400, "Expected exact projectId")
			}
			if name == "project_update" || name == "project_prepare_checkout" || name == "project_context" || name == "project_readiness" || name == "service_grant_ask" || name == "service_grant_status" || isResourceRead(name) || pipelineRecovery {
				out, err := projectAgentArguments(q, a, executionID, isResourceRead(name))
				if err != nil {
					return nil, err
				}
				a = out
			}
			return json.RawMessage(js(jsonValue(jsonBytes(a)))), nil
		}
		// Sample the gateway before the snapshot that both proves the run and reads Access status.
		if rpc.Method == "tools/call" && rpc.Params.Name == "access_status" {
			q.accessSplit = accessFailureClasses(q.baseCtx())
		}
		// Combine proof, director access refresh, binding, and read operations in one snapshot.
		if rpc.Method != "tools/call" || isReadOp(rpc.Params.Name) {
			var out any
			var workReport contract.AnalyticsWorkReportReply
			var workRead workReportCheckRead
			ctx := q.ctx()
			if rpc.Method == "tools/call" && workStallRead(rpc.Params.Name, rpc.Params.Arguments) {
				ctx = withDBPoolOperation(ctx, workStallsOperation)
			} else if rpc.Method == "tools/call" && heavyReadOperation(rpc.Params.Name) {
				// Queue before checkout, as the HTTP route does (P-3199).
				ctx = withDBPoolOperation(ctx, rpc.Params.Name)
			}
			err := q.app.store.Read(ctx, q, func(q *Request) error {
				if err := prove(); err != nil {
					return err
				}
				if err := refreshRequestAccess(q); err != nil {
					return err
				}
				var handleErr error
				tools := slices.DeleteFunc(agentTools(q.person, designer), func(name string) bool { return !workReportCheckOp(sessionCheck, name) })
				out, handleErr = mcpserve.Server{Name: "fleet-agent", Tools: tools, AgentBound: true, Call: func(name string, raw json.RawMessage) (any, error) {
					if agentTable(name) {
						bound, rc, err := prepareTable(q, name, raw)
						if err != nil {
							return nil, err
						}
						return q.app.runOp(q, name, bound, rc)
					}
					bound, err := prepareOp(q, name, raw)
					if err != nil {
						return nil, err
					}
					if name == workReportOperation && q.checkWorkReport {
						workRead = workReportCheckRead{}
						q.workReportRead = &workRead
						defer func() { q.workReportRead = nil }()
						result, err := q.app.runOp(q, name, bound, receipt(nil))
						if err != nil {
							return nil, err
						}
						if workRead.check.execution == "" {
							return nil, fail(500, "The work-report check did not stage an observation")
						}
						workReport = result.(contract.AnalyticsWorkReportReply)
						return nil, nil // the host replies with the report after the receipt commits
					}
					return q.app.runOp(q, name, bound, receipt(nil))
				}}.Handle(b.Request)
				return handleErr
			})
			if errors.Is(err, mcpserve.ErrUnknownMethod) {
				return nil, fail(400, "Unknown tool")
			}
			if err == nil && workRead.check.execution != "" {
				id, err := saveWorkReportCheckRead(q, workRead)
				if err != nil {
					return nil, err
				}
				workReport.CheckReceiptId = &id
				return mcpserve.Result(rpc.ID, workReport), nil
			}
			return out, err
		}
		name := rpc.Params.Name
		var bound json.RawMessage
		var rc *toolReceipt
		if err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
			if err := prove(); err != nil {
				return err
			}
			if err := refreshRequestAccess(q); err != nil {
				return err
			}
			if agentTable(name) {
				var err error
				bound, rc, err = prepareTable(q, name, rpc.Params.Arguments)
				return err
			}
			var err error
			bound, err = prepareOp(q, name, rpc.Params.Arguments)
			rc = receipt(nil)
			return err
		}); err != nil {
			return nil, err
		}
		opOut, err := q.app.runOp(q, name, bound, rc)
		if err != nil {
			return nil, err
		}
		return mcpserve.Result(rpc.ID, opOut), nil
	})
}

// focusIDsOf: the focus projects; nil for no focus or "*" (every project in scope).
func focusIDsOf(f *agentFocus) []string {
	if f == nil || string(f.ProjectIDs) == `"*"` {
		return nil
	}
	return jsonStrings(f.ProjectIDs)
}

// focusProjectOf: the project of a call in a focused session: the given one (inside focus and the director's grants),
// or the single focus project. settings: the project's settings must load too (the legacy focus resolution, which
// keeps its configuration validation; prepared reads skip it so a configuration failure cannot take down the resource
// projection).
func focusProjectOf(q *Request, f *agentFocus, p string, settings bool) (string, error) {
	ids, all := focusIDsOf(f), f != nil && string(f.ProjectIDs) == `"*"`
	if p == "" {
		if all || len(ids) != 1 {
			return "", fail(400, `The session focus does not name one project. Pass projectId if this tool takes it, as project_detail does. Otherwise call focus_set {projectIds: ["<project id>"]} and repeat the call.`)
		}
		p = ids[0]
	}
	if !all && !slices.Contains(ids, p) {
		return "", fail(403, "Project outside the session focus")
	}
	if !mayAccessProjectID(q.person, p) {
		return "", fail(404, "Unknown project")
	}
	exists, err := q.db().AgentProjectLive(q.ctx(), p)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fail(404, "Unknown project")
	}
	if settings && projectSettingsOf(q, p) == nil {
		return "", fail(404, "Unknown project")
	}
	return p, nil
}

// sessionSettingsAccess keeps projectless settings private. Agent calls reach their bound conversation.
func sessionSettingsAccess(q *Request, s *agentSession) error {
	if q.agent != "" || fullAccess(q.person) ||
		(s.ProjectID != "" && mayAccessProjectID(q.person, s.ProjectID)) ||
		(s.ProjectID == "" && s.DirectedBy == q.person.Email) {
		return nil
	}
	return fail(403, "Conversation settings require access to the project or private conversation")
}

// coversProjectGrants bounds a wildcard to the project grants the operator can exercise.
func coversProjectGrants(operator, target *Person) bool {
	if target == nil {
		return false
	}
	if fullAccess(operator) {
		return true
	}
	if fullAccess(target) {
		return false
	}
	if hasAllProjects(target) {
		return hasAllProjects(operator)
	}
	for _, grant := range target.Grants {
		if grant.Kind == "project" && !mayAccessProjectID(operator, grant.ID) {
			return false
		}
	}
	return true
}

// focusSet: a session's focus, a list of projects in the caller's grants or "*" (docs/designs/fleet-pm-agent.md §2).
func focusSet(q *Request, r *contract.FocusSetRequest) (contract.FocusSetReply, error) {
	var none contract.FocusSetReply
	sid := r.SessionId
	if sid == "" {
		return none, fail(400, "Expected sessionId")
	}
	s, err := sessionLocked(q, sid)
	if err != nil {
		return none, err
	}
	if err := sessionSettingsAccess(q, &s); err != nil {
		return none, err
	}
	v := json.RawMessage(`"*"`)
	if t, _ := jsonText(r.ProjectIds); t != "*" {
		var xs []json.RawMessage
		list := len(r.ProjectIds) > 0 && r.ProjectIds[0] == '[' && json.Unmarshal(r.ProjectIds, &xs) == nil
		ids := jsonStrings(r.ProjectIds)
		if !list || len(ids) != len(xs) {
			return none, fail(400, `Expected projectIds: a list of project ids or "*"`)
		}
		if err := projectSetCheck(q, ids); err != nil {
			return none, err
		}
		v = jsonBytes(ids)
	} else if !fullAccess(q.person) {
		target, err := resolvePersonLive(q, s.DirectedBy)
		if err != nil {
			return none, err
		}
		if !coversProjectGrants(q.person, target) {
			return none, fail(403, "Choose projects within your grants for this conversation’s focus")
		}
	}
	if err := q.db().SessionSetFocus(q.ctx(), db.SessionSetFocusParams{
		ID:    sid,
		Focus: jsonBytes(agentFocus{ProjectIDs: v}),
	}); err != nil {
		return none, err
	}
	return contract.FocusSetReply{SessionId: sid, Focus: contract.Focus{ProjectIds: v}}, nil
}

// projectSetCheck: every id names a project of this Fleet in the caller's grants (a conversation's project set).
func projectSetCheck(q *Request, ids []string) error {
	for _, id := range ids {
		if projectSettingsOf(q, id) == nil || (q.person != nil && !mayAccessProjectID(q.person, id)) {
			return fail(404, "Unknown project")
		}
	}
	return nil
}

// sessionProjects: a conversation's project set (fleet-conversations.md#entities): its focus list, else its checkout
// project; a focus of every project ("*") is the checkout project too. sql_builder.go sessionModelCols reads the same.
func sessionProjects(s *agentSession) []string {
	if s.Focus != nil && len(s.Focus.ProjectIDs) > 0 && s.Focus.ProjectIDs[0] == '[' {
		return orEmpty(jsonStrings(s.Focus.ProjectIDs))
	}
	if s.ProjectID != "" {
		return []string{s.ProjectID}
	}
	return []string{}
}

// sessionUpdate changes a conversation’s project set without moving its checkout.
func sessionUpdate(q *Request, r *contract.SessionUpdateRequest) (contract.SessionUpdateReply, error) {
	var none contract.SessionUpdateReply
	sid := deref(r.SessionId)
	if sid == "" {
		return none, fail(400, "Expected sessionId")
	}
	if !bodyKeys(q)["projectIds"] {
		return none, fail(400, "Expected projectIds")
	}
	s, err := sessionByID(q, sid)
	if err != nil {
		return none, err
	}
	if err := sessionSettingsAccess(q, &s); err != nil {
		return none, err
	}
	ids := orEmpty(r.ProjectIds)
	if err := projectSetCheck(q, ids); err != nil {
		return none, err
	}
	// An empty set drops the focus: the conversation is back to its checkout project alone.
	s.Focus = nil
	if len(ids) > 0 {
		s.Focus = &agentFocus{ProjectIDs: jsonBytes(ids)}
	}
	if err := sessionPut(q, &s); err != nil {
		return none, err
	}
	return contract.SessionUpdateReply{SessionId: sid, ProjectIds: sessionProjects(&s)}, nil
}

// agentDenied protects operations that handle secret material outside model context.
func agentDenied(name string) bool { return contract.Operations[name].Agent == "no" }

// agentMay: an operation outside the agent table offered to the director: one whose declared auth is architect needs
// the architect role; every other one is offered and runOp's declaredAuth decides.
func agentMay(p *Person, name string) bool {
	if name == tightCleanupOperation {
		return p != nil && p.Owner
	}
	if name == agentPreferenceGet || name == agentPreferenceSet || name == capacitySet {
		return declaredAuth(&Request{person: p}, name) == nil
	}
	if !resourceOperationAdvertised(name) {
		return false
	}
	if agentDenied(name) || (name == "lab_promote" && !hasRole(p, "architect")) {
		return false
	}
	if slices.Contains(personGroupOperations, name) {
		return canManagePersonGroups(p)
	}
	_, op := operations[name]
	_, long := longOperations[name]
	switch auth := contract.Operations[name].Auth; {
	case !op && !long:
		return false
	case fullAccess(p):
		return true
	case auth == "architect":
		return hasRole(p, "architect")
	}
	// Owner, holder and project rules stay offered: runOp answers 403 or 404 for the object named.
	return true
}

// agentTools: the agent table plus every operation the director may call, as published by tools/list. What Fleet refuses to
// every run is not offered; a call of it still gets the refusal that names the way.
func agentTools(p *Person, designer bool) []string {
	out := []string{}
	for n := range operations {
		if designer && !contract.FleetDesignerAgentTool(n) || closedToAgents[n] != "" || n == forgeHygieneOp || n == releaseStartOp {
			continue
		}
		if agentTable(n) || agentMay(p, n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// taskSessionRecoveryAllowed checks delegated status and continuation access within the director's project grants.
func taskSessionRecoveryAllowed(q *Request, s agentSession, caller string) (bool, error) {
	if s.TaskID == "" || s.ProjectID == "" || !mayAccessProjectID(q.person, s.ProjectID) {
		return false, nil
	}
	owned, err := q.db().TaskHasOwnedOpenProblem(q.ctx(), db.TaskHasOwnedOpenProblemParams{
		TaskID: s.TaskID, ProjectID: s.ProjectID, BotID: caller,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || owned {
		return owned, err
	}
	duties, err := problemDuties(q)
	if err != nil {
		return false, err
	}
	if projectProblemDuty(duties, s.ProjectID) == caller {
		return true, nil
	}
	bot, err := readBotFull(q, caller)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil || bot.ProjectId != s.ProjectID {
		return false, err
	}
	settings := projectSettingsOf(q, s.ProjectID)
	return settings != nil && bot.Settings.ProfileId == firstString(presetSettingsOf(settings).Roles["pm"], "pm"), nil
}

// agentBoundArguments binds host tools to their authorized sessions. Lists never default to all sessions.
func agentBoundArguments(q *Request, name string, a map[string]json.RawMessage, executionID string) (map[string]json.RawMessage, error) {
	if a == nil {
		a = map[string]json.RawMessage{}
	}
	e, err := getExecution(q, executionID)
	if err != nil {
		return nil, err
	}
	own := e.SessionID
	ownProject := func() (string, error) {
		s, err := sessionByID(q, own)
		if err != nil {
			return "", err
		}
		given, isText := jsonText(a["projectId"])
		if q.botReads && given != "" {
			if !mayAccessProjectID(q.person, given) {
				return "", fail(404, "Unknown project")
			}
			return given, nil
		}
		if s.Focus != nil {
			return focusProjectOf(q, s.Focus, given, !isResourceRead(name))
		}
		p := s.ProjectID
		if isResourceRead(name) && p == "" {
			return "", fail(400, "Expected projectId")
		}
		if _, ok := a["projectId"]; p == "" || (ok && (!isText || given != p)) {
			return "", fail(403, "Project belongs to another agent")
		}
		return p, nil
	}
	recoveryProject := ""
	mine := func(sid string) error {
		if sid == own && sid != "" {
			return nil
		}
		if sid != "" {
			s, err := sessionByID(q, sid)
			if err != nil {
				return err
			}
			if s.CreatedBySessionID == own {
				return nil
			}
			// A bot acts on its own sessions and on the work of the tasks it created or manages: on 2026-11-27 HAL0's
			// problem conversation could not resume T-FLT-79's worker conversation and asked the owner instead.
			x, err := q.db().ExecutionByID(q.ctx(), executionID)
			if err != nil {
				return err
			}
			if caller := deref(x.BotID); caller != "" {
				if s.BotID == caller {
					return nil
				}
				if s.TaskID != "" {
					managed, err := q.db().TaskManagedBy(q.ctx(), db.TaskManagedByParams{TaskID: s.TaskID, BotID: caller})
					if err != nil {
						return err
					}
					if managed {
						return nil
					}
					delivery, _ := jsonText(a["delivery"])
					if name == "execution_status" || (name == "message_send" && delivery != "steer" && !jsonGiven(a["setup"])) {
						allowed, err := taskSessionRecoveryAllowed(q, s, caller)
						if err != nil {
							return err
						}
						if allowed {
							recoveryProject = s.ProjectID
							return nil
						}
					}
				}
			}
		}
		if name == "execution_status" {
			return fail(403, "Session belongs to another agent. Use your own session, a session you started, a session owned by your bot, or a task session your bot is authorized to manage or recover. For a visible execution outside that scope, use executions_list if available.")
		}
		if name == "message_send" {
			return fail(403, "Session belongs to another agent. Use your own session, a session you started, a session owned by your bot, or a task session your bot manages. If your bot is authorized to continue the task through Problem ownership or the project duty or PM role, omit delivery and setup for an ordinary continuation.")
		}
		return fail(403, "Session belongs to another agent")
	}
	sessionArg, _ := jsonText(a["sessionId"])
	switch {
	case name == "design_offer":
		delete(a, "executionId") // the designer is the authenticated caller
	case name == "execution_status" && jsonGiven(a["sessionId"]):
		s, err := sessionMaybe(q, sessionArg)
		if err != nil {
			return nil, err
		}
		if s == nil && sessionArg != "" {
			// The id of a run is often passed as the conversation. Its conversation is named only to a caller who may see the run.
			if x, err := executionMaybe(q, sessionArg); err != nil {
				return nil, err
			} else if x != nil && x.SessionID != "" && x.ProjectID != "" && mayAccessProjectID(q.person, x.ProjectID) {
				return nil, fail(404, "Session not found. "+sessionArg+" is the id of a run, not of a conversation. The run belongs to conversation "+x.SessionID+": pass that as sessionId.")
			}
			return nil, fail(404, "Session not found. Use a conversation ID for sessionId. For a readiness host job started from this session, pass executionId instead.")
		}
		if s != nil && s.ProjectID != "" && (s.ProjectID == e.ProjectID || q.botReads) && mayAccessProjectID(q.person, s.ProjectID) {
			recoveryProject = s.ProjectID
		} else if s == nil || s.ReadinessOfSessionID != own {
			if err := mine(sessionArg); err != nil {
				return nil, err
			}
		}
		es, err := agentExecutions(q, sessionArg)
		if err != nil {
			return nil, err
		}
		if len(es) == 0 {
			return nil, fail(404, "No execution")
		}
		latest := es[len(es)-1]
		if recoveryProject != "" && latest.ProjectID != recoveryProject {
			return nil, fail(403, "Execution belongs to another project")
		}
		a["executionId"] = jsonBytes(latest.ID)
		delete(a, "sessionId")
	case name == "execution_status" && jsonGiven(a["executionId"]):
		// A readiness check the caller started (project_readiness: a host job with no session); else the caller's own run.
		xid, _ := jsonText(a["executionId"])
		if x, err := getExecution(q, xid); err != nil || x.ReadinessOfSessionID == "" || x.ReadinessOfSessionID != own {
			a["executionId"] = jsonBytes(executionID)
		}
	case name == "ask" || name == "approval_ask" || name == "worker_done" || name == "execution_status" || name == "task_wait_set":
		a["executionId"] = jsonBytes(executionID)
	case name == "reply":
		qid, _ := jsonText(a["questionId"])
		if qid == "" {
			return nil, fail(400, "Expected questionId")
		}
		qu, err := agentQuestionGet(q, qid)
		if err != nil {
			return nil, err
		}
		if err := mine(qu.SessionID); err != nil {
			return nil, err
		}
	case name == "reconcile":
		return nil, fail(403, "Not available to host agents")
	case name == "project_readiness" || name == "project_context" || name == "project_update" || name == "project_prepare_checkout" || name == "session_presets" || name == "question_ask" || name == "service_grant_ask" || name == "service_grant_status" || isResourceRead(name):
		// Bound to the caller's own project: another project's readiness is not the agent's to read.
		p, err := ownProject()
		if err != nil {
			return nil, err
		}
		a["projectId"] = jsonBytes(p)
		if name == "project_readiness" {
			a["callerSessionId"] = jsonBytes(own)
		}
	case strings.HasPrefix(name, "publishing_"):
		p, err := ownProject()
		if err != nil {
			return nil, err
		}
		a["projectId"] = jsonBytes(p)
		if !jsonGiven(a["sourceExecutionId"]) && name != "publishing_capabilities" && name != "publishing_status" && name != "publishing_ci_recovery" {
			a["sourceExecutionId"] = jsonBytes(executionID)
		}
		if sid, ok := jsonText(a["sourceExecutionId"]); ok && sid != "" && sid != executionID {
			se, err := getExecution(q, sid)
			if err != nil {
				return nil, err
			}
			if se.ProjectID != "" && se.ProjectID != p {
				return nil, fail(403, "Source execution belongs to another project")
			}
		}
	case name == "session_start":
		p, err := ownProject()
		if err != nil {
			return nil, err
		}
		a["projectId"], a["callerSessionId"], a["callerExecutionId"] = jsonBytes(p), jsonBytes(own), jsonBytes(executionID)
		if pid, ok := a["profileId"]; ok {
			id, _ := jsonText(pid)
			callerProfile := agentView[agentProfile](e.AgentConfig).ID
			if callerProfile == "" && own != "" {
				if s, err := sessionMaybe(q, own); err == nil && s != nil {
					if cp, ok := s.profile(); ok {
						callerProfile = cp.ID
					}
				}
			}
			allowSwarmDelegate := callerProfile == "swarm-coordinator" && id == "swarm-worker"
			if q.botHome == p && slices.Contains(generalBotProfiles, callerProfile) {
				allowSwarmDelegate = id == "swarm-worker" || slices.Contains(generalBotProfiles, id)
			}
			if !allowSwarmDelegate && !profileInRoles(projectSettingsOf(q, p), id) {
				return nil, fail(403, "Profile not in project roles")
			}
		}
	default:
		if !jsonGiven(a["sessionId"]) {
			a["sessionId"], sessionArg = jsonBytes(own), own
		}
		if err := mine(sessionArg); err != nil {
			return nil, err
		}
		if name == "session_fork" {
			a["callerSessionId"] = jsonBytes(own)
		}
		if name == "session_task_attach" {
			delete(a, "projectId")
			p, err := ownProject()
			if err != nil {
				return nil, err
			}
			a["boundProject"] = jsonBytes(p)
		}
	}
	return a, nil
}

// agentOperation: a tool of the executor's tool list (fleetOperations), keys in the order the list wrote them.
type agentOperation struct {
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Name        string          `json:"name"`
}

func fleetOperationsFor(p *Person, designer bool) []agentOperation {
	out := []agentOperation{}
	for _, t := range mcpserve.List(agentTools(p, designer), true) { // the agent table too: the executor's own list predates focus_set and watch_*
		if t.Name == siteCallTool {
			continue // offered with the run's own grants (runSiteOperations)
		}
		out = append(out, agentOperation{Name: t.Name, InputSchema: t.InputSchema, Description: t.Description})
	}
	return out
}

// projectRequired: the operations whose input schema requires projectId (read once from the contract).
var projectRequired = func() map[string]bool {
	out := map[string]bool{}
	for n, o := range contract.Operations {
		var sc struct {
			Required []string `json:"required"`
		}
		// a revoke or an archive must name its project: an agent never does either by omission.
		if json.Unmarshal(o.InputSchema, &sc) == nil && slices.Contains(sc.Required, "projectId") && n != "project_initial_access_revoke" && n != "project_archive" {
			out[n] = true
		}
	}
	return out
}()
