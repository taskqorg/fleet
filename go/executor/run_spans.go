// Spans of what an agent run does (docs/designs/fleet-telemetry.md, "Inside a run"): names, states and times, never a
// tool's input or output. Kind check, so a failed grep raises no error-spike problem.
package main

import (
	"cmp"
	"context"
	"maps"
	"os"
	"path/filepath"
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

// runTrace is the runTraceEnv value of a run, "" when its command carries no trace.
func runTrace(spec *workerSpec) string {
	trace, _, ok := obs.ParseTraceparent(spec.Traceparent)
	if !ok {
		return ""
	}
	return "00-" + trace + "-" + runSpanID(spec.CommandId) + "-01 " + spec.Execution
}

// underRun hangs this process's spans under the run that value (a runTraceEnv value) names.
func underRun(value string) {
	tp, execution, _ := strings.Cut(value, " ")
	obs.Under(tp, execution)
}

type runSpans struct {
	servers         map[string]string // name -> reported state
	start, waitFrom int64             // ms; waitFrom is set between turns
	ready           int64             // ms; the harness's session was set up: until then the run waited
	dir, receipts   string            // the MCP sidecars' receipts, a folder in dir
	reported        bool
	unnamed         bool // this harness's own tool names are free text
	// Claude Code gives no start of a single call, and gives a batch's results in the order of its calls or runs some of
	// them one after another: such a call's time may hold the time of the calls before it.
	batched bool
	busy    [][2]int64
}

var toolIdentifier = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,80}$`)

// startRunSpans hangs the process under the run and returns its recorder: nil, which records nothing, for a command
// that carries no trace and for a script, which calls no model.
func startRunSpans(spec *workerSpec, start int64) *runSpans {
	value := runTrace(spec)
	if value == "" {
		return nil
	}
	if joinSpool(spec.DataDir) { // the worker starts with an empty environment: without this its spans are dropped
		obs.SetSink(func(s *obs.Span) {
			if s.Name != "exec.ps" { // the worker samples its processes many times a second
				appendSpan(s)
			}
		})
	}
	underRun(value)
	os.Setenv(runTraceEnv, value)
	spec.CmdEnv = append(spec.CmdEnv, runTraceEnv+"="+value)
	if spec.Harness == "" {
		return nil
	}
	r := &runSpans{servers: map[string]string{}, start: start, dir: spec.Dir, receipts: spec.Execution + ".mcp", batched: spec.Harness == "claude"}
	for name := range spec.Servers {
		r.servers[name] = "not_reported"
	}
	return r
}

func runSpan(name string, from, to int64) *obs.Span {
	_, s := obs.StartAt(context.Background(), name, obs.KindCheck, time.UnixMilli(from))
	s.DurationNs = uint64(max(to-from, 0)) * uint64(time.Millisecond)
	return s
}

// tool records one call; state is the transcript block's.
func (r *runSpans) tool(name, state string, from, to int64) {
	r.reportServers(from) // the servers have reported by the first call
	// A call that was open when this one was issued and has already ended: this one did not end before it.
	ofBatch := r.batched && slices.ContainsFunc(r.busy, func(i [2]int64) bool { return i[0] <= from && from < i[1] && i[1] <= to })
	r.busy = append(r.busy, [2]int64{from, to})
	s := runSpan("tool", from, to)
	if toolIdentifier.MatchString(name) {
		s.Set("fleet.tool", name)
	}
	if ofBatch {
		s.Set("fleet.tool_time", "batch")
	}
	switch state {
	case "failed":
		s.Fail("internal")
	case "unfinished":
		s.Outcome = obs.Cancelled
	}
	s.EndReading()
}

// observe takes one normalized event and its projection, in order. sessionSetup, toolName, toolServer, toolMs and
// mcp_servers are what a harness's normalization puts on its events.
func (r *runSpans) observe(event, projection M, at int64) {
	kind, _ := event["type"].(string)
	if r == nil || kind == string(contract.FleetEventTypeProtocolWrite) {
		return
	}
	if r.ready == 0 || event["sessionSetup"] == true && len(r.busy) == 0 {
		r.ready = at
	}
	r.wait(at)
	put, renamed := event["toolName"] // recorded in place of the block's own name
	r.unnamed = r.unnamed || renamed
	reports, _ := event["mcp_servers"].([]any)
	for _, x := range reports {
		name, _ := str(jAt(x, "name"))
		if state, _ := str(jAt(x, "status")); r.servers[name] != "" && toolIdentifier.MatchString(state) {
			r.servers[name] = state
		}
	}
	blocks, _ := projection["blocks"].([]any)
	for _, b := range blocks {
		t, ok := b.(contract.TranscriptTool)
		if !ok || t.StartedAt == nil || t.EndedAt == nil || t.Name == kind { // a block named as its event is a failure note, not a call
			continue
		}
		from := *t.StartedAt
		if d, ok := num(event["toolMs"]); ok && from == *t.EndedAt {
			from -= int64(d)
		}
		server, _ := str(event["toolServer"])
		name := t.Name
		if renamed {
			name, _ = put.(string)
		}
		r.tool(canonicalToolName(server, name), t.State, from, *t.EndedAt)
	}
	if kind == "turn.completed" || kind == "turn.failed" || kind == "result" || event["event"] == "result" {
		r.waitFrom = at
	}
}

// wait ends the wait that is open, if one is.
func (r *runSpans) wait(at int64) {
	if r.waitFrom != 0 && at > r.waitFrom {
		r.busy = append(r.busy, [2]int64{r.waitFrom, at})
		runSpan("wait", r.waitFrom, at).EndReading()
	}
	r.waitFrom = 0
}

// reportServers records, once, the run's tool servers by name and state.
func (r *runSpans) reportServers(at int64) {
	if r.reported || len(r.servers) == 0 {
		return
	}
	r.reported = true
	entries, _ := os.ReadDir(filepath.Join(r.dir, r.receipts))
	s := runSpan("tool_servers", r.start, at)
	for _, name := range slices.Sorted(maps.Keys(r.servers)) {
		state := r.servers[name]
		for _, e := range entries { // a harness that reports nothing: did the server list its tools to it
			if (state == "not_reported" || state == "not_listed") && strings.HasPrefix(e.Name(), "mcp-lifecycle-"+sha([]byte(name))+"-") {
				if listed := readMCPListing(r.dir, r.receipts, e); listed != nil {
					state = map[bool]string{true: "listed", false: "not_listed"}[*listed]
				}
			}
		}
		s.Set("fleet.mcp."+name, state)
	}
	s.EndReading()
}

// finish closes the run: calls still open were cut off; time that no call or wait covers was the model's.
func (r *runSpans) finish(b Blocks, at int64) {
	if r == nil {
		return
	}
	if open, ok := b.(*blocks); ok {
		for _, t := range open.tools {
			name := ""
			if !r.unnamed {
				name = canonicalToolName("", label(t.name, "tool"))
			}
			r.tool(name, "unfinished", int64(t.at), at)
		}
	}
	r.wait(at)
	r.waitFrom = r.start
	r.wait(cmp.Or(r.ready, at))
	r.reportServers(at)
	slices.SortFunc(r.busy, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	mark := r.start
	for _, i := range append(r.busy, [2]int64{at, at}) {
		if i[0] > mark {
			runSpan("model", mark, i[0]).EndReading()
		}
		mark = max(mark, i[1])
	}
}
