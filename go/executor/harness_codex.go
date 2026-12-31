package main

// Codex local app-server protocol; Fleet owns command durability and process cleanup. Also the Harness
// methods WireMCP, Protocol and Normalize for every harness.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/obs"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// num reads a JSON number of either decoder form.
func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case interface{ Float64() (float64, error) }:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// ms: a provider reset time in seconds as ms since epoch; nil when absent or not a whole non-negative number.
func ms(v any) *int64 {
	if f, ok := num(v); ok && f >= 0 && f < math.MaxInt64/1000 && f == math.Trunc(f) {
		t := int64(f) * 1000
		return &t
	}
	return nil
}

// limitReading is the limit_reading event (contract.LimitReading) as the executor's event map.
func limitReading(harness string, windows []contract.LimitWindow, native any) M {
	t := string(contract.FleetEventTypeLimitReading)
	return decM(enc(contract.LimitReading{Type: &t, Harness: harness, Readings: windows, Native: json.RawMessage(enc(native))}))
}

func (h harness) Normalize(event map[string]any) map[string]any {
	if h.name == "claude" && typed[claudeRateLimitEvent](event).Type == "rate_limit_event" {
		return claudeLimitReading(event)
	}
	if h.name == "claude" {
		return claudeResumeMissing(event)
	}
	switch event["type"] {
	case "capabilities", "session.started", "configuration.applied", "turn.started":
		event["sessionSetup"] = true
	}
	if contract.IsACPHarness(h.name) { // an ACP tool's name is its title, which can hold a command: record identifiers only
		u := jAt(event, "update")
		event["toolName"] = jAt(u, "kind") // read, edit, execute, …
		if server, ok := str(jAt(u, "rawInput", "ServerName")); ok {
			event["toolServer"], event["toolName"] = server, jAt(u, "rawInput", "ToolName")
		}
	}
	return event
}

// claudeResumeMissing: Claude Code asked to --resume a transcript it does not have prints one error result without any
// turn and exits 1 (2.1.326). That is the refusal Codex answers thread/resume with, so it becomes the same event and the
// coordinator starts the next run fresh with a hand-over. Every other event passes unchanged.
func claudeResumeMissing(v M) M {
	failed, _ := v["is_error"].(bool)
	turns, ok := num(v["num_turns"])
	errs, _ := v["errors"].([]any)
	if v["type"] != "result" || !failed || !ok || turns != 0 || len(errs) != 1 {
		return v
	}
	msg, _ := errs[0].(string)
	if !strings.HasPrefix(msg, "No conversation found with session ID: ") {
		return v
	}
	return M{"type": string(contract.FleetEventTypeProtocolFailed), "error": "native resume failed before the turn started",
		"reason": "claude resume rejected: no conversation found", "resumeRejected": true, "detail": msg}
}

// claudeLimitReading: Claude stream-json rate_limit_event to a limit_reading: status, reset time and, when utilization is given, the percent.
func claudeLimitReading(v M) M {
	var i claudeRateLimit
	if e := typed[claudeRateLimitEvent](v); e.RateLimitInfo.Set {
		i = typed[claudeRateLimit](e.RateLimitInfo)
	} else {
		i = typed[claudeRateLimit](v)
	}
	period, t := "unknown", i.RateLimitType
	if t != "" {
		period = claudePeriod(t)
	}
	r := contract.LimitWindow{Period: period, ResetsAt: ms(i.ResetsAt), Status: i.Status}
	if m := strings.TrimPrefix(t, "seven_day_"); m != t {
		r.Model = &m // a per-model weekly limit
	}
	// fleet-people-access.md section 8: utilization (0-1) gives the percent, to 0.01; without it the reading stays
	// status only.
	if u, ok := num(i.Utilization); ok {
		pct := math.Round(u*10000) / 100
		r.Pct = &pct
	}
	return limitReading("claude", []contract.LimitWindow{r}, v)
}

// codexLimitReading: one reading per rate-limit window, its period named from its duration.
func codexLimitReading(r, native any) M {
	readings := []contract.LimitWindow{}
	limits := typed[codexRateLimits](r)
	for _, w := range []*codexWindow{limits.Primary, limits.Secondary} {
		if w == nil {
			continue
		}
		pick := func(a, b any) any {
			if a != nil {
				return a
			}
			return b
		}
		period := "unknown"
		if m, ok := num(pick(w.WindowDurationMins, w.WindowMinutes)); ok && m >= 0 && m == float64(uint64(m)) {
			period = map[uint64]string{300: "5h", 10080: "weekly"}[uint64(m)]
			if period == "" {
				period = fmt.Sprintf("%dm", uint64(m))
			}
		}
		lw := contract.LimitWindow{Period: period, ResetsAt: ms(pick(w.ResetsAt, w.ResetsAtSnake))}
		if pct, ok := num(pick(w.UsedPercent, w.UsedPercentSnake)); ok {
			lw.Pct = &pct
		}
		readings = append(readings, lw)
	}
	return limitReading("codex", readings, native)
}

// mcpServerEntry: one server entry in the executor's WireMCP server map.
type mcpServerEntry struct {
	Command jsonValue `json:"command"`
	Args    jsonValue `json:"args"`
	Tools   []string  `json:"tools"`
	Env     jsonValue `json:"env"`
	// ToolTimeoutSec configures the native MCP deadline for servers with longer calls.
	ToolTimeoutSec int `json:"toolTimeoutSec"`
}

func (h harness) WireMCP(cmd *exec.Cmd, p map[string]any, servers map[string]any, extra []string) error {
	switch {
	case h.name == "codex":
		for name, s := range servers {
			srv := typed[mcpServerEntry](s)
			pre := "-c\x00mcp_servers." + name + "."
			add := func(k, v string) { cmd.Args = append(cmd.Args, strings.Split(pre+k+"="+v, "\x00")...) }
			add("command", enc(srv.Command.V))
			add("args", enc(srv.Args.V))
			add("required", "true")
			if srv.Tools != nil {
				add("enabled_tools", enc(srv.Tools))
				for _, t := range srv.Tools {
					add("tools."+t+".approval_mode", `"approve"`)
				}
			}
			if srv.Env.V != nil {
				add("env_vars", enc(srv.Env.V))
			}
			if srv.ToolTimeoutSec > 0 {
				add("tool_timeout_sec", strconv.Itoa(srv.ToolTimeoutSec))
			}
		}
	case h.name == "claude":
		profile := any(p)
		if has(p, "agentConfig") {
			profile = p["agentConfig"]
			if jIsTrue(p, "readOnly") { // the start's read-only grant narrows the profile's (claudeMCP)
				c := decM(enc(profile)) // a copy: the profile itself stays as sent
				c["readOnly"] = true
				profile = c
			}
		}
		return claudeMCP(cmd, profile, servers, extra)
	}
	return nil
}

// claudeToolIdle: Claude ends a call to a stdio server that has not answered for this long, unless the server's own timeout
// is longer. That timeout is also a limit for the whole call, so a shorter one would only cut calls that work today.
const claudeToolIdle = 30 * time.Minute

// claudeMCP passes the servers as --mcp-config and grants their Fleet tools with --allowedTools.
func claudeMCP(c *exec.Cmd, profile any, servers M, extra []string) error {
	allowed, _ := claudeNativeTools(profile) // Command validates the selection before MCP wiring.
	allowed = codeVisible(allowed, launchOf(profile).CodeMode)
	allowed = append(allowed, extra...)
	if jIsTrue(profile, "readOnly") {
		allowed = readOnlyTools(allowed)
	}
	if has(servers, "design-rules") {
		allowed = append(allowed, "mcp__design-rules__get_design_rules")
	}
	config := M{}
	for name, server := range servers {
		srv := typed[mcpServerEntry](server)
		for _, tool := range srv.Tools {
			allowed = append(allowed, "mcp__"+name+"__"+tool)
		}
		entry := M{"command": srv.Command.V, "args": srv.Args.V}
		if limit := time.Duration(srv.ToolTimeoutSec) * time.Second; limit > claudeToolIdle {
			entry["timeout"] = limit.Milliseconds()
		}
		config[name] = entry
	}
	if has(servers, "fleet") {
		for _, t := range []string{"session_presets", "session_transition", "session_fork", "session_resume", "session_rename", "message_send", "ask", "reply", "questions", "worker_done", "execution_status", "task_wait_set", "artifact_save", "artifact_list", "artifact_get"} {
			allowed = append(allowed, "mcp__fleet__"+t)
		}
		var ctx any
		if args, _ := jAt(servers, "fleet", "args").([]any); len(args) > 0 {
			if s, ok := args[len(args)-1].(string); ok {
				ctx, _ = dec(s)
			}
		}
		if _, ok := str(jAt(ctx, "projectId")); ok {
			for _, t := range projectTools {
				allowed = append(allowed, "mcp__fleet__"+t)
			}
		}
	}
	c.Args = append(c.Args, "--mcp-config", enc(M{"mcpServers": config}), "--allowedTools", strings.Join(allowed, ","))
	// On failure the prefix keeps no exception: Code Mode and the browser cannot start, and nothing runs outside the sandbox.
	return claudePrivateLaunches(c, servers)
}

func (h harness) Protocol(cmd *exec.Cmd, root, native string, p map[string]any, servers map[string]any) (*exec.Cmd, Session) {
	switch {
	case h.name == "codex":
		s := &codexSession{profile: p, root: root, resume: native, nextID: 100}
		if native == "" {
			s.fork, _ = str(jAt(p, "fork", "nativeSessionId"))
		}
		return codexAppServer(cmd), s
	case contract.IsACPHarness(h.name):
		return cmd, newACPSession(root, native, p, servers)
	}
	return cmd, nil
}

// codexAppServer turns the exec command into `codex app-server`, keeping only its -c/--disable/--enable flags: all of
// codexIsolation and the per-run additions; codexExecOnly has no app-server form (see there).
func codexAppServer(old *exec.Cmd) *exec.Cmd {
	c := obs.Command(old.Path)
	c.Args = []string{old.Args[0], "app-server"}
	c.Env, c.Dir, c.SysProcAttr = old.Env, old.Dir, old.SysProcAttr
	args := old.Args[1:]
	for i := 0; i < len(args); i++ {
		if (args[i] == "-c" || args[i] == "--disable" || args[i] == "--enable") && i+1 < len(args) {
			c.Args = append(c.Args, args[i], args[i+1])
			i++
		}
	}
	return c.Cmd
}

type codexSession struct {
	thread, turn, resume, fork, root string
	marks                            string // directory of the instructions each native thread already holds (instructionsMark)
	stage                            int
	profile                          M
	steers                           map[float64]string
	nextID                           float64
	version                          any
	turnStartedAtMs                  int64
	itemStarted                      map[any]int64 // item id -> ms, for the items Codex reports without durationMs
	quotaReadPending                 bool
	quotaReadAgain                   bool
}

// instructionsSum: the mark of one developer instructions text.
func instructionsSum(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// instructionsMark: the mark of the instructions the native thread already holds, or "" when unknown (no marks
// directory, a thread from before marks, an unreadable file): unknown injects, as before.
func (s *codexSession) instructionsMark(thread string) string {
	if s.marks == "" || thread == "" || strings.ContainsAny(thread, `/\`) {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(s.marks, thread))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// markInstructions records that the thread now holds this instructions text; a failed write only costs one injection.
func (s *codexSession) markInstructions(thread, instructions string) {
	if s.marks == "" || thread == "" || instructions == "" || strings.ContainsAny(thread, `/\`) {
		return
	}
	if os.MkdirAll(s.marks, 0o700) == nil {
		_ = os.WriteFile(filepath.Join(s.marks, thread), []byte(instructionsSum(instructions)), 0o600)
	}
}

func (s *codexSession) Initialize() map[string]any {
	return M{"id": 1, "method": "initialize", "params": M{"clientInfo": M{"name": "fleet", "version": "0.1.0"}, "capabilities": M{"experimentalApi": true}}}
}

// Steer is T3 CodexAdapterV2 steer: turn/steer with expectedTurnId of the active turn.
func (s *codexSession) Steer(text, command string) map[string]any {
	if s.stage != 3 || s.thread == "" || s.turn == "" {
		return nil
	}
	s.nextID++
	if s.steers == nil {
		s.steers = map[float64]string{}
	}
	s.steers[s.nextID] = command
	return M{"id": s.nextID, "method": "turn/steer", "params": M{"threadId": s.thread, "expectedTurnId": s.turn, "input": []any{M{"type": "text", "text": text, "text_elements": []any{}}}}}
}

func (s *codexSession) config() any {
	if has(s.profile, "agentConfig") {
		return s.profile["agentConfig"]
	}
	return s.profile
}

// codexUnsandboxed: the profile turns Codex's sandbox off (settings.sandbox false), as Fleet runs Claude's Bash. A
// read-only start stays read-only.
func codexUnsandboxed(profile any) bool { return jAt(profile, "settings", "sandbox") == false }

func (s *codexSession) nativeReadOnly() bool {
	return jIsTrue(s.profile, "readOnly") || contract.RunsWithoutCheckout("codex", []byte(enc(s.config())))
}

func (s *codexSession) turnRequest() M {
	input := []any{M{"type": "text", "text": s.profile["text"], "text_elements": []any{}}}
	for _, path := range jArr(s.profile, "localImages") { // attached images (attachments.go)
		input = append(input, M{"type": "localImage", "path": path})
	}
	params := M{"threadId": s.thread, "model": s.profile["model"], "effort": s.profile["effort"], "input": input}
	if s.nativeReadOnly() {
		params["sandboxPolicy"] = M{"type": "readOnly", "networkAccess": s.profile["gitNetwork"] == true}
	} else if codexUnsandboxed(s.config()) {
		params["sandboxPolicy"] = M{"type": "dangerFullAccess"}
	} else if has(s.profile, "writableRoots") {
		params["sandboxPolicy"] = M{"type": "workspaceWrite", "writableRoots": s.profile["writableRoots"], "networkAccess": s.profile["gitNetwork"] == true}
	}
	if len(codexPrivate()) > 0 {
		delete(params, "sandboxPolicy") // the thread's config carries the mode and the private-folder profile
	}
	return M{"id": 3, "method": "turn/start", "params": params}
}

// A thread/start reply can allocate an ID without creating a resumable rollout.
// Publish it to Fleet only once Codex accepts a turn on the thread.
func (s *codexSession) observeTurnStart(id string, frame M) M {
	if id == "" || s.turn != "" {
		return nil
	}
	s.turn, s.turnStartedAtMs = id, nowMs()
	return M{"type": "turn.started", "thread_id": s.thread, "native": frame}
}

// codexResumeRejected: Codex refused thread/resume before any turn was sent. reason keeps the stable form the coordinator
// classifies (the RPC code); detail is Codex's own error message, redacted and capped, for diagnosis only.
type codexResumeRejected struct{ reason, detail string }

func (e codexResumeRejected) Error() string { return e.reason }

// nativeErrorDetailRunes bounds a native error message kept on a protocol.failed event, as the coordinator bounds
// the stored problem detail (compactProblemDetail, 180).
const nativeErrorDetailRunes = 180

// nativeErrorDetail: error.message of a native JSON-RPC error reply with credentials redacted, whitespace collapsed
// and the text cut to nativeErrorDetailRunes runes. Redaction runs before the cut, so a cut token never escapes.
func nativeErrorDetail(f rpcFrame) string {
	msg, _ := str(jAt(f.Error.V, "message"))
	msg = strings.Join(strings.Fields(redactLine(strings.ToValidUTF8(msg, ""))), " ")
	if r := []rune(msg); len(r) > nativeErrorDetailRunes {
		msg = string(r[:nativeErrorDetailRunes-3]) + "..."
	}
	return msg
}

type codexTurnStartRejected string

func (e codexTurnStartRejected) Error() string { return string(e) }

const codexQuotaReadID = 5

// A notification's windows may lack identity. Ask the running native session
// for its current windows and identity without changing the turn's lifecycle.
func (s *codexSession) quotaRead() []M {
	if !jIsTrue(s.profile, "verifyQuotaIdentity") {
		return nil
	}
	if s.quotaReadPending {
		s.quotaReadAgain = true
		return nil
	}
	s.quotaReadPending = true
	return []M{{"id": codexQuotaReadID, "method": "account/rateLimits/read"}}
}

func codexLimitResult(v M) M {
	limits := jAt(v, "result", "rateLimits")
	if limits == nil {
		limits = jAt(v, "result")
	}
	return codexLimitReading(limits, v)
}

func (s *codexSession) Receive(v map[string]any) ([]map[string]any, map[string]any, bool, error) {
	f := typed[rpcFrame](v)
	if f.request() {
		return []M{{"id": f.ID.V, "error": M{"code": -32601, "message": "Fleet denies ungranted native request"}}}, nil, false, nil
	}
	if id, ok := num(f.ID.V); ok {
		if cmd, ok := s.steers[id]; ok {
			delete(s.steers, id)
			return nil, M{"type": "steer.result", "commandId": cmd, "ok": !f.Error.Set, "native": v}, false, nil
		}
	}
	if f.isID(codexQuotaReadID) && s.quotaReadPending {
		s.quotaReadPending = false
		if s.quotaReadAgain {
			s.quotaReadAgain = false
			return s.quotaRead(), nil, false, nil
		}
		if f.Error.Set {
			return nil, nil, false, nil
		}
		id, ok := str(jAt(v, "result", "accountId"))
		if !ok || id == "" {
			return nil, nil, false, nil
		}
		reading := codexLimitResult(v)
		delete(reading, "native")
		fingerprint := sha256.Sum256([]byte(id))
		reading["quotaIdentityFingerprint"] = hex.EncodeToString(fingerprint[:])
		reading["source"] = string(contract.LimitSourceExecution)
		return nil, reading, false, nil
	}
	if f.Error.Set {
		if f.isID(2) && s.stage == 1 && s.resume != "" {
			return nil, nil, false, codexResumeRejected{reason: "thread/resume rejected by Codex (RPC " + f.errorCode() + ")", detail: nativeErrorDetail(f)}
		}
		if f.isID(3) && s.stage == 2 && s.turn == "" && f.errorCode() == "-32602" &&
			jAt(f.Error.V, "data", "input_error_code") == "input_too_large" {
			return nil, nil, false, codexTurnStartRejected("turn/start rejected by Codex (RPC -32602, input_too_large)")
		}
		return nil, nil, false, fmt.Errorf("native protocol request failed: %s", f.errorCode())
	}
	instructions := launchOf(s.config()).Instructions
	r := typed[codexResult](f.Result)
	switch {
	case f.isID(1) && s.stage == 0:
		s.stage = 1
		if r.UserAgent != nil {
			s.version = *r.UserAgent
		}
		p := s.profile
		params := M{"cwd": s.root, "model": p["model"], "approvalPolicy": "never", "sandbox": "workspace-write", "developerInstructions": instructions,
			"config": M{"model_reasoning_effort": p["effort"], "sandbox_workspace_write.network_access": p["gitNetwork"] == true}}
		if s.nativeReadOnly() {
			params["sandbox"] = "read-only"
		} else if codexUnsandboxed(s.config()) {
			params["sandbox"] = "danger-full-access"
		} else if has(p, "writableRoots") {
			params["config"].(M)["sandbox_workspace_write.writable_roots"] = p["writableRoots"]
		}
		if err := requireInstallSet(); err != nil {
			return nil, nil, false, err
		}
		if folders := codexPrivate(); len(folders) > 0 {
			// The legacy selector outranks the named permission profile: send the mode as config and no selector, so the
			// profile that denies the private folders stays in force.
			cfg := params["config"].(M)
			mode, _ := params["sandbox"].(string)
			cfg["sandbox_mode"] = mode
			delete(params, "sandbox")
			cfg["default_permissions"] = "fleet-private"
			cfg["permissions"] = codexPrivatePermissions(folders, mode, s.root, jStrings(p["writableRoots"]), p["gitNetwork"] == true)
		}
		method := "thread/start"
		if s.resume != "" {
			method, params["threadId"] = "thread/resume", s.resume
		} else if s.fork != "" {
			method, params["threadId"] = "thread/fork", s.fork
		}
		next := []M{{"method": "initialized"}, {"id": 2, "method": method, "params": params}}
		return append(next, s.quotaRead()...), nil, false, nil
	case f.isID(2) && s.stage == 1:
		if r.Thread.ID == nil {
			return nil, nil, false, errors.New("missing native thread")
		}
		thread := *r.Thread.ID
		if s.resume != "" && s.resume != thread {
			return nil, nil, false, codexResumeRejected{reason: "resumed thread identity mismatch"}
		}
		s.thread, s.stage = thread, 2
		next := []M{s.turnRequest()}
		held := s.resume
		if held == "" {
			held = s.fork // a fork copies its source thread's history
		}
		switch {
		case held == "":
			s.markInstructions(thread, instructions) // a new thread got them as its initial developer context
		case instructions != "" && s.instructionsMark(held) != instructionsSum(instructions):
			// A resumed thread keeps its recorded developer context; changed instructions are appended once. The same
			// text is not appended again: every copy stays in the history and is re-read on every later turn.
			s.stage = 4
			next = []M{{"id": 4, "method": "thread/inject_items", "params": M{"threadId": thread,
				"items": []any{M{"type": "message", "role": "developer", "content": []any{M{"type": "input_text", "text": instructions}}}}}}}
		default:
			s.markInstructions(thread, instructions)
		}
		started := M{"type": "thread.started", "thread_id": thread, "harnessVersion": s.version, "native": v}
		if r.Model != "" { // start, resume and fork all answer with the model applied to this run
			started["model"] = r.Model
		}
		return next, started, false, nil
	case f.isID(4) && s.stage == 4:
		s.stage = 2
		s.markInstructions(s.thread, instructions)
		return []M{s.turnRequest()}, nil, false, nil
	case f.isID(3) && s.stage == 2:
		s.stage = 3
		return nil, s.observeTurnStart(r.Turn.ID, v), false, nil
	}
	p := typed[codexParams](f.Params)
	method := f.method()
	// Limit readings (people-access §8): the account-wide notification carries no thread.
	if method == "account/rateLimits/updated" {
		return s.quotaRead(), codexLimitReading(p.RateLimits, v), false, nil
	}
	// Which tool servers the run has: the name and state only, never the server's error text.
	if method == "mcpServer/startupStatus/updated" {
		return nil, M{"type": "mcp.status", "mcp_servers": []any{M{"name": jAt(v, "params", "name"), "status": jAt(v, "params", "status")}}}, false, nil
	}
	if p.ThreadID == nil || s.thread == "" || *p.ThreadID != s.thread {
		return nil, nil, false, nil
	}
	if method == "turn/started" && (s.stage == 2 || s.stage == 3) {
		return nil, s.observeTurnStart(p.Turn.ID, v), false, nil
	}
	if p.TurnID != nil && *p.TurnID != s.turn {
		return nil, nil, false, nil
	}
	switch {
	case method == "item/started":
		if s.itemStarted == nil {
			s.itemStarted = map[any]int64{}
		}
		s.itemStarted[jAt(v, "params", "item", "id")] = nowMs()
	case method == "item/completed" && s.turn != "" && isStr(p.TurnID, s.turn):
		item, _ := jClone(p.Item.V).(M) // a copy: the frame is forwarded as received
		if item == nil {
			return nil, nil, false, errors.New("codex item: not an object")
		}
		// contracts Item: these fields are strings when present.
		strs := typed[codexItemStrings](p.Item)
		for _, x := range []struct {
			k string
			r jsonValue
		}{{"type", strs.Type}, {"text", strs.Text}, {"command", strs.Command}, {"name", strs.Name}, {"status", strs.Status}} {
			if x.r.V != nil {
				if _, ok := valStr(x.r); !ok {
					return nil, nil, false, fmt.Errorf("codex item: %s must be a string", x.k)
				}
			}
		}
		it := typed[codexItem](p.Item)
		if it.Type == "agentMessage" {
			item["type"] = "agent_message"
		}
		// Codex collab (spawn_agent etc.): child threads are accounted under this parent execution.
		children := []any{}
		if it.Type == "collabAgentToolCall" {
			for _, c := range it.ReceiverThreadIDs {
				model := it.Model
				if model == nil {
					model = s.profile["model"]
				}
				thread, _ := c.(string)
				children = append(children, M{"threadId": c, "parentThreadId": s.thread, "tool": it.Tool.V, "binding": M{"model": model, "account": "parent"}, "state": it.AgentsStates[thread]})
			}
		}
		took := item["durationMs"]
		if at, ok := s.itemStarted[item["id"]]; ok && took == nil {
			took = nowMs() - at
		}
		delete(s.itemStarted, item["id"])
		return nil, M{"item": item, "type": "item.completed", "children": children, "native": v, "toolServer": item["server"], "toolMs": took}, false, nil
	case method == "model/rerouted" && p.ToModel != "": // the server gave the turn to another model
		return nil, M{"type": "model.rerouted", "model": p.ToModel, "native": v}, false, nil
	case method == "thread/tokenUsage/updated":
		return nil, M{"type": "usage.observation", "usage": p.TokenUsage, "native": v}, false, nil
	case method == "turn/completed" && s.stage != 5 && s.turn != "" && p.Turn.ID == s.turn:
		s.stage = 5
		t := "turn.failed"
		if p.Turn.Status == "completed" {
			t = "turn.completed"
		}
		ev := M{"type": t, "error": p.Turn.Error, "native": v}
		dur := p.Turn.DurationMs
		if dur == nil && s.turnStartedAtMs > 0 {
			dur = max(nowMs()-s.turnStartedAtMs, int64(0))
		}
		s.turnStartedAtMs = 0
		if dur != nil {
			ev["durationMs"] = dur
		}
		return nil, ev, true, nil
	}
	return nil, nil, false, nil
}
