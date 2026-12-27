package main

// ACP protocol version 1 session (qualified with Antigravity 1.5.3 and 1.5.4). Protocol shapes: AgentQ d0f6bfa acp.rs; T3 d0f1f72 AntigravityAcpSupport and
// AcpSessionRuntime. Behavioural reuse only; no source copied. Fleet owns admission, logs and process cleanup.

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

type acpProtocolError struct {
	message string
	class   string
}

func (e acpProtocolError) Error() string { return e.message }

var (
	acpInvalidResult     = acpProtocolError{"ACP response missing successful result", "invalid-result"}
	acpProtocolVersion   = acpProtocolError{"unqualified ACP protocol version", "protocol-version"}
	acpMissingSessionID  = acpProtocolError{"ACP session ID missing", "missing-session-id"}
	acpModeUnavailable   = acpProtocolError{"requested ACP mode unavailable", "mode-unavailable"}
	acpModeUnconfirmed   = acpProtocolError{"ACP did not confirm the requested mode", "mode-unconfirmed"}
	acpMissingStopReason = acpProtocolError{"ACP stop reason missing", "missing-stop-reason"}
)

type acpSession struct {
	stage                   int
	session, resume, root   string
	mode, primaryModeID     string
	modelSelect, modeSelect string
	legacyModeAvailable     bool
	useDefaultModel         bool   // local sandbox probe uses the login's default model
	defaultModel            string // with useDefaultModel: the model the session reports, "" when it names none
	legacyModelMode         *acpConfigOption
	profile                 M
	servers                 M
	loadParams              M    // an Antigravity session/resume: what session/load takes if it fails
	loading                 bool // that session/load was sent: its reply (8), not the resume's (2), is awaited
	promptStartedAtMs       int64
	// A steer is a second session/prompt: the agent ends the earlier one and takes the text into the running turn.
	promptID     int              // the prompt whose response ends the turn: 5 (also 0), or the latest steer's
	steers       map[int]acpSteer // by the id of the steer's prompt
	steeredUsage any              // the usage of the prompts a steer ended
	quotaText    strings.Builder
	// refused: the last action Antigravity was refused and wrote no text after; owed: no prompt to go on was sent for
	// it yet; continued: the prompts sent.
	refused   string
	owed      bool
	continued int
	// readRoots: the run's staged inputs and, with a browser grant, staged captures. A read_file request for a path
	// inside one is granted once, any other path is refused.
	readRoots []string
}

func newACPSession(root, resume string, profile, servers M) *acpSession {
	s := &acpSession{root: root, resume: resume, profile: profile, servers: servers}
	s.mode, _ = str(jAt(s.config(), "settings", "mode"))
	if jIsTrue(profile, "readOnly") {
		s.mode = "plan"
	} else if s.sandboxedWrite() {
		s.mode = antigravitySandboxACPMode
	}
	return s
}

// openID: the id of the session request whose reply is awaited.
func (s *acpSession) openID() float64 {
	if s.loading {
		return 8
	}
	return 2
}

// antigravitySandboxACPMode: the ACP mode Fleet asks for when a profile's accept-edits turn runs in Antigravity's
// terminal sandbox. In accept-edits, Antigravity 1.5.x mounts the workspace read-only inside the sandbox; only auto
// mounts it read-write (docs/contracts/execution-and-dispatch.md, T-FLT-1068).
const antigravitySandboxACPMode = "auto"

// sandboxedWrite: an Antigravity turn whose profile asks for accept-edits with the terminal sandbox on, not read-only.
func (s *acpSession) sandboxedWrite() bool {
	mode, _ := str(jAt(s.config(), "settings", "mode"))
	return pharness(s.profile) == "antigravity" && mode == "accept-edits" && !jIsTrue(s.profile, "readOnly") &&
		jIsTrue(s.config(), "settings", "sandbox")
}

func (s *acpSession) config() any {
	if has(s.profile, "agentConfig") {
		return s.profile["agentConfig"]
	}
	return s.profile
}

func (s *acpSession) Initialize() map[string]any {
	return M{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": M{"protocolVersion": 1, "clientCapabilities": M{}, "clientInfo": M{"name": "fleet", "version": "0.1.0"}}}
}

// acpSteer: a steer's command, the prompt it ends and, once that answered, the answer (the turn's end if the steer's
// own prompt is refused).
type acpSteer struct {
	command  string
	previous int
	ended    M
}

// Steer: Antigravity 1.6.3 takes a session/prompt while one runs (checked against the pinned CLI; its documentation
// says one prompt per turn). The running tool finishes and the text enters the next model request.
func (s *acpSession) Steer(text, command string) map[string]any {
	if s.stage != 5 || !contract.HarnessSteers(pharness(s.profile)) {
		return nil
	}
	if s.steers == nil {
		s.steers = map[int]acpSteer{}
	}
	id := max(s.promptID, 99) + 1
	s.steers[id] = acpSteer{command: command, previous: max(s.promptID, 5)}
	s.promptID = id
	return acpRequest(id, "session/prompt", M{"sessionId": s.session, "prompt": []any{M{"type": "text", "text": text}}})
}

// steerAnswer handles a response a steer changes: the refusal of a steer's prompt, and the end of a prompt a later one
// replaced. handled false: this response ends the turn.
func (s *acpSession) steerAnswer(f rpcFrame, v M) (out []M, ev M, done, handled bool, err error) {
	id, ok := num(f.ID.V)
	if !ok || s.stage != 5 {
		return nil, nil, false, false, nil
	}
	if steer, ok := s.steers[int(id)]; ok && f.Error.Set && acpQuotaRejection(f, v) == nil {
		delete(s.steers, int(id))
		ev = M{"type": "steer.result", "commandId": steer.command, "ok": false, "native": v}
		if int(id) != s.promptID {
			return nil, ev, false, true, nil
		}
		s.promptID = steer.previous
		if steer.ended == nil {
			return nil, ev, false, true, nil
		}
		// The earlier prompt had already ended: its answer ends the turn.
		out, turn, done, err := s.Receive(steer.ended)
		if turn != nil {
			turn["refusedSteer"] = steer.command
		}
		return out, turn, done, true, err
	}
	for next, steer := range s.steers {
		if steer.previous == int(id) && !f.Error.Set {
			steer.ended = v
			s.steers[next] = steer
			s.steeredUsage = addCounts(s.steeredUsage, jAt(v, "result", "usage"))
			return nil, nil, false, true, nil
		}
	}
	return nil, nil, false, false, nil
}

// taken marks the event that shows the agent working on a steer: the first one after the prompt it replaced ended, or
// the answer to the steer's own prompt. Only then is the text delivered: a refusal can still come before it.
func (s *acpSession) taken(ev M, answered int) {
	for id, steer := range s.steers {
		if steer.ended != nil || id == answered {
			ev["steered"] = steer.command
			delete(s.steers, id)
			return
		}
	}
}

// untaken: the commands of the steers the agent never took.
func (s *acpSession) untaken() (commands []string) {
	for _, steer := range s.steers {
		commands = append(commands, steer.command)
	}
	return commands
}

func acpRequest(id int, method string, params M) M {
	return M{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

func (s *acpSession) prompt() M {
	s.stage = 5
	s.promptStartedAtMs = nowMs()
	text := launchOf(s.profile).Text
	if instructions := launchOf(s.config()).Instructions; instructions != "" {
		text = fmt.Sprintf("Explicit Fleet instructions (user role):\n%s\n\nTask:\n%s", instructions, text)
	}
	s.promptID = 5
	return acpRequest(5, "session/prompt", M{"sessionId": s.session, "prompt": []any{M{"type": "text", "text": text}}})
}

// ACP v1 peers may expose the model and mode through select options instead of the legacy fields.
func acpSelect(result acpResult, category, value, pinnedID string) *acpConfigOption {
	options := result.configOptions()
	if i := acpSelectIndex(options, category, value, pinnedID); i >= 0 {
		return &options[i]
	}
	return nil
}

func acpSelectIndex(options []acpConfigOption, category, value, pinnedID string) int {
	for i, opt := range options {
		id, kind := opt.ID, opt.Category
		if (kind != category && (kind != "" || id != category)) || opt.Type != "select" ||
			id == "" || pinnedID != "" && id != pinnedID {
			continue
		}
		if value == "" || opt.CurrentValue == value || acpSelectHas(opt, value) {
			return i
		}
		// Only the primary mode can establish the session's access policy.
		if category == "mode" {
			break
		}
	}
	return -1
}

func acpValuesHave(values []acpOptionValue, value string) bool {
	return slices.ContainsFunc(values, func(o acpOptionValue) bool { return isStr(o.Value, value) })
}

func acpSelectHas(opt acpConfigOption, value string) bool {
	if acpValuesHave(opt.Options, value) {
		return true
	}
	for _, group := range opt.Options {
		if acpValuesHave(group.Options, value) {
			return true
		}
	}
	return false
}

func acpSelected(result acpResult, id, value string) bool {
	for _, opt := range result.configOptions() {
		if opt.ID == id && opt.Type == "select" && opt.CurrentValue == value {
			return true
		}
	}
	return false
}

func (s *acpSession) setOption(id int, option, value string) M {
	return acpRequest(id, "session/set_config_option", M{"sessionId": s.session, "configId": option, "value": value})
}

// Keep the primary selector across configuration replies. A secondary mode
// cannot establish read-only access even if the peer changes the option order.
func (s *acpSession) selectMode(result acpResult) *acpConfigOption {
	if s.mode == "" {
		return nil
	}
	if s.primaryModeID == "" {
		if o := acpSelect(result, "mode", "", ""); o != nil {
			s.primaryModeID = o.ID
		}
	}
	return acpSelect(result, "mode", s.mode, s.primaryModeID)
}

func (s *acpSession) applyMode(result acpResult) (M, error) {
	if s.mode == "" {
		return s.prompt(), nil
	}
	if s.modelSelect == "" && s.legacyModeAvailable {
		s.stage = 3
		return acpRequest(4, "session/set_mode", M{"sessionId": s.session, "modeId": s.mode}), nil
	}
	option := s.selectMode(result)
	if option != nil && option.CurrentValue == s.mode {
		return s.prompt(), nil
	}
	if option == nil && !result.ConfigOptions.Set {
		// A legacy model acknowledgement may omit configOptions. Its
		// initial selector is still an address, but its prior value is stale.
		option = s.legacyModelMode
	}
	if option != nil {
		s.stage, s.modeSelect = 3, option.ID
		return s.setOption(4, s.modeSelect, s.mode), nil
	}
	if !s.legacyModeAvailable {
		return nil, acpModeUnavailable
	}
	s.stage = 3
	return acpRequest(4, "session/set_mode", M{"sessionId": s.session, "modeId": s.mode}), nil
}

func (s *acpSession) observeLegacyMode(result acpResult) {
	s.legacyModeAvailable = slices.ContainsFunc(result.Modes.AvailableModes, func(m struct {
		ID *string `json:"id"`
	}) bool {
		return isStr(m.ID, s.mode)
	})
}

// selectModel returns nil when the peer has not offered the exact model yet.
func (s *acpSession) selectModel(result acpResult, model string) (M, error) {
	s.observeLegacyMode(result)
	if option := acpSelect(result, "model", model, ""); option != nil {
		s.modelSelect = option.ID
		if option.CurrentValue == model {
			return s.applyMode(result)
		}
		s.stage = 2
		return s.setOption(3, s.modelSelect, model), nil
	}
	// Antigravity's legacy IDs can select an exact model and effort together.
	if !slices.ContainsFunc(result.Models.AvailableModels, func(m struct {
		ModelID *string `json:"modelId"`
	}) bool {
		return isStr(m.ModelID, model)
	}) {
		return nil, nil
	}
	s.legacyModelMode = s.selectMode(result)
	if s.mode != "" && s.legacyModelMode == nil && !s.legacyModeAvailable {
		return nil, acpModeUnavailable
	}
	s.stage = 2
	return acpRequest(3, "session/set_model", M{"sessionId": s.session, "modelId": model}), nil
}

// Antigravity requests ACP permission during its active turn. Fleet grants a single
// allow_once only for explicitly injected Code Mode MCP tools (when codeMode is
// enabled), other Fleet-injected s.servers MCP tools (either request form), or run_command (kind
// "execute") when a sandboxed accept-edits profile runs in ACP mode auto, or read_file (kind "read") of a file inside one of
// readRoots, the run's staged inputs and browser captures.
func (s *acpSession) permission(params acpParams) string {
	if pharness(s.profile) != "antigravity" || s.stage != 5 || s.session == "" || params.SessionID != s.session {
		return ""
	}
	call := params.ToolCall
	if call.Status != "pending" || call.ToolCallID == "" {
		return ""
	}
	allowed := false
	switch {
	case (call.Name == "mcp_code_code" || call.Name == "mcp_code_poll") && call.Kind == "other":
		allowed = s.codeModeOn()
	case call.Kind == "other" && s.hasInjectedMCPTool(call.Name):
		allowed = true
	case call.Name == "call_mcp_tool" && call.Kind == "execute":
		allowed = s.mayCallMCPTool(call.Title, call.RawInput.V)
	case call.Name == "read_file" && call.Kind == "read":
		path, _ := str(jAt(call.RawInput.V, "Path"))
		allowed = s.mayRead(path)
	case call.Name == "run_command" && call.Kind == "execute":
		allowed = s.sandboxedWrite() && s.mode == antigravitySandboxACPMode
	}
	if !allowed {
		return ""
	}
	for _, opt := range params.Options {
		if opt.OptionID != "" && opt.Kind == "allow_once" {
			return opt.OptionID
		}
	}
	return ""
}

func (s *acpSession) codeModeOn() bool {
	mode := launchOf(s.config()).CodeMode
	return (mode == "add" || mode == "only") && has(s.servers, "code")
}

var mcpToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// mayCallMCPTool: Antigravity 1.5.30 and later ask for every MCP tool as call_mcp_tool and name the server and the tool
// in rawInput. The server must be one Fleet injected into this run, spelled exactly, and the title must name the same
// tool. A key other than the known ones is another shape and is refused.
func (s *acpSession) mayCallMCPTool(title string, rawInput any) bool {
	in, _ := rawInput.(M)
	for k := range in {
		if !slices.Contains([]string{"ServerName", "ToolName", "Arguments", "toolSummary"}, k) {
			return false
		}
	}
	server, _ := str(in["ServerName"])
	tool, _ := str(in["ToolName"])
	_, arguments := in["Arguments"].(M)
	if !arguments || !mcpToolName.MatchString(tool) || title != "MCP Tool "+tool {
		return false
	}
	if server == "code" {
		return (tool == "code" || tool == "poll") && s.codeModeOn()
	}
	return server != "" && has(s.servers, server)
}

// mayRead: path names a file inside one of readRoots, symbolic links resolved on both sides, so neither ".." nor a
// link leads out of it.
func (s *acpSession) mayRead(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, root := range s.readRoots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil || root == "" {
			continue
		}
		if rel, err := filepath.Rel(r, target); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// acpSanitizeMCPServer mirrors Antigravity ACP's sanitizeMCPServerName: ASCII
// letters, digits, '_' and '-' are kept; any other rune becomes '_'.
func acpSanitizeMCPServer(name string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, name)
}

func (s *acpSession) hasInjectedMCPTool(callName string) bool {
	if !strings.HasPrefix(callName, "mcp_") {
		return false
	}
	for srv := range s.servers {
		if srv == "" || srv == "code" {
			continue
		}
		sanitized := acpSanitizeMCPServer(srv)
		for _, candidate := range []string{sanitized, strings.ReplaceAll(sanitized, "-", "_")} {
			prefix := "mcp_" + candidate + "_"
			if strings.HasPrefix(callName, prefix) && len(callName) > len(prefix) {
				return true
			}
		}
	}
	return false
}

func (s *acpSession) Receive(v map[string]any) ([]map[string]any, map[string]any, bool, error) {
	f := typed[rpcFrame](v)
	if f.request() {
		id := f.ID.V
		reply := M{"jsonrpc": "2.0", "id": id, "error": M{"code": -32601, "message": "Fleet does not grant client file/terminal operations"}}
		if f.method() == "session/request_permission" {
			params := typed[acpParams](f.Params)
			if option := s.permission(params); option != "" {
				reply = M{"jsonrpc": "2.0", "id": id, "result": M{"outcome": M{"outcome": "selected", "optionId": option}}}
				return []M{reply}, M{"type": "permission.granted", "native": v}, false, nil
			}
			// "cancelled" ends Antigravity's whole turn; reject_once refuses this one action and the turn goes on.
			outcome := M{"outcome": "cancelled"}
			for _, opt := range params.Options {
				if opt.OptionID != "" && opt.Kind == "reject_once" && s.session != "" && params.SessionID == s.session {
					outcome = M{"outcome": "selected", "optionId": opt.OptionID}
				}
			}
			reply = M{"jsonrpc": "2.0", "id": id, "result": M{"outcome": outcome}}
			if pharness(s.profile) == "antigravity" && s.stage == 5 && params.SessionID == s.session {
				s.refused = cmp.Or(params.ToolCall.Title, params.ToolCall.Name, "a tool call")
				s.owed = true
			}
		}
		return []M{reply}, M{"type": "permission.refused", "native": v}, false, nil
	}
	if out, ev, done, handled, err := s.steerAnswer(f, v); handled {
		return out, ev, done, err
	}
	if f.Error.Set {
		ev := acpQuotaRejection(f, v)
		if ev != nil && pharness(s.profile) == "antigravity" {
			window := ev["readings"].([]contract.LimitWindow)[0]
			if window.ResetsAt == nil {
				message, _ := str(jAt(v, "error", "message"))
				window.ResetsAt = antigravityQuotaReset(message, nowMs())
				if window.ResetsAt == nil {
					window.ResetsAt = antigravityQuotaReset(s.quotaText.String(), nowMs())
				}
			}
			return s.rejectQuota(window.ResetsAt, v)
		}
		// agy (1.6.4) answers session/resume of a missing and of an unreadable conversation alike (-32603); only
		// session/load tells them apart, with -32002 for a missing one. Any other answer keeps the conversation.
		if s.stage == 1 && f.isID(2) && !s.loading && f.errorCode() == "-32603" && s.loadParams != nil {
			s.loading = true
			return []M{acpRequest(8, "session/load", s.loadParams)}, nil, false, nil
		}
		if message, _ := str(jAt(v, "error", "message")); pharness(s.profile) == "antigravity" && s.stage == 1 && f.isID(s.openID()) && s.resume != "" &&
			f.errorCode() == "-32002" && message == "Session not found: "+s.resume {
			return nil, nil, false, codexResumeRejected{reason: "antigravity resume rejected: session not found", detail: nativeErrorDetail(f)}
		}
		return nil, ev, false, fmt.Errorf("ACP request failed (code %s); no replay", f.errorCode())
	}
	if f.ID.Set && !f.resultObject() {
		return nil, nil, false, acpInvalidResult
	}
	r := typed[acpResult](f.Result)
	switch {
	case f.isID(1) && s.stage == 0:
		// Qualification is the ACP protocol version, not the runtime release: a pin on agentInfo.version refused every
		// vendor patch release (1.5.4) although the protocol was unchanged. The runtime version is retained in the
		// capabilities event below; capability gaps (resume, model, mode) are refused where they are used.
		if pv, _ := num(r.ProtocolVersion); pv != 1 {
			return nil, nil, false, acpProtocolVersion
		}
		method := "session/new"
		if s.resume != "" {
			switch {
			case r.AgentCapabilities.SessionCapabilities.Resume.Set:
				method = "session/resume"
			case r.AgentCapabilities.LoadSession:
				method = "session/load"
			default:
				return nil, nil, false, errors.New("native ACP resume unavailable")
			}
		}
		servers := []any{}
		for name, sv := range s.servers {
			servers = append(servers, M{"name": name, "command": jAt(sv, "command"), "args": jAt(sv, "args"), "env": []any{}})
		}
		params := M{"cwd": s.root, "mcpServers": servers}
		if s.resume != "" {
			params["sessionId"] = s.resume
		}
		if pharness(s.profile) == "antigravity" && method == "session/resume" && r.AgentCapabilities.LoadSession {
			s.loadParams = params
		}
		s.stage = 1
		return []M{acpRequest(2, method, params)}, M{"type": "capabilities", "native": v}, false, nil
	case f.isID(s.openID()) && s.stage == 1:
		id := s.resume
		if r.SessionID != nil {
			id = *r.SessionID
		}
		if id == "" {
			return nil, nil, false, acpMissingSessionID
		}
		if s.resume != "" && s.resume != id {
			return nil, nil, false, errors.New("ACP resumed identity mismatch")
		}
		s.session = id
		s.selectMode(r)
		if s.useDefaultModel {
			s.defaultModel = r.Models.CurrentModelID
			if option := acpSelect(r, "model", "", ""); option != nil {
				s.defaultModel = option.CurrentValue
			}
			s.observeLegacyMode(r)
			next, err := s.applyMode(r)
			return []M{next}, M{"type": "session.started", "conversation_id": id, "native": v}, false, err
		}
		model, ok := str(s.profile["model"])
		if !ok {
			return nil, nil, false, errors.New("model missing")
		}
		next, err := s.selectModel(r, model)
		if err != nil {
			return nil, nil, false, err
		}
		if next == nil {
			// An ACP peer can expose different models after a mode change.
			mode := s.selectMode(r)
			if s.mode == "" || mode == nil || mode.CurrentValue == s.mode {
				return nil, nil, false, errors.New("requested ACP model unavailable; no substitute")
			}
			s.stage, s.modeSelect = 7, mode.ID
			next = s.setOption(6, s.modeSelect, s.mode)
		}
		return []M{next}, M{"type": "session.started", "conversation_id": id, "native": v}, false, nil
	case f.isID(6) && s.stage == 7:
		if !acpSelected(r, s.modeSelect, s.mode) {
			return nil, nil, false, acpModeUnconfirmed
		}
		next, err := s.selectModel(r, launchOf(s.profile).Model)
		if err != nil {
			return nil, nil, false, err
		}
		if next == nil {
			return nil, nil, false, errors.New("requested ACP model unavailable; no substitute")
		}
		return []M{next}, M{"type": "configuration.applied", "native": v}, false, nil
	case f.isID(3) && s.stage == 2:
		if s.modelSelect != "" && !acpSelected(r, s.modelSelect, launchOf(s.profile).Model) {
			return nil, nil, false, errors.New("ACP did not apply the requested model")
		}
		next, err := s.applyMode(r)
		if err != nil {
			return nil, nil, false, err
		}
		return []M{next}, M{"type": "configuration.applied", "model": s.profile["model"], "native": v}, false, nil
	case f.isID(4) && s.stage == 3:
		if s.modeSelect != "" && !acpSelected(r, s.modeSelect, s.mode) {
			return nil, nil, false, acpModeUnconfirmed
		}
		// A legacy setter may acknowledge with an empty result. Check any
		// returned state, using the earlier exact selection for omitted fields.
		model := launchOf(s.profile).Model
		if observed := r.Models.CurrentModelID; !s.useDefaultModel && observed != "" && observed != model {
			return nil, nil, false, errors.New("ACP mode change did not retain the requested model")
		}
		if s.modelSelect != "" && (s.modeSelect != "" || r.ConfigOptions.Set) && !acpSelected(r, s.modelSelect, model) {
			return nil, nil, false, errors.New("ACP mode change did not retain the requested model")
		}
		return []M{s.prompt()}, M{"type": "configuration.applied", "native": v}, false, nil
	case f.isID(float64(max(s.promptID, 5))) && s.stage == 5:
		if reset := antigravityQuotaReset(s.quotaText.String(), nowMs()); reset != nil {
			return s.rejectQuota(reset, v)
		}
		// Antigravity can end its turn on a refusal although it was answered "deny": the same session is asked to go on.
		if isStr(r.StopReason, "end_turn") && s.refused != "" && s.owed && s.continued < 3 {
			s.owed = false
			s.continued++
			s.steeredUsage = addCounts(s.steeredUsage, r.Usage)
			s.quotaText.Reset()
			next := max(s.promptID, 99) + 1
			s.promptID = next
			ev := M{"type": "turn.continued", "refused": s.refused, "native": v}
			if id, ok := num(f.ID.V); ok {
				s.taken(ev, int(id))
			}
			text := "Fleet refused this action: " + s.refused + "\nDo not retry it. Go on with the task without it and finish with your answer."
			return []M{acpRequest(next, "session/prompt", M{"sessionId": s.session, "prompt": []any{M{"type": "text", "text": text}}})}, ev, false, nil
		}
		s.stage = 6
		if r.StopReason == nil {
			return nil, nil, false, acpMissingStopReason
		}
		stop := *r.StopReason
		t := "turn.failed"
		if stop == "end_turn" {
			t = "turn.completed"
		}
		ev := M{"type": t, "usage": addCounts(s.steeredUsage, r.Usage), "stopReason": stop, "native": v}
		if s.promptStartedAtMs > 0 {
			ev["durationMs"] = max(nowMs()-s.promptStartedAtMs, int64(0))
			s.promptStartedAtMs = 0
		}
		if stop == "end_turn" && s.refused != "" {
			ev["endedAfterRefusal"] = s.refused
		}
		if id, ok := num(f.ID.V); ok {
			s.taken(ev, int(id))
		}
		return nil, ev, true, nil
	case f.method() == "session/update" && s.session != "":
		if p := typed[acpParams](f.Params); p.SessionID == s.session {
			if pharness(s.profile) == "antigravity" && s.stage == 5 {
				update := typed[acpUpdate](p.Update)
				if update.SessionUpdate == "agent_message_chunk" {
					text := textOf(update.Content.V)
					s.quotaText.WriteString(text)
					if text != "" {
						s.refused = ""
					}
				}
			}
			ev := M{"type": "acp.update", "update": p.Update.V, "native": v}
			s.taken(ev, 0)
			return nil, ev, false, nil
		}
	}
	return nil, nil, false, nil
}

// agy can finish with end_turn and put the provider's rejection in message chunks.
var antigravityQuotaAnswer = regexp.MustCompile(`(?ims)^\s*Individual quota reached\b.*?\bResets in[ \t]+((?:[0-9]+[ \t]*[hms][ \t]*)+)[.!]?\s*\z`)

const antigravityQuotaStop = contract.AntigravityQuotaStop

type antigravityQuotaError struct{ reset *int64 }

func (antigravityQuotaError) Error() string {
	return "provider rejected the turn because quota was reached"
}

func antigravityQuotaReset(text string, now int64) *int64 {
	match := antigravityQuotaAnswer.FindStringSubmatch(text)
	if match == nil {
		return nil
	}
	duration, err := time.ParseDuration(strings.ToLower(strings.Join(strings.Fields(match[1]), "")))
	if err != nil || duration <= 0 {
		return nil
	}
	reset := now + duration.Milliseconds()
	return &reset
}

func (s *acpSession) rejectQuota(reset *int64, raw M) ([]M, M, bool, error) {
	s.stage = 6
	groups := []string{contract.AntigravityGeminiGroup, contract.AntigravityClaudeGPTGroup}
	if group := contract.AntigravityQuotaGroup(launchOf(s.profile).Model); group != "" {
		groups = []string{group}
	}
	status := "rejected"
	windows := make([]contract.LimitWindow, 0, len(groups))
	for _, group := range groups {
		windows = append(windows, contract.LimitWindow{Period: "5h-" + group, Model: &group, ResetsAt: reset, Status: &status})
	}
	return nil, M{"type": "limit_reading", "harness": "antigravity", "source": "run", "readings": windows, "native": raw}, false, antigravityQuotaError{reset}
}

// acpQuotaRejection emits a rejected limit_reading event when an ACP JSON-RPC error indicates a quota or rate-limit rejection.
func acpQuotaRejection(f rpcFrame, raw M) M {
	errObj, _ := f.Error.V.(map[string]any)
	rawMsg, _ := errObj["message"].(string)
	msg := strings.ToLower(rawMsg)
	code := f.errorCode()
	isQuota := code == "429" ||
		strings.Contains(msg, "quota") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "rate_limit") ||
		strings.Contains(msg, "resource_exhausted") ||
		strings.Contains(msg, "too many requests")
	if !isQuota {
		return nil
	}
	status := "rejected"
	w := contract.LimitWindow{
		Period: "weekly",
		Status: &status,
	}
	if data, ok := errObj["data"].(map[string]any); ok {
		if ms, ok := num(data["resetsAt"]); ok && ms > 0 {
			v := int64(ms)
			w.ResetsAt = &v
		} else if sec, ok := num(data["retryAfter"]); ok && sec > 0 {
			v := nowMs() + int64(sec*1000)
			w.ResetsAt = &v
		}
	}
	return M{
		"type":     "limit_reading",
		"source":   "run",
		"readings": []contract.LimitWindow{w},
		"native":   raw,
	}
}
