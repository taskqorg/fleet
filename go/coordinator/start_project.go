package main

import (
	"encoding/json"
	"slices"

	"fleet/contract"
)

// The project definition a run starts under (T-FLT-1132, task-lifecycle.md "Current project definition").
//
// A run that no host has started reads the project as it is now: environments, placement, forge, roles and checkout
// roots. Its enqueue froze the revision current then (agentTurn); when the project is saved before a host takes the
// start, the frozen revision is replaced, never used. This file is the one owner of that rule, and every path that can
// bring an unstarted run to a host goes through it:
//
//   - a queued run, before placement (dispatchOne → adoptCurrentProject);
//   - a placed start no host has taken, in the dispatch sweep (replaceUnhandedStart → takeBackStaleStart) and in the
//     host's poll and long poll (pollReadyCommand → takeBackStaleStart): the start goes back to the queue on the same
//     execution, and the queued path above places it again under the current revision.
//
// Kept on purpose: a pipeline run or a trial keeps the definition it was frozen with, and a run a host has taken keeps
// the revision it started with. The task's retained work and branch are not touched: only the definition is.

// followsCurrentProject: the run starts under the project's current revision.
func followsCurrentProject(e *dispatchExecution) bool {
	return deref(e.projectID()) != "" && e.PipelineRunID == nil && deref(e.ExperimentID) == ""
}

// currentProjectOf reads the project as it is now and reports whether the run froze another revision.
func currentProjectOf(q *Request, e *dispatchExecution) (json.RawMessage, projectSnapshot, bool, error) {
	var now, was projectSnapshot
	cur, err := projectSnapshotOf(q, deref(e.projectID())) // with its effective roles (role_defaults.go), as at enqueue
	if err != nil {
		return nil, now, false, err
	}
	raw := json.RawMessage(jsonBytes(cur))
	if err := lenientDecode(raw, &now); err != nil {
		return nil, now, false, err
	}
	if jsonGiven(e.ProjectSnapshot) {
		_ = lenientDecode(e.ProjectSnapshot, &was)
		if string(was.Revision) == string(now.Revision) && string(was.ContentSha) == string(now.ContentSha) {
			return raw, now, false, nil
		}
	}
	return raw, now, true, nil
}

// pipelineSession: the run belongs to a pipeline run's session, which keeps its frozen definition.
func pipelineSession(q *Request, e *dispatchExecution) (bool, error) {
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil {
		return false, err
	}
	return deref(s.PipelineRunID) != "", nil
}

// adoptCurrentProject: a queued run takes the current project revision before placement. The new snapshot, the project
// definition reference and, for a first run whose role now maps another profile, that profile are stored, so the wait
// shown and the start command read the same definition.
func adoptCurrentProject(q *Request, e *dispatchExecution) error {
	if !followsCurrentProject(e) {
		return nil
	}
	raw, now, stale, err := currentProjectOf(q, e)
	if err != nil {
		return err
	}
	if frozen, err := pipelineSession(q, e); err != nil || frozen {
		return err
	}
	if !stale {
		// The snapshot is current, but the session's role may have been remapped after it started: the first run
		// follows the role as it maps now (a snapshot taken at enqueue does not prove the profile is current, T-FLT-1142).
		if to, err := roleRemapPending(q, e); err != nil || !to {
			return err
		}
		claimed, err := claimTaskRow(q, e.ID)
		if err != nil || claimed == nil {
			return err
		}
		if err := adoptRoleProfile(q, claimed); err != nil {
			return err
		}
		if err := executionPut(q, claimed); err != nil {
			return err
		}
		*e = *claimed
		return nil
	}
	claimed, err := claimTaskRow(q, e.ID)
	if err != nil || claimed == nil {
		return err
	}
	claimed.ProjectSnapshot = raw
	var refs []map[string]json.RawMessage
	if json.Unmarshal(claimed.rest["definitions"], &refs) == nil {
		for _, ref := range refs {
			if string(ref["kind"]) == `"project"` {
				ref["revision"], ref["contentSha"] = now.Revision, now.ContentSha
			}
		}
		if claimed.rest == nil {
			claimed.rest = recordRest{}
		}
		claimed.rest["definitions"] = jsonBytes(refs)
	}
	if err := adoptRoleProfile(q, claimed); err != nil {
		return err
	}
	if err := executionPut(q, claimed); err != nil {
		return err
	}
	*e = *claimed
	return nil
}

// adoptRoleProfile: a session whose profile its role chose (no explicit profileId, agentSession.RoleProfile) and that
// has started no run takes the profile the project maps to the role now, with everything the run derives from a
// profile (sessionRunProfile: model, effort, harness or model class, definition refs, skills). A session with a run
// before this one keeps its profile and native conversation; an explicit profile and a review choice are never replaced.
func adoptRoleProfile(q *Request, e *dispatchExecution) error {
	s, err := sessionByID(q, e.SessionID)
	if err != nil || s.RoleProfile == "" || s.Role == "" || s.ReviewChoice != "" || s.NativeSessionID != "" {
		return err
	}
	to := presetSettingsOf(projectSettingsOf(q, s.ProjectID)).Roles[s.Role]
	if to == "" || to == s.RoleProfile {
		return nil
	}
	if ok, err := roleChosenAndUnstarted(q, &s, e); err != nil || !ok {
		return err
	}
	profile := roleProfile(q, to)
	if profile == nil {
		return nil // the role names no readable profile: placement names that wait
	}
	before, _, err := sessionRunProfile(q, &s, true)
	if err != nil {
		return err
	}
	s.AgentConfig, s.ModelBinding, s.RoleProfile = jsonBytes(profile), nil, to
	if err := sessionPut(q, &s); err != nil {
		return err
	}
	run, _, err := sessionRunProfile(q, &s, true)
	if err != nil {
		return err
	}
	e.AgentConfig, e.Model, e.Effort = run.AgentConfig, run.Model, run.Effort
	if e.rest == nil {
		e.rest = recordRest{}
	}
	e.rest["profileSha256"] = jsonBytes(run.ProfileSha256)
	refs := []json.RawMessage{}
	for _, ref := range run.Definitions {
		refs = append(refs, jsonBytes(ref))
	}
	var old []map[string]json.RawMessage
	if json.Unmarshal(e.rest["definitions"], &old) == nil {
		for _, ref := range old {
			if string(ref["kind"]) == `"project"` {
				refs = append(refs, jsonBytes(ref))
			}
		}
	}
	e.rest["definitions"] = jsonBytes(refs)
	if e.Dispatch != nil {
		e.Dispatch.Harness = run.Harness
		// Skills the old profile gave are replaced by the new profile's; skills the request named stay.
		payload := map[string]json.RawMessage{}
		if jsonGiven(e.Dispatch.Payload) {
			if err := json.Unmarshal(e.Dispatch.Payload, &payload); err != nil {
				return err
			}
		}
		if given, ok := payload["skills"]; !ok || sameJSON(given, before.Skills) {
			if run.Skills != nil {
				payload["skills"] = run.Skills
			} else {
				delete(payload, "skills")
			}
			if len(payload) > 0 {
				e.Dispatch.Payload = jsonBytes(payload)
			} else {
				e.Dispatch.Payload = nil
			}
		}
	}
	return nil
}

// takeBackStaleStart: a placed start no host has taken goes back to the queue when the project changed since its run
// froze it, or its host is no longer one it may go to (bot_hosts.go). The caller holds the execution row (stop's lock); the queued path then places it under the current revision.
// What the first start moved off the session comes back: a handoff it carried is pending again, and the workspace
// snapshot it wrote is dropped, so the next start records the workspace under the revision it is created with.
func takeBackStaleStart(q *Request, e *dispatchExecution) (bool, error) {
	if e.Dispatch == nil || e.HostID == nil || e.State != "preparing" || isTrue(e.StopRequested) {
		return false, nil
	}
	reason, err := botStartForbidden(q, e)
	if err != nil {
		return false, err
	}
	if reason == "" {
		if !followsCurrentProject(e) {
			return false, nil
		}
		if _, _, stale, err := currentProjectOf(q, e); err != nil || !stale {
			return false, err
		}
		reason = "project definition changed"
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil || deref(s.PipelineRunID) != "" {
		return false, err
	}
	return takeBackUnhandedPlacement(q, e, &s, reason)
}

func takeBackUnhandedPlacement(q *Request, e *dispatchExecution, s *dispatchSession, reason string) (bool, error) {
	if never, err := startNeverHandedOut(q, e.ID); err != nil || !never {
		return false, err
	}
	sessionChanged := false
	if hid := e.HandoffID; hid != "" {
		h, err := handoffGet(q, hid)
		if err != nil {
			return false, err
		}
		if h.State == "sent" && h.ExecutionID == e.ID && s.PendingHandoffID == "" {
			h.State, h.ExecutionID = "pending", ""
			if err := handoffPut(q, &h); err != nil {
				return false, err
			}
			s.PendingHandoffID, sessionChanged = h.ID, true
		}
		e.HandoffID = ""
	}
	for key, raw := range s.WorkspaceSnapshots {
		if agentView[struct {
			ExecutionID string `json:"executionId"`
		}](raw).ExecutionID == e.ID {
			delete(s.WorkspaceSnapshots, key)
			sessionChanged = true
		}
	}
	if sessionChanged {
		if err := dispatchSessionPut(q, s); err != nil {
			return false, err
		}
	}
	e.WorkspaceSnapshot = nil
	var placed resolvedAccount
	_ = json.Unmarshal(e.EffectiveAccount, &placed)
	return true, requeueStart(q, e, placed, reason, "replaced before hand-out: "+reason)
}

// runProfile: what a run takes from its session's profile.
type runProfile struct {
	AgentConfig   json.RawMessage
	ProfileSha256 string
	Model         string
	Effort        json.RawMessage
	Harness       string // empty for a model class: placement draws the kind
	Definitions   []contract.DefinitionRef
	Skills        json.RawMessage // the profile's skills, nil when it names none
}

// sessionRunProfile: the one derivation of a run's profile fields, for an enqueued turn (agentTurn) and for a first run
// whose role mapping changed before it started (adoptRoleProfile). ok false when the session has no profile.
func sessionRunProfile(q *Request, s *agentSession, firstTurn bool) (runProfile, bool, error) {
	ac, ok := s.profile()
	if !ok {
		return runProfile{}, false, nil
	}
	r := runProfile{AgentConfig: s.AgentConfig, ProfileSha256: frameHash(jsonValue(s.AgentConfig)),
		Model: firstString(ac.Model, contract.HarnessDefaultModel(s.harness())), Effort: ac.Effort, Harness: s.harness()}
	if len(ac.Skills) > 0 {
		skills, err := profileSkills(s.AgentConfig)
		if err != nil {
			return r, true, err
		}
		if s.ProjectID != "fleet" {
			skills = slices.DeleteFunc(skills, func(skill pipelineSkill) bool { return skill.ID == "fdesign" })
		}
		r.Skills = jsonBytes(skills)
	}
	if s.ModelBinding != nil {
		r.Definitions = []contract.DefinitionRef{s.ModelBinding.Profile, s.ModelBinding.Class}
		if s.ModelBinding.Routine != nil {
			r.Definitions = append(r.Definitions, *s.ModelBinding.Routine)
		}
	} else {
		ref, err := definitionRef(q, "agent", ac.ID, jsonValue(s.AgentConfig))
		if err != nil {
			return r, true, err
		}
		r.Definitions = []contract.DefinitionRef{ref}
	}
	if ac.ModelClass != "" {
		_, classRef, err := readModelClass(q, ac.ModelClass, 0)
		if err != nil {
			return r, true, err
		}
		r.Definitions = append(r.Definitions, classRef)
		if firstTurn && s.TaskID != "" && ac.ID == "coding-worker" && ac.ModelClass == "coding" {
			routine, err := taskRoutineClass(q, s.TaskID)
			if err != nil {
				return r, true, err
			}
			if routine != nil {
				r.Definitions = append(r.Definitions, *routine)
			}
		}
		r.Harness, r.Model, r.Effort = "", "", nil
	}
	return r, true, nil
}

// roleRemapPending: the session's role now maps another profile than the one it chose (adoptRoleProfile would act), read
// without taking the execution row, so an unchanged session costs no claim.
func roleRemapPending(q *Request, e *dispatchExecution) (bool, error) {
	s, err := sessionByID(q, e.SessionID)
	if err != nil || s.RoleProfile == "" || s.Role == "" || s.ReviewChoice != "" || s.NativeSessionID != "" {
		return false, err
	}
	to := presetSettingsOf(projectSettingsOf(q, s.ProjectID)).Roles[s.Role]
	return to != "" && to != s.RoleProfile, nil
}

// roleMappingRemoved: the first run of a session whose profile its role chose, and the project no longer maps that role.
// The old profile is not run on a role the project dropped: the run waits and names the missing mapping (T-FLT-1142).
func roleMappingRemoved(q *Request, e *dispatchExecution) (string, error) {
	if !followsCurrentProject(e) {
		return "", nil
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil || s.RoleProfile == "" || s.Role == "" || s.ReviewChoice != "" || s.NativeSessionID != "" {
		return "", err
	}
	to := presetSettingsOf(projectSettingsOf(q, s.ProjectID)).Roles[s.Role]
	if to != "" && (to == s.RoleProfile || roleProfile(q, to) != nil) {
		return "", nil
	}
	if ok, err := roleChosenAndUnstarted(q, &s, e); err != nil || !ok {
		return "", err
	}
	if to != "" {
		return "Project " + s.ProjectID + " maps the role " + s.Role + " to profile " + to + ", which cannot be read; map the role to an existing profile or start the work with an explicit profile", nil
	}
	return "Project " + s.ProjectID + " no longer maps the role " + s.Role + " to a profile; map the role again or start the work with an explicit profile", nil
}

// roleChosenAndUnstarted: the session still holds the profile its role chose (a later session_transition or explicit
// choice replaced it otherwise) and no run of it has started. A turn cancelled before a host started it does not count:
// the evidence is a started run, never the number of rows.
func roleChosenAndUnstarted(q *Request, s *agentSession, e *dispatchExecution) (bool, error) {
	if ac, ok := s.profile(); !ok || ac.ID != s.RoleProfile {
		return false, nil
	}
	turns, err := q.db().ExecutionTurnsOfSession(q.ctx(), s.ID)
	if err != nil {
		return false, err
	}
	for _, t := range turns {
		if t.ID != e.ID && t.Started {
			return false, nil
		}
	}
	return true, nil
}

// claimTaskRow claims the execution row after its task row. The pass that adopts the project can go on to end the run
// (failDispatchExecution) or a stop can race it; both take the task before the execution, so holding the execution
// first would deadlock with execution_stop (lock order: task, then execution).
func claimTaskRow(q *Request, id string) (*dispatchExecution, error) {
	if err := lockExecutionTask(q, id); err != nil {
		return nil, err
	}
	return claimRow(q, id)
}
