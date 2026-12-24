package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

const (
	readinessProblemSource = "readiness"

	readinessCheckWorktreeWrite = "worktree-write"
	readinessCheckForgeLogin    = "forge-login"
	readinessCheckClaudeLogin   = "claude-login"

	readinessCauseCheckoutMissing = "checkout-missing"
	readinessHostCausePrefix      = "problem:readiness:host:"
	readinessPipelineCausePrefix  = "problem:readiness:forge-pipeline:"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, readinessProblemSource, time.Minute, func(ctx context.Context) error {
			if err := a.recheckDailyReadiness(ctx); err != nil {
				return err
			}
			return a.store.Write(ctx, nil, nil, func(q *Request) error {
				if err := syncReadinessProblems(q, nowMs()); err != nil {
					return err
				}
				return reconcilePendingProjectPreparations(q)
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
	Target    string           `json:"target,omitempty"`
	Gaps      []hostGap        `json:"gaps,omitempty"`
	Readiness readinessFinding `json:"readiness"`
}

// hostGap is one thing a host is not ready for. All gaps of a host share its one Problem.
type hostGap struct {
	Key     string `json:"key"` // identifies the gap across syncs
	Kind    string `json:"kind"`
	Project string `json:"project,omitempty"`
	Ref     string `json:"ref,omitempty"` // the configured target that keeps the gap alive: checkout key or forge
	Line    string `json:"line"`
}

const (
	hostGapSignin   = "signin"   // known from the account records on every sync
	hostGapWorktree = "worktree" // the host's poll reports
	hostGapForge    = "forge"
	hostGapClaude   = "claude"
	hostGapFull     = "full" // the latest full readiness check of a project on the host
)

// readinessCheckLine: the plain sentence of one failed check of a full readiness check.
func readinessCheckLine(c contract.ReadinessCheck) string {
	reason, target := deref(c.Reason), c.Target
	text := ""
	switch c.Check {
	case "checkout":
		if reason == readinessCauseCheckoutMissing {
			text = "checkout directory is missing (" + target + ")"
		}
	case "remote":
		text, _ = missingRemoteText(reason, target, "")
	case "forge-repo", "forge-merge": // "forge" names the host, not a repository
		text, _ = missingForgeText(c.Check, reason, target)
	}
	if text == "" {
		text = missingOtherCheckText(c.Check, target, reason)
	}
	return text
}

func hostSandboxWriteProof(p *contract.AntigravitySandboxProbe) *contract.SandboxWriteProof {
	if p == nil {
		return nil
	}
	switch p.ProbeState() {
	case contract.ReadinessProbeStateNotMeasured, contract.ReadinessProbeStateUnknown:
		out := &contract.SandboxWriteProof{State: string(p.ProbeState()), Detail: p.Detail}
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

// hostWorktreeFailure reports the failed worktree-write entry (a read-only root or a missing checkout) of the requested (project, checkout, harness, bindingName) tuple.
// Account-scoped and checkout-scoped entries match only explicitly (never wildcarded by empty values).
func hostWorktreeFailure(entries []contract.HostReadinessEntry, project, checkout, harness, bindingName string) *contract.HostReadinessEntry {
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
		return &e
	}
	return nil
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

// envMatchesRepo matches Access's repository-to-environment rule: an omitted repo selector matches
// every repository, while an explicit selector (including "") requires an exact repository ID match.
func envMatchesRepo(env projectEnvironment, repoID string) bool {
	return env.Repo == nil || *env.Repo == repoID
}

func readinessReposForEnv(cfg runSettings, env projectEnvironment) []projectRepo {
	var out []projectRepo
	for _, r := range cfg.Repos {
		if envMatchesRepo(env, r.ID) {
			out = append(out, r)
		}
	}
	return out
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
	hosts, err := hostsLive(q)
	if err != nil {
		return err
	}
	holders := map[string]string{}
	only := map[string]contract.BalanceOnly{} // by project: a pair its placement excludes has no gaps
	for _, h := range hosts {
		holders[h.ID] = deref(h.Holder)
	}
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
			only[p] = balanceOnly(st)
			cfg := agentView[runSettings](st)
			needsBrowserGrant := projectNeedsBrowserGrant(p, cfg)
			for _, env := range cfg.Environments {
				if env.HostID == "" {
					continue
				}
				var browser *bool // the host reports whether it holds the project's browser grant (hostLacksBrowserGrant)
				if needsBrowserGrant && hostNeedsBrowserGrant(q, p, cfg, env.HostID, holders[env.HostID]) {
					browser = ptr(true)
				}
				var cp *string
				if env.CheckoutPath != "" {
					v := env.CheckoutPath
					cp = &v
				}
				added := false
				if cfg.Execution != nil && cfg.Execution.Forge {
					for _, repo := range readinessReposForEnv(cfg, env) {
						if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok && !projectpublisher.Required(ref) {
							provider, fhost := ref.Provider, ref.Host
							targetsByHost[env.HostID] = append(targetsByHost[env.HostID], contract.HostReadinessTarget{
								Project:      p,
								CheckoutPath: cp,
								Forge:        &provider,
								ForgeHost:    &fhost,
								Browser:      browser,
							})
							added = true
						}
					}
				}
				if !added {
					targetsByHost[env.HostID] = append(targetsByHost[env.HostID], contract.HostReadinessTarget{
						Project:      p,
						CheckoutPath: cp,
						Browser:      browser,
					})
				}
			}
		}
	}
	if q.app != nil {
		q.app.setReadinessTargets(targetsByHost)
	}

	gaps := map[string][]hostGap{}
	var current []Problem
	seenCause := map[string]bool{}
	add := func(p Problem) {
		if seenCause[p.Cause] {
			return
		}
		seenCause[p.Cause] = true
		current = append(current, p)
	}

	// 0. A stored profile names a connection that does not exist: one Problem per profile and connection.
	profiles, err := headTexts(q, "agent")
	if err != nil {
		return err
	}
	for _, h := range profiles {
		missing, err := missingProfileConnections(q, h.text)
		if err != nil {
			return err
		}
		for _, name := range missing {
			add(Problem{
				Cause:       "profile-connection-missing:" + h.id + ":" + name,
				Rule:        "profile-connection-missing",
				Severity:    contract.ProblemSeverityNormal,
				RefreshText: true,
				Text:        fmt.Sprintf("Agent profile %s names connection %s, which does not exist: runs of it that need it are refused. Rename it in the profile or restore the connection.", h.id, name),
			})
		}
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
			if bindingSignInExpired(b, now) && placementHostAllowed(only[proj], hostID) {
				add := hostGap{Key: hostGapSignin + "|" + harness + "|" + a.ID, Kind: hostGapSignin, Project: proj,
					Line: fmt.Sprintf("%s sign-in expired (%s): start a new sign-in", hLabel, aName)}
				gaps[hostID] = append(gaps[hostID], add)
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

	// 2. Missing forge credentials & 4. Worktree root and checkout (from online hosts).
	activeHostForge := map[string]bool{}
	activeHostCheckout := map[string]bool{}
	bound := map[string]bool{} // host|project
	boundProjects := map[string]bool{}
	for h, ts := range targetsByHost {
		for _, t := range ts {
			if !placementHostAllowed(only[t.Project], h) {
				continue // no work of the project goes there: no new gap, and an open one is not kept
			}
			if t.Forge != nil && t.ForgeHost != nil && *t.Forge != "" && *t.ForgeHost != "" {
				prov, fh := strings.ToLower(*t.Forge), strings.ToLower(*t.ForgeHost)
				activeHostForge[h+"|"+t.Project+"|"+prov+"|"+fh] = true
			}
			activeHostCheckout[h+"|"+t.Project+"|"+worktreeCheckoutKey(deref(t.CheckoutPath))] = true
			bound[h+"|"+t.Project] = true
			boundProjects[t.Project] = true
		}
	}

	passed := map[string]bool{} // host|gap key: confirmed cleared
	for hostID, o := range onlineHosts {
		for _, entry := range o.Readiness {
			var gap hostGap
			switch entry.Check {
			case readinessCheckWorktreeWrite:
				proj := deref(entry.Project)
				checkoutKey := worktreeCheckoutKey(deref(entry.Target))
				if proj != "" && !activeHostCheckout[hostID+"|"+proj+"|"+checkoutKey] {
					continue // skip stale poll entry for a removed or replaced project/checkout target
				}
				harness, acctID := deref(entry.Harness), deref(entry.Account)
				gap = hostGap{Key: strings.Join([]string{hostGapWorktree, proj, harness, acctID, checkoutKey}, "|"),
					Kind: hostGapWorktree, Project: proj, Ref: checkoutKey}
				if deref(entry.Cause) == readinessCauseCheckoutMissing {
					gap.Line = "checkout directory is missing (" + deref(entry.Target) + ")"
				} else {
					aName := firstString(bindingAccountName[hostID+"|"+acctID], accountNameByID[acctID], acctID)
					gap.Line = fmt.Sprintf("worktree root is read-only for %s: grant write access to the executor account", readinessScope(readinessHarnessLabel(harness), aName))
				}
			case readinessCheckClaudeLogin:
				acctID := deref(entry.Account)
				aName := firstString(bindingAccountName[hostID+"|"+acctID], accountNameByID[acctID], acctID)
				gap = hostGap{Key: hostGapClaude + "|" + acctID, Kind: hostGapClaude,
					Line: "Claude credentials missing (" + aName + "): sign in to Claude"}
			case readinessCheckForgeLogin:
				provider, fhost, _ := strings.Cut(strings.ToLower(deref(entry.Target)), ":")
				proj, ref := deref(entry.Project), provider+"|"+fhost
				if proj == "" || !activeHostForge[hostID+"|"+proj+"|"+ref] {
					continue // only track forge targets configured on active project environments (matches Access)
				}
				gap = hostGap{Key: hostGapForge + "|" + proj + "|" + ref, Kind: hostGapForge, Project: proj, Ref: ref,
					Line: fmt.Sprintf("%s credentials missing for %s: sign in", readinessProviderLabel(provider), fhost)}
			default:
				continue
			}
			switch entry.State {
			case contract.ReadinessProbeStateFailed:
				gaps[hostID] = append(gaps[hostID], gap)
			case contract.ReadinessProbeStatePassed:
				passed[hostID+"|"+gap.Key] = true
			}
		}
	}

	// 5. The failed checks of the latest full readiness check of each bound project and host.
	// A project policy check is one Problem of the project, from the newest answer for each target on any host.
	evaluated := map[string]bool{}    // host|project: a finished check answered
	unknown := map[string]bool{}      // host|gap key: that check could not tell
	pipelineHeld := map[string]bool{} // cause of the project's Problem: nothing confirms it cleared
	for _, p := range slices.Sorted(maps.Keys(boundProjects)) {
		settings := projectSettingsOf(q, p)
		policy := map[string]contract.ReadinessCheck{} // by target: the newest ok or failed answer
		policyAt := map[string]int64{}
		unread := map[string]bool{} // targets some host could not read
		answered := false
		rows, err := q.db().ProjectHostPreparationLatest(q.ctx(), p)
		if err != nil {
			return err
		}
		for _, row := range rows {
			hostID := deref(row.HostID)
			if _, online := onlineHosts[hostID]; !online || row.Kind != "readiness" || !bound[hostID+"|"+p] ||
				len(row.ReadinessData) == 0 || now-row.CreatedAtMs >= projectReadinessDailyMs || // too old to say
				projectReadinessInputsChanged(recOf(readinessCommandProject(row)), settings) {
				continue
			}
			complete := true
			for _, c := range agentView[contract.Readiness](json.RawMessage(row.ReadinessData)).Checks {
				if c.ProjectPolicy() {
					if c.Status == contract.CheckStatusUnknown {
						unread[c.Target] = true
					} else if row.CreatedAtMs >= policyAt[c.Target] {
						policy[c.Target], policyAt[c.Target] = c, row.CreatedAtMs
					}
					continue
				}
				gap := hostGap{Key: strings.Join([]string{hostGapFull, p, c.Check, c.Target}, "|"), Kind: hostGapFull, Project: p}
				switch c.Status {
				case contract.CheckStatusFailed:
					gap.Line = readinessCheckLine(c)
					gaps[hostID] = append(gaps[hostID], gap)
					complete = complete && c.Check != "project-readiness" // the deadline: the other checks did not run
				case contract.CheckStatusUnknown:
					unknown[hostID+"|"+gap.Key] = true
				}
			}
			if complete {
				evaluated[hostID+"|"+p] = true
				answered = true
			}
		}
		var lines []string
		for _, target := range slices.Sorted(maps.Keys(policy)) {
			if c := policy[target]; c.Status == contract.CheckStatusFailed {
				lines = append(lines, deref(c.Reason)+" ("+target+")")
			}
		}
		cause := readinessPipelineCausePrefix + p
		for target := range unread {
			if _, known := policy[target]; !known {
				answered = false
			}
		}
		pipelineHeld[cause] = !answered
		if len(lines) > 0 {
			title := "Merge does not require a green pipeline"
			remedy := strings.Join(lines, "; ") + ". Require a successful, not skipped pipeline in the GitLab merge request settings."
			actor := "GitLab maintainer"
			add(Problem{
				Cause:       cause,
				Rule:        "readiness-project-pipeline",
				ProjectID:   p,
				Severity:    contract.ProblemSeverityNormal,
				RefreshText: true,
				RefreshData: true,
				Text:        fmt.Sprintf("%s (%s). %s · %s", title, p, actor, remedy),
				Data: readinessProblemData{
					ProjectID: p,
					Check:     "forge-pipeline",
					Readiness: readinessFinding{
						ID:     cause,
						Title:  title,
						Scope:  p,
						Remedy: remedy,
						Actor:  actor,
						Href:   "/projects/" + url.PathEscape(p),
						Label:  "Open " + p,
					},
				},
			})
		}
	}

	// A gap of the open Problem stays until something confirms it cleared: the host is offline, measuring again or
	// has not reported it, or its check is in flight.
	open, err := q.db().ProblemsOpenOfSource(q.ctx(), readinessProblemSource)
	if err != nil {
		return err
	}
	for _, row := range open {
		hostID, ok := strings.CutPrefix(row.Cause, readinessHostCausePrefix)
		if _, live := holders[hostID]; !ok || !live {
			continue
		}
		var data readinessProblemData
		if err := json.Unmarshal(row.Data, &data); err != nil {
			return err
		}
		for _, gap := range data.Gaps {
			key := hostID + "|" + gap.Key
			held := false
			switch gap.Kind {
			case hostGapWorktree:
				held = !passed[key] && (gap.Project == "" || activeHostCheckout[hostID+"|"+gap.Project+"|"+gap.Ref])
			case hostGapForge:
				held = !passed[key] && activeHostForge[hostID+"|"+gap.Project+"|"+gap.Ref]
			case hostGapClaude:
				held = !passed[key]
			case hostGapFull:
				held = bound[hostID+"|"+gap.Project] && (!evaluated[hostID+"|"+gap.Project] || unknown[key]) &&
					!strings.HasPrefix(gap.Key, hostGapFull+"|"+gap.Project+"|forge-pipeline|") // a host gap stored before
			}
			if held && !slices.ContainsFunc(gaps[hostID], func(g hostGap) bool { return g.Key == gap.Key }) {
				gaps[hostID] = append(gaps[hostID], gap)
			}
		}
	}

	for _, hostID := range slices.Sorted(maps.Keys(gaps)) {
		list := gaps[hostID]
		slices.SortFunc(list, func(a, b hostGap) int { return strings.Compare(a.Key, b.Key) })
		var lines []string
		for _, g := range list {
			line := g.Line
			if g.Project != "" {
				line = g.Project + ": " + line
			}
			lines = appendUnique(lines, line)
		}
		slices.Sort(lines)
		cause := readinessHostCausePrefix + hostID
		title := "Host is not ready"
		remedy := strings.Join(lines, "; ")
		actor := readinessHostAdmin(deref(obsByHost[hostID].Platform))
		add(Problem{
			Cause:       cause,
			Rule:        "readiness-host-gaps",
			Severity:    contract.ProblemSeverityNormal,
			RefreshText: true,
			RefreshData: true,
			Text:        fmt.Sprintf("%s (%s). %s · %s", title, hostID, actor, remedy),
			Data: readinessProblemData{
				HostID: hostID,
				Check:  "host-gaps",
				Gaps:   list,
				Readiness: readinessFinding{
					ID:     cause,
					Title:  title,
					Scope:  hostID,
					Remedy: remedy,
					Actor:  actor,
					Href:   "/hosts/" + url.PathEscape(hostID),
					Label:  "Open " + hostID,
				},
			},
		})
	}

	hold := func(open db.ProblemsOpenOfSourceRow) (*Problem, bool, error) {
		// A host's Problem already carries what it must keep; the account Problem waits while its host is offline.
		parts := strings.Split(open.Cause, ":")
		if len(parts) >= 4 && parts[2] == "no-quota-reading" {
			_, online := onlineHosts[parts[3]]
			return nil, !online, nil
		}
		if project, ok := strings.CutPrefix(open.Cause, readinessPipelineCausePrefix); ok {
			return nil, boundProjects[project] && pipelineHeld[open.Cause], nil
		}
		return nil, false, nil
	}
	cleared := func(string) bool { return true }
	return problemsSyncObserved(q, readinessProblemSource, current, hold, cleared)
}
