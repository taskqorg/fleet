package main

import (
	"errors"

	"fleet/contract"
	"fleet/coordinator/db"
)

const awaitingSiteProof = "awaiting browser-session proof (verified identity on the run's site target)"

// siteSessionProven: whether a run that needed a site check holds the proof automatic acceptance requires.
// The proof is the host's observation for that execution on its target: the grant generation and a verified
// whoami readback of the target's expected identity (reason "verified"). A target with no expected identity
// cannot prove who the agent was, so it never proves. Zero verified surfaces means not proven.
func siteSessionProven(observations []contract.BrowserTargetObservation, projectID, targetID, executionID string, expected *string) bool {
	if targetID == "" || executionID == "" || deref(expected) == "" {
		return false
	}
	for _, o := range observations {
		if o.ProjectId == projectID && o.TargetId == targetID && deref(o.ExecutionId) == executionID &&
			o.ReasonCode == "verified" && o.Generation != "" {
			return true
		}
	}
	return false
}

// taskSiteProofMissing: the task needs a site check and run holds no browser-session proof.
// The host observation is retained for contract.SiteAccessEvidenceAge after a run, so a later look reads missing.
func taskSiteProofMissing(q *Request, t db.Task, runID string, sessionID *string) (bool, error) {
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
	var targetID string
	if s, err := sessionByID(q, deref(sessionID)); err == nil {
		targetID = s.SiteTargetID
	} else if !errors.Is(err, errNotFound) {
		return false, err
	}
	var expected *string
	if sites != nil {
		for _, target := range sites.Targets {
			if target.Id == targetID {
				expected = target.ExpectedIdentity
			}
		}
	}
	hosts, err := projectSetupHosts(q, nowMs())
	if err != nil {
		return false, err
	}
	for _, h := range hosts {
		if siteSessionProven(h.browser, projectID, targetID, runID, expected) {
			return false, nil
		}
	}
	return true, nil
}
