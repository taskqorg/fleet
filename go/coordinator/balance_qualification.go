package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

// A model or harness qualification trial (a Lab trial) is its own group in the balance summary, never the
// project queue. A paused subscription is a normal state (the owner pauses one on purpose), so a trial pinned to
// one is not started and shows no fault: its launch is deferred to the resume time (labTrialDeferred).

// pausedPinOf: the subscription ref (an id or a name) when it is paused now: itself or the quota root it shares.
// Nil when it is not paused or unknown. The resume time is the pause's own expiry, nil when it has none.
type pausedPin struct {
	ID    string
	Name  string
	Until *int64
}

func pausedPinOf(q *Request, k *dispatchContext, ref string) (*pausedPin, error) {
	if ref == "" {
		return nil, nil
	}
	i := slices.IndexFunc(k.accounts, func(a dispatchAccountRec) bool {
		return a.ID == ref || strings.EqualFold(deref(a.Name), ref) ||
			slices.ContainsFunc(a.parsedBindings, func(b accountBinding) bool { return deref(b.Binding) == ref }) // dispatch accepts a login binding name too
	})
	if i < 0 {
		return nil, nil
	}
	intake := func(a dispatchAccountRec) string { return firstString(k.accountIntakeOverrides[a.ID], deref(a.Intake)) }
	paused := k.accounts[i]
	if intake(paused) != "paused" {
		root := k.quotaAliases[paused.ID]
		j := slices.IndexFunc(k.accounts, func(a dispatchAccountRec) bool { return root != "" && a.ID == root && intake(a) == "paused" })
		if j < 0 {
			return nil, nil
		}
		paused = k.accounts[j]
	}
	out := &pausedPin{ID: paused.ID, Name: firstString(deref(paused.Name), paused.ID)}
	until, err := accountPauseUntil(q, paused.ID, deref(paused.Intake))
	out.Until = until
	return out, err
}

// accountPauseUntil: the expiry recorded with the account's current intake setting.
func accountPauseUntil(q *Request, id, intake string) (*int64, error) {
	changes, err := q.db().BalanceSettingChanges(q.ctx(), []string{"account:" + id})
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		if c.Field == "intake" {
			return balanceChange(c, intake).Until, nil
		}
	}
	return nil, nil
}

func (p pausedPin) message() string {
	if p.Until == nil {
		return fmt.Sprintf("Subscription %s is paused", p.Name)
	}
	return fmt.Sprintf("Subscription %s is paused, resumes %s", p.Name, time.UnixMilli(*p.Until).UTC().Format("Jan 2, 15:04 UTC"))
}

// summaryWaits: queued runs grouped by their own recorded cause, in the order the causes first appear. A paused
// subscription is named first even when a quota reading of another subscription was recorded too.
type summaryWaits struct {
	rows []contract.BalanceSummaryWait
}

func (w *summaryWaits) add(kind, reason string, until *int64) {
	for i := range w.rows {
		r := &w.rows[i]
		if r.Kind == kind && r.Reason == reason && valueOr(r.Until) == valueOr(until) {
			r.Count++
			return
		}
	}
	w.rows = append(w.rows, contract.BalanceSummaryWait{Kind: kind, Reason: reason, Count: 1, Until: until})
}

func (w *summaryWaits) list() []contract.BalanceSummaryWait {
	if w.rows == nil {
		return []contract.BalanceSummaryWait{}
	}
	return w.rows
}

// labTrialDeferred: when the variant pins a subscription that is paused now, the time to look again (its resume
// time; an hour on when the pause has no end). Nil when the trial may launch. The pin is read before any run is
// committed, so a paused pin never leaves a preparing run holding a host.
func labTrialDeferred(q *Request, k *dispatchContext, v *labVariant) (*time.Time, error) {
	pin, err := asT[struct {
		Account string `json:"account"`
	}](v.Overrides)
	if err != nil || pin.Account == "" {
		return nil, nil
	}
	paused, err := pausedPinOf(q, k, pin.Account)
	if err != nil || paused == nil {
		return nil, err
	}
	at := time.Now().Add(time.Hour) // ponytail: poll hourly for a pause without an end; wake on its change if that matters
	if paused.Until != nil {
		at = time.UnixMilli(*paused.Until)
		if soon := time.Now().Add(time.Minute); at.Before(soon) {
			at = soon // the pause has not been lifted yet: look again shortly, not in a loop
		}
	}
	return &at, nil
}
