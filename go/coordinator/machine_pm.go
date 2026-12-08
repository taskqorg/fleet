package main

import (
	"errors"
	"strings"

	"fleet/contract"
)

// A subscription take can carry a task session from a full-access director to
// a machine operator with a current grant on that project.
func machineSubscriptionTake(q *Request, from, holder, project string) (bool, error) {
	if project == "" || from == holder || !serviceGrantName.MatchString(holder) {
		return false, nil
	}
	director := q.peopleSnapshot().person(from)
	if director == nil || !fullAccess(director) {
		return false, nil
	}
	return currentMachineTaskDirector(q, holder, project)
}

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

func machineGrantPermits(p *Person, operation string) bool {
	switch operation {
	case "me", "project_list", "task_get", "task_list", "task_page", "session_get", "sessions_list", "session_view",
		"session_context", "session_presets", "execution_get", "artifact_get", "artifact_list", "questions",
		"questions_list", "question_history":
		return true
	}
	if !hasRole(p, "operator") {
		return false
	}
	switch operation {
	case "changes_since", "problem_get", "problem_recover", "task_create", "task_update", "task_take", "task_hold", "task_release", "task_cancel", "task_request_acceptance",
		"session_start", "message_send", "question_answer", "questions_answer", "questions_withdraw", "reply":
		return true
	}
	return false
}

func machineDirectorCall(p *Person, projectAgent bool) bool {
	return p != nil && p.MachineProjects != nil && !projectAgent
}

func machineOperationRefused(q *Request, operation string) error {
	observeMachineToolRefusal(q, operation)
	switch {
	case strings.HasPrefix(operation, "design_"):
		return fail(403, "Only the Fleet owner can record a design selection")
	case strings.HasPrefix(operation, "trigger_"):
		return fail(403, "A machine operator cannot control triggers of other identities")
	default:
		return fail(403, "Machine access does not permit "+operation)
	}
}

func machineGrantOp(q *Request, operation string) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	if q.agentRunProject != "" {
		// Detached Review keeps its narrower placement and checkout rules.
		if operation == "session_start" {
			given := bodyKeys(q)
			if machineReviewStart(q, given) {
				for _, key := range []string{"siteTargetId", "account", "hostId", "projects"} {
					if given[key] {
						return fail(403, "A machine operator cannot set "+key+" on a detached Review")
					}
				}
			}
		}
		return nil
	}
	if !machineGrantPermits(q.person, operation) {
		return machineOperationRefused(q, operation)
	}
	if operation == "task_create" && jsonPathString(q.body, "projectId") == "" {
		return fail(400, "A machine task needs a project")
	}
	if operation == "task_update" && bodyKeys(q)["visualImpact"] {
		return fail(403, "A machine operator cannot change the task's design requirement")
	}
	if operation == "session_start" {
		given := bodyKeys(q)
		if jsonPathString(q.body, "projectId") == "" || jsonPathString(q.body, "taskId") == "" {
			return fail(400, "A machine operator starts conversations for a named project task")
		}
		for _, key := range []string{"siteTargetId", "account", "hostId", "callerSessionId", "callerExecutionId"} {
			if given[key] {
				return fail(403, "A machine operator cannot set "+key+" on a task conversation")
			}
		}
	}
	return nil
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
