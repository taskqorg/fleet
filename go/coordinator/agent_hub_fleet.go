package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"

	"github.com/jackc/pgx/v5"
)

// hubFullAccess: the writes the hub lists only for full access (projectWrite and publishingReleaseStart refuse the others).
func hubFullAccess(name string) bool {
	return name == "project_create" || name == "project_update" || name == releaseStartOp
}

// A project search and a new project name no granted project.
var hubUnboundOps = []string{"project_list", "project_create"}

// The person settings operations, narrowed on the hub to the owner's own GitHub login (hubGithubLogin).
var hubLoginOps = []string{"person_settings_get", "person_settings_set"}

// The people of this Fleet, narrowed on the hub to the owner's own agent and the projects the hub serves (hubPeople).
const hubPeopleOp = "people_list"

// Browser operations with a single-project binding on the outside hub.
var hubFleetOps = []string{
	"project_update", "project_readiness", "access_grant_ask", "access_grant_check", accessGrantPeopleOp,
	"fplan_get", "fplan_apply", "task_create", "task_update", "task_release", "task_hold", "task_request_acceptance", "task_accept", "task_reopen",
	"task_delivery_check", "task_delivery_check_request", representOriginalsOp,
	"questions_list", "question_ask", "question_answer", "problem_update", "problem_recover", "problem_history",
	"session_start",
	"bot_directive_get", "bot_directive_save",
	"signals_read", "signals_ack",
	tightCleanupOperation, releaseStartOp,
	agentPreferenceGet, agentPreferenceSet, capacitySet,
	"catalogue", hubPipelineRun, "pipeline_get",
}

// A long operation of the hub, as is releaseStartOp: runPipeline checks the connection and records the call in the transaction that starts the run.
const hubPipelineRun = "pipeline_run"

var hubFleetVerificationFields = []string{"projectId", "siteTargetId", "taskId", "role", "requestId", "text", "access", "branch"}

func hubFleetOperation(name string) (contract.Operation, bool) {
	op, ok := contract.Operations[name]
	return op, ok && (slices.Contains(hubFleetOps, name) || slices.Contains(hubUnboundOps, name) || slices.Contains(hubLoginOps, name) || name == hubPeopleOp || slices.Contains(personGroupOperations, name)) && op.Agent != "no" && (!op.Long || name == hubPipelineRun || name == releaseStartOp || name == representOriginalsOp)
}

func hubFleetTools(person *Person, projects []string) []mcpserve.Tool {
	var tools []mcpserve.Tool
	if canManagePersonGroups(person) {
		for _, name := range personGroupOperations {
			op, ok := hubFleetOperation(name)
			switch {
			case !ok || closedToAgents[name] != "": // an agent reads groups and changes none
			case name != "project_person_groups":
				tools = append(tools, mcpserve.Tool{Name: name, Description: op.Description, InputSchema: op.InputSchema})
			case len(projects) > 0:
				tools = append(tools, hubSummaryTool(name, op, projects))
			}
		}
	}
	for _, name := range hubUnboundOps {
		if op, ok := hubFleetOperation(name); ok && (!hubFullAccess(name) || fullAccess(person)) {
			description := op.Description
			if name == "project_list" {
				description = "Search your Fleet projects and their repositories. To add a project, call this first and follow the reply's guide. To judge whether a task is worth its next step, follow taskValueGuide."
			}
			tools = append(tools, mcpserve.Tool{Name: name, Description: description, InputSchema: op.InputSchema})
		}
	}
	if person.Owner {
		tools = append(tools, mcpserve.Tool{Name: "person_settings_get", Description: "Read the GitHub login in the owner's Fleet settings.", InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
			mcpserve.Tool{Name: "person_settings_set", Description: "Set the GitHub login in the owner's Fleet settings; an empty text clears it. History names the owner by it.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"githubLogin":{"type":"string"}},"required":["githubLogin"],"additionalProperties":false}`)},
			mcpserve.Tool{Name: hubPeopleOp, Description: "People of this Fleet: name, email, roles and own project grants, only for projects that are open to external agents.", InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)})
	}
	if len(projects) == 0 {
		return tools
	}
	for _, name := range hubFleetOps {
		op, ok := hubFleetOperation(name)
		if !ok || declaredAuth(&Request{person: person}, name) != nil || hubFullAccess(name) && !fullAccess(person) {
			continue
		}
		scope := projects
		if name == representOriginalsOp && (!mayWriteProject(person) || isViewer(person)) {
			continue
		}
		if name == tightCleanupOperation {
			if !person.Owner || !slices.Contains(projects, tightCleanupProject) {
				continue
			}
			scope = []string{tightCleanupProject}
		}
		if name == releaseStartOp {
			if !slices.Contains(projects, ciProject) {
				continue
			}
			scope = []string{ciProject}
		}
		schema := recOf(op.InputSchema)
		props := recOf(schema["properties"])
		if name == "session_start" {
			if !fullAccess(person) || isViewer(person) || !slices.Contains(projects, contract.ProductionBrowserProject) {
				continue
			}
			for field := range props {
				if !slices.Contains(hubFleetVerificationFields, field) {
					delete(props, field)
				}
			}
			props["projectId"] = jsonBytes(hubProjectProp([]string{contract.ProductionBrowserProject}))
			schema["required"] = jsonBytes(hubFleetVerificationFields)
			schema["properties"] = jsonBytes(props)
			schema["additionalProperties"] = json.RawMessage("false")
			tools = append(tools, mcpserve.Tool{Name: name, InputSchema: jsonBytes(schema),
				Description: "Start a task-linked Fleet web managed verification. Use projectId fleet, siteTargetId web, access read and branch false."})
			continue
		}
		props["projectId"] = jsonBytes(hubProjectProp(scope))
		// The hub binds collection reads to one project, including for owners.
		delete(props, "projectIds")
		delete(props, "excludeProjectIds")
		var required []string
		_ = json.Unmarshal(schema["required"], &required)
		if !slices.Contains(required, "projectId") {
			required = append(required, "projectId")
		}
		if name == "question_ask" {
			props["fplanRound"] = json.RawMessage(`{"type":"boolean","const":true}`)
			required = append(required, "fplanRound", "taskId")
		}
		description := op.Description
		if name == accessGrantPeopleOp {
			if !grantAudienceHubOwner(person) {
				continue
			}
			delete(props, "addGroups")
			delete(props, "removeGroups")
			description = "Change direct service identity assignments on an existing grant in projectId. Pass the grant ID and add or remove existing service identities. The reply lists the requested identities that are directly assigned. The owner's authenticated connection is required."
		}
		if name == "task_create" {
			description += " Use task_release to start work."
		}
		if name == hubPipelineRun {
			delete(props, "wait")
			delete(props, "notify")
			seconds := recOf(props["seconds"])
			seconds["minimum"], seconds["maximum"] = jsonBytes(3), jsonBytes(15)
			props["seconds"] = jsonBytes(seconds)
			props["taskId"] = json.RawMessage(`{"type":"string","description":"The task of the named project that the result is for, by id or code. It gets the result files and the cost; its state does not change."}`)
			description = "Start an enabled method from catalogue for the project; it may cost the project money. Pass capability for its default method, or methodId. The answer is the started run: check it with pipeline_get, then fetch outcome.files with artifact_get. The same requestId answers the same run. If the reply is lost, look up the original requestId with pipeline_get."
		}
		if name == "pipeline_get" {
			schema["oneOf"] = json.RawMessage(`[{"required":["runId"]},{"required":["requestId"]}]`)
		}
		if name == "access_grant_check" {
			delete(props, "provision")
			description = "Tests a ready grant again (grant: its id): read must work, write must fail for a read grant. It gives no right. The test runs in the background; read the result with access_grants."
		}
		if name == "question_ask" {
			description = "Record an agreement round on the fplan anchor (projectId, taskId, fplanRound: true, requestId and text)."
		}
		schema["required"], schema["properties"] = jsonBytes(required), jsonBytes(props)
		schema["additionalProperties"] = json.RawMessage("false")
		tools = append(tools, mcpserve.Tool{Name: name, Description: description, InputSchema: jsonBytes(schema)})
	}
	return tools
}

type hubFleetCall struct {
	auth      *hubAuthContext
	sessionID string
	started   time.Time
	recordID  string // the record of this call, when the call needs it before it ends
	taskID    string // the task a pipeline_run is for, recorded on the call and bound to the run for private preview
}

const outsideSessionPrefix = "agent-connection:"

// session names the outside session of a call: its connection and the number Fleet issued to it, without the signature.
// It is recorded beside the person and decides no right: actor(q) stays the person, whom authority checks compare.
func (c *hubFleetCall) session() string {
	name := outsideSessionPrefix + c.auth.connID
	if number, _, _ := strings.Cut(c.sessionID, "."); number != "" {
		name += "/" + number
	}
	return name
}

// stateSession keeps what a session states of itself (my_access) as audit records: its title, and the machine it runs on,
// which holds for its connection. Both are shown as stated and prove nothing.
func (a *App) stateSession(ctx context.Context, r *http.Request, call *hubFleetCall, args json.RawMessage) error {
	q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call}
	for _, s := range []struct{ field, value, target string }{
		{"title", jsonPathString(args, "sessionTitle"), sessionTitleTarget(call.session())},
		{"machine", jsonPathString(args, "machine"), sessionTitleTarget(call.auth.connID)},
	} {
		value := statedName(s.value)
		if value == "" || call.sessionID == "" {
			continue
		}
		if err := a.store.Write(ctx, q, []string{"agent-conn:" + call.auth.connID}, func(q *Request) error {
			return unscopedNoVal(q, func() error {
				known, err := q.db().HistorySessionStated(q.ctx(), db.HistorySessionStatedParams{Targets: []string{s.target}, Field: s.field})
				if err != nil || len(known) > 0 && known[0].Stated == value {
					return err
				}
				return audit(q, s.target, s.field, nil, value, auditExtra{})
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

func sessionTitleTarget(session string) string {
	return "agent-session:" + strings.TrimPrefix(session, outsideSessionPrefix)
}

// The browser handler receives its ordinary input. The separate project binding
// also restricts id-based lookups and applies the hub's project opt-out.
func (a *App) dispatchHubFleetOp(ctx context.Context, r *http.Request, call *hubFleetCall, name string, args json.RawMessage) (hubToolOutcome, error) {
	body, err := openObject(args)
	if err != nil {
		return hubToolOutcome{}, fail(400, "Invalid arguments")
	}
	if name == hubPipelineRun { // the hub's own field: the operation has none
		if given, ok := body["taskId"]; ok && (json.Unmarshal(given, &call.taskID) != nil || call.taskID == "") {
			return hubToolOutcome{}, fail(400, "taskId takes the id or the code of one task as text. Leave it out for a run without a task")
		}
		delete(body, "taskId")
		args = jsonBytes(body)
	}
	if err := refuseUnknownFields(name, args, "projectId"); err != nil {
		return hubToolOutcome{}, err
	}
	if name == "question_ask" && string(body["fplanRound"]) != "true" {
		return hubToolOutcome{}, fail(400, contract.Vocabulary.Glossary["externalAgent"].Plural+" use question_ask for agreement rounds")
	}
	ctx = context.WithValue(ctx, actorKey{}, call.session())
	if slices.Contains(hubLoginOps, name) {
		return a.hubGithubLogin(ctx, r, call, name, body)
	}
	if name == hubPeopleOp {
		return a.hubPeople(ctx, r, call, body)
	}
	project := body.text("projectId")
	if slices.Contains(hubUnboundOps, name) {
		q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call}
		out, err := a.runOp(q, name, args, nil)
		if err != nil {
			return hubToolOutcome{}, err
		}
		if name == "project_create" {
			return hubToolOutcome{projectID: optStr(body.text("id")), result: out}, nil
		}
		out, err = a.hubProjectList(ctx, call.auth.person, out)
		return hubToolOutcome{result: out}, err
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
	case "session_start":
		if !hubFleetVerificationAllowed(call.auth.person, body) {
			return hubToolOutcome{}, fail(403, "Only task-linked read-only Fleet web verification is available")
		}
	case "signals_read":
		body["projectIds"] = jsonBytes([]string{project})
		delete(body, "projectId")
	case "questions_list":
		body["projectIds"] = jsonBytes([]string{project})
		delete(body, "excludeProjectIds")
		delete(body, "projectId")
	case "task_create":
		body["held"] = json.RawMessage("true")
	case hubPipelineRun: // submit, then check: a run outlasts a call
		body["wait"] = json.RawMessage("false")
	case "project_update", "project_readiness", "access_grant_ask", "question_ask", "bot_directive_save", "catalogue", "pipeline_get": // their own input names the project
	default:
		delete(body, "projectId")
	}
	q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubProject: project, hubFleet: call, hubFleetOwn: hubServesFleetOwn(name, project)}
	if name == tightCleanupOperation {
		q.agent = "agent-connection:" + call.auth.connID
	}
	out, err := a.runOp(q, name, jsonBytes(body), nil)
	if err == nil && name == "signals_read" {
		err = a.observeSignalReplay(ctx, r, call, project, jsonBytes(body), out)
	}
	switch {
	case err != nil:
	case name == "pipeline_get", name == hubPipelineRun:
		out, err = hubPipelineAnswer(out)
	case name == "catalogue" && len(jsonBytes(out)) > agentHubMaxReplyBytes:
		err = fail(400, "The catalogue is over 64 KiB. Pass capability to read the methods of one purpose")
	}
	if v, ok := out.(contract.AccessGrantView); ok { // connection details are never read by an outside agent
		v.Recipe, v.Credential, v.User, v.Error, v.Probe, v.Groups = []string{}, nil, "", nil, nil, nil
		if name == accessGrantPeopleOp && err == nil {
			v.Reason, v.AskedBy, v.QuestionId = "", "", nil
		} else {
			v.People = nil
		}
		out = v
	}
	return hubToolOutcome{projectID: &project, result: out}, err
}

// hubPipelineAnswer: a run in its short form. A result over the pipeline reply budget keeps only its error: resultArtifact and
// outcome.files then name what artifact_get reads.
func hubPipelineAnswer(full any) (contract.PipelineRunReply, error) {
	run, err := asT[contract.PipelineRunReply](full)
	if err != nil {
		return run, err
	}
	short, err := pipelineShort(run)
	if err == nil && len(jsonBytes(short)) > agentHubMaxReplyBytes {
		var result pipelineResult
		_ = json.Unmarshal(short.Result, &result)
		short = pipelineRunSummary(run)
		short.Truncated = ptr(true)
		if !isNull(result.Error) {
			short.Result = jsonBytes(map[string]json.RawMessage{"error": result.Error})
		}
	}
	return short, err
}

// hubGithubLogin: the owner's outside agent reads and sets one field of the owner's own settings, the GitHub login. Another
// person's agent is refused: with the owner's login on its person, History would name that person as author of the owner's
// merges. Every other field and another person's settings are refused, and the reply holds only the login.
func (a *App) hubGithubLogin(ctx context.Context, r *http.Request, call *hubFleetCall, name string, body rawObject) (hubToolOutcome, error) {
	if !call.auth.person.Owner {
		return hubToolOutcome{}, fail(403, "Only the owner's "+strings.ToLower(contract.Vocabulary.Glossary["externalAgent"].Label)+" reads and sets a GitHub login")
	}
	set := name == "person_settings_set"
	if set && (len(body) != 1 || !jsonGiven(body["githubLogin"])) || !set && len(body) > 0 {
		return hubToolOutcome{}, fail(403, "An "+strings.ToLower(contract.Vocabulary.Glossary["externalAgent"].Label)+" reads and sets only the GitHub login (githubLogin) of the owner")
	}
	out, err := a.runOp(&Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call}, name, jsonBytes(body), nil)
	if err != nil {
		return hubToolOutcome{}, err
	}
	settings, _ := out.(contract.PersonSettings)
	return hubToolOutcome{result: map[string]string{"githubLogin": deref(settings.GithubLogin)}}, nil
}

// hubPeople: the owner's outside agent reads who is in this Fleet. The roster names every project, also those closed to
// outside agents: their grants are left out, and the management view (manage) is refused.
func (a *App) hubPeople(ctx context.Context, r *http.Request, call *hubFleetCall, body rawObject) (hubToolOutcome, error) {
	if !call.auth.person.Owner || len(body) > 0 {
		return hubToolOutcome{}, fail(403, "Only the owner's "+strings.ToLower(contract.Vocabulary.Glossary["externalAgent"].Label)+" reads the people of this Fleet, without arguments")
	}
	full, err := a.runOp(&Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call}, hubPeopleOp, jsonBytes(body), nil)
	if err != nil {
		return hubToolOutcome{}, err
	}
	var allowed []agentHubProject
	err = a.store.Read(ctx, nil, func(q *Request) (err error) {
		allowed, err = agentHubAllowedProjects(q, call.auth.person)
		return err
	})
	out, _ := full.(contract.PeopleListReply)
	for _, person := range out.People {
		var grants []personGrant
		_ = json.Unmarshal(person["grants"], &grants) // null for a person without grants
		person["grants"] = jsonBytes(hubPeopleGrants(grants, allowed))
	}
	return hubToolOutcome{result: map[string]any{"people": out.People}}, err
}

// hubPeopleGrants: the grants of a person that name every project or one that the hub serves.
func hubPeopleGrants(grants []personGrant, served []agentHubProject) []personGrant {
	out := []personGrant{}
	for _, g := range grants {
		if g.Kind == "*" || g.Kind == "project" && (g.ID == "*" || slices.ContainsFunc(served, func(p agentHubProject) bool { return p.ID == g.ID })) {
			out = append(out, g)
		}
	}
	return out
}

// hubProjectList: project_list narrowed to the projects the hub serves, short enough for one reply, with the guides an
// outside agent needs (it has no skills).
func (a *App) hubProjectList(ctx context.Context, p *Person, full any) (any, error) {
	var in struct {
		Projects []struct {
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Repos json.RawMessage `json:"repos"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(jsonBytes(full), &in); err != nil {
		return nil, err
	}
	var allowed []agentHubProject
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		allowed, err = agentHubAllowedProjects(q, p)
		return err
	}); err != nil {
		return nil, err
	}
	in.Projects = slices.DeleteFunc(in.Projects, func(x struct {
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Repos json.RawMessage `json:"repos"`
	}) bool {
		return !slices.ContainsFunc(allowed, func(y agentHubProject) bool { return y.ID == x.ID })
	})
	out, err := hubGuides()
	if err != nil {
		return nil, err
	}
	out["projects"] = in.Projects
	return out, nil
}

// hubGuides: the shipped skill texts project_list carries. taskValueGuide is the text the pm and fleet-ops profiles load.
func hubGuides() (map[string]any, error) {
	out := map[string]any{}
	for key, id := range map[string]string{"guide": "add-project", "taskValueGuide": "task-value"} {
		text, err := os.ReadFile(filepath.Join(shippedSkillsDir(), id, "SKILL.md"))
		if err != nil {
			return nil, err
		}
		out[key] = string(text)
	}
	return out, nil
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
	out := hubToolOutcome{recordID: q.hubFleet.recordID, taskID: optStr(q.hubFleet.taskID), connection: "agent-hub", projectID: project, status: 200, outcome: contract.CallOutcomeOk}
	switch v := result.(type) {
	case taskCreateReply:
		out.taskID = strPtr(v.Id)
	case contract.TaskDetail:
		out.taskID = strPtr(v.Id)
	case contract.TaskDeliveryCheckView:
		out.taskID = strPtr(v.TaskId)
	case contract.SessionStartReply:
		out.taskID = optStr(jsonPathString(q.body, "taskId"))
	case contract.FplanApplyReply:
		out.taskID = optStr(jsonPathString(v.Plan, "taskId"))
	case contract.QuestionAnswerReply:
		out.taskID = optStr(firstString(jsonPathString(jsonBytes(v), "taskId"), jsonPathString(jsonBytes(v), "task_id")))
	case contract.ProblemUpdateReply:
		out.taskID = optStr(jsonPathString(v.Problem.Data, "taskId"))
	case contract.ProblemRecoverReply:
		out.taskID = optStr(jsonPathString(v.Problem.Data, "taskId"))
	}
	if name == "project_create" {
		project = optStr(jsonPathString(q.body, "id"))
	}
	c := q.hubFleet
	if project == nil {
		return unscopedNoVal(q, func() error {
			return insertHubToolRun(q, c.auth, c.sessionID, name, out, c.started.UnixMilli(), time.Since(c.started).Milliseconds())
		})
	}
	return insertHubToolRun(q, c.auth, c.sessionID, name, out, c.started.UnixMilli(), time.Since(c.started).Milliseconds())
}

func hubFleetVerificationAllowed(person *Person, body rawObject) bool {
	if !contract.FleetProductionCaptureTarget(body.text("projectId"), body.text("siteTargetId"), contract.ProductionBrowserOrigin) ||
		string(body["branch"]) != "false" || !fleetCaptureSession(body.text("taskId"), body.text("access"), false, person) {
		return false
	}
	for field := range body {
		if !slices.Contains(hubFleetVerificationFields, field) {
			return false
		}
	}
	return body.text("role") != "" && body.text("role") != "reviewer" && body.text("requestId") != "" && body.text("text") != ""
}
