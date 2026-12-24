// site_call of a Fleet run (docs/designs/fleet-project-access.md#site-operations-from-fleet-runs): a run of a project
// calls the operations of that project's site grants that name the person directing it, through the same checks and the
// same gateway call as an outside agent's (runSiteCall).
package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// siteRunKeep: how long a finished call's answer stays for a resent request. The host resends a request whose answer
// it did not read, and gives up within half an hour (serverFailLimit, go/executor/outbox.go).
const siteRunKeep = 30 * time.Minute

func init() { op(siteCallTool, siteCallOp) }

// siteToolMissing: what a run reads when Fleet could not resolve its site grants at the start; the log has the error.
const siteToolMissing = "site_call is not among your tools: Fleet could not read this project's site grants when the run started. If the work needs the site's operations, say so in your report; a new run gets the tool again."

// projectSiteGrants: the live site grants of project that name p, as the runs p directs use them.
func projectSiteGrants(q *Request, p *Person, project string) ([]hubSiteGrant, error) {
	if project == "" || !mayAccessProjectID(p, project) {
		return nil, nil
	}
	rows, err := q.db().AccessGrantList(q.ctx(), project)
	if err != nil {
		return nil, err
	}
	var live []accessGrant
	for _, row := range rows {
		if g := accessGrantOf(db.AccessGrantGetRow(row)); g.Kind == "site" && accessGrantLive(g) && grantAudienceAllows(g, p) {
			live = append(live, g)
		}
	}
	if len(live) == 0 {
		return nil, nil
	}
	conns, err := siteTargetConns(q)
	return hubSiteGrants(p, live, conns), err
}

// readOnlySites: the grants as a read-only run (a reviewer) uses them: the gateway refuses every write operation.
func readOnlySites(sites []hubSiteGrant) []hubSiteGrant {
	for i := range sites {
		sites[i].Level = "read"
	}
	return sites
}

// runSiteOperations: the tools a run gets with its site grants: site_call, which names each grant, its operations and
// its end, and my_access. None without a grant, and none for a run that works for a bot: botMayCall refuses it there.
func runSiteOperations(q *Request, run, email, project string, readOnly bool) ([]agentOperation, error) {
	if bot, err := runBot(q, run); err != nil || bot.Bot != "" {
		return nil, err
	}
	p, err := resolveAccessTx(q.ctx(), q.tx, email)
	if err != nil {
		return nil, err
	}
	sites, err := projectSiteGrants(q, p, project)
	if err != nil || len(sites) == 0 {
		return nil, err
	}
	if readOnly {
		sites = readOnlySites(sites)
	}
	lines := make([]string, len(sites))
	for i, g := range sites {
		lines[i] = siteGrantLine(project, g)
	}
	out := make([]agentOperation, 0, 2)
	for _, name := range []string{siteCallTool, "my_access"} {
		op := contract.Operations[name]
		out = append(out, agentOperation{Name: name, Description: op.Description, InputSchema: op.AgentSchema()})
	}
	out[0].Description += " Granted: " + strings.Join(lines, "; ")
	return out, nil
}

// siteRunCall: one call in flight or just finished; done closes when reply and err are set.
type siteRunCall struct {
	at    time.Time
	done  chan struct{}
	reply contract.SiteCallReply
	err   error
}

func siteCallOp(q *Request, r *contract.SiteCallRequest) (contract.SiteCallReply, error) {
	var none contract.SiteCallReply
	run, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || run == "" {
		return none, fail(403, "site_call serves a Fleet run. An outside agent calls it through its Fleet agent connection; a person opens the site itself.")
	}
	if q.toolKey == "" {
		return q.app.siteCallOfRun(q, run, r)
	}
	// The host resends a request whose answer it did not read: the resent one waits for the first and answers the same.
	q.app.siteRuns.Range(func(k, v any) bool { // each call drops the answers no request can still ask for
		if time.Since(v.(*siteRunCall).at) > siteRunKeep {
			q.app.siteRuns.Delete(k)
		}
		return true
	})
	call := &siteRunCall{at: time.Now(), done: make(chan struct{})}
	key := run + " " + q.toolKey
	if first, joined := q.app.siteRuns.LoadOrStore(key, call); joined {
		call = first.(*siteRunCall)
		select {
		case <-call.done:
			return call.reply, call.err
		case <-q.ctx().Done():
			return none, q.ctx().Err()
		}
	}
	call.err = errors.New("site_call stopped") // what a joined request reads if the call panics
	defer func() {
		close(call.done)
		if call.err != nil {
			q.app.siteRuns.Delete(key) // refused before the site: a resent call is checked again
		}
	}()
	call.reply, call.err = q.app.siteCallOfRun(q, run, r)
	return call.reply, call.err
}

// siteCallOfRun checks the run and its person, calls the site and records the call. A refusal before the gateway is an
// error; once the gateway was asked, its answer is a reply whatever the outcome, so the host never resends it.
func (a *App) siteCallOfRun(q *Request, run string, r *contract.SiteCallRequest) (contract.SiteCallReply, error) {
	started := time.Now()
	ctx := context.WithoutCancel(q.ctx()) // the call and its record outlive a request the host gave up on
	caller := siteCaller{run: run}
	err := a.store.Read(ctx, nil, func(tx *Request) error {
		row, err := tx.db().ExecutionByID(tx.ctx(), run)
		if err != nil {
			return err
		}
		e, err := executionAs[agentExecution](row)
		if err != nil {
			return err
		}
		step, err := executionAs[dispatchExecution](row)
		if err != nil {
			return err
		}
		if row.Kind != db.ExecutionKindAgentRun || deref(row.ProjectID) == "" || row.ExperimentID != nil || row.StepID != nil ||
			step.PipelineRunID != nil || step.PipelineStepID != nil {
			return fail(403, "site_call serves an agent run of a project, not a Lab trial or a pipeline step")
		}
		caller.project = *row.ProjectID
		if r.ProjectId != caller.project {
			return fail(403, "This run belongs to project "+caller.project+": it calls only that project's site. Start a run in "+r.ProjectId+" for its site.")
		}
		if caller.person, err = resolveAccessTx(tx.ctx(), tx.tx, q.person.Email); err != nil {
			return err
		}
		if caller.sites, err = projectSiteGrants(tx, caller.person, caller.project); err != nil {
			return err
		}
		s, err := sessionMaybe(tx, e.SessionID)
		if err != nil {
			return err
		}
		if e.Dispatch != nil && deref(e.Dispatch.Access) == "read" || s != nil && s.Access == "read" {
			caller.sites, caller.reads = readOnlySites(caller.sites), true
		}
		return nil
	})
	if err != nil {
		return contract.SiteCallReply{}, err
	}
	ask := siteAsk{Target: deref(r.Target), Operation: r.Operation}
	if r.Params != nil {
		ask.Params = jsonBytes(r.Params)
	}
	var used hubSiteGrant
	caller.sending = func(ctx context.Context, grant hubSiteGrant) error {
		used = grant
		if grant.Level != "write" || q.toolKey == "" {
			return nil
		}
		return a.siteCallOnce(ctx, caller.person, run, q.toolKey, ask)
	}
	out, callErr := a.runSiteCall(ctx, caller, ask)
	if out.connection == "" {
		out.connection = "agent-hub"
	}
	out.settle(callErr)
	auth := &hubAuthContext{person: caller.person, run: run}
	err = a.store.Write(ctx, nil, nil, func(tx *Request) error {
		return insertHubToolRun(tx, auth, "", siteCallTool, out, started.UnixMilli(), max(time.Since(started).Milliseconds(), 0))
	})
	if err != nil {
		// The answer matters more to the run, and the gateway's spool line records a call that reached the site.
		log.Printf("site_call %s of run %s: not recorded: %v", out.callID, run, err)
	}
	if out.callID == "" {
		var refused *HTTPError
		if code := deref(out.errorCode); code != "tool-error" && errors.As(callErr, &refused) {
			callErr = fail(refused.Code, code+": "+refused.Msg)
		}
		return contract.SiteCallReply{}, callErr
	}
	reply := contract.SiteCallReply{CallId: out.callID, Target: out.connection, Operation: r.Operation, Outcome: string(out.outcome),
		Status: out.status, GrantExpiresAt: used.ExpiresAt}
	if callErr != nil {
		reply.ErrorCode, reply.Reason = out.errorCode, new(callErr.Error())
	} else {
		reply.Result = jsonBytes(out.result)
	}
	return reply, nil
}

// siteCallOnce claims a call that may write, before it is sent: when the coordinator restarts before answering, the
// host resends the request, and a second write is refused with what to do instead. The receipt holds no params or reply.
func (a *App) siteCallOnce(ctx context.Context, p *Person, run, key string, ask siteAsk) error {
	first := false
	err := a.store.Write(ctx, nil, nil, func(tx *Request) error {
		tx.person = p
		_, err := agentReceipt(tx, &key, run, siteCallTool, ask, func() (any, error) {
			first = true
			return struct {
				Sent bool `json:"sent"`
			}{true}, nil
		})
		return err
	})
	if err == nil && !first {
		err = fail(409, "This site call was already sent and Fleet restarted before its answer came back, so its outcome is unknown. Fleet did not send it again. Read the result on the site; when the operation did not happen, or only reads, call it again.")
	}
	return err
}
