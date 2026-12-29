// Runners screen (docs/design-system/pages/runners.md): what executes work per host, with its time and resources, and
// spend today and this month per host and execution kind. CI jobs come from the GitHub source (separate query).
package main

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// runnerRow: one execution as the Runners screen reads it (queries/runners.sql), or a group of tool calls.
type runnerRow struct {
	taskCode, sessionCode                                                                 *string
	id, kind, state                                                                       string
	hostID, harness, projectID, taskID, title, sessionTitle, sessionID, parentID, problem *string
	model                                                                                 *string
	started, ended, seen, wallMs, cpuMs, peakMemoryBytes, tokens                          *float64
	attempt                                                                               *int64 // the run's place among its task's executions (work facts)
	calls, failedCalls                                                                    *int64
	cost                                                                                  []contract.CostFigure
}

// runnerMs: a time as Unix milliseconds, rounded as PostgreSQL rounds (extract(epoch)*1000)::bigint.
func runnerMs(t *time.Time) *float64 {
	if t == nil {
		return nil
	}
	v := math.Round(float64(t.UnixMicro()) / 1000)
	return &v
}

func runnerF(v *int64) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

// runnerTokens preserves the Runners row's sum of all four normalized token components.
// The hourly series reports input + output with cache reads and writes alongside it.
func runnerTokens(in, out, read, write *int64) *float64 {
	if in == nil && out == nil && read == nil && write == nil {
		return nil
	}
	var t float64
	for _, v := range []*int64{in, out, read, write} {
		if v != nil {
			t += float64(*v)
		}
	}
	return &t
}

// callGroupCost: the cost figures of a run or a call group from its sums per currency and basis (runners.sql costs): one
// figure per currency and basis, and the unpriced calls as one unavailable figure.
func callGroupCost(raw []byte) []contract.CostFigure {
	var sums []struct {
		Currency *string  `json:"currency"`
		Basis    *string  `json:"basis"`
		Value    *float64 `json:"value"`
		Unpriced int64    `json:"unpriced"`
	}
	out := []contract.CostFigure{}
	if json.Unmarshal(raw, &sums) != nil {
		return out
	}
	unpriced := int64(0)
	for _, z := range sums {
		unpriced += z.Unpriced
		if z.Currency == nil || z.Value == nil {
			continue
		}
		basis := contract.ResourceBasisEstimated
		if z.Basis != nil && *z.Basis != "" {
			basis = contract.ResourceBasis(*z.Basis)
		}
		cur, val := *z.Currency, *z.Value
		f := contract.CostFigure{Value: &val, Currency: &cur, Basis: basis, Prices: []contract.CostPriceRef{}}
		if basis == contract.ResourceBasisSubscription {
			f.Note = ptr(subscriptionCostNote)
		}
		out = append(out, f)
	}
	if unpriced > 0 {
		reason := unavailableCostReason
		out = append(out, contract.CostFigure{Basis: contract.ResourceBasisUnavailable, Reason: &reason, Usages: &unpriced})
	}
	sortCostFigures(out)
	return out
}

func executionsRunners(q *Request, _ *contract.ExecutionsRunnersRequest) (contract.ExecutionsRunnersReply, error) {
	// Active runs first, so a long run is never cut off by newer ended ones. ponytail: newest 500; page by host when busier.
	// Tool calls (gateway calls, thousands a day) are not rows of their own: they are summed per caller below.
	rs, err := q.db().RunnerRuns(q.ctx())
	if err != nil {
		return contract.ExecutionsRunnersReply{}, err
	}
	runs := make([]runnerRow, 0, len(rs))
	for _, r := range rs {
		var attempt *int64
		if r.Attempt > 0 {
			attempt = ptr(r.Attempt)
		}
		runs = append(runs, runnerRow{attempt: attempt, id: r.ID, kind: r.Kind, state: r.State, hostID: r.HostID, harness: r.Harness, projectID: r.ProjectID, taskID: r.TaskID, taskCode: r.TaskCode, sessionCode: r.SessionCode, title: optStr(r.Title), sessionTitle: nonEmpty(r.SessionTitle),
			sessionID: r.SessionID, parentID: r.ParentExecutionID, problem: r.Problem, started: runnerMs(r.At), ended: runnerMs(r.EndedAt), seen: runnerMs(r.LastSeenAt),
			wallMs: runnerF(r.WallMs), cpuMs: runnerF(r.CpuMs), peakMemoryBytes: runnerF(r.PeakMemoryBytes), tokens: runnerTokens(r.TokensInput, r.TokensOutput, r.TokensCacheRead, r.TokensCacheWrite),
			model: r.Model, cost: callGroupCost(r.Costs)})
	}
	// Tool calls (gateway calls, tens of thousands a day) are summed per host and caller in SQL, priced from
	// execution_spend (queries/runners.sql RunnerCallGroups).
	liveFrom, err := q.db().RunnerCallLiveFrom(q.ctx())
	if err != nil {
		return contract.ExecutionsRunnersReply{}, err
	}
	gs, err := q.db().RunnerCallGroups(q.ctx(), liveFrom)
	if err != nil {
		return contract.ExecutionsRunnersReply{}, err
	}
	groups := make([]runnerRow, 0, len(gs))
	for _, g := range gs {
		calls, failed := g.Calls, g.Failed
		state := "succeeded"
		if g.Running {
			state = "running"
		} else if failed > 0 {
			state = "failed"
		}
		r := runnerRow{id: "calls:" + g.Host + "/" + g.Caller, kind: "tool_run", state: state, hostID: optStr(g.Host), sessionID: optStr(g.SessionID),
			taskID: optStr(g.TaskID), taskCode: g.TaskCode, sessionCode: g.SessionCode, title: optStr(g.Title), parentID: optStr(g.ParentExecutionID), problem: optStr(g.Problem),
			calls: &calls, failedCalls: &failed, cost: callGroupCost(g.Costs)}
		if g.StartedAt.Valid {
			r.started = runnerMs(&g.StartedAt.Time)
		}
		if g.EndedAt.Valid && !g.Running {
			r.ended = runnerMs(&g.EndedAt.Time)
		}
		if g.WallMs >= 0 {
			r.wallMs = runnerF(&g.WallMs)
		}
		groups = append(groups, r)
	}
	out := contract.ExecutionsRunnersReply{ServerNow: time.Now().UnixMilli(), Runs: []contract.RunnerRun{}, Spend: []contract.RunnerSpend{}}
	runs = append(runs, groups...)
	for i := range runs {
		r := &runs[i]
		out.Runs = append(out.Runs, contract.RunnerRun{Id: r.id, Kind: r.kind, State: contract.ExecutionState(r.state), HostId: r.hostID, Harness: r.harness, Model: r.model,
			ProjectId: r.projectID, TaskId: r.taskID, TaskCode: r.taskCode, SessionCode: r.sessionCode, TaskTitle: r.title, SessionTitle: r.sessionTitle, SessionId: r.sessionID, Problem: r.problem, StartedAt: r.started, EndedAt: r.ended, LastSeenAt: r.seen,
			WallMs: r.wallMs, CpuMs: r.cpuMs, PeakMemoryBytes: r.peakMemoryBytes, Tokens: r.tokens, Calls: r.calls, FailedCalls: r.failedCalls,
			ParentExecutionId: r.parentID, Attempt: r.attempt, Cost: r.cost})
	}
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	spend, err := runnerSpend(q, day)
	if err != nil {
		return contract.ExecutionsRunnersReply{}, err
	}
	out.Spend = append(out.Spend, spend...)
	kinds, err := q.db().RunnerRunsByKind(q.ctx(), day)
	if err != nil {
		return contract.ExecutionsRunnersReply{}, err
	}
	for _, k := range kinds {
		out.Spend = append(out.Spend, contract.RunnerSpend{HostId: optStr(k.HostID), Kind: k.Kind, Period: "today", Runs: k.Runs, Cost: []contract.CostFigure{}})
	}
	return out, nil
}

// runnerSpendAge: how long the today and month figures of executions_runners are read again from memory. Summing a
// month of runs under row security takes seconds (over 110k runs), and the screen asks every 15 s. The run rows and
// today's counts by kind are read every time. The month is 98% of that time, and a minute changes it little: it is
// renewed every ten minutes in the background, and readers get the sum before it, never older than an hour.
const runnerSpendAge, runnerMonthAge, runnerMonthKept = time.Minute, 10 * time.Minute, time.Hour

type runnerSpendRead struct {
	until, drop time.Time // renewed after until, never shown from drop on
	rows        []contract.RunnerSpend
}

type runnerMonth struct {
	a   *App
	p   *Person
	day time.Time
	key string
}

func (m runnerMonth) read(q *Request) (runnerSpendRead, error) {
	start := time.Now()
	month := time.Date(m.day.Year(), m.day.Month(), 1, 0, 0, 0, 0, time.UTC)
	rows, err := runnerSpendOf(q, "month", month, m.day.Add(24*time.Hour))
	return runnerSpendRead{until: start.Add(runnerMonthAge), drop: start.Add(runnerMonthKept), rows: rows}, err
}

// renewRunnerMonth sums outside the read that asked for it: executions_runners has one read slot, so a sum inside it
// holds up every page that shows runs. Of two scopes that ask at once the last is renewed; the other asks again.
var renewRunnerMonth = coalesced("runner-month", func(ctx context.Context, m runnerMonth) error {
	ctx = withDBPoolOperation(ctx, "coalesced.runner-month")
	return m.a.store.Read(ctx, scopedRequest(ctx, m.a, m.p), func(q *Request) error {
		read, err := m.read(q)
		if err != nil {
			return err
		}
		m.a.store.runnerSpendMu.Lock()
		defer m.a.store.runnerSpendMu.Unlock()
		m.a.store.runnerSpendReads["month"+m.key] = read
		return nil
	})
})

// runnerSpend: today's and this month's spend per host of the caller's scope, as old as the ages above allow.
func runnerSpend(q *Request, day time.Time) ([]contract.RunnerSpend, error) {
	// The key is what row security reads: a change of the caller's projects is another key.
	key := day.Format(time.DateOnly)
	if scope := scopeOf(q.person); scope != nil {
		key += "\x00" + scope.Person + "\x00" + scope.ProjectIDs
	}
	s, now := q.app.store, time.Now()
	s.runnerSpendMu.Lock()
	defer s.runnerSpendMu.Unlock()
	maps.DeleteFunc(s.runnerSpendReads, func(_ string, read runnerSpendRead) bool { return !now.Before(read.drop) })
	if s.runnerSpendReads == nil {
		s.runnerSpendReads = map[string]runnerSpendRead{}
	}
	today, ok := s.runnerSpendReads["today"+key]
	if !ok {
		rows, err := runnerSpendOf(q, "today", day, day.Add(24*time.Hour))
		if err != nil {
			return nil, err
		}
		today = runnerSpendRead{drop: time.Now().Add(runnerSpendAge), rows: rows}
		s.runnerSpendReads["today"+key] = today
	}
	month, ok := s.runnerSpendReads["month"+key]
	ask := runnerMonth{q.app, q.person, day, key}
	if !ok {
		var err error
		if month, err = ask.read(q); err != nil {
			return nil, err
		}
	} else if !now.Before(month.until) {
		month.until = now.Add(runnerSpendAge) // the next try, should this one fail
		renewRunnerMonth(ask)
	}
	s.runnerSpendReads["month"+key] = month
	return slices.Concat(today.rows, month.rows), nil
}

// runnerSpendOf: one period's spend from spend_summary by host, as rows of kind "all". Today's counts by kind
// have no tokens or cost. Runners shows wall and CPU time per run.
func runnerSpendOf(q *Request, period string, from, to time.Time) ([]contract.RunnerSpend, error) {
	include := contract.SystemActivityInclude // the coordinator's own work runs on hosts too
	// Tool receipts carry no tokens or cost; counting a month of them was most of this read's time.
	// RunnerRunsByKind counts today's.
	sp, err := spendSummaryRead(q, &contract.SpendSummaryRequest{By: contract.SpendGroupByHost, System: &include,
		Window: contract.AnalyticsWindow{From: jsonBytes(from.Format(time.RFC3339)), To: jsonBytes(to.Format(time.RFC3339))}}, false, true)
	if err != nil {
		return nil, err
	}
	out := []contract.RunnerSpend{}
	for _, r := range sp.Rows {
		host := r.Key
		if host == "unknown" {
			host = ""
		}
		tokens := float64(r.Tokens)
		out = append(out, contract.RunnerSpend{HostId: optStr(host), Kind: "all", Period: period, Runs: r.Runs, Tokens: &tokens, Cost: r.Cost})
	}
	return out, nil
}

func init() {
	op("executions_runners", executionsRunners)
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "runner_call_hours", time.Minute, func(ctx context.Context) error { return runnerCallHours(ctx, a) })
	})
}

// runnerCallFull: when the pass last summed the whole last day (calls ingested or priced late, e.g. after an outage).
var runnerCallFull time.Time

// runnerCallHours sums the tool calls of each closed hour of the last day that is not summed yet, and the last two
// closed hours again (their calls' costs may be priced after the hour closed), into runner_call_hour (migration 115).
// Every 10 minutes it sums the whole last day again, so calls ingested or priced late are counted within 10 minutes.
func runnerCallHours(ctx context.Context, a *App) error {
	return a.store.Write(ctx, nil, nil, func(q *Request) error {
		due, err := q.db().RunnerCallHoursDue(q.ctx())
		if err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Hour)
		from := now.Add(-2 * time.Hour)
		if due.Valid && due.Time.Before(from) {
			from = due.Time.UTC()
		}
		if time.Since(runnerCallFull) >= 10*time.Minute {
			from, runnerCallFull = now.Add(-25*time.Hour), time.Now()
		}
		if !from.Before(now) {
			return nil
		}
		hours := []pgtype.Timestamptz{}
		for h := from; h.Before(now); h = h.Add(time.Hour) {
			hours = append(hours, pgtype.Timestamptz{Time: h, Valid: true})
		}
		if err := q.db().RunnerCallHoursSum(q.ctx(), db.RunnerCallHoursSumParams{HourFrom: pgtype.Timestamptz{Time: from, Valid: true}, HourTo: pgtype.Timestamptz{Time: now, Valid: true}}); err != nil {
			return err
		}
		if err := q.db().RunnerCallHourDone(q.ctx(), hours); err != nil {
			return err
		}
		return q.db().RunnerCallHoursPrune(q.ctx())
	})
}

func runnerTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
