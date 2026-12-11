package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	loginCoverageSource = "login-coverage"
	loginCoverageDelay  = 10 * time.Minute
	leaveLoginEmpty     = "Leave empty until reset"
)

type loginCoverageKey struct{ host, harness string }

func (k loginCoverageKey) cause() string {
	return "problem:" + loginCoverageSource + ":" + k.host + ":" + k.harness
}

type loginCoverageTarget struct {
	HostID    string  `json:"hostId"`
	Harness   string  `json:"harness"`
	AccountID string  `json:"accountId"`
	Binding   *string `json:"binding,omitempty"`
	ResetAt   int64   `json:"resetAt"`
}

func (t loginCoverageTarget) signIn() string { return "Sign in on " + t.HostID }

type loginCoverageProblemData struct {
	HostID   string              `json:"hostId"`
	Coverage loginCoverageTarget `json:"coverage"`
}

type loginCoverageDecisionData struct {
	ProblemID string              `json:"problemId"`
	Target    loginCoverageTarget `json:"loginCoverage"`
}

type loginCoverage struct {
	ready    bool
	eligible bool
	target   loginCoverageTarget
}

// loginCoverageSnapshot uses the same account, binding, intake and limit snapshot as placement.
func loginCoverageSnapshot(k *dispatchContext, now int64) map[loginCoverageKey]loginCoverage {
	out := map[loginCoverageKey]loginCoverage{}
	observedHarness := map[loginCoverageKey]bool{}
	for _, a := range k.accounts {
		for _, b := range a.parsedBindings {
			observedHarness[loginCoverageKey{deref(b.HostID), deref(a.Harness)}] = true
		}
	}
	for _, a := range k.accounts {
		harness := deref(a.Harness)
		quota := quotaAccountID(a.ID, k.quotaAliases)
		intake := func(id string, stored *string) string {
			return firstString(k.accountIntakeOverrides[id], deref(stored))
		}
		if intake(a.ID, a.Intake) == "paused" || slices.ContainsFunc(k.accounts, func(s dispatchAccountRec) bool {
			return s.ID == quota && intake(s.ID, s.Intake) == "paused"
		}) {
			continue
		}
		readings := placementReadings(k.readings[quota], k.localReadings[a.ID], a.SwitchPct)
		why, _, _ := placementLimit(a.SwitchPct, readings, now, limitRefreshInterval())
		if why != "" {
			continue
		}
		var reset int64
		for _, r := range readings {
			if r.State == "known" && r.Pct != nil && r.ResetsAt != nil && *r.ResetsAt > float64(now) {
				reset = minPositive(reset, int64(*r.ResetsAt))
			}
		}
		for hostID, host := range k.hosts {
			if deref(host.Intake) == "paused" || host.Harnesses[harness].Allowed != nil && !*host.Harnesses[harness].Allowed ||
				deref(host.ProjectID) != "" && deref(a.ProjectID) != "" && !sameText(host.ProjectID, a.ProjectID) ||
				deref(host.Holder) != "" && !sameText(host.Holder, a.Holder) {
				continue
			}
			key := loginCoverageKey{hostID, harness}
			binding := bindingOn(&a, hostID)
			v := out[key]
			v.ready = v.ready || deref(binding.Readiness) == "ready" && binding.AuthFailedAt == 0
			observed := observedHarness[key] || slices.Contains(k.reviewHarnesses[hostID], harness)
			if observed && reset > 0 && len(loginArgv[harness]) != 0 {
				v.eligible = true
				next := loginCoverageTarget{HostID: hostID, Harness: harness, AccountID: a.ID, Binding: binding.Binding, ResetAt: reset}
				if v.target.AccountID == "" || v.target.Binding == nil && next.Binding != nil {
					v.target = next
				}
			}
			out[key] = v
		}
	}
	return out
}

func balanceLoginWarning(k *dispatchContext, apply func(*dispatchContext), now int64) *string {
	trial := *k
	trial.accountIntakeOverrides = maps.Clone(k.accountIntakeOverrides)
	apply(&trial)
	before, after := loginCoverageSnapshot(k, now), loginCoverageSnapshot(&trial, now)
	var warnings []string
	for key, v := range before {
		if v.ready && !after[key].ready {
			harness := key.harness
			if harness == "codex" {
				harness = "Codex"
			}
			warnings = append(warnings, fmt.Sprintf("%s loses its only %s login", key.host, harness))
		}
	}
	slices.Sort(warnings)
	return strPtr(strings.Join(warnings, ", "))
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		// ponytail: a restart resets the ten-minute observation for unopened Problems.
		first := map[loginCoverageKey]int64{}
		every(ctx, loginCoverageSource, time.Minute, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, []string{"problems:" + loginCoverageSource}, func(q *Request) error {
				k, err := loadDispatchContext(q, ctx)
				if err != nil {
					return err
				}
				next := maps.Clone(first)
				if err := loginCoveragePass(q, k, next, nowMs()); err != nil {
					return err
				}
				afterCommit(q, func() { first = next })
				return nil
			})
		})
	})
}

func loginCoveragePass(q *Request, k *dispatchContext, first map[loginCoverageKey]int64, now int64) error {
	current := loginCoverageSnapshot(k, now)
	var findings []Problem
	for key, v := range current {
		host := k.hosts[key.host]
		if !k.hostOnline(q.app, key.host, now) || !v.eligible || v.ready {
			delete(first, key)
			continue
		}
		if first[key] == 0 {
			first[key] = now
		}
		if now-first[key] < loginCoverageDelay.Milliseconds() {
			continue
		}
		findings = append(findings, Problem{
			Cause: key.cause(), Rule: "B13", ProjectID: deref(host.ProjectID), RefreshData: true,
			Text: fmt.Sprintf("%s has no usable %s login. Escalate to the operator for sign-in or leave empty until reset.", key.host, key.harness),
			Data: loginCoverageProblemData{HostID: key.host, Coverage: v.target},
		})
	}
	for key := range first {
		if _, ok := current[key]; !ok {
			delete(first, key)
		}
	}
	return problemsSyncExcept(q, loginCoverageSource, findings, func(cause string) (*Problem, bool) {
		// Existing Problems also survive a restart while coverage is still missing.
		for key, v := range current {
			if key.cause() == cause {
				return nil, !k.hostOnline(q.app, key.host, now) || v.eligible && !v.ready
			}
		}
		host, _, _ := strings.Cut(strings.TrimPrefix(cause, "problem:"+loginCoverageSource+":"), ":")
		_, exists := k.hosts[host]
		return nil, exists && !k.hostOnline(q.app, host, now)
	})
}

func askLoginCoverage(q *Request, p db.Problem, session string) (contract.ProblemEscalateReply, error) {
	d, ok := jsonAs[loginCoverageProblemData](p.Data)
	t := d.Coverage
	if !ok || t.ResetAt <= nowMs() {
		return contract.ProblemEscalateReply{}, fail(409, "Login coverage evidence expired. Wait for the next check.")
	}
	by := actor(q, "fleet")
	return askProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", AskedBy: &by, ProjectID: deref(p.ProjectID), SessionID: optStr(session), DirectToOwner: true,
		Text:    fmt.Sprintf("%s has no usable %s login. Sign in to restore coverage, or leave the host empty until the next subscription reset.", t.HostID, t.Harness),
		Options: jsonBytes([]string{t.signIn(), leaveLoginEmpty}),
		Data:    jsonBytes(loginCoverageDecisionData{ProblemID: p.ID, Target: t}),
	}, ownerEmail(q))
}

func answerLoginCoverage(q *Request, questionID, answer string, data rawObject) (bool, error) {
	t, ok := jsonAs[loginCoverageTarget](data["loginCoverage"])
	if !ok || t.HostID == "" {
		return false, nil
	}
	p, err := q.db().ProblemLock(q.ctx(), data.text("problemId"))
	if err != nil {
		return true, err
	}
	if p.State != "open" || deref(p.QuestionID) != questionID {
		return true, fail(409, "Login coverage decision is no longer current")
	}
	k, err := loadDispatchContext(q, q.ctx())
	if err != nil {
		return true, err
	}
	now := nowMs()
	current := loginCoverageSnapshot(k, now)[loginCoverageKey{t.HostID, t.Harness}]
	if !k.hostOnline(q.app, t.HostID, now) || current.ready || !current.eligible || current.target.AccountID != t.AccountID {
		return true, fail(409, "Host login coverage changed. Recheck the Problem before acting.")
	}
	t.Binding = current.target.Binding
	var phase, note string
	var until *time.Time
	switch answer {
	case leaveLoginEmpty:
		if t.ResetAt <= now || t.ResetAt != current.target.ResetAt {
			return true, fail(409, "The subscription already reset. Recheck login coverage.")
		}
		phase, note, until = "snoozed", answer, new(time.UnixMilli(t.ResetAt))
	case t.signIn():
		a, err := accountGet(q, t.AccountID)
		if err != nil {
			return true, err
		}
		if !canSignIn(q, a) {
			return true, fail(403, "Only the holder or the owner starts a login")
		}
		if t.Binding == nil {
			t.Binding, err = coverageDiscoveredBinding(q, a, t.HostID)
			if err != nil {
				return true, err
			}
		}
		// An unbound subscription first discovers the host's protected choices. Sign-in
		// requires an explicit binding under the normal Access operation.
		note = "Protected binding discovery queued. Continue sign-in from System › Access."
		if t.Binding == nil {
			if _, err := accountInspect(q, t.AccountID, t.HostID, nil); err != nil {
				return true, err
			}
		} else {
			if _, err := accessOnboardLoginWithTrigger(q, &contract.AccessOnboardRequest{
				AccountId: &t.AccountID, HostId: &t.HostID, Binding: t.Binding, Start: ptr(true),
			}, loginCoverageSource); err != nil {
				return true, err
			}
			note = "Sign-in started. Open System › Access to finish."
		}
		phase = "working"
	default:
		return true, fail(400, "Choose a login coverage option")
	}
	return true, q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{
		ID: p.ID, Phase: &phase, Note: &note, SnoozedUntil: tsOf(until), ClearQuestion: true,
	})
}

// coverageDiscoveredBinding identifies a free protected slot from the host
// catalogue. When several are free, an exact subscription name is unambiguous.
func coverageDiscoveredBinding(q *Request, a accountRec, host string) (*string, error) {
	rows, err := q.db().AccountCatalogues(q.ctx(), db.AccountCataloguesParams{HostID: &host, Harness: &a.Harness})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	var catalogue accountCataloguePayload
	if err := lenientDecode(rows[0].Payload, &catalogue); err != nil {
		return nil, err
	}
	accounts, err := accountRecs(q)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for _, other := range accounts {
		if other.ID != a.ID {
			for _, b := range other.bindings() {
				if deref(b.HostID) == host {
					taken[deref(b.Binding)] = true
				}
			}
		}
	}
	var available []string
	for _, raw := range catalogue.Bindings {
		b, ok := jsonAs[catalogueBinding](raw)
		name := deref(b.Name)
		if !ok || name == "" || taken[name] {
			continue
		}
		if name == a.Name {
			return b.Name, nil
		}
		available = append(available, name)
	}
	if len(available) == 1 {
		return &available[0], nil
	}
	return nil, nil
}
