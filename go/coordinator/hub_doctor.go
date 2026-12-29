// hub_doctor and hub_repair (docs/contracts/external-agents.md#62-per-chat-failure-isolation-and-self-repair): the four
// layers of one chat, which is its Mcp-Session-Id. They read Fleet's records only: no provider call, no grant, no replay.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/mcpserve"
	"fleet/obs"
)

const (
	hubDoctorTool = "hub_doctor"
	hubRepairTool = "hub_repair"
	// hubDoctorCalls and hubDoctorWindow: the connection's newest Hub calls the report reads. An older failure is not listed.
	hubDoctorCalls  = 200
	hubDoctorWindow = 24 * time.Hour
)

func hubDoctorTools() []mcpserve.Tool {
	names := json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{` +
		`"chatTools":{"type":"array","items":{"type":"string"},"description":"Every tool name this chat has from this Fleet server. Omit only when the chat cannot list them."},` +
		`"failedTools":{"type":"array","items":{"type":"string"},"description":"Tool names that failed in this chat, from any Fleet connector."}}}`)
	return []mcpserve.Tool{
		{Name: hubDoctorTool, InputSchema: names, Description: "Diagnose this chat: handler version, assignment, configuration, tools the Hub offers against the tools this chat has, and failed calls, each with its cause, owner and next step. Call it from the chat that failed: another chat proves nothing about it. Free and read-only."},
		{Name: hubRepairTool, InputSchema: names, Description: "hub_doctor, and tell this chat to reload its Fleet tool list (notifications/tools/list_changed). Changes no grant and repeats no call. Confirm with hub_doctor from this same chat."},
	}
}

type hubFinding struct {
	Layer string `json:"layer"` // operations or realCall
	Tool  string `json:"tool"`
	Cause string `json:"cause"`
	Owner string `json:"owner"`
	Next  string `json:"next"`
}

// hubFailure: a tool of one chat whose newest call did not succeed.
type hubFailure struct {
	McpSessionID string `json:"mcpSessionId"`
	Connection   string `json:"connection"`
	Tool         string `json:"tool"`
	Outcome      string `json:"outcome"`
	ErrorCode    string `json:"errorCode,omitempty"`
	At           int64  `json:"at"`
	data         callData
}

// hubOpenFailures: rows newest first. Only a later success of the same tool in the same chat closes a failure.
func hubOpenFailures(rows []hubRun) (open []hubFailure, succeeded map[string]bool) {
	open, succeeded = []hubFailure{}, map[string]bool{}
	seen := map[[3]string]bool{}
	for _, row := range rows {
		session := deref(row.data.McpSessionID)
		key := [3]string{session, row.data.Connection, row.data.Tool}
		if seen[key] || row.data.Tool == hubDoctorTool || row.data.Tool == hubRepairTool {
			continue
		}
		seen[key] = true
		if row.data.Outcome == "ok" {
			succeeded[session+" "+firstString(row.data.HubTool, row.data.Tool)] = true
			continue
		}
		open = append(open, hubFailure{McpSessionID: session, Connection: row.data.Connection, Tool: firstString(row.data.HubTool, row.data.Tool),
			Outcome: string(row.data.Outcome), ErrorCode: deref(row.data.ErrorCode), At: row.at, data: row.data})
	}
	return open, succeeded
}

type hubRun struct {
	at   int64
	data callData
}

func hubRunOf(started *time.Time, raw []byte) hubRun {
	var r hubRun
	_ = json.Unmarshal(raw, &r.data)
	r.at = r.data.StartedAt
	if r.at == 0 && started != nil {
		r.at = started.UnixMilli()
	}
	return r
}

type hubLocalState struct {
	Name     string `json:"name"`
	Failing  []any  `json:"failing"` // connections whose newest recorded call failed
	LastOkAt int64  `json:"lastOkAt,omitempty"`
}

type hubDoctorReply struct {
	HandlerVersion string `json:"handlerVersion"`
	CheckedAt      string `json:"checkedAt"`
	Chat           struct {
		McpSessionID      string `json:"mcpSessionId"`
		AgentConnectionID string `json:"agentConnectionId"`
		ClientClaim       string `json:"clientClaim"`
	} `json:"chat"`
	Assignment struct {
		Projects []string `json:"projects"`
	} `json:"assignment"`
	Configuration string `json:"configuration"`
	Operations    struct {
		Offered int    `json:"offered"`
		Chat    string `json:"chat"` // current, differs or unknown
	} `json:"operations"`
	RealCall        string          `json:"realCall"`
	Findings        []hubFinding    `json:"findings"`
	OtherChats      []hubFailure    `json:"otherChatsOpenFailures"`
	LocalConnectors []hubLocalState `json:"localConnectors"`
	Repair          string          `json:"repair,omitempty"`
}

// hubChatTool: a client's name of a Hub tool (mcp__fleet__task_get) as the Hub names it.
func hubChatTool(name string) string {
	if i := strings.LastIndex(name, "__"); i >= 0 {
		return name[i+2:]
	}
	return name
}

func (a *App) dispatchHubDoctor(ctx context.Context, auth *hubAuthContext, sessionID, tool string, rawArgs json.RawMessage) (hubToolOutcome, error) {
	var in struct {
		ChatTools   []string `json:"chatTools"`
		FailedTools []string `json:"failedTools"`
	}
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return hubToolOutcome{}, fail(400, "Invalid arguments")
	}
	listed, err := a.agentHubToolsList(ctx, auth.person)
	if err != nil {
		return hubToolOutcome{}, err
	}
	offered := []string{}
	for _, t := range listed {
		offered = append(offered, t.Name)
	}
	out := hubDoctorReply{HandlerVersion: version, CheckedAt: time.Now().UTC().Format(time.RFC3339), Findings: []hubFinding{},
		OtherChats: []hubFailure{}, LocalConnectors: []hubLocalState{},
		Configuration: "This Hub connection is registered and not revoked. Fleet cannot read the client's own settings: unknown.",
		RealCall:      "This call succeeded: it proves only this chat's Hub route now, no other chat, connector or tool."}
	out.Chat.McpSessionID, out.Chat.AgentConnectionID, out.Chat.ClientClaim = sessionID, auth.connID, auth.clientClaim
	out.Assignment.Projects = []string{}
	var rows []db.AgentConnectionToolRunsRow
	err = a.store.Read(ctx, nil, func(q *Request) error {
		projects, err := agentHubAllowedProjects(q, auth.person)
		if err != nil {
			return err
		}
		for _, p := range projects {
			out.Assignment.Projects = append(out.Assignment.Projects, p.ID)
		}
		if rows, err = q.db().AgentConnectionToolRuns(q.ctx(), db.AgentConnectionToolRunsParams{ConnectionID: auth.connID, PersonEmail: auth.person.Email, Since: pgtype.Timestamptz{Time: time.Now().Add(-hubDoctorWindow), Valid: true}, RowLimit: hubDoctorCalls}); err != nil {
			return err
		}
		out.LocalConnectors, err = hubLocalStates(q, auth.person.Email)
		return err
	})
	if err != nil {
		return hubToolOutcome{}, err
	}
	runs := []hubRun{}
	for _, row := range rows {
		runs = append(runs, hubRunOf(row.StartedAt, row.Data))
	}
	open, succeeded := hubOpenFailures(runs)

	out.Operations.Offered, out.Operations.Chat = len(offered), "unknown"
	chat := []string{}
	for _, name := range in.ChatTools {
		chat = append(chat, hubChatTool(name))
	}
	if len(chat) > 0 {
		out.Operations.Chat = "current"
		for _, name := range offered {
			if !slices.Contains(chat, name) {
				out.Operations.Chat = "differs"
				out.Findings = append(out.Findings, hubFinding{Layer: "operations", Tool: name, Cause: "The Hub offers this tool and the chat does not have it: the chat's catalog is stale, or its client hides the tool.",
					Owner: "this chat's client", Next: "Call hub_repair, then hub_doctor again in this chat. If it is still missing, the client ignores list changes: reconnect this MCP server or start a new chat."})
			}
		}
		for _, name := range chat {
			if !slices.Contains(offered, name) {
				out.Operations.Chat = "differs"
				out.Findings = append(out.Findings, hubFinding{Layer: "operations", Tool: name, Cause: "The chat has this tool and the Hub does not offer it to you now: a grant, your role or the release changed, or it is not a tool of this server.",
					Owner: "the project owner for a grant; Fleet for a release", Next: "Read my_access. Ask for a missing grant with access_grant_ask or question_ask."})
			}
		}
	}
	for _, f := range open {
		if f.McpSessionID != sessionID {
			out.OtherChats = append(out.OtherChats, f)
			continue
		}
		advice := hubFailureAdvice(f.data)
		finding := hubFinding{Layer: "realCall", Tool: f.Tool, Cause: advice.cause + " (" + f.Connection + prefixed(", ", f.ErrorCode) + ")", Owner: advice.owner, Next: advice.next}
		out.Findings = append(out.Findings, finding)
	}
	// The Hub's own rate limit refuses before it reads the call, so no record names the tool: only the chat saw the answer.
	limited := fmt.Sprintf(` An answer "Rate limit exceeded" is none of these: it is the Hub's own limit of %d calls a minute, %d in a burst, for all chats of this connection, and that call did nothing.`, agentHubRatePerMin, agentHubRateBurst)
	// A name the chat reports may be a local connector's tool with the same name as a Hub tool, so a Hub success never
	// closes it.
	for _, name := range in.FailedTools {
		short := hubChatTool(name)
		if slices.ContainsFunc(open, func(f hubFailure) bool { return f.McpSessionID == sessionID && f.Tool == short }) {
			continue // said above
		}
		cause := "unknown: Fleet recorded no call of this tool from this chat."
		if succeeded[sessionID+" "+short] {
			cause = "unknown: Fleet's newest Hub call of a tool of this name in this chat succeeded, so it did not see this failure."
		}
		out.Findings = append(out.Findings, hubFinding{Layer: "realCall", Tool: name,
			Cause: cause + " The failed call did not reach the Hub (the client's transport), or went through a local connector, whose calls Fleet cannot tie to a chat, or it is older than the Hub success." + limited,
			Owner: "this chat's client, or the machine of the local connector",
			Next:  "After \"Rate limit exceeded\", wait 5 seconds and send fewer calls at once. Otherwise reconnect that server in this chat and repeat a read here; for a local connector also run local-agent doctor on its machine. Before repeating a write, read whether it took effect."})
	}
	if tool == hubRepairTool {
		a.hubForgetListed(sessionID)
		out.Repair = "Sent notifications/tools/list_changed with this reply if your client accepts an event stream. Not confirmed: call hub_doctor in this chat with its tools."
	}
	return hubToolOutcome{result: out}, nil
}

type hubAdvice struct{ cause, owner, next string }

// hubFailureAdvice: why a call that did not succeed failed, who acts and what to do, from its stored record only
// (hub_doctor and the external agents of System › Access).
func hubFailureAdvice(d callData) hubAdvice {
	if d.Outcome == contract.CallOutcomeUnknown {
		return hubAdvice{"The reply of this call was lost: its effect may have happened.", "Calling agent",
			"Read the affected record to see whether it took effect before repeating it. Fleet replays nothing."}
	}
	var reason obs.DecisionReason
	for _, decision := range []*storedCallDecision{d.HubDecision, d.GatewayDecision} {
		if decision != nil && reason == "" {
			reason = decision.Reason
		}
	}
	if advice, ok := hubReasonAdvice(reason); ok {
		return advice
	}
	class := d.ErrorClass
	if class == "" {
		class = contract.RecordedCallErrorClass(deref(d.ErrorCode), d.CallFailureClasses)
	}
	switch class {
	case contract.CallCaller:
		return hubAdvice{"The call was refused: its input or grant.", "Calling agent", "Correct the cause, then repeat a read in this chat."}
	case contract.CallKey:
		return hubAdvice{"The connection's key was refused or is missing.", "Key owner", "Renew the key in Access, then repeat a read in this chat."}
	case contract.CallService:
		return hubAdvice{"The service failed the call.", "Fleet", "Check Fleet problems, then repeat a read in this chat."}
	}
	if reason == "" { // a call without a project, and one from before the decision was kept, has only the status
		if advice, ok := hubReasonAdvice(obs.HTTPDecision(int(d.Status), nil).Reason); ok {
			return advice
		}
	}
	if d.Status == http.StatusNotFound { // one text for both cases: it tells nobody that a record exists
		return hubAdvice{"The record was not found, or you may not see it.", "Calling agent", "Check the id and your access, then repeat the call in this chat."}
	}
	return hubAdvice{"The call failed and Fleet recorded no reason.", "Not classified", "Read the error in the chat, then repeat a read there."}
}

func hubReasonAdvice(reason obs.DecisionReason) (advice hubAdvice, ok bool) {
	switch reason {
	case obs.ReasonPermission:
		return hubAdvice{"The call was refused: no permission for it.", "Project owner",
			"Ask for the missing grant with access_grant_ask or question_ask, then repeat a read in this chat."}, true
	case obs.ReasonParameters:
		return hubAdvice{"The call was refused: its input is invalid.", "Calling agent", "Correct the input, then repeat the call in this chat."}, true
	case obs.ReasonConflict:
		return hubAdvice{"The call was refused: the record's current state does not allow it.", "Calling agent", "Read the record, then repeat the call in this chat."}, true
	case obs.ReasonTimeout, obs.ReasonUnavailable:
		return hubAdvice{"The service did not answer.", "Fleet", "Check Fleet problems, then repeat a read in this chat."}, true
	}
	return hubAdvice{}, false
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

// hubLocalStates: the person's live local connectors with the connections whose newest recorded call failed. A token
// that was connected once proves nothing about a chat now.
func hubLocalStates(q *Request, email string) ([]hubLocalState, error) {
	tokens, err := runTokensPersonal(q)
	if err != nil {
		return nil, err
	}
	out := []hubLocalState{}
	for _, t := range tokens {
		name := deref(t.Personal)
		if t.revoked() || deref(t.DirectedBy) != email || !localAgentName.MatchString(name) {
			continue
		}
		s := hubLocalState{Name: name, Failing: []any{}}
		for _, c := range t.Connections {
			k := t.Calls[c]
			s.LastOkAt = max(s.LastOkAt, k.OkAt)
			open := k.openFails()
			for _, tool := range slices.Sorted(maps.Keys(open)) {
				s.Failing = append(s.Failing, struct {
					Connection string `json:"connection"`
					Tool       string `json:"tool"`
					Code       string `json:"code,omitempty"`
					At         int64  `json:"at"`
				}{c, tool, open[tool].Code, open[tool].At})
			}
		}
		out = append(out, s)
	}
	return out, nil
}
