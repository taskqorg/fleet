package main

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strings"

	"fleet/contract"
)

type projectSetupHost struct {
	id, holder     string
	browser        []contract.BrowserTargetObservation
	active         []string
	capabilities   []string
	connections    []string
	seen           int64
	readinessSince int64
}

func projectSetupHosts(q *Request, now int64) ([]projectSetupHost, error) {
	return unscoped(q, func() ([]projectSetupHost, error) {
		rows, err := q.db().HostObservations(q.ctx())
		if err != nil {
			return nil, err
		}
		out := make([]projectSetupHost, 0, len(rows))
		for _, row := range rows {
			seen := int64(q.app.effectiveHostSeen(row.ID, float64(timeMs(row.LastSeenAt))))
			if seen == 0 || now-seen >= hostStaleMs {
				continue
			}
			var p hostPollObservationPayload
			if err := json.Unmarshal(row.Payload, &p); err != nil {
				return nil, err
			}
			if p.ReadinessSince == 0 {
				p.ReadinessSince = p.OnlineSince // observation written before the readiness timestamp was introduced
			}
			out = append(out, projectSetupHost{id: row.ID, holder: deref(row.Holder), browser: p.BrowserTargets,
				active: valueOr(p.ActiveExecutions), capabilities: valueOr(p.Capabilities), connections: valueOr(p.GitConnections), seen: seen, readinessSince: p.ReadinessSince})
		}
		return out, nil
	})
}

func sanitizeBrowserTargets(observations []contract.BrowserTargetObservation, active []string, now int64) []contract.BrowserTargetObservation {
	var out []contract.BrowserTargetObservation
	for _, v := range observations {
		digest, err := hex.DecodeString(v.Generation)
		if !idPattern.MatchString(v.ProjectId) || !idPattern.MatchString(v.TargetId) || err != nil || len(digest) != 32 ||
			v.StartedAt <= 0 || v.CheckedAt < v.StartedAt || v.CheckedAt > now ||
			(active != nil && now-v.StartedAt >= contract.SiteAccessEvidenceAge.Milliseconds() && (v.ExecutionId == nil || !slices.Contains(active, *v.ExecutionId))) {
			continue
		}
		v.VerifiedPaths = sanitizeVerifiedPaths(v)
		switch v.ReasonCode {
		case "verified", "runtime_unavailable", "auth_rejected", "identity_mismatch", "unexpected_status", "probe_failed":
			out = append(out, v)
		}
	}
	return out
}

// maxSiteProofPaths bounds the loaded pages one observation carries (the executor reports at most as many).
const maxSiteProofPaths = 64

// sanitizeVerifiedPaths: an observation's loaded pages without the malformed ones, at most maxSiteProofPaths. A
// dropped page only removes proof (a task that requested it goes to a person); the rest of the observation stays.
func sanitizeVerifiedPaths(v contract.BrowserTargetObservation) []string {
	var kept []string
	dropped := 0
	for _, p := range v.VerifiedPaths {
		if !strings.HasPrefix(p, "/") || len(p) > 512 || strings.ContainsAny(p, "?#\x00\n\r") ||
			slices.Contains(kept, p) || len(kept) >= maxSiteProofPaths {
			dropped++
			continue
		}
		kept = append(kept, p)
	}
	if dropped != 0 {
		log.Printf("site proof %s/%s run %s: dropped %d of %d loaded pages (malformed, repeated or over %d)",
			v.ProjectId, v.TargetId, deref(v.ExecutionId), dropped, len(v.VerifiedPaths), maxSiteProofPaths)
	}
	return kept
}

// A host can have more than one poll in flight. Keep the newest check per target and run
// even when an earlier poll's request reaches the coordinator late.
func mergeBrowserTargets(prior, current []contract.BrowserTargetObservation, active []string, now int64) []contract.BrowserTargetObservation {
	type key struct{ project, target, execution string }
	byTarget := map[key]contract.BrowserTargetObservation{}
	for _, group := range [][]contract.BrowserTargetObservation{sanitizeBrowserTargets(prior, active, now), current} {
		for _, report := range group {
			k := key{report.ProjectId, report.TargetId, deref(report.ExecutionId)}
			if previous, ok := byTarget[k]; !ok || newerSiteProbe(report, previous) {
				byTarget[k] = report
			}
		}
	}
	out := slices.Collect(maps.Values(byTarget))
	slices.SortFunc(out, func(a, b contract.BrowserTargetObservation) int {
		return cmp.Or(cmp.Compare(a.ProjectId, b.ProjectId), cmp.Compare(a.TargetId, b.TargetId),
			cmp.Compare(deref(a.ExecutionId), deref(b.ExecutionId)))
	})
	return out
}

// newerSiteProbe: a later probe or check; for the same check, the report listing more loaded pages (a run's
// verified paths only grow on the host).
func newerSiteProbe(a, b contract.BrowserTargetObservation) bool {
	return a.StartedAt > b.StartedAt || (a.StartedAt == b.StartedAt &&
		(a.CheckedAt > b.CheckedAt || (a.CheckedAt == b.CheckedAt && len(a.VerifiedPaths) > len(b.VerifiedPaths))))
}

func newestSiteObservation(host projectSetupHost, pid, target, generation, executionID string, now int64) *contract.BrowserTargetObservation {
	var latest *contract.BrowserTargetObservation
	for i := range host.browser {
		check := &host.browser[i]
		if check.ProjectId != pid || check.TargetId != target || check.Generation != generation ||
			check.StartedAt <= 0 || check.CheckedAt < check.StartedAt || check.CheckedAt > now ||
			(executionID == "" && now-check.StartedAt >= contract.SiteAccessEvidenceAge.Milliseconds()) ||
			(executionID != "" && deref(check.ExecutionId) != executionID) {
			continue
		}
		// A late result of an older check cannot replace a newer check on that host.
		if latest == nil || newerSiteProbe(*check, *latest) {
			latest = check
		}
	}
	return latest
}

func projectSiteTarget(pid string, target contract.AgentSiteTarget, grant siteGrantStatus, hosts []projectSetupHost, now int64) contract.ProjectSiteAccessTarget {
	out := contract.ProjectSiteAccessTarget{TargetId: target.Id, Origin: target.Origin, Scope: target.Scope, Roles: target.Roles,
		AuthKind: target.AuthKind, ExpectedIdentity: target.ExpectedIdentity, ExpiresAt: grant.expiresAt}
	set := func(state contract.ProjectSetupCheckState, reason, action string) contract.ProjectSiteAccessTarget {
		out.State, out.ReasonCode, out.NextAction = state, reason, optStr(action)
		return out
	}
	switch grant.reason {
	case "grant_missing":
		return set(contract.ProjectSetupCheckStateMissing, grant.reason, "configure")
	case "credential_expired", "credential_unavailable":
		return set(contract.ProjectSetupCheckStateBlocked, grant.reason, "rotate_credential")
	case "":
	default:
		return set(contract.ProjectSetupCheckStateBlocked, grant.reason, "configure")
	}

	var ready, failed *contract.BrowserTargetObservation
	for _, host := range hosts {
		check := newestSiteObservation(host, pid, target.Id, grant.generation, "", now)
		if check == nil {
			continue
		}
		if check.ReasonCode == "verified" {
			if ready == nil || check.CheckedAt > ready.CheckedAt {
				ready = check
			}
		} else if failed == nil || check.CheckedAt > failed.CheckedAt {
			failed = check
		}
	}
	if ready != nil {
		out.ObservedIdentity, out.CheckedAt = target.ExpectedIdentity, &ready.CheckedAt
		return set(contract.ProjectSetupCheckStateReady, "verified", "use_project_browser")
	}
	if failed != nil {
		out.CheckedAt = &failed.CheckedAt
		action := "recheck"
		if failed.ReasonCode == "auth_rejected" {
			action = "rotate_credential"
		}
		return set(contract.ProjectSetupCheckStateBlocked, failed.ReasonCode, action)
	}
	return set(contract.ProjectSetupCheckStateUnknown, "target_unverified", "recheck")
}

func projectSiteSetup(q *Request, pid string, project siteAccessProject, hosts []projectSetupHost, now int64) contract.ProjectSiteAccess {
	out := contract.ProjectSiteAccess{Targets: []contract.ProjectSiteAccessTarget{}}
	agent := strings.TrimPrefix(q.agent, "execution:")
	var caller *contract.ProjectSiteAccessCaller
	if agent != q.agent && agent != "" {
		caller = &contract.ProjectSiteAccessCaller{Availability: contract.ProjectSiteAccessAvailabilityUnknown, ReasonCode: "applicability_unknown"}
		out.ForCaller = caller
	}
	config := project.Config
	var run agentExecution
	if caller != nil {
		run, _ = getExecution(q, agent)
		if ambientSiteAccess(pid, config) == nil && run.SiteBinding != nil && run.SiteBinding.Capture && run.SiteBinding.Target != nil &&
			run.ProjectID == pid && !legacySiteRetired(secretDir(), pid) {
			var targets []contract.AgentSiteTarget
			if config != nil {
				targets = slices.Clip(config.Targets)
			}
			config = &contract.AgentSiteAccess{Mode: contract.AgentSiteAccessModeWeb, Targets: append(targets, *run.SiteBinding.Target)}
		}
	}
	if config == nil || len(config.Targets) == 0 && ambientSiteAccess(pid, config) == nil {
		return out
	}
	out.Mode = &config.Mode
	if config.Mode == contract.AgentSiteAccessModeNotAWebApp {
		if caller != nil {
			caller.Availability, caller.ReasonCode = contract.ProjectSiteAccessAvailabilityNotApplicable, "not_a_web_app"
		}
		return out
	}
	if len(config.Targets) == 0 {
		if caller != nil {
			caller.Availability, caller.ReasonCode, caller.NextAction = contract.ProjectSiteAccessAvailabilityUnavailable, "target_missing", ptr("configure")
		}
		return out
	}

	eligible := make([]projectSetupHost, 0, len(hosts))
	for _, h := range hosts {
		if project.hostEligible(h.id) && managedSiteHolder(q, h.holder) &&
			contract.HasCapability(h.capabilities, string(contract.CapabilityAgentSiteAccessV1)) {
			eligible = append(eligible, h)
		}
	}
	var runTarget *contract.AgentSiteTarget
	if caller != nil {
		caller.ReasonCode = "run_not_active"
		if run.ID != "" {
			var role string
			runTarget, role, caller.ReasonCode, _ = siteTargetForRun(q, pid, project, run)
			caller.Role = optStr(role)
		}
		caller.Availability = contract.ProjectSiteAccessAvailabilityUnavailable
	}
	for _, target := range config.Targets {
		grant := project.runGrant(q, pid, target, now)
		view := projectSiteTarget(pid, target, grant, eligible, now)
		if grant.reason == "" && (project.Execution == nil || !slices.Contains(project.Execution.Tools, "browser") || len(project.Environments) == 0) {
			view.State, view.ReasonCode, view.NextAction = contract.ProjectSetupCheckStateMissing, "browser_environment_missing", ptr("configure")
		}
		out.Targets = append(out.Targets, view)
		if runTarget != nil && target.Id == runTarget.Id {
			projectSiteCaller(caller, pid, view, grant, eligible, run, now)
		}
	}
	return out
}

func projectSiteCaller(caller *contract.ProjectSiteAccessCaller, pid string, view contract.ProjectSiteAccessTarget, grant siteGrantStatus,
	hosts []projectSetupHost, run agentExecution, now int64) {
	caller.TargetId = &view.TargetId
	if siteGrantForRun(run, grant).reason == "grant_changed" {
		caller.ReasonCode = "grant_changed"
		return
	}
	if view.State == contract.ProjectSetupCheckStateMissing || grant.reason != "" {
		caller.ReasonCode, caller.NextAction = view.ReasonCode, view.NextAction
		return
	}
	for _, host := range hosts {
		if host.id != deref(run.HostID) {
			continue
		}
		newest := newestSiteObservation(host, pid, view.TargetId, grant.generation, "", now)
		launch := newestSiteObservation(host, pid, view.TargetId, grant.generation, run.ID, now)
		if newest != nil && newest.ReasonCode != "verified" {
			caller.ReasonCode, caller.NextAction = newest.ReasonCode, ptr("recheck")
			return
		}
		if newest != nil && launch != nil && launch.ReasonCode == "verified" && slices.Contains(host.active, run.ID) {
			caller.Availability = contract.ProjectSiteAccessAvailabilityAvailable
			caller.ReasonCode, caller.NextAction = "verified", ptr("use_project_browser")
			return
		}
		caller.Availability = contract.ProjectSiteAccessAvailabilityUnknown
		caller.ReasonCode, caller.NextAction = "run_browser_unverified", ptr("recheck")
		return
	}
	caller.ReasonCode, caller.NextAction = "host_unverified", ptr("use_eligible_host")
}

func readProjectSetup(q *Request, pid string, settings rawObject) (contract.ProjectSetup, contract.ProjectSiteAccess, error) {
	in, err := readReadinessInputs(q, nowMs())
	if err != nil {
		return contract.ProjectSetup{}, contract.ProjectSiteAccess{}, err
	}
	return projectSetupOf(q, in, pid, settings)
}

// projectSetupOf: the judgement of one project. It writes nothing, so each repeated read in it is answered once.
func projectSetupOf(q *Request, in *readinessInputs, pid string, settings rawObject) (contract.ProjectSetup, contract.ProjectSiteAccess, error) {
	r, err := memoStill(q, memoStatements, func(q *Request) (readinessReport, error) { return projectReadinessOf(q, in, pid, settings) })
	return r.setup, r.access, err
}

func attachProjectSetup(q *Request, id string, context rawObject) error {
	setup, access, err := readProjectSetup(q, id, recOf(context["settings"]))
	context["setup"], context["siteAccess"] = jsonBytes(setup), jsonBytes(access)
	return err
}
