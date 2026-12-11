package main

import (
	"context"
	"maps"
	"slices"

	"fleet/contract"
)

// Preview evaluates visible queued runs against one dispatch snapshot without
// claiming slots, sending probes or persisting the hypothetical setting.
func balancePreview(q *Request, visible *dispatchContext, apply func(*dispatchContext)) ([]contract.BalancePreview, error) {
	projectScope := scopeOf(q.person)
	out := []contract.BalancePreview{}
	ids, err := q.db().BalanceQueuedIDs(q.ctx(), nil)
	if err != nil || len(ids) == 0 {
		return out, err
	}
	evaluate := func() ([]contract.BalancePreview, error) {
		k := visible
		if projectScope != nil {
			var err error
			k, err = loadDispatchContext(q, context.Background())
			if err != nil {
				return nil, err
			}
		}
		if _, err := k.directorSettings(q, installationBalanceKey); err != nil {
			return nil, err
		}
		trial := *k
		trial.settings = maps.Clone(k.settings)
		trial.accounts = slices.Clone(k.accounts)
		trial.accountPreferences = maps.Clone(k.accountPreferences)
		trial.hosts = maps.Clone(k.hosts)
		trial.projectPlacement = maps.Clone(k.projectPlacement)
		// A person preference changes only a single director. Have both
		// candidate passes use their complete settings, including dispatch order.
		for _, id := range ids {
			run, err := executionGetAs[dispatchExecution](q, id)
			if err != nil {
				return nil, err
			}
			if !claimable(&run) {
				continue
			}
			ok, err := balanceQueueAuthority(q, &run)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			email := deref(run.DirectedBy)
			ps, err := k.directorSettings(q, email)
			if err != nil {
				return nil, err
			}
			trial.settings[email] = ps
			apply(&trial)
			if err := loadDispatchHomes(q, &run); err != nil {
				return nil, err
			}
			before, err := q.app.executionCandidates(q, &run, k)
			if err != nil {
				return nil, err
			}
			after, err := q.app.executionCandidates(q, &run, &trial)
			if err != nil {
				return nil, err
			}
			if preview, changed := balancePlacementPreview(id, before, after, visible, projectScope != nil); changed {
				out = append(out, preview)
			}
		}
		return out, nil
	}
	if projectScope != nil {
		return unscoped(q, evaluate)
	}
	return evaluate()
}

func balancePlacementPreview(id string, before, after []*candidate, visible *dispatchContext, scoped bool) (contract.BalancePreview, bool) {
	old, oldWait, _ := dispatchChoice(before)
	next, wait, _ := dispatchChoice(after)
	route := func(c *candidate) *contract.BalanceRoute {
		if c == nil {
			return nil
		}
		host, account := strPtr(c.Host), strPtr(balanceCandidateAccount(c))
		if _, ok := visible.hosts[c.Host]; !ok {
			host = nil
		}
		if account != nil && !slices.ContainsFunc(visible.accounts, func(a dispatchAccountRec) bool { return a.ID == *account }) {
			account = nil
		}
		return &contract.BalanceRoute{HostId: host, SubscriptionId: account, Harness: strPtr(c.Harness), Model: strPtr(c.Model), Effort: c.Effort}
	}

	out := contract.BalancePreview{ExecutionId: id, Before: route(old), After: route(next)}
	if next == nil {
		out.Reason = ptr("No eligible route")
		if wait != nil && !scoped {
			if v := route(wait); wait.Skipped != "" && v.HostId != nil && (wait.Subscription == nil || v.SubscriptionId != nil) {
				out.Reason = strPtr(wait.Skipped)
			}
		}
	}
	return out, !sameJSON(jsonBytes(out.Before), jsonBytes(out.After)) ||
		old == nil && next == nil && balanceWaitCause(oldWait) != balanceWaitCause(wait)
}

func balanceWaitCause(c *candidate) string {
	if c == nil {
		return ""
	}
	return c.Cause
}
