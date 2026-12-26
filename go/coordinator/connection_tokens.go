// Personal bearer tokens and per-run gateway token minting/revocation.
package main

import (
	"encoding/json"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

// connectionsTokenCreate (owner, §4): a long-lived bearer for the owner's interactive sessions; the value is answered
// once. Full access (owner, grant "*" such as site-agents) mints during development; directedBy records the real actor.
func connectionsTokenCreate(q *Request, r *contract.ConnectionsTokenCreateRequest) (any, error) {
	name := r.Name
	if !connName.MatchString(name) {
		return nil, fail(400, "Expected token name")
	}
	toks, err := runTokensPersonal(q)
	if err != nil {
		return nil, err
	}
	for _, t := range toks {
		if deref(t.Personal) == name && !t.revoked() {
			return nil, fail(409, "Token name in use")
		}
	}
	exec, director := "token:"+name, directorOf(q)
	g, err := mintGrantFor(q, mintRun{ExecutionID: &exec, DirectedBy: &director, Personal: &name}, append([]string{}, r.Connections...))
	if err != nil {
		return nil, err
	}
	if g.Token == nil {
		return nil, fail(409, "No usable connection: "+strings.Join(g.Refused, ", "))
	}
	return struct {
		mintGrant
		Name string `json:"name"`
	}{g, name}, nil
}

// connectionsTokenSet replaces a live personal token's connections with the same checks as a mint, keeping its value:
// a dev session's token gains a new connection (fleet-postgres) without a new file on every host. It answers the
// specs, never the value.
func connectionsTokenSet(q *Request, r *contract.ConnectionsTokenSetRequest) (contract.ConnectionsTokenSetReply, error) {
	var no contract.ConnectionsTokenSetReply
	toks, err := runTokensPersonal(q)
	if err != nil {
		return no, err
	}
	for _, t := range toks {
		if deref(t.Personal) != r.Name || t.revoked() {
			continue
		}
		// The token keeps its director: its calls stay attributed to whoever minted it.
		g, err := mintSpecs(q, mintRun{ExecutionID: t.ExecutionID, DirectedBy: t.DirectedBy, Personal: t.Personal}, append([]string{}, r.Connections...))
		if err != nil {
			return no, err
		}
		if len(g.names) == 0 {
			return no, fail(409, "No usable connection: "+strings.Join(g.Refused, ", "))
		}
		t.Connections, t.FileDownloads = g.names, g.fileDownloads
		if err := runTokenPut(q, t); err != nil {
			return no, err
		}
		publish(q)
		return replyAs[contract.ConnectionsTokenSetReply](struct {
			Name        string     `json:"name"`
			Refused     []string   `json:"refused"`
			Connections []connSpec `json:"connections"`
		}{r.Name, g.Refused, g.Connections}, nil)
	}
	return no, fail(404, "Unknown token")
}

func connectionsTokenList(q *Request) (contract.ConnectionsTokenListReply, error) {
	out := contract.ConnectionsTokenListReply{Tokens: []contract.TokenInfo{}}
	toks, err := runTokensPersonal(q)
	if err != nil {
		return out, err
	}
	for _, t := range toks {
		if t.Personal != nil {
			out.Tokens = append(out.Tokens, contract.TokenInfo{Name: *t.Personal, Connections: jsonBytes(t.Connections), CreatedAt: orNull(t.CreatedAt),
				RevokedAt: orNull(t.RevokedAt), DirectedBy: jsonBytes(t.DirectedBy)})
		}
	}
	return out, nil
}

func connectionsTokenRevoke(q *Request, r *contract.ConnectionsTokenRevokeRequest) (contract.ConnectionsTokenRevokeReply, error) {
	var no contract.ConnectionsTokenRevokeReply
	toks, err := runTokensPersonal(q)
	if err != nil {
		return no, err
	}
	n := 0
	for _, t := range toks {
		if deref(t.Personal) == r.Name && !t.revoked() {
			t.RevokedAt = jsonBytes(nowMs())
			if err := runTokenPut(q, t); err != nil {
				return no, err
			}
			n++
		}
	}
	if n == 0 {
		return no, fail(404, "Unknown token")
	}
	publish(q)
	return contract.ConnectionsTokenRevokeReply{Name: r.Name, Revoked: true}, nil
}

// mintRun: what a run token is minted for: its execution, director, project, experiment and pipeline run, and its
// marks (a pipeline step's, a person's named token, Fleet's own reads).
type mintRun struct {
	ExecutionID, DirectedBy, ProjectID, ExperimentID, PipelineRunID, Personal, SystemActor *string
	SubscriptionHolder                                                                     *string
	SessionRole, SessionProfile                                                            string
	Step                                                                                   bool
	ReadOnly                                                                               bool // its session or this turn has read access
}

// coordinatorOnlyAllowed: the pin write connection (pins_publish.go) goes only to the coordinator's own read token,
// never to an agent, a pipeline or a person's run, whatever its access lists (owner's restriction, 2026-11-26).
func coordinatorOnlyAllowed(connection string, run mintRun) bool {
	if connection != pinsWriteConn {
		return true
	}
	return deref(run.SystemActor) == "coordinator" && strings.HasPrefix(deref(run.ExecutionID), pinsWriteConn+"-read:") &&
		run.DirectedBy == nil && run.Personal == nil && run.PipelineRunID == nil && run.ExperimentID == nil
}

// Per-run tokens (§4): granted are the requested connections that exist, take intake and whose access names the run.
// connGrantOf: the holder and access of a connection (delivery.go); false when there is none.
func connGrantOf(c *apiConnection) (apiConnection, bool) {
	if c == nil {
		return apiConnection{}, false
	}
	return apiConnection{Name: c.Name, Holder: c.Holder, Access: c.Access, Provider: c.Provider, Tools: c.Tools}, true
}

func connAllowedFor(c apiConnection, r mintRun) bool {
	a := c.Access
	if c.Provider == contract.ProjectHTTPProvider {
		project := deref(r.ProjectID)
		if project == "" || project == "*" || !slices.Contains(a.Projects, project) {
			return false
		}
		return !contract.ProjectHTTPSiteOnly(c.Provider, c.Tools) ||
			r.Personal == nil && r.PipelineRunID == nil && r.ExperimentID == nil &&
				contract.ProjectHTTPSiteService(c.Name, deref(r.ExecutionID), project, deref(r.SystemActor), deref(r.DirectedBy))
	}
	has := func(list []string, v *string) bool { return v != nil && slices.Contains(list, *v) }
	if len(a.People)+len(a.groupIDs()) == 0 && len(a.Projects) == 0 && len(a.Experiments) == 0 {
		return c.Holder != "" && c.Holder == firstString(deref(r.SubscriptionHolder), deref(r.DirectedBy))
	}
	all := "*"
	return has(a.People, r.DirectedBy) || has(a.Projects, &all) || has(a.Projects, r.ProjectID) || has(a.Experiments, r.ExperimentID)
}

// mintGrant: what a mint answers: the token (nil when nothing was granted), the refused names and each granted
// connection as its client sees it.
type mintGrant struct {
	Token       *string    `json:"token"`
	Refused     []string   `json:"refused"`
	Connections []connSpec `json:"connections"`
}

// connSpec, toolSpec: a granted connection and its tools as the client's MCP server serves them; file and idempotent
// tell the client the transfer mode and how an edge error reads (its MCP server keeps them from the model), the waits
// let it outwait the gateway (§9).
type connSpec struct {
	Name         string          `json:"name"`
	Instructions json.RawMessage `json:"instructions"`
	Tools        []toolSpec      `json:"tools"`
	Limits       *connWaits      `json:"limits,omitempty"`
}

type toolSpec struct {
	Name        string                    `json:"name"`
	Description json.RawMessage           `json:"description"`
	InputSchema json.RawMessage           `json:"inputSchema"`
	Idempotent  bool                      `json:"idempotent"`
	File        *contract.GatewayFileMode `json:"file,omitempty"`
}

func connectionToolSpec(name string, tool contract.GatewayTool) toolSpec {
	return toolSpec{Name: name, Description: orNull(tool.Rest["description"]), InputSchema: orNull(tool.Rest["inputSchema"]),
		Idempotent: tool.Idempotent, File: tool.File}
}

type connWaits struct {
	StallMs  *int64 `json:"stallMs,omitempty"`
	AnswerMs *int64 `json:"answerMs,omitempty"`
}

func mintGrantFor(q *Request, run mintRun, requested []string) (mintGrant, error) {
	g, err := mintSpecs(q, run, requested)
	if err != nil || len(g.names) == 0 {
		return g.mintGrant, err
	}
	token := randomToken()
	sha := sha256hex([]byte(token))
	project := run.ProjectID
	if project != nil && *project == "" {
		project = nil
	}
	names := g.names
	if len(g.bugsinkProjects) > 0 {
		// A coordinator or gateway rolled back to an older build must deny this scope.
		names = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == bugsinkConn })
	}
	row := runToken{ID: "run-token:" + sha, Sha256: sha, ExecutionID: run.ExecutionID, DirectedBy: run.DirectedBy, ProjectID: project,
		ExperimentID: run.ExperimentID, PipelineRunID: run.PipelineRunID, Connections: names, CreatedAt: jsonBytes(nowMs()), FileDownloads: g.fileDownloads,
		Step: run.Step, SubscriptionHolder: run.SubscriptionHolder, Personal: run.Personal, SystemActor: run.SystemActor, BugsinkProjects: g.bugsinkProjects, RefusedTools: g.refusedTools} // systemActor: its calls are Fleet's own activity (connRecord)
	if err := runTokenPut(q, row); err != nil {
		return mintGrant{}, err
	}
	publish(q)
	g.Token = &token
	return g.mintGrant, nil
}

// mintSpecs: what a mint of requested for run grants: the connection names, their client specs, the refused names
// and the connections whose tools download files; no token yet.
type mintedSpecs struct {
	mintGrant
	names, fileDownloads, bugsinkProjects []string
	refusedTools                          []string
	projectWorker                         bool
}

func mintSpecs(q *Request, run mintRun, requested []string) (mintedSpecs, error) {
	projectWorker, bugsinkProjects, err := workerBugsinkScopes(q, run)
	if err != nil {
		return mintedSpecs{}, err
	}
	if projectWorker {
		requested = slices.DeleteFunc(slices.Clone(requested), func(name string) bool { return name == bugsinkConn })
		if len(bugsinkProjects) > 0 {
			requested = append(requested, bugsinkConn)
		}
	}
	requested, err = accessExpand(q, run, requested)
	if err != nil {
		return mintedSpecs{}, err
	}
	seen, uniq := map[string]bool{}, []string{}
	for _, r := range requested {
		if !seen[r] {
			seen[r] = true
			uniq = append(uniq, r)
		}
	}
	granted := []apiConnection{}
	for _, name := range uniq {
		c, err := apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return mintedSpecs{}, err
		}
		if c != nil && c.Intake == "all" && runConnectionAllowed(q, *c, run) &&
			(!projectWorker || name != bugsinkConn || c.Provider == bugsinkConn) {
			granted = append(granted, *c)
		}
	}
	if len(granted) == 0 {
		return mintedSpecs{mintGrant: mintGrant{Refused: uniq, Connections: []connSpec{}}, projectWorker: projectWorker}, nil
	}
	var refusedTools []string
	if deref(run.ExecutionID) != "" {
		refusedTools = agentRefusedTools
	}
	if slices.ContainsFunc(granted, func(c apiConnection) bool { return c.Provider == serverCommandsProvider }) {
		reviewer := presetSettingsOf(projectSettingsOf(q, deref(run.ProjectID))).Roles["reviewer"]
		if runChangesNothing(run, reviewer) {
			refusedTools = append(slices.Clone(refusedTools), serverChangeTools...)
		}
	}
	names, specs, refused := []string{}, []connSpec{}, []string{}
	var fileDownloads []string
	for _, c := range granted {
		names = append(names, c.Name)
		if contract.ForgeHygieneProvider(c.Provider) || contract.ProjectHTTPSiteOnly(c.Provider, c.Tools) {
			continue // the trusted service gets the token, never an ordinary connection spec
		}
		p := gatewayProviders[c.Provider]
		spec := connSpec{Name: c.Name, Instructions: orNull(p.Rest["instructions"]), Tools: []toolSpec{}}
		if c.Provider == serverCommandsProvider {
			spec.Instructions, err = serverInstructions(q, c.Name, spec.Instructions, !slices.Contains(refusedTools, "server_restart"))
			if err != nil {
				return mintedSpecs{}, err
			}
		}
		for _, t := range c.Tools {
			tool, ok := p.Tools[t]
			if !ok || tool.CoordinatorRequires != nil || slices.Contains(refusedTools, t) {
				continue
			}
			spec.Tools = append(spec.Tools, connectionToolSpec(t, tool))
			if tool.File != nil && *tool.File == contract.GatewayFileModeDownload && !slices.Contains(fileDownloads, c.Name) {
				fileDownloads = append(fileDownloads, c.Name)
			}
		}
		if l, err := c.limits(); err == nil && (l.StallMs != nil || l.AnswerMs != nil) {
			spec.Limits = &connWaits{StallMs: l.StallMs, AnswerMs: l.AnswerMs}
		}
		specs = append(specs, spec)
	}
	for _, n := range uniq {
		if !slices.Contains(names, n) {
			refused = append(refused, n)
		}
	}
	if !slices.Contains(names, bugsinkConn) {
		bugsinkProjects = nil
	}
	return mintedSpecs{mintGrant: mintGrant{Refused: refused, Connections: specs}, names: names, fileDownloads: fileDownloads,
		bugsinkProjects: bugsinkProjects, refusedTools: refusedTools, projectWorker: projectWorker}, nil
}

func connAllowedForPerson(q *Request, c apiConnection, run mintRun) bool {
	if connAllowedFor(c, run) {
		return true
	}
	if len(c.Access.groupIDs()) == 0 || run.DirectedBy == nil || c.Provider == contract.ProjectHTTPProvider {
		return false
	}
	p, err := resolveAccessTx(q.ctx(), q.tx, *run.DirectedBy)
	return err == nil && hasNamedSource(audienceSource(p, nil, c.Access.groupIDs()))
}

func runConnectionAllowed(q *Request, c apiConnection, run mintRun) bool {
	if contract.ForgeHygieneProvider(c.Provider) || contract.ForgeHygieneProvider(c.Name) {
		if !contract.ForgeHygieneService(c.Name, c.Provider, deref(run.ExecutionID), deref(run.ProjectID), deref(run.SystemActor), deref(run.DirectedBy)) ||
			run.Personal != nil || run.PipelineRunID != nil || run.ExperimentID != nil {
			return false
		}
	}
	if !coordinatorOnlyAllowed(c.Name, run) || !(connAllowedForPerson(q, c, run) || accessTokenAllowed(q, c, run)) {
		return false
	}
	if !isAccessProvider(c.Provider) {
		return true
	}
	g, err := accessGrantServing(q, c.Name)
	if err != nil {
		return false
	}
	if g == nil || !grantRestricted(*g) {
		return true // the gateway separately checks that its snapshot contains ready access
	}
	p, err := resolveAccessTx(q.ctx(), q.tx, deref(run.DirectedBy))
	return err == nil && mayAccessProjectID(p, g.ProjectID) && grantAudienceAllows(*g, p)
}

func revokeTokens(q *Request, executionID string) error {
	n, err := q.db().RevokeExecutionTokens(q.ctx(), db.RevokeExecutionTokensParams{At: float64(nowMs()), ExecutionID: executionID})
	if err != nil {
		return err
	}
	if n > 0 {
		publish(q)
	}
	return nil
}

// At start no api step call of an earlier process is in flight: their tokens are revoked.
func revokeSteps(q *Request) error {
	return q.db().RevokeStepTokensBefore(q.ctx(), db.RevokeStepTokensBeforeParams{At: float64(nowMs()), Started: float64(processStarted)})
}

// runTokenForStart keeps a minted token's value in its own row for the hand-out and returns the row's id, which the
// start command stores in the token's place.
func runTokenForStart(q *Request, value string) (string, error) {
	t, err := runTokenMaybe(q, "run-token:"+sha256hex([]byte(value)))
	if err != nil {
		return "", err
	}
	if t == nil {
		return "", errNotFound
	}
	t.Value = &value
	return t.ID, runTokenUpdatePayload(q, *t)
}

// startWithRunToken puts the token's value into a start command that goes to its host (runTokenForStart).
func startWithRunToken(q *Request, command rawObject) error {
	var payload rawObject
	if rawText(command["kind"]) != string(contract.CommandKindStart) || json.Unmarshal(command["payload"], &payload) != nil {
		return nil
	}
	id := rawText(payload["runToken"])
	if !strings.HasPrefix(id, "run-token:") {
		return nil // no token, or a start stored before the value moved
	}
	t, err := runTokenMaybe(q, id)
	if err != nil {
		return err
	}
	delete(payload, "runToken")
	if t != nil && t.Value != nil {
		payload["runToken"] = jsonBytes(*t.Value)
	}
	command["payload"] = jsonBytes(payload)
	return nil
}
