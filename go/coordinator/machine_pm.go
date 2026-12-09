package main

import (
	"errors"
	"strings"

	"fleet/contract"
)

func currentMachineTaskDirector(q *Request, name, project string) (bool, error) {
	p, err := resolveAccessTx(q.ctx(), q.tx, name)
	var denied *HTTPError
	if errors.As(err, &denied) && denied.Code == 403 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return p != nil && p.MachineProjects != nil && hasRole(p, "operator") && mayAccessProjectID(p, project), nil
}

// The host agent route overwrites the caller fields through agentBoundArguments.
// The resolved reviewer role and checkout are checked by sessionStart.
func machineReviewStart(q *Request, given map[string]bool) bool {
	if q.agent == "" || q.person == nil || q.person.MachineProjects == nil || given["taskId"] {
		return false
	}
	execution := jsonPathString(q.body, "callerExecutionId")
	return execution != "" && q.agent == "execution:"+execution &&
		jsonPathString(q.body, "callerSessionId") != "" &&
		jsonPathString(q.body, "preset") == "review"
}

func machineReviewCaller(q *Request, project, session string) error {
	id, agent := strings.CutPrefix(q.agent, "execution:")
	if !agent || id == "" || project == "" || session == "" {
		return fail(403, "A machine Review requires its creating agent conversation")
	}
	e, err := getExecution(q, id)
	if err != nil {
		return err
	}
	if e.ProjectID != project || e.SessionID != session {
		return fail(403, "A machine Review requires its creating agent conversation in the same project")
	}
	return nil
}

func machineTaskConversation(q *Request, s agentSession) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	if s.TaskID == "" {
		if s.DirectedBy == q.person.Email && s.ReviewRequestHash != "" && s.Preset == "review" &&
			s.Role == "reviewer" && s.Access == "read" && s.Branch != nil && !*s.Branch {
			return machineReviewCaller(q, s.ProjectID, s.CreatedBySessionID)
		}
		return fail(403, "A machine operator messages only task conversations")
	}
	if s.DirectedBy != q.person.Email {
		return fail(403, "Start a task conversation as this machine identity to direct a new turn")
	}
	return machineTaskDirector(q, s.TaskID)
}

func machineTaskDirector(q *Request, id string) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	task, err := taskLoad(q, id)
	if err != nil {
		return err
	}
	if deref(task.DirectedBy) != q.person.Email {
		return fail(403, "A machine operator must take direction of the task first")
	}
	return nil
}

func machineRequestProfile(q *Request, project rawObject, role, profile string, pre *preset, r *contract.SessionStartRequest, review bool) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	if review {
		if pre != nil && pre.Role == "reviewer" && role == "reviewer" && r.ProfileId == nil &&
			profile != "" && presetSettingsOf(project).Roles["reviewer"] == profile {
			return nil
		}
		return fail(403, "A machine Review requires the project's configured reviewer role")
	}
	if r.Reviewer != nil || !profileInRoles(project, profile) {
		return fail(403, "A machine operator selects profiles from the task project's roles")
	}
	return nil
}
