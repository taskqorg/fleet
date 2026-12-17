package main

import (
	"encoding/json"
	"slices"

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
	target, reason := selectRequestedSiteTarget(p.Config, p.Roles, projectID, "worker", rawText(p.Roles["worker"]), "write", id)
	if target == nil {
		return fail(409, "Site target unavailable: "+siteTargetReasonText(reason))
	}
	if captureTarget(projectID, *target) {
		// Decision 1B: the capture target is reached only by a session that names it itself.
		return fail(409, "Site target unavailable: the capture target is selected by a session, not a task")
	}
	return nil
}

// setTaskSiteTarget stores (or, with "", clears) the task's site target and moves the task's open sessions with it,
// so a continuation or recovery turn of an existing session reads the current target. Reviewers are never bound.
func setTaskSiteTarget(q *Request, t db.Task, id string) error {
	old := taskSiteTargetOf(t.CompletionRequirements)
	if err := q.db().TaskSetSiteTarget(q.ctx(), db.TaskSetSiteTargetParams{TaskID: t.ID, SiteTargetID: id}); err != nil {
		return err
	}
	if id == "" {
		if old == "" {
			return nil
		}
		return q.db().TaskSessionsUnbindSiteTarget(q.ctx(), db.TaskSessionsUnbindSiteTargetParams{TaskID: &t.ID, SiteTargetID: old})
	}
	settings, err := projectSettingsByID(q, deref(t.ProjectID))
	if err != nil {
		return err
	}
	target := agentView[siteAccessProject](settings).target(id)
	if target == nil {
		return nil
	}
	roles := slices.DeleteFunc(slices.Clone(target.Roles), func(r string) bool { return r == "reviewer" })
	if old != "" {
		if err := q.db().TaskSessionsUnbindSiteTarget(q.ctx(), db.TaskSessionsUnbindSiteTargetParams{TaskID: &t.ID, SiteTargetID: old}); err != nil {
			return err
		}
	}
	return q.db().TaskSessionsBindSiteTarget(q.ctx(), db.TaskSessionsBindSiteTargetParams{TaskID: &t.ID, SiteTargetID: id, Roles: roles})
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
	if p := agentView[siteAccessProject](settings); p.target(id) == nil || !contains(p.target(id).Roles, role) ||
		captureTarget(projectID, *p.target(id)) {
		return ""
	}
	return id
}
