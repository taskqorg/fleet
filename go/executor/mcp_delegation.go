package main

// `executor mcp delegation|design-rules|connection`: newline JSON-RPC MCP servers the native agents start.
// fleet-stack L4: the delegation server shares the executor's durable journal and makes no native or model calls.

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/mcpserve"
)

//go:embed mcp-tools.json
var mcpToolsJSON []byte

var (
	projectTools = func() (out []string) { // the contract's ProjectOperation
		for _, o := range contract.ProjectOperationValues {
			out = append(out, string(o))
		}
		return out
	}()
	agentTools    = []string{"session_start", "session_presets", "session_transition", "session_fork", "session_resume", "session_handoffs", "session_rename", "message_send", "queue_list", "ask", "reply", "questions", "worker_done", "execution_status", "publishing_report_blocker"}
	artifactTools = []string{"artifact_save", "artifact_list", "artifact_get"}
)

func init() { runMCP = mcpRun }

// delegationContext: the delegation server's context (executor.go writes it at the start of a Fleet tools run).
type delegationContext struct {
	HostId              *string          `json:"hostId"`
	CommandId           *string          `json:"commandId"`
	ExecutionId         jsonValue        `json:"executionId"` // a string names the execution; requests carry the value as written
	ProjectId           *string          `json:"projectId"`
	Workdir             *string          `json:"workdir"`
	TempDir             *string          `json:"tempDir"`    // the run's TMPDIR (runTempDir): artifact_save takes files from it too
	CaptureDir          *string          `json:"captureDir"` // the browser's pictures (browserCaptureDir), saved the same way
	InputDir            jsonValue        `json:"inputDir"`
	Spool               *string          `json:"spool"`
	Profiles            jsonValue        `json:"profiles"` // read through profiles()
	Operations          []fleetOperation `json:"operations"`
	FleetDesigner       bool             `json:"fleetDesigner"`
	HideQueueList       bool             `json:"hideQueueList"`
	HideSessionHandoffs bool             `json:"hideSessionHandoffs"`
	Review              *reviewRunSpec   `json:"review"` // only a reviewer that may run commands (reviewRunFor)
}

// execution: the context's execution id, and whether it is a string.
func (c *delegationContext) execution() (string, bool) { return valStr(c.ExecutionId) }

// profiles: the delegation profiles when the context names a list of strings, else none (a list with any other item
// counts as no list).
func (c *delegationContext) profiles() []string {
	items, ok := c.Profiles.V.([]any)
	if !ok {
		return nil
	}
	out := []string{}
	for _, it := range items {
		s, ok := it.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	if str0(c.ProjectId) != "" && slices.Contains(out, "claude-reviewer") {
		for _, id := range []string{"review-auto", "codex-reviewer"} {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// fleetOperation: one of the director's operations (the start command's fleetOperations).
type fleetOperation struct {
	Name        string    `json:"name"`
	Description jsonValue `json:"description"`
	InputSchema jsonValue `json:"inputSchema"`
}

// contextOf: the delegation context of ctx, a *delegationContext or its JSON value (in memory: jClone gives it JSON form).
func contextOf(ctx any) *delegationContext {
	if c, ok := ctx.(*delegationContext); ok {
		return c
	}
	c := typed[delegationContext](ctx)
	return &c
}

// toolSchema: the part of a tool's inputSchema in mcp-tools.json that a call is checked against.
type toolSchema struct {
	Properties map[string]struct {
		Type      string   `json:"type"`
		Minimum   *int64   `json:"minimum"`
		Maximum   *int64   `json:"maximum"`
		MinLength *float64 `json:"minLength"`
		MaxLength *float64 `json:"maxLength"`
	} `json:"properties"`
	Required []string `json:"required"`
}

// mcpToolEntry holds an embedded tool's name, input schema and raw metadata.
type mcpToolEntry struct {
	Name        string     `json:"name"`
	InputSchema toolSchema `json:"inputSchema"`
	raw         string
}

var mcpToolEntries = func() []mcpToolEntry {
	var raws []json.RawMessage
	var out []mcpToolEntry
	json.Unmarshal(mcpToolsJSON, &raws)
	json.Unmarshal(mcpToolsJSON, &out)
	for i := range out {
		out[i].raw = string(raws[i])
	}
	return out
}()

// toolSchemas: the inputSchema of every tool in mcp-tools.json, by name.
var toolSchemas = func() map[string]toolSchema {
	out := map[string]toolSchema{}
	for _, t := range mcpToolEntries {
		out[t.Name] = t.InputSchema
	}
	return out
}()

// argumentsFit checks a project tool call against the tool's own inputSchema: only its declared properties, their
// type and bounds, with required strings present and not blank and other required values present. An object or array
// argument (access_grant_ask's scope) is checked only for its kind here; the coordinator's operation decodes it strictly.
func argumentsFit(name string, args M) error {
	schema := toolSchemas[name]
	for k, v := range args {
		p, ok := schema.Properties[k]
		if !ok {
			return fmt.Errorf("Invalid project request: %s takes no %s; it takes %s", name, k, strings.Join(slices.Sorted(maps.Keys(schema.Properties)), ", "))
		}
		if p.Type == "integer" {
			number, _ := v.(json.Number)
			n, err := number.Int64()
			if err != nil || p.Minimum != nil && n < *p.Minimum || p.Maximum != nil && n > *p.Maximum {
				return fmt.Errorf("Invalid project request: %s must be an integer within the allowed range", k)
			}
			continue
		}
		switch p.Type {
		case "object":
			if _, ok := v.(M); !ok {
				return fmt.Errorf("Invalid project request: %s must be an object", k)
			}
			continue
		case "array":
			if _, ok := v.([]any); !ok {
				return fmt.Errorf("Invalid project request: %s must be a list", k)
			}
			continue
		case "boolean":
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("Invalid project request: %s must be true or false", k)
			}
			continue
		}
		s, ok := v.(string)
		n := float64(utf8.RuneCountInString(s))
		if !ok || p.MinLength != nil && n < *p.MinLength {
			return fmt.Errorf("Invalid project request: %s must be a non-empty string", k)
		}
		if p.MaxLength != nil && n > *p.MaxLength {
			return fmt.Errorf("Invalid project request: %s is longer than %d characters", k, int(*p.MaxLength))
		}
	}
	required := schema.Required
	if name == "access_grant_ask" && args["kind"] == "site" {
		// A site grant names its target and operations in its scope and has no server.
		required = append(slices.Clone(required), "scope")
	} else if name == "access_grant_ask" && args["kind"] != "youtrack" {
		// Server grants need an explicit scope. YouTrack derives it from the binding.
		required = append(slices.Clone(required), "server", "scope")
	}
	for _, k := range required {
		switch v := args[k].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				continue
			}
		case nil:
		default:
			if t := schema.Properties[k].Type; t != "" && t != "string" {
				continue
			}
		}
		return fmt.Errorf("Invalid project request: %s needs %s", name, k)
	}
	return nil
}

// newID is a random UUID v4.
func newID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func mcpText(v any, isError *bool) M {
	r := M{"content": []any{M{"type": "text", "text": enc(v)}}}
	if isError != nil {
		r["isError"] = *isError
	}
	return r
}

var yes, no = true, false

// mcpTools: the delegation server's tools/list for its context, each entry a JSON object as published.
func mcpTools(ctx any) M {
	c := contextOf(ctx)
	hideByGrant := func(name string) bool {
		return (c.HideQueueList && name == "queue_list") || (c.HideSessionHandoffs && name == "session_handoffs")
	}
	out := []any{}
	names := []string{}
	for _, t := range mcpToolEntries {
		if hideByGrant(t.Name) || t.Name == "review_run" && c.Review == nil || c.FleetDesigner && slices.Contains(agentTools, t.Name) && !contract.FleetDesignerAgentTool(t.Name) {
			continue
		}
		entry := decM(t.raw)
		if t.Name == "request_child" {
			if len(c.profiles()) == 0 {
				continue
			}
			jAt(entry, "inputSchema", "properties", "profileId").(M)["enum"] = c.profiles() // the static entry's own shape
		} else if (slices.Contains(projectTools, t.Name) || t.Name == "publishing_report_blocker") && str0(c.ProjectId) == "" || slices.Contains(artifactTools, t.Name) && str0(c.Workdir) == "" {
			continue
		}
		if _, ok := entry["description"]; !ok {
			entry["description"] = contract.Operations[t.Name].Description
		}
		if _, ok := entry["inputSchema"]; !ok {
			entry["inputSchema"] = contract.Operations[t.Name].AgentSchema()
		}
		out, names = append(out, entry), append(names, t.Name)
	}
	for _, o := range c.Operations { // the director's operations from the start command (profile fleetOperations)
		if hideByGrant(o.Name) || c.FleetDesigner && !contract.FleetDesignerAgentTool(o.Name) {
			continue
		}
		if n := o.Name; !slices.Contains(names, n) {
			schema := o.InputSchema.V
			if schema == nil {
				if generated := contract.Operations[n].AgentSchema(); len(generated) > 0 {
					schema = generated
				}
			}
			if schema == nil {
				schema = M{"type": "object"}
			}
			out, names = append(out, M{"name": n, "description": o.Description.V, "inputSchema": schema}), append(names, n)
		}
	}
	return M{"tools": out}
}

// Internal launch selection comes from the same schema/context as actual discovery, including recovery tools.
func mcpToolNames(discovery any) []any {
	d := typed[struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}](discovery)
	out := []any{}
	for _, tool := range d.Tools {
		out = append(out, tool.Name)
	}
	return out
}

const (
	agentToolReplySeconds   = 20 // outbox scheduling, HTTP setup and journaling beyond any server wait
	projectToolReplySeconds = 8
	boardReadHTTPMargin     = 10 * time.Second
)

func toolReplySeconds(route string, read bool) int {
	seconds := projectToolReplySeconds
	if route == contract.RouteAgentTools.Path {
		seconds = agentToolReplySeconds
	}
	if read {
		seconds *= 2 // keep the original wait available for one attempt, then allow a retry
	}
	return seconds
}

// boardReadWaitSeconds sizes the transport only. The coordinator validates the original arguments and board scope.
func boardReadWaitSeconds(name string, args any) int {
	if name != "board_read" {
		return 0
	}
	r := typed[contract.BoardReadRequest](args)
	if r.WaitSeconds == nil || *r.WaitSeconds <= 0 {
		return 0
	}
	return int(min(*r.WaitSeconds, contract.BoardReadMaxWaitSeconds))
}

// The context goes in a file (@path), never in argv: a director's operation list with schemas outgrows Linux's
// 128 KiB limit for one argument (MAX_ARG_STRLEN) once the MCP wrappers escape it, and the harness then cannot start.
func delegationServer(ctx any, journal, contextFile string) (M, error) {
	if err := os.WriteFile(contextFile, []byte(enc(ctx)), 0o600); err != nil {
		return nil, err
	}
	names := mcpToolNames(mcpTools(ctx))
	server := M{"command": exe(), "args": []any{"mcp", "delegation", journal, "@" + contextFile}, "tools": names}
	if slices.Contains(names, any("review_run")) {
		server["toolTimeoutSec"] = longToolSeconds
	} else if slices.Contains(names, any("design_capture")) {
		server["toolTimeoutSec"] = 60 // authorization, bounded journal wait and handoff readback
	} else if slices.Contains(names, any("board_read")) {
		// Keep Codex's native MCP call open through the maximum journal wait, with time for the local handoff.
		server["toolTimeoutSec"] = contract.BoardReadMaxWaitSeconds + agentToolReplySeconds + 10
	}
	return server, nil
}

// unreadReply marks a stored host reply that does not decode: the request was journaled, so its outcome is unknown.
type unreadReply struct{ error }

// dbError marks journal failures: they end the call with a JSON-RPC error, never a tool result.
type dbError struct{ error }

func dbe(err error) error {
	if err == nil {
		return nil
	}
	return dbError{err}
}

// hostReply: a stored host reply. Value is the reply as decoded (the agent reads it as is); Keys are the members the
// executor looks at, each Set when the reply is an object with that key.
type hostReply struct {
	Value any
	Keys  struct {
		Result           jsonValue `json:"result"`
		Error            jsonValue `json:"error"`
		ArtifactId       jsonValue `json:"artifactId"`
		ChildExecutionId jsonValue `json:"childExecutionId"`
	}
}

// valueObject: the reply when it is a JSON object (the caller adds its own keys to it).
func (r *hostReply) valueObject() (M, bool) {
	if r == nil {
		return nil, false
	}
	m, ok := r.Value.(M)
	return m, ok
}

func readReply(raw string) (*hostReply, error) {
	v, err := dec(raw)
	if err != nil {
		return nil, err
	}
	r := &hostReply{Value: v}
	r.Keys = typed[struct {
		Result           jsonValue `json:"result"`
		Error            jsonValue `json:"error"`
		ArtifactId       jsonValue `json:"artifactId"`
		ChildExecutionId jsonValue `json:"childExecutionId"`
	}](v) // a reply that is no object has none of the keys
	return r, nil
}

// wait returns the host's reply for key once the executor settles it (wake.go), nil after seconds.
// replyWaitSecond is one second of a stored-reply wait. A variable only so tests can run a timeout without waiting
// seconds; the waits keep their sizes in seconds.
var replyWaitSecond = time.Second

func wait(db *sql.DB, table, key string, seconds int, artifact bool) (*hostReply, error) {
	end := time.Now().Add(time.Duration(seconds) * replyWaitSecond)
	w := listen(db, key) // before the first read: a reply written after it signals this FIFO
	defer w.close()
	for {
		v, ok, err := reply(db, table, key, artifact)
		if ok || err != nil {
			return v, err
		}
		if !w.wait(end) {
			v, _, err := reply(db, table, key, artifact) // the last look at the deadline: a lost signal costs only latency
			return v, err
		}
	}
}

// reply reads key's stored reply: ok once it is the one the caller waits for.
func reply(db *sql.DB, table, key string, artifact bool) (*hostReply, bool, error) {
	q := "SELECT response,'' FROM delegation_requests WHERE id=?"
	if table == "transfers" {
		q = "SELECT response,state FROM transfers WHERE id=?"
	}
	var raw sql.NullString
	var state string
	err := db.QueryRow(q, key).Scan(&raw, &state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, dbe(fmt.Errorf("read stored reply: %w", err))
	}
	if err != nil || raw.String == "" {
		return nil, false, nil
	}
	v, err := readReply(raw.String)
	if err != nil {
		return nil, false, unreadReply{err} // the stored reply does not decode: the request was made, its outcome unknown
	}
	if table != "transfers" || state == "failed" || (artifact && v.Keys.ArtifactId.Set) || (!artifact && state == "done") {
		return v, true, nil
	}
	return nil, false, nil
}

// journaledRequest: the members of a journaled delegation_requests body (AgentToolsRequest, ChildReceipt or
// ProjectReceipt) that agent_tool_result checks.
type journaledRequest struct {
	CommandId   string    `json:"commandId"`
	ExecutionId string    `json:"executionId"`
	Request     jsonValue `json:"request"`
	Delegation  struct {
		Operation string    `json:"operation"`
		Arguments jsonValue `json:"arguments"`
	} `json:"delegation"`
}

func (r journaledRequest) operation() string {
	name, _ := r.call()
	return name
}

// read: the request changes nothing, so it may be made again (readCall).
func (r journaledRequest) read() bool { return readCall(r.call()) }

// readCall: the operation only reads (contract read), or this call of it does: project_readiness queues checks by
// default and reads with mode status.
func readCall(name string, args any) bool {
	return contract.Operations[name].Read ||
		name == "project_readiness" && str0(typed[struct {
			Mode *string `json:"mode"`
		}](args).Mode) == string(contract.ProjectReadinessModeStatus)
}

// call: the operation the request names and its arguments.
func (r journaledRequest) call() (string, any) {
	if !r.Request.Set {
		return r.Delegation.Operation, r.Delegation.Arguments
	}
	call := typed[struct {
		Method string `json:"method"`
		Params struct {
			Name      string    `json:"name"`
			Arguments jsonValue `json:"arguments"`
		} `json:"params"`
	}](r.Request.V)
	if call.Method == "tools/call" {
		return call.Params.Name, call.Params.Arguments
	}
	return "", nil
}

// childArgs: request_child's arguments (mcp-tools.json).
type childArgs struct {
	RequestId *string `json:"requestId"`
	ProfileId *string `json:"profileId"`
	Input     *string `json:"input"`
}

// delegationCall answers one tools/call of the delegation server.
func delegationCall(name string, q, ctx any, db *sql.DB) (any, error) {
	result, err := delegationCallRaw(name, q, ctx, db)
	var journalErr dbError
	var replyErr unreadReply
	if readCall(name, q) && (errors.As(err, &journalErr) || errors.As(err, &replyErr)) {
		return retryableReadError(), nil
	}
	if err != nil || name != "design_capture" || typed[contract.DesignCaptureRequest](q).Action != contract.DesignCaptureActionStage {
		return result, err
	}
	return captureStageTool(result, contextOf(ctx), db, typed[contract.DesignCaptureRequest](q).RequestId, func() (any, error) {
		return delegationCallRaw(name, q, ctx, db)
	})
}

func retryableReadError() M {
	return mcpText(M{"error": "Fleet read could not complete. Retry the read.", "retryable": true}, &yes)
}

func settledToolError(value any, op string) any {
	m, ok := value.(M)
	if !ok || op == "" || m["error"] != "Coordinator rejected delegation" {
		return value
	}
	if _, exists := m["tool"]; exists {
		return value
	}
	out := maps.Clone(m)
	out["tool"] = op
	return out
}

func pendingToolReply(name, key string, lookup bool) M {
	// Agent-gap reporting uses these prefixes to distinguish original calls from local lookups.
	instruction := "Outcome unknown; use agent_tool_result with this requestKey."
	if lookup {
		instruction = "Outcome unknown; inspect this request again."
	}
	if name == "telemetry_query" || name == "telemetry_trace" || name == "telemetry_findings" {
		instruction += " The original telemetry read is still pending."
	} else {
		instruction += " Do not repeat the mutation."
	}
	instruction += " The key works only in this turn, under the same command and execution. On a later turn, use an authorized status read for the affected resource if available."
	return mcpText(M{"status": "pending", "requestKey": key, "instruction": instruction}, &yes)
}

func delegationCallRaw(name string, q, ctx any, db *sql.DB) (any, error) {
	if !truth(q) {
		q = M{}
	}
	if name == "worker_done" {
		args, _ := q.(M)
		if value, present := args["liveCheckGap"]; present {
			gap, _ := value.(string)
			if !contract.LiveCheckGap(gap).Valid() {
				return nil, errors.New("Invalid worker_done liveCheckGap")
			}
		}
	}
	c := contextOf(ctx)
	if name == "agent_tool_result" {
		key := typed[struct {
			RequestKey string `json:"requestKey"`
		}](q).RequestKey
		var body string
		var raw sql.NullString
		if !strings.HasPrefix(key, str0(c.CommandId)+":") {
			return mcpText(M{"error": "Request belongs to another command"}, &yes), nil
		}
		err := db.QueryRow("SELECT body,response FROM delegation_requests WHERE id=?", key).Scan(&body, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return mcpText(M{"error": "Unknown request"}, &yes), nil
		}
		if err != nil {
			return nil, dbe(fmt.Errorf("read original request: %w", err))
		}
		journaled, err := dec(body)
		if err != nil {
			return nil, dbe(err)
		}
		stored := typed[journaledRequest](journaled)
		if stored.CommandId != str0(c.CommandId) {
			return mcpText(M{"error": "Request belongs to another command"}, &yes), nil
		}
		if execution, _ := c.execution(); stored.ExecutionId != execution {
			return mcpText(M{"error": "Request belongs to another execution"}, &yes), nil
		}
		if raw.String == "" {
			if stored.read() {
				return retryableReadError(), nil
			}
			return pendingToolReply(stored.operation(), key, true), nil
		}
		result, err := readReply(raw.String)
		if err != nil {
			return nil, dbe(err)
		}
		if stored.Request.Set {
			call := typed[struct {
				Params struct {
					Name      string                        `json:"name"`
					Arguments contract.DesignCaptureRequest `json:"arguments"`
				} `json:"params"`
			}](stored.Request.V)
			if call.Params.Name == "design_capture" && call.Params.Arguments.Action == contract.DesignCaptureActionStage {
				// Resume the same local transfer workflow with fresh authority.
				return delegationCall("design_capture", jClone(call.Params.Arguments), ctx, db)
			}
			if result.Keys.Result.Set {
				return result.Keys.Result.V, nil
			}
			return mcpText(settledToolError(result.Value, stored.operation()), &yes), nil
		}
		isErr := result.Keys.Error.Set
		value := result.Value
		if isErr {
			value = settledToolError(value, stored.operation())
		}
		return mcpText(value, &isErr), nil
	}
	if name == "review_run" && c.Review != nil {
		return reviewRunCall(c, q)
	}
	if slices.Contains(artifactTools, name) && str0(c.Workdir) != "" {
		return artifactCall(c, name, q, dbExec{db})
	}
	need := func(k string, v *string) (string, error) {
		if v == nil {
			return "", fmt.Errorf("'%s'", k)
		}
		return *v, nil
	}
	agent := slices.Contains(agentTools, name) || slices.ContainsFunc(c.Operations, func(o fleetOperation) bool { return o.Name == name })
	var key string
	var body any
	route := contract.RouteAgentTools.Path // one route per envelope (contracts/host-protocol.schema.json routes)
	if agent {
		cmd, err := need("commandId", c.CommandId)
		if err != nil {
			return nil, err
		}
		key = cmd + ":agent:" + newID()
		var execution *string
		if e, ok := c.execution(); ok {
			execution = &e
		}
		// The coordinator derives the host from its token; the arguments are the agent's, passed on as they came.
		body = contract.AgentToolsRequest{HostId: str0(c.HostId), CommandId: cmd, ExecutionId: execution, AgentToolKey: &key,
			Request: json.RawMessage(enc(M{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": M{"name": name, "arguments": q}}))}
	} else {
		child := name == "request_child"
		route = map[bool]string{true: contract.RouteDelegations.Path, false: contract.RouteProjectOperations.Path}[child]
		if !child && !(str0(c.ProjectId) != "" && slices.Contains(projectTools, name)) {
			return nil, errors.New("Unsupported method")
		}
		q = jClone(q)           // the arguments in JSON form: what is checked here is what is sent
		args, isObject := q.(M) // the arguments by key
		var rid string
		var ca childArgs
		if child {
			ca = typed[childArgs](q)
			_, hasRequest := args["requestId"]
			_, hasProfile := args["profileId"]
			_, hasInput := args["input"]
			bad := !isObject || len(args) != 3 || !hasRequest || !hasProfile || !hasInput || ca.ProfileId == nil || !slices.Contains(c.profiles(), *ca.ProfileId)
			for _, f := range []struct {
				v *string
				n int
			}{{ca.RequestId, 200}, {ca.Input, 32000}} {
				bad = bad || f.v == nil || *f.v == "" || utf8.RuneCountInString(*f.v) > f.n
			}
			if bad {
				return nil, errors.New("Invalid child request")
			}
			rid = *ca.RequestId
		} else {
			if !isObject {
				return nil, errors.New("Invalid project request")
			}
			if err := argumentsFit(name, args); err != nil {
				return nil, err
			}
			// An effect (its schema requires requestId) keeps the caller's requestId, so a retry is the same request.
			rid = name + "-" + newID()
			if slices.Contains(toolSchemas[name].Required, "requestId") {
				rid, _ = args["requestId"].(string) // argumentsFit: a non-blank string
			}
		}
		cmd, err := need("commandId", c.CommandId)
		if err != nil {
			return nil, err
		}
		key = cmd + ":" + rid
		// The typed receipt (contracts ChildReceipt / ProjectReceipt): every identity must be a string.
		host, err := need("hostId", c.HostId)
		if err != nil {
			return nil, err
		}
		execution, ok := c.execution()
		if !ok {
			return nil, fmt.Errorf("'%s'", "executionId")
		}
		if child {
			body = contract.ChildReceipt{HostId: host, CommandId: cmd, ExecutionId: execution,
				Delegation: contract.ChildRequest{RequestId: rid, ProfileId: *ca.ProfileId, Input: *ca.Input}}
		} else {
			project, err := need("projectId", c.ProjectId)
			if err != nil {
				return nil, err
			}
			body = contract.ProjectReceipt{HostId: host, CommandId: cmd, ExecutionId: execution,
				Delegation: contract.ProjectRequest{Operation: contract.ProjectOperation(name), Arguments: projectArguments(args), RequestId: rid, ProjectId: project}}
		}
	}
	raw := enc(body)
	// Acquire the writer before reading: a deferred WAL read cannot upgrade after a concurrent host reply.
	execution, _ := c.execution()
	laneExecution := execution
	boardWait := 0
	if agent {
		boardWait = boardReadWaitSeconds(name, q)
		if boardWait > 0 {
			laneExecution = "" // a waiting board read has its own lane
		}
	}
	read := readCall(name, q)
	if err := journalOnce(db, key, raw, route, laneExecution); err != nil {
		return nil, err
	}
	waitStart := time.Now()
	r, err := wait(db, "delegation_requests", key, toolReplySeconds(route, read)+boardWait, false)
	if err != nil {
		return nil, err
	}
	if r == nil && name != "request_child" {
		recordToolPending(db, str0(c.HostId), str0(c.CommandId), execution, route, name, key, waitStart)
		if read {
			return retryableReadError(), nil
		}
		return pendingToolReply(name, key, false), nil
	}
	if agent {
		if r.Keys.Result.Set {
			return r.Keys.Result.V, nil
		}
		return mcpText(r.Value, &yes), nil
	}
	var value any
	isErr := false
	if r != nil {
		value, isErr = r.Value, r.Keys.Error.Set
	}
	if name == "request_child" {
		status := "pending-or-rejected"
		if r != nil && r.Keys.ChildExecutionId.Set {
			status = "accepted"
		}
		value = M{"status": status, "response": value, "instruction": "Finish this turn. Child work runs after your completed receipt. Retry only with the same requestId; submission is not completion."}
	}
	return mcpText(value, &isErr), nil
}

// journalOnce records the request and its outbox row in one immediate transaction; a repeat with the same body is a no-op.
func journalOnce(db *sql.DB, key, body, route, laneExecution string) error {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return dbe(fmt.Errorf("open request journal connection: %w", err))
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return dbe(fmt.Errorf("begin request journal transaction: %w", err))
	}
	fail := func(err error) error { c.ExecContext(ctx, "ROLLBACK"); return err }
	var old string
	switch err := c.QueryRowContext(ctx, "SELECT body FROM delegation_requests WHERE id=?", key).Scan(&old); {
	case err == nil:
		o, _ := dec(old)
		b, _ := dec(body)
		if enc(o) != enc(b) {
			return fail(errors.New("Request identity conflict"))
		}
	case errors.Is(err, sql.ErrNoRows):
		if _, err := c.ExecContext(ctx, "INSERT INTO delegation_requests(id,body) VALUES(?,?)", key, body); err != nil {
			return fail(dbe(fmt.Errorf("insert journal request: %w", err)))
		}
		// This is the FIFO predecessor observation at enqueue, before the row exists.
		if route != contract.RouteAgentTools.Path && route != contract.RouteProjectOperations.Path {
			if _, err := c.ExecContext(ctx, "INSERT INTO outbox(route,body) VALUES(?,?)", route, body); err != nil {
				return fail(dbe(fmt.Errorf("insert request outbox row: %w", err)))
			}
		} else if _, err := c.ExecContext(ctx, `INSERT INTO outbox(route,body,tool_queued_at,tool_queued_behind)
			VALUES(?,?,?,CASE WHEN ?='' THEN 0 ELSE coalesce((SELECT 1 FROM outbox WHERE route<>? AND
				CASE WHEN json_valid(body) THEN json_extract(body,'$.executionId')=? ELSE 0 END
				AND (`+outboxBoardWaitSQL+`)=0 ORDER BY rowid DESC LIMIT 1),0) END)`,
			route, body, nowMs(), laneExecution, spansRoute, laneExecution, contract.RouteAgentTools.Path, contract.BoardReadMaxWaitSeconds); err != nil {
			return fail(dbe(fmt.Errorf("insert request outbox row: %w", err)))
		}
	default:
		return fail(dbe(fmt.Errorf("read journal request identity: %w", err)))
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		return fail(dbe(fmt.Errorf("commit request journal transaction: %w", err)))
	}
	return nil
}

var designRulesTools = []any{M{"name": "get_design_rules", "description": "Read project website design rules.",
	"inputSchema": M{"type": "object", "properties": M{}, "additionalProperties": false},
	"annotations": M{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true}}}

// designRulesCall answers get_design_rules with no arguments: the server's context.
func designRulesCall(name string, args, ctx any) (any, error) {
	if a, ok := args.(M); name == "get_design_rules" && (args == nil || ok && len(a) == 0) {
		return mcpText(ctx, &no), nil
	}
	return nil, errors.New("Unsupported tool or arguments")
}

func mcpRun(args []string) error {
	if len(args) == 0 {
		return errors.New("MCP server required")
	}
	server := args[0]
	if server == "stdio" {
		if len(args) != 4 {
			return errors.New("stdio MCP needs owner, trusted spec and root")
		}
		spec, err := dec(args[2]) // passed on as written
		if err != nil {
			return err
		}
		return mcpStdio(args[1], spec, os.Stdin, os.Stdout, args[3], typed[mcpLaunchSpec](spec).PathPolicy)
	}

	if server == "project-env" {
		if len(args) != 2 {
			return errors.New("environment owner socket required")
		}
		srv := mcpserve.Stdio{Name: "fleet-project-env", Version: "1", Tools: func() any { return projectEnvTools },
			Call: func(name string, a json.RawMessage) (any, error) { return forwardProjectEnv(args[1], name, decRaw(a)) }}
		return srv.Serve(os.Stdin, os.Stdout)
	}
	if server == "project-browser" {
		if len(args) == 4 && args[1] == "read-scene" {
			return serveBrowserScene(args[2], args[3])
		}
		if len(args) != 2 {
			return errors.New("browser context required")
		}
		if args[1] == "generation" { // the adapter's check that the run's site grant is still current
			_, connection, err := mcpOwnerCall(os.Getenv("FLEET_MCP_OWNER"), M{"action": "browser-generation", "generation": os.Getenv("FLEET_MCP_GENERATION")})
			if err == nil {
				connection.Close()
			}
			return err
		}
		return serveProjectBrowser(args[1])
	}

	arg := func(i int, what string) (string, error) {
		if i >= len(args) {
			return "", errors.New(what + " required")
		}
		return args[i], nil
	}
	var ctx any
	var db *sql.DB
	switch server {
	case "design-rules", "project-forge", "project-publishing":
		s, err := arg(1, "context")
		if err != nil {
			return err
		}
		if ctx, err = dec(s); err != nil { // the grant data or forge context, handed to its server as is
			return err
		}
	case "delegation":
		path, err := arg(1, "journal")
		if err != nil {
			return err
		}
		db, err = openJournal(path)
		if err != nil {
			return err
		}
		defer db.Close()
		s, err := arg(2, "context")
		if err != nil {
			return err
		}
		// The context file delegationServer writes; inline JSON stays for a harness an earlier executor started, which
		// restarts this server from the updated binary with its original argv.
		if path, ok := strings.CutPrefix(s, "@"); ok {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			s = string(b)
		}
		v, err := dec(s) // decoded once; a context of another shape leaves every member unset
		if err != nil {
			return err
		}
		c := typed[delegationContext](v)
		ctx = &c
	case "code":
		path, err := arg(1, "spec file")
		if err != nil {
			return err
		}
		codeSpecPath = path // Claude's sh keeps it unwritable (shellArgv)
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		spec, err := dec(string(b))
		if err != nil {
			return err
		}
		return codeMCP(spec, os.Stdin, os.Stdout)
	case "connection":
		conn, err := arg(1, "connection")
		if err != nil {
			return err
		}
		// Without a spec (a local agent's settings, docs/designs/fleet-connections.md#13-local-agents) the spec comes
		// from the gateway for this process's token, so the settings never hold stale tools.
		var spec any
		if s, err := arg(2, "tools"); err == nil {
			if spec, err = dec(s); err != nil {
				return err
			}
		} else if spec, err = specOf(context.Background(), conn); err != nil {
			return err
		}
		// The executor passes the run token, gateway URL, Access file path and the run's work and input folders in a
		// private run file (argument 3), never in the harness environment; they become this server's own environment.
		if f, err := arg(3, "run file"); err == nil {
			if err := loadRunFile(f); err != nil {
				return err
			}
		}
		return connectionMCP(conn, spec, os.Stdin, os.Stdout)
	default:
		return errors.New("unknown MCP server")
	}
	srv := mcpserve.Stdio{Name: "fleet-design-rules", Version: "1.0.0", Tools: func() any { return designRulesTools },
		Call: func(name string, args json.RawMessage) (any, error) { return designRulesCall(name, decRaw(args), ctx) }}
	switch server {
	case "delegation":
		srv = mcpserve.Stdio{Name: "fleet-delegation", Version: "1", Tools: func() any { return mcpTools(ctx)["tools"] },
			Call: func(name string, args json.RawMessage) (any, error) {
				return delegationCall(name, decRaw(args), ctx, db)
			}}
	case "project-forge":
		srv = mcpserve.Stdio{Name: "fleet-project-forge", Version: "1", Tools: func() any { return forgeTools },
			Call: func(name string, args json.RawMessage) (any, error) { return forgeCall(name, decRaw(args), ctx) }}
	case "project-publishing":
		srv = mcpserve.Stdio{Name: "fleet-project-publishing", Version: "1", Tools: func() any { return publishingTools },
			Call: func(name string, args json.RawMessage) (any, error) {
				if name == "rerun_failed" || name == "ci_recovery" {
					return publishingCIProxy(name, args, typed[forgeContext](ctx))
				}
				return publishingCall(name, decRaw(args), ctx)
			}}
	}
	return srv.Serve(os.Stdin, os.Stdout)
}

// projectArguments: checked project arguments as the contract carries them, each value as checked.
func projectArguments(args M) contract.ProjectArguments {
	out := contract.ProjectArguments{}
	for k, v := range args {
		out[k] = json.RawMessage(enc(v))
	}
	return out
}
