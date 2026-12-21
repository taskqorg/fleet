package main

import (
	"fleet/contract"
	"fleet/coordinator/db"
)

const awaitingSiteProof = "awaiting browser-session proof (verified identity on the run's site target)"

// siteSessionProven: whether a run that needed a site check holds the proof automatic acceptance requires.
// The proof is the host's observation for that execution on a declared target: reason "verified" (the whoami
// readback of the target's expected identity) and the grant generation the grant holds now, so a grant or
// target changed since the run no longer proves. browserCalls >= 1 shows the run's browser completed a call on
// the target: the launch probe alone (a worker that never opened the browser) is not a check. The target is the one the run resolved (the host reports it),
// never the session override alone. current returns a target's present grant generation, "" when it has none.
func siteSessionProven(observations []contract.BrowserTargetObservation, projectID, executionID string,
	targets []contract.AgentSiteTarget, current func(contract.AgentSiteTarget) string) bool {
	if executionID == "" {
		return false
	}
	for _, o := range observations {
		if o.ProjectId != projectID || deref(o.ExecutionId) != executionID || o.ReasonCode != "verified" || o.Generation == "" || o.BrowserCalls == nil || *o.BrowserCalls < 1 {
			continue
		}
		for _, target := range targets {
			if target.Id == o.TargetId && deref(target.ExpectedIdentity) != "" && current(target) == o.Generation {
				return true
			}
		}
	}
	return false
}

// taskSiteProofMissing: the task needs a site check and the run holds no browser-session proof.
// The host observation is retained for contract.SiteAccessEvidenceAge after a run, so a later look reads missing.
func taskSiteProofMissing(q *Request, t db.Task, runID string) (bool, error) {
	projectID := deref(t.ProjectID)
	if projectID == "" {
		return false, nil
	}
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		return false, err
	}
	sites, _ := jsonAs[*contract.AgentSiteAccess](settings["agentSiteAccess"])
	if !taskBrowserNeed(t, sites) {
		return false, nil
	}
	var targets []contract.AgentSiteTarget
	if sites != nil {
		targets = sites.Targets
	}
	roles, _ := jsonAs[rawObject](settings["roles"])
	now := nowMs()
	hosts, err := projectSetupHosts(q, now)
	if err != nil {
		return false, err
	}
	current := func(target contract.AgentSiteTarget) string {
		return readSiteAccessGrant(secretDir(), projectID, target, roles, now).generation
	}
	for _, h := range hosts {
		if siteSessionProven(h.browser, projectID, runID, targets, current) {
			return false, nil
		}
	}
	return true, nil
}
