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

// Only these browser operations have a project binding on the outside hub.
var hubFleetOps = []string{
	"task_create", "task_update", "task_release", "task_hold", "task_request_acceptance",
	"questions_list", "question_answer", "problems_list", "problem_recover",
	"work_stalls_view", "analytics_live_indices",
}

func hubFleetOperation(name string) (contract.Operation, bool) {
	op, ok := contract.Operations[name]
	return op, ok && slices.Contains(hubFleetOps, name) && op.Agent != "no" && !op.Long
}

func hubFleetTools(person *Person, projects []string) []mcpserve.Tool {
	if len(projects) == 0 {
		return nil
	}
	var tools []mcpserve.Tool
	for _, name := range hubFleetOps {
		op, ok := hubFleetOperation(name)
		if !ok || declaredAuth(&Request{person: person}, name) != nil {
			continue
		}
		schema := recOf(op.InputSchema)
		props := recOf(schema["properties"])
		props["projectId"] = jsonBytes(hubProjectProp(projects))
		// The hub binds collection reads to one project, including for owners.
		delete(props, "projectIds")
		delete(props, "excludeProjectIds")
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
		if name == "analytics_live_indices" {
			description += " Provide a shorter window if the hub truncates the response."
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
	project := body.text("projectId")
	if proj, err := a.verifyHubProjectAccess(ctx, call.auth.person, project); err != nil {
		return hubToolOutcome{}, err
	} else if proj.ID != project {
		return hubToolOutcome{}, fail(400, "Use the exact projectId from tools/list")
	}
	switch name {
	case "questions_list", "work_stalls_view":
		body["projectIds"] = jsonBytes([]string{project})
		delete(body, "excludeProjectIds")
		delete(body, "projectId")
	case "task_create":
		body["held"] = json.RawMessage("true")
	case "problems_list", "analytics_live_indices":
		// These browser operations already take projectId.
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
	project := q.hubProject
	out := hubToolOutcome{connection: "agent-hub", projectID: &project, status: 200, outcome: contract.CallOutcomeOk}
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
	return insertHubToolRun(q, c.auth, c.sessionID, name, out, c.started.UnixMilli(), time.Since(c.started).Milliseconds())
}
