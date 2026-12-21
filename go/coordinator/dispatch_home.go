package main

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"fleet/coordinator/db"
)

type harnessHome struct {
	Host        *string `json:"host"`
	Account     *string `json:"account,omitempty"`
	Binding     *string `json:"binding,omitempty"`
	NativeStale bool    `json:"nativeStale,omitempty"`
}

// conversationHomes uses the ordered routing projection, without reading execution transcripts.
// Turns on another harness cannot invalidate the native history of this harness.
func conversationHomes(s *agentSession, runs []db.ExecutionTurnsOfSessionRow) map[string]harnessHome {
	homes := map[string]harnessHome{}
	currentHarness := s.harness()
	native := s.NativeSessions[s.continuationKey()]
	var nativeHost string
	for _, run := range runs {
		if run.Kind != "agent_run" || run.HostID == "" || !run.Started || run.Actor == "program-worker" {
			continue
		}
		harness := firstString(run.DispatchHarness, run.Harness, "codex")
		home := homes[harness]
		home.Host, home.Account, home.Binding = ptr(run.HostID), agentOpt(run.EffectiveAccountID), agentOpt(run.EffectiveBinding)
		if harness == currentHarness {
			if s.NativeSessionID != "" && native.NativeSessionID == s.NativeSessionID && native.ExecutionID == run.ID {
				nativeHost = run.HostID
			}
			home.NativeStale = home.NativeStale || nativeHost != "" && nativeHost != run.HostID
		}
		homes[harness] = home
	}
	return homes
}

func (d *dispatchSpec) selectHarness(harness string) {
	d.Harness = harness
	if d.Homes != nil {
		home := d.Homes[harness]
		d.Last, d.LastAccount, d.LastBinding, d.NativeStale = home.Host, home.Account, home.Binding, home.NativeStale
	}
}

// continuationHostWait bounds an offline, updating or unmeasured-capability home hold (work allocation B12).
const continuationHostWait = int64(15 * time.Minute / time.Millisecond)

// antigravitySandboxWrite names a host's confirmed failed Antigravity sandbox write capability;
// antigravitySandboxMeasuring names a pending (not-measured/unknown) probe so ClassifyCauseString keeps it passing.
const (
	antigravitySandboxWrite     = "antigravity-sandbox-write"
	antigravitySandboxMeasuring = "antigravity-sandbox-measuring"
)

func antigravitySandboxWriteCause(host string) string {
	return "host:" + host + ":" + antigravitySandboxWrite
}

func antigravitySandboxMeasuringCause(host string) string {
	return "host:" + host + ":" + antigravitySandboxMeasuring
}

// probeWaits: the candidate set has a home whose capability is absent with no failed probe. The home need not be
// the wait reason: a stopped route (budget) is reported ahead of it.
func probeWaits(cs []*candidate) bool {
	return slices.ContainsFunc(cs, func(c *candidate) bool { return c.probeWait })
}

type placementMove struct {
	Host    string  `json:"fromHost"`
	Account *string `json:"fromAccount,omitempty"`
	Cause   string  `json:"cause"`
	Reason  string  `json:"reason"`
	// Note: what the move leaves on the home host. Dispatch has no observation that its worktree is clean and pushed.
	Note string `json:"note,omitempty"`
}

func pausedHomeCanMove(q *Request, e *dispatchExecution, d dispatchSpec, routes []*candidate, environments []projectEnvironment) (bool, error) {
	home := deref(d.Last)
	if home == "" || deref(d.Host) != "" || d.Reviewer != "" || e.PipelineRunID != nil ||
		deref(d.WorkingDirectory) != "" || deref(d.WorkspaceKey) != "" {
		return false, nil
	}
	if !slices.ContainsFunc(routes, func(c *candidate) bool { return c.Cause == "host:"+home+":paused" }) ||
		!slices.ContainsFunc(routes, func(c *candidate) bool { return c.Host != home && c.Skipped == "" }) {
		return false, nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil || s.ForkNativeSessionID != "" {
		return false, err
	}
	if deref(d.Access) == "read" && d.Branch != nil && !*d.Branch {
		return true, nil
	}
	if e.BotContext == nil && deref(s.BotID) == "" && deref(s.NativeSessionID) != "" {
		return false, nil
	}
	project := deref(d.ProjectID)
	if project == "" {
		return true, nil
	}
	// ponytail: hold writable checkouts until dispatch has a reliable worktree
	// status observation. Check the frozen workspace and the next turn's settings.
	var workspace struct {
		WorkingDirectory string          `json:"workingDirectory"`
		Project          json.RawMessage `json:"project"`
	}
	var prior runSettings
	if json.Unmarshal(s.WorkspaceSnapshots[home+":"+project+":"], &workspace) != nil || workspace.WorkingDirectory != "" ||
		!jsonIsObject(workspace.Project) || json.Unmarshal(workspace.Project, &prior) != nil {
		return false, nil
	}
	hasCheckout := func(env projectEnvironment) bool { return env.HostID == home && env.CheckoutPath != "" }
	return !slices.ContainsFunc(environments, hasCheckout) && !slices.ContainsFunc(prior.Environments, hasCheckout), nil
}

// placeContinuation either promotes the exact home, holds the turn there, or records why
// it can use the regular order. Explicit choices can override home without relaxing eligibility.
func (a *App) placeContinuation(cs []*candidate, k *dispatchContext, x dispatchSpec, requested *dispatchAccountRec, e *dispatchExecution, now int64, movePausedHome bool) []*candidate {
	host := deref(x.Last)
	if host == "" {
		return cs
	}
	account := deref(x.LastAccount)
	move := &placementMove{Host: host, Account: x.LastAccount}
	if to := deref(x.Host); to != "" && to != host {
		move.Cause, move.Reason = "host:"+to+":requested", "Requested host "+to
	} else if requested != nil && requested.ID != account {
		move.Cause, move.Reason = "placement:requested-subscription", "Requested a different subscription"
	} else {
		home := &candidate{Host: host, Harness: x.Harness, Model: e.Model}
		skipCandidate(home, RefusalPlacementHomeLogin, "placement:home-login", "Previous login is no longer ready on "+host)
		for _, s := range k.accounts {
			if s.ID == account {
				home.Subscription = subOf(&s)
				break
			}
		}
		for i, c := range cs {
			if c.Host != host || balanceCandidateAccount(c) != account {
				continue
			}
			if x.LastBinding != nil && c.binding != nil && !sameText(x.LastBinding, c.binding.Binding) {
				break // a replacement login is eligible for a fresh start, never for the old native thread
			}
			home = c
			cs = slices.Delete(cs, i, i+1)
			break
		}

		var forced bool
		switch {
		case k.hosts[host].ID == "":
			skipCandidate(home, RefusalHostRemoved, "host:"+host+":removed", host+" was removed")
			forced = true
		case home.Skipped == "":
			home.isHome = true
			return append([]*candidate{home}, cs...)
		case home.Cause == "host:"+host+":paused":
			forced = movePausedHome
		case home.Cause == "host:"+host+":offline":
			since := e.CreatedAt
			if seen := a.placementHostSeen(k.persistedSeen, host); seen > 0 {
				since = int64(seen) + onlineMs
			}
			forced = since > 0 && now-since >= continuationHostWait
		case home.Cause == "host:"+host+":updating":
			forced = e.HomeUpdateWaitSince != nil && now-*e.HomeUpdateWaitSince >= continuationHostWait
		case home.Cause == hostLostPlacementCause(host):
			forced = true // the home lost its last run: another host takes it
		case home.Cause == "route:"+host+":down":
			forced = true // the home route is down: another route takes the work
		case home.Cause == missingProjectEnvironmentCause(host) || deref(e.TaskID) != "" && hardHomeRefusal(home.Cause):
			forced = deref(x.Host) == "" && deref(x.WorkingDirectory) == "" && deref(x.WorkspaceKey) == "" && !x.nativeFork
		case home.Cause == "placement:home-login" || strings.HasPrefix(home.Cause, "placement:only:"):
			forced = true
		case home.Cause == antigravitySandboxWriteCause(host) || home.Cause == antigravitySandboxMeasuringCause(host):
			// The capability is also absent with no failure: after a restart, a version or login change or an
			// invalidated proof. Only a failed probe in the host's last poll moves at once; absence alone holds the
			// home for the wait.
			home.probeWait = !k.sandboxRefused[host]
			forced = !home.probeWait || e.HomeProbeWaitSince != nil && now-*e.HomeProbeWaitSince >= continuationHostWait
		case strings.HasPrefix(home.Cause, "subscription:"):
			for _, suffix := range []string{":not-ready", ":signin-expired", ":paused", ":refused", ":limit", ":not-taken"} {
				forced = forced || strings.HasSuffix(home.Cause, suffix)
			}
			forced = forced || strings.HasPrefix(home.Cause, "subscription:"+account+":model:")
		}
		if !forced {
			home.isHome = true
			home.HoldsHome = deref(k.hosts[host].Intake) != "paused"
			return append([]*candidate{home}, cs...)
		}
		move.Cause, move.Reason = home.Cause, home.Skipped
		cs = append([]*candidate{home}, cs...)
	}
	for _, c := range cs {
		if c.Skipped == "" {
			if readOnly := deref(x.Access) == "read" && x.Branch != nil && !*x.Branch; c.Host != host && !readOnly {
				move.Note = "Uncommitted or unpushed work may remain on " + host + " in the session worktree. It is not carried over."
			}
			c.move = move
			break
		}
	}
	return cs
}

// A known host incompatibility can release home affinity. Transient refusals
// keep their existing holds, including an Antigravity probe without a result.
func hardHomeRefusal(cause string) bool {
	code, _ := ClassifyCauseString(cause)
	switch code {
	case RefusalHostPathMissing, RefusalHostTool, RefusalHostCapabilityVersion, RefusalHostWorkspaceVersion, RefusalHostSubscriptionHarness, RefusalHostReviewHarness, RefusalHostDesignCheckout,
		RefusalHostStartAccess, RefusalHostWorktreeReadOnly,
		RefusalHostRoots, RefusalHostReviewCheckout, RefusalHostRequiredPlatform, RefusalHostAvoided:
		return true
	default:
		return false
	}
}

// staticRefusalLimit: how long a run waits while every candidate refuses for a static reason before it ends as blocked.
const staticRefusalLimit = 15 * time.Minute

// routeExcluded: the route is out by project placement or by the run's avoidHost, so it is not an eligible route.
func routeExcluded(c *candidate) bool {
	code, _ := ClassifyCauseString(c.Cause)
	return code == RefusalPlacementOnlyHost || code == RefusalPlacementOnlySubscription || code == RefusalHostAvoided ||
		code == RefusalPlacementHarness || code == RefusalHostHolder || code == RefusalHostTrust ||
		code == RefusalSubscriptionNotTaken || code == RefusalDirectorSubscription ||
		code == RefusalPlacementRequestedSubscription || code == RefusalHostRequested
}

// staticRefusal: there are eligible candidates and each one refuses for a reason no later pass can lift on its own.
// Routes the project's placement excludes are not eligible and are not counted; an avoided host is a requested wait.
func staticRefusal(cs []*candidate) bool {
	eligible := 0
	for _, c := range cs {
		if routeExcluded(c) {
			continue
		}
		// A missing tool (a browser, say) is installable or may exist on a host that is not registered yet: it waits.
		if code, _ := ClassifyCauseString(c.Cause); c.Skipped == "" || !hardHomeRefusal(c.Cause) || code == RefusalHostTool {
			return false
		}
		eligible++
	}
	return eligible > 0
}

// homeScope: a continuation held on its home waits on that host alone; the alternates dispatch cannot use there
// do not count as a way forward.
func homeScope(cs []*candidate, held *candidate) []*candidate {
	if held == nil || held.Host == "" {
		return cs
	}
	var out []*candidate
	for _, c := range cs {
		if c.Host == held.Host {
			out = append(out, c)
		}
	}
	return out
}

// staticRefusalReason names each eligible host's refusal (not the excluded routes').
func staticRefusalReason(cs []*candidate) string {
	var eligible []*candidate
	for _, c := range cs {
		if !routeExcluded(c) {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return ""
	}
	if detail := hostRefusalDetail(eligible); detail != "" {
		return eligible[0].Skipped + detail
	}
	return eligible[0].Skipped
}

// staticRefusalExpired: the run has waited past staticRefusalLimit with every candidate refusing statically.
func staticRefusalExpired(cs []*candidate, createdAtMs, nowMs int64) bool {
	return createdAtMs > 0 && staticRefusal(cs) && nowMs-createdAtMs >= staticRefusalLimit.Milliseconds()
}

const hostRefusalSeparator = " · Host refusals: "

func hostRefusalDetail(cs []*candidate) string {
	byHost := map[string][]string{}
	for _, c := range cs {
		if routeExcluded(c) {
			continue // a route the project or the run excludes is not a refusal worth naming
		}
		if c.Host != "" && c.Skipped != "" && !slices.Contains(byHost[c.Host], c.Skipped) {
			byHost[c.Host] = append(byHost[c.Host], c.Skipped)
		}
	}
	if len(byHost) < 1 {
		return ""
	}
	var reasons []string
	for host, refused := range byHost {
		slices.Sort(refused)
		reasons = append(reasons, host+": "+strings.Join(refused, ", "))
	}
	slices.Sort(reasons)
	return hostRefusalSeparator + strings.Join(reasons, " · ")
}
