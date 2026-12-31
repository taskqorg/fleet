// A project's API connections and files grants for outside agents
// (docs/designs/fleet-project-access.md#outside-agent-connections): connection_tools lists them with their tools,
// connection_call calls one through the gateway with the agent connection's own token. A file, or a reply above the
// hub's cap, becomes an artifact of the project and the caller gets a short-lived link to it.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"fleet/contract"
	"fleet/mcpserve"
)

const (
	hubConnectionTools = "connection_tools"
	hubConnectionCall  = "connection_call"
	hubFileLinkTTL     = 15 * time.Minute
)

// hubConnection: one connection of a project that its outside agents may use now.
type hubConnection struct {
	Name      string   `json:"name"`
	Provider  string   `json:"provider"`
	Tools     []string `json:"tools"`
	ExpiresAt *int64   `json:"expiresAt,omitempty"`
}

// hubConnectionProvider: whether connection_call may serve the provider at all. The others have their own hub tools
// with narrower checks (databases, Bugsink, YouTrack, sites, server commands) or belong to the coordinator alone (Telegram).
func hubConnectionProvider(provider string) bool {
	switch provider {
	case "project-mysql", "project-postgres", bugsinkConn, youtrackConnection, telegramConn, serverCommandsProvider, contract.ProjectHTTPProvider:
		return false
	}
	return gatewayProviders[provider].Tools != nil
}

// outsideConnections: the connections a project's settings offer to outside agents; none by default.
func outsideConnections(settings rawObject) []string {
	var names []string
	if json.Unmarshal(settings["outsideConnections"], &names) != nil {
		return nil
	}
	return names
}

// hubConnections: the connections of project that p's outside agents may use: those the project's outsideConnections
// names, as far as a Fleet run of the project directed by p could hold them now. A viewer directs no runs: none.
func hubConnections(q *Request, p *Person, project string, settings rawObject, conns []apiConnection) ([]hubConnection, error) {
	names := outsideConnections(settings)
	if len(names) == 0 || isViewer(p) {
		return nil, nil
	}
	out := []hubConnection{}
	for _, c := range conns {
		if !slices.Contains(names, c.Name) || c.Intake != "all" || !hubConnectionProvider(c.Provider) ||
			!runConnectionAllowed(q, c, mintRun{DirectedBy: &p.Email, ProjectID: &project}) {
			continue
		}
		offered := hubConnection{Name: c.Name, Provider: c.Provider, Tools: []string{}}
		if isAccessProvider(c.Provider) {
			g, err := accessGrantServing(q, c.Name)
			if err != nil {
				return nil, err
			}
			if g == nil || g.ProjectID != project {
				continue
			}
			if whole, err := grantCoversProject(q, *g); err != nil {
				return nil, err
			} else if !whole {
				continue
			}
			offered.ExpiresAt = g.expiryMs()
		}
		for _, name := range c.Tools {
			// Uploads read a file of the caller's machine, which the hub does not reach.
			if t, ok := gatewayProviders[c.Provider].Tools[name]; ok && t.CoordinatorRequires == nil && (t.File == nil || *t.File == contract.GatewayFileModeDownload) {
				offered.Tools = append(offered.Tools, name)
			}
		}
		if len(offered.Tools) > 0 {
			out = append(out, offered)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// hubRoute: which way to reach something of a project, and why.
type hubRoute struct {
	ProjectID   string   `json:"projectId"`
	Route       string   `json:"route"` // "hub", "local" or "none"
	Connection  string   `json:"connection,omitempty"`
	Tools       []string `json:"tools,omitempty"`
	LocalAgents []string `json:"localAgents,omitempty"` // local connectors <machine>-<harness> that hold the connection now
	Reason      string   `json:"reason"`
}

// hubRoutes: per project the hub serves to p, the hub as the entry, and for a YouTrack write grant the one operation it
// cannot run, attachment_add of a file of the caller's machine, with p's local connectors that may run it now. A project
// the hub does not serve gets no route, so outsideAgents off never points at a local one. It grants nothing.
// ponytail: names YouTrack alone; add a provider here when the hub offers one with another upload tool.
func hubRoutes(q *Request, p *Person, projects []agentHubProject) ([]hubRoute, error) {
	conns, err := apiConnectionAll(q)
	if err != nil {
		return nil, err
	}
	tokens, err := runTokensPersonal(q)
	if err != nil {
		return nil, err
	}
	var holders []string
	for _, t := range tokens {
		name := deref(t.Personal)
		if t.revoked() || deref(t.DirectedBy) != p.Email || !localAgentName.MatchString(name) || !slices.Contains(t.Connections, youtrackConnection) {
			continue
		}
		if slices.ContainsFunc(conns, func(c apiConnection) bool {
			return c.Name == youtrackConnection && c.Intake == "all" && runConnectionAllowed(q, c, mintRun{DirectedBy: &p.Email, Personal: &name})
		}) {
			holders = append(holders, name)
		}
	}
	sort.Strings(holders)
	holders = slices.Compact(holders)
	role := firstString(strings.Join(p.Roles, ", "), "project member")
	out := []hubRoute{}
	for _, project := range projects {
		out = append(out, hubRoute{ProjectID: project.ID, Route: "hub", Reason: "Fleet Hub is the primary entry: the project is open to " + strings.ToLower(contract.Vocabulary.Glossary["externalAgent"].Plural) + " and your role (" +
			role + ") reaches it. Use the Hub for every tool it lists for this project."})
		var write []string
		for _, g := range project.Youtrack {
			if g.Level == "write" {
				write = append(write, g.Project)
			}
		}
		if len(write) == 0 || isViewer(p) { // a viewer writes nothing, whatever level its grant has
			continue
		}
		route := hubRoute{ProjectID: project.ID, Route: "local", Connection: youtrackConnection, Tools: []string{"attachment_add"}, LocalAgents: holders,
			Reason: "The Hub cannot read a file of your machine. Use the youtrack connector of this machine if it is listed here. Fleet records the call under your name, " +
				"but YouTrack shows it as its shared user fleet-agents. The connector is not bound to a project, so attach only to issues of " + strings.Join(write, ", ") + ". Do not send again through it a write the Hub may already have sent."}
		if len(holders) == 0 {
			route.Route = "none"
			route.Reason = "The Hub cannot read a file of your machine, and no live local connector of yours holds youtrack. " +
				"The Fleet owner or a full-access person can connect one. Do not use another person's connector or key."
		}
		out = append(out, route)
	}
	return out, nil
}

// grantCoversProject: every person of the grant's project may use it. What connection_call reads from a files grant
// becomes an artifact the people of the project can read, so a grant that names only some of them is not served there.
// Someone with full access is not counted: they read every project and decide its grants.
func grantCoversProject(q *Request, g accessGrant) (bool, error) {
	if len(g.People)+len(g.Groups) == 0 {
		return true, nil
	}
	return unscoped(q, func() (bool, error) {
		for _, known := range q.peopleSnapshot().list() {
			p, err := resolveAccessTx(q.ctx(), q.tx, known.Email) // with the projects and groups the list does not hold
			var refused *HTTPError
			if errors.As(err, &refused) {
				continue // an ended service grant or a removed person opens no project
			}
			if err != nil {
				return false, err
			}
			if !fullAccess(p) && mayAccessProjectID(p, g.ProjectID) && !grantAudienceAllows(g, p) {
				return false, nil
			}
		}
		return true, nil
	})
}

// hubDatabasesGranted: each database connection of the projects and until when it is valid, for sql_schema and sql_query.
func hubDatabasesGranted(projects []agentHubProject) string {
	lines := []string{}
	for _, p := range projects {
		for _, name := range p.readable() {
			lines = append(lines, p.ID+"/"+name+" ("+grantUntil(p.databaseUntil[name])+")")
		}
	}
	return " Granted: " + strings.Join(lines, "; ")
}

func listHubConnectionTools(projects []agentHubProject) []mcpserve.Tool {
	ids, lines := []string{}, []string{}
	for _, p := range projects {
		if len(p.Connections) == 0 {
			continue
		}
		ids = append(ids, p.ID)
		for _, c := range p.Connections {
			lines = append(lines, fmt.Sprintf("%s/%s (%s): %s", p.ID, c.Name, grantUntil(c.ExpiresAt), strings.Join(c.Tools, ", ")))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return []mcpserve.Tool{{
		Name:        hubConnectionTools,
		Description: "Read the API connections and file access a project offers to external agents: each connection's rules, tools and their arguments, and until when it is valid. Read a tool here before its first connection_call.",
		InputSchema: jsonBytes(hubToolSchema{Type: "object", Required: []string{"projectId"}, Properties: map[string]hubSchemaProp{
			"projectId":  hubProjectProp(ids),
			"connection": {Type: "string", Description: "Optional connection name; without it all of the project's"},
		}}),
	}, {
		Name: hubConnectionCall,
		Description: "Call one tool of a project's API connection or file access. Fleet holds the key and records the call with your name; a provider may bill it to the project. " +
			"A file, or a reply above 64 KiB, is stored as an artifact of the project and answered as a link you can download with an ordinary GET for 15 minutes; artifact_get gives a new link. " +
			"If you lost the answer, look before you repeat: history_view of the project lists the call when it has ended, and its detail names the artifact with the reply (artifact_get) when your connection had closed or you had asked again meanwhile. " +
			"The same call is refused while the first one runs. " +
			"After an unknown outcome check with the provider's read tools before repeating a call that creates something. Granted: " + strings.Join(lines, "; "),
		InputSchema: jsonBytes(struct {
			Type                 string         `json:"type"`
			Required             []string       `json:"required"`
			Properties           map[string]any `json:"properties"`
			AdditionalProperties bool           `json:"additionalProperties"`
		}{Type: "object", Required: []string{"projectId", "connection", "tool"}, Properties: map[string]any{
			"projectId":   hubProjectProp(ids),
			"connection":  hubSchemaProp{Type: "string", Description: "Connection name"},
			"tool":        hubSchemaProp{Type: "string", Description: "Tool of that connection"},
			"meshyV2Read": hubSchemaProp{Type: "boolean", Description: "Fleet Meshy pre-cutover only: read v2 balance through the existing balance grant. Require apiVersion v2 in the reply."},
			"arguments": struct {
				Type                 string `json:"type"`
				Description          string `json:"description"`
				AdditionalProperties bool   `json:"additionalProperties"`
			}{"object", "The tool's arguments, as connection_tools describes them", true},
		}}),
	}}
}

// ambiguousMeshyV2Read checks the already decoded request before repeated
// members can hide a v2 opt-in or an argument. Ordinary calls keep their decoder.
func ambiguousMeshyV2Read(raw json.RawMessage) bool {
	if !bytes.Contains(raw, []byte("true")) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	_, _ = dec.Token()
	seen := make(map[string]bool)
	var requested, invalid bool
	for dec.More() {
		member, _ := dec.Token()
		field := member.(string) // raw was decoded as an object by the caller
		var value json.RawMessage
		_ = dec.Decode(&value)
		if strings.EqualFold(field, "meshyV2Read") && bytes.Equal(value, []byte("true")) {
			requested = true
		}
		switch field {
		case "projectId", "connection", "tool", "arguments", "meshyV2Read":
			invalid = invalid || seen[field]
			seen[field] = true
		default:
			invalid = true
		}
	}
	return requested && invalid
}

func (a *App) dispatchHubConnection(ctx context.Context, auth *hubAuthContext, tool string, rawArgs json.RawMessage) (hubToolOutcome, error) {
	var args struct {
		ProjectID   string          `json:"projectId"`
		Connection  string          `json:"connection"`
		Tool        string          `json:"tool"`
		Arguments   json.RawMessage `json:"arguments"`
		MeshyV2Read bool            `json:"meshyV2Read"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return hubToolOutcome{}, fail(400, "Invalid arguments")
	}
	if tool == hubConnectionCall && ambiguousMeshyV2Read(rawArgs) {
		return hubToolOutcome{}, fail(400, "The Meshy v2 check received an unknown or repeated field")
	}
	proj, err := a.verifyHubProjectAccess(ctx, auth.person, args.ProjectID)
	if err != nil {
		return hubToolOutcome{}, err
	}
	pid := proj.ID
	names := []string{}
	for _, c := range proj.Connections {
		names = append(names, c.Name)
	}
	var conn *hubConnection
	if i := slices.Index(names, args.Connection); i >= 0 {
		conn = &proj.Connections[i]
	} else if args.Connection != "" || tool == hubConnectionCall {
		return hubToolOutcome{projectID: &pid, status: 403, errorCode: new("connection-not-offered")}, fail(403, "Connection "+youtrackAuditText(args.Connection)+
			" is not offered to your "+strings.ToLower(contract.Vocabulary.Glossary["externalAgent"].Label)+" on project "+pid+" (offered: "+firstString(strings.Join(names, ", "), "none")+
			"). Either the project's setting outsideConnections does not name it, the connection's access does not cover you, its grant expired, or its files grant names only some of the project's people (a stored file would be readable by all of them). Next step: read my_access, then ask the Fleet owner.")
	}
	if tool == hubConnectionTools {
		return hubToolOutcome{projectID: &pid, result: hubConnectionSpecs(proj.Connections, conn)}, nil
	}
	// A call refused here never reached the provider: its record names the connection in the detail only, so a budget of
	// the connection's calls does not count it.
	out := hubToolOutcome{projectID: &pid, meshyV2Read: args.MeshyV2Read, detail: new("connection: " + conn.Name + "; tool: " + youtrackAuditText(args.Tool))}
	if !slices.Contains(conn.Tools, args.Tool) {
		out.status, out.errorCode = 403, new("tool-not-offered")
		return out, fail(403, "Connection "+conn.Name+" has no tool "+youtrackAuditText(args.Tool)+". Its tools: "+strings.Join(conn.Tools, ", "))
	}
	detail := new("tool: " + args.Tool)
	if args.MeshyV2Read {
		if pid != "fleet" || conn.Name != contract.MeshyV2ReadConnection || conn.Provider != "meshy" || args.Tool != contract.MeshyV2ReadTool {
			return out, fail(400, "The Meshy v2 check requires Fleet's existing Meshy balance grant")
		}
		detail = new(*detail + "; Meshy API v2 pre-cutover read")
	}
	if isNull(args.Arguments) {
		args.Arguments = json.RawMessage(`{}`)
	}
	if jsonKind(args.Arguments) != '{' {
		return out, fail(400, "arguments must be a JSON object")
	}
	if args.MeshyV2Read && len(recOf(args.Arguments)) != 0 {
		return out, fail(400, "The Meshy balance check accepts no arguments")
	}
	if isAccessProvider(conn.Provider) { // the record of a file read names the file; a provider call's arguments are not kept
		detail = new(*detail + "; path: " + youtrackAuditText(rawText(recOf(args.Arguments)["path"])))
	}
	token, err := a.hub().loadRunToken(auth.connID)
	if err != nil {
		out.status, out.errorCode = 503, new("token-unavailable")
		return out, fail(503, "This agent connection has no gateway token. Next step: disconnect it in Fleet and connect again.")
	}
	spec := gatewayProviders[conn.Provider].Tools[args.Tool]
	meshySubmit := conn.Provider == "meshy" && spec.Job != nil
	callTool := args.Tool
	if args.MeshyV2Read {
		callTool += contract.MeshyV2ReadSuffix
	}
	running, end := a.hub().beginCall(auth.connID, pid, conn.Name, callTool, args.Arguments)
	if end == nil {
		out.status, out.errorCode = 409, new("already-running")
		next := " Repeat the call only when neither that entry nor the provider shows that it succeeded."
		if meshySubmit {
			next = " Use Meshy read tools to confirm the task. Do not repeat the submit if its outcome is unclear."
		}
		return out, fail(409, "The same call is still running since "+running.at.UTC().Format(time.RFC3339)+", so Fleet did not send it again. Next step: wait, then read history_view of project "+pid+
			": when the call has ended its detail names the artifact with the reply (artifact_get)."+next)
	}
	defer end()
	target := gatewayTarget(token, spec.Idempotent)
	// The hub names the call, so its record and the gateway's line are one execution even when the answer is lost.
	nonce := strings.ReplaceAll(newID(), "-", "")
	if target.Header == nil {
		target.Header = map[string]string{}
	}
	target.Header[contract.GatewayWriteNonceHeader] = nonce
	// After dispatch the gateway's own timeouts govern the call: a client that leaves must not cut a paid call's record.
	callCtx := context.WithoutCancel(ctx)
	if spec.File != nil {
		if !a.hub().acquireDB(auth.connID) {
			out.status, out.errorCode = 429, new("concurrency-limit")
			return out, fail(429, "At most 2 concurrent database or file calls per agent connection; call again when one ends")
		}
		defer a.hub().releaseDB(auth.connID)
		dir, err := os.MkdirTemp("", "fleet-hub-") // 0700: only the coordinator reads the file
		if err != nil {
			return out, err
		}
		defer os.RemoveAll(dir)
		line := contract.GatewayDownload(callCtx, target, conn.Name, args.Tool, args.Arguments, contract.Download{Root: dir})
		grantRefused(conn.Name, args.Tool, line)
		out = hubGatewayOutcome(line, token, &pid)
		out.detail, out.connection, out.providerTool = detail, conn.Name, args.Tool
		if line.Outcome != contract.CallOutcomeOk {
			return out, hubConnectionFailure(line, meshySubmit)
		}
		var saved struct {
			Path string `json:"path"`
			refFile
		}
		if err := json.Unmarshal(line.Output, &saved); err != nil || saved.Path == "" {
			return out, fail(502, "The gateway answered no file; call again")
		}
		return a.hubConnectionStored(callCtx, auth, out, saved.Path, saved.refFile)
	}
	var line contract.CallLine
	if args.MeshyV2Read {
		// An old gateway refuses the suffix without saying anything about the v1 tool grant.
		line = contract.GatewayCall(callCtx, target, conn.Name, callTool, args.Arguments)
	} else {
		line = gatewayCallTarget(callCtx, target, conn.Name, args.Tool, args.Arguments)
	}
	if line.CallId == "" {
		line.CallId = contract.GatewayWriteCallID(token, nonce)
	}
	out = hubGatewayOutcome(line, token, &pid)
	out.detail, out.connection, out.providerTool, out.sharedRow = detail, conn.Name, args.Tool, true
	out.meshyV2Read = args.MeshyV2Read
	if line.Outcome != contract.CallOutcomeOk {
		return out, hubConnectionFailure(line, meshySubmit)
	}
	// A reply nobody may have read is kept too: the caller left, or already asked for the same call again.
	fits := len(jsonBytes(line.Output)) <= agentHubMaxReplyBytes // as the hub writes it: escaping can grow a reply
	if fits && ctx.Err() == nil && !running.repeated.Load() {
		return out, nil
	}
	dir, err := os.MkdirTemp("", "fleet-hub-")
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "reply.json")
	if err := os.WriteFile(file, line.Output, 0o600); err != nil {
		return out, err
	}
	stored, err := a.hubConnectionStored(callCtx, auth, out, file, refFile{Name: conn.Name + "-" + args.Tool + ".json", MimeType: "application/json"})
	if fits && ctx.Err() == nil { // the caller is still here: it gets the reply itself, whatever became of the copy
		if err == nil {
			out.detail = stored.detail
		}
		return out, nil
	}
	return stored, err
}

// hubRunningCall: one connection call in flight; repeated: the same call was asked for again meanwhile.
type hubRunningCall struct {
	at       time.Time
	repeated atomic.Bool
}

// beginCall enters a call as running until end is called. When the agent connection already runs the same call, end is
// nil and that call is marked repeated.
func (h *agentHubState) beginCall(connID, project, connection, tool string, args json.RawMessage) (call *hubRunningCall, end func()) {
	var same any // the arguments whatever their key order and spacing
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	_ = d.Decode(&same)
	key := string(jsonBytes([]any{connID, project, connection, tool, same}))
	h.mu.Lock()
	defer h.mu.Unlock()
	if first := h.running[key]; first != nil {
		first.repeated.Store(true)
		return first, nil
	}
	call = &hubRunningCall{at: time.Now()}
	h.running[key] = call
	return call, func() {
		h.mu.Lock()
		delete(h.running, key)
		h.mu.Unlock()
	}
}

// hubConnectionSpecs: the connections (or the one asked) with their rules and tools, as a run's client sees them.
func hubConnectionSpecs(all []hubConnection, one *hubConnection) any {
	if one != nil {
		all = []hubConnection{*one}
	}
	type spec struct {
		connSpec
		ExpiresAt *int64 `json:"expiresAt,omitempty"`
	}
	out := struct {
		Connections []spec `json:"connections"`
		Note        string `json:"note"`
	}{[]spec{}, "Call them with connection_call. The rules are written for Fleet runs; here a file, or a reply above 64 KiB, comes back as a download link, " +
		"and the artifact named with it can be a pipeline input."}
	for _, c := range all {
		p := gatewayProviders[c.Provider]
		s := spec{connSpec: connSpec{Name: c.Name, Instructions: orNull(p.Rest["instructions"]), Tools: []toolSpec{}}, ExpiresAt: c.ExpiresAt}
		for _, name := range c.Tools {
			s.Tools = append(s.Tools, connectionToolSpec(name, p.Tools[name]))
		}
		out.Connections = append(out.Connections, s)
	}
	return out
}

// hubConnectionFailure: a failed call's reason and what to do next.
func hubConnectionFailure(line contract.CallLine, meshySubmit bool) error {
	msg := firstString(deref(line.ErrorCode), string(line.Outcome))
	if len(line.Output) > 0 {
		reply := strings.ToValidUTF8(string(line.Output), "")
		if len(reply) > 2048 {
			reply = strings.ToValidUTF8(reply[:2048], "") + "..."
		}
		msg += ": " + reply // the provider's or the gateway's own words, so the agent can correct the arguments
	}
	switch {
	case line.Outcome == contract.CallOutcomeUnknown && meshySubmit:
		msg += ". The submit outcome is unknown. Use Meshy read tools to confirm the task. Do not submit again."
	case line.Outcome == contract.CallOutcomeUnknown:
		msg += ". The outcome is unknown: check with the provider's read tools before repeating a call that creates something."
	case deref(line.ErrorCode) == "not-granted":
		msg += ". The access changed a moment ago; call again in a minute, then read my_access."
	}
	return fail(int(max(line.Status, 400)), "Connection call failed: "+msg)
}

// hubFile binds a download to an artifact and a live project grant. Sensitive links also require the original connection.
type hubFile struct {
	artifact, project, person, conn string
	until                           time.Time
	fleetScreenshot                 bool
}

type hubFileReply struct {
	ArtifactID string `json:"artifactId"`
	Name       string `json:"name"`
	MediaType  string `json:"mediaType"`
	Size       int64  `json:"size"`
	Sha256     string `json:"sha256"`
	URL        string `json:"url"`
	ValidUntil string `json:"urlValidUntil"`
	refPart
	// artifact_get of a picture or a clip: its stored preview.
	Thumbnail *hubFileReply `json:"thumbnail,omitempty"`
	// artifact_get of a site screenshot only.
	CaptureObservation *captureReadback `json:"captureObservation,omitempty"`
}

func (a *App) hubConnectionStored(ctx context.Context, auth *hubAuthContext, out hubToolOutcome, file string, meta refFile) (hubToolOutcome, error) {
	id, _, err := pipelineRefStore(scopedRequest(ctx, a, scopedPerson(auth.person, *out.projectID)), *out.projectID, file, meta)
	var x *Artifact
	if err == nil {
		x, err = artifactRow(ctx, a, id)
	}
	if err != nil {
		reason := "the artifact store did not answer"
		var refused *HTTPError
		if errors.As(err, &refused) {
			reason = refused.Msg
		}
		out.outcome, out.status, out.errorCode = contract.CallOutcomeError, 502, new("reply-not-stored")
		return out, fail(502, "The call succeeded, but Fleet could not store its reply: "+reason+". Do not repeat a call that creates something; check with the provider's read tools.")
	}
	out.detail = new(deref(out.detail) + "; artifact: " + id)
	link := a.hubFileLink(ctx, auth, *out.projectID, x)
	link.refPart = meta.refPart
	out.result = link
	return out, nil
}

// hubFileLink opens a download link for artifact x of project. The link is the credential, so it ends soon; Fleet keeps
// only the hash of its token, in memory: a restart ends it, and artifact_get gives a new one.
func (a *App) hubFileLink(ctx context.Context, auth *hubAuthContext, project string, x *Artifact) hubFileReply {
	token, until := randomToken(), time.Now().Add(hubFileLinkTTL)
	h := a.hub()
	h.mu.Lock()
	for k, f := range h.files {
		if time.Now().After(f.until) {
			delete(h.files, k)
		}
	}
	h.files[sha256hex([]byte(token))] = hubFile{artifact: x.ID, project: project, person: auth.person.Email, conn: auth.connID, until: until,
		fleetScreenshot: fleetScreenshot(ctx, a, x)}
	h.mu.Unlock()
	return hubFileReply{ArtifactID: x.ID, Name: x.Name, MediaType: x.MediaType, Size: x.Size, Sha256: x.ContentHash,
		URL: a.hubOrigin() + "/mcp?file=" + token, ValidUntil: until.UTC().Format(time.RFC3339)}
}

var hubFileName = regexp.MustCompile(`[^\w.-]+`)

// agentHubFile serves a download link: always as an attachment that no browser runs.
func (a *App) agentHubFile(w http.ResponseWriter, r *http.Request, token string) {
	h := a.hub()
	h.mu.Lock()
	f, ok := h.files[sha256hex([]byte(token))]
	h.mu.Unlock()
	gone := func() {
		http.Error(w, "This link has ended. Next step: artifact_get with the artifact id gives a new one.", http.StatusNotFound)
	}
	if !ok || time.Now().After(f.until) {
		gone()
		return
	}
	if f.fleetScreenshot {
		auth, ok := a.authenticateHubBearer(w, r)
		if !ok {
			return
		}
		if auth.connID != f.conn || auth.person.Email != f.person || !fleetScreenshotReader(auth.person) {
			gone()
			return
		}
	}
	p, err := a.resolveAccess(r.Context(), f.person)
	if err == nil {
		_, err = a.verifyHubProjectAccess(r.Context(), p, f.project)
	}
	if err == nil { // disconnecting the agent ends its links
		err = a.store.Read(r.Context(), nil, func(q *Request) error {
			c, err := q.db().AgentConnectionGet(q.ctx(), f.conn)
			if err == nil && c.RevokedAt != nil {
				err = errNotFound
			}
			return err
		})
	}
	if err != nil || f.fleetScreenshot && !fleetScreenshotReader(p) {
		gone()
		return
	}
	x, open, err := artifactRead(fleetScreenshotReadContext(r.Context(), f.fleetScreenshot), a, f.artifact, nil)
	if err != nil {
		http.Error(w, "The file is not available now; try again in a minute", http.StatusServiceUnavailable)
		return
	}
	if deref(x.ProjectID) != f.project || fleetScreenshot(r.Context(), a, x) != f.fleetScreenshot {
		gone()
		return
	}
	err = streamed(r.Context(), open, "application/octet-stream", func(h http.Header) int {
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Disposition", `attachment; filename="`+hubFileName.ReplaceAllString(x.Name, "_")+`"`)
		h.Set("Content-Length", strconv.FormatInt(x.Size, 10))
		return http.StatusOK
	})(w)
	if err != nil {
		http.Error(w, "The file is not available now; try again in a minute", http.StatusServiceUnavailable)
	}
}

// clientWriter counts the time a response's writes wait for the client to take the bytes.
type clientWriter struct {
	http.ResponseWriter
	wait time.Duration
}

func (c *clientWriter) Write(b []byte) (int, error) {
	from := time.Now()
	n, err := c.ResponseWriter.Write(b)
	c.wait += time.Since(from)
	return n, err
}
