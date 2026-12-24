// A project's API connections and files grants for outside agents
// (docs/designs/fleet-project-access.md#outside-agent-connections): connection_tools lists them with their tools,
// connection_call calls one through the gateway with the agent connection's own token. A file, or a reply above the
// hub's cap, becomes an artifact of the project and the caller gets a short-lived link to it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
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
// with narrower checks (databases, Bugsink, YouTrack, sites) or belong to the coordinator alone (Telegram).
func hubConnectionProvider(provider string) bool {
	switch provider {
	case "project-mysql", "project-postgres", bugsinkConn, youtrackConnection, telegramConn, contract.ProjectHTTPProvider:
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
			if g.ExpiresAt != nil {
				offered.ExpiresAt = new(g.ExpiresAt.UnixMilli())
			}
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

// hubValidUntil: until when an access is valid, as a tool description names it.
func hubValidUntil(expiresAt *int64) string {
	if expiresAt == nil {
		return "no expiry"
	}
	return "valid until " + time.UnixMilli(*expiresAt).UTC().Format("2006-01-02 15:04 UTC")
}

// hubDatabasesGranted: each database connection of the projects and until when it is valid, for sql_schema and sql_query.
func hubDatabasesGranted(projects []agentHubProject) string {
	lines := []string{}
	for _, p := range projects {
		for _, name := range p.readable() {
			lines = append(lines, p.ID+"/"+name+" ("+hubValidUntil(p.databaseUntil[name])+")")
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
			lines = append(lines, fmt.Sprintf("%s/%s (%s): %s", p.ID, c.Name, hubValidUntil(c.ExpiresAt), strings.Join(c.Tools, ", ")))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return []mcpserve.Tool{{
		Name:        hubConnectionTools,
		Description: "Read the API connections and file access a project offers to outside agents: each connection's rules, tools and their arguments, and until when it is valid. Read a tool here before its first connection_call.",
		InputSchema: jsonBytes(hubToolSchema{Type: "object", Required: []string{"projectId"}, Properties: map[string]hubSchemaProp{
			"projectId":  hubProjectProp(ids),
			"connection": {Type: "string", Description: "Optional connection name; without it all of the project's"},
		}}),
	}, {
		Name: hubConnectionCall,
		Description: "Call one tool of a project's API connection or file access. Fleet holds the key and records the call with your name; a provider may bill it to the project. " +
			"A file, or a reply above 64 KiB, is stored as an artifact of the project and answered as a link you can download with an ordinary GET for 15 minutes; artifact_get gives a new link. " +
			"After an unknown outcome check with the provider's read tools before repeating a call that creates something. Granted: " + strings.Join(lines, "; "),
		InputSchema: jsonBytes(struct {
			Type                 string         `json:"type"`
			Required             []string       `json:"required"`
			Properties           map[string]any `json:"properties"`
			AdditionalProperties bool           `json:"additionalProperties"`
		}{Type: "object", Required: []string{"projectId", "connection", "tool"}, Properties: map[string]any{
			"projectId":  hubProjectProp(ids),
			"connection": hubSchemaProp{Type: "string", Description: "Connection name"},
			"tool":       hubSchemaProp{Type: "string", Description: "Tool of that connection"},
			"arguments": struct {
				Type                 string `json:"type"`
				Description          string `json:"description"`
				AdditionalProperties bool   `json:"additionalProperties"`
			}{"object", "The tool's arguments, as connection_tools describes them", true},
		}}),
	}}
}

func (a *App) dispatchHubConnection(ctx context.Context, auth *hubAuthContext, tool string, rawArgs json.RawMessage) (hubToolOutcome, error) {
	var args struct {
		ProjectID  string          `json:"projectId"`
		Connection string          `json:"connection"`
		Tool       string          `json:"tool"`
		Arguments  json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return hubToolOutcome{}, fail(400, "Invalid arguments")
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
			" is not offered to your outside agent on project "+pid+" (offered: "+firstString(strings.Join(names, ", "), "none")+
			"). Either the project's setting outsideConnections does not name it, the connection's access does not cover you, or its grant expired. Next step: read my_access, then ask the Fleet owner.")
	}
	if tool == hubConnectionTools {
		return hubToolOutcome{projectID: &pid, noTruncate: true, result: hubConnectionSpecs(proj.Connections, conn)}, nil
	}
	out := hubToolOutcome{projectID: &pid, connection: conn.Name}
	if !slices.Contains(conn.Tools, args.Tool) {
		out.status, out.errorCode = 403, new("tool-not-offered")
		return out, fail(403, "Connection "+conn.Name+" has no tool "+youtrackAuditText(args.Tool)+". Its tools: "+strings.Join(conn.Tools, ", "))
	}
	out.detail = new("tool: " + args.Tool)
	if isNull(args.Arguments) {
		args.Arguments = json.RawMessage(`{}`)
	}
	if jsonKind(args.Arguments) != '{' {
		return out, fail(400, "arguments must be a JSON object")
	}
	if isAccessProvider(conn.Provider) { // the record of a file read names the file; a provider call's arguments are not kept
		out.detail = new(*out.detail + "; path: " + youtrackAuditText(rawText(recOf(args.Arguments)["path"])))
	}
	token, err := a.hub().loadRunToken(auth.connID)
	if err != nil {
		out.status, out.errorCode = 503, new("token-unavailable")
		return out, fail(503, "This agent connection has no gateway token. Next step: disconnect it in Fleet and connect again.")
	}
	spec := gatewayProviders[conn.Provider].Tools[args.Tool]
	target := gatewayTarget(token, spec.Idempotent)
	// After dispatch the gateway's own timeouts govern the call: a client that leaves must not cut a paid call's record.
	callCtx := context.WithoutCancel(ctx)
	detail := out.detail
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
		out.detail, out.connection = detail, conn.Name
		if line.Outcome != contract.CallOutcomeOk {
			return out, hubConnectionFailure(line)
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
	line := gatewayCallTarget(callCtx, target, conn.Name, args.Tool, args.Arguments)
	out = hubGatewayOutcome(line, token, &pid)
	out.detail, out.connection = detail, conn.Name
	if line.Outcome != contract.CallOutcomeOk {
		return out, hubConnectionFailure(line)
	}
	if len(jsonBytes(line.Output)) <= agentHubMaxReplyBytes { // as the hub writes it: escaping can grow a reply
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
	return a.hubConnectionStored(callCtx, auth, out, file, refFile{Name: conn.Name + "-" + args.Tool + ".json", MimeType: "application/json"})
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
func hubConnectionFailure(line contract.CallLine) error {
	msg := firstString(deref(line.ErrorCode), string(line.Outcome))
	if len(line.Output) > 0 {
		reply := strings.ToValidUTF8(string(line.Output), "")
		if len(reply) > 2048 {
			reply = strings.ToValidUTF8(reply[:2048], "") + "..."
		}
		msg += ": " + reply // the provider's or the gateway's own words, so the agent can correct the arguments
	}
	switch {
	case line.Outcome == contract.CallOutcomeUnknown:
		msg += ". The outcome is unknown: check with the provider's read tools before repeating a call that creates something."
	case deref(line.ErrorCode) == "not-granted":
		msg += ". The access changed a moment ago; call again in a minute, then read my_access."
	}
	return fail(int(max(line.Status, 400)), "Connection call failed: "+msg)
}

// hubFile: what a download link serves: one artifact, to whoever holds the link, while its person keeps the project.
type hubFile struct {
	artifact, project, person string
	until                     time.Time
}

type hubFileReply struct {
	ArtifactID string `json:"artifactId"`
	Name       string `json:"name"`
	MediaType  string `json:"mediaType"`
	Size       int64  `json:"size"`
	Sha256     string `json:"sha256"`
	URL        string `json:"url"`
	ValidUntil string `json:"urlValidUntil"`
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
	out.result = a.hubFileLink(auth.person, *out.projectID, x)
	return out, nil
}

// hubFileLink opens a download link for artifact x of project. The link is the credential, so it ends soon; Fleet keeps
// only the hash of its token, in memory: a restart ends it, and artifact_get gives a new one.
func (a *App) hubFileLink(p *Person, project string, x *Artifact) hubFileReply {
	token, until := randomToken(), time.Now().Add(hubFileLinkTTL)
	h := a.hub()
	h.mu.Lock()
	for k, f := range h.files {
		if time.Now().After(f.until) {
			delete(h.files, k)
		}
	}
	h.files[sha256hex([]byte(token))] = hubFile{artifact: x.ID, project: project, person: p.Email, until: until}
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
	p, err := a.resolveAccess(r.Context(), f.person)
	if err == nil {
		_, err = a.verifyHubProjectAccess(r.Context(), p, f.project)
	}
	if err != nil {
		gone()
		return
	}
	x, open, err := artifactRead(r.Context(), a, f.artifact, nil)
	if err != nil {
		http.Error(w, "The file is not available now; try again in a minute", http.StatusServiceUnavailable)
		return
	}
	body, err := open()
	if err != nil {
		http.Error(w, "The file is not available now; try again in a minute", http.StatusServiceUnavailable)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Disposition", `attachment; filename="`+hubFileName.ReplaceAllString(x.Name, "_")+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(x.Size, 10))
	if _, err := io.Copy(w, body); err != nil {
		panic(http.ErrAbortHandler) // headers are out: do not finish a broken file
	}
}
