package main

// Failure impact (docs/designs/fleet-analytics.md#failure-impact): analytics_impact reads the failed tool calls, the
// classified agent gaps and the no-host placement decisions of a window, joins them only by their recorded IDs so one
// attempt counts once, and groups the attempts by cause with the work they touched. It writes nothing.

import (
	"cmp"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func init() {
	op("analytics_impact", analyticsImpact)
}

const (
	impactReadMax  = 20000 // rows of one source (the queries read one more to tell a cut)
	impactWorkMax  = 20    // tasks a cause row lists
	impactItemsMax = 200   // attempts a cause row lists
	impactNoHost   = "dispatch:no-host"
)

var impactNotes = []string{
	"A refusal before a call, run or placement decision is recorded (routing, authentication, an unbound gateway spool line) is only in traces and the spool: it is not counted.",
	"An agent tool failure that no gap rule names, such as a shell command's exit status, is not a gap. Gaps follow the current config/agent-gaps.json for the last 30 days.",
	"Records without a project are visible only to a scope over all projects; projectId leaves them out.",
	"Waiting is measured only for launches with a no-host decision, from the first one to the run's recorded start.",
	"No field shows recovery: check the failed operation and the required result themselves.",
}

// impactName: a tool name as the gap rows usually hold it. Some harnesses put the whole command or a path in the tool
// name, and a class can carry it: that text is never returned.
var impactName = regexp.MustCompile(`^(MCP Tool )?[A-Za-z0-9_.:/-]{1,100}$`)

func impactSafeTool(tool string) string {
	if impactName.MatchString(tool) {
		return tool
	}
	return ""
}

func impactSafeClass(class string) string {
	if family, name, named := strings.Cut(class, ":"); named && !impactName.MatchString(name) {
		return family
	}
	return class
}

// impactAttempt: one attempt and the source records that name it.
type impactAttempt struct {
	id, cause, tool, executionID, taskID string
	outcome, runState, decision          string
	inRun                                bool // a run or conversation is recorded
	launch, call                         bool // a waiting run; a call with its tool_run record
	at                                   time.Time
	records                              contract.ImpactRecords
	waitFrom, waitTo                     *time.Time
	waitOpen                             bool
}

func (a *impactAttempt) link() string {
	switch {
	case a.taskID != "":
		return "task"
	case a.inRun:
		return "run"
	}
	return "unlinked"
}

type impactIn struct {
	from, to, asOf time.Time
	taskID, cause  string // filters; empty: all
	calls          []db.ImpactCallsRow
	callTotals     []db.ImpactCallTotalsRow
	gaps           []db.ImpactGapsRow
	noHost         []db.ImpactNoHostRow
	launchTotals   []db.ImpactLaunchTotalsRow
}

func analyticsImpact(q *Request, r *contract.AnalyticsImpactRequest) (contract.AnalyticsImpactReply, error) {
	var out contract.AnalyticsImpactReply
	in := impactIn{asOf: time.Now().UTC(), cause: deref(r.Cause)}
	var err error
	if in.from, err = parseAnalyticsBound(r.From); err != nil {
		return out, err
	}
	if in.to, err = parseAnalyticsBound(r.To); err != nil {
		return out, err
	}
	if !in.from.Before(in.to) {
		return out, fail(400, "from must be before to")
	}
	project := optStr(deref(r.ProjectId))
	if project != nil && !mayAccessProjectID(q.person, *project) {
		return out, fail(404, "Unknown project")
	}
	d, ctx := q.db(), q.ctx()
	if ref := deref(r.TaskId); ref != "" {
		if in.taskID, err = d.ImpactTask(ctx, ref); errors.Is(err, pgx.ErrNoRows) {
			return out, fail(404, "Unknown task")
		} else if err != nil {
			return out, err
		}
	}
	since, until := pgtype.Timestamptz{Time: in.from, Valid: true}, pgtype.Timestamptz{Time: in.to, Valid: true}
	if in.calls, err = d.ImpactCalls(ctx, db.ImpactCallsParams{Since: since, Until: until, ProjectID: project}); err != nil {
		return out, err
	}
	if in.callTotals, err = d.ImpactCallTotals(ctx, db.ImpactCallTotalsParams{Since: since, Until: until, ProjectID: project}); err != nil {
		return out, err
	}
	if in.gaps, err = d.ImpactGaps(ctx, db.ImpactGapsParams{Since: since, Until: until, ProjectID: project}); err != nil {
		return out, err
	}
	if in.noHost, err = d.ImpactNoHost(ctx, db.ImpactNoHostParams{Since: since, Until: until, ProjectID: project}); err != nil {
		return out, err
	}
	if in.launchTotals, err = d.ImpactLaunchTotals(ctx, db.ImpactLaunchTotalsParams{Since: since, Until: until, ProjectID: project}); err != nil {
		return out, err
	}
	newest, err := d.ImpactNewest(ctx, project)
	if err != nil {
		return out, err
	}
	sources := []contract.ImpactSource{
		impactSource("tool_run", &in.calls, newest.ToolRun),
		impactSource("agent_gap", &in.gaps, newest.AgentGap),
		impactSource("route_decision", &in.noHost, newest.RouteDecision),
	}
	// noHost rows are runs; the source counts their decisions.
	sources[2].Records = 0
	for _, x := range in.noHost {
		sources[2].Records += x.Decisions
	}
	out = impactReplyOf(in)
	out.Sources = sources
	for _, s := range sources {
		out.Complete = out.Complete && !s.Truncated
	}

	var ids []string
	for _, c := range out.Causes {
		for _, w := range c.Work {
			ids = append(ids, w.TaskId)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := d.ImpactTasks(ctx, ids)
	if err != nil {
		return out, err
	}
	tasks := map[string]db.ImpactTasksRow{}
	for _, t := range rows {
		tasks[t.ID] = t
	}
	for _, c := range out.Causes {
		for i := range c.Work {
			if t, ok := tasks[c.Work[i].TaskId]; ok {
				c.Work[i].Code, c.Work[i].State = deref(t.Code), t.State
			}
		}
	}
	return out, nil
}

// impactSource cuts a source's rows to the read limit and says what it holds; newest at the epoch means none.
func impactSource[T any](name string, rows *[]T, newest pgtype.Timestamptz) contract.ImpactSource {
	s := contract.ImpactSource{Source: name, Truncated: len(*rows) > impactReadMax}
	if s.Truncated {
		*rows = (*rows)[:impactReadMax]
	}
	s.Records = int64(len(*rows))
	if newest.Valid && newest.Time.Unix() > 0 {
		s.NewestAt = new(impactTime(newest.Time))
	}
	return s
}

func impactTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// impactAttempts joins the records into attempts by their IDs alone: a call by its execution ID (its gateway gap has
// the same), a launch by its run (dispatch gaps and no-host decisions), a tool block by its gap ID. System calls are
// left out, with their gaps; the second result counts them.
func impactAttempts(in impactIn) (map[string]*impactAttempt, int64) {
	all, system := map[string]*impactAttempt{}, map[string]bool{}
	for _, c := range in.calls {
		if c.SystemActor != nil {
			system[c.ID] = true
			continue
		}
		parent := deref(c.ParentExecutionID)
		a := &impactAttempt{id: c.ID, tool: c.Connection + "/" + c.Tool, executionID: parent, call: true,
			taskID:  firstString(deref(c.TaskID), deref(c.RunTaskID), deref(c.RunReviewTaskID)),
			inRun:   parent != "" || deref(c.SessionID) != "",
			outcome: "failed", runState: firstString(c.RunState, "none"), decision: "unrecorded",
			records: contract.ImpactRecords{ToolRun: 1}}
		if c.StartedAt != nil {
			a.at = *c.StartedAt
		}
		a.cause = "call:" + a.tool + ":" + firstString(c.ErrorCode, c.Outcome, "unknown")
		switch {
		case c.Outcome == string(contract.CallOutcomeUnknown):
			a.outcome = "unknown"
		case c.ErrorCode == "caller-cancelled":
			a.outcome = "cancelled"
		}
		var d struct{ Outcome, Reason string }
		if json.Unmarshal(c.Decision, &d) == nil && d.Outcome != "" {
			a.decision = d.Outcome + "/" + d.Reason
		}
		all[a.id] = a
	}
	launch := func(run string, task, state string, at time.Time) *impactAttempt {
		a := all["launch:"+run]
		if a == nil {
			a = &impactAttempt{id: run, executionID: run, taskID: task, inRun: true, launch: true, at: at,
				runState: firstString(state, "unknown"), decision: "unrecorded"}
			all["launch:"+run] = a
		}
		return a
	}
	for _, n := range in.noHost {
		a := launch(n.ExecutionID, firstString(deref(n.TaskID), deref(n.ReviewTaskID)), n.RunState, n.At.Time)
		a.cause, a.records.RouteDecision = impactNoHost, n.Decisions
		from := n.FirstAt.Time
		a.waitFrom = &from
		switch {
		case n.StartedAt != nil:
			a.outcome, a.waitTo = "started", n.StartedAt
		case n.RunState == string(contract.ExecutionStatePreparing):
			a.outcome, a.waitOpen = "waiting", true
		case n.EndedAt != nil:
			a.outcome, a.waitTo = "ended_without_start", n.EndedAt
		default:
			a.outcome, a.waitFrom = "unknown", nil
		}
	}
	for _, g := range in.gaps {
		task := firstString(deref(g.TaskID), deref(g.ReviewTaskID))
		if g.Source == "dispatch" {
			a := launch(g.ExecutionID, task, g.RunState, g.At)
			a.records.AgentGap++
			if a.cause == "" {
				a.cause = impactSafeClass(g.Class)
				switch {
				case g.StartedAt != nil:
					a.outcome = "started"
				case g.RunState == string(contract.ExecutionStatePreparing):
					a.outcome = "waiting"
				case g.EndedAt != nil:
					a.outcome = "ended_without_start"
				default:
					a.outcome = "unknown"
				}
			}
			continue
		}
		if system[g.ID] {
			continue
		}
		// A gateway call without a run is its own gap's execution: it names no run.
		run := g.ExecutionID
		if run == g.ID {
			run = ""
		}
		a := all[g.ID]
		if a == nil {
			a = &impactAttempt{id: g.ID, tool: impactSafeTool(g.Tool), executionID: run, taskID: task,
				inRun: run != "" || deref(g.SessionID) != "", outcome: "failed",
				runState: firstString(g.RunState, "unknown"), decision: "unrecorded", at: g.At}
			if run == "" {
				a.runState = "none"
			}
			all[g.ID] = a
		} else {
			a.taskID = firstString(a.taskID, task)
			a.executionID = firstString(a.executionID, run)
			a.inRun = a.inRun || run != ""
		}
		a.cause = impactSafeClass(g.Class)
		a.records.AgentGap++
	}
	return all, int64(len(system))
}

func impactReplyOf(in impactIn) contract.AnalyticsImpactReply {
	all, system := impactAttempts(in)
	out := contract.AnalyticsImpactReply{From: impactTime(in.from), To: impactTime(in.to), AsOf: impactTime(in.asOf),
		Complete: true, Causes: []contract.ImpactCause{}, Notes: slices.Clone(impactNotes),
		Totals: contract.ImpactTotals{SystemExcluded: system}}

	// The denominators: recorded calls by tool and launches with a placement decision, in the same selection.
	calls, launches := map[string]int64{}, int64(0)
	for _, c := range in.callTotals {
		if in.taskID == "" || c.TaskID == in.taskID {
			calls[c.Connection+"/"+c.Tool] += c.Calls
		}
	}
	for _, l := range in.launchTotals {
		if in.taskID == "" || l.TaskID == in.taskID {
			launches += l.Launches
		}
	}

	type key struct{ cause, tool string }
	groups := map[key][]*impactAttempt{}
	for _, a := range all {
		if in.taskID != "" && a.taskID != in.taskID || in.cause != "" && a.cause != in.cause {
			continue
		}
		k := key{a.cause, a.tool}
		groups[k] = append(groups[k], a)
	}
	tasks := map[string]bool{}
	for k, attempts := range groups {
		slices.SortFunc(attempts, func(a, b *impactAttempt) int { return cmp.Or(a.at.Compare(b.at), strings.Compare(a.id, b.id)) })
		c := contract.ImpactCause{Cause: k.cause, Tool: k.tool, Attempts: int64(len(attempts)), Work: []contract.ImpactWork{}}
		decisions, outcomes, states, work := map[string]int64{}, map[string]int64{}, map[string]int64{}, map[string]int64{}
		var waits [][2]time.Time
		var waiting contract.ImpactWait
		var waited time.Duration
		var recorded, launchCount int64
		for _, a := range attempts {
			c.Records.ToolRun += a.records.ToolRun
			c.Records.AgentGap += a.records.AgentGap
			c.Records.RouteDecision += a.records.RouteDecision
			switch a.link() {
			case "task":
				c.Link.Task++
				work[a.taskID]++
				tasks[a.taskID] = true
			case "run":
				c.Link.Run++
			default:
				c.Link.Unlinked++
			}
			decisions[a.decision]++
			outcomes[a.outcome]++
			states[a.runState]++
			if a.call {
				recorded++
			}
			if a.launch {
				launchCount++
			}
			if a.waitFrom != nil {
				to := in.asOf
				if a.waitTo != nil {
					to = *a.waitTo
				}
				if to.Before(*a.waitFrom) {
					to = *a.waitFrom
				}
				waits = append(waits, [2]time.Time{*a.waitFrom, to})
				waiting.Launches++
				waited += to.Sub(*a.waitFrom)
				if a.waitOpen {
					waiting.Open++
				}
			}
		}
		switch {
		case launchCount > 0 && launches >= launchCount:
			c.Share = &contract.ImpactShare{Attempts: launchCount, Of: launches, Population: "launches"}
		case recorded > 0 && calls[k.tool] >= recorded:
			c.Share = &contract.ImpactShare{Attempts: recorded, Of: calls[k.tool], Population: "calls"}
		case launchCount > 0:
			c.ShareUnknown = new("no placement decision of these launches is in the window")
		case recorded == 0:
			c.ShareUnknown = new("no call record to count against: a tool block of a run, or a call whose record is not kept")
		default:
			c.ShareUnknown = new("the recorded calls of this tool do not cover its failures")
		}
		if waiting.Launches > 0 {
			waiting.SumMs, waiting.CoveredMs = waited.Milliseconds(), impactCovered(waits).Milliseconds()
			c.Wait = &waiting
		}
		c.Decisions, c.Outcomes, c.RunStates = impactCounts(decisions), impactCounts(outcomes), impactCounts(states)
		for id, n := range work {
			c.Work = append(c.Work, contract.ImpactWork{TaskId: id, State: "unknown", Attempts: n})
		}
		slices.SortFunc(c.Work, func(a, b contract.ImpactWork) int {
			return cmp.Or(cmp.Compare(b.Attempts, a.Attempts), strings.Compare(a.TaskId, b.TaskId))
		})
		c.Tasks = int64(len(c.Work))
		if len(c.Work) > impactWorkMax {
			c.WorkOmitted = int64(len(c.Work) - impactWorkMax)
			c.Work = c.Work[:impactWorkMax]
		}
		if in.cause != "" || in.taskID != "" {
			for _, a := range attempts[:min(len(attempts), impactItemsMax)] {
				c.Items = append(c.Items, impactItem(a))
			}
			if len(attempts) > impactItemsMax {
				c.ItemsOmitted = new(int64(len(attempts) - impactItemsMax))
			}
		}
		t := &out.Totals
		t.Attempts += c.Attempts
		t.Records.ToolRun += c.Records.ToolRun
		t.Records.AgentGap += c.Records.AgentGap
		t.Records.RouteDecision += c.Records.RouteDecision
		t.Link.Task += c.Link.Task
		t.Link.Run += c.Link.Run
		t.Link.Unlinked += c.Link.Unlinked
		out.Causes = append(out.Causes, c)
	}
	out.Totals.Tasks = int64(len(tasks))
	out.Totals.MergedRecords = out.Totals.Records.ToolRun + out.Totals.Records.AgentGap + out.Totals.Records.RouteDecision - out.Totals.Attempts
	slices.SortFunc(out.Causes, func(a, b contract.ImpactCause) int {
		return cmp.Or(cmp.Compare(b.Attempts, a.Attempts), strings.Compare(a.Cause, b.Cause), strings.Compare(a.Tool, b.Tool))
	})
	return out
}

func impactItem(a *impactAttempt) contract.ImpactAttempt {
	x := contract.ImpactAttempt{Id: a.id, ExecutionId: optStr(a.executionID), TaskId: optStr(a.taskID), Link: a.link(),
		Outcome: a.outcome, At: impactTime(a.at), Sources: []string{}}
	if a.records.ToolRun > 0 {
		x.Sources = append(x.Sources, "tool_run")
	}
	if a.records.AgentGap > 0 {
		x.Sources = append(x.Sources, "agent_gap")
	}
	if a.records.RouteDecision > 0 {
		x.Sources = append(x.Sources, "route_decision")
	}
	if a.waitFrom != nil {
		x.WaitFrom = new(impactTime(*a.waitFrom))
	}
	if a.waitTo != nil {
		x.WaitTo = new(impactTime(*a.waitTo))
	}
	return x
}

// impactCovered: the length of the union of the intervals.
func impactCovered(waits [][2]time.Time) time.Duration {
	slices.SortFunc(waits, func(a, b [2]time.Time) int { return a[0].Compare(b[0]) })
	var total time.Duration
	var end time.Time
	for _, w := range waits {
		from := w[0]
		if from.Before(end) {
			from = end
		}
		if w[1].After(from) {
			total += w[1].Sub(from)
			end = w[1]
		}
	}
	return total
}

func impactCounts(m map[string]int64) []contract.ImpactCount {
	out := []contract.ImpactCount{}
	for k, n := range m {
		out = append(out, contract.ImpactCount{Key: k, Count: n})
	}
	slices.SortFunc(out, func(a, b contract.ImpactCount) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Key, b.Key))
	})
	return out
}
