package main

import (
	"encoding/json"
	"strings"

	"fleet/coordinator/db"
)

// Replacing a placed start (fleet-people-access.md §6, "Replace an unhanded start"). A run whose start command was
// written but never handed out to its host is still unplaced work: when the subscription it was bound to stops being
// usable (paused, over its limit, sign-in expired, no ready binding), the placement loop takes the run back and places
// it again on the same execution. The old command stays as history, stopped with the cause. A handed-out start keeps its
// receipt lifecycle and is never touched here.
//
// For a refused subscription, reviewer, pipeline, Lab, model-class and explicitly pinned runs keep their
// own placement rules and are left alone: their start rewrote the route they were placed under (bindModelCandidate,
// startCandidate). A changed project takes back every unhanded start but a pipeline run's or a trial's
// (takeBackStaleStart, start_project.go).
var replaceableCauseSuffixes = []string{":paused", ":limit", ":signin-expired", ":not-ready", ":refused"}

func replaceableStart(e *dispatchExecution) bool {
	if e.Dispatch == nil || e.HostID == nil || e.State != "preparing" || isTrue(e.StopRequested) ||
		e.PipelineRunID != nil || e.ExperimentID != nil && *e.ExperimentID != "" ||
		e.Dispatch.Reviewer != "" || e.rest["reviewChoice"] != nil || deref(e.Dispatch.Host) != "" ||
		e.HandoffID != "" { // a handoff moved into the stopped command's payload is not restored
		return false
	}
	p, ok := profileOf(e.AgentConfig)
	return ok && p.ID != codexReviewProfile && p.ModelClass == ""
}

// placementProbe ranks the candidates the run would get if it were placed again now.
func (a *App) placementProbe(q *Request, e *dispatchExecution, k *dispatchContext, probedModels bool) ([]*candidate, error) {
	probe := *e
	spec := *e.Dispatch
	probe.Dispatch, probe.HostID, probe.EffectiveAccount = &spec, nil, nil
	probe.requireProbedModels = probedModels
	if err := loadDispatchHomes(q, &probe); err != nil {
		return nil, err
	}
	cs, err := a.executionCandidates(q, &probe, k)
	if err != nil {
		return nil, err
	}
	e.taskPlacement = probe.taskPlacement
	return cs, refreshPlacementLimits(q, cs, k)
}

// settleStaticUnhandedStart ends a placed start the host never took when every eligible host now refuses the work for
// a static reason, past staticRefusalLimit. It covers pinned and unmanaged-login starts that replaceableStart keeps.
func (a *App) settleStaticUnhandedStart(q *Request, e *dispatchExecution, k *dispatchContext) (bool, error) {
	if e.Dispatch == nil || e.HostID == nil || e.State != "preparing" || isTrue(e.StopRequested) {
		return false, nil
	}
	never, err := startNeverHandedOut(q, e.ID)
	if err != nil || !never {
		return false, err
	}
	// A poll that stopped the start for good (403, 404, 410) while its route still ranks eligible: block it past the
	// limit with the stored refusal, since the fresh candidates below do not see the stopped command.
	if starts, err := executionUnhandedStarts(q, []string{e.ID}); err != nil {
		return false, err
	} else if len(starts) > 0 && starts[0].Status == "stopped" && e.CreatedAt > 0 &&
		nowMs()-e.CreatedAt >= staticRefusalLimit.Milliseconds() &&
		(strings.HasPrefix(deref(starts[0].StopDetail), "refused:") || strings.HasPrefix(deref(starts[0].StopDetail), "handoff failed:")) {
		return a.blockUnhandedStart(q, e, "the host refuses this start: "+deref(starts[0].StopDetail), false)
	}
	cs, err := a.placementProbe(q, e, k, false)
	if err != nil {
		return false, err
	}
	if e.taskPlacement != nil || !staticRefusal(cs) {
		// Mixed static and transient refusals: still name every host's refusal while the run waits.
		// The assigned host's own refusals, whatever other hosts could take the run.
		var own []*candidate
		refused := false
		for _, c := range cs {
			if c.Host == *e.HostID {
				own = append(own, c)
			}
		}
		if len(own) > 0 {
			refused = true
			for _, c := range own {
				refused = refused && c.Skipped != ""
			}
		}
		if refused {
			reason := own[0].Skipped
			reason += hostRefusalDetail(eligibleRoutes(cs), reason)
			if !keepsHandoutBlocker(e) && deref(e.WaitDetail) != reason {
				e.WaitDetail = &reason
				return false, executionPut(q, e)
			}
		} else if e.WaitDetail != nil && !keepsHandoutBlocker(e) {
			// The assigned host takes the work again: an earlier refusal no longer explains the wait.
			e.WaitDetail = nil
			delete(e.rest, "waitDetail")
			return false, executionPut(q, e)
		}
		return false, nil
	}
	if !staticRefusalExpired(cs, e.CreatedAt, nowMs()) {
		// Name the refusals while the run waits, so the stall does not read "Waiting for start hand-out".
		if reason := staticRefusalReason(cs); !keepsHandoutBlocker(e) && deref(e.WaitDetail) != reason {
			e.WaitDetail = &reason
			return false, executionPut(q, e)
		}
		return false, nil
	}
	// The run fails for good, so only what is stored now decides it: a host report can be newer than the pass snapshot.
	if k, err = loadDispatchContext(q, q.ctx()); err != nil {
		return false, err
	}
	if cs, err = a.placementProbe(q, e, k, false); err != nil || e.taskPlacement != nil || !staticRefusalExpired(cs, e.CreatedAt, nowMs()) {
		return false, err
	}
	return a.blockUnhandedStart(q, e, "every eligible host refuses this work: "+staticRefusalReason(cs), true)
}

// keepsHandoutBlocker: the wait detail is a live hand-out blocker (account lock, permission) that a refusal must not replace.
func keepsHandoutBlocker(e *dispatchExecution) bool {
	return deref(e.WaitReason) == handoffStall || deref(e.WaitReason) == "permission"
}

// blockUnhandedStart ends a placed, never handed-out start as blocked with msg; stopCmd also stops its pending command.
func (a *App) blockUnhandedStart(q *Request, e *dispatchExecution, msg string, stopCmd bool) (bool, error) {
	if stopCmd {
		detail := "blocked before hand-out: " + msg
		if _, err := commandStop(q, commandStopFilter{executionID: &e.ID, hostID: e.HostID, kinds: []string{"start"}, detail: &detail}); err != nil {
			return false, err
		}
	}
	e.WaitReason, e.WaitDetail = nil, nil
	delete(e.rest, "waitReason")
	delete(e.rest, "waitDetail")
	e.State, e.StopDetail = "failed", msg
	e.rest["error"] = jsonBytes(map[string]string{"code": "unplaceable", "message": msg})
	if err := recordExecutionProblem(q, e.ID, msg); err != nil {
		return false, err
	}
	if err := executionPut(q, e); err != nil {
		return false, err
	}
	return true, q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: e.ID})
}

// refusedBinding: the cause of the refusal that now applies to the subscription and host the run is placed on, or "".
func (a *App) refusedBinding(q *Request, e *dispatchExecution, k *dispatchContext) (string, error) {
	var bound resolvedAccount
	if json.Unmarshal(e.EffectiveAccount, &bound) != nil || bound.AccountID == "" {
		return "", nil
	}
	cs, err := a.placementProbe(q, e, k, bound.ProbedModels)
	if err != nil {
		return "", err
	}
	if staticRefusal(cs) {
		// Every eligible host refuses the work for a static reason: placing it again cannot help, so the start stays
		// where it is and settleStaticUnhandedStart ends it as blocked after staticRefusalLimit (T-FLT-1141).
		return "", nil
	}
	for _, c := range cs {
		if c.Subscription == nil || c.Subscription.ID != bound.AccountID || c.Host != *e.HostID || c.Skipped == "" {
			continue
		}
		for _, suffix := range replaceableCauseSuffixes {
			if strings.HasPrefix(c.Cause, "subscription:"+bound.AccountID) && strings.HasSuffix(c.Cause, suffix) {
				return c.Skipped, nil
			}
		}
	}
	return "", nil
}

// replaceUnhandedStart takes back a start that was never handed out when its task paused or began to wait, its project changed or subscription
// became unusable. A pause commits the resource release before a normal queued pass can place the same execution again.
// For the existing project and subscription replacements, it reports whether the caller should place it inline.
func (a *App) replaceUnhandedStart(q *Request, id string, k *dispatchContext) (bool, error) {
	e, err := executionGetAs[dispatchExecution](q, id)
	if err != nil {
		return false, err
	}
	// Taking back a paused start can restore session handoff and workspace state.
	// Do not wait for a session writer under DISPATCH.
	if e.SessionID != "" {
		busy, err := trySessionLock(q, e.SessionID)
		if err != nil || busy {
			return false, err
		}
	}
	if err := lockExecutionTask(q, id); err != nil { // the task row first, then the execution row: stop's order
		return false, err
	}
	if err := q.db().DispExecLock(q.ctx(), id); err != nil { // a stop or a hand-out in flight wins the row first
		return false, err
	}
	e, err = executionGetAs[dispatchExecution](q, id)
	if err != nil {
		return false, err
	}
	if e.HostID != nil && e.State == "preparing" && !isTrue(e.StopRequested) && deref(e.PipelineRunID) == "" {
		held, reason := e.PausedBeforeHandoff, "task paused before hand-out"
		if !held {
			// Existing paused tasks can have an old placement without a fence.
			held, err = q.db().TaskStartPauseBlocked(q.ctx(), id)
			if err != nil {
				return false, err
			}
		}
		if !held {
			if _, err := noticeStartWaits(q, id); taskTurnStopped(err) {
				held, reason = true, "task waits before hand-out"
			} else if err != nil {
				return false, err
			}
		}
		if held {
			s, err := dispatchSessionByID(q, e.SessionID)
			if err != nil {
				return false, err
			}
			back, err := takeBackUnhandedPlacement(q, &e, &s, reason)
			if back && err == nil {
				wakeDispatchAfter(q)
			}
			return false, err
		}
	}
	// A start no host has taken goes back to the queue when the project changed (start_project.go, T-FLT-1132).
	if back, err := takeBackStaleStart(q, &e); err != nil || back {
		return back, err
	}
	if settled, err := a.settleStaticUnhandedStart(q, &e, k); err != nil || settled {
		return false, err
	}
	if starts, err := executionUnhandedStarts(q, []string{id}); err != nil || len(starts) == 0 || starts[0].Status != "pending" {
		return false, err // a start the host already refused is only settled above
	}
	if !replaceableStart(&e) {
		return false, nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	var placed resolvedAccount
	_ = json.Unmarshal(e.EffectiveAccount, &placed)
	// A model-class start is kept, except a borrowed one: its refusal returns it to the shares' placement.
	if err != nil || s.ModelBinding != nil && placed.Loan == "" || deref(s.Role) == "reviewer" || s.rest["reviewChoice"] != nil {
		return false, err // placed through a model class or as a reviewer: those routes are kept
	}
	never, err := startNeverHandedOut(q, id)
	if err != nil || !never {
		return false, err
	}
	if err := k.memory.load(q); err != nil {
		return false, err
	}
	reason, err := a.refusedBinding(q, &e, k)
	if err != nil || reason == "" {
		return false, err
	}
	return true, requeueStart(q, &e, placed, reason, "replaced before hand-out: "+reason)
}

// requeueStart stops the unhanded start command and queues the run again on the same execution, with its host and
// subscription cleared. The old command stays as history, stopped with the cause.
func requeueStart(q *Request, e *dispatchExecution, placed resolvedAccount, reason, detail string) error {
	id := e.ID
	if e.Dispatch != nil && !e.Dispatch.VerifyCheckoutOrigin {
		marked, err := unscoped(q, func() (bool, error) {
			return q.db().DispStartVerifiesCheckoutOrigin(q.ctx(), &id)
		})
		if err != nil {
			return err
		}
		e.Dispatch.VerifyCheckoutOrigin = marked
	}
	if _, err := commandStop(q, commandStopFilter{executionID: &id, hostID: e.HostID,
		kinds: []string{"start"}, detail: &detail}); err != nil {
		return err
	}
	if e.rest == nil {
		e.rest = recordRest{}
	}
	if placed.ProbedModels {
		e.rest["loanProbedModels"] = json.RawMessage("true")
	}
	e.HostID, e.EffectiveAccount, e.HandoffPlacedAt = nil, nil, 0
	e.PausedBeforeHandoff = false
	delete(e.rest, "effectiveAccount")
	if err := executionPut(q, e); err != nil {
		return err
	}
	return audit(q, "execution:"+id, "start-replaced", nil, reason, auditExtra{ProjectID: e.projectID(), Reason: detail})
}

// replaceUnhandedStarts runs before the queued pass: every placed, unhanded start whose subscription went away is
// queued again and placed once more on the same execution.
func (a *App) replaceUnhandedStarts(q *Request, ids []string, k *dispatchContext, polling string, st *dispatchStalls) error {
	for _, id := range ids {
		replaced, err := a.replaceUnhandedStart(q, id, k)
		if err != nil {
			return err
		}
		e, err := executionGetAs[dispatchExecution](q, id)
		if err != nil {
			return err
		}
		if replaced || e.HostID == nil || e.State != "preparing" {
			a.balanceEpoch.Add(1) // the run left its slot: what this pass places next reads the host slots again
		}
		if replaced {
			// Slot counts of the pass snapshot still hold this run on its old host.
			if k, err = loadDispatchContext(q, q.ctx()); err != nil {
				return err
			}
			if err := a.dispatchOne(q, id, k, polling, st); err != nil {
				return err
			}
		}
	}
	return nil
}
