package main

import (
	"encoding/json"
	"errors"
	"maps"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

type preparedSelection struct {
	Harness     string          `json:"harness"`
	Reviewer    string          `json:"reviewer,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	AgentConfig json.RawMessage `json:"agentConfig,omitempty"`
	Model       string          `json:"model,omitempty"`
	Effort      json.RawMessage `json:"effort,omitempty"`
	Definitions json.RawMessage `json:"definitions,omitempty"`
	ProfileSHA  json.RawMessage `json:"profileSha256,omitempty"`
}

// A linked login can be paused on its own routing record, its quota root, or both.
func (k *dispatchContext) subscriptionPauseExpiry(q *Request, id string) (int64, error) {
	var at int64
	root := k.quotaAliases[id]
	for _, account := range k.accounts {
		if (account.ID != id && account.ID != root) || deref(account.Intake) != "paused" {
			continue
		}
		change, err := balanceLatestChange(q, "account:"+account.ID, "intake")
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		expiry, _ := jsonAs[balanceExpiry](change.Payload)
		if !sameJSON(change.Value, jsonBytes("paused")) || sameJSON(expiry.Fallback, change.Value) || expiry.Until == nil {
			return 0, nil
		}
		at = max(at, *expiry.Until)
	}
	return at, nil
}

func preparedManagedStart(e *dispatchExecution) bool {
	return e.Dispatch != nil && e.HostID != nil && e.State == "preparing" &&
		!isTrue(e.StopRequested) && effectiveAccountID(e.EffectiveAccount) != ""
}

// preparedSubscriptionBlock checks the selected login and quota directly. Host capacity must not veto this
// check: the prepared run itself accounts for a slot on that host.
func preparedSubscriptionBlock(e *dispatchExecution, k *dispatchContext) *candidate {
	b := agentView[resolvedAccount](e.EffectiveAccount)
	c := &candidate{Host: deref(e.HostID), Harness: e.Dispatch.Harness, Model: e.Model, Warnings: []string{}}
	if c.Harness == "" {
		c.Harness = harnessOfProfile(e.AgentConfig)
	}
	account := func(id string) *dispatchAccountRec {
		for i := range k.accounts {
			if k.accounts[i].ID == id {
				return &k.accounts[i]
			}
		}
		return nil
	}
	s := account(b.AccountID)
	c.Subscription = subOf(s)
	root := account(k.quotaAliases[b.AccountID])
	name := b.AccountName
	if s != nil {
		name = firstString(deref(s.Name), name)
	}
	cause := "subscription:" + b.AccountID + ":"
	switch {
	case s == nil:
		skipCandidate(c, RefusalSubscriptionNotReady, cause+"not-ready", "Selected subscription is unavailable")
	case deref(s.Intake) == "paused" || root != nil && deref(root.Intake) == "paused":
		skipCandidate(c, RefusalSubscriptionPaused, cause+"paused", "Subscription "+name+" is Paused")
	default:
		login := bindingOn(s, c.Host)
		switch {
		case login.AuthFailedAt > 0 || bindingSignInExpired(login, nowMs()):
			skipCandidate(c, RefusalReadinessSignInExpired, cause+"signin-expired", "Provider sign-in for "+name+" is unavailable")
		case deref(login.Readiness) != "ready" || b.Binding != nil && !sameText(login.Binding, b.Binding):
			skipCandidate(c, RefusalSubscriptionNotReady, cause+"not-ready", "Selected account has no observed ready binding on this host")
		default:
			return preparedQuotaBlock(e, k, s, c)
		}
	}
	return c
}

func preparedQuotaBlock(e *dispatchExecution, k *dispatchContext, s *dispatchAccountRec, c *candidate) *candidate {
	profile, _ := profileOf(e.AgentConfig)
	review := e.PreparedSelection != nil && e.PreparedSelection.Reviewer != ""
	_, over, reading, _, reset := k.subscriptionPlacementQuota(s, c.Host, c.Harness, c.Model, review, profile.HarnessCandidate, nowMs(), limitRefreshInterval())
	if over == "" {
		return nil
	}
	c.limitReading, c.quotaResetAt = reading, reset
	skipCandidate(c, RefusalSubscriptionLimit, "subscription:"+s.ID+":limit", over)
	return c
}

// Hand-out can race the next dispatch pass. Read only the selected account's quota group on the poll transaction.
func preparedHandoutQuota(q *Request, e *dispatchExecution, row db.ManagedAccount, account accountRec) error {
	if e.Dispatch == nil {
		return nil
	}
	id, host := account.ID, deref(e.HostID)
	sw, hasSwitch := jsonAs[float64](account.SwitchPct)
	s := dispatchAccountRec{ID: id, Intake: &account.Intake}
	if hasSwitch {
		s.SwitchPct = &sw
	}
	k := dispatchContext{accounts: []dispatchAccountRec{s}}
	var links quotaLinks
	ids := []string{id}
	if account.Harness == "codex" {
		linked := row.QuotaAccountID != nil
		if !linked {
			var err error
			linked, err = q.db().AccountQuotaHasAliases(q.ctx(), id)
			if err != nil {
				return err
			}
		}
		if linked {
			var err error
			links, err = activeQuotaLinks(q)
			if err != nil {
				return err
			}
			root := quotaAccountID(id, links.aliases)
			members := maps.Clone(links.members)
			maps.DeleteFunc(members, func(member, _ string) bool {
				return quotaAccountID(member, links.aliases) != root
			})
			links.members = members
			if root != id {
				parent, err := accountForStartHandout(q, root)
				if errors.Is(err, pgx.ErrNoRows) {
					return handoutSubscriptionWait("The linked subscription is unavailable.")
				}
				if err != nil {
					return err
				}
				a, err := accountRecOf(parent)
				if err != nil {
					return err
				}
				if a.Intake == "paused" {
					return handoutSubscriptionWait("The linked subscription is paused.")
				}
				pct, ok := jsonAs[float64](a.SwitchPct)
				rootAccount := dispatchAccountRec{ID: root}
				if ok {
					rootAccount.SwitchPct = &pct
				}
				k.accounts = append(k.accounts, rootAccount)
				ids = append(ids, root)
			}
		}
	} else if account.Harness == "claude" && modelKey(e.Model) == "best" {
		observed, err := q.db().HostObservationOf(q.ctx(), host)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var v struct{ HarnessVersions []contract.HarnessVersion }
		if err := lenientDecode(observed.Payload, &v); err != nil {
			return err
		}
		k.hosts = map[string]dispatchHost{host: {ClaudeBestUsesOpus: observedClaudeBestUsesOpus(v.HarnessVersions)}}
	}
	k.quotaAliases = links.aliases
	var err error
	k.readings, k.localReadings, err = latestReadingsWithTrace(withTx(q), q.app, links, nil, ids...)
	if err != nil {
		return err
	}
	c := &candidate{Host: host, Harness: account.Harness, Model: e.Model}
	if blocked := preparedQuotaBlock(e, &k, &s, c); blocked != nil {
		return handoutSubscriptionWait(blocked.Skipped)
	}
	return nil
}

func (a *App) reconsiderPreparedStart(q *Request, e *dispatchExecution, k *dispatchContext) error {
	block := preparedSubscriptionBlock(e, k)
	if block == nil {
		return nil
	}
	// First delivery and stop both take this row lock. Re-read the execution and command after acquiring it.
	if err := lockExecutionTask(q, e.ID); err != nil {
		return err
	}
	if err := q.db().DispExecLock(q.ctx(), e.ID); err != nil {
		return err
	}
	run, err := executionGetAs[dispatchExecution](q, e.ID)
	if err != nil || !preparedManagedStart(&run) || !sameText(run.HostID, e.HostID) ||
		effectiveAccountID(run.EffectiveAccount) != effectiveAccountID(e.EffectiveAccount) {
		return err
	}
	never, err := startNeverHandedOut(q, run.ID)
	if err != nil || !never {
		return err
	}
	starts, err := executionCommands(q, run.ID, ptr("start"), ptr("pending"))
	if err != nil || len(starts) != 1 {
		return err
	}
	start := starts[0]
	if run.PipelineRunID != nil {
		pipeline, err := getRun(q, *run.PipelineRunID)
		if err != nil || pipeline == nil || pipeline.State != "running" {
			return err
		}
		index := pipelineStepIndex(pipeline, deref(run.PipelineStepID))
		if index < 0 {
			return nil
		}
		entry := pipeline.entry(index)
		if dispatchPhase(entry) != contract.PipelineDispatchPhasePrepared || deref(entry.Dispatch.CommandId) != start.ID {
			return nil
		}
		entry.Dispatch = &contract.PipelineDispatch{Phase: contract.PipelineDispatchPhaseReserved}
		if err := pipeline.put(q); err != nil {
			return err
		}
	}
	if err := stopPipelineCommand(q, start, replacedStartDetail+block.Skipped); err != nil {
		return err
	}
	if err := restorePreparedSelection(q, &run); err != nil {
		return err
	}
	run.ReplacedPlacement = &placementMove{Host: start.HostID, Account: strPtr(effectiveAccountID(run.EffectiveAccount)),
		Cause: block.Cause, Reason: block.Skipped}
	run.HostID, run.EffectiveAccount, run.WorkspaceSnapshot = nil, nil, nil
	run.HandoffPlacedAt, run.HandoffID, run.ContinuationKey, run.ForkOfNativeSessionID = 0, "", "", ""
	run.ConnectionsRefused = nil
	delete(run.rest, "accountId")
	kind := waitKindOf(block.Cause)
	run.WaitReason, run.WaitDetail = &kind, &block.Skipped
	run.QuotaWait = observedDispatchQuotaWait([]*candidate{block}, block.Skipped, nowMs())
	code, _ := ClassifyCauseString(block.Cause)
	run.PlacementWait = &placementWait{Code: code, Detail: block.Skipped}
	if err := executionPut(q, &run); err != nil {
		return err
	}
	if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: run.ID, WaitReason: &kind}); err != nil {
		return err
	}
	if err := recordDecision(q, &run, start.HostID, []*candidate{block}, nil); err != nil {
		return err
	}
	wakeDispatchAfter(q)
	return nil
}

func restorePreparedSelection(q *Request, e *dispatchExecution) error {
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	if prior := e.PreparedSelection; prior != nil {
		e.Dispatch.selectHarness(prior.Harness)
		e.Dispatch.Reviewer, e.Dispatch.Payload = prior.Reviewer, prior.Payload
		e.AgentConfig, e.Model, e.Effort = prior.AgentConfig, prior.Model, prior.Effort
		e.rest["definitions"], e.rest["profileSha256"] = prior.Definitions, prior.ProfileSHA
		s.AgentConfig, s.ModelBinding, s.ReviewPending = prior.AgentConfig, nil, prior.Reviewer != ""
	} else if err := restoreLegacySelection(q, e, &s); err != nil {
		return err
	}
	if e.HandoffID != "" {
		h, err := handoffGet(q, e.HandoffID)
		if err != nil {
			return err
		}
		if h.State == "sent" && h.ExecutionID == e.ID {
			h.State, h.ExecutionID = "pending", ""
			if err := handoffPut(q, &h); err != nil {
				return err
			}
			if s.PendingHandoffID == "" {
				s.PendingHandoffID = h.ID
			}
		}
	}
	e.PreparedSelection = nil
	return sessionPut(q, &s)
}

// Older prepared starts retain the source selection on their session.
func restoreLegacySelection(q *Request, e *dispatchExecution, s *agentSession) error {
	if s.ModelBinding == nil && s.ReviewChoice == "" {
		return nil
	}
	started, err := q.db().DispPriorSessionHandout(q.ctx(), db.DispPriorSessionHandoutParams{SessionID: ptr(s.ID), ID: e.ID})
	if err != nil || started {
		return err
	}
	if s.ReviewChoice != "" {
		e.Dispatch.Reviewer, s.ReviewPending = s.ReviewChoice, true
		return nil
	}
	ref := s.ModelBinding.Profile
	rows, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: string(ref.Kind), id: ref.Id, revision: ref.Revision})
	if err != nil || len(rows) == 0 || rows[0].ContentSha != ref.ContentSha {
		return err
	}
	profile, valid := profileOf(rows[0].Content)
	if !valid || profile.ModelClass != s.ModelBinding.Class.Id {
		return nil
	}
	e.AgentConfig, e.Model, e.Effort = rows[0].Content, profile.Model, profile.Effort
	e.Dispatch.selectHarness(harnessOfProfile(e.AgentConfig))
	e.rest["profileSha256"] = jsonBytes(frameHash(jsonValue(e.AgentConfig)))
	s.AgentConfig, s.ModelBinding = e.AgentConfig, nil
	return nil
}
