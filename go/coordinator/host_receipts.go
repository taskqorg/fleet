package main

// Host receipts (SL6), one route per envelope of contracts/host-protocol.schema.json: the status receipt that moves a
// command and its execution forward only (Receipt), an account inspection result (AccountReceipt), a project tool call
// of a native agent (ProjectReceipt) and retired child requests (ChildReceipt). Each body is type-checked against its
// struct first; unknown fields are refused.

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	hostRoute(contract.RouteReceipts, func(q *Request, b *contract.Receipt) (contract.ReceiptReply, error) {
		locks, err := hostReceiptLocks(q, b)
		if err != nil {
			return contract.ReceiptReply{}, err
		}
		var refused error
		out, err := receiptTx(q, true, locks, func() (any, string, error) {
			reply, ended, err := q.app.statusReceiptIn(q, b, locks)
			refused = nil
			if errors.Is(err, errEventSequenceConflict) {
				// Persist the conflict without a close event or receipt, as the events route does.
				refused, err = err, nil
			}
			return reply, ended, err
		})
		if err == nil {
			err = refused
		}
		r, _ := out.(contract.ReceiptReply)
		return r, err
	})
	hostRoute(contract.RouteAccountsReport, func(q *Request, b *contract.AccountReceipt) (any, error) {
		return receiptTx(q, true, []string{GLOBAL}, func() (any, string, error) { r, err := accountReceiptIn(q, b); return r, "", err })
	})
	hostRoute(contract.RouteProjectOperations, projectReceiptRoute)
	hostRoute(contract.RouteDelegations, func(*Request, *contract.ChildReceipt) (any, error) {
		return nil, fail(http.StatusGone, "Child requests are retired. Use session_start.")
	})
}

func receiptLocks(b *contract.Receipt) []string {
	if b.ProcessClosed != nil {
		return []string{GLOBAL, DISPATCH}
	}
	switch b.Status {
	case contract.ReceiptStatusCompleted, contract.ReceiptStatusFailed, contract.ReceiptStatusStopped:
		return []string{GLOBAL, DISPATCH}
	default:
		return []string{"execution:" + b.ExecutionId}
	}
}

// Plan standalone receipts under entity locks. The receipt rechecks this plan
// after acquiring those locks and the execution row.
func hostReceiptLocks(q *Request, b *contract.Receipt) ([]string, error) {
	locks := receiptLocks(b)
	if locks[0] != GLOBAL {
		return locks, nil
	}
	err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		scoped, err := hostReceiptScopedLocks(q, b, false)
		if scoped != nil {
			locks = scoped
		}
		return err
	})
	return locks, err
}

func hostReceiptScopedLocks(q *Request, b *contract.Receipt, recheck bool) ([]string, error) {
	execution := b.ExecutionId
	e, err := q.db().ExecutionByID(q.ctx(), execution)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || e.ExperimentID != nil || (e.Kind != db.ExecutionKindAgentRun && e.Kind != db.ExecutionKindHostJob) {
		return nil, err
	}
	pipeline, err := q.db().PipelineRunOfExecution(q.ctx(), execution)
	if err != nil || pipeline != "" {
		return nil, err
	}
	if e.Kind == db.ExecutionKindHostJob {
		return hostReceiptJobLocks(q, b, e, recheck)
	}
	if sid := deref(e.SessionID); recheck && sid != "" {
		if !txHasLock(q.tx, "session:"+sid) {
			return nil, nil
		}
		// Keep the creator link stable through settlement, including writes
		// that update the session row without its advisory lock.
		if _, err := q.db().SessionByIDLocked(q.ctx(), sid); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	locks, err := hostReceiptEntityLocks(q, execution)
	slices.Sort(locks)
	return locks, err
}

// The verify and account status result routes own their domain writes. The
// terminal command receipt just settles a standalone execution for these jobs.
func hostReceiptJobLocks(q *Request, b *contract.Receipt, e db.Execution, recheck bool) ([]string, error) {
	if b.ProcessClosed != nil || deref(e.HostID) != b.HostId || e.SessionID != nil ||
		e.TaskID != nil || e.ParentExecutionID != nil || e.PipelineID != nil {
		return nil, nil
	}
	var c db.Command
	var err error
	if recheck {
		c, err = q.db().HostReceiptJobCommandLocked(q.ctx(), db.HostReceiptJobCommandLockedParams{
			ID: b.CommandId, ExecutionID: &b.ExecutionId, HostID: &b.HostId,
		})
	} else {
		c, err = q.db().CommandByID(q.ctx(), b.CommandId)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || deref(c.ExecutionID) != b.ExecutionId || deref(c.HostID) != b.HostId || c.SessionID != nil {
		return nil, err
	}
	switch contract.CommandKind(c.Kind) {
	case contract.CommandKindArtifactVerify:
		return []string{"execution:" + b.ExecutionId}, nil
	case contract.CommandKindAccountInspect:
		command, err := commandOfRow(c)
		if err != nil {
			return nil, err
		}
		// Keep both quota settlement and auth observation out of this path.
		// They read the mode through the typed and raw payloads respectively.
		var inspect contract.AccountInspectPayload
		if json.Unmarshal(command.Payload, &inspect) == nil && deref(inspect.Mode) == "status" &&
			rawObject(recOf(command.Payload)).text("mode") == "status" {
			return []string{"execution:" + b.ExecutionId}, nil
		}
	}
	return nil, nil
}

func hostReceiptEntityLocks(q *Request, execution string) ([]string, error) {
	sids, err := q.db().HostReceiptSessions(q.ctx(), execution)
	if err != nil {
		return nil, err
	}
	locks := []string{"execution:" + execution}
	for _, sid := range sids {
		locks = append(locks, "session:"+sid)
	}
	return locks, nil
}

// receiptTx runs fn in one transaction: a write transaction acquiring locks, or a read transaction without advisory
// locks; an execution fn names as ended starts its pipeline step.
func receiptTx(q *Request, write bool, locks []string, fn func() (any, string, error)) (any, error) {
	var out any
	var ended string
	run := func(_ *Request) error {
		var err error
		out, ended, err = fn()
		return err
	}
	var err error
	if write {
		err = q.app.store.Write(q.ctx(), q, locks, run)
	} else {
		err = q.app.store.Read(q.ctx(), q, run)
	}
	if err != nil {
		return nil, err
	}
	_ = ended // an ended step's run is woken by its executionTransition
	return out, nil
}

// receiptState: the execution state a command receipt status reports ('unknown' reports none).
var receiptState = map[string]string{"accepted": "preparing", "started": "running", "completed": "succeeded", "failed": "failed", "stopped": "cancelled"}

var receiptRank = map[string]int{"pending": 0, string(contract.ReceiptStatusAccepted): 1, string(contract.ReceiptStatusStarted): 2, string(contract.ReceiptStatusUnknown): 2,
	string(contract.ReceiptStatusCompleted): 3, string(contract.ReceiptStatusFailed): 3, string(contract.ReceiptStatusStopped): 3} // pending: a command not yet received

// projectReceipt runs one project operation for a native agent (projects area: the operation, its native-agent actor
// and the early return of a started pipeline run). Otherwise the registered operation runs in this transaction.
// args: the operation's arguments, an open object that goes on to the named operation.
func projectReceipt(q *Request, operation string, args map[string]json.RawMessage, executionID string, session agentSession) (any, error) {
	if operation == "account_list" {
		project, _ := jsonText(args["projectId"])
		return agentAccountList(q, project, executionID)
	}
	op, ok := projectOperation(operation)
	if !ok {
		return nil, fail(404, "Unknown operation")
	}
	sub := &Request{app: q.app, r: q.r, tx: q.tx, host: q.host, body: []byte(js(jsonValue(jsonBytes(args))))}
	switch operation {
	case "connections_key_request", "access_grant_ask": // its question shows in the asking agent's conversation
		sub.agent = "execution:" + executionID
	case "access_grants", "pipeline_run", "direct_search", "service_grant_status", "service_grant_ask", "question_ask":
		if err := projectReceiptCaller(q, sub, operation, executionID, session); err != nil {
			return nil, err
		}
		return op.h(sub)
	case "pipeline_get":
		// Recovery uses the same initiating person and current grants as submission.
		// Keep legacy runId reads bound to the project receipt as before.
		if args["requestId"] != nil {
			if err := projectReceiptCaller(q, sub, operation, executionID, session); err != nil {
				return nil, err
			}
		}
	}
	if g := opGates[operation]; g != nil {
		if err := g(sub); err != nil {
			return nil, err
		}
	}
	return op.h(sub)
}

// projectReceiptCaller makes sub the caller of an authority-checked native project operation: its execution in the receipt's
// session and project, as the person the run works for, with that person's current access and scope.
func projectReceiptCaller(q, sub *Request, operation, executionID string, session agentSession) error {
	if executionID == "" {
		return fail(403, "Execution rejected")
	}
	row, err := q.db().ExecutionByID(q.ctx(), executionID)
	if err != nil {
		return err
	}
	if deref(row.SessionID) != session.ID {
		return fail(403, "Project caller session ownership mismatch")
	}
	if deref(row.ProjectID) != session.ProjectID {
		return fail(403, "Project caller project mismatch")
	}
	execution, err := executionAs[agentExecution](row)
	if err != nil {
		return err
	}
	sub.agent = "execution:" + executionID
	bindToolCallerSpan(sub, deref(row.TaskID), session.Role)
	sub.person, err = hostAgentPerson(sub, firstString(deref(row.DirectedBy), session.DirectedBy), execution.TakenFrom, execution.EffectiveAccount)
	if err != nil {
		return err
	}
	if err := bindAgentProject(sub, row, session.TaskID, session.ProjectID); err != nil {
		return err
	}
	// Resolve current access and scope the receipt transaction before performing the operation.
	return authorizeOp(sub, operation)
}

// commandOf: the receipt's command, which must belong to the receipt's execution and host.
func commandOf(q *Request, hostID, executionID, commandID, msg string) (agentCommand, error) {
	var none agentCommand
	if err := ownedBody(q, hostID, executionID); err != nil {
		return none, err
	}
	c, err := commandGet(q, commandID)
	if err != nil {
		return none, err
	}
	if c.ExecutionID != executionID || c.HostID != hostID {
		return none, fail(403, msg)
	}
	return c, nil
}

// ownedBody: the execution named in a host request runs on the requesting host.
func ownedBody(q *Request, hostID, executionID string) error {
	if hostID == "" {
		return fail(403, "Host rejected")
	}
	if executionID != "" {
		e, err := getExecution(q, executionID)
		if err != nil {
			return err
		}
		if deref(e.HostID) != hostID {
			return fail(403, "Execution rejected")
		}
	}
	return nil
}

// accountReceiptIn: POST /api/hosts/accounts/report (contract.AccountReceipt), an account-inspect command's result.
func accountReceiptIn(q *Request, b *contract.AccountReceipt) (any, error) {
	if b.TightCleanup != nil {
		if q.hostID() != b.HostId {
			return nil, fail(403, "Tight cleanup host rejected")
		}
		if b.AccountObservation != nil || b.AccountCatalogue != nil {
			return nil, fail(400, "Expected one account receipt")
		}
		c, err := commandOf(q, b.HostId, b.ExecutionId, b.CommandId, "Tight cleanup receipt ownership rejected")
		if err != nil {
			return nil, err
		}
		return struct {
			OK bool `json:"ok"`
		}{true}, recordTightCleanup(q, c, b.HostId, b.TightCleanup)
	}
	if (b.AccountObservation == nil) == (b.AccountCatalogue == nil) {
		return nil, fail(400, "Expected accountObservation or accountCatalogue")
	}
	c, err := commandOf(q, b.HostId, b.ExecutionId, b.CommandId, "Account inspection ownership rejected")
	if err != nil {
		return nil, err
	}
	var p struct {
		AccountID    *string `json:"accountId"`
		Binding      *string `json:"binding"`
		NativeHostID string  `json:"nativeHostId"`
		Mode         string  `json:"mode"`
	}
	json.Unmarshal(c.Payload, &p) // a field of another type reads as absent, and fails the match below
	var accountID string
	var binding *string
	if o := b.AccountObservation; o != nil {
		accountID, binding = o.AccountId, &o.Binding
	} else {
		accountID, binding = b.AccountCatalogue.AccountId, b.AccountCatalogue.Binding
	}
	sameBinding := (binding == nil) == (p.Binding == nil) && deref(binding) == deref(p.Binding)
	if c.Kind != string(contract.CommandKindAccountInspect) || p.AccountID == nil || *p.AccountID != accountID || !sameBinding {
		return nil, fail(403, "Account inspection ownership rejected")
	}
	provision := p.Mode == contract.AccountProvisionLoginMode
	if provision {
		a, err := accountGet(q, accountID)
		if err != nil {
			return nil, err
		}
		allowed, err := harnessAllowed(q, b.HostId, a.Harness)
		if err != nil {
			return nil, err
		}
		if !allowed || a.Harness != "codex" || p.NativeHostID != b.HostId {
			return nil, fail(403, "Account home preparation is disallowed on this executor")
		}
	}
	if b.AccountCatalogue != nil {
		if !provision && (p.Mode != "catalogue" || p.Binding != nil) {
			return nil, fail(403, "Account catalogue inspection ownership rejected")
		}
		return accountCatalogue(q, b.AccountCatalogue, p.NativeHostID, provision)
	}
	o := b.AccountObservation
	if o.Login != nil && !isAccountLoginMode(p.Mode) {
		return nil, fail(403, "Account login ownership rejected")
	}
	if provision {
		bindings, err := accountHostCatalogue(q, p.NativeHostID, "codex")
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(bindings, func(m catalogueBinding) bool {
			return sameText(m.Name, binding) && deref(m.OwnerAccountID) == accountID
		}) {
			return nil, fail(409, "Fleet has not confirmed the protected account home")
		}
	}
	e, err := q.db().ExecutionByID(q.ctx(), b.ExecutionId)
	if err != nil {
		return nil, err
	}
	// The check is named by its command and report, so a resend of a report already taken records nothing twice.
	return accountReport(q, o, p.NativeHostID, c.HostID, authExecutionStartedAt(e), c.ID+":"+frameHash(o))
}

// projectReceiptRoute: an operation registered with read=true (project_context, catalogue, ...) runs in a read
// transaction without GLOBAL, as on the ops and agent-tool paths; a slow read must not queue every host poll and receipt
// behind it. Every other operation keeps the GLOBAL write transaction.
func projectReceiptRoute(q *Request, b *contract.ProjectReceipt) (any, error) {
	op, ok := projectOperation(string(b.Delegation.Operation))
	read := ok && op.read
	locks := []string{GLOBAL}
	if read {
		locks = nil
	}
	return receiptTx(q, !read, locks, func() (any, string, error) {
		r, err := projectReceiptIn(q, b)
		return r, "", err
	})
}

// projectOperation: the registered operation a native agent's project operation runs (projects area first, then the
// shared operation table). account_list has its own native-agent path and is not registered here.
func projectOperation(name string) (registeredOp, bool) {
	if name == "account_list" {
		return registeredOp{}, false
	}
	if op, ok := projectOps[name]; ok {
		return op, true
	}
	op, ok := operations[name]
	return op, ok
}

// projectReceiptIn: POST /api/hosts/project-operations (contract.ProjectReceipt), a project operation of a native agent.
func projectReceiptIn(q *Request, b *contract.ProjectReceipt) (any, error) {
	d := &b.Delegation
	c, err := commandOf(q, b.HostId, b.ExecutionId, b.CommandId, "Project grant rejected")
	if err != nil {
		return nil, err
	}
	s, err := sessionByID(q, c.SessionID)
	if err != nil {
		return nil, err
	}
	if s.ProjectID == "" || d.ProjectId != s.ProjectID {
		return nil, fail(403, "Project grant rejected")
	}
	bindToolHTTPSpan(q, b.ExecutionId, s.ProjectID, string(d.Operation))
	if err := refuseUnknownFields(string(d.Operation), jsonBytes(d.Arguments), "projectId"); err != nil {
		return nil, err
	}
	args := recOf(d.Arguments)
	if d.Operation == contract.ProjectOperationPipelineGet && args["requestId"] != nil && args["projectId"] != nil && rawText(args["projectId"]) != s.ProjectID {
		return nil, fail(403, "Project grant rejected")
	}
	args["projectId"] = jsonBytes(s.ProjectID)
	return projectReceipt(q, string(d.Operation), args, b.ExecutionId, s)
}

// statusReceiptIn: POST /api/hosts/receipts (contract.Receipt), a command's status.
func (a *App) statusReceiptIn(q *Request, b *contract.Receipt, plannedLocks []string) (any, string, error) {
	if txHasLock(q.tx, GLOBAL) {
		locks, err := hostReceiptEntityLocks(q, b.ExecutionId)
		if err != nil {
			return nil, "", err
		}
		if err := acquireTxLock(q, locks...); err != nil {
			return nil, "", err
		}
	}
	if replay, err := hostFaultReplay(q, b); err != nil || replay {
		return contract.ReceiptReply{Ok: true}, "", err
	}
	if err := ownedBody(q, b.HostId, b.ExecutionId); err != nil {
		return nil, "", err
	}
	if err := lockExecutionTask(q, b.ExecutionId); err != nil {
		return nil, "", err
	}
	// Match executionStop's row lock so an overlapping started/accepted
	// receipt cannot overwrite a durable stop request.
	locked, err := q.db().ExecutionLockState(q.ctx(), b.ExecutionId)
	if err != nil {
		return nil, "", err
	}
	if !txHasLock(q.tx, GLOBAL) && receiptLocks(b)[0] == GLOBAL {
		current, err := hostReceiptScopedLocks(q, b, true)
		if err != nil {
			return nil, "", err
		}
		if current == nil || !slices.Equal(current, plannedLocks) {
			return nil, "", fail(http.StatusServiceUnavailable, "Receipt lock scope changed; retry the receipt")
		}
	}
	status := string(b.Status) // an enum value: Validate refused any other
	// Read the command under the execution fence. Abandonment may have
	// changed its provisional status.
	c, err := commandGet(q, b.CommandId)
	if err != nil {
		return nil, "", err
	}
	if c.ExecutionID != b.ExecutionId || c.HostID != b.HostId {
		return nil, "", fail(403, "Command rejected")
	}
	cleanup := c.Kind == string(contract.CommandKindHostProjectCleanup)
	cleanupUnconfirmed := cleanup && status == "unknown"
	if cleanupUnconfirmed {
		// Startup's unknown receipt closes the local journal entry.
		// A fresh, fenced attempt is possible without claiming a baseline.
		status = "failed"
	}
	if c.Status == "stopped" && c.StopDetail == checkoutHolderRevoked {
		// An already delivered command can report after revocation. Retain
		// the access refusal and avoid applying or retrying the stale receipt.
		return contract.ReceiptReply{Ok: true}, "", nil
	}
	if lost, err := executionMaybe(q, b.ExecutionId); err != nil {
		return nil, "", err
	} else if lost != nil && lost.rest["hostOfflineLost"] != nil && lost.terminal() {
		switch {
		case c.Kind == "start" || c.Kind == "script":
			// The coordinator reclaimed or stopped this run while its host was offline: the returning host's work report is
			// stale. It changes neither the run nor its command; a terminal one stays evidence for task Stop, as for any late
			// terminal receipt of an ended run.
			if receiptRank[status] == 3 && locked.Observation == db.ObservationUnconfirmed && executionEnds(string(locked.State)) {
				if err := q.db().ExecutionRetainTaskStopReceipt(q.ctx(), db.ExecutionRetainTaskStopReceiptParams{
					ExecutionID: b.ExecutionId, CommandID: c.ID, Status: status,
				}); err != nil {
					return nil, "", err
				}
			}
			if err := audit(q, "execution:"+b.ExecutionId, "stale_receipt", nil, c.ID, auditExtra{Reason: "host offline: late " + status + " receipt refused"}); err != nil {
				return nil, "", err
			}
			return contract.ReceiptReply{Ok: true}, "", nil
		case c.Kind == "stop" && status == "stopped" && c.Status == "stopped" && c.StopDetail == "abandoned":
			// Reclaim closed the pending stop without the host; the returning host's own receipt is the proof it stopped.
			c.StopDetail = hostConfirmedStop
			if err := commandPut(q, &c); err != nil {
				return nil, "", err
			}
			return contract.ReceiptReply{Ok: true}, "", nil
		}
	}
	cur := receiptRank[c.Status]
	restore := lateStartReceiptCandidate(c, status) &&
		abandonedAgentRun(locked.Kind, locked.State, locked.Observation, locked.Problem)
	// An earlier progress report resent after its answer timed out, once the run moved on, changes nothing.
	if !restore && receiptRank[status] < cur && (b.Status == contract.ReceiptStatusAccepted || b.Status == contract.ReceiptStatusStarted) {
		return contract.ReceiptReply{Ok: true}, "", nil
	}
	if !restore && (receiptRank[status] < cur || cur == 3 && status != c.Status) {
		return nil, "", fail(409, "Receipt regression")
	}
	// A stopped receipt or the work command's own terminal receipt can
	// settle the Stop observation after the execution was abandoned.
	workReceipt := c.Kind == "script" || c.Kind == "start"
	closedWork := receiptRank[status] == 3 && (workReceipt || c.Kind == "stop" && status == "stopped")
	if closedWork && !restore && locked.Observation == db.ObservationUnconfirmed && executionEnds(string(locked.State)) {
		if err := q.db().ExecutionRetainTaskStopReceipt(q.ctx(), db.ExecutionRetainTaskStopReceiptParams{
			ExecutionID: b.ExecutionId, CommandID: c.ID, Status: status,
		}); err != nil {
			return nil, "", err
		}
	}
	if cur == 3 && !restore { // a repeated terminal receipt (an outbox retry) changes nothing: the gate and onReceipt ran once
		return contract.ReceiptReply{Ok: true}, "", nil
	}
	if ev := b.ProcessClosed; ev != nil {
		if (c.Kind != "start" && c.Kind != "script") ||
			(status == "accepted" || status == "started") ||
			ev.Type != string(contract.FleetEventTypeProcessClosed) ||
			ev.Id != b.CommandId+"-"+strconv.FormatInt(ev.Seq, 10) {
			return nil, "", fail(400, "Invalid bundled process close")
		}
		batch := &contract.HostEvents{HostId: b.HostId, ExecutionId: b.ExecutionId, Events: []contract.HostEvent{*ev}}
		wire := jsonBytes(batch)
		if _, err := ingestIn(q, wire, recOf(json.RawMessage(wire)), batch); err != nil {
			return nil, "", err
		}
	}
	if c.Kind == string(contract.CommandKindTeardown) {
		// Cleanup reuses the execution ID. Its receipt settles only the cleanup command.
		c.Status = status
		if err := commandPut(q, &c); err != nil {
			return nil, "", err
		}
		if receiptRank[status] == 3 {
			afterCommit(q, a.wakeDispatch)
		}
		return contract.ReceiptReply{Ok: true}, "", nil
	}
	e, err := getExecution(q, b.ExecutionId)
	if err != nil {
		return nil, "", err
	}
	wasFinal, kind := e.terminal(), c.Kind
	if b.PreparedCheckout != nil && (kind != string(contract.CommandKindPrepareCheckout) || status != "completed") {
		return nil, "", fail(400, "Invalid prepared checkout receipt")
	}
	checkoutProblem := ""
	if b.CleanProjectBaseline != nil && (kind != string(contract.CommandKindHostProjectCleanup) || status != "completed") {
		return nil, "", fail(400, "Invalid host project cleanup receipt")
	}
	if b.LocalUsage != nil && (kind != string(contract.CommandKindLocalUsage) || status != "completed") {
		return nil, "", fail(400, "Invalid local usage receipt")
	}
	if !wasFinal && kind == string(contract.CommandKindLocalUsage) && status == "completed" {
		if err := settleLocalUsage(q, c.HostID, b.LocalUsage); err != nil {
			return nil, "", err
		}
	}
	if cleanup && (status == "completed" || status == "failed") {
		checkoutProblem, err = settleHostProjectCleanup(q, e, c, cleanupUnconfirmed, isTrue(b.CleanProjectBaseline), deref(b.Error))
		if err != nil {
			return nil, "", err
		}
	}
	if !wasFinal && kind == string(contract.CommandKindPrepareCheckout) && status == "completed" {
		checkoutProblem, err = settleProjectCheckout(q, &e, c, deref(b.PreparedCheckout))
		if err != nil {
			return nil, "", err
		}
	} else if !wasFinal && kind == string(contract.CommandKindPrepareCheckout) && status == "failed" {
		if err := settleProjectCheckoutFailed(q, &e, c); err != nil {
			return nil, "", err
		}
	}
	if !wasFinal && b.NativeSpawn != nil {
		observeNativeSpawn(q, &e, &c, b)
	}
	native := deref(b.NativeSessionId)
	if native != "" {
		if len([]rune(native)) > 300 {
			return nil, "", fail(400, "Invalid text")
		}
		var start *agentCommand
		if kind == "start" {
			start = &c
		}
		known, err := agentKnownNative(q, &e, start)
		if err != nil {
			return nil, "", err
		}
		if known != "" && known != native {
			return nil, "", fail(409, "Native identity conflict")
		}
	}
	captureNative := (!wasFinal || restore) && kind == "start" && native != "" && e.NativeSessionID == "" && (status == "started" || status == "completed")
	if captureNative {
		e.NativeSessionID = native
	}
	c.Status = status
	if restore && cur == 3 && c.StopDetail == "abandoned" {
		err = restoreAbandonedStart(q, c)
	} else {
		err = commandPut(q, &c)
	}
	if err != nil {
		return nil, "", err
	}
	if wasFinal && kind == "steer" {
		// The receipt belongs to the command. Keep the ended run's record and
		// use the actual steering result even if the execution failed.
		return contract.ReceiptReply{Ok: true}, "", agentCommandReceipt(q, &c, &e, status)
	}
	if restore {
		if locked.StartedAt != nil {
			e.StartedAt = jsonBytes(locked.StartedAt.UnixMilli())
		}
		if locked.EndedAt != nil {
			e.rest["abandonedAt"] = jsonBytes(locked.EndedAt)
		}
		if err := prepareLateStartReceipt(q, &e, &c); err != nil {
			return nil, "", err
		}
	}
	oom := kind == "start" && status == "failed" && deref(b.Error) == contract.RunOutOfMemory
	if !wasFinal && !restore && kind == "start" && status == "failed" && !oom {
		// A host or environment fault before the agent started moves the run to another host (hostfault.go).
		moved, err := a.requeueHostFault(q, &e, &c, deref(b.Error))
		if err != nil {
			return nil, "", err
		}
		if moved {
			return contract.ReceiptReply{Ok: true}, "", nil
		}
	}
	reason := deref(b.Error)
	if checkoutProblem != "" {
		status, reason = "failed", checkoutProblem
	}
	lost := false
	confirmed := false
	if (!wasFinal || restore) && kind != "steer" && (kind != "stop" || status == "stopped") {
		if s, ok := receiptState[status]; ok {
			e.State, e.Observation = s, "confirmed"
			confirmed = true
		} else { // 'unknown': the host lost track; the state stays, unconfirmed
			e.Observation, lost = "unconfirmed", true
		}
	}
	deaf := false // a run without its Fleet operations fails even if its harness reports completion
	if confirmed && kind == "start" && e.terminal() {
		operations, err := runOperations(q, e.ID)
		if err != nil {
			return nil, "", err
		}
		if deaf = operations == "missing"; deaf && status != "stopped" {
			e.State = "failed"
		}
	}
	// A control acknowledgement is not execution evidence; an unknown stop cannot clear uncertainty.
	if !wasFinal && kind == "stop" && status == "unknown" {
		e.Observation, lost = "unconfirmed", true
	}
	e.UpdatedAt = nowMs()
	if status == "started" && !jsonGiven(e.StartedAt) {
		e.StartedAt = jsonBytes(e.UpdatedAt)
	}
	if kind != "steer" && (status == "completed" || status == "failed" || status == "stopped") && !jsonGiven(e.FinishedAt) && !restore {
		e.FinishedAt = jsonBytes(e.UpdatedAt)
	}
	if reason != "" {
		e.Error = reason
	}
	if confirmed && oom {
		load := a.effectiveHostLoad(c.HostID, nil)
		if !load.placementObservationStale(e.UpdatedAt) {
			e.OOMFree = load.MemFree
		}
	}
	if (!wasFinal || restore) && b.ProcessClosed != nil {
		var closed contract.ProcessClosed
		if json.Unmarshal(b.ProcessClosed.Data, &closed) == nil && closed.ScopeMemory != nil && closed.ScopeMemory.Validate() == nil {
			sm := closed.ScopeMemory
			if sm.PeakBytes != nil || sm.SampledPeakBytes != nil || sm.LimitBytes != nil || sm.ParentLimitBytes != nil || sm.OomCause != nil {
				e.ScopeMemory = sm
			}
		}
	}
	// The registered cause replaces one that an event of the run recorded before. A restored run keeps the abandonment
	// marker until it is restored (abandonedAgentRun).
	recordDeaf := func() error {
		cause := botNoOperations + ": the run on " + c.HostID + " started without its Fleet operations"
		return q.db().RunProblemSet(q.ctx(), db.RunProblemSetParams{ID: e.ID, Problem: &cause})
	}
	if deaf && !restore {
		if err := recordDeaf(); err != nil {
			return nil, "", err
		}
	} else if !wasFinal && e.State == "failed" {
		if err := recordExecutionProblem(q, e.ID, reason); err != nil {
			return nil, "", err
		}
	}
	if (kind == "start" || kind == "script") && status == "completed" && (!wasFinal || restore) && !deaf {
		// Every declaration reaches the gate: a dropped one would let a required output go unwaited.
		gate, err := artifactGate(q, e.ID, b.Artifacts)
		if err != nil {
			return nil, "", err
		}
		var record rawObject // the gate sets fields agentExecution does not name (an error object, the wait)
		if err := json.Unmarshal(jsonBytes(e), &record); err != nil {
			return nil, "", err
		}
		for k, v := range gate {
			record[k] = v
		}
		if e, err = asT[agentExecution](record); err != nil {
			return nil, "", err
		}
	}
	if kind == "start" && status == "completed" && (!wasFinal || restore) {
		record := rawObject(recOf(e))
		if err := qualifyRunWork(q, record, record.text("taskId")); err != nil {
			return nil, "", err
		}
		if record.text("state") != e.State {
			if e, err = asT[agentExecution](record); err != nil {
				return nil, "", err
			}
		}
	}
	if (kind == "start" || kind == "account-inspect") && (status == "completed" || status == "failed") {
		if kind == "account-inspect" {
			if err := observeLimitRefreshOutcome(q, c); err != nil {
				return nil, "", err
			}
		}
		var payload rawObject
		_ = lenientDecode(c.Payload, &payload)
		cause := accountAuthFailureCause(deref(b.Error))
		if binding := authCommandBinding(kind, payload); binding != "" && (status == "completed" || cause != "") {
			accountID := firstString(effectiveAccountID(e.EffectiveAccount), payload.text("accountId"))
			startedAt, _ := jsonAs[int64](e.StartedAt)
			if startedAt == 0 {
				startedAt = e.CreatedAt
			}
			if err := observeAccountAuthUse(q, accountID, c.HostID, binding, startedAt, cause); err != nil {
				return nil, "", err
			}
		}
	}
	replaced := false
	if !wasFinal && status == "failed" && kind == "start" && !oom {
		replaced, err = replaceRejectedTaskResume(q, &e, &c, b.ProcessClosed)
		if err != nil {
			return nil, "", err
		}
	}
	if restore {
		if err := writeExecutionRecord(q, recOf(e), nil, true, true); err != nil {
			return nil, "", err
		}
		if err := audit(q, "execution:"+e.ID, "terminalReceiptRestored", "unknown:abandoned", status,
			auditExtra{ProjectID: strPtr(e.ProjectID), Reason: lateStartReceiptReason}); err != nil {
			return nil, "", err
		}
	} else if err := executionPut(q, &e); err != nil {
		return nil, "", err
	}
	if deaf && restore {
		if err := recordDeaf(); err != nil {
			return nil, "", err
		}
	}
	// Once an execution is terminal, withheld pending work no longer owns
	// a delivery or cleanup obligation. Keep started commands for late receipts.
	if isTrue(e.TaskStopRequested) && e.terminal() {
		if _, err := commandStop(q, commandStopFilter{executionID: &b.ExecutionId, statuses: []db.CommandStatus{db.CommandStatusPending}, kinds: stopWithheldKinds}); err != nil {
			return nil, "", err
		}
	}
	if confirmed {
		if err := markObservation(q, e.ID, "confirmed"); err != nil {
			return nil, "", err
		}
	}
	if confirmed && e.terminal() && (!wasFinal || restore) {
		// The route's health reads the confirmed outcome in the receipt's transaction (routehealth.go).
		row, err := q.db().ExecutionByID(q.ctx(), e.ID)
		if err != nil {
			return nil, "", err
		}
		if err := routeObserveRun(q, row); err != nil {
			return nil, "", err
		}
	}
	if restore {
		if err := restoreLateStartSession(q, &e, status, captureNative); err != nil {
			return nil, "", err
		}
	} else if captureNative {
		if err := agentCaptureNative(q, &e, native); err != nil {
			return nil, "", err
		}
	}
	if !wasFinal && kind == "start" && status == "completed" && e.BotContext != nil {
		cause, err := firstBotLaunchWork(q, e.ID)
		if err != nil {
			return nil, "", err
		}
		if cause != "" {
			if err := problemClose(q, cause); err != nil {
				return nil, "", err
			}
		}
	}
	if e.State != "waiting" {
		reported := status
		if e.State == "failed" && status == "completed" {
			reported = "failed"
		}
		if restore {
			if err := notifyLateStartReceipt(q, &e, reported); err != nil {
				return nil, "", err
			}
		} else if !replaced {
			if err := agentCommandReceipt(q, &c, &e, reported); err != nil {
				return nil, "", err
			}
		}
		if e.terminal() {
			if e.SessionID != "" && (kind == "start" || kind == "stop" || kind == "script") {
				if err := releaseSettledSessions(q, []string{e.SessionID}); err != nil {
					return nil, "", err
				}
			}
			// The dispatch pass promotes the session's next message after settlement commits.
			afterCommit(q, func() { a.wakeDispatch() })
		}
	}
	if lost {
		afterCommit(q, func() {
			a.wakeDispatch()
		})
	}
	if !wasFinal && kind == "readiness" && (status == "completed" || status == "failed") && e.ProjectID != "" {
		if err := reconcileProjectPreparationQuestion(q, e.ProjectID); err != nil {
			return nil, "", err
		}
	}
	if kind == string(contract.CommandKindPublishing) && (status == "completed" || status == "failed" || status == "stopped") {
		cid, st, errMsg := c.ID, status, e.Error
		afterCommit(q, func() {
			publishingNotifyCommand(cid, st, errMsg)
		})
	}
	ended := ""
	if e.terminal() || lost {
		ended = e.ID
	}
	return contract.ReceiptReply{Ok: true}, ended, nil
}

// Keep the first specific cause, even if the terminal receipt has already left an unreported failure.
func recordExecutionProblem(q *Request, executionID, detail string) error {
	problem := compactProblemDetail(detail, 180)
	if problem == "" {
		return nil
	}
	return q.db().EventsExecutionProblem(q.ctx(), db.EventsExecutionProblemParams{ID: executionID, Problem: &problem})
}

// agentAccountList: the subscriptions a native agent's work may use (its director's, or taken for its project), without
// host roots or bindings. Fixed: the TypeScript coordinator handed a native agent every subscription with every host's roots.
func agentAccountList(q *Request, project, executionID string) (any, error) {
	e, err := getExecution(q, executionID)
	if err != nil {
		return nil, err
	}
	accounts, err := accountsAll(q)
	if err != nil {
		return nil, err
	}
	// agentListedAccount: what a native agent sees of a subscription.
	type agentListedAccount struct {
		ID      string          `json:"id"`
		Name    *string         `json:"name"`
		Harness *string         `json:"harness"`
		Holder  *string         `json:"holder"`
		Intake  *string         `json:"intake"`
		Plan    json.RawMessage `json:"plan"`
	}
	out := []agentListedAccount{}
	for _, a := range accounts {
		if deref(a.Holder) != e.DirectedBy && !inList(a.takeProjects(), project) {
			continue
		}
		out = append(out, agentListedAccount{ID: a.ID, Name: a.Name, Harness: a.Harness, Holder: a.Holder, Intake: a.Intake, Plan: a.Plan})
	}
	return struct {
		Accounts []agentListedAccount `json:"accounts"`
	}{out}, nil
}
