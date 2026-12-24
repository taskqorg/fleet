package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"
)

type hubYoutrackGrant struct {
	ID       string   `json:"-"`
	RemoteID string   `json:"-"`
	Project  string   `json:"project"`
	Level    string   `json:"level"`
	Tools    []string `json:"-"`
	Until    *int64   `json:"expiresAt,omitempty"`
}

type hubYoutrackTool struct {
	name, level, description string
	required, optional       []string
}

var hubYoutrackTools = []hubYoutrackTool{
	{"issues_search", "read", "Search issues in the bound YouTrack project.", nil, []string{"query", "skip"}},
	{"issue_get", "read", "Read an issue in the bound YouTrack project.", []string{"issue"}, nil},
	{"issue_comments", "read", "Read issue comments in the bound YouTrack project.", []string{"issue"}, []string{"skip"}},
	{"comment_add", "comment", "Add a comment to an issue in the bound YouTrack project.", []string{"issue", "text"}, nil},
	{"issue_create", "write", "Create an issue in the bound YouTrack project.", []string{"summary"}, []string{"description"}},
	{"issue_update", "write", "Edit an issue's summary or description in the bound YouTrack project.", []string{"issue"}, []string{"summary", "description"}},
}

func youtrackLevelAllows(level, required string) bool {
	return level == required || level == "write" || level == "comment" && required == "read"
}

func youtrackStoredConnection(q *Request) (*apiConnection, error) {
	return unscoped(q, func() (*apiConnection, error) {
		return apiConnectionMaybe(q, "connection:"+youtrackConnection)
	})
}

func youtrackConnectionUsable(c *apiConnection, project string) bool {
	return c.Provider == youtrackConnection && c.Intake == "all" && connAllowedFor(*c, mintRun{ProjectID: &project})
}

func hubYoutrackConnection(q *Request, project string) (*apiConnection, error) {
	c, err := youtrackStoredConnection(q)
	if err != nil || c == nil || !youtrackConnectionUsable(c, project) {
		return nil, err
	}
	return c, nil
}

func requireHubYoutrackLevel(c *apiConnection, level string) error {
	if c == nil {
		return fail(403, "YouTrack connection is unavailable to this Fleet project")
	}
	for _, tool := range hubYoutrackTools {
		if youtrackLevelAllows(level, tool.level) && !slices.Contains(c.Tools, tool.name) {
			return fail(403, "YouTrack connection needs "+tool.name+" for "+level+" access")
		}
	}
	return nil
}

// youtrackSetupTools: the connection tools that installing and attaching the outside-access app needs (comment and write).
var youtrackSetupTools = []string{"project_apps", "project_app_attach"}

// youtrackConnectionMissing names, with its fix, each stored connection precondition a grant of level lacks: the
// connection itself and every tool the level serves or provisions with. Stored state only: no YouTrack call.
func youtrackConnectionMissing(q *Request, project, level string) ([]string, error) {
	c, err := youtrackStoredConnection(q)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return []string{"the YouTrack connection is missing (fix: connect YouTrack)"}, nil
	}
	var out []string
	if !youtrackConnectionUsable(c, project) {
		out = append(out, "the YouTrack connection is not allowed for this project (fix: intake all and this project in its access)")
	}
	need := func(name string) {
		if !slices.Contains(c.Tools, name) {
			out = append(out, "connection tool "+name+" is missing (fix: grant it on the YouTrack connection)")
		}
	}
	for _, tool := range hubYoutrackTools {
		if youtrackLevelAllows(level, tool.level) {
			need(tool.name)
		}
	}
	if level != "read" {
		for _, name := range youtrackSetupTools {
			need(name)
		}
	}
	return out, nil
}

// bindYoutrackAccessGrant checks the stored preconditions of a YouTrack grant and refuses with one 400 that lists every
// missing item and its fix (docs/designs/fleet-project-access.md#outside-agent-youtrack-access).
func bindYoutrackAccessGrant(q *Request, project, server, level string, payload *accessGrantPayload) error {
	key := payload.Scope.YoutrackProject
	if server != "" || !sameScope(payload.Scope, contract.AccessScope{YoutrackProject: key}) {
		return fail(400, "YouTrack grants use scope.youtrackProject and no access server")
	}
	var missing []string
	if !outsideAgentsAllowed(projectSettingsOf(q, project)) {
		missing = append(missing, "the project does not allow outside agents (fix: allow outside agents in the project settings)")
	}
	rows, err := q.db().YoutrackBindingsActive(q.ctx(), &project)
	if err != nil {
		return err
	}
	var binding *db.YoutrackBinding
	ambiguous := false
	for _, row := range rows {
		b := row.YoutrackBinding
		if (key != nil && !strings.EqualFold(b.RemoteProjectKey, *key)) || b.Instance != youtrackInstance ||
			!youtrackProjectKey.MatchString(b.RemoteProjectKey) || !youtrackEntityID.MatchString(b.RemoteProjectID) {
			continue
		}
		if binding != nil && binding.RemoteProjectID != b.RemoteProjectID {
			ambiguous = true
		}
		if binding == nil {
			binding = &b
		}
	}
	switch {
	case ambiguous:
		missing = append(missing, "several YouTrack projects are bound (fix: set scope.youtrackProject to one bound project key)")
	case binding == nil:
		missing = append(missing, "no active YouTrack binding matches this project and scope (fix: bind the YouTrack project)")
	}
	conn, err := youtrackConnectionMissing(q, project, level)
	if err != nil {
		return err
	}
	missing = append(missing, conn...)
	if len(missing) > 0 {
		return fail(400, "The YouTrack grant cannot be asked yet: "+strings.Join(missing, "; "))
	}
	payload.YoutrackBinding = binding.ID
	payload.YoutrackProjectID = binding.RemoteProjectID
	payload.Scope.YoutrackProject = &binding.RemoteProjectKey
	return nil
}

// Active grants are joined to their original binding. Repointing a binding
// cannot transfer a person's existing access to the new YouTrack project.
func hubYoutrackGrants(q *Request, p *Person, project string, grants []accessGrant) ([]hubYoutrackGrant, error) {
	if len(grants) == 0 {
		return nil, nil
	}
	c, err := hubYoutrackConnection(q, project)
	if err != nil || c == nil {
		return nil, err
	}
	rows, err := q.db().YoutrackBindingsActive(q.ctx(), &project)
	if err != nil {
		return nil, err
	}
	var active []hubYoutrackGrant
	for _, g := range grants {
		idx := slices.IndexFunc(rows, func(row db.YoutrackBindingsActiveRow) bool {
			b := row.YoutrackBinding
			return b.ID == g.YoutrackBinding && b.RemoteProjectID == g.YoutrackProjectID &&
				b.Instance == youtrackInstance && youtrackProjectKey.MatchString(b.RemoteProjectKey)
		})
		if idx < 0 || p != nil && !grantAudienceAllows(g, p) || requireHubYoutrackLevel(c, g.Level) != nil {
			continue
		}
		b := rows[idx].YoutrackBinding
		grant := hubYoutrackGrant{ID: g.ID, RemoteID: b.RemoteProjectID, Project: b.RemoteProjectKey, Level: g.Level}
		if g.ExpiresAt != nil {
			grant.Until = new(g.ExpiresAt.UnixMilli())
		}
		for _, tool := range hubYoutrackTools {
			if youtrackLevelAllows(g.Level, tool.level) {
				grant.Tools = append(grant.Tools, tool.name)
			}
		}
		if len(grant.Tools) > 0 {
			active = append(active, grant)
		}
	}
	return active, nil
}

func listHubYoutrackTools(projects []agentHubProject) []mcpserve.Tool {
	var tools []mcpserve.Tool
	for _, tool := range hubYoutrackTools {
		var ids, lines []string
		for _, p := range projects {
			for _, g := range p.Youtrack {
				if !slices.Contains(g.Tools, tool.name) {
					continue
				}
				if !slices.Contains(ids, p.ID) {
					ids = append(ids, p.ID)
				}
				lines = append(lines, p.ID+"/"+g.Project+" ("+hubValidUntil(g.Until)+")")
			}
		}
		if len(ids) == 0 {
			continue
		}
		props := map[string]hubSchemaProp{
			"projectId":       hubProjectProp(ids),
			"youtrackProject": {Type: "string", Description: "Bound YouTrack project key. Required when this tool has access to multiple bindings in the Fleet project."},
		}
		for _, key := range append(slices.Clone(tool.required), tool.optional...) {
			props[key] = hubSchemaProp{Type: "string"}
		}
		if _, ok := props["skip"]; ok {
			props["skip"] = hubSchemaProp{Type: "integer", Minimum: new(0)}
		}
		if _, ok := props["issue"]; ok {
			props["issue"] = hubSchemaProp{Type: "string", Description: "YouTrack issue key or database ID."}
		}
		tools = append(tools, mcpserve.Tool{
			Name: "youtrack_" + tool.name, Description: tool.description + " Granted: " + strings.Join(lines, "; "),
			InputSchema: jsonBytes(hubToolSchema{Type: "object", Properties: props, Required: append([]string{"projectId"}, tool.required...)}),
		})
	}
	return tools
}

type hubYoutrackArgs struct {
	ProjectID       string  `json:"projectId"`
	YoutrackProject string  `json:"youtrackProject"`
	Issue           string  `json:"issue"`
	Query           string  `json:"query"`
	Skip            int     `json:"skip"`
	Text            string  `json:"text"`
	Summary         *string `json:"summary"`
	Description     *string `json:"description"`
}

func (a *App) dispatchHubYoutrackTool(ctx context.Context, auth *hubAuthContext, tool string, rawArgs json.RawMessage) (hubToolOutcome, error) {
	out := hubToolOutcome{connection: youtrackConnection}
	var args hubYoutrackArgs
	// History records what the call asked for, also when it is refused, even for
	// arguments that fail strict decoding below.
	var asked hubYoutrackArgs
	_ = json.Unmarshal(rawArgs, &asked)
	if tool == "issues_search" {
		d := "query: " + youtrackAuditText(asked.Query)
		out.detail = &d
	} else if tool != "issue_create" {
		ref := youtrackAuditText(asked.Issue) // empty stays recorded as empty
		out.detail = &ref
	}
	decoder := json.NewDecoder(bytes.NewReader(rawArgs))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return out, fail(400, "Invalid YouTrack arguments")
	}
	proj, err := a.verifyHubProjectAccess(ctx, auth.person, args.ProjectID)
	if err != nil {
		return out, err
	}
	out.projectID = &proj.ID
	var grant hubYoutrackGrant
	for _, g := range proj.Youtrack {
		if !slices.Contains(g.Tools, tool) || (args.YoutrackProject != "" && !strings.EqualFold(g.Project, args.YoutrackProject)) {
			continue
		}
		if grant.RemoteID != "" && grant.RemoteID != g.RemoteID {
			return out, fail(400, "Specify youtrackProject to select a granted binding")
		}
		grant = g
	}
	if grant.RemoteID == "" {
		return out, fail(403, "No active YouTrack grant allows this action")
	}
	out.grantID = grant.ID
	call, release, err := youtrackOpen(ctx, a, proj.ID)
	if err != nil {
		return out, err
	}
	defer release()

	line, err := runHubYoutrackTool(ctx, call, tool, grant, args, auth.person, &out.detail)
	out.callID, out.status, out.outcome, out.errorCode = line.CallId, line.Status, line.Outcome, line.ErrorCode
	out.failureClasses, out.result = line.CallFailureClasses, line.Output
	if line.TokenSha256 != nil {
		out.tokenRef = callTokenRef("run-token:" + *line.TokenSha256)
	}
	return out, err
}

type hubYoutrackProviderArgs struct {
	BoundProject string  `json:"boundProject,omitempty"`
	Issue        string  `json:"issue,omitempty"`
	Query        string  `json:"query,omitempty"`
	Skip         *int    `json:"skip,omitempty"`
	Text         string  `json:"text,omitempty"`
	Summary      *string `json:"summary,omitempty"`
	Description  *string `json:"description,omitempty"`
}

// youtrackAuditText is the recorded text of the spec: the caller's string exactly as
// received, only NUL removed (PostgreSQL jsonb refuses it). Never trim or cap it.
func youtrackAuditText(s string) string {
	return strings.ReplaceAll(s, "\x00", "")
}

// hubYoutrackAttribution is the line every outside-agent comment ends with: the
// shared "Fleet Agents" login wrote it, so the text names the person.
func hubYoutrackAttribution(p *Person) string {
	who := p.Email
	if n := strings.TrimSpace(p.Name); n != "" && n != p.Email {
		who = n + " (" + p.Email + ")"
	}
	return "\n\n— " + who + " via Fleet"
}

func runHubYoutrackTool(ctx context.Context, call youtrackCall, tool string, grant hubYoutrackGrant, args hubYoutrackArgs, person *Person, detail **string) (contract.CallLine, error) {
	params := hubYoutrackProviderArgs{BoundProject: grant.RemoteID}
	var resolved string // readable ID, recorded only once the provider call succeeded
	switch tool {
	case "issues_search":
		// YouTrack needs an explicit operator between the project term and a group.
		// Rows of another project are dropped below either way.
		params.Query = "project: {" + grant.Project + "}"
		if query := strings.TrimSpace(args.Query); query != "" {
			params.Query += " and (" + query + ")"
		}
		params.Skip = &args.Skip
	case "issue_create":
		if args.Summary == nil || strings.TrimSpace(*args.Summary) == "" {
			return contract.CallLine{}, fail(400, "summary is required")
		}
	case "issue_get", "issue_comments", "comment_add", "issue_update":
		ref := strings.TrimSpace(args.Issue)
		if !youtrackEntityID.MatchString(ref) && !youtrackIssueKey.MatchString(ref) {
			return contract.CallLine{}, fail(400, "A YouTrack issue key or database ID is required")
		}
		issue, err := youtrackRead[youtrackIssue](ctx, call, "handoff_issue", map[string]string{"issue": ref})
		if errors.Is(err, errNotFound) || err == nil && (issue.Project.ID != grant.RemoteID || !youtrackEntityID.MatchString(issue.ID)) {
			return contract.CallLine{}, fail(403, "Issue is outside the bound YouTrack project or unavailable")
		}
		if err != nil {
			return contract.CallLine{}, err
		}
		params.Issue = issue.ID
		resolved = issue.Key
		if tool == "issue_comments" {
			params.Skip = &args.Skip
		}
		if tool == "comment_add" {
			if strings.TrimSpace(args.Text) == "" {
				return contract.CallLine{}, fail(400, "text is required")
			}
			// The transactional project handler resolves the current readable ID.
			params.Issue = issue.Key
			params.Text = args.Text + hubYoutrackAttribution(person)
		}
		if tool == "issue_update" && args.Summary == nil && args.Description == nil {
			return contract.CallLine{}, fail(400, "summary or description is required")
		}
	}
	if tool == "issue_create" || tool == "issue_update" {
		params.Summary, params.Description = args.Summary, args.Description
	}
	if args.Skip < 0 {
		return contract.CallLine{}, fail(400, "skip must be nonnegative")
	}

	// The mutation routes enforce the immutable project ID. Collection reads
	// include the current project on each result and check it before returning.
	if tool == "issues_search" || tool == "issue_comments" {
		params.BoundProject = ""
	}
	line := call(ctx, "outside_"+tool, params)
	if line.Outcome != contract.CallOutcomeOk {
		if line.Outcome == contract.CallOutcomeUnknown {
			return line, fail(503, "YouTrack outcome is unknown. Check the issue before retrying a write.")
		}
		status := int(line.Status)
		if status < 400 || status > 599 {
			status = 503
		}
		return line, fail(status, "YouTrack refused or could not complete the request")
	}
	if tool == "issue_create" {
		if made, ok := jsonAs[youtrackIssue](line.Output); ok && made.Key != "" {
			*detail = &made.Key
		}
	}
	if tool == "issues_search" || tool == "issue_comments" {
		var rows []json.RawMessage
		if json.Unmarshal(line.Output, &rows) != nil || rows == nil {
			return line, fail(503, "Invalid YouTrack response")
		}
		kept := rows[:0]
		for _, row := range rows {
			match, ok := jsonAs[struct {
				Project youtrackRef `json:"project"`
				Issue   struct {
					Project youtrackRef `json:"project"`
				} `json:"issue"`
			}](row)
			if !ok {
				continue
			}
			project := match.Project.ID
			if tool == "issue_comments" {
				project = match.Issue.Project.ID
			}
			if project == grant.RemoteID {
				kept = append(kept, row)
			}
		}
		line.Output = jsonBytes(kept)
	}
	if resolved != "" {
		*detail = &resolved
	}
	return line, nil
}
