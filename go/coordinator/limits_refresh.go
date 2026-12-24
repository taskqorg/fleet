package main

// subscription_limits_refresh (docs/designs/fleet-people-access.md section 8 "Read without a run").

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("subscription_limits_refresh", subscriptionLimitsRefresh)
	hostRoute(contract.RouteAccountsAntigravityQuota, hostAntigravityQuota)
}

const defaultLimitRefreshMs = 300_000

func limitRefreshInterval() time.Duration {
	d := envMs("FLEET_LIMIT_REFRESH_INTERVAL_MS", defaultLimitRefreshMs)
	if d <= 0 {
		return defaultLimitRefreshMs * time.Millisecond
	}
	return d
}

type quotaProbeBinding struct {
	accountID string
	accountBinding
}

func refreshPlacementLimits(q *Request, candidates []*candidate, k *dispatchContext) error {
	persistedSeen, aliases := k.persistedSeen, k.quotaAliases
	type request struct {
		harness  string
		since    time.Time
		bindings []quotaProbeBinding
		hosts    []string
		accounts []string
		unknown  []*candidate
	}
	byAccount := map[string]request{}
	var ordered []string
	now := float64(nowMs())
	for _, c := range candidates {
		s := c.limitAccount
		if s == nil || now-q.app.placementHostSeen(persistedSeen, c.Host) >= onlineMs {
			continue
		}
		switch harness := accountHarness(*s); harness {
		case "codex", "claude", "antigravity":
			group := quotaAccountID(s.ID, aliases)
			r, ok := byAccount[group]
			if !ok {
				r = request{harness: harness, since: c.probeSince}
				ordered = append(ordered, group)
			}
			r.bindings = append(r.bindings, quotaProbeBinding{s.ID, bindingOn(s, c.Host)})
			if !slices.Contains(r.accounts, s.ID) {
				r.accounts = append(r.accounts, s.ID)
			}
			if c.probeSince.After(r.since) {
				r.since = c.probeSince
			}
			r.hosts = append(r.hosts, c.Host)
			if c.quotaUnknown {
				r.unknown = append(r.unknown, c)
			}
			byAccount[group] = r
		}
	}
	for _, id := range ordered {
		r := byAccount[id]
		if _, _, err := requestLimitProbe(q, id, r.harness, r.bindings, persistedSeen, r.accounts, r.hosts, r.since); err != nil {
			return err
		}
		if len(r.unknown) == 0 {
			continue
		}
		if err := k.noteOutstandingProbes(q); err != nil {
			return err
		}
		failed, err := q.db().AccountLimitProbeFailed(q.ctx(), r.accounts)
		if err != nil {
			return err
		}
		// Only a probe on a host of these routes can answer them.
		asked := slices.ContainsFunc(r.accounts, func(account string) bool {
			return slices.ContainsFunc(r.hosts, func(host string) bool { return k.probes[[2]string{account, host}] })
		})
		for _, c := range r.unknown {
			c.readingOnItsWay = asked && !failed
		}
	}
	return nil
}

// noteOutstandingProbes adds the probes outstanding now to those seen since k's readings were read. A probe that
// has completed since then is not in those readings, so its answer is still to come for this context.
func (k *dispatchContext) noteOutstandingProbes(q *Request) error {
	rows, err := q.db().AccountLimitProbesOutstanding(q.ctx())
	if err != nil {
		return err
	}
	if k.probes == nil {
		k.probes = map[[2]string]bool{}
	}
	for _, r := range rows {
		k.probes[[2]string{r.AccountID, r.HostID}] = true
	}
	return nil
}

// subscriptionLimitsRefresh (section 8 "Read without a run"): an account-inspect command in mode limits to one host
// with a ready binding of each subscription; the host's vendor CLI answers with a probe limit_reading on that
// execution. The holder or the owner may ask.
func subscriptionLimitsRefresh(q *Request, req *contract.SubscriptionLimitsRefreshRequest) (contract.SubscriptionLimitsRefreshReply, error) {
	reply := contract.SubscriptionLimitsRefreshReply{Sent: []contract.LimitRefreshSent{}, Skipped: []contract.LimitRefreshSkipped{}}
	if req.HostId != nil && req.SubscriptionId == nil {
		return reply, fail(400, "A host-targeted probe requires a subscription")
	}
	accounts, err := accountsAll(q)
	if err != nil {
		return reply, err
	}
	mine := func(a account) bool {
		return q.person == nil || fullAccess(q.person) || a.Holder != nil && q.person.Email == *a.Holder
	}
	var targets []account
	for _, a := range accounts {
		if req.SubscriptionId != nil && a.ID != *req.SubscriptionId {
			continue
		}
		if !mine(a) {
			continue // another person's subscription is not found, the same as an unknown id
		}
		targets = append(targets, a)
	}
	if req.SubscriptionId != nil && len(targets) == 0 {
		return reply, fail(404, "Unknown subscription")
	}
	// Serialize probe admission with dispatch, which uses the same command lookup.
	if err := acquireTxLock(q, DISPATCH); err != nil {
		return reply, err
	}
	obs, err := q.db().AccountHostSeen(q.ctx())
	if err != nil {
		return reply, err
	}
	persistedSeen := map[string]float64{}
	for _, o := range obs {
		var at float64
		if o.LastSeenAt != nil {
			at = math.Round(float64(o.LastSeenAt.UnixMicro()) / 1000)
		}
		persistedSeen[o.ID] = at
	}
	for _, a := range targets {
		var hosts []string
		var bindings []quotaProbeBinding
		if req.HostId != nil {
			hosts = []string{*req.HostId}
		}
		for _, b := range a.Bindings {
			if req.HostId == nil || deref(b.HostID) == *req.HostId {
				bindings = append(bindings, quotaProbeBinding{a.ID, b})
			}
		}
		sent, reason, err := requestLimitProbe(q, a.ID, deref(a.Harness), bindings, persistedSeen, []string{a.ID}, hosts, time.Time{})
		if err != nil {
			return reply, err
		}
		if reason != "" {
			reply.Skipped = append(reply.Skipped, contract.LimitRefreshSkipped{SubscriptionId: a.ID, Reason: reason})
		} else {
			reply.Sent = append(reply.Sent, sent)
		}
	}
	return reply, nil
}

func requestLimitProbe(q *Request, id, harness string, bindings []quotaProbeBinding, persistedSeen map[string]float64, accountIDs, hosts []string, since time.Time) (contract.LimitRefreshSent, string, error) {
	sent := contract.LimitRefreshSent{SubscriptionId: id}
	params := db.AccountLimitProbesParams{AccountIds: accountIDs, Hosts: hosts,
		Since: pgtype.Timestamptz{Time: since, Valid: !since.IsZero()}}
	probes, err := q.db().AccountLimitProbes(q.ctx(), params)
	if err != nil {
		return sent, "", err
	}
	lastAttempt := map[string]int64{}
	for _, probe := range probes {
		if probe.Reuse {
			var p struct {
				Payload struct {
					Binding string `json:"binding"`
				} `json:"payload"`
			}
			_ = json.Unmarshal(probe.Payload, &p)
			sent.HostId, sent.Binding, sent.ExecutionId = deref(probe.HostID), p.Payload.Binding, deref(probe.ExecutionID)
			return sent, "", nil
		}
		lastAttempt[deref(probe.HostID)] = probe.Seq
	}
	if len(lastAttempt) > 0 {
		slices.SortStableFunc(bindings, func(a, b quotaProbeBinding) int {
			return cmp.Compare(lastAttempt[deref(a.HostID)], lastAttempt[deref(b.HostID)])
		})
	}
	now := float64(nowMs())
	reason := "no binding on any host; connect the subscription first"
	for _, b := range bindings {
		host, binding := deref(b.HostID), deref(b.Binding)
		allowed, err := harnessAllowed(q, host, harness)
		switch {
		case err != nil:
			return sent, "", err
		case deref(b.Readiness) != "ready":
			reason = "binding " + binding + " on " + host + " is not ready; login needed"
		case !allowed:
			reason = harness + " is not allowed on host " + host
		case now-q.app.placementHostSeen(persistedSeen, host) >= onlineMs:
			reason = "host " + host + " is offline"
		default:
			mode, trigger := "limits", ""
			if !since.IsZero() {
				trigger = "placement"
			}
			eid, err := accountInspectionJob(q, host, contract.AccountInspectPayload{AccountId: b.accountID, Harness: harness, Binding: &binding, NativeHostId: &host, Mode: &mode}, trigger)
			sent.HostId, sent.Binding, sent.ExecutionId = host, binding, eid
			return sent, "", err
		}
	}
	return sent, reason, nil
}

// The terminal account-inspect receipt settles under the same dispatch lock as probe admission.
func observeLimitRefreshOutcome(q *Request, command agentCommand) error {
	var p contract.AccountInspectPayload
	if err := json.Unmarshal(command.Payload, &p); err != nil || p.Harness != "antigravity" || deref(p.Mode) != "limits" || p.AccountId == "" {
		return nil
	}
	const rule = "account-limit-refresh"
	cause := rule + ":" + p.AccountId
	if command.Status == "completed" {
		return problemClose(q, cause)
	}
	failures, err := q.db().AccountLimitRefreshFailures(q.ctx(), &p.AccountId)
	if err != nil || failures < 3 {
		return err
	}
	return problemRaise(q, rule, Problem{
		Cause: cause, Rule: rule,
		Text: "Quota refresh failed at least three times in a row for " + p.AccountId,
		Data: struct {
			AccountID string `json:"accountId"`
		}{p.AccountId},
	})
}

func hostAntigravityQuota(q *Request, req *contract.AntigravityQuotaRequest) (contract.AntigravityQuotaReply, error) {
	var reply contract.AntigravityQuotaReply
	if req.HostId != hostOf(q) || req.Binding == "" {
		return reply, fail(403, "Host or binding rejected")
	}
	// The sandbox write probe asks before each paid turn: a host that does not allow Antigravity gets none.
	if allowed, err := harnessAllowed(q, req.HostId, "antigravity"); err != nil {
		return reply, err
	} else if !allowed {
		return reply, fail(403, "antigravity is not allowed on "+req.HostId)
	}
	groups := []string{contract.AntigravityGeminiGroup, contract.AntigravityClaudeGPTGroup}
	if group := contract.AntigravityQuotaGroup(deref(req.Model)); group != "" {
		groups = []string{group}
	}
	periods := []string{}
	for _, group := range groups {
		periods = append(periods, "5h-"+group)
	}
	row, err := q.db().AccountAntigravityQuotaDeferral(q.ctx(), db.AccountAntigravityQuotaDeferralParams{HostID: req.HostId, Binding: req.Binding, Periods: periods})
	if err != nil {
		return reply, err
	}
	if !row.Registered {
		return reply, fail(404, "Antigravity binding is not registered on this host")
	}
	if row.ResetsAt > nowMs() {
		reply.ResetsAt = &row.ResetsAt
	}
	return reply, nil
}
