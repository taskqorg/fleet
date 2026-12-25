package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

const browserReadinessWait = 2*probeWait + 5*time.Second

// readinessReportMargin: what a job keeps of its deadline to hand in its result.
const readinessReportMargin = 5 * time.Second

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
	return err == nil && !(len(req.Rest["forgeMergeProbe"]) != 0 && len(project.Repos) == 1) && project.AgentSiteAccess != nil &&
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

func (e *executor) readinessChecks(payload any) contract.Readiness {
	req, _ := contractOf[contract.ProjectPayload](payload)
	project, _ := projectContext(req.Project)
	if len(req.Rest["forgeMergeProbe"]) != 0 && len(project.Repos) == 1 {
		result := contract.Readiness{HostId: e.host, Checks: forgeReadinessChecks(project.Repos[0], e.host)}
		result.Ok = result.HostPasses()
		return result
	}
	data := e.readiness(payload, os.Getenv("FLEET_NATIVE_ACCOUNTS"), e.forbidden())
	e.recheckProjectSites(payload, project.AgentSiteAccess)
	if raw, ok := req.Rest[contract.RouteTestPayload]; ok {
		var test contract.RouteTest
		_ = json.Unmarshal(raw, &test)
		data.Checks = append(data.Checks, e.routeChecks(project, test.Repair)...)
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
	deadline := time.UnixMilli(pending.deadline)
	hostCtx := e.baseCtx()
	// The job makes the project's site sign-ins itself, so its end is their end: they are given up shortly before the
	// job's deadline, which is browserReadinessWait after acceptance. needsBrowserReadiness: web targets.
	sitesCtx, stopSites := context.WithDeadline(hostCtx, deadline.Add(-readinessReportMargin))
	targets, projectID := project.AgentSiteAccess.Targets, browserProject(payload)
	if sitesCtx.Err() != nil {
		targets = nil // no time left: no site is asked, so none is reported unanswered
	}
	// All sites are asked at once: a slow one does not use up the others' time.
	replied := make(chan string, len(targets))
	var asking sync.WaitGroup
	for _, target := range targets {
		asking.Add(1)
		errtrack.Go("readiness.site", func() {
			defer asking.Done()
			if e.probeSiteTarget(sitesCtx, contract.BrowserTargetRef{ProjectId: projectID, TargetId: target.Id}) {
				replied <- target.Id
			}
		})
	}
	errtrack.Go("readiness.sites", func() {
		asking.Wait()
		stopSites()
	})
	ctx, cancel := context.WithDeadline(hostCtx, deadline)
	done := make(chan contract.Readiness, 1)
	e.readinessWork = &readinessWork{id: id, cancel: cancel, done: done}
	host, registry, denied := e.host, os.Getenv("FLEET_NATIVE_ACCOUNTS"), e.forbidden()
	health := &e.browserLaunch
	errtrack.Go("readiness.prerequisites", func() {
		defer cancel()
		result := collectReadiness(ctx, payload, host, registry, denied, nil)
		if ctx.Err() == nil && slices.ContainsFunc(result.Checks, requiresBrowserLaunch) {
			// One start answers every project of the host for sharedAnswerTTL.
			reason := waitReadinessBrowser(ctx, hostCtx, health, deadline.Add(-browserReadinessWait-sharedAnswerTTL))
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
		// A sign-in that ignores its deadline does not cost the job its other results.
		<-sitesCtx.Done() // every site answered, or their time is over
		// A sign-in that got no reply in time is part of the result: the answer is "no answer", not an older one.
		answered := map[string]bool{}
		for len(replied) > 0 {
			answered[<-replied] = true
		}
		for _, target := range targets {
			if !answered[target.Id] {
				result.UnansweredSites = append(result.UnansweredSites, target.Id)
			}
		}
		done <- result
	})
	return nil
}

func waitReadinessBrowser(ctx, hostCtx context.Context, health *localBrowserHealth, acceptedAt time.Time) string {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		runtime := configuredLocalBrowser()
		if ctx.Err() != nil {
			break
		}
		pending, reason := sampleBrowserProof(hostCtx, health, runtime, true, acceptedAt)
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
