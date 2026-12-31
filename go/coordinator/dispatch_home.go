package main

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"fleet/contract"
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

func hostHasManagedCodex(accounts []dispatchAccountRec, host string) bool {
	for _, a := range accounts {
		for _, b := range a.parsedBindings {
			if deref(b.HostID) == host {
				return true
			}
		}
	}
	return false
}

// unmanagedCodexAllowed reports whether host may run Codex without a managed account
// (the executor's legacy FLEET_NATIVE_HOME / FLEET_CODEX_HOME path). A host that uses
// FLEET_NATIVE_ACCOUNTS (codex-home-provision-v1) or has managed Codex bindings does not
// fall back to an unmanaged login; an existing unmanaged Codex session keeps its home host.
func unmanagedCodexAllowed(harness, reviewer, host string, last, lastAccount *string, hostManagedCodex bool, caps []string) bool {
	if harness != "codex" || reviewer != "" {
		return false
	}
	if deref(last) == host && lastAccount == nil {
		return true
	}
	return !hostManagedCodex && !contract.HasCapability(caps, string(contract.CapabilityCodexHomeProvisionV1))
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

func temporaryHomeRefusal(host, cause string) bool {
	prefix := "host:" + host + ":"
	return cause == prefix+"paused" || cause == prefix+"overloaded" || cause == prefix+"disk_budget" || cause == prefix+"concurrency"
}

func temporaryHomeCanMove(q *Request, e *dispatchExecution, d dispatchSpec, routes []*candidate, environments []projectEnvironment) (bool, error) {
	home := deref(d.Last)
	if home == "" || deref(d.Host) != "" || d.Reviewer != "" || e.PipelineRunID != nil ||
		deref(d.WorkingDirectory) != "" || deref(d.WorkspaceKey) != "" {
		return false, nil
	}
	// A share skip is no refusal: dispatchChoice lifts it when nothing else can run, so such an alternate counts.
	oomHome := d.OOMRetry != nil && d.OOMRetry.excludes(home)
	if (!oomHome && !slices.ContainsFunc(routes, func(c *candidate) bool { return c.Host == home && temporaryHomeRefusal(home, c.Cause) })) ||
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
func (a *App) placeContinuation(cs []*candidate, k *dispatchContext, x dispatchSpec, requested *dispatchAccountRec, e *dispatchExecution, now int64, moveTemporaryHome bool) []*candidate {
	host := deref(x.Last)
	if host == "" {
		return cs
	}
	account := deref(x.LastAccount)
	move := &placementMove{Host: host, Account: x.LastAccount}
	requestedHost := deref(x.Host)
	if p := e.taskPlacement; p != nil {
		requestedHost = firstString(requestedHost, deref(p.HostId))
	}
	if to := requestedHost; to != "" && to != host {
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
		case x.OOMRetry != nil && x.OOMRetry.excludes(host):
			skipCandidate(home, RefusalHostOverloaded, "host:"+host+":overloaded", host+" ran out of memory")
			forced = moveTemporaryHome
		case k.hosts[host].ID == "":
			skipCandidate(home, RefusalHostRemoved, "host:"+host+":removed", host+" was removed")
			forced = true
		case home.Skipped == "":
			home.isHome = true
			return append([]*candidate{home}, cs...)
		case temporaryHomeRefusal(host, home.Cause):
			forced = moveTemporaryHome
		case home.Cause == "host:"+host+":offline":
			since := e.CreatedAt
			if seen := a.placementHostSeen(k.persistedSeen, host); seen > 0 {
				since = int64(seen) + onlineMs
			}
			forced = since > 0 && now-since >= continuationHostWait
		case home.Cause == "host:"+host+":updating":
			forced = e.HomeUpdateWaitSince != nil && now-*e.HomeUpdateWaitSince >= continuationHostWait
		case home.Cause == "host:"+host+":no-operations":
			forced = true // another host can take the bot (preferOtherBotHost)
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
	// The move is recorded on the route that will start: the first eligible one.
	to := slices.IndexFunc(cs, func(c *candidate) bool { return c.Skipped == "" })
	if to >= 0 {
		c := cs[to]
		if readOnly := deref(x.Access) == "read" && x.Branch != nil && !*x.Branch; c.Host != host && !readOnly {
			move.Note = "Uncommitted or unpushed work may remain on " + host + " in the session worktree. It is not carried over."
		}
		c.move = move
	}
	return cs
}

// A known host incompatibility can release home affinity. Transient refusals
// keep their existing holds, including an Antigravity probe without a result.
func hardHomeRefusal(cause string) bool {
	code, _ := ClassifyCauseString(cause)
	switch code {
	case RefusalHostPathMissing, RefusalHostTool, RefusalHostBrowserGrant, RefusalHostCapabilityVersion, RefusalHostWorkspaceVersion, RefusalHostSubscriptionHarness, RefusalHostReviewHarness, RefusalHostDesignCheckout,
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
		if code, _ := ClassifyCauseString(c.Cause); c.Skipped == "" || !hardHomeRefusal(c.Cause) || code == RefusalHostTool || code == RefusalHostBrowserGrant {
			return false
		}
		eligible++
	}
	return eligible > 0
}

// staticRefusalReason names each eligible host's refusal (not the excluded routes').
func staticRefusalReason(cs []*candidate) string {
	eligible := eligibleRoutes(cs)
	if len(eligible) == 0 {
		return ""
	}
	reason := eligible[0].Skipped
	return reason + hostRefusalDetail(eligible, reason)
}

// eligibleRoutes: the candidates neither the project's placement nor the run's avoidHost excludes.
func eligibleRoutes(cs []*candidate) []*candidate {
	return slices.DeleteFunc(slices.Clone(cs), routeExcluded)
}

// staticRefusalExpired: the run has waited past staticRefusalLimit with every candidate refusing statically.
func staticRefusalExpired(cs []*candidate, createdAtMs, nowMs int64) bool {
	return createdAtMs > 0 && staticRefusal(cs) && nowMs-createdAtMs >= staticRefusalLimit.Milliseconds()
}

const hostRefusalSeparator = " · Host refusals: "

// capacityCode: a placement cause that is normal operation, not a fault: the host is full or at its configured limit,
// the account's quota or budget is spent, an owner paused the host or account, or the host drains for an update. Such a host works as intended (OR-56).
func capacityCode(code RefusalCode) bool {
	switch code {
	case RefusalHostConcurrency, RefusalSubscriptionLimit, RefusalBudgetReached, RefusalPlacementBalanceShares,
		RefusalHostPaused, RefusalSubscriptionPaused, RefusalHostUpdating:
		return true
	}
	return false
}

// sandboxProbeWait: what a host says while its Antigravity sandbox write probe has no result: since when (UTC, with the
// date: it can last for days) and the reason that the host reports. "" with a result.
func sandboxProbeWait(host string, p *contract.AntigravitySandboxProbe) string {
	text := "sandbox write: unknown"
	switch {
	case (p.Unknown() || p.Measuring()) && sandboxQuotaStop(p):
		return "sandbox write: not measured, Antigravity quota on " + host + " is used up"
	case p.Measuring():
		text = "sandbox write: measuring"
	case !p.Unknown():
		return ""
	}
	if since := p.SinceMs(); since > 0 {
		text += " since " + time.UnixMilli(since).UTC().Format("2 January 15:04") + " UTC"
	}
	if attempt := p.CheckedAtMs(); attempt > 0 {
		text += ", last attempt " + time.UnixMilli(attempt).UTC().Format("2 January 15:04") + " UTC"
	}
	if detail := compactProblemDetail(deref(p.Detail), 400); detail != "" {
		text += ": " + detail
	}
	return text
}

// capacityRefusal: a candidate's skip that is not the host refusing work for a fault: capacity (capacityCode), an
// intended setting (the host is not eligible for this run: platform, path, model, harness, authority), a grant
// that only this run's project lacks, a readiness verification or a sandbox measurement in progress. An overloaded host
// refuses only for unreported memory (placementMemory.wait); a full disk has its own cause (disk_budget). The memory
// reservation of its own runs and a stale reading at its limit are a busy host, never "refuses starts".
func capacityRefusal(cause, skipped string) bool {
	code, _ := ClassifyCauseString(cause)
	switch code {
	case RefusalHostOverloaded:
		return !strings.Contains(skipped, "free memory is unknown")
	case RefusalHostReviewCheckout: // a host that the project has no environment on; it takes other projects' work
		return strings.HasSuffix(cause, missingProjectEnvironmentCause("")[len("host:"):])
	case RefusalHostBrowserGrant: // one project's missing grant, named by its waiting task; the host takes other work
		return true
	case RefusalHostPreparation:
		return strings.HasPrefix(skipped, "Waiting for project readiness verification") || strings.HasPrefix(skipped, readinessNotReady)
	case RefusalHostAntigravitySandboxMeasuring:
		return strings.HasPrefix(skipped, "sandbox write: measuring") || strings.HasPrefix(skipped, "sandbox write: not measured, Antigravity quota on ")
	}
	if def, ok := LookupRefusalCause(code); ok && def.Class == ClassIntendedSetting {
		return true
	}
	return capacityCode(code)
}

// hostRefusalMap: each host that refused for a fault (capacityRefusal excluded) with its distinct refusals, sorted:
// the structured form of hostRefusalDetail's appendix, recorded even when the summary already names every refusal.
func hostRefusalMap(cs []*candidate) map[string]string {
	byHost := map[string][]string{}
	for _, c := range cs {
		if c.Host != "" && c.Skipped != "" && !capacityRefusal(c.Cause, c.Skipped) && !slices.Contains(byHost[c.Host], c.Skipped) {
			byHost[c.Host] = append(byHost[c.Host], c.Skipped)
		}
	}
	out := make(map[string]string, len(byHost))
	for host, refused := range byHost {
		slices.Sort(refused)
		out[host] = strings.Join(refused, ", ")
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// hostRefusalDetail: the diagnostic appendix of a placement wait: every distinct refusal once, with the hosts it
// concerns. It is added whenever it tells more than the wait's own reason: refusals that all repeat the reason add
// nothing, while a single refusal the reason does not already name (a summary such as a harness mismatch or the
// checkout-origin wait) is listed. A held project's reason names no host, so its hosts follow it.
func hostRefusalDetail(cs []*candidate, reason string) string {
	byText := map[string][]string{} // by refusal: the hosts it concerns
	repeats := true
	for _, c := range cs {
		if c.Host != "" && c.Skipped != "" && !slices.Contains(byText[c.Skipped], c.Host) {
			byText[c.Skipped] = append(byText[c.Skipped], c.Host)
			repeats = repeats && reasonNames(reason, c.Skipped)
		}
	}
	held := strings.HasPrefix(reason, readinessNotReady)
	if repeats && !held {
		return ""
	}
	hosts := func(text string) string {
		slices.Sort(byText[text])
		return strings.Join(byText[text], ", ")
	}
	out := ""
	if held && len(byText[reason]) > 0 {
		out = " · " + hosts(reason)
		delete(byText, reason)
	}
	var reasons []string
	for text := range byText {
		reasons = append(reasons, hosts(text)+": "+text)
	}
	if len(reasons) == 0 {
		return out
	}
	slices.Sort(reasons)
	return out + hostRefusalSeparator + strings.Join(reasons, " · ")
}

// reasonNames: the reason holds the refusal as a whole phrase, not inside a longer host name on either side
// ("... checkout on mac" inside "... checkout on mac-build"; "mac executor lacks x" inside "build-mac executor lacks x").
func reasonNames(reason, refusal string) bool {
	word := func(b byte) bool {
		return b == '-' || b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	for from := 0; ; {
		i := strings.Index(reason[from:], refusal)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(refusal)
		leftOK := start == 0 || !word(reason[start-1]) && !(reason[start-1] == '.' && start > 1 && word(reason[start-2]))
		rightOK := end == len(reason) || !word(reason[end]) && !(reason[end] == '.' && end+1 < len(reason) && reason[end+1] != ' ')
		if leftOK && rightOK {
			return true
		}
		from = start + 1
	}
}
