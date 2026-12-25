// Spans of what an agent run does (docs/designs/fleet-telemetry.md, "Inside a run"): names, states and times, never a
// tool's input or output. Kind check, so a failed grep raises no error-spike problem.
package main

import (
	"cmp"
	"context"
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

type runSpans struct {
	servers         map[string]string // name -> reported state
	start, waitFrom int64             // ms; waitFrom is set while the run waits: for its harness, or between turns
	reported        bool
	unnamed         bool // this harness's tool names are free text
	busy            [][2]int64
}

var toolIdentifier = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,80}$`)

// startRunSpans hangs the process under the run and returns its recorder: nil, which records nothing, for a command
// that carries no trace and for a script, which calls no model.
func startRunSpans(spec *workerSpec, start int64) *runSpans {
	trace, _, ok := obs.ParseTraceparent(spec.Traceparent)
	if !ok {
		return nil
	}
	value := "00-" + trace + "-" + runSpanID(spec.CommandId) + "-01 " + spec.Execution
	underRun(value)
	os.Setenv(runTraceEnv, value)
	spec.CmdEnv = append(spec.CmdEnv, runTraceEnv+"="+value)
	if spec.Harness == "" {
		return nil
	}
	r := &runSpans{servers: map[string]string{}, start: start, waitFrom: start}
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
	r.busy = append(r.busy, [2]int64{from, to})
	s := runSpan("tool", from, to)
	if !r.unnamed && toolIdentifier.MatchString(name) {
		s.Set("fleet.tool", name)
	}
	switch state {
	case "failed":
		s.Fail("internal")
	case "unfinished":
		s.Outcome = obs.Cancelled
	}
	s.EndReading()
}

// observe takes one normalized event and its projection, in order. toolNameFreeText, toolServer, toolMs and
// mcp_servers are what a harness's normalization puts on its events.
func (r *runSpans) observe(event, projection M, at int64) {
	kind, _ := event["type"].(string)
	if r == nil || kind == string(contract.FleetEventTypeProtocolWrite) {
		return
	}
	r.wait(at)
	r.unnamed = r.unnamed || event["toolNameFreeText"] == true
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
		r.tool(canonicalToolName(server, t.Name), t.State, from, *t.EndedAt)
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
	s := runSpan("tool_servers", r.start, at)
	for _, name := range slices.Sorted(maps.Keys(r.servers)) {
		s.Set("fleet.mcp."+name, r.servers[name])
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
			r.tool(canonicalToolName("", label(t.name, "tool")), "unfinished", int64(t.at), at)
		}
	}
	r.wait(at)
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
