package main

// Agent gaps (docs/designs/fleet-telemetry.md#10-agent-gaps): what agents lack. A failed tool call of an agent run (a failed tool
// block in the run's stored events, fleetNormalized.blocks) and a failed gateway call (a tool_run row of spool ingest)
// get a gap class from the rule table config/agent-gaps.json at ingest; agent_gap keeps one row per classified failure.
// agent_gaps reads a window grouped by class with daily counts and the setting that controls each class;
// when the rules change, the agent-gaps pass classifies the recorded gaps again; agent_gaps_reclassify reads every run of
// the window.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "agent-gaps", time.Hour, func(ctx context.Context) error { return agentGapsCatchUp(ctx, a) })
	})
	op("agent_gaps", agentGaps)
	op("agent_gaps_reclassify", agentGapsReclassify)
}

const (
	gapLineMax      = 200 // runes of a decisive line
	gapDefaultDays  = 7
	gapMaxDays      = 30
	gapReclassDays  = 30 // the window the agent-gaps pass classifies again when the rules change
	gapReclassMax   = 90
	gapExamples     = 5
	gapBreakdownMax = 12
	gapReadMax      = 50000 // rows one read counts (AgentGapRows reads one more to tell)
)

// gapRules: config/agent-gaps.json, compiled.
type gapRules struct {
	Families   map[string]gapFamily `json:"families"`
	Finding    gapFindingRules      `json:"finding"`
	ShellTools string               `json:"shellTools"`
	Rules      []gapRule            `json:"rules"`
	shell      *regexp.Regexp
	digest     string
}

type gapFamily struct {
	NoFinding []string                 `json:"noFinding,omitempty"` // database-error: SQLSTATE classes (the first two characters) that open no finding
	Label     string                   `json:"label"`
	Title     string                   `json:"title"`
	Setting   contract.AgentGapSetting `json:"setting"`
}

type gapRule struct {
	Source string   `json:"source"`
	Shell  *bool    `json:"shell"`
	Tools  []string `json:"tools"`
	Match  string   `json:"match"`
	Class  string   `json:"class"`
	re     *regexp.Regexp
}

var (
	gapRulesMu     sync.Mutex
	gapRulesLoaded *gapRules
	gapRulesErr    error
)

func gapRulesPath() string { return filepath.Join(configDir(), "agent-gaps.json") }

// loadGapRules reads and compiles the rule table once per process (a release ships its config; a change takes a
// restart, which then reclassifies).
func loadGapRules() (*gapRules, error) {
	gapRulesMu.Lock()
	defer gapRulesMu.Unlock()
	if gapRulesLoaded == nil && gapRulesErr == nil {
		raw, err := os.ReadFile(gapRulesPath())
		if err == nil {
			gapRulesLoaded, gapRulesErr = parseGapRules(raw)
		} else {
			gapRulesErr = err
		}
	}
	return gapRulesLoaded, gapRulesErr
}

var gapClassTemplate = regexp.MustCompile(`\{(\d+|tool|connection)\}`)

func parseGapRules(raw []byte) (*gapRules, error) {
	var r gapRules
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("agent-gaps.json: %w", err)
	}
	var err error
	if r.shell, err = regexp.Compile(r.ShellTools); err != nil {
		return nil, fmt.Errorf("agent-gaps.json shellTools: %w", err)
	}
	if err := r.Finding.valid(); err != nil {
		return nil, err
	}
	if _, ok := r.Families["other"]; !ok {
		return nil, fmt.Errorf("agent-gaps.json: family other is required")
	}
	for i := range r.Rules {
		x := &r.Rules[i]
		if x.Source != "agent" && x.Source != "gateway" && x.Source != "dispatch" {
			return nil, fmt.Errorf("agent-gaps.json rule %d: source must be agent, gateway or dispatch", i)
		}
		if x.re, err = regexp.Compile(x.Match); err != nil {
			return nil, fmt.Errorf("agent-gaps.json rule %d: %w", i, err)
		}
		if x.Class == "skip" {
			continue
		}
		if _, ok := r.Families[gapFamilyOf(x.Class)]; !ok {
			return nil, fmt.Errorf("agent-gaps.json rule %d: class %s has no family", i, x.Class)
		}
		for _, m := range gapClassTemplate.FindAllStringSubmatch(x.Class, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n > x.re.NumSubexp() {
				return nil, fmt.Errorf("agent-gaps.json rule %d: class names group %d of %d", i, n, x.re.NumSubexp())
			}
		}
	}
	// Only what decides a class: an edited label, setting, reason or finding threshold classifies nothing again.
	classifier, err := json.Marshal([]any{r.ShellTools, r.Rules})
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(classifier)
	r.digest = hex.EncodeToString(h[:6])
	return &r, nil
}

func gapFamilyOf(class string) string { f, _, _ := strings.Cut(class, ":"); return f }

// gapFailure: one failed call as the rules see it. Text is the agent tool's output or error, or the gateway call's
// error code.
type gapFailure struct {
	Source, Tool, Connection, Text string
	FailureClasses                 *int64
	SQLState                       string // a gateway SQL call's database error state; set when the database itself answered
}

var gapTeeReadError = regexp.MustCompile("(?m)^tee: read error: [^\\r\\n]*\\r?$")
var gapOutputFence = regexp.MustCompile("(?ms)^ {0,3}(?:`{3,}[^`\\r\\n]*\\r?\\n.*?^ {0,3}`{3,}|~{3,}[^\\r\\n]*\\r?\\n.*?^ {0,3}~{3,})[ \\t]*\\r?$")

// classify answers the failure's class and decisive line; ok is false when it is no gap (a skip rule, or a shell
// command no rule names: its exit status is the program's answer, not something the agent lacks).
func (r *gapRules) classify(f gapFailure) (class, line string, ok bool) {
	if f.Source == "agent" && f.Tool == "agent_tool_result" && (f.Connection == "" || f.Connection == "fleet") &&
		strings.Contains(f.Text, "Outcome unknown; inspect this request again.") {
		return "", "", false // a pending local lookup observes the original request
	}
	if f.Source == "gateway" {
		subject := gapKey(f.Connection) + "/" + gapKey(f.Tool)
		if f.SQLState != "" && f.Text != "caller-cancelled" && !databaseOutage(f.Text, f.SQLState) {
			return "database-error:" + subject, f.SQLState, true // the database refused the statement (unknown column, no grant, constraint): never a gateway refusal
		}
		switch contract.RecordedCallErrorClass(f.Text, f.FailureClasses) {
		case contract.CallCaller:
			if f.Text == "caller-cancelled" {
				return "", "", false
			}
			return "gateway-rejected:" + subject, f.Text, true
		case contract.CallNotEvidence:
			return "", "", false
		case contract.CallKey:
			if creditStatus(callFailureStatus(f.Text)) {
				return "gateway-quota", f.Text, true
			}
			return "mcp-refused:" + subject, f.Text, true
		case contract.CallService:
			if callFailureStatus(f.Text) == 429 {
				return "gateway-quota", f.Text, true
			}
			return "gateway-provider-down:" + gapKey(f.Connection), f.Text, true
		default:
			return "other", decisiveLine(f.Text), true
		}
	}
	shell := f.Source == "agent" && r.shell.MatchString(f.Tool)
	// Ignore known non-write output without discarding other diagnostics from the command.
	writeText := f.Text
	if f.Source == "agent" && strings.Contains(writeText, "tee: read error:") {
		writeText = gapTeeReadError.ReplaceAllString(writeText, "\n\n")
	}
	if shell && (strings.Contains(writeText, "```") || strings.Contains(writeText, "~~~")) {
		writeText = gapOutputFence.ReplaceAllString(writeText, "\n\n")
	}
	for _, x := range r.Rules {
		if x.Source != f.Source || (x.Shell != nil && *x.Shell != shell) || (len(x.Tools) > 0 && !slices.Contains(x.Tools, f.Tool)) {
			continue
		}
		matchText := f.Text
		if x.Class == "sandbox-write" {
			matchText = writeText
		}
		m := x.re.FindStringSubmatchIndex(matchText)
		if m == nil {
			continue
		}
		if x.Class == "skip" {
			return "", "", false
		}
		class = gapClassTemplate.ReplaceAllStringFunc(x.Class, func(t string) string {
			switch k := t[1 : len(t)-1]; k {
			case "tool":
				return gapKey(f.Tool)
			case "connection":
				return gapKey(f.Connection)
			default:
				n, _ := strconv.Atoi(k)
				if 2*n+1 < len(m) && m[2*n] >= 0 {
					return gapKey(matchText[m[2*n]:m[2*n+1]])
				}
				return "-"
			}
		})
		return cutRunes(class, 120), lineAt(matchText, m[0]), true
	}
	if shell || harnessFailure(f.Tool) {
		return "", "", false
	}
	return "other", decisiveLine(f.Text), true
}

// databaseOutage: a SQL call that failed because the database is unavailable or broken, not because it refused the
// statement. The gateway names most of these (access-db-unavailable, access-unreachable); access-failed is its rest,
// where the state tells: operator intervention (57), system error (58), internal error (XX), MySQL's general HY000.
// Such a call stays a provider failure.
func databaseOutage(code, state string) bool {
	if code != "access-failed" {
		return strings.HasPrefix(code, "access-")
	}
	return state == "HY000" || strings.HasPrefix(state, "57") || strings.HasPrefix(state, "58") || strings.HasPrefix(state, "XX")
}

// harnessFailure: a failed block that is the run's own lifecycle (blocks.own in the executor: unparsed, *.failed, a
// Claude error result), not a tool call; the run's failure cause covers it unless a rule names what it lacked.
func harnessFailure(tool string) bool {
	return tool == "unparsed" || tool == "result" || strings.HasSuffix(tool, ".failed")
}

func callFailureStatus(code string) int64 {
	prefix, status, _ := strings.Cut(code, "-")
	if prefix != "http" && prefix != "provider" {
		return 0
	}
	n, _ := strconv.ParseInt(status, 10, 64)
	return n
}

func gapKey(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	return s
}

func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// lineAt: the line of text holding offset at, trimmed and cut to gapLineMax runes around at.
func lineAt(text string, at int) string {
	start := strings.LastIndexByte(text[:at], '\n') + 1
	end := len(text)
	if i := strings.IndexByte(text[at:], '\n'); i >= 0 {
		end = at + i
	}
	line := strings.TrimSpace(text[start:end])
	if utf8.RuneCountInString(line) <= gapLineMax {
		return line
	}
	from := max(at-start-gapLineMax/4, 0)
	for from > 0 && !utf8.RuneStart(text[start+from]) {
		from--
	}
	return cutRunes(strings.TrimSpace(text[start+from:end]), gapLineMax)
}

var decisiveWords = regexp.MustCompile(`(?i)error|fail|denied|refused|not found|invalid|unknown|cannot|can't|unable|rejected|missing`)

// decisiveLine: the first line naming an error, else the first non-empty line.
func decisiveLine(text string) string {
	first := ""
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if first == "" {
			first = l
		}
		if decisiveWords.MatchString(l) {
			return cutRunes(l, gapLineMax)
		}
	}
	return cutRunes(first, gapLineMax)
}

// ---- reading failures ----

// gapBlock: a tool block of fleetNormalized.blocks (contract.TranscriptTool as stored).
type gapBlock struct {
	Input  json.RawMessage `json:"input"`
	Kind   string          `json:"kind"`
	Name   string          `json:"name"`
	State  string          `json:"state"`
	Output json.RawMessage `json:"output"`
}

// eventFailures: the failed tool calls of one stored event's data, with their block index. The tool's server is the
// MCP name prefix (mcp__<server>__<tool>), Antigravity's Fleet MCP label ([Run ]mcp_fleet_<tool>), or, for Codex,
// the item's server; an empty output falls back to the item's error message (Codex keeps an MCP tool error there).
func eventFailures(data rawObject) []indexedFailure {
	var blocks []gapBlock
	json.Unmarshal(data.object("fleetNormalized")["blocks"], &blocks)
	var out []indexedFailure
	for i, b := range blocks {
		if b.Kind != "tool" || (b.State != "failed" && b.State != "error") {
			continue
		}
		tool, server := b.Name, ""
		if srv, t, ok := strings.Cut(strings.TrimPrefix(tool, "mcp__"), "__"); ok && strings.HasPrefix(tool, "mcp__") {
			server, tool = srv, t
		} else if t, ok := strings.CutPrefix(strings.TrimPrefix(tool, "Run "), "mcp_fleet_"); ok && t != "" {
			server, tool = "fleet", t
		}
		item := data.object("item")
		if s := item.text("server"); s != "" && server == "" {
			server = s
		}
		text := outputText(b.Output)
		if text == "" {
			text = errorText(item["error"])
		}
		if text == "" {
			text = errorText(data["error"])
		}
		if (server == "code" || server == "fleet-code" || server == "") && (tool == "code" || tool == "poll") {
			if inner, result := codeFleetDeliveryFailure(text); inner != "" {
				tool, server, text = inner, "fleet", result
			}
		}
		if (server == "fleet" || server == "") && tool == "agent_tool_result" {
			if inner := settledDelegationTool(text); inner != "" {
				tool = inner
			}
		}
		out = append(out, indexedFailure{i, gapFailure{Source: "agent", Tool: tool, Connection: server, Text: text}})
	}
	return out
}

// The same classifier serves both ingest and bounded transcript pages. The
// latter also covers runs retained before the current rule revision.
func threadToolGaps(v threadRow) map[int]string {
	r, err := loadGapRules()
	if err != nil {
		return nil
	}
	data := rawObject{"fleetNormalized": jsonBytes(rawObject{"blocks": jsonBytes(v.Blocks)}), "item": v.ToolItem, "error": v.ToolError}
	var out map[int]string
	for _, f := range eventFailures(data) {
		if class, _, ok := r.classify(f.gapFailure); ok && class != "other" {
			if out == nil {
				out = map[int]string{}
			}
			out[f.index] = class
		}
	}
	return out
}

// codeFleetDeliveryFailure reads the Code Mode reply's final metadata part, shared by code and poll.
// Only delegation statuses with the transport's envelope are attributed to a nested Fleet tool.
func codeFleetDeliveryFailure(text string) (tool, result string) {
	const prefix = "\n[code] "
	text = "\n" + text
	at := strings.LastIndex(text, prefix)
	if at < 0 {
		return "", ""
	}
	raw, _, _ := strings.Cut(text[at+len(prefix):], "\n")
	var meta struct {
		Error struct {
			Tool, Code, Outcome string
			Output              rawObject
		}
	}
	if json.Unmarshal([]byte(raw), &meta) != nil {
		return "", ""
	}
	e := meta.Error
	switch {
	case e.Code == "pending" && e.Outcome == "unknown" && e.Output.text("status") == "pending" &&
		strings.HasPrefix(e.Output.text("instruction"), "Outcome unknown; "):
	case e.Code == "tool-error" && e.Outcome == "error" && e.Output.text("error") == "Coordinator rejected delegation":
	default:
		return "", ""
	}
	return e.Tool, string(jsonBytes(e.Output))
}

// settledDelegationTool reads the original delegated operation preserved on a settled
// rejection returned through agent_tool_result.
func settledDelegationTool(text string) string {
	var body struct {
		Error string `json:"error"`
		Tool  string `json:"tool"`
	}
	if json.Unmarshal([]byte(text), &body) != nil || body.Error != "Coordinator rejected delegation" {
		return ""
	}
	return body.Tool
}

type indexedFailure struct {
	index int
	gapFailure
}

// outputText: a tool output as text: a string, the text parts of MCP content, an error's message, else its JSON.
func outputText(raw json.RawMessage) string {
	if isNull(raw) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []rawObject
	if json.Unmarshal(raw, &parts) == nil {
		return mcpContentText(parts)
	}
	var o rawObject
	if json.Unmarshal(raw, &o) == nil {
		var content []rawObject
		if json.Unmarshal(o["content"], &content) == nil && len(content) > 0 {
			return mcpContentText(content)
		}
		if t := errorText(o["error"]); t != "" {
			return t
		}
		for _, k := range []string{"output", "stderr", "message", "text"} {
			if t := o.text(k); t != "" {
				return t
			}
		}
	}
	return string(raw)
}

func mcpContentText(parts []rawObject) string {
	var ts []string
	for _, p := range parts {
		if t := p.text("text"); t != "" {
			ts = append(ts, t)
		}
	}
	return strings.Join(ts, "\n")
}

// errorText: an error as a string or an object with a message.
func errorText(raw json.RawMessage) string {
	if isNull(raw) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o rawObject
	if json.Unmarshal(raw, &o) == nil {
		return o.text("message")
	}
	return ""
}

func gapTime(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// recordEventGaps writes the classified failures of one stored event (id eventID, data its data) of an agent run.
func recordEventGaps(q *Request, r *gapRules, executionID string, projectID *string, eventID string, at time.Time, data rawObject, touched map[string]struct{}) (int, int, error) {
	fs := eventFailures(data)
	n := 0
	for _, f := range fs {
		class, line, ok := r.classify(f.gapFailure)
		if !ok {
			continue
		}
		id := eventID + "#" + strconv.Itoa(f.index)
		if gapFamilyOf(class) == "fleet-unconfirmed" {
			var pending struct{ Status, RequestKey, Instruction string }
			if json.Unmarshal([]byte(f.Text), &pending) == nil && pending.Status == "pending" && pending.RequestKey != "" {
				digest := sha256.Sum256([]byte(pending.RequestKey))
				id = "pending:" + executionID + ":" + hex.EncodeToString(digest[:10])
				line = pending.Instruction
			}
		}
		if err := q.db().AgentGapPut(q.ctx(), db.AgentGapPutParams{ID: id, ExecutionID: executionID, ProjectID: projectID,
			Source: "agent", At: gapTime(at), Class: class, Family: gapFamilyOf(class), Tool: gapToolName(f.gapFailure), Line: line, Rules: r.digest}); err != nil {
			return len(fs), n, err
		}
		if touched != nil && liveGapClass(class) {
			touched[class] = struct{}{}
		}
		n++
	}
	return len(fs), n, nil
}

func gapToolName(f gapFailure) string {
	if f.Connection != "" {
		return f.Connection + "/" + f.Tool
	}
	return f.Tool
}

// ingestGaps: the gaps of a host's event batch (host_events.go ingestIn), for an agent run. A broken rule table is
// logged once by the pass, never refuses a batch.
func ingestGaps(q *Request, execution db.Execution, prepared []preparedEvent) error {
	if execution.Kind != db.ExecutionKindAgentRun {
		return nil
	}
	r, err := loadGapRules()
	if err != nil {
		return nil
	}
	touched := map[string]struct{}{}
	for _, p := range prepared {
		v := p.value
		c := eventColumnsOf(v)
		if c.Delta {
			continue
		}
		at := time.Now()
		if c.At != nil {
			at = time.UnixMilli(int64(*c.At))
		}
		if _, _, err := recordEventGaps(q, r, execution.ID, execution.ProjectID, v.text("id"), at, v.object("data"), touched); err != nil {
			return err
		}
	}
	if execution.State != db.ExecutionStatePreparing && execution.State != db.ExecutionStateRunning {
		return nil
	}
	for _, class := range slices.Sorted(maps.Keys(touched)) {
		gaps, err := q.db().AgentGapRunRepetition(q.ctx(), db.AgentGapRunRepetitionParams{ExecutionID: execution.ID, Class: class})
		if err != nil {
			return err
		}
		if liveGapRepeated(len(gaps)) {
			label := r.Families[gapFamilyOf(class)].Title
			if err := raiseRunGap(q, execution, class, label+" · repeated in this run", gaps[0]); err != nil {
				return err
			}
		}
	}
	return nil
}

func liveGapClass(class string) bool {
	switch gapFamilyOf(class) {
	case "fleet-refused", "fleet-unconfirmed", "fleet-read", "fleet-delegation":
		return true
	}
	return false
}

func liveGapRepeated(count int) bool { return count >= 2 }

type fleetReadGapData struct {
	Class        string   `json:"class"`
	Tool         string   `json:"tool,omitempty"`
	ExecutionID  string   `json:"executionId"`
	ExecutionIDs []string `json:"executionIds"`
	TaskID       string   `json:"taskId,omitempty"`
	HostID       string   `json:"hostId,omitempty"`
	Harness      string   `json:"harness,omitempty"`
	AccountID    string   `json:"accountId,omitempty"`
	Detail       string   `json:"detail,omitempty"`
}

const unobservedEdit = "unobserved-edit"

func runGapCause(executionID, class string) string {
	return "gap:run:" + executionID + ":" + class
}

func runEditClassification(ctx context.Context, d *db.Queries, executionID string) (string, map[string]string, error) {
	artifactID, err := d.ArtRunBlockedDiagnostic(ctx, &executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "No source edits", map[string]string{"class": "no source edits"}, nil
	}
	if err != nil {
		return "", nil, err
	}
	link := "/results/" + url.PathEscape(artifactID)
	if strings.HasPrefix(browserOrigin, "https://") {
		link = strings.TrimRight(browserOrigin, "/") + link
	}
	return "Blocked, diagnostic kept", map[string]string{"class": "blocked, diagnostic kept", "url": link}, nil
}

// Runs under the same execution lock as worktree observation ingestion.
func refreshRunEditDiagnostic(ctx context.Context, d *db.Queries, executionID string) error {
	text, classification, err := runEditClassification(ctx, d, executionID)
	if err != nil {
		return err
	}
	return d.ProblemRunEditDiagnostic(ctx, db.ProblemRunEditDiagnosticParams{
		Cause: runGapCause(executionID, unobservedEdit), Text: text, Classification: jsonBytes(classification),
	})
}

func raiseRunGap(q *Request, e db.Execution, class, text, detail string) error {
	if gapFamilyOf(class) == "fleet-read" {
		cause := gapCause(class)
		if err := acquireTxLock(q, "problems:"+cause); err != nil {
			return err
		}
		tool := strings.TrimPrefix(class, "fleet-read:")
		if tool == class {
			tool = ""
		}
		execIDs := []string{e.ID}
		if open, err := q.db().ProblemOpenGet(q.ctx(), cause); err == nil {
			var prev struct {
				ExecutionIDs []string `json:"executionIds"`
			}
			_ = json.Unmarshal(open.Data, &prev)
			if slices.Contains(prev.ExecutionIDs, e.ID) {
				return nil
			}
			execIDs = append(prev.ExecutionIDs, e.ID)
			if len(execIDs) > 20 {
				execIDs = execIDs[len(execIDs)-20:]
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return problemRaise(q, gapSource, Problem{
			Cause: cause, Text: text, Rule: "agent-run-gap", RefreshData: true,
			Data: fleetReadGapData{
				Class: class, Tool: tool, ExecutionID: e.ID, ExecutionIDs: execIDs,
				TaskID: deref(e.TaskID), HostID: deref(e.HostID), Harness: deref(e.Harness),
				AccountID: deref(e.AccountID), Detail: detail,
			},
		})
	}
	cause := runGapCause(e.ID, class)
	exists, err := q.db().AgentGapRunProblemExists(q.ctx(), cause)
	if err != nil || exists {
		return err
	}
	data := map[string]string{"executionId": e.ID, "taskId": deref(e.TaskID), "class": class, "hostId": deref(e.HostID),
		"harness": deref(e.Harness), "accountId": deref(e.AccountID), "detail": detail}
	if class == unobservedEdit {
		var classification map[string]string
		text, classification, err = runEditClassification(q.ctx(), q.db(), e.ID)
		if err != nil {
			return err
		}
		maps.Copy(data, classification)
	}
	return problemRaise(q, gapSource, Problem{
		Cause: cause, ProjectID: deref(e.ProjectID), Text: text, Rule: "agent-run-gap", Data: data,
	})
}

// recordCallGap writes the gap of one failed gateway call (id its tool_run row): on the agent run that made it
// (parent), else on the call's own row.
func recordCallGap(q *Request, r *gapRules, id string, parent *string, projectID *string, at pgtype.Timestamptz, tool, connection, code string, version *int64, sqlState, detail string) (bool, error) {
	if !at.Valid {
		return false, nil
	}
	class, line, ok := r.classify(gapFailure{Source: "gateway", Tool: tool, Connection: connection, Text: code, FailureClasses: version, SQLState: sqlState})
	if !ok {
		return false, nil
	}
	owner := id
	if p := deref(parent); p != "" {
		exists, err := q.db().AgentGapRunExists(q.ctx(), p)
		if err != nil {
			return false, err
		}
		if exists {
			owner = p
		}
	}
	if line == "" {
		line = code
	}
	if connection == "github" && tool == "file_at" && code == "bad-request" && detail != "" {
		line += ": " + detail
	}
	err := q.db().AgentGapPut(q.ctx(), db.AgentGapPutParams{ID: id, ExecutionID: owner, ProjectID: projectID, Source: "gateway", At: at,
		Class: class, Family: gapFamilyOf(class), Tool: connection + "/" + tool, Line: line, Rules: r.digest})
	return err == nil, err
}

// dispatchCauseKind: the kind of a dispatch stall cause, its last segment ("host:owner-mac:forge" is forge).
func dispatchCauseKind(cause string) string {
	if i := strings.LastIndex(cause, ":"); i >= 0 {
		return cause[i+1:]
	}
	return cause
}

// recordDispatchGap writes the gap of a queued agent run that only a changed setting lets start (dispatch.go): one row
// per execution and cause kind, its line the skip reason (docs/designs/fleet-people-access.md#6-dispatch).
func recordDispatchGap(q *Request, r *gapRules, executionID string, projectID *string, at time.Time, kind, reason string) (bool, error) {
	class, _, ok := r.classify(gapFailure{Source: "dispatch", Tool: kind, Text: reason})
	if !ok {
		return false, nil
	}
	err := q.db().AgentGapPut(q.ctx(), db.AgentGapPutParams{ID: "dispatch:" + executionID + ":" + kind, ExecutionID: executionID, ProjectID: projectID,
		Source: "dispatch", At: gapTime(at), Class: class, Family: gapFamilyOf(class), Tool: kind, Line: cutRunes(reason, 500), Rules: r.digest})
	return err == nil, err
}

// dispatchGap: the gap of a dispatch pass's settings-only skip; a rules file that does not load records nothing.
func dispatchGap(q *Request, executionID string, projectID *string, cause, reason string) error {
	r, err := loadGapRules()
	if err != nil {
		return nil
	}
	_, err = recordDispatchGap(q, r, executionID, projectID, time.Now(), dispatchCauseKind(cause), reason)
	return err
}

// ingestCallGap: the gap of a gateway call spool ingest just recorded (connection_ingest.go connRecord).
func ingestCallGap(q *Request, id string, parent, projectID *string, startedAt *int64, l contract.CallLine) error {
	if isTrue(l.MeshyV2Read) {
		return nil
	}
	r, err := loadGapRules()
	if err != nil {
		return nil
	}
	var at pgtype.Timestamptz
	if startedAt != nil {
		at = gapTime(time.UnixMilli(*startedAt))
	} else {
		recorded, err := q.db().AgentGapLegacyCallTime(q.ctx(), id)
		if err != nil {
			return err
		}
		at = gapTime(recorded)
	}
	code := firstString(deref(l.ErrorCode), string(l.Outcome))
	_, err = recordCallGap(q, r, id, parent, projectID, at, l.Tool, l.Connection, code, l.CallFailureClasses, deref(l.SqlState), deref(l.Detail))
	return err
}

// ---- reclassification ----

const gapPage = 50

// reclassifyGaps classifies the failures of the last days again with the current rules: agent runs a page at a
// time (each page one transaction: its rows cleared, its failed events read and classified), then the failed gateway
// calls of the window. It records the pass so the agent-gaps pass does not repeat it. staleOnly reads only the runs that
// hold a gap of other rules; a rewritten run holds none, so a pass stopped by a restart goes on with the rest.
func reclassifyGaps(ctx context.Context, a *App, q *Request, days int, staleOnly bool) (contract.AgentGapsReclassifyReply, error) {
	r, err := loadGapRules()
	if err != nil {
		return contract.AgentGapsReclassifyReply{}, fail(400, "config/agent-gaps.json: "+err.Error())
	}
	out := contract.AgentGapsReclassifyReply{Rules: r.digest}
	since := gapTime(time.Now().Add(-time.Duration(days) * 24 * time.Hour))
	var staleRules *string
	if staleOnly {
		staleRules = &r.digest
	}
	after := ""
	for {
		var runs []db.AgentGapRunsRow
		if err := a.store.Read(ctx, q, func(q *Request) (err error) {
			runs, err = q.db().AgentGapRuns(q.ctx(), db.AgentGapRunsParams{Since: since, After: after, StaleRules: staleRules, Lim: gapPage})
			return err
		}); err != nil {
			return out, err
		}
		if len(runs) == 0 {
			break
		}
		// The events are read without locks (a scan of every event of 50 runs); each run's rows are then written in a
		// short transaction locked on that run only, so ingest of a live run waits at most for its own write.
		type stored struct {
			id   string
			at   time.Time
			data rawObject
		}
		byRun := make([][]stored, len(runs))
		if err := a.store.Read(ctx, q, func(q *Request) error {
			for i, x := range runs {
				evs, err := q.db().AgentGapFailedEvents(q.ctx(), x.ID)
				if err != nil {
					return err
				}
				for _, e := range evs {
					var payload rawObject
					json.Unmarshal(e.Payload, &payload)
					at := time.Now()
					if e.At != nil {
						at = *e.At
					}
					byRun[i] = append(byRun[i], stored{e.ID, at, payload.object("data")})
				}
			}
			return nil
		}); err != nil {
			return out, err
		}
		for i, x := range runs {
			if err := a.store.Write(ctx, q, []string{"execution:" + x.ID}, func(q *Request) error {
				if _, err := q.db().AgentGapsClear(q.ctx(), []string{x.ID}); err != nil {
					return err
				}
				for _, e := range byRun[i] {
					read, wrote, err := recordEventGaps(q, r, x.ID, x.ProjectID, e.id, e.at, e.data, nil)
					if err != nil {
						return err
					}
					out.Failures += int64(read)
					out.Gaps += int64(wrote)
				}
				return nil
			}); err != nil {
				return out, err
			}
		}
		out.Executions += int64(len(runs))
		after = runs[len(runs)-1].ID
	}
	err = a.store.Write(ctx, q, []string{gapLock}, func(q *Request) error {
		if err := q.db().AgentGapsRestoreOlderGatewayTimes(q.ctx(), since); err != nil {
			return err
		}
		if _, err := q.db().AgentGapsClearGateway(q.ctx(), since); err != nil {
			return err
		}
		calls, err := q.db().AgentGapFailedCalls(q.ctx(), since)
		if err != nil {
			return err
		}
		for _, c := range calls {
			wrote, err := recordCallGap(q, r, c.ID, c.ParentExecutionID, c.ProjectID, c.OccurredAt, c.Tool, c.Connection, firstString(c.ErrorCode, c.Outcome), &c.FailureClasses, c.SqlState, c.Detail)
			if err != nil {
				return err
			}
			out.Failures++
			if wrote {
				out.Gaps++
			}
		}
		dispatched, err := q.db().AgentGapDispatchRows(q.ctx(), since)
		if err != nil {
			return err
		}
		for _, x := range dispatched {
			// The skip happened once: its stored reason is classified again, not re-read from dispatch.
			wrote, err := recordDispatchGap(q, r, x.ExecutionID, x.ProjectID, x.At, x.Tool, x.Line)
			if err != nil {
				return err
			}
			out.Failures++
			if wrote {
				out.Gaps++
			}
		}
		return q.db().AgentGapPassPut(q.ctx(), db.AgentGapPassPutParams{Rules: r.digest, Days: int32(days)})
	})
	return out, err
}

// agentGapsCatchUp: the agent-gaps pass. When no classification with the current rules covered gapReclassDays (a
// first start, or changed classification rules), it classifies the recorded gaps of that window again; then it moves the findings
// (agent_gap_findings.go).
func agentGapsCatchUp(ctx context.Context, a *App) error {
	r, err := loadGapRules()
	if err != nil {
		return err
	}
	var done bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		done, err = q.db().AgentGapPassDone(q.ctx(), db.AgentGapPassDoneParams{Rules: r.digest, Days: gapReclassDays})
		return err
	}); err != nil {
		return err
	}
	if !done {
		if _, err := reclassifyGaps(ctx, a, nil, gapReclassDays, true); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	rollouts, err := gapRollouts(ctx, a, now)
	if err != nil {
		return err
	}
	return a.store.Write(ctx, nil, []string{gapLock}, func(q *Request) error {
		return agentGapFindingsPass(q, r, now, rollouts)
	})
}

func agentGapsReclassify(q *Request, r *contract.AgentGapsReclassifyRequest) (contract.AgentGapsReclassifyReply, error) {
	days := gapReclassDays
	if r.Days != nil {
		days = int(*r.Days)
	}
	if days < 1 || days > gapReclassMax {
		return contract.AgentGapsReclassifyReply{}, fail(400, fmt.Sprintf("days: 1 to %d", gapReclassMax))
	}
	return reclassifyGaps(q.ctx(), q.app, q, days, false)
}

// ---- the read ----

func agentGaps(q *Request, r *contract.AgentGapsRequest) (contract.AgentGapsReply, error) {
	rules, err := loadGapRules()
	if err != nil {
		return contract.AgentGapsReply{}, fail(400, "config/agent-gaps.json: "+err.Error())
	}
	days := int64(gapDefaultDays)
	if r.Days != nil {
		days = *r.Days
	}
	if days < 1 || days > gapMaxDays {
		return contract.AgentGapsReply{}, fail(400, fmt.Sprintf("days: 1 to %d", gapMaxDays))
	}
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	from := today.AddDate(0, 0, -int(days-1))
	prevFrom := from.AddDate(0, 0, -int(days))
	rows, err := q.db().AgentGapRows(q.ctx(), db.AgentGapRowsParams{Since: gapTime(prevFrom), Until: gapTime(now.Add(time.Minute))})
	if err != nil {
		return contract.AgentGapsReply{}, err
	}
	truncated := len(rows) > gapReadMax
	if truncated {
		rows = rows[:gapReadMax]
	}
	stored, err := q.db().AgentGapFindings(q.ctx())
	if err != nil {
		return contract.AgentGapsReply{}, err
	}
	findings := map[string]gapFinding{}
	for _, f := range stored {
		findings[f.Class] = gapFinding(f)
	}
	out := agentGapsReplyOf(rules, rows, r, findings, from, now, int(days))
	if truncated {
		out.Truncated = ptr(true)
	}
	return out, nil
}

type gapAgg struct {
	out        contract.AgentGapClass
	executions map[string]bool
	exampled   map[string]bool
	counts     [5]map[string]int64
	daily      map[string]int64
}

// agentGapsReplyOf groups rows (newest first, the window and the one before it) by class; findings (nil: none) join
// their classes, and a finding's class with no failure in the window still shows, with its zero days.
func agentGapsReplyOf(rules *gapRules, rows []db.AgentGapRowsRow, r *contract.AgentGapsRequest, findings map[string]gapFinding, from, now time.Time, days int) contract.AgentGapsReply {
	out := contract.AgentGapsReply{From: from.Format(time.RFC3339), To: now.Format(time.RFC3339), Days: int64(days), Rules: rules.digest, Classes: []contract.AgentGapClass{}}
	want := func(x db.AgentGapRowsRow) bool {
		if c := deref(r.Class); c != "" && x.Class != c && x.Family != c {
			return false
		}
		return (deref(r.HostId) == "" || deref(x.HostID) == deref(r.HostId)) && (deref(r.ProfileId) == "" || x.ProfileID == deref(r.ProfileId)) &&
			(deref(r.ProjectId) == "" || deref(x.ProjectID) == deref(r.ProjectId))
	}
	by := map[string]*gapAgg{}
	agg := func(class string) *gapAgg {
		g := by[class]
		if g == nil {
			family := gapFamilyOf(class)
			fam, ok := rules.Families[family]
			if !ok {
				fam = rules.Families["other"]
			}
			label := fam.Label
			if _, arg, ok := strings.Cut(class, ":"); ok {
				label = strings.ReplaceAll(label, "{arg}", arg)
			}
			src := "agent"
			if strings.HasPrefix(family, "gateway-") || family == "mcp-refused" || family == "database-error" {
				src = "gateway"
			}
			g = &gapAgg{out: contract.AgentGapClass{Class: class, Family: family, Label: firstString(label, class), Source: src, Title: fam.Title, Setting: fam.Setting, Examples: []contract.AgentGapExample{}},
				executions: map[string]bool{}, exampled: map[string]bool{}, daily: map[string]int64{}}
			for i := range g.counts {
				g.counts[i] = map[string]int64{}
			}
			by[class] = g
		}
		return g
	}
	// Establish repeats per code, tool and window before applying display
	// filters. A one-caller view can still show a fault confirmed by others.
	type rejection struct {
		class, code string
		previous    bool
	}
	callers := map[rejection]string{}
	repeated := map[rejection]bool{}
	for _, row := range rows {
		if row.Source != "gateway" || row.Family != "gateway-rejected" || row.Caller == "" {
			continue
		}
		key := rejection{row.Class, row.Line, row.At.Before(from)}
		if first := callers[key]; first == "" {
			callers[key] = row.Caller
		} else if first != row.Caller {
			repeated[key] = true
		}
	}
	digests := map[string]bool{}
	runs := map[string]bool{}
	for _, x := range rows {
		if !want(x) || x.Source == "gateway" && x.Family == "gateway-rejected" && !repeated[rejection{x.Class, x.Line, x.At.Before(from)}] {
			continue
		}
		g, fresh := by[x.Class], by[x.Class] == nil
		g = agg(x.Class)
		if fresh {
			g.out.Source = x.Source // rows come newest first
		}
		if x.At.Before(from) {
			g.out.PreviousCount++
			continue
		}
		digests[x.Rules] = true
		out.Total++
		if x.Source == "gateway" {
			out.Calls++
		} else {
			runs[x.ExecutionID] = true
		}
		if x.Class == "other" {
			out.Other++
		}
		g.out.Count++
		g.executions[x.ExecutionID] = true
		at := x.At.UTC().Format(time.RFC3339)
		if g.out.LastAt == "" {
			g.out.LastAt = at // rows come newest first
		}
		g.out.FirstAt = at
		g.daily[x.At.UTC().Format("2006-01-02")]++
		for i, k := range []string{deref(x.HostID), deref(x.Harness), x.ProfileID, x.Tool, deref(x.ProjectID)} {
			g.counts[i][gapKey(k)]++
		}
		if len(g.out.Examples) < gapExamples && !g.exampled[x.ExecutionID] {
			g.exampled[x.ExecutionID] = true
			g.out.Examples = append(g.out.Examples, contract.AgentGapExample{ExecutionId: x.ExecutionID, At: at, Source: x.Source, Tool: x.Tool, Line: x.Line,
				HostId: optStr(deref(x.HostID)), Harness: optStr(deref(x.Harness)), ProfileId: optStr(x.ProfileID), ProjectId: optStr(deref(x.ProjectID)),
				Path: gapPath(x)})
		}
	}
	classWanted := func(class string) bool {
		c := deref(r.Class)
		return c == "" || c == class || c == gapFamilyOf(class)
	}
	for class, f := range findings {
		// A fixed finding stays on its class while the class has failures in the window or its verdict falls in it.
		if f.State == "fixed" && (f.VerdictAt == nil || f.VerdictAt.Before(from)) {
			if g := by[class]; g == nil || g.out.Count == 0 {
				continue
			}
		}
		if classWanted(class) && deref(r.HostId) == "" && deref(r.ProfileId) == "" && deref(r.ProjectId) == "" {
			agg(class).out.Finding = ptr(findingOut(f))
		}
	}
	for _, g := range by {
		if g.out.Count == 0 && g.out.Finding == nil {
			continue
		}
		if f, ok := findings[g.out.Class]; ok && g.out.Finding == nil {
			g.out.Finding = ptr(findingOut(f))
		}
		g.out.Executions = int64(len(g.executions))
		fr := rules.Finding
		if days == fr.Days { // the threshold is defined over the finding window only
			g.out.AboveThreshold = ptr(g.out.Class != "other" && g.out.Count >= fr.MinCount && g.out.Executions >= fr.MinExecutions)
		}
		for d := 0; d < days; d++ {
			day := from.AddDate(0, 0, d).Format("2006-01-02")
			g.out.Daily = append(g.out.Daily, contract.AgentGapDay{Day: day, Count: g.daily[day]})
		}
		lists := []*[]contract.AgentGapCount{&g.out.Hosts, &g.out.Harnesses, &g.out.Profiles, &g.out.Tools, &g.out.Projects}
		for i, l := range lists {
			*l = topCounts(g.counts[i])
		}
		out.Classes = append(out.Classes, g.out)
	}
	sort.Slice(out.Classes, func(i, j int) bool {
		a, b := out.Classes[i], out.Classes[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Class < b.Class
	})
	out.Runs = int64(len(runs))
	fr := rules.Finding
	out.Threshold = contract.AgentGapThreshold{Days: int64(fr.Days), MinCount: fr.MinCount, MinExecutions: fr.MinExecutions, WatchDays: int64(fr.WatchDays), FixedRatio: fr.FixedRatio}
	for d := range digests {
		out.ClassifiedWith = append(out.ClassifiedWith, d)
	}
	sort.Strings(out.ClassifiedWith)
	return out
}

func topCounts(m map[string]int64) []contract.AgentGapCount {
	out := make([]contract.AgentGapCount, 0, len(m))
	for k, n := range m {
		out = append(out, contract.AgentGapCount{Key: k, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > gapBreakdownMax {
		out = out[:gapBreakdownMax]
	}
	return out
}

// gapPath: the app path that shows the run, as entity_card links an execution.
func gapPath(x db.AgentGapRowsRow) *string {
	switch {
	case x.SessionID != nil:
		return itemPath("conversations", *x.SessionID)
	case x.TaskID != nil:
		return itemPath("tasks", *x.TaskID)
	case x.ExperimentID != nil:
		return itemPath("lab", *x.ExperimentID)
	}
	return nil
}
