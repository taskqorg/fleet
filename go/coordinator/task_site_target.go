package main

import (
	"encoding/json"

	"fleet/contract"
	"fleet/coordinator/db"
)

// taskSiteTargetOf: the site target a task's completion requirements name, "" when none.
func taskSiteTargetOf(requirements json.RawMessage) string {
	cr, err := normalizeCompletionRequirements(requirements)
	if err != nil {
		return ""
	}
	var r struct {
		SiteTargetID string `json:"siteTargetId"`
	}
	_ = json.Unmarshal(cr, &r)
	return r.SiteTargetID
}

// checkTaskSiteTarget refuses an id the project does not declare, or one the project's worker role may not use.
func checkTaskSiteTarget(q *Request, projectID, id string) error {
	if projectID == "" {
		return fail(400, "A site target needs a task in a project")
	}
	if !idPattern.MatchString(id) {
		return fail(400, "Expected site target id")
	}
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		return err
	}
	p := agentView[siteAccessProject](settings)
	target, reason := selectRequestedSiteTarget(p.Config, p.Roles, projectID, "worker", rawText(p.Roles["worker"]), "write", id)
	if target == nil {
		return fail(409, "Site target unavailable: "+siteTargetReasonText(reason))
	}
	if explicitSessionSiteTarget(p.Config, projectID, *target) {
		return fail(409, "Site target unavailable: start a session that explicitly names this target")
	}
	return nil
}

// setTaskSiteTarget stores (or, with "", clears) the task's site target. Sessions are not rewritten: each later run
// reads the task when it is queued (runSiteTarget), and a run already queued keeps the target it was bound to.
func setTaskSiteTarget(q *Request, t db.Task, id string) error {
	return q.db().TaskSetSiteTarget(q.ctx(), db.TaskSetSiteTargetParams{TaskID: t.ID, SiteTargetID: id})
}

// runSiteTarget: the target a new run of the session is bound to. The task's target wins for a role it lists, so
// first start, recovery and continuation (also of a restored session) follow the task; otherwise the session's
// own request. fromTask marks the task as the source, which never reaches the capture target (decision 1B).
func runSiteTarget(q *Request, s agentSession) (id string, fromTask bool) {
	if s.ReviewChoice == "" && !s.ReviewPending {
		if id := taskSiteTargetFor(q, s.TaskID, s.ProjectID, s.Role); id != "" {
			return id, true
		}
	}
	return s.SiteTargetID, false
}

// taskNamedSiteTarget reads the task's selection before testing a run's eligibility.
func taskNamedSiteTarget(q *Request, taskID string) string {
	if taskID == "" {
		return ""
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return ""
	}
	return taskSiteTargetOf(t.CompletionRequirements)
}

// taskSiteTargetFor only inherits the task's selection for a role listed on the target.
func taskSiteTargetFor(q *Request, taskID, projectID, role string) string {
	if role == "" || role == "reviewer" {
		return ""
	}
	id := taskNamedSiteTarget(q, taskID)
	if id == "" {
		return ""
	}
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		return ""
	}
	if p := agentView[siteAccessProject](settings); p.target(id) == nil || !contains(p.target(id).Roles, role) ||
		explicitSessionSiteTarget(p.Config, projectID, *p.target(id)) {
		return ""
	}
	return id
}

// A present binding with no target records that the run selected no site. The execution's
// project snapshot can be refreshed by dispatch independently of this binding.
type runSiteBinding struct {
	Target     *contract.AgentSiteTarget `json:"target,omitempty"`
	Generation string                    `json:"generation,omitempty"`
	Capture    bool                      `json:"capture,omitempty"`
}

func freezeRunSiteBinding(q *Request, e *agentExecution, s agentSession) {
	// A picked reviewer gets its profile only at placement: leave its binding unfrozen, so siteTargetForRun
	// resolves it against the run's frozen snapshot with the profile placement chose.
	profile, ok := profileOf(e.AgentConfig)
	if !ok || profile.ID == "" {
		return
	}
	project := frozenSiteProject(q, e.ProjectSnapshot)
	config := project.sessionSiteAccess(s.ProjectID, s.SiteTargetID, s.Role)
	target, _ := selectSiteTarget(config, project.Roles, s.ProjectID, s.Role, profile.ID, s.Access, e.SiteTargetID)
	e.SiteBinding = &runSiteBinding{Target: target}
	if target != nil {
		e.SiteBinding.Generation = project.runGrant(q, s.ProjectID, *target, nowMs()).generation
		policy := screenshotPolicy(s.ProjectID, project.Config)
		selectedCapture := policy.Capture == "managed-task" && policy.Target == target.Id && policy.Origin == target.Origin
		e.SiteBinding.Capture = s.SiteTargetID == target.Id && (fleetCaptureSite(s.ProjectID, *target) || selectedCapture) &&
			s.Branch != nil && fleetCaptureSession(s.TaskID, s.Access, *s.Branch, q.peopleSnapshot().person(s.DirectedBy))
	}
}

func siteAccessBlockedText(reason string) string {
	return "blocked: site access unavailable (" + reason + ")"
}

// runSiteAccessBlocked: why a run that had a site binding no longer holds it ("" while it still does, or when it
// had none). It re-reads the binding as the browser fence does for a live run, against the current project and grant.
func runSiteAccessBlocked(q *Request, id string) string {
	e, err := executionMaybe(q, id)
	if err != nil || e == nil || e.SessionID == "" || e.ProjectID == "" || deref(e.HostID) == "" {
		return ""
	}
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil || s == nil {
		return ""
	}
	explicit := firstString(e.SiteTargetID, s.SiteTargetID) != ""
	if !explicit && e.SiteBinding != nil && e.SiteBinding.Generation == "" {
		return ""
	}
	settings, err := projectSettingsByID(q, e.ProjectID)
	if err != nil {
		return ""
	}
	project := agentView[siteAccessProject](settings)
	live := *e
	live.State, live.StopRequested, live.TaskStopRequested = "running", nil, nil // judge the binding, not the ending
	target, _, reason, _ := siteTargetForRun(q, e.ProjectID, project, live)
	if target == nil {
		if !explicit && e.SiteBinding == nil {
			return ""
		}
		return reason
	}
	return siteGrantForRun(live, project.runGrant(q, e.ProjectID, *target, nowMs())).reason
}
