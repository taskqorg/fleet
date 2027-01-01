// Local agents (docs/designs/fleet-connections.md#13-local-agents): a person's own Claude Code, Codex or Antigravity on
// one machine, served by the personal token <machine>-<harness> that names the connections of localAgentWanted.
// local_agent_connect mints it (or refreshes its connections) and answers the command to run on that machine;
// local_agents is the per-machine report: each local agent's connections with their last call, and its drift.
package main

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"fleet/contract"
)

func init() {
	op("local_agent_connect", localAgentConnect)
	op("local_agent_disconnect", localAgentDisconnect)
	op("local_agents", localAgents)
}

var localAgentHarnesses = []string{"claude", "codex", "antigravity"}

var localAgentName = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)-(claude|codex|antigravity)$`)

// localAgentToken: the token name of a machine's harness; the machine is a Fleet host id.
func localAgentToken(machine, harness string) string { return machine + "-" + harness }

// hubOnlyProviders: paid providers that a person's own agent calls through the hub alone, where the call names its project
// (owner, 2026-12-29). The gateway snapshot (readSnapshot) drops them from every personal token that is not a hub token.
var hubOnlyProviders = []string{"google-ai", "openai", "meshy", "tripo", "huggingface", "typesafe", "tavily"}

// localAgentWanted: every connection the person may use, as a personal token of theirs reaches it, but hubOnlyProviders.
func localAgentWanted(q *Request, name string) ([]string, error) {
	all, err := apiConnectionAll(q)
	if err != nil {
		return nil, err
	}
	director := directorOf(q)
	run := mintRun{DirectedBy: &director, Personal: &name}
	out := []string{}
	for _, c := range all {
		if c.Intake == "all" && !slices.Contains(hubOnlyProviders, c.Provider) && runConnectionAllowed(q, c, run) {
			out = append(out, c.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

func localAgentCheck(q *Request, machine, harness string) error {
	if !slices.Contains(localAgentHarnesses, harness) {
		return fail(400, "harness is claude, codex or antigravity")
	}
	hosts, err := hostRecords(q)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if h.ID == machine && h.State != "removed" {
			return nil
		}
	}
	return fail(404, "Unknown host "+machine+": a local agent runs on a Fleet host (it has fleet-executor)")
}

func localAgentLive(q *Request, name string) (*runToken, error) {
	toks, err := runTokensPersonal(q)
	if err != nil {
		return nil, err
	}
	for _, t := range toks {
		if deref(t.Personal) == name && !t.revoked() {
			return &t, nil
		}
	}
	return nil, nil
}

func localAgentCommand(harness, name string, token *string) string {
	cmd := "~/releases/current/fleet-executor local-agent " + harness + " " + name
	if token != nil {
		return "printf '%s\\n' '" + *token + "' | " + cmd
	}
	return cmd
}

func localAgentConnect(q *Request, r *contract.LocalAgentConnectRequest) (contract.LocalAgentConnectReply, error) {
	var no contract.LocalAgentConnectReply
	if err := localAgentCheck(q, r.Machine, r.Harness); err != nil {
		return no, err
	}
	name := localAgentToken(r.Machine, r.Harness)
	if !connName.MatchString(name) {
		return no, fail(400, "Machine name "+r.Machine+" makes no token name")
	}
	live, err := localAgentLive(q, name)
	if err != nil {
		return no, err
	}
	// One person's working connection is never replaced or re-scoped by another: its owner changes only by a disconnect.
	if live != nil && deref(live.DirectedBy) != directorOf(q) {
		return no, fail(409, name+" is "+deref(live.DirectedBy)+"'s connection: disconnect it first")
	}
	wanted, err := localAgentWanted(q, name)
	if err != nil {
		return no, err
	}
	if live != nil && r.Reissue != nil && *r.Reissue {
		if _, err := connectionsTokenRevoke(q, &contract.ConnectionsTokenRevokeRequest{Name: name}); err != nil {
			return no, err
		}
		live = nil
	}
	out := contract.LocalAgentConnectReply{Name: name, Machine: r.Machine, Harness: r.Harness}
	if live != nil {
		set, err := connectionsTokenSet(q, &contract.ConnectionsTokenSetRequest{Name: name, Connections: wanted})
		if err != nil {
			return no, err
		}
		out.Command = localAgentCommand(r.Harness, name, nil)
		for _, c := range set.Connections {
			out.Connections = append(out.Connections, rawText(c["name"]))
		}
		return out, nil
	}
	exec, director := "token:"+name, directorOf(q)
	g, err := mintGrantFor(q, mintRun{ExecutionID: &exec, DirectedBy: &director, Personal: &name}, wanted)
	if err != nil {
		return no, err
	}
	if g.Token == nil {
		return no, fail(409, "No connection you may use")
	}
	out.Command = localAgentCommand(r.Harness, name, g.Token)
	out.NewToken = new(true)
	for _, c := range g.Connections {
		out.Connections = append(out.Connections, c.Name)
	}
	return out, nil
}

func localAgentDisconnect(q *Request, r *contract.LocalAgentDisconnectRequest) (contract.LocalAgentDisconnectReply, error) {
	if err := localAgentCheck(q, r.Machine, r.Harness); err != nil {
		return contract.LocalAgentDisconnectReply{}, err
	}
	name := localAgentToken(r.Machine, r.Harness)
	if _, err := connectionsTokenRevoke(q, &contract.ConnectionsTokenRevokeRequest{Name: name}); err != nil {
		return contract.LocalAgentDisconnectReply{}, err
	}
	return contract.LocalAgentDisconnectReply{Name: name, Revoked: true}, nil
}

// localAgentNewest: the newest token of each local agent name (a Fleet host and a harness), a live one before a
// revoked one.
func localAgentNewest(q *Request) (map[string]runToken, error) {
	toks, err := runTokensPersonal(q)
	if err != nil {
		return nil, err
	}
	hosts, err := hostRecords(q)
	if err != nil {
		return nil, err
	}
	isHost := map[string]bool{}
	for _, h := range hosts {
		isHost[h.ID] = true
	}
	newest := map[string]runToken{}
	for _, t := range toks {
		name := deref(t.Personal)
		if m := localAgentName.FindStringSubmatch(name); m == nil || !isHost[m[1]] {
			continue
		}
		cur, seen := newest[name]
		if !seen || cur.revoked() && !t.revoked() || cur.revoked() == t.revoked() && createdMs(t) > createdMs(cur) {
			newest[name] = t
		}
	}
	return newest, nil
}

// localAgentMissing compares as the holder and discloses only names the viewer could see in their own wanted set.
func localAgentMissing(q *Request, t runToken, name string) ([]string, error) {
	holder := deref(t.DirectedBy)
	asHolder := *q
	foreign := holder != directorOf(q)
	if foreign {
		var err error
		asHolder.person, err = resolveAccessTx(q.ctx(), q.tx, holder)
		if err != nil {
			var denied *HTTPError
			if asHTTP(err, &denied) && denied.Code == 403 {
				return []string{}, nil
			}
			return nil, err
		}
	}
	wanted, err := localAgentWanted(&asHolder, name)
	if err != nil {
		return nil, err
	}
	missing := slices.DeleteFunc(wanted, func(w string) bool { return slices.Contains(t.Connections, w) })
	if foreign && len(missing) > 0 {
		visible, err := localAgentWanted(q, name)
		if err != nil {
			return nil, err
		}
		missing = slices.DeleteFunc(missing, func(w string) bool { return !slices.Contains(visible, w) })
	}
	return missing, nil
}

// localAgents reports each machine and harness's newest token with its call history and visible drift.
func localAgents(q *Request, _ *contract.LocalAgentsRequest) (contract.LocalAgentsReply, error) {
	out := contract.LocalAgentsReply{Agents: []contract.LocalAgent{}}
	newest, err := localAgentNewest(q)
	if err != nil {
		return out, err
	}
	names := make([]string, 0, len(newest))
	for n := range newest {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		t := newest[name]
		m := localAgentName.FindStringSubmatch(name)
		a := contract.LocalAgent{Name: name, Machine: m[1], Harness: m[2], Connections: []contract.LocalAgentConnection{}, Missing: []string{}}
		if c := createdMs(t); c > 0 {
			a.ConnectedAt = new(c)
		}
		last := int64(0)
		for _, c := range t.Connections {
			lc := contract.LocalAgentConnection{Name: c}
			if k, ok := t.Calls[c]; ok {
				if k.OkAt > 0 {
					lc.OkAt, lc.OkTool = new(k.OkAt), new(k.OkTool)
					last = max(last, k.OkAt)
				}
				if k.FailAt > 0 {
					lc.FailAt, lc.FailTool, lc.FailCode = new(k.FailAt), new(k.FailTool), new(k.FailCode)
				}
			}
			a.Connections = append(a.Connections, lc)
		}
		if last > 0 {
			a.LastOkAt = new(last)
		}
		switch {
		case t.revoked():
			a.State = contract.LocalAgentStateDisconnected
		default:
			if holder := deref(t.DirectedBy); holder != directorOf(q) {
				a.OtherHolder = &holder
			}
			missing, err := localAgentMissing(q, t, name)
			if err != nil {
				return out, err
			}
			a.Missing = missing
			switch {
			case len(a.Missing) > 0:
				a.State = contract.LocalAgentStateRefresh
			case last == 0:
				a.State = contract.LocalAgentStateUnused
			default:
				a.State = contract.LocalAgentStateConnected
			}
		}
		out.Agents = append(out.Agents, a)
	}
	return out, nil
}

func createdMs(t runToken) int64 {
	if c := rawMs(t.CreatedAt); c != nil {
		return c.UnixMilli()
	}
	return 0
}

// tokenCallNote keeps a personal token's last successful and last failed call per connection (connRecord).
func tokenCallNote(q *Request, id string, l contract.CallLine) error {
	if isTrue(l.MeshyV2Read) {
		return nil
	}
	if l.Phase != nil && *l.Phase == contract.CallPhaseStarted {
		return nil
	}
	if err := acquireTxLock(q, "token-calls:"+id); err != nil {
		return err
	}
	t, err := runTokenMaybe(q, id)
	if err != nil || t == nil {
		return err
	}
	if t.Calls == nil {
		t.Calls = map[string]tokenCalls{}
	}
	k := t.Calls[l.Connection]
	at := l.StartedAt
	if at == 0 {
		at = nowMs()
	}
	k.FailOpen = k.failOpen() // before this call moves OkAt past an older record's failure
	k.OpenFails = k.openFails()
	if l.Outcome == contract.CallOutcomeOk {
		f, open := k.OpenFails[l.Tool]
		closes := open && at >= f.At
		if closes {
			delete(k.OpenFails, l.Tool)
			if l.Tool == k.FailTool {
				k.FailOpen = false
			}
		}
		if at >= k.OkAt {
			k.OkAt, k.OkTool = at, l.Tool
		} else if !closes {
			return nil
		}
	} else {
		code := strings.TrimSpace(deref(l.ErrorCode))
		open := k.OkTool != l.Tool || k.OkAt < at // a success of this tool may have been recorded first
		if open && at >= k.OpenFails[l.Tool].At {
			k.OpenFails[l.Tool] = tokenFail{At: at, Code: code}
		}
		if at >= k.FailAt {
			k.FailAt, k.FailTool, k.FailCode, k.FailOpen = at, l.Tool, code, open
		}
	}
	t.Calls[l.Connection] = k
	return runTokenPut(q, *t)
}
