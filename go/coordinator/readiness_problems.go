package main

import (
	"context"
	"encoding/json"
	"errors"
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
	projectReadinessTool   = "project_readiness"

	readinessCheckWorktreeWrite = "worktree-write"
	readinessCheckForgeLogin    = "forge-login"
	readinessCheckClaudeLogin   = "claude-login"
	readinessCheckWebBuild      = "web-build"

	readinessCauseCheckoutMissing = "checkout-missing"
	readinessCausePnpmUnavailable = "pnpm-unavailable-in-sandbox"
	readinessHostCausePrefix      = "problem:readiness:host:"
	readinessProjectCausePrefix   = "problem:readiness:project:"
	readinessCommonCausePrefix    = "problem:readiness:common:"
	readinessPipelineCausePrefix  = "problem:readiness:forge-pipeline:"
)

// readinessPipelinePolicies folds the latest eligible full-readiness receipts for the current GitLab targets; rows hold
// the checks of the current settings only.
func readinessPipelinePolicies(in *readinessInputs, cfg runSettings, settings rawObject, rows []db.ProjectHostPreparationLatestRow) ([]readinessItem, bool) {
	if cfg.Execution == nil || !cfg.Execution.Forge {
		return nil, false
	}
	targets := map[string]readinessItem{}
	observed := map[string]int64{}
	var order []string
	for _, repo := range cfg.Repos {
		ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		if !ok || ref.Provider != "gitlab" {
			continue
		}
		target := mergeTarget(repo)
		if _, exists := targets[target]; exists {
			continue
		}
		i := readinessNew(contract.ProjectReadinessItemKindPolicy, "GitLab pipeline policy for "+ref.Host+"/"+ref.Slug, "")
		i.Next = "No current readiness check reported this policy"
		targets[target] = i
		order = append(order, target)
	}
	if len(targets) == 0 {
		return nil, false
	}
	bound := map[string]bool{} // host -> answered a current full readiness check
	only := balanceOnly(settings)
	for _, env := range cfg.Environments {
		if env.HostID != "" && placementHostAllowed(only, env.HostID) {
			bound[env.HostID] = false
		}
	}
	for _, row := range rows {
		host := deref(row.HostID)
		if _, ok := bound[host]; !ok || row.Kind != "readiness" || len(row.ReadinessData) == 0 ||
			in.now-row.CreatedAtMs >= projectReadinessDailyMs ||
			!slices.ContainsFunc(in.online, func(h projectSetupHost) bool { return h.id == host }) {
			continue
		}
		checks := readinessAnswers(row.ReadinessData).Checks
		if slices.ContainsFunc(checks, func(c contract.ReadinessCheck) bool { return c.Check == "project-readiness" }) {
			continue // the deadline prevented the checks from running
		}
		bound[host] = true
		reported := map[string]bool{}
		for _, c := range checks {
			if c.ProjectPolicy() {
				reported[c.Target] = true
			}
		}
		for _, target := range order {
			if !reported[target] {
				checks = append(checks, contract.ReadinessCheck{Check: contract.CheckForgePipeline, Target: target})
			}
		}
		for _, c := range checks {
			i, known := targets[c.Target]
			if !known || !c.ProjectPolicy() {
				continue
			}
			at := row.ObservedAtMs
			// Keep an explicit refusal. Otherwise a safe read must be newer than any unavailable reading.
			if i.State == itemRefused || c.Status != contract.CheckStatusFailed &&
				(at < observed[c.Target] || at == observed[c.Target] && c.Status == contract.CheckStatusOk) {
				continue
			}
			const test = "GitLab repository settings read"
			switch c.Status {
			case contract.CheckStatusFailed:
				readinessFail(&i, itemRefused, test, row.ObservedAtMs, "GitLab maintainer", "Require a successful pipeline and disallow skipped pipelines")
				i.Note = c.Reason
			case contract.CheckStatusOk:
				readinessProve(&i, test, row.ObservedAtMs)
				i.Note = nil
			default:
				if reported[c.Target] {
					readinessFail(&i, itemNoAnswer, test, at, "Fleet", "Repeats at the next readiness check")
					i.Note = optStr(firstString(deref(c.Reason), "GitLab pipeline merge policy unavailable"))
				} else {
					i = readinessNew(i.Kind, i.Label, "")
					i.Next = "The readiness check did not report this policy"
				}
			}
			targets[c.Target], observed[c.Target] = i, at
		}
	}
	held := slices.Contains(slices.Collect(maps.Values(bound)), false)
	items := make([]readinessItem, 0, len(order))
	for _, target := range order {
		i := targets[target]
		held = held || i.State != itemProven
		items = append(items, i)
	}
	return items, held
}

func readinessPipelineProblem(project string, lines []string) Problem {
	cause := readinessPipelineCausePrefix + project
	title := "Merge does not require a green pipeline"
	remedy := strings.Join(lines, "; ") + ". Require a successful, not skipped pipeline in the GitLab merge request settings."
	actor := "GitLab maintainer"
	return Problem{
		Cause: cause, Rule: "readiness-project-pipeline", ProjectID: project, Severity: contract.ProblemSeverityNormal,
		RefreshText: true, RefreshData: true,
		Text: fmt.Sprintf("%s (%s). %s · %s", title, project, actor, remedy),
		Data: readinessProblemData{
			ProjectID: project, Check: contract.CheckForgePipeline,
			Readiness: readinessFinding{ID: cause, Title: title, Scope: project, Remedy: remedy, Actor: actor,
				Href: "/projects/" + url.PathEscape(project) + "?facet=setup", Label: "Open " + project},
		},
	}
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "host-project-drains", time.Minute, a.reconcileHostProjectDrains)
		every(ctx, readinessProblemSource, time.Minute, func(ctx context.Context) error {
			retryErr := a.retryUnknownForgeReadiness(ctx) // reported with the pass, holds up nothing below
			if err := a.recheckDailyReadiness(ctx); err != nil {
				return errors.Join(retryErr, err)
			}
			err := a.store.Write(ctx, nil, nil, func(q *Request) error {
				if err := syncReadinessProblems(q, nowMs()); err != nil {
					return err
				}
				return reconcilePendingProjectPreparations(q)
			})
			if err == nil {
				a.readinessPassAt.Store(nowMs())
			}
			return errors.Join(retryErr, err)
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

// hostGap is one thing a Problem lists as missing. All gaps of a Problem stay until something confirms them cleared.
type hostGap struct {
	Key     string `json:"key"` // identifies the gap across syncs
	Kind    string `json:"kind"`
	Project string `json:"project,omitempty"`
	Line    string `json:"line"`
}

const (
	hostGapSignin = "signin" // known from the account records on every sync
	hostGapClaude = "claude"
)

func hostSandboxWriteProof(p *contract.AntigravitySandboxProbe) *contract.SandboxWriteProof {
	if p == nil {
		return nil
	}
	switch p.ProbeState() {
	case contract.ReadinessProbeStateNotMeasured, contract.ReadinessProbeStateUnknown:
		out := &contract.SandboxWriteProof{State: string(p.ProbeState()), Detail: p.Detail}
		if attempt := p.CheckedAtMs(); attempt > 0 {
			out.MeasuredAt = &attempt
		}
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

// hostWebBuildState reports the offline web-build readiness entry for (project, checkout, harness).
// Returns ("", nil) when the host has not reported a matching web-build entry.
func hostWebBuildState(entries []contract.HostReadinessEntry, project, checkout, harness string) (contract.ReadinessProbeState, *contract.HostReadinessEntry) {
	for _, e := range entries {
		if e.Check != readinessCheckWebBuild {
			continue
		}
		ep := deref(e.Project)
		et := deref(e.Target)
		eh := deref(e.Harness)
		if ep != "" && ep != project {
			continue
		}
		if et != "" && et != checkout {
			continue
		}
		if eh != "" && eh != harness {
			continue
		}
		return e.State, &e
	}
	return "", nil
}

// webBuildWorkspaceTarget formats the per-workspace web-build readiness target key
// matching observeWebBuildEntries in go/executor/readiness_poll.go.
func webBuildWorkspaceTarget(sessionID, workspaceKey string) string {
	if sessionID == "" {
		return ""
	}
	if workspaceKey != "" {
		return "workspace:" + sessionID + "/" + contract.WorkspaceDirectory(workspaceKey)
	}
	return "workspace:" + sessionID
}

// hostWebBuildWorkspaceReady reports whether the host reported a passed web-build entry
// for this exact (project, sessionID, workspaceKey, harness) workspace.
func hostWebBuildWorkspaceReady(entries []contract.HostReadinessEntry, project, sessionID, workspaceKey, harness string) bool {
	target := webBuildWorkspaceTarget(sessionID, workspaceKey)
	if target == "" {
		return false
	}
	state, _ := hostWebBuildState(entries, project, target, harness)
	return state == contract.ReadinessProbeStatePassed
}

// anyWebBuildReady reports whether at least one currently online candidate host in order has a
// confirmed passed web-build entry for (project, checkout, harness), so an unverified/older host
// does not beat an online proven host, while an offline host's stale entry never blocks an online one.
func anyWebBuildReady(a *App, k *dispatchContext, order []string, cos []projectEnvironment, project, harness string, now int64) bool {
	if k == nil || project == "" || harness == "" {
		return false
	}
	for _, hid := range order {
		if k.hosts[hid].ID == "" || !k.hostOnline(a, hid, now) {
			continue
		}
		for _, co := range cos {
			if co.HostID != hid || co.CheckoutPath == "" {
				continue
			}
			if state, _ := hostWebBuildState(k.readiness[hid], project, co.CheckoutPath, harness); state == contract.ReadinessProbeStatePassed {
				return true
			}
		}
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

	// 2. A Claude login a host reports as failed: the account's state on that host, of no one project.
	passed := map[string]bool{} // host|gap key: confirmed cleared
	for hostID, o := range onlineHosts {
		for _, entry := range o.Readiness {
			if entry.Check != readinessCheckClaudeLogin {
				continue
			}
			acctID := deref(entry.Account)
			aName := firstString(bindingAccountName[hostID+"|"+acctID], accountNameByID[acctID], acctID)
			gap := hostGap{Key: hostGapClaude + "|" + acctID, Kind: hostGapClaude,
				Line: "Claude credentials missing (" + aName + "): sign in to Claude"}
			switch entry.State {
			case contract.ReadinessProbeStateFailed:
				gaps[hostID] = append(gaps[hostID], gap)
			case contract.ReadinessProbeStatePassed:
				passed[hostID+"|"+gap.Key] = true
			}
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
			if gap.Kind == hostGapClaude && !passed[hostID+"|"+gap.Key] &&
				!slices.ContainsFunc(gaps[hostID], func(g hostGap) bool { return g.Key == gap.Key }) {
				gaps[hostID] = append(gaps[hostID], gap)
			}
		}
	}

	// 4. Projects that are not ready, as projectReadinessOf answers.
	projectProblems, pipelineHeld, err := projectReadinessProblems(q, now)
	if err != nil {
		return err
	}
	for _, p := range projectProblems {
		add(p)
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
		title := "Account sign-in needed"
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
			return nil, pipelineHeld[project], nil
		}
		return nil, false, nil
	}
	return problemsSyncObserved(q, readinessProblemSource, current, hold)
}
