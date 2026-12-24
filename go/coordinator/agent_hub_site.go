// Outside-agent site access (docs/designs/fleet-project-access.md#outside-agent-site-operations): a site grant names a
// project-http connection (the target, whose credential stays on PDS18), a level and the catalog operations its people's
// outside agents (this file) and the Fleet runs they direct (run_site_call.go) may run with site_call. The gateway's
// site_call reads the site catalog, refuses an operation it does not name, and sends the person, the run and the call
// id with the request.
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
	"fleet/coordinator/db"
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
		"Calls: site_call by a named person's outside agents and by Fleet runs of this project that a named person directs. Fleet refuses an operation outside this list, one the site catalog (GET /api/admin/catalog) does not name, and an owner-only one",
		"Each call sends X-Fleet-Actor (the person's email), X-Fleet-Call-Id and, for a run, X-Fleet-Run; Fleet records the person, operation, status and ids, never bodies",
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
		out = append(out, hubSiteGrant{ID: g.ID, Target: c.Name, Level: g.Level, Operations: slices.Clone(g.Scope.Operations), ExpiresAt: g.expiryMs()})
	}
	return out
}

// siteTargetConns: every connection by name, read unscoped: a site target may be held by another person, and the grant
// and project checks authorize.
func siteTargetConns(q *Request) (map[string]apiConnection, error) {
	all, err := unscoped(q, func() ([]apiConnection, error) { return apiConnectionAll(q) })
	out := map[string]apiConnection{}
	for _, c := range all {
		out[c.Name] = c
	}
	return out, err
}

// grantUntil: until when a grant is valid, in words, for tool descriptions and refusals.
func grantUntil(expiresAt *int64) string {
	if expiresAt == nil {
		return "no expiry"
	}
	return "valid until " + time.UnixMilli(*expiresAt).UTC().Format("2006-01-02 15:04 UTC")
}

// siteGrantLine: one grant as a tool description names it.
func siteGrantLine(project string, g hubSiteGrant) string {
	return fmt.Sprintf("%s/%s (%s, %s): %s", project, g.Target, g.Level, grantUntil(g.ExpiresAt), strings.Join(g.Operations, ", "))
}

func listHubSiteTool(projects []agentHubProject) []mcpserve.Tool {
	var ids, lines []string
	for _, p := range projects {
		if len(p.Sites) == 0 {
			continue
		}
		ids = append(ids, p.ID)
		for _, g := range p.Sites {
			lines = append(lines, siteGrantLine(p.ID, g))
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
	Run       string          `json:"run,omitempty"`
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
	var args struct {
		ProjectID string `json:"projectId"`
		siteAsk
	}
	var asked siteAsk
	_ = json.Unmarshal(rawArgs, &asked)
	out := hubToolOutcome{detail: siteAskDetail(asked)}
	decoder := json.NewDecoder(bytes.NewReader(rawArgs))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return out, fail(400, "Invalid site_call arguments")
	}
	proj, err := a.verifyHubProjectAccess(ctx, auth.person, args.ProjectID)
	if err != nil {
		return out, err
	}
	return a.runSiteCall(ctx, siteCaller{person: auth.person, project: proj.ID, sites: proj.Sites}, args.siteAsk)
}

// siteAsk: what a site_call names, as its caller sent it.
type siteAsk struct {
	Target    string          `json:"target"`
	Operation string          `json:"operation"`
	Params    json.RawMessage `json:"params"`
}

func siteAskDetail(ask siteAsk) *string {
	return new(fmt.Sprintf("target: %s; operation: %s", youtrackAuditText(ask.Target), youtrackAuditText(ask.Operation)))
}

// siteCaller: who calls: the person, the project, that person's live site grants there and, for a Fleet run, its
// execution. sending runs once the call is allowed and before anything reaches the site; its error stops the call.
type siteCaller struct {
	person  *Person
	project string
	sites   []hubSiteGrant
	run     string
	reads   bool // a read-only run: its grants serve read operations only
	sending func(ctx context.Context, grant hubSiteGrant) error
}

// siteNextStep: what the caller does about a refusal of the gateway's site_call.
var siteNextStep = map[string]string{
	"site-operation-unknown":     "Use an operation name of the site's catalog; when the grant lists a name the site dropped, ask the owner for a new site grant.",
	"site-operation-owner-only":  "Only the owner runs it, on the site itself.",
	"site-operation-not-granted": "Ask the owner for a site grant of level write that lists it.",
	"http-route-not-granted":     "Ask the owner to allow this route in the site connection's policy.",
	"site-catalog-unavailable":   "The operation was not sent; call again. If it repeats, report the site as down.",
	"site-catalog-invalid":       "The operation was not sent; the site's catalog must be fixed.",
	"http-policy-unavailable":    "The operation was not sent; the site connection's policy must be fixed.",
	"intake-paused":              "The operation was not sent; the owner paused the site connection.",
	"unreachable":                "The operation was not sent; Fleet's gateway is restarting. Call again in a minute.",
}

// siteGrantHelp: the next step for a person without the grant they need, after what became of one they had.
func (a *App) siteGrantHelp(ctx context.Context, p *Person, project, target string) string {
	ask := " Next step: ask the Fleet owner for a site grant (access_grant_ask, kind site) that names you, then read my_access."
	became, waits := "", false
	err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().AccessGrantList(q.ctx(), project)
		for _, row := range rows {
			g := accessGrantOf(db.AccessGrantGetRow(row))
			if g.Kind != "site" || target != "" && deref(g.Scope.Target) != target || !grantAudienceAllows(g, p) {
				continue
			}
			waits = g.State == "asked"
			switch { // the newest grant that named the person, as created_at orders them
			case g.State == "ready" && g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()):
				became = " Your grant on " + deref(g.Scope.Target) + " expired at " + g.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC") + "."
			case g.State == "revoked" || g.State == "revoking":
				became = " Your grant on " + deref(g.Scope.Target) + " was revoked."
			case waits:
				became = " A grant on " + deref(g.Scope.Target) + " that names you awaits the owner's approval; my_access shows it once approved."
			}
		}
		return err
	})
	switch {
	case err != nil:
		return ask // the refusal stands without its history
	case waits:
		return became
	}
	return became + ask
}

// runSiteCall: one site_call of an outside agent or a Fleet run: the grant checks, the gateway call and its outcome.
func (a *App) runSiteCall(ctx context.Context, c siteCaller, args siteAsk) (hubToolOutcome, error) {
	out := hubToolOutcome{projectID: &c.project}
	// The detail names what was asked as received (NUL removed), and once a grant resolved, the grant, call and status.
	record := func(target, grant, call string, status int64) {
		d := siteAskDetail(siteAsk{Target: target, Operation: args.Operation})
		if grant != "" {
			d = new(fmt.Sprintf("grant: %s; %s; call: %s; status: %d", grant, *d, call, status))
		}
		out.detail = d
	}
	record(args.Target, "", "", 0)
	targets := []string{}
	for _, g := range c.sites {
		if !slices.Contains(targets, g.Target) {
			targets = append(targets, g.Target)
		}
	}
	target := strings.TrimSpace(args.Target)
	switch {
	case len(targets) == 0:
		out.status, out.errorCode = 403, new("no-site-grant")
		return out, fail(403, "Project "+c.project+" has no site grant that names you."+a.siteGrantHelp(ctx, c.person, c.project, target))
	case target == "" && len(targets) > 1:
		return out, fail(400, "Project "+c.project+" grants several site targets ("+strings.Join(targets, ", ")+"); specify target")
	case target == "":
		target = targets[0]
	case !slices.Contains(targets, target):
		out.status, out.errorCode = 403, new("no-site-grant")
		return out, fail(403, "Site target "+target+" is not granted to you on project "+c.project+"."+a.siteGrantHelp(ctx, c.person, c.project, target))
	}
	out.connection = target
	// The grant that lists the operation; a write grant first, so the catalog's write operations pass.
	var grant *hubSiteGrant
	for i, g := range c.sites {
		if g.Target == target && slices.Contains(g.Operations, args.Operation) && (grant == nil || g.Level == "write") {
			grant = &c.sites[i]
		}
	}
	if grant == nil {
		out.status, out.errorCode = 403, new("site-operation-not-granted")
		return out, fail(403, "Operation "+args.Operation+" is not in your site grant on "+target+". my_access lists the operations you have; ask the Fleet owner for a new site grant to add one.")
	}
	out.grantID = grant.ID
	if len(args.Params) > 0 && string(args.Params) != "null" && !bytes.HasPrefix(bytes.TrimSpace(args.Params), []byte("{")) {
		return out, fail(400, "params must be a JSON object")
	}
	call, release, err := siteOpen(ctx, a, target, c.project)
	if err != nil {
		return out, err
	}
	defer release()
	if c.sending != nil {
		if err := c.sending(ctx, *grant); err != nil {
			return out, err
		}
	}
	// After dispatch the gateway's own timeouts govern the call; a disconnected client must not cut off its record.
	line := call(context.WithoutCancel(ctx), siteCallArgs{Operation: args.Operation, Params: args.Params, Actor: c.person.Email, Level: grant.Level, Run: c.run},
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
	if c.reads && deref(line.ErrorCode) == "site-operation-not-granted" {
		msg += ". This run is read-only, so it runs read operations only: leave the write to a run that may write."
	} else if next := siteNextStep[deref(line.ErrorCode)]; next != "" && line.Outcome != contract.CallOutcomeUnknown {
		msg += ". Next step: " + next
	}
	return out, fail(int(max(line.Status, 400)), "Site call failed: "+msg)
}
