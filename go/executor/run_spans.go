// Spans of what an agent run does (docs/designs/fleet-telemetry.md, "Inside a run"), derived in the run's worker from
// the normalized events: one per tool call, stretch of model time and wait, and one naming the tool servers. Only names,
// states and times; never a tool's input or output. They are kind check, so a failed grep raises no error-spike problem.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// runTraceEnv carries "<traceparent> <executionId>" of a run to the Fleet programs the run starts.
const runTraceEnv = "FLEET_RUN_TRACE"

// runSpanID is the id of a run's `execution` span, known to the worker before the executor writes that span.
func runSpanID(command string) string { return obs.StoreKey(command)[:16] }

// underRun hangs this process's spans under the run that value (a runTraceEnv value) names.
func underRun(value string) {
	tp, execution, _ := strings.Cut(value, " ")
	obs.Under(tp, execution)
}

type interval struct{ from, to int64 } // ms

type runSpans struct {
	harness          string
	servers          map[string]string // name -> reported state
	reported         bool
	start, turnEnded int64
	seen             bool // the harness said something: startup is over
	busy             []interval
}

// startRunSpans returns nil, which records nothing, for a run whose command carries no trace.
func startRunSpans(spec *workerSpec, start int64) *runSpans {
	trace, _, ok := obs.ParseTraceparent(spec.Traceparent)
	if !ok {
		return nil
	}
	value := "00-" + trace + "-" + runSpanID(spec.CommandId) + "-01 " + spec.Execution
	underRun(value)
	os.Setenv(runTraceEnv, value)
	spec.CmdEnv = append(spec.CmdEnv, runTraceEnv+"="+value)
	r := &runSpans{harness: spec.Harness, servers: map[string]string{}, start: start}
	for name := range spec.Servers {
		r.servers[name] = "not_reported"
	}
	return r
}

func emitRunSpan(name string, from, to int64, set func(*obs.Span)) {
	_, s := obs.StartAt(context.Background(), name, obs.KindCheck, time.UnixMilli(from))
	s.DurationNs = uint64(max(to-from, 0)) * uint64(time.Millisecond)
	if set != nil {
		set(s)
	}
	s.EndReading()
}

var toolIdentifier = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// tool records one call; state is the transcript block's.
func (r *runSpans) tool(name string, input any, server, state string, from, to int64) {
	in, _ := input.(M)
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok { // Claude
		server, name, _ = strings.Cut(rest, "__")
	} else if s, ok := str(in["ServerName"]); ok { // Antigravity
		server = s
		name, _ = str(in["ToolName"])
	} else {
		for s := range r.servers {
			if tool, ok := strings.CutPrefix(name, "mcp_"+s+"_"); ok {
				server, name = s, tool
			}
		}
	}
	kind := "other"
	_, configured := r.servers[server]
	switch {
	case strings.Contains(server, "browser"):
		kind = "browser"
	case server == "fleet" || server == "code" || strings.HasPrefix(server, "project-"):
		kind = "fleet"
	case server != "":
	case strings.Contains(strings.ToLower(name), "command"): // Codex: the input is the command text itself
		kind = "shell"
	default:
		for key := range in {
			switch k := strings.ToLower(key); {
			case k == "command" || k == "commandline":
				kind = "shell"
			case kind == "other" && (strings.Contains(k, "path") || strings.Contains(k, "file") || k == "pattern"):
				kind = "file"
			}
		}
		if _, changes := input.([]any); changes { // Codex file changes
			kind = "file"
		}
	}
	// An ACP tool's name is its free-text title, which can hold a command: only server tools are named there.
	named := toolIdentifier.MatchString(name) && (configured || server == "" && !isACP(r.harness))
	r.busy = append(r.busy, interval{from, to})
	emitRunSpan("tool."+kind, from, to, func(s *obs.Span) {
		if named {
			if configured {
				name = server + "/" + name
			}
			s.Set("fleet.tool", name)
		}
		switch state {
		case "failed":
			s.Fail("internal")
		case "unfinished":
			s.Outcome = obs.Cancelled
		}
	})
}

// observe takes one normalized event and its projection, in order.
func (r *runSpans) observe(event, projection M, at int64) {
	if r == nil {
		return
	}
	kind, _ := event["type"].(string)
	if kind == string(contract.FleetEventTypeProtocolWrite) {
		return
	}
	if !r.seen {
		r.seen = true
		r.wait(r.start, at)
	}
	if r.turnEnded != 0 {
		r.wait(r.turnEnded, at)
		r.turnEnded = 0
	}
	reports, _ := event["mcp_servers"].([]any) // Claude's init record; Codex's status notification
	for _, x := range reports {
		name, _ := str(jAt(x, "name"))
		state, _ := str(jAt(x, "status"))
		if _, ok := r.servers[name]; ok && toolIdentifier.MatchString(state) {
			r.servers[name] = state
		}
	}
	if len(reports) > 0 && !slices.ContainsFunc(slices.Collect(maps.Values(r.servers)), func(s string) bool {
		return s == "not_reported" || s == "starting" || s == "pending"
	}) {
		r.reportServers(at)
	}
	blocks, _ := projection["blocks"].([]any)
	for _, b := range blocks {
		t, ok := b.(contract.TranscriptTool)
		if !ok || t.StartedAt == nil || t.EndedAt == nil || t.Name == kind { // a block named as its event is a failure note, not a call
			continue
		}
		var input any
		_ = json.Unmarshal(t.Input, &input)
		from := *t.StartedAt
		if d, ok := num(jAt(event, "item", "durationMs")); ok && from == *t.EndedAt { // Codex reports a call once, at its end
			from -= int64(d)
		}
		server, _ := str(jAt(event, "item", "server"))
		r.tool(t.Name, input, server, t.State, from, *t.EndedAt)
	}
	if kind == "turn.completed" || kind == "turn.failed" || kind == "result" || event["event"] == "result" {
		r.turnEnded = at
	}
}

func (r *runSpans) wait(from, to int64) {
	if to > from {
		r.busy = append(r.busy, interval{from, to})
		emitRunSpan("wait", from, to, nil)
	}
}

// reportServers records, once, the run's tool servers by name and state.
func (r *runSpans) reportServers(at int64) {
	if r.reported || len(r.servers) == 0 {
		return
	}
	r.reported = true
	emitRunSpan("tool_servers", r.start, at, func(s *obs.Span) {
		var failed []string
		for _, name := range slices.Sorted(maps.Keys(r.servers)) {
			state := r.servers[name]
			s.Set("fleet.mcp."+name, state)
			if state != "connected" && state != "ready" && state != "not_reported" && state != "starting" && state != "pending" {
				failed = append(failed, name)
			}
		}
		if len(failed) > 0 {
			s.Set("fleet.mcp.failed", strings.Join(failed, ","))
		}
	})
}

// finish closes the run at its end: calls still open were cut off; time that no call or wait covers was the model's.
func (r *runSpans) finish(b Blocks, at int64) {
	if r == nil || r.harness == "" { // a script runs no model
		return
	}
	if open, ok := b.(*blocks); ok {
		for _, t := range open.tools {
			var input any
			_ = json.Unmarshal([]byte(enc(t.input)), &input)
			r.tool(label(t.name, "tool"), input, "", "unfinished", int64(t.at), at)
		}
	}
	if r.turnEnded != 0 {
		r.wait(r.turnEnded, at)
	} else if !r.seen {
		r.wait(r.start, at)
	}
	r.reportServers(at)
	slices.SortFunc(r.busy, func(a, b interval) int { return cmp.Compare(a.from, b.from) })
	mark := r.start
	for _, i := range append(r.busy, interval{at, at}) {
		if i.from > mark {
			emitRunSpan("model", mark, i.from, nil)
		}
		mark = max(mark, i.to)
	}
}
