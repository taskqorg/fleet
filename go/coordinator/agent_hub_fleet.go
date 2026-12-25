package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"fleet/contract"
	"fleet/mcpserve"

	"github.com/jackc/pgx/v5"
)

// Browser operations with a single-project binding on the outside hub.
var hubFleetOps = []string{
	"project_create", "project_readiness", "question_ask",
	"task_create", "task_update", "task_release", "task_hold", "task_request_acceptance", "task_accept", "task_reopen",
	"questions_list", "question_answer", "problem_recover",
}

func hubFleetOperation(name string) (contract.Operation, bool) {
	op, ok := contract.Operations[name]
	return op, ok && (slices.Contains(hubFleetOps, name) || slices.Contains(personGroupOperations, name)) && op.Agent != "no" && !op.Long
}

func hubFleetTools(person *Person, projects []string) []mcpserve.Tool {
	var tools []mcpserve.Tool
	if canManagePersonGroups(person) {
		for _, name := range personGroupOperations {
			if op, ok := hubFleetOperation(name); ok {
				switch name {
				case "project_person_groups", "project_person_groups_change":
					if len(projects) > 0 {
						tools = append(tools, hubSummaryTool(name, op, projects))
					}
				default:
					tools = append(tools, mcpserve.Tool{Name: name, Description: op.Description, InputSchema: op.InputSchema})
				}
			}
		}
	}
	for _, name := range hubFleetOps {
		op, ok := hubFleetOperation(name)
		if !ok || declaredAuth(&Request{person: person}, name) != nil {
			continue
		}
		if name == "project_create" {
			if mayEditProject(&Request{person: person}) {
				tools = append(tools, mcpserve.Tool{Name: name, Description: "Create a project record (requestId, id, content). Settings may name id, name, description, data and contextFiles. Bind repositories and hosts in Fleet.", InputSchema: op.InputSchema})
			}
			continue
		}
		if len(projects) == 0 {
			continue
		}
		schema := recOf(op.InputSchema)
		props := recOf(schema["properties"])
		props["projectId"] = jsonBytes(hubProjectProp(projects))
		// The hub binds collection reads to one project, including for owners.
		delete(props, "projectIds")
		delete(props, "excludeProjectIds")
		delete(props, "callerSessionId")
		var required []string
		_ = json.Unmarshal(schema["required"], &required)
		if !slices.Contains(required, "projectId") {
			required = append(required, "projectId")
		}
		schema["required"], schema["properties"] = jsonBytes(required), jsonBytes(props)
		schema["additionalProperties"] = json.RawMessage("false")
		description := op.Description
		if name == "task_create" {
			description += " Use task_release to start work."
		}
		tools = append(tools, mcpserve.Tool{Name: name, Description: description, InputSchema: jsonBytes(schema)})
	}
	return tools
}

type hubFleetCall struct {
	auth      *hubAuthContext
	sessionID string
	started   time.Time
}

// The browser handler receives its ordinary input. The separate project binding
// also restricts id-based lookups and applies the hub's project opt-out.
func (a *App) dispatchHubFleetOp(ctx context.Context, r *http.Request, call *hubFleetCall, name string, args json.RawMessage) (hubToolOutcome, error) {
	body, err := openObject(args)
	if err != nil {
		return hubToolOutcome{}, fail(400, "Invalid arguments")
	}
	if err := refuseUnknownFields(name, args, "projectId"); err != nil {
		return hubToolOutcome{}, err
	}
	project := body.text("projectId")
	if name == "project_create" {
		settings := recOf(recOf(body["content"])["settings"])
		if !keysOnly(settings, "id", "name", "description", "data", "contextFiles") {
			return hubToolOutcome{}, fail(403, "The hub creates project records. Bind repositories, hosts and other resources in Fleet.")
		}
		q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call}
		out, err := a.runOp(q, name, args, nil)
		return hubToolOutcome{projectID: optStr(jsonPathString(jsonBytes(out), "projectId")), result: out}, err
	}
	if slices.Contains(personGroupOperations, name) {
		// Group operations check all affected projects and audiences inside the shared transaction.
		q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call,
			agent: "agent-connection:" + call.auth.connID}
		out, err := a.runOp(q, name, args, nil)
		if err != nil || (name != "project_person_groups" && name != "project_person_groups_change") {
			project = ""
		}
		return hubToolOutcome{projectID: optStr(project), result: out}, err
	}
	if proj, err := a.verifyHubProjectAccess(ctx, call.auth.person, project); err != nil {
		return hubToolOutcome{}, err
	} else if proj.ID != project {
		return hubToolOutcome{}, fail(400, "Use the exact projectId from tools/list")
	}
	switch name {
	case "project_readiness":
		delete(body, "callerSessionId")
	case "question_ask":
		// Keep the exact project verified above as the operation's selector.
	case "questions_list":
		body["projectIds"] = jsonBytes([]string{project})
		delete(body, "excludeProjectIds")
		delete(body, "projectId")
	case "task_create":
		body["held"] = json.RawMessage("true")
	default:
		delete(body, "projectId")
	}
	q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubProject: project, hubFleet: call}
	out, err := a.runOp(q, name, jsonBytes(body), nil)
	return hubToolOutcome{projectID: &project, result: out}, err
}

func (c *hubFleetCall) authorizeWrite(q *Request) error {
	row, err := q.db().AgentConnectionGet(q.ctx(), c.auth.connID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.RevokedAt != nil || row.PersonEmail != q.person.Email) {
		return fail(403, "The outside agent connection was revoked")
	}
	return err
}

func recordHubFleetWrite(q *Request, name string, result any) error {
	project := optStr(q.hubProject)
	if name == "project_person_groups_change" {
		project = optStr(jsonPathString(q.body, "projectId"))
	}
	if name == "project_create" {
		project = optStr(jsonPathString(jsonBytes(result), "projectId"))
	}
	out := hubToolOutcome{connection: "agent-hub", projectID: project, status: 200, outcome: contract.CallOutcomeOk}
	switch v := result.(type) {
	case taskCreateReply:
		out.taskID = strPtr(v.Id)
	case contract.TaskDetail:
		out.taskID = strPtr(v.Id)
	case contract.QuestionAnswerReply:
		out.taskID = optStr(firstString(jsonPathString(jsonBytes(v), "taskId"), jsonPathString(jsonBytes(v), "task_id")))
	case contract.ProblemRecoverReply:
		out.taskID = optStr(jsonPathString(v.Problem.Data, "taskId"))
	}
	c := q.hubFleet
	if project == nil {
		return unscopedNoVal(q, func() error {
			return insertHubToolRun(q, c.auth, c.sessionID, name, out, c.started.UnixMilli(), time.Since(c.started).Milliseconds())
		})
	}
	return insertHubToolRun(q, c.auth, c.sessionID, name, out, c.started.UnixMilli(), time.Since(c.started).Milliseconds())
}
