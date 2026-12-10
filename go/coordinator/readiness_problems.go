package main

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	readinessProblemSource = "readiness"

	readinessCheckWorktreeWrite = "worktree-write"
	readinessCheckForgeLogin    = "forge-login"
	readinessCheckClaudeLogin   = "claude-login"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, readinessProblemSource, time.Minute, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, nil, func(q *Request) error {
				return syncReadinessProblems(q, nowMs())
			})
		})
	})
}

type readinessFinding struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Scope  string `json:"scope"`
	Remedy string `json:"remedy"`
	Actor  string `json:"actor"`
	Href   string `json:"href"`
	Label  string `json:"label"`
}

type readinessProblemData struct {
	HostID    string           `json:"hostId,omitempty"`
	ProjectID string           `json:"projectId,omitempty"`
	Harness   string           `json:"harness,omitempty"`
	AccountID string           `json:"accountId,omitempty"`
	Check     string           `json:"check,omitempty"`
	Readiness readinessFinding `json:"readiness"`
}

func hostSandboxWriteProof(p *contract.AntigravitySandboxProbe) *contract.SandboxWriteProof {
	if p == nil {
		return nil
	}
	switch p.ProbeState() {
	case contract.ReadinessProbeStateNotMeasured, contract.ReadinessProbeStateUnknown:
		out := &contract.SandboxWriteProof{State: string(p.ProbeState())}
		if p.SinceMs() > 0 {
			since := p.SinceMs()
			out.Since = &since
		} else if p.ProbeState() == contract.ReadinessProbeStateNotMeasured {
			return nil
		}
		return out
	case contract.ReadinessProbeStatePassed:
		out := &contract.SandboxWriteProof{State: string(contract.ReadinessProbeStatePassed)}
		if p.CheckedAtMs() > 0 {
			ts := p.CheckedAtMs()
			out.MeasuredAt = &ts
		}
		return out
	case contract.ReadinessProbeStateFailed:
		out := &contract.SandboxWriteProof{State: string(contract.ReadinessProbeStateFailed), Detail: p.Detail}
		if p.CheckedAtMs() > 0 {
			ts := p.CheckedAtMs()
			out.MeasuredAt = &ts
		}
		return out
	default:
		return nil
	}
}

// hostWorktreeReadOnly reports whether the host's latest measured readiness marks the worktree root
// read-only for the requested (project, checkout, harness, bindingName) tuple.
// Account-scoped and checkout-scoped entries match only explicitly (never wildcarded by empty values).
func hostWorktreeReadOnly(entries []contract.HostReadinessEntry, project, checkout, harness, bindingName string) bool {
	for _, e := range entries {
		if e.Check != readinessCheckWorktreeWrite || e.State != contract.ReadinessProbeStateFailed {
			continue
		}
		ep := deref(e.Project)
		et := deref(e.Target)
		eh := deref(e.Harness)
		ea := deref(e.Account)
		if ep != "" && ep != project {
			continue
		}
		if et != "" && et != checkout {
			continue
		}
		if eh != "" && eh != harness {
			continue
		}
		if ea != "" && ea != bindingName {
			continue
		}
		return true
	}
	return false
}

func worktreeCheckoutKey(checkout string) string {
	if checkout == "" {
		return ""
	}
	h := sha256Text(checkout)
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// bindingSignInExpired reports whether a non-ready binding has an unfinished sign-in past the 15-minute
// login window, including after the executor's 15-minute login attempt reports failed/timed out.
func bindingSignInExpired(b accountBinding, now int64) bool {
	if deref(b.Readiness) == "ready" || b.Login == nil || b.Login.StartedAt <= 0 {
		return false
	}
	loginWindowMs := int64(contract.AccountLoginWindow / time.Millisecond)
	switch b.Login.State {
	case "waiting":
		return now-b.Login.StartedAt >= loginWindowMs
	case "failed":
		if now-b.Login.StartedAt >= loginWindowMs {
			return true
		}
		msg := strings.ToLower(deref(b.Login.Text))
		return strings.Contains(msg, "timed out") || strings.Contains(msg, "timeout") || strings.Contains(msg, "expired")
	default:
		return false
	}
}

// cachedReadinessTargets returns the cached readiness targets for host with zero DB queries during polls,
// plus whether targets have been initialized so the executor can distinguish an empty target list from unset.
func (a *App) cachedReadinessTargets(host string) ([]contract.HostReadinessTarget, bool) {
	if a == nil || host == "" {
		return nil, false
	}
	a.envMu.RLock()
	initialized := a.readinessTargets != nil
	xs := a.readinessTargets[host]
	a.envMu.RUnlock()
	if !initialized {
		return nil, false
	}
	out := make([]contract.HostReadinessTarget, len(xs))
	copy(out, xs)
	return out, true
}

func (a *App) setReadinessTargets(targets map[string][]contract.HostReadinessTarget) {
	if a == nil {
		return
	}
	a.envMu.Lock()
	a.readinessTargets = targets
	a.envMu.Unlock()
}

func readinessRepoForEnv(cfg runSettings, env projectEnvironment) *projectRepo {
	if len(cfg.Repos) == 0 {
		return nil
	}
	if env.Repo != nil && *env.Repo != "" {
		for i := range cfg.Repos {
			if cfg.Repos[i].ID == *env.Repo {
				return &cfg.Repos[i]
			}
		}
	}
	return &cfg.Repos[0]
}

func repoForgeHost(repo projectRepo) (provider, host string) {
	provider = strings.ToLower(strings.TrimSpace(repo.Forge))
	host = strings.ToLower(strings.TrimSpace(repo.Host))
	if host == "" && repo.Remote != "" {
		if u, err := url.Parse(repo.Remote); err == nil && u.Hostname() != "" {
			host = strings.ToLower(u.Hostname())
		} else if at := strings.Index(repo.Remote, "@"); at >= 0 {
			rest := repo.Remote[at+1:]
			if colon := strings.Index(rest, ":"); colon > 0 {
				host = strings.ToLower(rest[:colon])
			}
		}
	}
	if provider == "" && host != "" {
		switch {
		case host == "github.com" || strings.Contains(host, "github"):
			provider = "github"
		case strings.Contains(host, "gitlab"):
			provider = "gitlab"
		}
	}
	return provider, host
}

func readinessHarnessLabel(h string) string {
	switch strings.ToLower(h) {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "antigravity":
		return "Antigravity"
	default:
		if h == "" {
			return "Agent"
		}
		return h
	}
}

func readinessProviderLabel(p string) string {
	switch strings.ToLower(p) {
	case "gitlab":
		return "GitLab"
	case "github":
		return "GitHub"
	default:
		if p == "" {
			return "Forge"
		}
		return p
	}
}

func readinessHostAdmin(platform string) string {
	if strings.EqualFold(platform, string(contract.PlatformWin32)) {
		return "Windows host administrator"
	}
	return "Host administrator"
}

func readinessScope(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			kept = append(kept, s)
		}
	}
	return strings.Join(kept, " · ")
}

func quotaCapableHarness(harness string) bool {
	switch strings.ToLower(harness) {
	case "codex", "claude", "antigravity":
		return true
	default:
		return false
	}
}

// syncReadinessProblems evaluates measured readiness across hosts, accounts, bindings, quota history,
// and forge logins, and synchronizes the readiness Problem ledger without creating duplicates.
func syncReadinessProblems(q *Request, now int64) error {
	obsList, err := hostObservations(q)
	if err != nil {
		return err
	}
	onlineHosts := map[string]hostObservation{}
	obsByHost := map[string]hostObservation{}
	for _, o := range obsList {
		obsByHost[o.ID] = o
		seen := valueOr(o.LastSeenAt)
		if q.app != nil {
			seen = q.app.effectiveHostSeen(o.ID, seen)
		}
		if seen > 0 && float64(now)-seen < hostStaleMs {
			onlineHosts[o.ID] = o
		}
	}

	accounts, err := accountsAll(q)
	if err != nil {
		return err
	}
	accountNameByID := map[string]string{}
	bindingAccountName := map[string]string{} // host|binding -> account display name
	for _, a := range accounts {
		name := deref(a.Name)
		if name == "" {
			name = a.ID
		}
		accountNameByID[a.ID] = name
		for _, b := range a.Bindings {
			h := deref(b.HostID)
			if h == "" {
				continue
			}
			if bn := deref(b.Binding); bn != "" {
				bindingAccountName[h+"|"+bn] = name
			}
		}
	}

	links, err := activeQuotaLinks(q)
	if err != nil {
		return err
	}
	latestQuota, _, err := latestReadings(withTx(q), q.app, links)
	if err != nil {
		return err
	}

	// Collect project targets configured per host so the executor can probe them without a second registry.
	targetsByHost := map[string][]contract.HostReadinessTarget{}
	if ids, err := projectIDs(q); err == nil {
		for _, p := range ids {
			d, err := projectContext(q, p)
			if err != nil {
				continue
			}
			st, _, err := projectSettings(d)
			if err != nil {
				continue
			}
			cfg := agentView[runSettings](st)
			for _, env := range cfg.Environments {
				if env.HostID == "" {
					continue
				}
				t := contract.HostReadinessTarget{Project: p}
				if env.CheckoutPath != "" {
					cp := env.CheckoutPath
					t.CheckoutPath = &cp
				}
				repo := readinessRepoForEnv(cfg, env)
				if repo != nil {
					provider, fhost := repoForgeHost(*repo)
					if provider != "" && fhost != "" {
						t.Forge = &provider
						t.ForgeHost = &fhost
					}
				}
				targetsByHost[env.HostID] = append(targetsByHost[env.HostID], t)
			}
		}
	}
	if q.app != nil {
		q.app.setReadinessTargets(targetsByHost)
	}

	var current []Problem
	seenCause := map[string]bool{}
	add := func(p Problem) {
		if seenCause[p.Cause] {
			return
		}
		seenCause[p.Cause] = true
		current = append(current, p)
	}

	// 1. Overdue unfinished sign-in (> 15m, waiting or failed timeout) & 3. Account has never produced a quota reading.
	for _, a := range accounts {
		if deref(a.Intake) == "paused" {
			continue
		}
		harness := deref(a.Harness)
		hLabel := readinessHarnessLabel(harness)
		aName := accountNameByID[a.ID]
		proj := deref(a.ProjectID)
		hasReadyOnlineBinding := false
		var readyHost string

		for _, b := range a.Bindings {
			hostID := deref(b.HostID)
			if hostID == "" {
				continue
			}
			if deref(b.Readiness) == "ready" {
				if _, ok := onlineHosts[hostID]; ok {
					hasReadyOnlineBinding = true
					if readyHost == "" {
						readyHost = hostID
					}
				}
				continue
			}
			if bindingSignInExpired(b, now) {
				cause := fmt.Sprintf("problem:readiness:signin-expired:%s:%s:%s", hostID, harness, a.ID)
				title := hLabel + " sign-in expired"
				remedy := "Start a new sign-in on " + hostID + "."
				actor := "Subscription holder or Fleet owner"
				scope := readinessScope(hostID, proj, hLabel, aName)
				finding := readinessFinding{
					ID:     cause,
					Title:  title,
					Scope:  scope,
					Remedy: remedy,
					Actor:  actor,
					Href:   "/access",
					Label:  "Open " + hLabel + " access",
				}
				add(Problem{
					Cause:       cause,
					Rule:        "readiness-signin-expired",
					ProjectID:   proj,
					Severity:    contract.ProblemSeverityNormal,
					RefreshText: true,
					RefreshData: true,
					Text:        fmt.Sprintf("%s (%s). %s · %s", title, scope, actor, remedy),
					Data: readinessProblemData{
						HostID:    hostID,
						ProjectID: proj,
						Harness:   harness,
						AccountID: a.ID,
						Check:     "signin-expired",
						Readiness: finding,
					},
				})
			}
		}

		if hasReadyOnlineBinding && quotaCapableHarness(harness) {
			quotaID := quotaAccountID(a.ID, links.aliases)
			if len(latestQuota[quotaID]) == 0 {
				cause := fmt.Sprintf("problem:readiness:no-quota-reading:%s:%s:%s", readyHost, harness, a.ID)
				title := "No quota reading yet"
				remedy := "Refresh the account in Access."
				actor := "Subscription holder"
				scope := readinessScope(readyHost, proj, hLabel, aName)
				finding := readinessFinding{
					ID:     cause,
					Title:  title,
					Scope:  scope,
					Remedy: remedy,
					Actor:  actor,
					Href:   "/access",
					Label:  "Open account access",
				}
				add(Problem{
					Cause:       cause,
					Rule:        "readiness-no-quota-reading",
					ProjectID:   proj,
					Severity:    contract.ProblemSeverityNormal,
					RefreshText: true,
					RefreshData: true,
					Text:        fmt.Sprintf("%s (%s). %s · %s", title, scope, actor, remedy),
					Data: readinessProblemData{
						HostID:    readyHost,
						ProjectID: proj,
						Harness:   harness,
						AccountID: a.ID,
						Check:     "no-quota-reading",
						Readiness: finding,
					},
				})
			}
		}
	}

	// 2. Missing forge credentials & 4. Worktree root is read-only (from online hosts).
	onlineIDs := make([]string, 0, len(onlineHosts))
	for id := range onlineHosts {
		onlineIDs = append(onlineIDs, id)
	}
	sort.Strings(onlineIDs)

	activeHostForge := map[string]bool{}
	activeHostForgeAnyProject := map[string]bool{}
	activeHostCheckout := map[string]bool{}
	for h, ts := range targetsByHost {
		for _, t := range ts {
			if t.Forge != nil && t.ForgeHost != nil && *t.Forge != "" && *t.ForgeHost != "" {
				prov, fh := strings.ToLower(*t.Forge), strings.ToLower(*t.ForgeHost)
				activeHostForge[h+"|"+t.Project+"|"+prov+"|"+fh] = true
				activeHostForgeAnyProject[h+"|"+prov+"|"+fh] = true
			}
			activeHostCheckout[h+"|"+t.Project+"|"+worktreeCheckoutKey(deref(t.CheckoutPath))] = true
		}
	}

	confirmedStates := map[string]contract.ReadinessProbeState{}
	for _, hostID := range onlineIDs {
		o := onlineHosts[hostID]
		platform := deref(o.Platform)
		admin := readinessHostAdmin(platform)

		// Track confirmed states per cause so hold() preserves Problems during remeasurement or omitted reports.
		for _, entry := range o.Readiness {
			switch entry.Check {
			case readinessCheckWorktreeWrite:
				proj := deref(entry.Project)
				checkoutKey := worktreeCheckoutKey(deref(entry.Target))
				if proj != "" && !activeHostCheckout[hostID+"|"+proj+"|"+checkoutKey] {
					continue // skip stale poll entry for a removed or replaced project/checkout target
				}
				harness := deref(entry.Harness)
				acctID := deref(entry.Account)
				cause := fmt.Sprintf("problem:readiness:worktree-readonly:%s:%s:%s:%s", hostID, proj, harness, acctID)
				if checkoutKey != "" {
					cause += ":" + checkoutKey
				}
				confirmedStates[cause] = entry.State
				if entry.State != contract.ReadinessProbeStateFailed {
					continue
				}
				aName := bindingAccountName[hostID+"|"+acctID]
				if aName == "" {
					aName = accountNameByID[acctID]
				}
				if aName == "" {
					aName = acctID
				}
				title := "Worktree root is read-only"
				remedy := "Grant worktree-root write access to the executor account."
				scope := readinessScope(hostID, proj, readinessHarnessLabel(harness), aName)
				finding := readinessFinding{
					ID:     cause,
					Title:  title,
					Scope:  scope,
					Remedy: remedy,
					Actor:  admin,
					Href:   "/hosts/" + url.PathEscape(hostID),
					Label:  "Open " + hostID,
				}
				add(Problem{
					Cause:       cause,
					Rule:        "readiness-worktree-readonly",
					ProjectID:   proj,
					Severity:    contract.ProblemSeverityNormal,
					RefreshText: true,
					RefreshData: true,
					Text:        fmt.Sprintf("%s (%s). %s · %s", title, scope, admin, remedy),
					Data: readinessProblemData{
						HostID:    hostID,
						ProjectID: proj,
						Harness:   harness,
						AccountID: acctID,
						Check:     readinessCheckWorktreeWrite,
						Readiness: finding,
					},
				})

			case readinessCheckClaudeLogin:
				acctID := deref(entry.Account)
				cause := fmt.Sprintf("problem:readiness:claude-login:%s:claude:%s", hostID, acctID)
				confirmedStates[cause] = entry.State
				if entry.State != contract.ReadinessProbeStateFailed {
					continue
				}
				aName := bindingAccountName[hostID+"|"+acctID]
				if aName == "" {
					aName = accountNameByID[acctID]
				}
				if aName == "" {
					aName = acctID
				}
				title := "Claude credentials missing"
				remedy := "Sign in to Claude on " + hostID + "."
				actor := "Subscription holder or Fleet owner"
				scope := readinessScope(hostID, "Claude", aName)
				finding := readinessFinding{
					ID:     cause,
					Title:  title,
					Scope:  scope,
					Remedy: remedy,
					Actor:  actor,
					Href:   "/access",
					Label:  "Open Claude access",
				}
				add(Problem{
					Cause:       cause,
					Rule:        "readiness-claude-login",
					Severity:    contract.ProblemSeverityNormal,
					RefreshText: true,
					RefreshData: true,
					Text:        fmt.Sprintf("%s (%s). %s · %s", title, scope, actor, remedy),
					Data: readinessProblemData{
						HostID:    hostID,
						Harness:   "claude",
						AccountID: acctID,
						Check:     readinessCheckClaudeLogin,
						Readiness: finding,
					},
				})

			case readinessCheckForgeLogin:
				target := strings.ToLower(deref(entry.Target))
				provider, fhost, _ := strings.Cut(target, ":")
				proj := deref(entry.Project)
				if proj != "" && !activeHostForge[hostID+"|"+proj+"|"+provider+"|"+fhost] {
					continue // skip stale poll entry for a removed or replaced project/forge target
				}
				if proj == "" && activeHostForgeAnyProject[hostID+"|"+provider+"|"+fhost] {
					continue // forge gained a project target; host-level problem is superseded
				}
				cause := fmt.Sprintf("problem:readiness:forge-credentials:%s:%s:%s:%s", hostID, proj, provider, fhost)
				confirmedStates[cause] = entry.State
				if entry.State != contract.ReadinessProbeStateFailed {
					continue
				}
				pLabel := readinessProviderLabel(provider)
				title := pLabel + " credentials missing"
				remedy := fmt.Sprintf("Sign in to %s on %s.", pLabel, hostID)
				scope := readinessScope(hostID, proj, fhost)
				href := "/access"
				if provider != "" && fhost != "" {
					href = "/access?item=" + url.QueryEscape("forge:"+provider+"|"+fhost)
				}
				finding := readinessFinding{
					ID:     cause,
					Title:  title,
					Scope:  scope,
					Remedy: remedy,
					Actor:  admin,
					Href:   href,
					Label:  "Open " + pLabel + " access",
				}
				add(Problem{
					Cause:       cause,
					Rule:        "readiness-forge-credentials",
					ProjectID:   proj,
					Severity:    contract.ProblemSeverityNormal,
					RefreshText: true,
					RefreshData: true,
					Text:        fmt.Sprintf("%s (%s). %s · %s", title, scope, admin, remedy),
					Data: readinessProblemData{
						HostID:    hostID,
						ProjectID: proj,
						Check:     readinessCheckForgeLogin,
						Readiness: finding,
					},
				})
			}
		}
	}

	hold := func(open db.ProblemsOpenOfSourceRow) (*Problem, bool, error) {
		parts := strings.Split(open.Cause, ":")
		if len(parts) >= 4 && parts[0] == "problem" && parts[1] == "readiness" && parts[3] != "" {
			kind, hostID := parts[2], parts[3]
			if _, online := onlineHosts[hostID]; !online {
				return nil, true, nil // hold while the host is offline
			}
			// If a project-scoped target (exact forge host or checkout) was removed or replaced, allow closure.
			if kind == "forge-credentials" && len(parts) >= 7 {
				if parts[4] != "" {
					if !activeHostForge[hostID+"|"+parts[4]+"|"+parts[5]+"|"+parts[6]] {
						if _, seen := confirmedStates[open.Cause]; !seen {
							return nil, false, nil
						}
					}
				} else {
					// Host-level forge target: close if promoted to a project target or removed from the host's local config.
					if activeHostForgeAnyProject[hostID+"|"+parts[5]+"|"+parts[6]] {
						return nil, false, nil
					}
					if _, seen := confirmedStates[open.Cause]; !seen {
						return nil, false, nil
					}
				}
			}
			if kind == "worktree-readonly" && len(parts) >= 7 && parts[4] != "" {
				ck := ""
				if len(parts) >= 8 {
					ck = parts[7]
				}
				if !activeHostCheckout[hostID+"|"+parts[4]+"|"+ck] {
					if _, seen := confirmedStates[open.Cause]; !seen {
						return nil, false, nil
					}
				}
			}
			// For executor-reported checks, hold during remeasurement/unknown or omitted reports
			// rather than closing without a confirmed passing observation.
			if kind == "worktree-readonly" || kind == "forge-credentials" || kind == "claude-login" {
				if st, seen := confirmedStates[open.Cause]; !seen || st != contract.ReadinessProbeStatePassed {
					return nil, true, nil
				}
			}
		}
		return nil, false, nil
	}
	cleared := func(string) bool { return true }
	return problemsSyncObserved(q, readinessProblemSource, current, hold, cleared)
}
