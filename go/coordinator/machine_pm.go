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
	case "changes_since", "task_create", "task_update", "task_take", "task_hold", "task_release", "task_cancel", "task_request_acceptance",
		"session_start", "message_send", "question_answer", "questions_answer", "reply":
		return true
	}
	return false
}

func machineWorkerReport(p *Person, operation string) bool {
	return operation == "worker_done" && hasRole(p, "operator")
}

func machineGrantOp(q *Request, operation string) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	if q.host != nil && machineWorkerReport(q.person, operation) {
		if id := jsonPathString(q.body, "executionId"); id != "" && q.agent == "execution:"+id {
			return nil
		}
	}
	if !machineGrantPermits(q.person, operation) {
		switch {
		case strings.HasPrefix(operation, "design_"):
			return fail(403, "Only the Fleet owner can record a design selection")
		case strings.HasPrefix(operation, "trigger_"):
			return fail(403, "A machine operator cannot control triggers of other identities")
		default:
			return fail(403, "Machine access does not permit "+operation)
		}
	}
	if operation == "task_create" && jsonPathString(q.body, "projectId") == "" {
		return fail(400, "A machine task needs a project")
	}
	if operation == "task_update" && bodyKeys(q)["visualImpact"] {
		return fail(403, "A machine operator cannot change the task's design requirement")
	}
	if operation == "session_start" {
		if jsonPathString(q.body, "projectId") == "" || jsonPathString(q.body, "taskId") == "" {
			return fail(400, "A machine operator starts conversations for a named project task")
		}
		for _, key := range []string{"callerSessionId", "callerExecutionId", "siteTargetId", "account", "hostId"} {
			if bodyKeys(q)[key] {
				return fail(403, "A machine operator cannot set "+key+" on a task conversation")
			}
		}
	}
	return nil
}

func machineTaskConversation(q *Request, s agentSession) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	if s.TaskID == "" {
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

func machineRequestProfile(q *Request, project rawObject, profile string, r *contract.SessionStartRequest) error {
	if q.person == nil || q.person.MachineProjects == nil {
		return nil
	}
	if r.Reviewer != nil || !profileInRoles(project, profile) {
		return fail(403, "A machine operator selects profiles from the task project's roles")
	}
	return nil
}
