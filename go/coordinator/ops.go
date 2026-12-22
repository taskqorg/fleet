// Operation plumbing: runOp, the one dispatcher of operations, and the declared auth rule of the contract (the only
// authorization rule of an operation).
package main

import (
	"encoding/json"
	"errors"
	"strings"

	"fleet/contract"
)

// toolReceipt: a host agent's tool call identity (agent_receipts.go); its write commits with its acknowledgment.
type toolReceipt struct {
	key       *string
	execution string
	payload   any // what the receipt hashes: the arguments as the caller bound them (nil: the body)
}

// runOp is the one dispatcher of operations: POST /api/ops/{name} and the MCP servers (/api/tools, /api/project-tools,
// /api/recovery-tools, /api/hosts/agent-tools). A long operation runs without a surrounding transaction (it opens its
// own); any other runs in its own transaction in the person's scope. Every call refreshes the person's access and passes
// the operation's declared auth rule (declaredAuth) before its body is decoded. rc, when set, records a host agent's
// write with its receipt.
func (a *App) runOp(q *Request, name string, b json.RawMessage, rc *toolReceipt) (any, error) {
	reg, ok := operations[name]
	if !ok {
		return nil, fail(404, "Unknown operation")
	}
	nameHTTPSpan(q.ctx(), name)
	sub := *q
	if q.r != nil {
		ctx := withWriteOperation(q.baseCtx(), name)
		sub.r = q.r.WithContext(withDBPoolOperation(ctx, name))
	}
	sub.body = b
	if name == "access_onboard" && recOf(b)["code"] != nil {
		return typedOp(accessSubmitLoginCode)(&sub)
	}
	if h, ok := longOperations[name]; ok {
		sub.tx = nil
		sub.accessTx = nil
		if err := authorizeOp(&sub, name); err != nil {
			return nil, err
		}
		return h(&sub)
	}
	// A balance preview uses the same authority and typed input as a write, in
	// a read transaction with no write receipt or dispatch wake.
	read := reg.read || name == "balance_set" && string(recOf(b)["dryRun"]) == "true"
	if !read || sub.tx == nil {
		sub.tx = nil
		sub.accessTx = nil
	}
	if name == "task_create" && jsonGiven(recOf(b)["youtrackIssue"]) {
		if err := prepareTaskYoutrackOp(&sub, rc); err != nil {
			return nil, err
		}
	}
	if name == "access_status" && sub.tx == nil {
		sub.accessSplit = accessFailureClasses(sub.baseCtx())
	}
	var out any
	run := func(sub *Request) error {
		err := authorizeOp(sub, name)
		if err != nil {
			return err
		}
		if sub.hubFleet != nil && !read {
			if err := sub.hubFleet.authorizeWrite(sub); err != nil {
				return err
			}
		}
		if rc != nil && !read {
			if _, err = getExecution(sub, rc.execution); err != nil {
				return err
			}
			payload := rc.payload
			if payload == nil {
				payload = b
			}
			out, err = agentReceipt(sub, rc.key, rc.execution, name, payload, func() (any, error) { return reg.h(sub) })
		} else {
			if inboxReadTiming(name) {
				defer phase(sub.ctx(), "handler")()
			}
			out, err = reg.h(sub)
		}
		if err == nil && sub.hubFleet != nil && !read {
			return recordHubFleetWrite(sub, name, out)
		}
		return err
	}
	var err error
	if read {
		operation := name
		if workStallRead(name, b) {
			operation = workStallsOperation
		}
		ctx := withDBPoolOperation(q.ctx(), operation)
		if name == "questions_list" {
			err = readQuestionsList(ctx, a.store, &sub, run)
		} else {
			err = a.store.Read(ctx, &sub, run)
		}
	} else {
		if name == "session_start" && reviewStartBody(b) {
			sub.reviewQuota = a.readReviewQuota(&sub, name)
		}
		if name == "session_start" && jsonPathString(b, "reviewHeadSha") != "" {
			sub.reviewLive = a.readReviewLiveHead(&sub, name, b) // any detached review of a head, preset or not
		}
		if name == "task_request_acceptance" || name == "task_accept" {
			sub.externalForge = a.prefetchExternalForge(&sub, name, b) // never inside the write lock: a token mint needs GLOBAL
		}
		// A committed key is answered from its receipt in a read transaction, never queued behind the write lock
		// again: a retried delayed call gets its exact stored result (T-FLT-1090).
		if rc != nil && rc.key != nil && *rc.key != "" {
			if res, found := a.receiptBeforeLock(&sub, name, b, rc); found {
				return res.reply, res.err
			}
		}
		lock := GLOBAL
		if l := opLocks[name]; l != nil {
			if v := l(b); v != "" {
				lock = v
			}
		}
		var refusal error
		err = a.store.Write(withWriteOperation(q.ctx(), name), &sub, []string{lock}, func(w *Request) error {
			refusal = nil
			if name != "session_start" || rc == nil || !budgetReviewRequestShape(w, rc.execution) {
				return run(w)
			}
			if err := refreshRequestAccess(w); err != nil {
				return err
			}
			if !budgetReviewRequestShape(w, rc.execution) {
				return run(w)
			}
			err := withSavepoint(w, func(sub *Request) error {
				sub.deferConvergenceRecord = func(record func()) { afterRollback(w, record) }
				return run(sub)
			})
			if !taskRunBudgetRefusal(err) {
				return err
			}
			refusal = err
			kept, err := retainBudgetReviewRequest(w)
			if err != nil {
				return err
			}
			if !kept {
				return nil // not retained: the plain refusal stands, with no promise
			}
			var pending *progressObservationPending
			notice := budgetReviewKeptApproval
			if errors.As(refusal, &pending) {
				parked, err := retainProgressReconsideration(w, *pending)
				if err != nil {
					return err
				}
				if !parked {
					return nil // nothing is parked: the plain refusal stands, with no promise
				}
				notice = budgetReviewKeptProgress
			}
			// The request is retained: the 409 says so, and the agent-gap rules skip this sentence.
			var he *HTTPError
			if errors.As(refusal, &he) {
				refusal = &HTTPError{Code: he.Code, Msg: he.Msg + notice, Extra: he.Extra}
			}
			return nil
		})
		if err == nil && refusal != nil {
			return nil, refusal
		}
	}
	if err == nil && !read {
		a.wakeDispatch()
	}
	return out, err
}

// opLocks: the entity lock of a write operation that does not take GLOBAL (lockRank). message_send takes its session's
// lock, so messages, host polls and receipts of other sessions run in parallel; an empty session id keeps GLOBAL and
// the operation's own check refuses it.
var opLocks = map[string]func(b json.RawMessage) string{
	"worker_done": func(b json.RawMessage) string {
		if id := jsonPathString(b, "executionId"); id != "" {
			return "execution:" + id
		}
		return NOLOCK // workerDone rejects a missing execution before writing.
	},
	"queue_withdraw": func(b json.RawMessage) string {
		if sid := jsonPathString(b, "sessionId"); sid != "" {
			return "session:" + sid
		}
		return ""
	},
	"message_send": func(b json.RawMessage) string {
		if sid := jsonPathString(b, "sessionId"); sid != "" {
			return "session:" + sid
		}
		return ""
	},
	"focus_set": func(b json.RawMessage) string {
		if sid := jsonPathString(b, "sessionId"); sid != "" {
			return "session:" + sid
		}
		return ""
	},
	"work_plan_set": func(b json.RawMessage) string {
		if k, id := jsonPathString(b, "scopeKind"), jsonPathString(b, "scopeId"); k != "" && id != "" {
			return "board:" + k + ":" + id
		}
		return ""
	},
	"board_post": func(b json.RawMessage) string {
		if k, id := jsonPathString(b, "scopeKind"), jsonPathString(b, "scopeId"); k != "" && id != "" {
			return "board:" + k + ":" + id
		}
		return ""
	},
	"bot_settings_save": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_memory_save": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_run": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_pause": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_stop": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_avatar_set": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_identity_set": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_avatar_clear": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
	"bot_task_link": func(b json.RawMessage) string {
		if id := jsonPathString(b, "botId"); id != "" {
			return "bot:" + id
		}
		return ""
	},
}

// opGates: a check of an operation that runs after its auth and before its body is decoded (prepared reads off: 503).
var opGates = map[string]func(q *Request) error{}

// authorizeOp: the access refresh, the declared auth rule, then the operation's gate.
func authorizeOp(q *Request, name string) error {
	if err := refreshRequestAccess(q); err != nil {
		return err
	}
	if q.caller != nil && !appOps[name] {
		return fail(403, "An app may only run its pipelines")
	}
	if err := declaredAuth(q, name); err != nil {
		return err
	}
	if err := reviewReplanOp(q, name); err != nil {
		return err
	}
	if g := opGates[name]; g != nil {
		return g(q)
	}
	return nil
}

// declaredAuth is the one authorization rule of an operation: its contract auth (contracts/ops-*.schema.json) and the
// fixed answers of docs/designs/fleet-standard.md S4.
//   - No person (a timer, a host): refused unless auth is system.
//   - An object the person cannot see is 404: a top-level projectId outside the person's grants, a project definition
//     of an ungranted project, the named object of a holder rule that does not exist.
//   - A missing role is 403, checked first: architect needs the architect role, owner full access, holder:connection
//     the architect role too (holderRole). Then the object: holder:<kind> needs full access or the named object's
//     holder (holder:account also passes the architect role); project:<path> a grant of the project at path (404).
//
// Full access passes every role rule. A project's own definitions are read with its grant (fleet-definition-editors.md).
func declaredAuth(q *Request, name string) error {
	auth := contract.Operations[name].Auth
	if kind := jsonPathString(q.body, "kind"); kind == "project" && strings.HasPrefix(name, "definition_") && !projectDefinitionRead(name) {
		return fail(403, "Use project_create or project_update")
	}
	p := q.person
	if p == nil {
		// boot answers a person Fleet does not know (authorize lets only that request through, with unknownEmail).
		if auth == "system" || (name == "boot" && q.unknownEmail != "") {
			return nil
		}
		return fail(403, "Person required for "+name)
	}
	// host_read is refused to a viewer's own calls by hostReadAuthority; an execution a viewer directs may call it.
	if isViewer(p) && !contract.Operations[name].Read && name != "host_read" {
		return fail(403, "A viewer may only read")
	}
	if fullAccess(p) {
		return nil
	}
	// A role the person lacks is 403 before any object is looked at, so the answer says nothing about the object.
	kind := strings.TrimPrefix(auth, "holder:")
	switch {
	case auth == "architect":
		if !hasRole(p, "architect") && !(projectDefinitionRead(name) && jsonPathString(q.body, "kind") == "project") {
			return fail(403, "Architect role required")
		}
	case auth == "owner", auth == "system":
		if auth != "owner" || !p.Owner {
			return fail(403, "Only the owner may call "+name)
		}
	case strings.HasPrefix(auth, "holder:") && holderRole[kind] != "" && !hasRole(p, holderRole[kind]):
		return fail(403, "Architect role required")
	}
	if err := namedVisible(q, name); err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(auth, "holder:"):
		if kind == "account" && hasRole(p, "architect") {
			return nil
		}
		h, ok := holders[kind]
		if !ok {
			return fail(500, "No holder rule for "+auth)
		}
		holder, found, err := h(q)
		if err != nil {
			return err
		}
		if !found {
			return fail(404, "Unknown "+kind)
		}
		if holder != p.Email {
			return fail(403, "Only the holder or the owner may call "+name)
		}
	case strings.HasPrefix(auth, "project:"):
		if id := jsonPathString(q.body, strings.TrimPrefix(auth, "project:")); id != "" && !mayAccessProjectID(p, id) {
			return fail(404, "Unknown project")
		}
	}
	return nil
}

// holderRole: the role a holder rule needs besides holding the object (connections are the architect's area).
var holderRole = map[string]string{"connection": "architect"}

// namedVisible: the 404 answer for a named object outside the person's grants: a top-level projectId (an empty one of a
// prepared resource read is the handler's 400), and the project of a project definition.
func namedVisible(q *Request, name string) error {
	p := q.person
	var b struct {
		ProjectID any    `json:"projectId"`
		Kind      string `json:"kind"`
		ID        string `json:"id"`
		Keys      []struct {
			Kind string `json:"kind"`
			ID   string `json:"id"`
		} `json:"keys"`
	}
	_ = json.Unmarshal(q.body, &b)
	if id, ok := b.ProjectID.(string); ok && !(isResourceRead(name) && strings.TrimSpace(id) == "") && !mayAccessProjectID(p, id) {
		return fail(404, "Unknown project")
	}
	if strings.HasPrefix(name, "definition_") {
		if b.Kind == "project" && name != "definition_list" && !mayAccessProjectID(p, b.ID) {
			return fail(404, "Unknown project")
		}
		if name == "definition_export" {
			for _, k := range b.Keys {
				if k.Kind == "project" && !mayAccessProjectID(p, k.ID) {
					return fail(404, "Unknown project")
				}
			}
		}
	}
	return nil
}

// jsonPathString: the string at a dotted path of a JSON object; "" when absent or not a string.
func jsonPathString(body json.RawMessage, path string) string {
	cur := body
	for _, k := range strings.Split(path, ".") {
		var m map[string]json.RawMessage
		if json.Unmarshal(cur, &m) != nil {
			return ""
		}
		cur = m[k]
	}
	var s string
	if json.Unmarshal(cur, &s) != nil {
		return ""
	}
	return s
}

// body: the request body as its decoded JSON value, {} when it is none.
func body(q *Request) any {
	var b any
	json.Unmarshal(q.body, &b)
	if b == nil {
		return struct{}{}
	}
	return b
}

// reviewStartBody: a session_start that may run Fleet Review preflight. Non-review starts skip the quota pre-read;
// custom review presets fall back to reading quota inside preflightReviewSession.
func reviewStartBody(b json.RawMessage) bool {
	return jsonPathString(b, "reviewer") != "" ||
		jsonPathString(b, "role") == "reviewer" ||
		jsonPathString(b, "preset") == "review" ||
		standardReviewChoice(jsonPathString(b, "profileId")) != ""
}

type receiptReply struct {
	reply any
	err   error
}

// receiptBeforeLock replays a stored receipt for a write without taking its lock. No receipt falls through to the
// locked path; the authority and execution refusals that path gives first are returned as they are.
func (a *App) receiptBeforeLock(sub *Request, name string, b json.RawMessage, rc *toolReceipt) (receiptReply, bool) {
	probe := *sub
	probe.tx, probe.accessTx = nil, nil
	payload := rc.payload
	if payload == nil {
		payload = b
	}
	var res receiptReply
	var found bool
	err := a.store.Read(withDBPoolOperation(sub.ctx(), name), &probe, func(p *Request) error {
		// The refusals the locked path gives first (authority, execution) are answered here too, not queued.
		if res.err = authorizeOp(p, name); res.err != nil {
			found = true
			return nil
		}
		if _, res.err = getExecution(p, rc.execution); res.err != nil {
			found = true
			return nil
		}
		res.reply, found, res.err = agentReceiptReplay(p, *rc.key, rc.execution, name, frameHash(payload))
		return nil
	})
	if err != nil || !found {
		return receiptReply{}, false
	}
	return res, true
}
