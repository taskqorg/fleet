// The external agents of System › Access (docs/contracts/external-agents.md#63-system--access-visibility): each Hub
// connection and local connector with the state of each tool, read from Fleet's records only.
package main

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
)

// externalHistory: the earlier checks shown under a tool.
const externalHistory = 3

// externalAgents: the live connections of target (nil: every person) and, for full access, the local connectors.
func externalAgents(q *Request, target *string, connections []contract.AgentConnection) ([]contract.ExternalAgent, error) {
	rows, err := q.db().AgentHubCalls(q.ctx(), db.AgentHubCallsParams{PersonEmail: target,
		Since: pgtype.Timestamptz{Time: time.Now().Add(-hubDoctorWindow), Valid: true}})
	if err != nil {
		return nil, err
	}
	runs := map[string][]hubRun{}
	for _, row := range rows {
		run := hubRunOf(row.StartedAt, row.Data)
		runs[deref(run.data.AgentConnectionID)] = append(runs[deref(run.data.AgentConnectionID)], run)
	}
	conns, err := apiConnectionAll(q)
	if err != nil {
		return nil, err
	}
	offered := map[string][]externalOffer{} // by person
	out := []contract.ExternalAgent{}
	for _, c := range connections {
		if c.RevokedAt != nil {
			continue
		}
		client := externalClientName(c.ClientClaim)
		if _, read := offered[c.PersonEmail]; !read {
			if offered[c.PersonEmail], err = externalHubOffers(q, c.PersonEmail); err != nil {
				return nil, err
			}
		}
		a := contract.ExternalAgent{Id: c.Id, Route: contract.ExternalRouteHub, Client: client,
			Person: personOf(q, c.PersonEmail).Name, Tools: externalTools(runs[c.Id], offered[c.PersonEmail])}
		// The Hub learns no machine: its name is a label the person typed, else what a session stated last. The default label
		// is the client's registered name.
		registered, err := q.db().OAuthClientGet(q.ctx(), c.ClientId)
		if err != nil {
			return nil, err
		}
		if c.Label != registered.ClientName && c.Label != client {
			a.Machine = new(c.Label)
		} else if err := unscopedNoVal(q, func() error {
			stated, err := q.db().HistorySessionStated(q.ctx(), db.HistorySessionStatedParams{Targets: []string{sessionTitleTarget(c.Id)}, Field: "machine"})
			if len(stated) > 0 {
				a.Machine = new(stated[0].Stated + " (stated by the agent)")
			}
			return err
		}); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if !fullAccess(q.person) {
		return out, nil
	}
	newest, err := localAgentNewest(q)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(newest)) {
		t, m := newest[name], localAgentName.FindStringSubmatch(name)
		if t.revoked() || target != nil && deref(t.DirectedBy) != *target {
			continue
		}
		out = append(out, contract.ExternalAgent{Id: name, Route: contract.ExternalRouteLocal,
			Client: externalClientName(m[2]), Machine: new(m[1]), Person: personOf(q, deref(t.DirectedBy)).Name,
			Tools: externalLocalTools(t, externalLocalOffers(t, conns))})
	}
	return out, nil
}

func externalClientName(claim string) string {
	lower := strings.ToLower(claim)
	switch {
	case strings.HasPrefix(lower, "codex"):
		return "Codex"
	case strings.HasPrefix(lower, "claude-code"), strings.HasPrefix(lower, "claude code"), lower == "claude":
		return "Claude Code"
	case strings.HasPrefix(lower, "antigravity"):
		return "Antigravity"
	}
	return claim
}

// externalOffer: a tool a connection may use, called or not. connection is empty for a tool of the Hub's own catalog,
// whose calls are recorded under agent-hub or the connection they reached.
type externalOffer struct{ connection, tool string }

// externalHubOffers: what the Hub offers the person now: its tools/list and the provider tools behind connection_call.
func externalHubOffers(q *Request, email string) ([]externalOffer, error) {
	// resolved as the Hub authenticates them: with the group and initial-membership projects the people list does not hold
	p, err := resolveAccessTx(q.ctx(), q.tx, email)
	var refused *HTTPError
	if errors.As(err, &refused) {
		return nil, nil // an ended service grant or a removed person is offered nothing
	}
	if err != nil {
		return nil, err
	}
	projects, err := agentHubAllowedProjects(q, p)
	if err != nil {
		return nil, err
	}
	out := []externalOffer{}
	for _, t := range hubToolCatalog(projects, p) {
		if t.Name != hubDoctorTool && t.Name != hubRepairTool {
			out = append(out, externalOffer{tool: t.Name})
		}
	}
	for _, project := range projects {
		for _, c := range project.Connections {
			for _, tool := range c.Tools {
				out = append(out, externalOffer{c.Name, tool})
			}
		}
	}
	return out, nil
}

// externalLocalOffers: the gateway tools of the token's connections.
func externalLocalOffers(t runToken, conns []apiConnection) []externalOffer {
	out := []externalOffer{}
	for _, c := range conns {
		if !slices.Contains(t.Connections, c.Name) {
			continue
		}
		for _, name := range c.Tools {
			if tool, ok := gatewayProviders[c.Provider].Tools[name]; ok && tool.CoordinatorRequires == nil {
				out = append(out, externalOffer{c.Name, name})
			}
		}
	}
	return out
}

// externalUnverified adds one entry for every offered tool with no recorded call: its state is unknown, never healthy.
func externalUnverified(out []contract.ExternalTool, offers []externalOffer, seen func(externalOffer) bool) []contract.ExternalTool {
	added := map[externalOffer]bool{}
	for _, o := range offers {
		if added[o] || seen(o) {
			continue
		}
		added[o] = true
		out = append(out, contract.ExternalTool{Connection: cmp.Or(o.connection, "agent-hub"), Tool: o.tool,
			State: contract.ExternalToolStateUnverified, History: []contract.ExternalCheck{}})
	}
	return out
}

// externalTools: rows newest first. One entry for every chat whose newest call of a tool did not succeed
// (hubOpenFailures: a success in another chat closes nothing), and one for a tool with no open failure.
func externalTools(rows []hubRun, offers []externalOffer) []contract.ExternalTool {
	open, _ := hubOpenFailures(rows)
	type key struct{ connection, tool string }
	calls, keys := map[key][]hubRun{}, []key{}
	since := map[string]int64{}
	for _, r := range rows {
		if r.data.Tool == hubDoctorTool || r.data.Tool == hubRepairTool {
			continue
		}
		k := key{r.data.Connection, r.data.Tool}
		if calls[k] == nil {
			keys = append(keys, k)
		}
		calls[k] = append(calls[k], r)
		if session := deref(r.data.McpSessionID); since[session] == 0 || r.at < since[session] {
			since[session] = r.at
		}
	}
	out := []contract.ExternalTool{}
	entry := func(k key, shown hubRun, state contract.ExternalToolState) contract.ExternalTool {
		session := deref(shown.data.McpSessionID)
		e := contract.ExternalTool{Connection: k.connection, Tool: k.tool, State: state, At: shown.at, History: []contract.ExternalCheck{}}
		if session != "" {
			e.ChatId, e.ChatSince = new(session), new(since[session])
		}
		for _, r := range calls[k] {
			if r.at >= shown.at && deref(r.data.McpSessionID) == session {
				continue
			}
			if len(e.History) == externalHistory {
				break
			}
			e.History = append(e.History, contract.ExternalCheck{At: r.at, Ok: r.data.Outcome == contract.CallOutcomeOk, SameChat: deref(r.data.McpSessionID) == session})
		}
		return e
	}
	for _, k := range keys {
		failing := false
		for _, f := range open {
			if f.Connection != k.connection || f.data.Tool != k.tool {
				continue
			}
			failing = true
			state := contract.ExternalToolStateFailed
			if f.data.Outcome == contract.CallOutcomeUnknown {
				state = contract.ExternalToolStateUnknown
			}
			e := entry(k, hubRun{at: f.At, data: f.data}, state)
			advice := hubFailureAdvice(f.data)
			e.Cause, e.Owner, e.Recovery = new(advice.cause), new(advice.owner), new(advice.next)
			out = append(out, e)
		}
		if failing {
			continue
		}
		newest := calls[k][0]
		state := contract.ExternalToolStateConfirmed
		if slices.ContainsFunc(calls[k][1:], func(r hubRun) bool {
			return r.data.Outcome != contract.CallOutcomeOk && deref(r.data.McpSessionID) == deref(newest.data.McpSessionID)
		}) {
			state = contract.ExternalToolStateRecovered
		}
		out = append(out, entry(k, newest, state))
	}
	out = externalUnverified(out, offers, func(o externalOffer) bool {
		return slices.ContainsFunc(rows, func(r hubRun) bool {
			if o.connection == "" {
				return r.data.Tool == o.tool || r.data.HubTool == o.tool
			}
			return r.data.Connection == o.connection && r.data.Tool == o.tool
		})
	})
	return externalSorted(out)
}

// externalLocalTools: a local connector's token keeps the last success of each connection, every unresolved failure by
// tool (openFails) and no chat.
func externalLocalTools(t runToken, offers []externalOffer) []contract.ExternalTool {
	out := []contract.ExternalTool{}
	for _, c := range t.Connections {
		k := t.Calls[c]
		open := k.openFails()
		for _, tool := range slices.Sorted(maps.Keys(open)) {
			data := callData{Outcome: contract.CallOutcomeError, ErrorCode: new(open[tool].Code), CallFailureClasses: new(int64(contract.CallFailureClassesVersion))}
			advice := hubFailureAdvice(data)
			e := contract.ExternalTool{Connection: c, Tool: tool, State: contract.ExternalToolStateFailed, At: open[tool].At, History: []contract.ExternalCheck{},
				Cause: new(advice.cause), Owner: new(advice.owner), Recovery: new("Run local-agent doctor on the machine, then repeat a read there.")}
			if k.OkAt > 0 && k.OkTool == tool {
				e.History = append(e.History, contract.ExternalCheck{At: k.OkAt, Ok: true})
			}
			out = append(out, e)
		}
		if _, failed := open[k.OkTool]; k.OkAt > 0 && !failed {
			out = append(out, contract.ExternalTool{Connection: c, Tool: k.OkTool, State: contract.ExternalToolStateConfirmed, At: k.OkAt, History: []contract.ExternalCheck{}})
		}
	}
	recorded := slices.Clone(out)
	out = externalUnverified(out, offers, func(o externalOffer) bool {
		return slices.ContainsFunc(recorded, func(e contract.ExternalTool) bool { return e.Connection == o.connection && e.Tool == o.tool })
	})
	return externalSorted(out)
}

// externalSorted: what failed first, then what recovered, the newest first.
func externalSorted(tools []contract.ExternalTool) []contract.ExternalTool {
	rank := func(s contract.ExternalToolState) int {
		switch s {
		case contract.ExternalToolStateFailed, contract.ExternalToolStateUnknown:
			return 0
		case contract.ExternalToolStateRecovered:
			return 1
		case contract.ExternalToolStateUnverified:
			return 3
		}
		return 2
	}
	slices.SortStableFunc(tools, func(a, b contract.ExternalTool) int {
		return cmp.Or(cmp.Compare(rank(a.State), rank(b.State)), cmp.Compare(b.At, a.At),
			cmp.Compare(a.Connection, b.Connection), cmp.Compare(a.Tool, b.Tool))
	})
	return tools
}
