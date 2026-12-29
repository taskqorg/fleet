package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const liveIndicesOperation = "analytics_live_indices"

const (
	liveCostHours = 24
	liveBaseDays  = 7
	// liveStatementTimeout: no statement of one read may run longer; a slow plan fails the read instead of piling up
	// copies that saturate the database (FLT-91).
	liveStatementTimeout = "20s"
)

func init() {
	op(liveIndicesOperation, analyticsLiveIndices)
}

func analyticsLiveIndices(q *Request, r *contract.AnalyticsLiveIndicesRequest) (contract.AnalyticsLiveIndicesReply, error) {
	var out contract.AnalyticsLiveIndicesReply
	observed := time.Now().UTC().Truncate(time.Millisecond)
	now := observed.Truncate(time.Hour)
	from, to := now.Add(-7*24*time.Hour), now
	if q.hubProject != "" && q.hubFleet == nil {
		// The seven-day default exceeds the outside summary tool's reply cap.
		from = to.Add(-24 * time.Hour)
	}
	if r.Window != nil {
		first, err := parseAnalyticsBound(r.Window.From)
		if err != nil {
			return out, err
		}
		last, err := parseAnalyticsBound(r.Window.To)
		if err != nil {
			return out, err
		}
		from, to = first.Truncate(time.Hour), last.Truncate(time.Hour)
		if from.Before(first) {
			from = from.Add(time.Hour)
		}
		if to.After(now) {
			to = now
		}
	}
	historyFrom := from.Add(-(liveCostHours*(liveBaseDays+1) - 1) * time.Hour)
	if !from.Before(to) || historyFrom.Year() < 1 || to.Year() > 9999 {
		return out, fail(400, "window must contain a complete past UTC hour and its baseline must be within years 1 to 9999")
	}
	fields := recOf(q.body)
	ids := r.ProjectIds
	if fields["projectId"] != nil {
		if fields["projectIds"] != nil || fields["excludeProjectIds"] != nil {
			return out, fail(400, "projectId cannot be combined with projectIds or excludeProjectIds")
		}
		if r.ProjectId == nil || strings.TrimSpace(*r.ProjectId) == "" {
			return out, fail(400, "projectId must not be empty")
		}
		ids = []string{*r.ProjectId}
	}
	scope, err := analyticsFocusScope(q, ids, r.ExcludeProjectIds)
	if err != nil {
		return out, err
	}
	projects, ignored := liveFocusFilters(scope)
	d, ctx := q.db(), q.ctx()
	endTimeoutSetup := startLiveIndexQuery(ctx, "LiveStatementTimeout")
	err = d.LiveStatementTimeout(ctx, liveStatementTimeout)
	endTimeoutSetup(err)
	if err != nil {
		return out, err
	}
	flow, err := liveIndexQuery(ctx, "LiveFlowByReason", func(ctx context.Context) ([]db.LiveFlowByReasonRow, error) {
		return d.LiveFlowByReason(ctx, db.LiveFlowByReasonParams{WinFrom: from, WinTo: to, ProjectIds: projects, ExcludeProjectIds: ignored})
	})
	if err != nil {
		return out, err
	}
	spend, err := liveIndexQuery(ctx, "LiveIndexSpend", func(ctx context.Context) ([]db.LiveIndexSpendRow, error) {
		return d.LiveIndexSpend(ctx, db.LiveIndexSpendParams{WinFrom: historyFrom, WinTo: to, ProjectIds: projects, ExcludeProjectIds: ignored})
	})
	if err != nil {
		return out, err
	}
	results, err := liveIndexQuery(ctx, "LiveIndexResults", func(ctx context.Context) ([]db.LiveIndexResultsRow, error) {
		return d.LiveIndexResults(ctx, db.LiveIndexResultsParams{
			WinFrom: historyFrom, WinTo: to, ProjectIds: projects, ExcludeProjectIds: ignored,
			OutsideFrom: from, AgentProjects: q.seriesProjects,
		})
	})
	if err != nil {
		return out, err
	}
	out = contract.AnalyticsLiveIndicesReply{
		From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
		ScopeVersion: ptr(int64(1)), Scope: &scope, AsOfMs: ptr(observed.UnixMilli()),
		Flow: liveFlowPoints(flow), Cost: liveCostPoints(from, to, spend, results),
		Notes: []string{
			"Flow uses retained task activity and recent change events. Inferred open tasks were created before the hour but have no retained state at its start. Deleted work and older hold, timer, preparation and wait state may be missing.",
			"Known USD combines metered estimates and subscription list-price equivalents. Unpriced runs make bot spend share unavailable.",
			"The index uses known USD per result and the mean across usable baseline days. It is partial if any pricing is incomplete or fewer than seven baseline days are usable. A window needs results and known prices, or results and no started runs. The baseline mean must be positive.",
			"Step price requires a current price per turn for every profile in the baseline basket.",
		},
	}
	closed := make(map[string]db.LiveIndexResultsRow, len(out.Flow))
	for _, row := range results {
		if !row.HourAt.Before(from) {
			closed[row.HourAt.UTC().Format(time.RFC3339)] = row
		}
	}
	for i := range out.Flow {
		row := closed[out.Flow[i].From]
		out.Flow[i].ClosedTasks = &row.CompletedTasks
		if row.OutsideTasks > 0 {
			out.Flow[i].OutsideClosedTasks = &row.OutsideTasks
		}
	}
	if isTrue(r.Triad) {
		out.ReleaseProjectIds = []string{}
		if (projects == nil || slices.Contains(projects, ciProject)) && !slices.Contains(ignored, ciProject) && (q.botHome == "" || q.botHome == ciProject) && deliveryMay(q) == nil {
			out.ReleaseProjectIds = append(out.ReleaseProjectIds, ciProject)
		}
		out.Lead, out.Waste, err = liveTriad(q, from, to, projects, ignored, len(out.ReleaseProjectIds) != 0)
		if err != nil {
			return out, err
		}
		runtime, err := liveIndexQuery(ctx, "RulesFlow", func(ctx context.Context) (db.RulesFlowRow, error) {
			return d.RulesFlow(ctx, db.RulesFlowParams{ObservedAt: tstz(observed), ProjectIds: projects, ExcludeProjectIds: ignored, ObservedOnly: true})
		})
		if err != nil {
			return out, err
		}
		out.RecentAgentWorkMs = ptr(runtime.RunSecs3h * 1000)
		out.RecentAgentWorkAt = ptr(observed.UnixMilli())
		out.LeadMilestones = &contract.LiveLeadMilestones{}
		for _, point := range out.Lead {
			out.LeadMilestones.OnSite += point.Milestones.OnSite
			out.LeadMilestones.Merged += point.Milestones.Merged
			out.LeadMilestones.Done += point.Milestones.Done
		}
	}
	return out, nil
}

// SQL uses NULL for All. A selection fully removed by exclusions still keeps its inclusion filter.
func liveFocusFilters(scope contract.AnalyticsSeriesScope) (projects, ignored []string) {
	return append([]string(nil), scope.ProjectIds...), append([]string(nil), scope.ExcludeProjectIds...)
}

func liveIndexQuery[T any](ctx context.Context, name string, query func(context.Context) (T, error)) (T, error) {
	end := startLiveIndexQuery(ctx, name)
	value, err := query(ctx)
	end(err)
	return value, err
}

// The name is a fixed sqlc identifier. Timing includes the database round trip and row scanning.
func startLiveIndexQuery(ctx context.Context, name string) func(error) {
	_, span := obs.Start(obs.WithRun(ctx, obs.Run{}), liveIndicesOperation+"."+name+".sql", obs.KindInternal)
	return func(err error) {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "57014" {
			span.Set("db.sqlstate", "57014")
			// 57014 also covers other cancellations. Only the statement-timeout diagnostic identifies this one.
			if pgErr.Message == "canceling statement due to statement timeout" {
				span.Fail("timeout")
			}
		}
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil // The statement succeeded and returned no row.
		}
		span.End(err)
	}
}

func liveFlowPoints(rows []db.LiveFlowByReasonRow) []contract.LiveFlowPoint {
	points := []contract.LiveFlowPoint{}
	for _, r := range rows {
		at := r.HourAt.UTC().Format(time.RFC3339)
		if len(points) == 0 || points[len(points)-1].From != at {
			points = append(points, contract.LiveFlowPoint{
				From: at, Reasons: []contract.LiveFlowReason{}, Excluded: map[string]int64{},
			})
		}
		p := &points[len(points)-1]
		p.InferredOpen += r.Inferred
		switch r.Reason {
		case "":
			continue
		case "human_decision", "scheduled_observation":
			p.Excluded[r.Reason] = r.Tasks
			continue
		case "moving":
			p.Moving = r.Tasks
		default:
			p.Reasons = append(p.Reasons, contract.LiveFlowReason{Reason: r.Reason, Tasks: r.Tasks, WaitReason: optStr(r.WaitReason)})
		}
		p.Eligible += r.Tasks
	}
	for i := range points {
		p := &points[i]
		p.Share = liveRatio(float64(p.Moving), float64(p.Eligible))
	}
	return points
}

type liveSpend struct {
	subscription                     float64 // at list price: the base of the ratios
	billed                           float64 // paid through provider keys, never added to it
	priced, unpriced, turns, noTurns int64
}

func (s *liveSpend) add(row db.LiveIndexSpendRow) {
	s.include(liveSpend{
		subscription: row.KnownUsd - row.BilledUsd, billed: row.BilledUsd, priced: row.PricedRuns, unpriced: row.UnpricedRuns,
		turns: row.Turns, noTurns: row.RunsMissingTurns,
	})
}

func (s *liveSpend) include(other liveSpend) {
	s.subscription += other.subscription
	s.billed += other.billed
	s.priced += other.priced
	s.unpriced += other.unpriced
	s.turns += other.turns
	s.noTurns += other.noTurns
}

func (s liveSpend) subtotal() *contract.SpendMoney {
	if s.priced == 0 {
		return nil
	}
	return &contract.SpendMoney{BilledUsd: s.billed, SubscriptionUsd: s.subscription}
}

type liveCostWindow struct {
	total, bot      liveSpend
	profiles        map[string]liveSpend
	tasks, requests int64
}

func (w liveCostWindow) costPerResult() *float64 {
	if w.total.unpriced > 0 && w.total.priced == 0 {
		return nil
	}
	return liveRatio(w.total.subscription, float64(w.tasks+w.requests))
}

func liveRatio(n, d float64) *float64 {
	if d <= 0 {
		return nil
	}
	value := n / d
	return &value
}

func liveCostPoints(from, to time.Time, spend []db.LiveIndexSpendRow, results []db.LiveIndexResultsRow) []contract.LiveCostPoint {
	spendByHour := make(map[int64][]db.LiveIndexSpendRow)
	for _, row := range spend {
		hour := row.HourAt.Unix()
		spendByHour[hour] = append(spendByHour[hour], row)
	}
	resultsByHour := make(map[int64]db.LiveIndexResultsRow)
	for _, row := range results {
		resultsByHour[row.HourAt.Unix()] = row
	}
	// A daily window is reused by up to eight chart points.
	windows := make(map[int64]liveCostWindow)
	day := liveCostHours * time.Hour
	window := func(end time.Time) liveCostWindow {
		if w, ok := windows[end.Unix()]; ok {
			return w
		}
		w := liveCostWindow{profiles: map[string]liveSpend{}}
		for hour := end.Add(-day); hour.Before(end); hour = hour.Add(time.Hour) {
			counts := resultsByHour[hour.Unix()]
			w.tasks += counts.CompletedTasks
			w.requests += counts.ServedBotRequests
			for _, row := range spendByHour[hour.Unix()] {
				w.total.add(row)
				if row.Bot {
					w.bot.add(row)
				}
				group := w.profiles[row.Profile]
				group.add(row)
				w.profiles[row.Profile] = group
			}
		}
		windows[end.Unix()] = w
		return w
	}

	points := []contract.LiveCostPoint{}
	for end := from.Add(time.Hour); !end.After(to); end = end.Add(time.Hour) {
		current := window(end)
		p := contract.LiveCostPoint{
			From: end.Add(-day).Format(time.RFC3339), To: end.Format(time.RFC3339),
			CompletedTasks: current.tasks, ServedBotRequests: current.requests,
			Known:        current.total.subtotal(),
			UnpricedRuns: current.total.unpriced, RunsMissingTurns: current.total.noTurns,
		}
		perResult := current.costPerResult()
		if results := float64(current.tasks + current.requests); perResult != nil {
			p.CostPerResult = &contract.SpendMoney{BilledUsd: current.total.billed / results, SubscriptionUsd: *perResult}
		}
		if current.total.unpriced == 0 {
			p.BotSpendShare = liveRatio(current.bot.subscription, current.total.subscription)
		}
		if current.total.noTurns == 0 {
			p.TurnsPerResult = liveRatio(float64(current.total.turns), float64(current.tasks+current.requests))
		}
		var baselineUsd float64
		var baselineMissingTurns int64
		var baselinePartial bool
		basket := map[string]liveSpend{}
		for d := 1; d <= liveBaseDays; d++ {
			before := window(end.Add(-time.Duration(d) * day))
			baselinePartial = baselinePartial || before.total.unpriced > 0
			if value := before.costPerResult(); value != nil {
				p.BaselineDaysKnown++
				baselineUsd += *value
			}
			baselineMissingTurns += before.total.noTurns
			for profile, group := range before.profiles {
				base := basket[profile]
				base.include(group)
				basket[profile] = base
			}
		}
		if p.BaselineDaysKnown > 0 {
			if mean := liveRatio(baselineUsd, float64(p.BaselineDaysKnown)); mean != nil && perResult != nil {
				p.Index = liveRatio(100**perResult, *mean)
				p.IndexPartial = p.Index != nil && (current.total.unpriced > 0 || baselinePartial || p.BaselineDaysKnown < liveBaseDays)
			}
		}
		if baselineMissingTurns == 0 {
			step := liveStepPrice(current.profiles, basket)
			if price := liveStepPrice(basket, basket); price != nil && step != nil {
				p.StepPriceIndex = liveRatio(100**step, *price)
			}
		}
		points = append(points, p)
		delete(windows, end.Add(-liveBaseDays*day).Unix())
	}
	return points
}

func liveStepPrice(current, basket map[string]liveSpend) *float64 {
	profiles := make([]string, 0, len(basket))
	for profile, spend := range basket {
		if spend.turns > 0 {
			profiles = append(profiles, profile)
		}
	}
	slices.Sort(profiles)
	var totalTurns int64
	var weightedUSD float64
	for _, profile := range profiles {
		g := current[profile]
		if profile == "" || g.unpriced > 0 || g.noTurns > 0 || g.turns <= 0 {
			return nil
		}
		turns := basket[profile].turns
		weightedUSD += g.subscription / float64(g.turns) * float64(turns)
		totalTurns += turns
	}
	return liveRatio(weightedUSD, float64(totalTurns))
}
