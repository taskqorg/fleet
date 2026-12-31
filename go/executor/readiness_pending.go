package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
)

const browserReadinessWait = contract.BrowserReadinessWait

// pendingReadiness is owned by the command loop. The existing journal payload
// and its deadline survive restart. The read-only checks are process-local.
type pendingReadiness struct {
	deadline int64
	result   *contract.Readiness
	command  contract.Command
}

func needsBrowserReadiness(cmd contract.Command) bool {
	if cmd.Readiness == nil || cmd.Readiness.Payload == nil {
		return false
	}
	req := cmd.Readiness.Payload
	project, err := projectContext(req.Project)
	return err == nil && !(len(req.Rest["forgeMergeProbe"]) != 0 && len(project.Repos) == 1) && siteAccessDeclared(browserProject(req), project.AgentSiteAccess) &&
		project.AgentSiteAccess.Mode == contract.AgentSiteAccessModeWeb &&
		project.Execution != nil && slices.Contains(project.Execution.Tools, "browser")
}

func (e *executor) trackReadiness(id string, pending *pendingReadiness) {
	if e.readyCommands == nil {
		e.readyCommands = make(map[string]*pendingReadiness)
	}
	e.readyCommands[id] = pending
}

func (e *executor) loadReadiness() error {
	// A forced downgrade can close a pending command without knowing the new column.
	if _, err := e.db.Exec("UPDATE commands SET readiness_deadline_ms=NULL WHERE terminal=1 AND readiness_deadline_ms IS NOT NULL"); err != nil {
		return err
	}
	rows, err := e.db.Query("SELECT id,body,readiness_deadline_ms FROM commands WHERE terminal=0 AND readiness_deadline_ms IS NOT NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, body string
		var deadline int64
		if err := rows.Scan(&id, &body, &deadline); err != nil {
			return err
		}
		pending := &pendingReadiness{command: commandOf(body), deadline: deadline}
		cid, err := idOf(pending.command, "id")
		if err != nil || cid != id || !needsBrowserReadiness(pending.command) || pending.deadline <= 0 {
			return errors.New("invalid readiness journal entry")
		}
		e.trackReadiness(id, pending)
	}
	return rows.Err()
}

func readinessSpan(ctx context.Context, cmd contract.Command) (context.Context, *obs.Span) {
	run := commandSpanRun(cmd.Run(), cmd.ExecutionId())
	if run.ProjectID == "" && cmd.Readiness != nil && cmd.Readiness.Payload != nil {
		_ = json.Unmarshal(cmd.Readiness.Payload.Rest["projectId"], &run.ProjectID)
	}
	ctx = obs.WithRun(obs.WithRemote(ctx, str0(cmd.Traceparent())), run)
	return obs.Start(ctx, "project.readiness", obs.KindInternal)
}

func endReadinessSpan(ctx context.Context, span *obs.Span, ok bool) {
	if err := ctx.Err(); err != nil {
		span.End(err)
		return
	}
	if !ok {
		span.Outcome = obs.Refused
	}
	span.End(nil)
}

func (e *executor) readinessChecks(cmd contract.Command, payload any) (result contract.Readiness) {
	ctx, span := readinessSpan(context.Background(), cmd)
	defer func() { endReadinessSpan(ctx, span, result.Ok) }()
	req, _ := contractOf[contract.ProjectPayload](payload)
	project, _ := projectContext(req.Project)
	if len(req.Rest["forgeMergeProbe"]) != 0 && len(project.Repos) == 1 {
		result := contract.Readiness{HostId: e.host, Checks: forgeReadinessChecksContext(ctx, obs.RunOf(ctx).ProjectID, project.Repos[0], e.host)}
		result.Ok = result.HostPasses()
		return result
	}
	data := collectReadiness(ctx, payload, e.host, os.Getenv("FLEET_NATIVE_ACCOUNTS"), e.forbidden(), e.prepareBrowser)
	e.recheckProjectSites(payload, project.AgentSiteAccess)
	if raw, ok := req.Rest[contract.RouteTestPayload]; ok {
		var test contract.RouteTest
		_ = json.Unmarshal(raw, &test)
		data.Checks = append(data.Checks, e.routeChecks(gitReadsFor(project, obs.RunOf(ctx).ProjectID, cmd.ExecutionId()), test.Repair)...)
		data.Ok = data.HostPasses()
	}
	return data
}

func (e *executor) queueReadiness(cmd contract.Command, data contract.Readiness) error {
	if err := e.event(cmd, 0, contract.FleetEventTypeReadiness, data); err != nil {
		return err
	}
	if !data.Ok {
		return e.event(cmd, 1, contract.FleetEventTypeReadinessFailed, contract.ReadinessFailed{Reason: readinessFailure(data)})
	}
	return nil
}

type readinessWork struct {
	id     string
	cancel context.CancelFunc
	done   <-chan contract.Readiness
}

func (e *executor) advanceReadiness() error {
	if e.baseCtx().Err() != nil {
		return nil // Shutdown retains the accepted command and its original deadline.
	}
	if work := e.readinessWork; work != nil {
		select {
		case result := <-work.done:
			e.readinessWork = nil
			if pending := e.readyCommands[work.id]; pending != nil && nowMs() < pending.deadline {
				pending.result = &result
			}
		default:
		}
	}
	var next *pendingReadiness
	var nextID string
	for id, pending := range e.readyCommands {
		if nowMs() >= pending.deadline {
			timeout := contract.Readiness{HostId: e.host, Ok: false, Checks: []contract.ReadinessCheck{
				check("project-readiness", e.host, "readiness-check-deadline"),
			}}
			if err := e.completeReadiness(id, pending, timeout); err != nil {
				return err
			}
		} else if pending.result != nil {
			if err := e.completeReadiness(id, pending, *pending.result); err != nil {
				return err
			}
		} else if next == nil || pending.deadline < next.deadline || pending.deadline == next.deadline && id < nextID {
			nextID, next = id, pending
		}
	}
	if e.readinessWork == nil && next != nil {
		return e.startReadinessWork(nextID, next)
	}
	return nil
}

func (e *executor) startReadinessWork(id string, pending *pendingReadiness) error {
	payload, err := payloadOf[json.RawMessage](pending.command)
	if err != nil {
		return err
	}
	project, err := projectContext(pending.command.Readiness.Payload.Project)
	if err != nil {
		return err
	}
	e.recheckProjectSites(payload, project.AgentSiteAccess)
	if e.heavyJournalPath != "" {
		if err := e.receipt(pending.command, "started", ""); err != nil {
			return err
		}
	}
	deadline := time.UnixMilli(pending.deadline)
	hostCtx := e.baseCtx()
	ctx, cancel := context.WithDeadline(hostCtx, deadline)
	done := make(chan contract.Readiness, 1)
	e.readinessWork = &readinessWork{id: id, cancel: cancel, done: done}
	host, registry, denied := e.host, os.Getenv("FLEET_NATIVE_ACCOUNTS"), e.forbidden()
	health := &e.browserLaunch
	errtrack.Go("readiness.prerequisites", func() {
		defer cancel()
		ctx, span := readinessSpan(ctx, pending.command)
		result := collectReadiness(ctx, payload, host, registry, denied, nil)
		if ctx.Err() == nil && slices.ContainsFunc(result.Checks, requiresBrowserLaunch) {
			var reason string
			if e.heavyJournalPath != "" {
				if err := e.probeReadinessBrowser(ctx, pending.command.ExecutionId(), id); err != nil {
					reason = "browser-runtime-unready"
				}
			} else {
				reason = waitReadinessBrowser(ctx, hostCtx, health, deadline.Add(-browserReadinessWait), e.probeLocalBrowser)
			}
			for i, before := range result.Checks {
				switch {
				case !requiresBrowserLaunch(before):
				case reason == "":
					result.Checks[i].Reason = new(contract.CheckStarted)
				default:
					result.Ok, result.Checks[i] = false, check(before.Check, before.Target, "coding-tool-unready: "+reason)
				}
			}
		}
		endReadinessSpan(ctx, span, result.Ok)
		done <- result
	})
	return nil
}

func waitReadinessBrowser(ctx, hostCtx context.Context, health *localBrowserHealth, acceptedAt time.Time, probe func(context.Context, localBrowserRuntime) error) string {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		runtime := configuredLocalBrowser()
		if ctx.Err() != nil {
			break
		}
		pending, reason := sampleBrowserProof(hostCtx, health, runtime, true, acceptedAt, probe)
		if !pending {
			return reason
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return "browser-check-deadline"
}

func (e *executor) retireReadiness(id string) {
	delete(e.readyCommands, id)
	if work := e.readinessWork; work != nil && work.id == id {
		work.cancel()
	}
}

func (e *executor) stopReadinessWork() {
	if work := e.readinessWork; work != nil {
		work.cancel()
		<-work.done
		e.readinessWork = nil
	}
}

func requiresBrowserLaunch(c contract.ReadinessCheck) bool {
	return c.Check == "tool:browser" && c.Status == contract.CheckStatusOk
}

func (e *executor) completeReadiness(id string, pending *pendingReadiness, result contract.Readiness) error {
	err := e.inTx(func() error {
		return e.settleReadiness(id, pending, &result, okStatus(result.Ok))
	})
	if err == nil {
		e.retireReadiness(id)
	}
	return err
}

// settleReadiness uses the terminal row as the durable single-writer fence.
// Its caller owns the transaction, including any matching stop receipt.
func (e *executor) settleReadiness(id string, pending *pendingReadiness, result *contract.Readiness, status string) error {
	write, err := e.ex.Exec("UPDATE commands SET terminal=1,readiness_deadline_ms=NULL WHERE id=? AND terminal=0 AND readiness_deadline_ms IS NOT NULL", id)
	if err != nil {
		return err
	}
	changed, err := write.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	if result != nil {
		if err := e.queueReadiness(pending.command, *result); err != nil {
			return err
		}
	}
	return e.receipt(pending.command, status, "")
}

func (e *executor) readinessForExecution(execution string) (string, *pendingReadiness) {
	for id, pending := range e.readyCommands {
		if pending.command.Readiness.ExecutionId == execution {
			return id, pending
		}
	}
	return "", nil
}

// This command originates in the accepted readiness job. All of the runtime
// probe's browser children inherit the single reservation's scope.
func (e *executor) probeReadinessBrowser(ctx context.Context, execution, command string) error {
	if execution == "" || command == "" {
		return errors.New("browser readiness execution identity unavailable")
	}
	binding := e.heavyLocalBinding()
	if binding == nil {
		return errors.New("browser readiness admission binding unavailable")
	}
	runtime := configuredLocalBrowser()
	if runtime.node == "" {
		return errors.New("browser runtime unavailable")
	}
	err := scopedLocalBrowserProbe(ctx, runtime, binding, execution, heavyInvocation{ID: command, Generation: 1}, false)
	if err != nil {
		return err
	}
	if ctx.Err() != nil || configuredLocalBrowser() != runtime {
		return errors.New("browser runtime changed during readiness")
	}
	h := &e.browserLaunch
	h.Lock()
	defer h.Unlock()
	if !h.stopped {
		h.cancelSample()
		h.runtime, h.last, h.err = runtime, time.Now(), nil
	}
	return nil
}

func scopedLocalBrowserProbe(ctx context.Context, runtime localBrowserRuntime, binding *heavyLocalBinding, execution string, invocation heavyInvocation, asRun bool) error {
	if runtime.node == "" {
		return errors.New("browser-runtime-unready")
	}
	admission, cancel := context.WithTimeout(ctx, browserReadinessWait)
	defer cancel()
	owner := mcpOwner{execution: execution}
	err := owner.withHeavyLocalGrant(admission, binding, "chrome", invocation, func(reply heavyLocalReply) error {
		return runLocalBrowserProbe(ctx, admission, runtime, reply, asRun, browserReadinessWait)
	})
	if err == nil && configuredLocalBrowser() != runtime {
		return errors.New("browser-runtime-unready")
	}
	return err
}

func runLocalBrowserProbe(ctx, scopedCtx context.Context, runtime localBrowserRuntime, reply heavyLocalReply, asRun bool, wait time.Duration) error {
	if reply.Ticket == nil {
		return probeLocalBrowser(ctx, runtime, asRun)
	}
	cmd := obs.Command(exe(), "scoped-browser-readiness").Cmd
	if asRun {
		cmd.Args = append(cmd.Args, "as-run")
	}
	cmd.Stderr = os.Stderr // Preserve the fixed probe error in the executor log.
	return runBrowserProbeScope(scopedCtx, reply, cmd, func() error {
		return boundedRunContext(scopedCtx, cmd, wait)
	})
}

func runBrowserProbeScope(ctx context.Context, reply heavyLocalReply, cmd *exec.Cmd, run func() error) (err error) {
	if reply.Ticket == nil {
		return run()
	}
	db, err := openHeavyCommandJournal(reply.Journal)
	if err != nil {
		return err
	}
	defer db.Close()
	client := heavyCommandClient{slice: reply.Slice, scopeProperties: reply.ScopeProperties,
		journal: heavyCommandJournal{db: db, path: reply.Journal, enabled: true}}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	setEnv(cmd, "FLEET_HEAVY_BROWSER_SCRATCH", "1")
	if _, err := client.scopeCommand(ctx, *reply.Ticket, cmd); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.stopLocalScope(*reply.Ticket)) }()
	return run()
}

func runScopedBrowserReadiness(args []string) error {
	asRun := len(args) == 1 && args[0] == "as-run"
	if len(args) != 0 && !asRun || !insideHeavyCommand() {
		return errors.New("browser readiness requires an admitted worker scope")
	}
	runtime := configuredLocalBrowser()
	if runtime.node == "" {
		return errors.New("browser-runtime-unready")
	}
	return probeLocalBrowser(context.Background(), runtime, asRun)
}
