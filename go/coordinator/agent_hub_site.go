// Outside-agent site access (docs/designs/fleet-project-access.md#outside-agent-site-operations): a site grant names a
// project-http connection (the target, whose credential stays on PDS18), a level and the catalog operations its people's
// outside agents may run through the hub tool site_call. The gateway's site_call reads the site catalog, refuses an
// operation it does not name, and sends the person and the call id with the request.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/mcpserve"
)

const siteCallTool = "site_call"

var siteOperationName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,99}$`)

// hubSiteGrant: one site grant the hub serves a person: its target, level and operations.
type hubSiteGrant struct {
	ID         string   `json:"id"`
	Target     string   `json:"target"`
	Level      string   `json:"level"`
	Operations []string `json:"operations"`
	ExpiresAt  *int64   `json:"expiresAt,omitempty"`
}

// siteTarget: the project-http connection a site grant names, open to the project.
func siteTarget(q *Request, project, name string) (*apiConnection, error) {
	if !connName.MatchString(name) {
		return nil, fail(400, "A site grant names its target: a project-http connection")
	}
	c, err := unscoped(q, func() (*apiConnection, error) { return apiConnectionMaybe(q, "connection:"+name) })
	if err != nil {
		return nil, err
	}
	if c == nil || !siteTargetUsable(*c, project) {
		return nil, fail(400, "Target "+name+" is not a project-http connection open to project "+project)
	}
	return c, nil
}

func siteTargetUsable(c apiConnection, project string) bool {
	return c.Provider == contract.ProjectHTTPProvider && c.HTTP != nil && slices.Contains(c.Access.Projects, project)
}

// siteScopeCheck: a site grant has no server, level read or write, and a scope of a target and operation names only.
func siteScopeCheck(q *Request, project, server, level string, s *contract.AccessScope) error {
	if server != "" || level != "read" && level != "write" {
		return fail(400, "A site grant names no server and has level read or write")
	}
	if s.Database != nil || len(s.Tables)+len(s.Paths)+len(s.Exclude) > 0 || accessPGOnly(s) || s.YoutrackProject != nil {
		return fail(400, "A site scope names target and operations only")
	}
	if s.Target == nil {
		return fail(400, "A site scope names its target")
	}
	if len(s.Operations) == 0 || len(s.Operations) > 100 {
		return fail(400, "A site scope names 1 to 100 operations")
	}
	seen := map[string]bool{}
	for _, op := range s.Operations {
		if !siteOperationName.MatchString(op) || seen[op] {
			return fail(400, "Bad or repeated operation "+op)
		}
		seen[op] = true
	}
	_, err := siteTarget(q, project, *s.Target)
	return err
}

// siteRecipe: what a site grant allows, as the approval card and access_grants show it.
func siteRecipe(g accessGrant) []string {
	out := []string{
		"Site target " + deref(g.Scope.Target) + ": a project-http connection; its credential stays on PDS18 and never reaches the caller",
		"Operations: " + strings.Join(g.Scope.Operations, ", "),
		"Calls: site_call through the outside agent hub only. Fleet refuses an operation outside this list, one the site catalog (GET /api/admin/catalog) does not name, and an owner-only one",
		"Each call sends X-Fleet-Actor (the person's email) and X-Fleet-Call-Id; Fleet records the person, operation, status and ids, never bodies",
	}
	if g.Level == "read" {
		out = append(out, "Read only: an operation the catalog marks write is refused")
	}
	if len(g.People) > 0 {
		out = append(out, "People: "+strings.Join(g.People, ", "))
	}
	if g.ExpiresAt != nil {
		out = append(out, "Expires: "+g.ExpiresAt.UTC().Format(time.RFC3339))
	} else {
		out = append(out, "Expires: never (no expiry set)")
	}
	return out
}

// hubSiteGrants: the project's ready, unexpired site grants that name p and whose target still serves the project. A
// viewer gets read grants only.
func hubSiteGrants(p *Person, grants []accessGrant, conns map[string]apiConnection) []hubSiteGrant {
	var out []hubSiteGrant
	for _, g := range grants {
		c, ok := conns[deref(g.Scope.Target)]
		if !ok || !siteTargetUsable(c, g.ProjectID) || !grantAudienceAllows(g, p) || g.Level == "write" && isViewer(p) {
			continue
		}
		grant := hubSiteGrant{ID: g.ID, Target: c.Name, Level: g.Level, Operations: slices.Clone(g.Scope.Operations)}
		if g.ExpiresAt != nil {
			grant.ExpiresAt = new(g.ExpiresAt.UnixMilli())
		}
		out = append(out, grant)
	}
	return out
}

func listHubSiteTool(projects []agentHubProject) []mcpserve.Tool {
	var ids, lines []string
	for _, p := range projects {
		if len(p.Sites) == 0 {
			continue
		}
		ids = append(ids, p.ID)
		for _, g := range p.Sites {
			lines = append(lines, fmt.Sprintf("%s/%s (%s): %s", p.ID, g.Target, g.Level, strings.Join(g.Operations, ", ")))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return []mcpserve.Tool{{
		Name: siteCallTool,
		Description: "Run one operation of a project's site through a site grant that names you. The site's catalog decides the method and route; " +
			"the site records you as the actor. Every call is recorded in Fleet with your name, without its params or reply. Granted: " + strings.Join(lines, "; "),
		InputSchema: jsonBytes(hubToolSchema{
			Type:     "object",
			Required: []string{"projectId", "operation"},
			Properties: map[string]hubSchemaProp{
				"projectId": hubProjectProp(ids),
				"target":    {Type: "string", Description: "The site target; required when the project grants more than one"},
				"operation": {Type: "string", Description: "An operation name the grant lists"},
				"params":    {Type: "object", Description: "The operation's params: path ids by name, the rest as query (reads) or JSON body (writes)"},
			},
		}),
	}}
}

// siteCall runs the gateway's site_call on target with the call's nonce; the line carries the call id even without a
// receipt.
type siteCall func(ctx context.Context, args siteCallArgs, nonce string) contract.CallLine

type siteCallArgs struct {
	Operation string          `json:"operation"`
	Params    json.RawMessage `json:"params,omitempty"`
	Actor     string          `json:"actor"`
	Level     string          `json:"level"`
}

var siteOpen = func(ctx context.Context, a *App, target, project string) (siteCall, func(), error) {
	if gatewayURL() == "" {
		return nil, nil, fail(503, "Site gateway is unavailable")
	}
	token, release, err := readTokenForActor(ctx, a, target, project, "coordinator")
	if err != nil {
		return nil, nil, fail(503, "Could not open the site connection "+target)
	}
	return func(ctx context.Context, args siteCallArgs, nonce string) contract.CallLine {
		t := gatewayTarget(token, false)
		if t.Header == nil {
			t.Header = map[string]string{}
		}
		t.Header[contract.GatewayWriteNonceHeader] = nonce
		line := gatewayCallTarget(ctx, t, target, siteCallTool, args)
		if line.CallId == "" {
			line.CallId = contract.GatewayWriteCallID(token, nonce)
		}
		return line
	}, release, nil
}

func (a *App) dispatchHubSiteCall(ctx context.Context, auth *hubAuthContext, rawArgs json.RawMessage) (hubToolOutcome, error) {
	out := hubToolOutcome{}
	var args struct {
		ProjectID string          `json:"projectId"`
		Target    string          `json:"target"`
		Operation string          `json:"operation"`
		Params    json.RawMessage `json:"params"`
	}
	var asked struct {
		Target    string `json:"target"`
		Operation string `json:"operation"`
	}
	_ = json.Unmarshal(rawArgs, &asked)
	// The detail names what was asked as received (NUL removed), and once a grant resolved, the grant, call and status.
	record := func(target, grant, call string, status int64) {
		d := fmt.Sprintf("target: %s; operation: %s", youtrackAuditText(target), youtrackAuditText(asked.Operation))
		if grant != "" {
			d = fmt.Sprintf("grant: %s; %s; call: %s; status: %d", grant, d, call, status)
		}
		out.detail = &d
	}
	record(asked.Target, "", "", 0)
	decoder := json.NewDecoder(bytes.NewReader(rawArgs))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return out, fail(400, "Invalid site_call arguments")
	}
	proj, err := a.verifyHubProjectAccess(ctx, auth.person, args.ProjectID)
	if err != nil {
		return out, err
	}
	out.projectID = &proj.ID
	targets := []string{}
	for _, g := range proj.Sites {
		if !slices.Contains(targets, g.Target) {
			targets = append(targets, g.Target)
		}
	}
	target := strings.TrimSpace(args.Target)
	switch {
	case len(targets) == 0:
		out.status, out.errorCode = 403, new("no-site-grant")
		return out, fail(403, "Project "+proj.ID+" has no site grant that names you")
	case target == "" && len(targets) > 1:
		return out, fail(400, "Project "+proj.ID+" grants several site targets ("+strings.Join(targets, ", ")+"); specify target")
	case target == "":
		target = targets[0]
	case !slices.Contains(targets, target):
		out.status, out.errorCode = 403, new("no-site-grant")
		return out, fail(403, "Site target "+target+" is not granted to you on project "+proj.ID)
	}
	out.connection = target
	// The grant that lists the operation; a write grant first, so the catalog's write operations pass.
	var grant *hubSiteGrant
	for i, g := range proj.Sites {
		if g.Target == target && slices.Contains(g.Operations, args.Operation) && (grant == nil || g.Level == "write") {
			grant = &proj.Sites[i]
		}
	}
	if grant == nil {
		out.status, out.errorCode = 403, new("site-operation-not-granted")
		return out, fail(403, "Operation "+args.Operation+" is not in your site grant on "+target)
	}
	out.grantID = grant.ID
	if len(args.Params) > 0 && string(args.Params) != "null" && !bytes.HasPrefix(bytes.TrimSpace(args.Params), []byte("{")) {
		return out, fail(400, "params must be a JSON object")
	}
	call, release, err := siteOpen(ctx, a, target, proj.ID)
	if err != nil {
		return out, err
	}
	defer release()
	// After dispatch the gateway's own timeouts govern the call; a disconnected client must not cut off its record.
	line := call(context.WithoutCancel(ctx), siteCallArgs{Operation: args.Operation, Params: args.Params, Actor: auth.person.Email, Level: grant.Level},
		strings.ReplaceAll(newID(), "-", ""))
	out.callID, out.status, out.outcome, out.errorCode = line.CallId, line.Status, line.Outcome, line.ErrorCode
	out.failureClasses, out.result = line.CallFailureClasses, line.Output
	if line.TokenSha256 != nil {
		out.tokenRef = callTokenRef("run-token:" + *line.TokenSha256)
	}
	record(target, grant.ID, line.CallId, line.Status)
	if line.Outcome == contract.CallOutcomeOk {
		return out, nil
	}
	msg := firstString(deref(line.ErrorCode), string(line.Outcome))
	var refusal struct {
		Reason string `json:"reason"`
	}
	switch {
	case line.Outcome == contract.CallOutcomeUnknown:
		msg += ": the site call's outcome is unknown. Check the site before retrying a write."
	case json.Unmarshal(line.Output, &refusal) == nil && refusal.Reason != "":
		msg += ": " + refusal.Reason
	case len(line.Output) > 0:
		reply := string(line.Output)
		if len(reply) > 2048 {
			reply = reply[:2048] + "..."
		}
		msg += ": " + reply // the site's own refusal, so the agent can correct the params
	}
	return out, fail(int(max(line.Status, 400)), "Site call failed: "+msg)
}
