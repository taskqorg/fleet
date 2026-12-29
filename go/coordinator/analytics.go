// Analytics query (analytics_query) and unified resource / multi-currency cost rollups
// shared across task_get, session_get, thread boundaries, definition_usage, and project_context.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	subscriptionCostNote  = "subscription (list-price equivalent)"
	unavailableCostReason = "not reported by the provider or no price entry"
	unreportedCostReason  = "not reported by the provider" // billed calls without an amount only
	lowerBoundCostReason  = "the known figure is a lower bound: a part of the usage has no price, or its kind is not recorded"
)

var defaultAnalyticsMeasures = []contract.AnalyticsMeasure{
	contract.AnalyticsMeasureExecutions,
	contract.AnalyticsMeasureFailed,
	contract.AnalyticsMeasureTokensInput,
	contract.AnalyticsMeasureTokensOutput,
	contract.AnalyticsMeasureTokensCacheRead,
	contract.AnalyticsMeasureTokensCacheWrite,
	contract.AnalyticsMeasureWallMs,
	contract.AnalyticsMeasureCost,
}

func init() {
	op("analytics_query", analyticsQuery)
	op("spend_summary", spendSummary)
	op("spend_configurations", spendConfigurations)
}

// systemFilter: the condition that keeps project work (exclude, the default), adds Fleet's own background calls
// (include) or keeps them alone (only) (docs/designs/fleet-analytics.md, System activity). col is the system_actor column.
func systemFilter(s *contract.SystemActivity, col string) string {
	var v contract.SystemActivity
	if s != nil {
		v = *s
	}
	switch v {
	case contract.SystemActivityInclude:
		return "true"
	case contract.SystemActivityOnly:
		return col + " IS NOT NULL"
	}
	return col + " IS NULL"
}

// systemOf: the system activity of a request; unset with a named parent, that parent's children, system ones included
// (a read token's calls are listed under its id).
func systemOf(s *contract.SystemActivity, parentNamed bool) *contract.SystemActivity {
	if s == nil && parentNamed {
		include := contract.SystemActivityInclude
		return &include
	}
	return s
}

func basisOrder(b contract.ResourceBasis) int {
	switch b {
	case contract.ResourceBasisUnavailable:
		return 0
	case contract.ResourceBasisSubscription:
		return 1
	case contract.ResourceBasisEstimated:
		return 2
	case contract.ResourceBasisMeasured:
		return 3
	default:
		return 0
	}
}

func weakestBasis(bases ...contract.ResourceBasis) contract.ResourceBasis {
	if len(bases) == 0 {
		return contract.ResourceBasisUnavailable
	}
	w := bases[0]
	for _, b := range bases[1:] {
		if basisOrder(b) < basisOrder(w) {
			w = b
		}
	}
	return w
}

func costFigurePriority(b contract.ResourceBasis) int {
	switch b {
	case contract.ResourceBasisMeasured:
		return 0
	case contract.ResourceBasisEstimated:
		return 1
	case contract.ResourceBasisSubscription:
		return 2
	case contract.ResourceBasisUnavailable:
		return 3
	default:
		return 4
	}
}

func sortCostFigures(cs []contract.CostFigure) {
	sort.Slice(cs, func(i, j int) bool {
		pi, pj := costFigurePriority(cs[i].Basis), costFigurePriority(cs[j].Basis)
		if pi != pj {
			return pi < pj
		}
		return deref(cs[i].Currency) < deref(cs[j].Currency)
	})
}

func parseAnalyticsBound(raw json.RawMessage) (time.Time, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return time.Time{}, fail(400, "window.from and window.to are required")
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return time.Time{}, fail(400, "Invalid window timestamp")
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.UTC(), nil
			}
		}
		return time.Time{}, fail(400, "Invalid window timestamp: expected epoch ms, RFC 3339, or YYYY-MM-DD")
	}
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err != nil {
		return time.Time{}, fail(400, "Invalid window timestamp")
	}
	if i, err := num.Int64(); err == nil {
		return time.UnixMilli(i).UTC(), nil
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return time.Time{}, fail(400, "Invalid window timestamp")
	}
	return time.UnixMilli(int64(f)).UTC(), nil
}

func rawFilterStrings(raws []json.RawMessage) ([]string, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raws))
	for _, r := range raws {
		s := strings.TrimSpace(string(r))
		if strings.HasPrefix(s, `"`) {
			var v string
			if err := json.Unmarshal(r, &v); err != nil {
				return nil, fail(400, "Invalid revision filter")
			}
			out = append(out, v)
		} else {
			i, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return nil, fail(400, "Invalid revision filter: expected integer or string")
			}
			out = append(out, strconv.FormatInt(i, 10))
		}
	}
	return out, nil
}

func decodeCostFigures(raw []byte) ([]contract.CostFigure, error) {
	type sqlCostRow struct {
		Currency *string                 `json:"currency"`
		Basis    contract.ResourceBasis  `json:"basis"`
		Value    *float64                `json:"value"`
		Prices   []contract.CostPriceRef `json:"prices"`
		Unpriced *int64                  `json:"unpriced"`
	}
	if len(raw) == 0 {
		return []contract.CostFigure{}, nil
	}
	var rows []sqlCostRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make([]contract.CostFigure, 0, len(rows))
	var unpricedTotal int64
	for _, r := range rows {
		if r.Unpriced != nil && *r.Unpriced > 0 {
			unpricedTotal += *r.Unpriced
			continue
		}
		if r.Currency == nil || r.Value == nil {
			continue
		}
		prices := r.Prices
		if prices == nil {
			prices = []contract.CostPriceRef{}
		}
		sort.Slice(prices, func(i, j int) bool {
			if prices[i].Id != prices[j].Id {
				return prices[i].Id < prices[j].Id
			}
			return prices[i].ObservedAt < prices[j].ObservedAt
		})
		cf := contract.CostFigure{
			Value:    r.Value,
			Currency: r.Currency,
			Basis:    r.Basis,
			Prices:   prices,
		}
		if r.Basis == contract.ResourceBasisSubscription {
			cf.Note = ptr(subscriptionCostNote)
		}
		out = append(out, cf)
	}
	if unpricedTotal > 0 {
		out = append(out, contract.CostFigure{
			Value:  nil,
			Basis:  contract.ResourceBasisUnavailable,
			Reason: ptr(unavailableCostReason),
			Usages: ptr(unpricedTotal),
		})
	}
	sortCostFigures(out)
	return out, nil
}

type sqlMeasureStats struct {
	ApiMs         *float64 `json:"apiMs"`
	ApiMsHave     int64    `json:"apiMsHave"`
	ApiMsSub      int64    `json:"apiMsSub"`
	ApiMsEst      int64    `json:"apiMsEst"`
	ApiMsExpected int64    `json:"apiMsExpected"`

	TokensR         *float64 `json:"tokensReasoning"`
	TokensRHave     int64    `json:"tokensReasoningHave"`
	TokensRSub      int64    `json:"tokensReasoningSub"`
	TokensREst      int64    `json:"tokensReasoningEst"`
	TokensRExpected int64    `json:"tokensReasoningExpected"`

	Count             int64    `json:"count"`
	Failed            int64    `json:"failed"`
	TokensIn          *float64 `json:"tokensIn"`
	TokensInHave      int64    `json:"tokensInHave"`
	TokensInSub       int64    `json:"tokensInSub"`
	TokensInEst       int64    `json:"tokensInEst"`
	TokensInExpected  int64    `json:"tokensInExpected"`
	TokensOut         *float64 `json:"tokensOut"`
	TokensOutHave     int64    `json:"tokensOutHave"`
	TokensOutSub      int64    `json:"tokensOutSub"`
	TokensOutEst      int64    `json:"tokensOutEst"`
	TokensOutExpected int64    `json:"tokensOutExpected"`
	TokensCR          *float64 `json:"tokensCR"`
	TokensCRHave      int64    `json:"tokensCRHave"`
	TokensCRSub       int64    `json:"tokensCRSub"`
	TokensCREst       int64    `json:"tokensCREst"`
	TokensCRExpected  int64    `json:"tokensCRExpected"`
	TokensCW          *float64 `json:"tokensCW"`
	TokensCWHave      int64    `json:"tokensCWHave"`
	TokensCWSub       int64    `json:"tokensCWSub"`
	TokensCWEst       int64    `json:"tokensCWEst"`
	TokensCWExpected  int64    `json:"tokensCWExpected"`
	WallMs            *float64 `json:"wallMs"`
	WallMsP50         *float64 `json:"wallMsP50"`
	WallMsP95         *float64 `json:"wallMsP95"`
	WallMsHave        int64    `json:"wallMsHave"`
	WallMsSub         int64    `json:"wallMsSub"`
	WallMsEst         int64    `json:"wallMsEst"`
	WallMsExpected    int64    `json:"wallMsExpected"`
	ActiveMs          *float64 `json:"activeMs"`
	ActiveMsHave      int64    `json:"activeMsHave"`
	ActiveMsSub       int64    `json:"activeMsSub"`
	ActiveMsEst       int64    `json:"activeMsEst"`
	ActiveMsExpected  int64    `json:"activeMsExpected"`
	CpuMs             *float64 `json:"cpuMs"`
	CpuMsHave         int64    `json:"cpuMsHave"`
	CpuMsSub          int64    `json:"cpuMsSub"`
	CpuMsEst          int64    `json:"cpuMsEst"`
	CpuMsExpected     int64    `json:"cpuMsExpected"`
	PeakMem           *float64 `json:"peakMem"`
	PeakMemHave       int64    `json:"peakMemHave"`
	PeakMemSub        int64    `json:"peakMemSub"`
	PeakMemEst        int64    `json:"peakMemEst"`
	PeakMemExpected   int64    `json:"peakMemExpected"`
	Calls             *float64 `json:"calls"`
	CallsHave         int64    `json:"callsHave"`
	CallsExpected     int64    `json:"callsExpected"`
	Credits           *float64 `json:"credits"`
	CreditsHave       int64    `json:"creditsHave"`
	CreditsExpected   int64    `json:"creditsExpected"`
}

func pickMeasuredNumber(val *float64, expected, have, sub, est int64) contract.MeasuredNumber {
	if expected == 0 || have == 0 || val == nil {
		return contract.MeasuredNumber{Basis: contract.ResourceBasisUnavailable}
	}
	v := *val
	if have < expected {
		return contract.MeasuredNumber{
			Value:   &v,
			Basis:   contract.ResourceBasisUnavailable,
			Partial: ptr(fmt.Sprintf("%d of %d measured", have, expected)),
		}
	}
	basis := contract.ResourceBasisMeasured
	if sub > 0 {
		basis = contract.ResourceBasisSubscription
	} else if est > 0 {
		basis = contract.ResourceBasisEstimated
	}
	return contract.MeasuredNumber{Value: &v, Basis: basis}
}

// nativeMeasuredNumber explains unsupported native observations without substituting wall time or zero.
func nativeMeasuredNumber(value *float64, expected, have, sub, est int64, reason string) contract.MeasuredNumber {
	n := pickMeasuredNumber(value, expected, have, sub, est)
	if n.Value == nil {
		n.Reason = &reason
	}
	return n
}

func buildAnalyticsMeasureMap(s sqlMeasureStats, measures []contract.AnalyticsMeasure) map[string]contract.MeasuredNumber {
	out := make(map[string]contract.MeasuredNumber, len(measures))
	for _, m := range measures {
		switch m {
		case contract.AnalyticsMeasureExecutions, contract.AnalyticsMeasureCount:
			v := float64(s.Count)
			out[string(m)] = contract.MeasuredNumber{Value: &v, Basis: contract.ResourceBasisMeasured}
		case contract.AnalyticsMeasureFailed:
			v := float64(s.Failed)
			out[string(m)] = contract.MeasuredNumber{Value: &v, Basis: contract.ResourceBasisMeasured}
		case contract.AnalyticsMeasureTokensInput:
			out[string(m)] = pickMeasuredNumber(s.TokensIn, s.TokensInExpected, s.TokensInHave, s.TokensInSub, s.TokensInEst)
		case contract.AnalyticsMeasureTokensOutput:
			out[string(m)] = pickMeasuredNumber(s.TokensOut, s.TokensOutExpected, s.TokensOutHave, s.TokensOutSub, s.TokensOutEst)
		case contract.AnalyticsMeasureTokensCacheRead:
			out[string(m)] = pickMeasuredNumber(s.TokensCR, s.TokensCRExpected, s.TokensCRHave, s.TokensCRSub, s.TokensCREst)
		case contract.AnalyticsMeasureTokensCacheWrite:
			out[string(m)] = pickMeasuredNumber(s.TokensCW, s.TokensCWExpected, s.TokensCWHave, s.TokensCWSub, s.TokensCWEst)
		case contract.AnalyticsMeasureTokensReasoning:
			out[string(m)] = nativeMeasuredNumber(s.TokensR, s.TokensRExpected, s.TokensRHave, s.TokensRSub, s.TokensREst, "harness did not report reasoning tokens")
		case contract.AnalyticsMeasureWallMs:
			out[string(m)] = pickMeasuredNumber(s.WallMs, s.WallMsExpected, s.WallMsHave, s.WallMsSub, s.WallMsEst)
		case contract.AnalyticsMeasureWallMsP50:
			out[string(m)] = pickMeasuredNumber(s.WallMsP50, s.WallMsExpected, s.WallMsHave, s.WallMsSub, s.WallMsEst)
		case contract.AnalyticsMeasureWallMsP95:
			out[string(m)] = pickMeasuredNumber(s.WallMsP95, s.WallMsExpected, s.WallMsHave, s.WallMsSub, s.WallMsEst)
		case contract.AnalyticsMeasureActiveMs:
			out[string(m)] = pickMeasuredNumber(s.ActiveMs, s.ActiveMsExpected, s.ActiveMsHave, s.ActiveMsSub, s.ActiveMsEst)
		case contract.AnalyticsMeasureApiMs:
			out[string(m)] = nativeMeasuredNumber(s.ApiMs, s.ApiMsExpected, s.ApiMsHave, s.ApiMsSub, s.ApiMsEst, "harness did not report API duration")
		case contract.AnalyticsMeasureCpuMs:
			out[string(m)] = pickMeasuredNumber(s.CpuMs, s.CpuMsExpected, s.CpuMsHave, s.CpuMsSub, s.CpuMsEst)
		case contract.AnalyticsMeasurePeakMemoryBytes:
			out[string(m)] = pickMeasuredNumber(s.PeakMem, s.PeakMemExpected, s.PeakMemHave, s.PeakMemSub, s.PeakMemEst)
		case contract.AnalyticsMeasureCalls:
			out[string(m)] = pickMeasuredNumber(s.Calls, s.CallsExpected, s.CallsHave, 0, 0)
		case contract.AnalyticsMeasureCredits:
			out[string(m)] = pickMeasuredNumber(s.Credits, s.CreditsExpected, s.CreditsHave, 0, 0)
		case contract.AnalyticsMeasureCost:
			// Cost lives in the multi-currency CostFigure[] field on each row and totals.
		}
	}
	return out
}

func analyticsQuery(q *Request, r *contract.AnalyticsQueryRequest) (contract.AnalyticsQueryReply, error) {
	return readAnalytics(q, r, false)
}

func readAnalytics(q *Request, r *contract.AnalyticsQueryRequest, currentTriggerInstances bool) (contract.AnalyticsQueryReply, error) {
	var rep contract.AnalyticsQueryReply
	from, err := parseAnalyticsBound(r.Window.From)
	if err != nil {
		return rep, err
	}
	to, err := parseAnalyticsBound(r.Window.To)
	if err != nil {
		return rep, err
	}
	if !from.Before(to) {
		return rep, fail(400, "window.from must be before window.to")
	}

	dims := make([]contract.AnalyticsDimension, 0, len(r.Dimensions))
	seenDims := make(map[contract.AnalyticsDimension]bool, len(r.Dimensions))
	for _, d := range r.Dimensions {
		if _, ok := analyticsDimExpr[d]; !ok {
			return rep, fail(400, "Unknown dimension: "+string(d))
		}
		if !seenDims[d] {
			seenDims[d] = true
			dims = append(dims, d)
		}
	}

	measures := r.Measures
	if len(measures) == 0 {
		measures = defaultAnalyticsMeasures
	}
	wantCost := false
	seenMeasures := make(map[contract.AnalyticsMeasure]bool, len(measures))
	dedupMeasures := make([]contract.AnalyticsMeasure, 0, len(measures))
	for _, m := range measures {
		if !seenMeasures[m] {
			seenMeasures[m] = true
			dedupMeasures = append(dedupMeasures, m)
			if m == contract.AnalyticsMeasureCost {
				wantCost = true
			}
		}
	}

	// Fleet's own background calls stay out of the counts unless asked for; hidden still compares unfiltered windows.
	// Only when every value names a parent: "unknown" (and "", read as it) is no parent.
	parentNamed := r.Filters != nil && len(r.Filters.Parent) > 0 &&
		!slices.ContainsFunc(r.Filters.Parent, func(p string) bool { return p == "" || p == "unknown" })
	if r.ProjectId != nil && *r.ProjectId == "" {
		return rep, fail(400, "Invalid projectId")
	}
	var filters []sqlAnalyticsFilter
	if f := r.Filters; f != nil {
		pipelineRevs, err := rawFilterStrings(f.PipelineRevision)
		if err != nil {
			return rep, err
		}
		profileRevs, err := rawFilterStrings(f.ProfileRevision)
		if err != nil {
			return rep, err
		}
		filters = []sqlAnalyticsFilter{
			{contract.AnalyticsDimensionProject, f.Project}, {contract.AnalyticsDimensionProject, f.ProjectId},
			{contract.AnalyticsDimensionKind, f.Kind}, {contract.AnalyticsDimensionParent, f.Parent},
			{contract.AnalyticsDimensionPipeline, f.Pipeline}, {contract.AnalyticsDimensionPipelineRevision, pipelineRevs},
			{contract.AnalyticsDimensionStep, f.Step}, {contract.AnalyticsDimensionProfileId, f.ProfileId},
			{contract.AnalyticsDimensionProfileRevision, profileRevs}, {contract.AnalyticsDimensionHarness, f.Harness},
			{contract.AnalyticsDimensionModel, f.Model}, {contract.AnalyticsDimensionProvider, f.Provider},
			{contract.AnalyticsDimensionAccount, f.Account}, {contract.AnalyticsDimensionHost, f.Host},
			{contract.AnalyticsDimensionConnection, f.Connection}, {contract.AnalyticsDimensionExperiment, f.Experiment},
			{contract.AnalyticsDimensionVariant, f.Variant}, {contract.AnalyticsDimensionState, f.State},
			{contract.AnalyticsDimensionOutcome, f.Outcome}, {contract.AnalyticsDimensionPerson, f.Person},
			{contract.AnalyticsDimensionPurpose, f.Purpose}, {contract.AnalyticsDimensionCategory, f.Category},
			{contract.AnalyticsDimensionBot, f.Bot}, {contract.AnalyticsDimensionApp, f.App},
			{contract.AnalyticsDimensionTrigger, f.Trigger}, {contract.AnalyticsDimensionQuiet, f.Quiet},
		}
	}
	needHidden := q.person != nil && !fullAccess(q.person)
	querySQL, params := sqlAnalytics(
		from, to, systemOf(r.System, parentNamed), r.ProjectId, filters, dims,
		wantCost,
		seenMeasures[contract.AnalyticsMeasureCalls],
		seenMeasures[contract.AnalyticsMeasureWallMsP50],
		seenMeasures[contract.AnalyticsMeasureWallMsP95],
		needHidden, currentTriggerInstances,
	)

	sqlRows, err := q.tx.Query(q.ctx(), querySQL, params...)
	if err != nil {
		return rep, fmt.Errorf("analytics_query: %w", err)
	}
	defer sqlRows.Close()

	rep.Rows = []contract.AnalyticsBucketRow{}
	rep.Totals = contract.AnalyticsTotals{
		Measures: map[string]contract.MeasuredNumber{},
		Cost:     []contract.CostFigure{},
	}
	var windowVisible int64
	for sqlRows.Next() {
		var isTotal bool
		var dimsRaw, statsRaw, costsRaw []byte
		var unknownCnt int64
		if err := sqlRows.Scan(&isTotal, &dimsRaw, &statsRaw, &costsRaw, &windowVisible, &unknownCnt); err != nil {
			return rep, err
		}
		var stats sqlMeasureStats
		if err := json.Unmarshal(statsRaw, &stats); err != nil {
			return rep, err
		}
		costFigs, err := decodeCostFigures(costsRaw)
		if err != nil {
			return rep, err
		}
		if !wantCost {
			costFigs = []contract.CostFigure{}
		}
		mMap := buildAnalyticsMeasureMap(stats, dedupMeasures)
		if isTotal {
			rep.Totals = contract.AnalyticsTotals{Measures: mMap, Cost: costFigs}
			rep.Unknown = unknownCnt
			if len(dims) == 0 && stats.Count > 0 {
				rep.Rows = append(rep.Rows, contract.AnalyticsBucketRow{
					Dimensions: map[string]string{},
					Measures:   mMap,
					Cost:       costFigs,
				})
			}
		} else {
			var dimVals []string
			if err := json.Unmarshal(dimsRaw, &dimVals); err != nil {
				return rep, err
			}
			dimMap := make(map[string]string, len(dims))
			for i, d := range dims {
				val := "unknown"
				if i < len(dimVals) && dimVals[i] != "" {
					val = dimVals[i]
				}
				dimMap[string(d)] = val
			}
			rep.Rows = append(rep.Rows, contract.AnalyticsBucketRow{
				Dimensions: dimMap,
				Measures:   mMap,
				Cost:       costFigs,
			})
		}
	}
	if err := sqlRows.Err(); err != nil {
		return rep, err
	}

	// Hidden: unfiltered count of leaf executions in [from, to) excluded by caller's RLS scope (CA-05).
	if q.person != nil && !fullAccess(q.person) {
		windowAll, err := q.db().AnalyticsWindowLeafCount(q.ctx(), db.AnalyticsWindowLeafCountParams{WinFrom: from, WinTo: to})
		if err != nil {
			return rep, err
		}
		if windowAll > windowVisible {
			rep.Hidden = windowAll - windowVisible
		}
	}

	return rep, nil
}

// ---- Shared ResourceSummary & ScopedResourceRollup SQL / Go Builders ----

type resourceLeafRow struct {
	Scope                 string                 `json:"-"`
	ScopeKey              string                 `json:"-"`
	ID                    string                 `json:"id"`
	Kind                  string                 `json:"kind"`
	State                 string                 `json:"state"`
	StartedMs             *int64                 `json:"started_ms"`
	EndedMs               *int64                 `json:"ended_ms"`
	HasTotals             bool                   `json:"has_totals"`
	BillingBasis          *string                `json:"billing_basis"`
	TokensInput           *int64                 `json:"tokens_input"`
	TokensInputBasis      contract.ResourceBasis `json:"tokens_input_basis"`
	TokensOutput          *int64                 `json:"tokens_output"`
	TokensOutputBasis     contract.ResourceBasis `json:"tokens_output_basis"`
	TokensCacheRead       *int64                 `json:"tokens_cache_read"`
	TokensCacheReadBasis  contract.ResourceBasis `json:"tokens_cache_read_basis"`
	TokensCacheWrite      *int64                 `json:"tokens_cache_write"`
	TokensCacheWriteBasis contract.ResourceBasis `json:"tokens_cache_write_basis"`
	TokensReasoning       *int64                 `json:"tokens_reasoning"`
	TokensReasoningBasis  contract.ResourceBasis `json:"tokens_reasoning_basis"`
	ApiMs                 *int64                 `json:"api_ms"`
	ApiMsBasis            contract.ResourceBasis `json:"api_ms_basis"`
	WallMs                *int64                 `json:"wall_ms"`
	WallMsBasis           contract.ResourceBasis `json:"wall_ms_basis"`
	ActiveMs              *int64                 `json:"active_ms"`
	ActiveMsBasis         contract.ResourceBasis `json:"active_ms_basis"`
	CpuMs                 *int64                 `json:"cpu_ms"`
	CpuMsBasis            contract.ResourceBasis `json:"cpu_ms_basis"`
	PeakMemoryBytes       *int64                 `json:"peak_memory_bytes"`
	PeakMemoryBytesBasis  contract.ResourceBasis `json:"peak_memory_bytes_basis"`
	TurnCount             int64                  `json:"turn_count"`
	ToolCallsRaw          json.RawMessage        `json:"tool_calls"`
	ToolCallsBasis        contract.ResourceBasis `json:"tool_calls_basis"`
	ToolConnection        *string                `json:"connection"`
	ToolName              *string                `json:"tool_name"`
	Credits               *float64               `json:"credits"`
	HasConnectionCost     bool                   `json:"has_conn_cost"`
	CostsRaw              json.RawMessage        `json:"leaf_costs"`
	Costs                 []contract.CostFigure  `json:"-"`
}

// summarizeResourceQuery summarizes the scoped leaves of one rollup (a lineage query of queries/analytics.sql) per
// scope and scope key ("scope\x00key"), reading each leaf once with its costs (AnalyticsLeafRows), so cost items are
// never counted twice across scopes.
func summarizeResourceQuery(q *Request, scopes, keys, leaves []string) (map[string]contract.ResourceSummary, error) {
	rows, err := q.db().AnalyticsLeafRows(q.ctx(), db.AnalyticsLeafRowsParams{Scopes: scopes, ScopeKeys: keys, LeafIds: leaves})
	if err != nil {
		return nil, err
	}
	grouped := map[string][]resourceLeafRow{}
	for _, row := range rows {
		var r resourceLeafRow
		if err := json.Unmarshal(row.Leaf, &r); err != nil {
			return nil, err
		}
		r.Scope, r.ScopeKey = row.Scope, row.ScopeKey
		r.Costs, err = decodeCostFigures(r.CostsRaw)
		if err != nil {
			return nil, err
		}
		k := r.Scope + "\x00" + r.ScopeKey
		grouped[k] = append(grouped[k], r)
	}
	out := make(map[string]contract.ResourceSummary, len(grouped))
	for k, ls := range grouped {
		out[k] = summarizeResourceLeaves(ls)
	}
	return out, nil
}

func emptyResourceSummary() contract.ResourceSummary {
	return contract.ResourceSummary{
		Executions:      0,
		Tokens:          contract.TokenBreakdown{Basis: contract.ResourceBasisUnavailable},
		Durations:       contract.DurationBreakdown{Basis: contract.ResourceBasisUnavailable, MeasuredCpuRuns: 0, TotalRuns: 0},
		PeakMemoryBytes: contract.MeasuredInt{Basis: contract.ResourceBasisUnavailable},
		Tools:           contract.ToolUsageSummary{Basis: contract.ResourceBasisUnavailable, ByTool: []contract.ToolUsageCount{}},
		Cost:            []contract.CostFigure{},
	}
}

func mergeCostFigures(leaves []resourceLeafRow) []contract.CostFigure {
	type groupKey struct {
		currency string
		basis    contract.ResourceBasis
	}
	type acc struct {
		value  float64
		prices map[string]int64
	}
	groups := map[groupKey]*acc{}
	var unpriced, unreported, partial int64 // partial: of runs and calls whose other usage has a figure
	for _, l := range leaves {
		known := slices.ContainsFunc(l.Costs, func(cf contract.CostFigure) bool { return cf.Value != nil })
		noAmount := l.Kind == "tool_run" && !l.HasConnectionCost && l.TokensInput == nil && l.TokensOutput == nil
		for _, cf := range l.Costs {
			if cf.Basis == contract.ResourceBasisUnavailable || cf.Currency == nil || cf.Value == nil {
				n := int64(1)
				if cf.Usages != nil {
					n = *cf.Usages
				}
				unpriced += n
				if noAmount || deref(cf.Reason) == unreportedCostReason {
					unreported += n
				} else if known {
					partial += n
				}
				continue
			}
			k := groupKey{*cf.Currency, cf.Basis}
			a := groups[k]
			if a == nil {
				a = &acc{prices: map[string]int64{}}
				groups[k] = a
			}
			a.value += *cf.Value
			for _, pr := range cf.Prices {
				a.prices[pr.Id] = pr.ObservedAt
			}
		}
	}
	out := make([]contract.CostFigure, 0, len(groups)+1)
	for k, a := range groups {
		v := a.value
		curr := k.currency
		prices := make([]contract.CostPriceRef, 0, len(a.prices))
		for id, obs := range a.prices {
			prices = append(prices, contract.CostPriceRef{Id: id, ObservedAt: obs})
		}
		sort.Slice(prices, func(i, j int) bool {
			if prices[i].Id != prices[j].Id {
				return prices[i].Id < prices[j].Id
			}
			return prices[i].ObservedAt < prices[j].ObservedAt
		})
		cf := contract.CostFigure{Value: &v, Currency: &curr, Basis: k.basis, Prices: prices}
		if k.basis == contract.ResourceBasisSubscription {
			cf.Note = ptr(subscriptionCostNote)
		}
		out = append(out, cf)
	}
	if unpriced > 0 {
		reason := unavailableCostReason
		switch unpriced {
		case unreported:
			reason = unreportedCostReason
		case partial:
			reason = lowerBoundCostReason
		}
		out = append(out, contract.CostFigure{
			Value:  nil,
			Basis:  contract.ResourceBasisUnavailable,
			Reason: &reason,
			Usages: ptr(unpriced),
		})
	}
	sortCostFigures(out)
	return out
}

// tokenSums adds the tokens of runs and calls of one kind of payment.
type tokenSums struct {
	input, output, cacheRead, cacheWrite, reasoning *int64
	inputs, outputs, expected                       int
	bases                                           []contract.ResourceBasis
}

func (s *tokenSums) add(l resourceLeafRow) {
	s.expected++
	for _, c := range []struct {
		sum   **int64
		n     *int64
		basis contract.ResourceBasis
	}{{&s.input, l.TokensInput, l.TokensInputBasis}, {&s.output, l.TokensOutput, l.TokensOutputBasis},
		{&s.cacheRead, l.TokensCacheRead, l.TokensCacheReadBasis}, {&s.cacheWrite, l.TokensCacheWrite, l.TokensCacheWriteBasis}} {
		if c.n != nil {
			*c.sum = ptr(int64OrZero(*c.sum) + *c.n)
			s.bases = append(s.bases, c.basis)
		}
	}
	if l.TokensInput != nil {
		s.inputs++
	}
	if l.TokensOutput != nil {
		s.outputs++
	}
	if l.TokensReasoning != nil {
		s.reasoning = ptr(int64OrZero(s.reasoning) + *l.TokensReasoning)
	}
}

func (s *tokenSums) breakdown() contract.TokenBreakdown {
	out := contract.TokenBreakdown{Input: s.input, Output: s.output, CacheRead: s.cacheRead, CacheWrite: s.cacheWrite, Reasoning: s.reasoning,
		Basis: contract.ResourceBasisUnavailable}
	if len(s.bases) > 0 {
		out.Total = ptr(int64OrZero(s.input) + int64OrZero(s.output) + int64OrZero(s.cacheRead) + int64OrZero(s.cacheWrite))
	}
	if s.expected > 0 && s.inputs == s.expected && s.outputs == s.expected {
		out.Basis = weakestBasis(s.bases...)
	}
	return out
}

func summarizeResourceLeaves(leaves []resourceLeafRow) contract.ResourceSummary {
	if len(leaves) == 0 {
		return emptyResourceSummary()
	}
	out := emptyResourceSummary()
	out.Executions = int64(len(leaves))

	// Tokens (agent_run / child_agent rows determine token basis so gateway tool_runs don't downgrade).
	// Tokens paid per use stand apart: they are never added to a subscription's.
	var tokens, paidTokens tokenSums
	var apiSum, apiHave int64

	// Durations & compute.
	var wallSum, activeSum, cpuSum int64
	var wallHave, activeHave, cpuHave, procRuns int64
	var minStart, maxEnd *int64
	var wallBases []contract.ResourceBasis

	// Peak memory.
	var maxMem *int64
	var memHave int64
	var memBases []contract.ResourceBasis

	// Credits.
	var creditsSum float64
	var creditsHave int64

	// Tools.
	type toolKey struct{ conn, name string }
	type toolStat struct{ calls, errors int64 }
	toolStats := map[toolKey]*toolStat{}
	var totalCalls, failedCalls, turns, otherCalls, toolMeasured, toolExpected int64
	var toolBases []contract.ResourceBasis

	for _, l := range leaves {
		if l.StartedMs != nil && (minStart == nil || *l.StartedMs < *minStart) {
			v := *l.StartedMs
			minStart = &v
		}
		if l.EndedMs != nil && (maxEnd == nil || *l.EndedMs > *maxEnd) {
			v := *l.EndedMs
			maxEnd = &v
		}

		isTokActor := l.Kind == "agent_run" || l.Kind == "child_agent" || l.TokensInput != nil || l.TokensOutput != nil
		if isTokActor {
			// A run that never started has no tokens of either kind: it stays a gap in the first group. A call is paid unless its key is marked as a subscription.
			if l.Kind == "tool_run" && deref(l.BillingBasis) != "subscription" || deref(l.BillingBasis) == "metered" && (l.TokensInput != nil || l.TokensOutput != nil) {
				paidTokens.add(l)
			} else {
				tokens.add(l)
			}
		}
		if l.ApiMs != nil {
			apiSum += *l.ApiMs
			apiHave++
		}
		if l.WallMs != nil {
			wallSum += *l.WallMs
			wallHave++
			wallBases = append(wallBases, l.WallMsBasis)
		} else {
			wallBases = append(wallBases, contract.ResourceBasisUnavailable)
		}
		if l.ActiveMs != nil {
			activeSum += *l.ActiveMs
			activeHave++
		}
		if l.Kind != "tool_run" {
			procRuns++
			if l.CpuMs != nil {
				cpuSum += *l.CpuMs
				cpuHave++
			}
			if l.PeakMemoryBytes != nil {
				if maxMem == nil || *l.PeakMemoryBytes > *maxMem {
					v := *l.PeakMemoryBytes
					maxMem = &v
				}
				memHave++
				memBases = append(memBases, l.PeakMemoryBytesBasis)
			} else {
				memBases = append(memBases, contract.ResourceBasisUnavailable)
			}
		}

		if l.Credits != nil {
			creditsSum += *l.Credits
			creditsHave++
		}

		turns += l.TurnCount
		if l.Kind == "tool_run" {
			toolExpected++
			toolMeasured++
			b := l.ToolCallsBasis
			if b == "" || b == contract.ResourceBasisUnavailable {
				b = contract.ResourceBasisMeasured
			}
			toolBases = append(toolBases, b)
			conn := deref(l.ToolConnection)
			name := deref(l.ToolName)
			if name == "" {
				name = "tool_run"
			}
			tk := toolKey{conn, name}
			ts := toolStats[tk]
			if ts == nil {
				ts = &toolStat{}
				toolStats[tk] = ts
			}
			ts.calls++
			totalCalls++
			if l.State == "failed" || l.State == "cancelled" {
				ts.errors++
				failedCalls++
			}
		} else if l.Kind == "agent_run" || l.Kind == "child_agent" {
			toolExpected++
			if len(l.ToolCallsRaw) > 0 && string(l.ToolCallsRaw) != "null" {
				var tc struct {
					ByTool map[string]struct {
						Calls  int64 `json:"calls"`
						Errors int64 `json:"errors"`
					} `json:"byTool"`
					Other *struct {
						Calls  int64 `json:"calls"`
						Errors int64 `json:"errors"`
					} `json:"other"`
				}
				if err := json.Unmarshal(l.ToolCallsRaw, &tc); err == nil {
					toolMeasured++
					b := l.ToolCallsBasis
					if b == "" {
						b = contract.ResourceBasisUnavailable
					}
					toolBases = append(toolBases, b)
					for name, c := range tc.ByTool {
						tk := toolKey{name: name}
						ts := toolStats[tk]
						if ts == nil {
							ts = &toolStat{}
							toolStats[tk] = ts
						}
						ts.calls += c.Calls
						ts.errors += c.Errors
						totalCalls += c.Calls
						failedCalls += c.Errors
					}
					if tc.Other != nil {
						otherCalls += tc.Other.Calls
						totalCalls += tc.Other.Calls
						failedCalls += tc.Other.Errors
					}
				}
			}
		}
	}

	// Token breakdown.
	out.Tokens = tokens.breakdown()
	if paid := paidTokens.breakdown(); paidTokens.expected > 0 && tokens.expected == 0 {
		out.Tokens = paid
	} else if paid.Total != nil {
		out.PaidTokens = &paid
	}
	if apiHave > 0 {
		out.Durations.ApiMs = &apiSum
	}
	// Durations.
	out.Durations.TotalRuns = procRuns
	out.Durations.MeasuredCpuRuns = cpuHave
	if minStart != nil && maxEnd != nil && *maxEnd >= *minStart {
		el := *maxEnd - *minStart
		out.Durations.ElapsedMs = &el
	}
	if wallHave > 0 {
		out.Durations.ExecutionWallMs = &wallSum
	}
	if activeHave > 0 {
		out.Durations.ActiveMs = &activeSum
	}
	if cpuHave > 0 {
		out.Durations.CpuMs = &cpuSum
	}
	if wallHave > 0 && wallHave == int64(len(leaves)) {
		out.Durations.Basis = weakestBasis(wallBases...)
	} else {
		out.Durations.Basis = contract.ResourceBasisUnavailable
	}

	// Peak memory.
	if maxMem != nil {
		b := contract.ResourceBasisUnavailable
		if memHave == procRuns {
			b = weakestBasis(memBases...)
		}
		var partial *string
		if memHave < procRuns {
			partial = ptr(fmt.Sprintf("%d of %d measured", memHave, procRuns))
		}
		out.PeakMemoryBytes = contract.MeasuredInt{Value: maxMem, Basis: b, Partial: partial}
	}

	// Credits.
	if creditsHave > 0 {
		out.Credits = &creditsSum
	}

	// Tools summary (failed calls for tool_run added accurately via SQL rollup helper when needed; see summarizeResourceLeavesSQL below).
	toolEntries := make([]contract.ToolUsageCount, 0, len(toolStats))
	for tk, ts := range toolStats {
		var cPtr *string
		if tk.conn != "" {
			c := tk.conn
			cPtr = &c
		}
		toolEntries = append(toolEntries, contract.ToolUsageCount{
			Name:       tk.name,
			Connection: cPtr,
			Calls:      ts.calls,
			Errors:     ts.errors,
		})
	}
	sort.Slice(toolEntries, func(i, j int) bool {
		if toolEntries[i].Errors != toolEntries[j].Errors {
			return toolEntries[i].Errors > toolEntries[j].Errors
		}
		if toolEntries[i].Calls != toolEntries[j].Calls {
			return toolEntries[i].Calls > toolEntries[j].Calls
		}
		if toolEntries[i].Name != toolEntries[j].Name {
			return toolEntries[i].Name < toolEntries[j].Name
		}
		return deref(toolEntries[i].Connection) < deref(toolEntries[j].Connection)
	})
	if len(toolEntries) > 20 {
		for _, extra := range toolEntries[20:] {
			otherCalls += extra.Calls
		}
		toolEntries = toolEntries[:20]
	}
	if otherCalls > 0 {
		out.Tools.Other = &otherCalls
	}
	out.Tools.ByTool = toolEntries
	out.Tools.TotalCalls = totalCalls
	out.Tools.FailedCalls = failedCalls
	out.Tools.Turns = turns
	if toolExpected > 0 && toolMeasured == toolExpected && len(toolBases) > 0 {
		out.Tools.Basis = weakestBasis(toolBases...)
	}

	out.Cost = mergeCostFigures(leaves)
	return out
}

// resourceLineageQuery suppresses JIT only while computing a resource lineage (and for walkingIndex, planner.go).
// On error, the enclosing transaction rolls back its LOCAL setting; do not
// send a restore query into a canceled or aborted transaction.
func resourceLineageQuery[T any](q *Request, run func() (T, error)) (out T, err error) {
	d := q.db()
	previous, err := d.AnalyticsJIT(q.ctx())
	if err != nil {
		return out, err
	}
	if previous == "off" {
		return run()
	}
	if err = d.AnalyticsSetJIT(q.ctx(), "off"); err != nil {
		return out, err
	}
	if out, err = run(); err != nil {
		return out, err
	}
	return out, d.AnalyticsSetJIT(q.ctx(), previous)
}

func taskResourceRollup(q *Request, taskID string) (contract.ScopedResourceRollup, error) {
	return resourceLineageQuery(q, func() (contract.ScopedResourceRollup, error) { return taskResourceRollupQuery(q, taskID) })
}

func taskResourceRollupQuery(q *Request, taskID string) (contract.ScopedResourceRollup, error) {
	out := contract.ScopedResourceRollup{
		Own:          emptyResourceSummary(),
		Delegated:    emptyResourceSummary(),
		Spawned:      emptyResourceSummary(),
		Total:        emptyResourceSummary(),
		SpawnedTasks: []contract.SpawnedTaskRef{},
	}

	rows, err := q.db().AnalyticsTaskLineage(q.ctx(), db.AnalyticsTaskLineageParams{RowIds: []string{taskID}})
	if err != nil || len(rows) == 0 {
		return out, err
	}
	lineage := rows[0]
	summaries, err := summarizeResourceQuery(q, lineage.Scopes, lineage.ScopeKeys, lineage.LeafIds)
	if err != nil {
		return out, err
	}
	if s, ok := summaries["own\x00"]; ok {
		out.Own = s
	}
	if s, ok := summaries["delegated\x00"]; ok {
		out.Delegated = s
	}
	if s, ok := summaries["spawned\x00"]; ok {
		out.Spawned = s
	}
	if s, ok := summaries["total\x00"]; ok {
		out.Total = s
	}

	// The visible spawned tasks in order.
	if err := spawnedTasks(&out, lineage.SpawnedTasks, summaries); err != nil {
		return out, err
	}

	// Hidden direct lineage count under RLS (CA-05): compare visible vs total downstream leaf delegations + spawned tasks via SECURITY DEFINER helper.
	if q.person != nil && !fullAccess(q.person) {
		if out.Hidden, err = q.db().AnalyticsTaskHiddenLineage(q.ctx(), taskID); err != nil {
			return out, err
		}
	}

	return out, nil
}

func sessionResourceRollup(q *Request, sessionID string) (contract.ScopedResourceRollup, error) {
	return resourceLineageQuery(q, func() (contract.ScopedResourceRollup, error) { return sessionResourceRollupQuery(q, sessionID) })
}

// sessionSpawnedTasks: the visible tasks a session spawned, in order, without their resources (the context panel):
// pricing every run of the lineage for a list of names was most of session_view's time.
func sessionSpawnedTasks(q *Request, sessionID string) ([]contract.SpawnedTaskRef, error) {
	return resourceLineageQuery(q, func() ([]contract.SpawnedTaskRef, error) {
		var tasks []contract.SpawnedTaskRef
		raw, err := q.db().AnalyticsSessionSpawnedTasks(q.ctx(), sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return tasks, json.Unmarshal(raw, &tasks)
	})
}

func sessionResourceRollupQuery(q *Request, sessionID string) (contract.ScopedResourceRollup, error) {
	out := contract.ScopedResourceRollup{
		Own:          emptyResourceSummary(),
		Delegated:    emptyResourceSummary(),
		Spawned:      emptyResourceSummary(),
		Total:        emptyResourceSummary(),
		SpawnedTasks: []contract.SpawnedTaskRef{},
	}

	rows, err := q.db().AnalyticsSessionLineage(q.ctx(), db.AnalyticsSessionLineageParams{RowIds: []string{sessionID}})
	if err != nil || len(rows) == 0 {
		return out, err
	}
	lineage := rows[0]
	summaries, err := summarizeResourceQuery(q, lineage.Scopes, lineage.ScopeKeys, lineage.LeafIds)
	if err != nil {
		return out, err
	}
	if s, ok := summaries["own\x00"]; ok {
		out.Own = s
	}
	if s, ok := summaries["delegated\x00"]; ok {
		out.Delegated = s
	}
	if s, ok := summaries["spawned\x00"]; ok {
		out.Spawned = s
	}
	if s, ok := summaries["total\x00"]; ok {
		out.Total = s
	}

	// The visible spawned tasks in order.
	if err := spawnedTasks(&out, lineage.SpawnedTasks, summaries); err != nil {
		return out, err
	}

	if q.person != nil && !fullAccess(q.person) {
		if out.Hidden, err = q.db().AnalyticsSessionHiddenLineage(q.ctx(), sessionID); err != nil {
			return out, err
		}
	}

	return out, nil
}

// boundaryResourcesMap returns ResourceSummary per boundary execution id (including its direct tool_run children).
func boundaryResourcesMap(q *Request, ids []string) (map[string]contract.ResourceSummary, error) {
	if len(ids) == 0 {
		return map[string]contract.ResourceSummary{}, nil
	}
	lineage, err := q.db().AnalyticsBoundaryLineage(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	raw, err := summarizeResourceQuery(q, lineage.Scopes, lineage.ScopeKeys, lineage.LeafIds)
	if err != nil {
		return nil, err
	}
	out := make(map[string]contract.ResourceSummary, len(ids))
	const prefix = "boundary\x00"
	for k, v := range raw {
		if strings.HasPrefix(k, prefix) {
			out[strings.TrimPrefix(k, prefix)] = v
		}
	}
	return out, nil
}

// definitionUsageResources computes ResourceSummary overall per definition ID and per (id, revision)
// across non-draft pinned executions in the last `days`, resolving container descendants to leaves without double-counting.
// definitionUsageResources materializes visible child/parent edges once. An OR
// join inside the recursive term rescans every execution for every tree row and
// spills wide session rows; the narrow edge relation preserves all four links.
// only, when not nil, keeps the definitions of those ids (catalogue methods' pipelines).
func definitionUsageResources(q *Request, kind, id string, only []string, days int64) (map[string]contract.ResourceSummary, map[string]map[int64]contract.ResourceSummary, error) {
	pin := map[string]string{"kind": kind}
	if id != "" {
		pin["id"] = id
	}
	lineage, err := q.db().AnalyticsDefinitionLineage(q.ctx(), db.AnalyticsDefinitionLineageParams{Pin: jsonBytes([]map[string]string{pin}), Kind: kind, ID: id, DefIds: only, Days: int32(days)})
	if err != nil {
		return nil, nil, err
	}
	raw, err := summarizeResourceQuery(q, lineage.Scopes, lineage.ScopeKeys, lineage.LeafIds)
	if err != nil {
		return nil, nil, err
	}
	tot := map[string]contract.ResourceSummary{}
	byRev := map[string]map[int64]contract.ResourceSummary{}
	for k, v := range raw {
		if strings.HasPrefix(k, "total\x00") {
			tot[strings.TrimPrefix(k, "total\x00")] = v
		} else if strings.HasPrefix(k, "rev\x00") {
			rest := strings.TrimPrefix(k, "rev\x00")
			idx := strings.LastIndex(rest, ":")
			if idx > 0 {
				did := rest[:idx]
				revNum, convErr := strconv.ParseInt(rest[idx+1:], 10, 64)
				if convErr == nil {
					if byRev[did] == nil {
						byRev[did] = map[int64]contract.ResourceSummary{}
					}
					byRev[did][revNum] = v
				}
			}
		}
	}
	return tot, byRev, nil
}

// projectResources summarizes all visible leaf executions belonging to projectID: its work, without Fleet's own
// background calls (system_actor). When the prepared project resource summary is ready, read it directly instead of
// scanning full execution history so large projects stay within bounded read latency.
func projectResources(q *Request, projectID string) (contract.ResourceSummary, error) {
	if projectID == "" {
		return emptyResourceSummary(), nil
	}
	if res, ok, err := preparedProjectResources(q, projectID); err != nil {
		return emptyResourceSummary(), err
	} else if ok {
		return res, nil
	}
	lineage, err := q.db().AnalyticsProjectLineage(q.ctx(), projectID)
	if err != nil {
		return emptyResourceSummary(), err
	}
	raw, err := summarizeResourceQuery(q, lineage.Scopes, lineage.ScopeKeys, lineage.LeafIds)
	if err != nil {
		return emptyResourceSummary(), err
	}
	if s, ok := raw["project\x00"]; ok {
		return s, nil
	}
	return emptyResourceSummary(), nil
}

// preparedProjectResources assembles a contract.ResourceSummary from the ready prepared projection under ordinary
// project RLS when FLEET_RESOURCE_READS is enabled and no execution departure from projectID is pending. Returns
// ok=false when prepared reads are disabled, no ready prepared projection exists, or a departure is pending so the
// caller falls back to the legacy source-ownership history query.
func preparedProjectResources(q *Request, projectID string) (contract.ResourceSummary, bool, error) {
	if !resourceReadsEnabled {
		return emptyResourceSummary(), false, nil
	}
	d := q.db()
	s, err := d.ResourcePrepared(q.ctx(), projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return emptyResourceSummary(), false, nil
	}
	if err != nil {
		return emptyResourceSummary(), false, err
	}
	if !s.Ready {
		return emptyResourceSummary(), false, nil
	}
	hasDeparture, err := unscoped(q, func() (bool, error) {
		vis, err := d.TxVisibility(q.ctx())
		if err != nil {
			return false, err
		}
		if err := d.TxShowDeleted(q.ctx(), "on"); err != nil {
			return false, err
		}
		dep, qerr := d.ResourcePreparedHasPendingDeparture(q.ctx(), projectID)
		if rerr := d.TxShowDeleted(q.ctx(), vis.Deleted); rerr != nil && qerr == nil {
			qerr = rerr
		}
		return dep, qerr
	})
	if err != nil {
		return emptyResourceSummary(), false, err
	}
	if hasDeparture {
		return emptyResourceSummary(), false, nil
	}
	var h contract.PreparedHeaderV1
	if err := json.Unmarshal(s.Header, &h); err != nil {
		return emptyResourceSummary(), false, err
	}
	out := emptyResourceSummary()
	out.Executions = h.Executions
	out.Credits = h.Credits
	out.Tokens = h.Tokens
	out.Durations = h.Durations
	out.PeakMemoryBytes = h.PeakMemoryBytes
	out.Tools.Basis = h.Tools.Basis
	out.Tools.Turns = h.Tools.Turns
	out.Tools.TotalCalls = h.Tools.TotalCalls
	out.Tools.FailedCalls = h.Tools.FailedCalls

	var otherCalls int64
	if h.Tools.Other != nil {
		otherCalls = *h.Tools.Other
	}
	tools, err := d.ResourcePreparedToolsTop(q.ctx(), projectID)
	if err != nil {
		return emptyResourceSummary(), false, err
	}
	for _, row := range tools {
		if row.IsOverflow {
			otherCalls += row.Calls
			continue
		}
		var conn *string
		if row.Connection != "" {
			c := row.Connection
			conn = &c
		}
		out.Tools.ByTool = append(out.Tools.ByTool, contract.ToolUsageCount{
			Name:       row.Name,
			Connection: conn,
			Calls:      row.Calls,
			Errors:     row.Errors,
		})
	}
	if otherCalls > 0 {
		out.Tools.Other = &otherCalls
	}

	costs, err := d.ResourcePreparedCosts(q.ctx(), projectID)
	if err != nil {
		return emptyResourceSummary(), false, err
	}
	refs, err := d.ResourcePreparedPriceRefs(q.ctx(), projectID)
	if err != nil {
		return emptyResourceSummary(), false, err
	}
	type costGroupKey struct{ currency, basis string }
	pricesByGroup := make(map[costGroupKey][]contract.CostPriceRef, len(costs))
	for _, r := range refs {
		k := costGroupKey{r.Currency, r.Basis}
		pricesByGroup[k] = append(pricesByGroup[k], contract.CostPriceRef{Id: r.PriceID, ObservedAt: r.ObservedAt})
	}
	for _, c := range costs {
		basis := contract.ResourceBasis(c.Basis)
		if basis == contract.ResourceBasisUnavailable || c.Currency == "" || !c.HasValue {
			usages := c.Usages
			out.Cost = append(out.Cost, contract.CostFigure{
				Value:  nil,
				Basis:  contract.ResourceBasisUnavailable,
				Reason: ptr(unavailableCostReason),
				Usages: ptr(usages),
			})
			continue
		}
		v := c.Value
		curr := c.Currency
		prices := pricesByGroup[costGroupKey{c.Currency, c.Basis}]
		if prices == nil {
			prices = []contract.CostPriceRef{}
		}
		cf := contract.CostFigure{Value: &v, Currency: &curr, Basis: basis, Prices: prices}
		if basis == contract.ResourceBasisSubscription {
			cf.Note = ptr(subscriptionCostNote)
		}
		out.Cost = append(out.Cost, cf)
	}
	sortCostFigures(out.Cost)
	return out, true, nil
}

// spawnedTasks sets the rollup's spawned tasks (a lineage query's jsonb array, in order) with their resources.
func spawnedTasks(out *contract.ScopedResourceRollup, raw []byte, summaries map[string]contract.ResourceSummary) error {
	var tasks []contract.SpawnedTaskRef
	if err := json.Unmarshal(raw, &tasks); err != nil {
		return err
	}
	for _, st := range tasks {
		if s, ok := summaries["spawned_task\x00"+st.TaskId]; ok {
			st.Resources = s
		} else {
			st.Resources = emptyResourceSummary()
		}
		out.SpawnedTasks = append(out.SpawnedTasks, st)
	}
	return nil
}

// spendDimension maps a spend_summary breakdown key to the analytics_query dimension it aggregates over.
func spendDimension(by contract.SpendGroupBy) (contract.AnalyticsDimension, error) {
	switch by {
	case contract.SpendGroupByPurpose:
		return contract.AnalyticsDimensionPurpose, nil
	case contract.SpendGroupByProject:
		return contract.AnalyticsDimensionProject, nil
	case contract.SpendGroupByCategory:
		return contract.AnalyticsDimensionCategory, nil
	case contract.SpendGroupByProfile:
		return contract.AnalyticsDimensionProfileId, nil
	case contract.SpendGroupByModel:
		return contract.AnalyticsDimensionModel, nil
	case contract.SpendGroupByHost:
		return contract.AnalyticsDimensionHost, nil
	case contract.SpendGroupByBot:
		return contract.AnalyticsDimensionBot, nil
	case contract.SpendGroupByDay:
		return contract.AnalyticsDimensionDay, nil
	}
	return "", fail(400, "Unknown spend group by: "+string(by))
}

type spendCostKey struct {
	currency string
	basis    contract.ResourceBasis
}

type spendCostVal struct {
	value  float64
	prices map[contract.CostPriceRef]struct{}
}

type spendBucketAcc struct {
	runs         int64
	failed       int64
	tin          float64
	tinHave      int64
	tinSub       int64
	tinEst       int64
	tinExp       int64
	tout         float64
	toutHave     int64
	toutSub      int64
	toutEst      int64
	toutExp      int64
	activeMs     float64
	activeHave   int64
	wallFallback int64
	costs        map[spendCostKey]*spendCostVal
	unpriced     int64
}

func newSpendBucketAcc() *spendBucketAcc {
	return &spendBucketAcc{costs: map[spendCostKey]*spendCostVal{}}
}

func (a *spendBucketAcc) add(row db.AnalyticsSpendSummaryRow) error {
	a.runs += row.Runs
	a.failed += row.Failed
	a.tin += row.Tin
	a.tinHave += row.TinHave
	a.tinSub += row.TinSub
	a.tinEst += row.TinEst
	a.tinExp += row.TinExp
	a.tout += row.Tout
	a.toutHave += row.ToutHave
	a.toutSub += row.ToutSub
	a.toutEst += row.ToutEst
	a.toutExp += row.ToutExp
	a.activeMs += row.ActiveMs
	a.activeHave += row.ActiveHave
	a.wallFallback += row.WallFallback
	a.unpriced += row.Unpriced
	if row.CostCurrency != "" && row.CostBasis != "" {
		k := spendCostKey{currency: row.CostCurrency, basis: contract.ResourceBasis(row.CostBasis)}
		cv := a.costs[k]
		if cv == nil {
			cv = &spendCostVal{prices: map[contract.CostPriceRef]struct{}{}}
			a.costs[k] = cv
		}
		cv.value += row.CostVal
		if row.CostPriceRefs != "" {
			var refs []contract.CostPriceRef
			if err := json.Unmarshal([]byte(row.CostPriceRefs), &refs); err != nil {
				return err
			}
			for _, ref := range refs {
				cv.prices[ref] = struct{}{}
			}
		}
	}
	return nil
}

func (a *spendBucketAcc) costFigures() []contract.CostFigure {
	out := make([]contract.CostFigure, 0, len(a.costs)+1)
	for k, cv := range a.costs {
		v := cv.value
		curr := k.currency
		prices := make([]contract.CostPriceRef, 0, len(cv.prices))
		for ref := range cv.prices {
			prices = append(prices, ref)
		}
		sort.Slice(prices, func(i, j int) bool {
			if prices[i].Id != prices[j].Id {
				return prices[i].Id < prices[j].Id
			}
			return prices[i].ObservedAt < prices[j].ObservedAt
		})
		cf := contract.CostFigure{
			Value:    &v,
			Currency: &curr,
			Basis:    k.basis,
			Prices:   prices,
		}
		if k.basis == contract.ResourceBasisSubscription {
			cf.Note = ptr(subscriptionCostNote)
		}
		out = append(out, cf)
	}
	if a.unpriced > 0 {
		out = append(out, contract.CostFigure{
			Value:  nil,
			Basis:  contract.ResourceBasisUnavailable,
			Reason: ptr(unavailableCostReason),
			Usages: ptr(a.unpriced),
		})
	}
	sortCostFigures(out)
	return out
}

func (a *spendBucketAcc) tokensInt() int64 {
	var total int64
	if a.tinHave > 0 {
		total += int64(math.Round(a.tin))
	}
	if a.toutHave > 0 {
		total += int64(math.Round(a.tout))
	}
	return total
}

func (a *spendBucketAcc) duration() *float64 {
	if a.activeHave == 0 {
		return nil
	}
	return &a.activeMs
}

const spendCoordinatorKey = "@coordinator"

// costUsdAndUnpriced: the known USD of the figures, paid and subscription list value apart.
func costUsdAndUnpriced(cost []contract.CostFigure) (contract.SpendMoney, int64) {
	var usd contract.SpendMoney
	var unpriced int64
	for _, c := range cost {
		if c.Basis == contract.ResourceBasisUnavailable {
			if c.Usages != nil {
				unpriced += *c.Usages
			} else {
				unpriced++
			}
			continue
		}
		if c.Currency != nil && *c.Currency == "USD" && c.Value != nil {
			usd = *addSpend(&usd, spendMoneyOf(string(c.Basis), *c.Value))
		}
	}
	return usd, unpriced
}

func spendRowsFromAcc(buckets map[string]*spendBucketAcc, totalsSubscription float64) []contract.SpendRow {
	out := make([]contract.SpendRow, 0, len(buckets))
	for key, a := range buckets {
		cost := a.costFigures()
		usd, unpriced := costUsdAndUnpriced(cost)
		sr := contract.SpendRow{
			Key:      key,
			Label:    key,
			Runs:     a.runs,
			Failed:   a.failed,
			Tokens:   a.tokensInt(),
			ActiveMs: a.duration(),
			Cost:     cost,
			Unpriced: unpriced,
		}
		if key == spendCoordinatorKey {
			sr.Label = "Coordinator"
		}
		// share divides subscription value only: a paid figure is never added to it.
		if totalsSubscription > 0 && usd.SubscriptionUsd > 0 {
			s := usd.SubscriptionUsd / totalsSubscription
			sr.Share = &s
		}
		out = append(out, sr)
	}
	sort.Slice(out, func(i, j int) bool {
		ui, _ := costUsdAndUnpriced(out[i].Cost)
		uj, _ := costUsdAndUnpriced(out[j].Cost)
		// Most first by the larger of the two figures: they are never added into one.
		if a, b := max(ui.BilledUsd, ui.SubscriptionUsd), max(uj.BilledUsd, uj.SubscriptionUsd); a != b {
			return a > b
		}
		if out[i].Runs != out[j].Runs {
			return out[i].Runs > out[j].Runs
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// spendSummary returns spend breakdown for the requested dimension, always accompanied by purpose totals and
// completed-task efficiency ("what it bought") in a single rollup-backed pass.
func spendSummary(q *Request, r *contract.SpendSummaryRequest) (contract.SpendSummaryReply, error) {
	scope, err := analyticsFocusScope(q, nil, r.ExcludeProjectIds)
	if err != nil {
		return contract.SpendSummaryReply{}, err
	}
	r.ExcludeProjectIds = scope.ExcludeProjectIds
	return spendSummaryOutcome(q, r, true)
}

// spendSummaryOutcome: outcome=false skips the delivered-task projection (execution join, task lookups) for callers
// that read only Rows/Totals/ByPurpose (runners); Bought is then left empty.
func spendSummaryOutcome(q *Request, r *contract.SpendSummaryRequest, outcome bool) (contract.SpendSummaryReply, error) {
	return spendSummaryRead(q, r, outcome, false)
}

// spendSummaryRead: skipReceipts leaves the compact tool receipts out of the rows and totals. They carry no tokens and
// no cost, so only a caller that shows neither their count nor their active time (the runners' spend) sets it.
func spendSummaryRead(q *Request, r *contract.SpendSummaryRequest, outcome, skipReceipts bool) (out contract.SpendSummaryReply, err error) {
	ctx := q.ctx()
	var handler *obs.Span
	if obs.From(ctx) != nil {
		ctx, handler = obs.Start(ctx, "spend_summary.handler", obs.KindInternal)
		defer func() { handler.End(err) }()
	}
	if _, err := spendDimension(r.By); err != nil {
		return out, err
	}
	from, err := parseAnalyticsBound(r.Window.From)
	if err != nil {
		return out, err
	}
	to, err := parseAnalyticsBound(r.Window.To)
	if err != nil {
		return out, err
	}
	var overview *contract.SpendOverview
	now := time.Now().UTC()
	if r.IncludeOverview != nil && *r.IncludeOverview {
		restart := time.UnixMilli(processStarted).UTC()
		if r.SinceRestart != nil && *r.SinceRestart {
			from, to = restart, now
		} else if r.CalendarDays != nil {
			days := *r.CalendarDays
			if days != 1 && days != 7 && days != 30 && days != 90 {
				return out, fail(400, "Invalid Spend calendar period")
			}
			from, to = now.Truncate(24*time.Hour).AddDate(0, 0, 1-int(days)), now
		} else if from.Before(now) && to.After(now) {
			to = now
		}
		overview = &contract.SpendOverview{
			From: from.Format(time.RFC3339Nano), To: to.Format(time.RFC3339Nano),
			RestartAt: restart.Format(time.RFC3339Nano), Items: []contract.SpendTopItem{},
		}
	}
	if !from.Before(to) {
		return out, fail(400, "window.from must be before window.to")
	}
	if r.ProjectId != nil && *r.ProjectId == "" {
		return out, fail(400, "Invalid projectId")
	}
	if slices.Contains(r.ProjectIds, "") {
		return out, fail(400, "projectIds: an empty id; '-' is work outside projects")
	}
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return out, err
	}
	projIDs, projNull := projectSplit(r.ProjectIds)
	exclIDs, exclNull := projectSplit(r.ExcludeProjectIds)

	sysMode := "exclude"
	if r.System != nil {
		switch *r.System {
		case contract.SystemActivityInclude:
			sysMode = "include"
		case contract.SystemActivityOnly:
			sysMode = "only"
		}
	}

	var summary *obs.Span
	if handler != nil {
		_, summary = obs.Start(ctx, "spend_summary.summary-query", obs.KindInternal)
	}
	params := db.AnalyticsSpendSummaryParams{
		WinFrom:         from,
		WinTo:           to,
		ProjectID:       r.ProjectId,
		ProjectIds:      projIDs,
		ProjectIdsNull:  projNull,
		ExcludeIds:      exclIDs,
		ExcludeNull:     exclNull,
		SystemMode:      sysMode,
		GroupBy:         string(r.By),
		IncludeDaily:    overview != nil || (r.IncludeDaily != nil && *r.IncludeDaily),
		IncludeOverview: overview != nil,
		IncludeOutcome:  outcome || overview != nil,
		SkipReceipts:    skipReceipts,
	}
	summaryRows, err := q.db().AnalyticsSpendSummary(q.ctx(), params)
	summary.End(err)
	if err != nil {
		return out, fmt.Errorf("spend_summary: %w", err)
	}

	var catByProfile map[string]string
	if r.By == contract.SpendGroupByCategory || overview != nil {
		catRows, err := q.db().AnalyticsAgentCategories(q.ctx())
		if err != nil {
			return out, err
		}
		catByProfile = make(map[string]string, len(catRows))
		for _, cr := range catRows {
			if cr.Category != "" {
				catByProfile[cr.ID] = cr.Category
			}
		}
	}

	var activity *contract.SpendOverviewActivity
	daily := map[string]*contract.SpendOverviewDay{}
	if params.IncludeDaily {
		activity = &contract.SpendOverviewActivity{Days: []contract.SpendOverviewDay{}}
	}

	dayFor := func(key string) *contract.SpendOverviewDay {
		if daily[key] == nil {
			daily[key] = &contract.SpendOverviewDay{Key: key}
		}
		return daily[key]
	}
	totalAcc := newSpendBucketAcc()
	byDim := map[string]*spendBucketAcc{}
	byPurposeAcc := map[string]*spendBucketAcc{}
	taskByProjAcc := map[string]*spendBucketAcc{}

	getAcc := func(m map[string]*spendBucketAcc, k string) *spendBucketAcc {
		a := m[k]
		if a == nil {
			a = newSpendBucketAcc()
			m[k] = a
		}
		return a
	}

	var details spendOverviewDetails
	for _, row := range summaryRows {
		if len(row.Overview) > 0 {
			if err := json.Unmarshal(row.Overview, &details); err != nil {
				return out, err
			}
		}
		if activity != nil {
			activity.AgentRuns += row.AgentRuns
			activity.ToolCalls += row.ToolCalls
			day := dayFor(row.DayKey)
			day.AgentRuns += row.AgentRuns
			day.Unpriced += row.Unpriced
			if row.CostCurrency == "USD" {
				day.Spend = addSpend(day.Spend, spendMoneyOf(row.CostBasis, row.CostVal))
			}
		}
		if err := totalAcc.add(row); err != nil {
			return out, err
		}
		dimKey := row.DimKey
		if r.By == contract.SpendGroupByCategory && dimKey != spendCoordinatorKey {
			if c := catByProfile[dimKey]; c != "" {
				dimKey = c
			} else {
				dimKey = "unknown"
			}
		} else if dimKey == "" {
			dimKey = "unknown"
		}
		if err := getAcc(byDim, dimKey).add(row); err != nil {
			return out, err
		}
		if err := getAcc(byPurposeAcc, row.Purpose).add(row); err != nil {
			return out, err
		}
		if row.Purpose == "task" {
			if err := getAcc(taskByProjAcc, row.ProjKey).add(row); err != nil {
				return out, err
			}
		}
	}

	totalCost := totalAcc.costFigures()
	total, _ := costUsdAndUnpriced(totalCost)
	if overview != nil {
		coverage := contract.SpendCoverage{Unpriced: append([]contract.SpendUnpricedModel{}, details.CoverageModels...)}
		if total.SubscriptionUsd > 0 {
			var unknownCategory float64
			for _, profile := range details.CoverageProfiles {
				if catByProfile[profile.Profile] == "" {
					unknownCategory += profile.USD
				}
			}
			coverage.UnknownBot = ptr(100 * details.UnknownBotUSD / total.SubscriptionUsd)
			coverage.UnknownCategory = ptr(100 * unknownCategory / total.SubscriptionUsd)
		}
		overview.Coverage = &coverage
		overview.QuotaAccounts, err = spendQuotaAccounts(q)
		if err != nil {
			return out, err
		}
	}

	execVal := float64(totalAcc.runs)
	failVal := float64(totalAcc.failed)
	var tinPtr, toutPtr *float64
	if totalAcc.tinHave > 0 {
		tinPtr = &totalAcc.tin
	}
	if totalAcc.toutHave > 0 {
		toutPtr = &totalAcc.tout
	}
	totals := contract.AnalyticsTotals{
		Measures: map[string]contract.MeasuredNumber{
			string(contract.AnalyticsMeasureExecutions):   {Value: &execVal, Basis: contract.ResourceBasisMeasured},
			string(contract.AnalyticsMeasureFailed):       {Value: &failVal, Basis: contract.ResourceBasisMeasured},
			string(contract.AnalyticsMeasureTokensInput):  pickMeasuredNumber(tinPtr, totalAcc.tinExp, totalAcc.tinHave, totalAcc.tinSub, totalAcc.tinEst),
			string(contract.AnalyticsMeasureTokensOutput): pickMeasuredNumber(toutPtr, totalAcc.toutExp, totalAcc.toutHave, totalAcc.toutSub, totalAcc.toutEst),
			string(contract.AnalyticsMeasureActiveMs):     pickMeasuredNumber(totalAcc.duration(), totalAcc.runs, totalAcc.activeHave, 0, totalAcc.wallFallback),
		},
		Cost: totalCost,
	}

	bought := contract.SpendBought{
		TaskCost:         []contract.CostFigure{},
		ConversationCost: []contract.CostFigure{},
		ByProject:        []contract.SpendBoughtProject{},
	}
	if taskAcc := byPurposeAcc["task"]; taskAcc != nil {
		bought.TaskCost = taskAcc.costFigures()
	}
	if convAcc := byPurposeAcc["conversation"]; convAcc != nil {
		bought.ConversationRuns = convAcc.runs
		bought.ConversationCost = convAcc.costFigures()
	}

	var deliveredProjects map[string]spendDeliveredProject
	if params.IncludeOutcome {
		if deliveredProjects, err = summarizeSpendOutcomes(q, params, details, overview, dayFor); err != nil {
			return out, err
		}
	}
	seenProj := map[string]bool{}
	projKeys := []string{}
	for pid, delivered := range deliveredProjects {
		bought.CompletedTasks += delivered.count
		seenProj[pid] = true
		projKeys = append(projKeys, pid)
	}
	if overview != nil && details.Items != nil {
		overview.Items = details.Items
		for i := range overview.Items {
			overview.Items[i].Label = plainTitle(overview.Items[i].Label)
		}
	}
	for pid := range taskByProjAcc {
		if !seenProj[pid] {
			seenProj[pid] = true
			projKeys = append(projKeys, pid)
		}
	}
	for _, pid := range projKeys {
		delivered := deliveredProjects[pid]
		cost := []contract.CostFigure{}
		if acc := taskByProjAcc[pid]; acc != nil {
			cost = acc.costFigures()
		}
		_, unpriced := costUsdAndUnpriced(cost)
		label := pid
		if label == "" {
			label = "unknown"
		}
		item := contract.SpendBoughtProject{
			ProjectId:      label,
			CompletedTasks: delivered.count,
			TaskCost:       cost,
			Unpriced:       unpriced,
		}
		item.CostPerTask = divideSpend(delivered.cost.Spend, delivered.count)
		bought.ByProject = append(bought.ByProject, item)
	}
	sort.Slice(bought.ByProject, func(i, j int) bool {
		if bought.ByProject[i].CompletedTasks != bought.ByProject[j].CompletedTasks {
			return bought.ByProject[i].CompletedTasks > bought.ByProject[j].CompletedTasks
		}
		return bought.ByProject[i].ProjectId < bought.ByProject[j].ProjectId
	})

	var unknownCnt int64
	if unk := byDim["unknown"]; unk != nil {
		unknownCnt = unk.runs
	}

	var hiddenCnt int64
	if !skipReceipts && q.person != nil && !fullAccess(q.person) { // the window's count includes receipts
		windowVisible := totalAcc.runs
		if r.ProjectId != nil || len(r.ProjectIds) > 0 || len(r.ExcludeProjectIds) > 0 || sysMode != "include" {
			windowVisible, err = q.db().AnalyticsWindowVisibleLeafCount(q.ctx(), db.AnalyticsWindowVisibleLeafCountParams{WinFrom: from, WinTo: to})
			if err != nil {
				return out, err
			}
		}
		windowAll, err := q.db().AnalyticsWindowLeafCount(q.ctx(), db.AnalyticsWindowLeafCountParams{WinFrom: from, WinTo: to})
		if err != nil {
			return out, err
		}
		if windowAll > windowVisible {
			hiddenCnt = windowAll - windowVisible
		}
	}

	rows := spendRowsFromAcc(byDim, total.SubscriptionUsd)
	if r.By == contract.SpendGroupByDay {
		// One row per UTC day with spend, oldest first (a sparkline reads them in order; days without runs are absent).
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	}
	if r.By == contract.SpendGroupByBot && len(rows) > 0 {
		botRows, err := q.db().AnalyticsBotNames(q.ctx())
		if err != nil {
			return out, err
		}
		botNames := make(map[string]string, len(botRows))
		for _, b := range botRows {
			if b.Name != "" {
				botNames[b.ID] = b.Name
			}
		}
		for i := range rows {
			if name := botNames[rows[i].Key]; name != "" {
				rows[i].Label = name
			}
		}
	}

	if activity != nil {
		if restart := time.UnixMilli(processStarted).UTC(); overview != nil && !restart.Before(from) && restart.Before(to) {
			dayFor(restart.Format("2006-01-02"))
		}
		for _, day := range daily {
			if overview != nil {
				if day.Delivered == nil {
					day.Delivered = ptr(int64(0))
				}
				if day.OutcomeSpend == nil {
					day.OutcomeSpend = (spendSplit{}).figures()
				}
			}
			activity.Days = append(activity.Days, *day)
		}
		sort.Slice(activity.Days, func(i, j int) bool { return activity.Days[i].Key < activity.Days[j].Key })
	}

	if overview != nil {
		if err := spendOverviewComparisons(q, params, now, overview); err != nil {
			return out, err
		}
	}
	out = contract.SpendSummaryReply{
		Activity:  activity,
		Overview:  overview,
		By:        r.By,
		Totals:    totals,
		Rows:      rows,
		ByPurpose: spendRowsFromAcc(byPurposeAcc, total.SubscriptionUsd),
		Bought:    bought,
		Hidden:    hiddenCnt,
		Unknown:   unknownCnt,
	}
	if r.Configuration != nil {
		out.ConfigurationComparison, err = spendScopedConfigurationComparison(q, r, from, to)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Compare like-for-like windows using the same scoped valuation path as the headline.
// Current runs share the Balance Now filter, including runs that started before the period.
func spendOverviewComparisons(q *Request, params db.AnalyticsSpendSummaryParams, now time.Time, out *contract.SpendOverview) error {
	previousFrom, previousUSD, err := workReportPreviousSpend(q, params)
	if err != nil {
		return err
	}
	out.PreviousFrom, out.Previous = ptr(previousFrom.Format(time.RFC3339Nano)), previousUSD
	params.IncludeOverview, params.IncludeDaily, params.IncludeOutcome = false, false, false
	params.GroupBy = "purpose"
	params.WinFrom, params.WinTo = now.Add(-time.Hour), now
	recent, err := q.db().AnalyticsSpendSummary(q.ctx(), params)
	if err != nil {
		return err
	}
	out.LastHour, _ = spendKnownUsd(recent)
	params.WinFrom, params.GroupBy = time.Unix(0, 0), "balance-now"
	active, err := q.db().AnalyticsSpendSummary(q.ctx(), params)
	if err != nil {
		return err
	}
	out.Active, out.ActiveRuns = spendKnownUsd(active)
	return nil
}

// spendKnownUsd: the known pair of the rows; nil when there are rows and none is priced in USD.
func spendKnownUsd(rows []db.AnalyticsSpendSummaryRow) (*contract.SpendMoney, int64) {
	var usd contract.SpendMoney
	var priced bool
	var runs int64
	for _, row := range rows {
		runs += row.AgentRuns
		if row.CostCurrency == "USD" {
			usd = *addSpend(&usd, spendMoneyOf(row.CostBasis, row.CostVal))
			priced = true
		}
	}
	if len(rows) == 0 || priced {
		return &usd, runs
	}
	return nil, runs
}
