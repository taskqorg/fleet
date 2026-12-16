package main

import (
	"encoding/json"

	"fleet/coordinator/db"
)

// A task may name the project site target its runs use (completionRequirements.siteTargetId). Every session
// Fleet starts for the task, first start, recovery or continuation, carries it (see taskSiteTargetFor).

// taskSiteTargetOf: the site target a task's completion requirements name, "" when none.
func taskSiteTargetOf(requirements json.RawMessage) string {
	var r struct {
		SiteTargetID string `json:"siteTargetId"`
	}
	_ = json.Unmarshal(requirements, &r)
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
	if target, reason := selectRequestedSiteTarget(p.Config, p.Roles, projectID, "worker", rawText(p.Roles["worker"]), "write", id); target == nil {
		return fail(409, "Site target unavailable: "+siteTargetReasonText(reason))
	}
	return nil
}

// setTaskSiteTarget stores (or, with "", clears) the task's site target.
func setTaskSiteTarget(q *Request, taskID, id string) error {
	return q.db().TaskSetSiteTarget(q.ctx(), db.TaskSetSiteTargetParams{TaskID: taskID, SiteTargetID: id})
}

// taskSiteTargetFor: the target a session started for the task takes when the call names none. Only the roles
// the target lists get it, so a reviewer or designer on the same task is untouched.
func taskSiteTargetFor(q *Request, taskID, projectID, role string) string {
	if taskID == "" || role == "" || role == "reviewer" {
		return ""
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return ""
	}
	id := taskSiteTargetOf(t.CompletionRequirements)
	if id == "" {
		return ""
	}
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		return ""
	}
	if p := agentView[siteAccessProject](settings); p.target(id) == nil || !contains(p.target(id).Roles, role) {
		return ""
	}
	return id
}
