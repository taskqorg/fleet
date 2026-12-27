package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const analyticsSeriesPageSize = 50

func init() {
	op("analytics_series", analyticsSeries)
	op("analytics_series_expand", analyticsSeriesExpand)
}

func analyticsSeries(q *Request, req *contract.AnalyticsSeriesRequest) (contract.AnalyticsSeriesReply, error) {
	var out contract.AnalyticsSeriesReply
	asOf := time.Now().UTC().Truncate(time.Millisecond)
	from, to, err := liveSeriesBounds(req.Hours, req.ToMs, asOf, jsonGiven(recOf(q.body)["toMs"]))
	if err != nil {
		return out, err
	}
	scope, err := analyticsFocusScope(q, req.ProjectIds, req.ExcludeProjectIds)
	if err != nil {
		return out, err
	}
	rows, err := readAnalyticsSeries(q, req.Metric, scope, from, to, asOf, analyticsSeriesPage{})
	if err != nil {
		return out, err
	}
	out = contract.AnalyticsSeriesReply{
		Version: 1, Scope: scope, Metric: req.Metric,
		FromMs: from.UnixMilli(), ToMs: req.ToMs, AsOfMs: asOf.UnixMilli(),
		Points: make([]contract.AnalyticsSeriesPoint, 0, req.Hours),
	}
	out.Unit, out.Source = analyticsSeriesMeasure(req.Metric)
	key := analyticsSeriesKey(scope, req.Metric)
	var revisions strings.Builder
	for _, row := range rows {
		switch row.Kind {
		case "hour":
			point := analyticsSeriesPoint(key, row)
			out.Points = append(out.Points, point)
			revisions.WriteString(point.Revision)
			revisions.WriteByte(':')
			if point.OutsideRevision == nil {
				revisions.WriteString(strconv.FormatInt(row.Outside, 10))
			} else {
				revisions.WriteString(*point.OutsideRevision)
			}
			revisions.WriteByte('\n')
		case "current":
			out.Current = row.observation
			if out.Current.Coverage == contract.AnalyticsSeriesCoverageComplete {
				out.Current.Coverage = contract.AnalyticsSeriesCoveragePartial
				out.Current.Reason = ptr("open_hour")
			}
		case "recent":
			out.Recent15m = row.observation
		}
	}
	out.Revision = payloadSHA([]byte(revisions.String()))
	return out, nil
}

func liveSeriesBounds(hours, toMs int64, asOf time.Time, hasTo bool) (from, to time.Time, err error) {
	if hours != 24 && hours != 168 {
		return from, to, fail(400, "hours must be 24 or 168")
	}
	to = time.UnixMilli(toMs).UTC()
	from = to.Add(-time.Duration(hours) * time.Hour)
	if !hasTo || from.Year() < 1 || to.After(asOf) || !to.Equal(to.Truncate(time.Hour)) {
		return from, to, fail(400, "toMs must end a complete UTC hour and the window must start in year 1 or later")
	}
	return from, to, nil
}

func analyticsSeriesExpand(q *Request, req *contract.AnalyticsSeriesExpandRequest) (contract.AnalyticsSeriesExpandReply, error) {
	var out contract.AnalyticsSeriesExpandReply
	asOf := time.Now().UTC().Truncate(time.Millisecond)
	from := time.UnixMilli(req.FromMs).UTC()
	to := from.Add(time.Hour)
	if !jsonGiven(recOf(q.body)["fromMs"]) || from.Year() < 1 || from.After(asOf) || to.After(asOf) || !from.Equal(from.Truncate(time.Hour)) {
		return out, fail(400, "fromMs must start a complete UTC hour")
	}
	if !validDigest(req.Revision) {
		return out, fail(400, "Expected an analytics_series point revision")
	}
	scope, err := analyticsFocusScope(q, req.ProjectIds, req.ExcludeProjectIds)
	if err != nil {
		return out, err
	}
	tasks := req.Metric == contract.AnalyticsSeriesMetricTasksCompleted
	if (tasks && req.AfterExecutionId != nil) || (!tasks && req.AfterTaskId != nil) {
		return out, fail(400, "Continuation does not match the metric")
	}
	outside := deref(req.Group) == "outside"
	if (req.Group != nil && *req.Group != "inside" && !outside) ||
		(outside && (len(scope.ProjectIds) == 0 || !analyticsSeriesSupportsOutside(req.Metric))) {
		return out, fail(400, "Outside requires a focused work count")
	}
	after := deref(req.AfterExecutionId)
	if tasks {
		after = deref(req.AfterTaskId)
	}
	page := analyticsSeriesPage{after: &after, outside: outside}
	if req.Detail != nil {
		if req.AfterTaskId != nil || req.AfterExecutionId != nil {
			return out, fail(400, "Use detail.after for details")
		}
		switch req.Detail.Mode {
		case "same_object":
			if tasks && deref(req.Detail.TaskId) != "" && req.Detail.ExecutionId == nil {
				page.anchor = req.Detail.TaskId
			} else if !tasks && deref(req.Detail.ExecutionId) != "" && req.Detail.TaskId == nil {
				page.anchor = req.Detail.ExecutionId
			} else {
				return out, fail(400, "The detail subject must match the metric")
			}
		case "same_hour":
			if req.Detail.TaskId != nil || req.Detail.ExecutionId != nil {
				return out, fail(400, "same_hour does not take a task or execution id")
			}
		default:
			return out, fail(400, "Unknown detail mode")
		}
	}
	rows, err := readAnalyticsSeries(q, req.Metric, scope, from, to, asOf, page)
	if err != nil {
		return out, err
	}
	row := rows[0] // Expansion queries exactly one closed-hour interval, including empty hours.
	point := analyticsSeriesPoint(analyticsSeriesKey(scope, req.Metric), row)
	revision := point.Revision
	if outside {
		revision = deref(point.OutsideRevision)
	}
	if revision != req.Revision {
		return out, fail(409, "Point revision changed. Reread analytics_series.")
	}
	out = contract.AnalyticsSeriesExpandReply{
		Point: point, AsOfMs: asOf.UnixMilli(), Tasks: []contract.AnalyticsSeriesTaskRef{},
	}
	if req.Detail != nil {
		if page.anchor != nil && len(row.ids) == 0 {
			return out, fail(404, "Subject is not in this point and group")
		}
		out.Detail, err = analyticsEvidence(q, req.Detail, scope, outside, from, to, revision)
		return out, err
	}
	if !tasks {
		out.Executions = []contract.AnalyticsSeriesExecutionRef{}
	}
	for i, id := range row.ids {
		if i >= analyticsSeriesPageSize {
			previous := row.ids[i-1]
			if tasks {
				out.NextAfterTaskId = &previous
			} else {
				out.NextAfterExecutionId = &previous
			}
			break
		}
		if tasks {
			out.Tasks = append(out.Tasks, contract.AnalyticsSeriesTaskRef{TaskId: id})
		} else {
			out.Executions = append(out.Executions, contract.AnalyticsSeriesExecutionRef{ExecutionId: id})
		}
	}
	return out, nil
}

func analyticsFocusScope(q *Request, ids, ignored []string) (contract.AnalyticsSeriesScope, error) {
	return resolveAnalyticsFocusScope(q, ids, ignored, false)
}

func resolveAnalyticsFocusScope(q *Request, ids, ignored []string, useSavedFocus bool) (contract.AnalyticsSeriesScope, error) {
	var scope contract.AnalyticsSeriesScope
	for _, field := range []string{"projectIds", "excludeProjectIds"} {
		if raw := recOf(q.body)[field]; raw != nil && !jsonGiven(raw) {
			return scope, fail(400, "Invalid "+field)
		}
	}
	if slices.Contains(ids, "") {
		return scope, fail(400, "projectIds: an empty id; '-' is work outside projects")
	}
	if err := excludeCheck(ignored); err != nil {
		return scope, err
	}
	if q.seriesProjects != nil {
		if len(q.seriesProjects) == 0 {
			return scope, fail(403, "Project outside the session focus")
		}
		for _, id := range ids {
			if !slices.Contains(q.seriesProjects, id) {
				return scope, fail(403, "Project outside the session focus")
			}
		}
		if len(ids) == 0 {
			ids = q.seriesProjects
		}
	}
	prefs, err := personSettings(q, q.person.Email)
	if err != nil {
		return scope, err
	}
	if useSavedFocus {
		ids = prefs.Focus
	}
	saved := slices.DeleteFunc(prefs.Ignored, func(id string) bool {
		return (id != "-" && !mayAccessProjectID(q.person, id)) ||
			(q.seriesProjects != nil && !slices.Contains(q.seriesProjects, id))
	})
	scope = contract.AnalyticsSeriesScope{
		ProjectIds:        canonicalFocusProjectIDs(ids),
		ExcludeProjectIds: canonicalFocusProjectIDs(slices.Concat(ignored, saved)),
	}
	if useSavedFocus && len(scope.ProjectIds) == 0 {
		scope.ProjectIds = nil // All, distinct from a saved selection whose projects are all stale.
		return scope, nil
	}
	if useSavedFocus {
		scope.ProjectIds = slices.DeleteFunc(scope.ProjectIds, func(id string) bool {
			return id != "-" && !mayAccessProjectID(q.person, id)
		})
	} else {
		for _, id := range scope.ProjectIds {
			if id != "-" && !mayAccessProjectID(q.person, id) {
				return scope, fail(404, "Unknown project")
			}
		}
	}
	named, _ := projectSplit(scope.ProjectIds)
	if len(named) != 0 {
		live, err := q.db().LiveSeriesFocusProjects(q.ctx(), named)
		if err != nil {
			return scope, err
		}
		if useSavedFocus {
			scope.ProjectIds = slices.DeleteFunc(scope.ProjectIds, func(id string) bool {
				return id != "-" && !slices.Contains(live, id)
			})
		} else if len(live) != len(named) {
			return scope, fail(404, "Unknown project")
		}
	}
	return scope, nil
}

func canonicalFocusProjectIDs(ids []string) []string {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return nonNilStrs(slices.Compact(ids))
}

func analyticsSeriesKey(scope contract.AnalyticsSeriesScope, metric contract.AnalyticsSeriesMetric) string {
	return "v1:" + string(metric) + ":" + payloadSHA(jsonBytes(scope))
}

func analyticsSeriesMeasure(metric contract.AnalyticsSeriesMetric) (unit, source string) {
	switch metric {
	case contract.AnalyticsSeriesMetricTasksCompleted:
		return "tasks", "task"
	case contract.AnalyticsSeriesMetricTokensStarted:
		return "tokens", "execution_totals"
	case contract.AnalyticsSeriesMetricTokensObserved:
		return "tokens", "usage_observation"
	case contract.AnalyticsSeriesMetricSpendStarted, contract.AnalyticsSeriesMetricSpendObserved:
		return "USD", "execution_spend"
	default:
		return "executions", "execution"
	}
}

type analyticsSeriesRow struct {
	Kind, Revision  string
	Outside         int64
	outsideRevision *string
	observation     contract.AnalyticsSeriesObservation
	ids             []string
}

type analyticsSeriesPage struct {
	after, anchor *string
	outside       bool
}

func analyticsSeriesSupportsOutside(metric contract.AnalyticsSeriesMetric) bool {
	switch metric {
	case contract.AnalyticsSeriesMetricTasksCompleted, contract.AnalyticsSeriesMetricExecutionsStarted,
		contract.AnalyticsSeriesMetricExecutionsWorking, contract.AnalyticsSeriesMetricExecutionsFailed:
		return true
	default:
		return false
	}
}

func readAnalyticsSeries(q *Request, metric contract.AnalyticsSeriesMetric, scope contract.AnalyticsSeriesScope, from, to, asOf time.Time, page analyticsSeriesPage) ([]analyticsSeriesRow, error) {
	if metric == contract.AnalyticsSeriesMetricExecutionsStarted || metric == contract.AnalyticsSeriesMetricExecutionsFailed {
		return readLiveExecutionClockSeries(q, metric, scope, from, to, asOf, page)
	}
	focusedCount := len(scope.ProjectIds) > 0 && analyticsSeriesSupportsOutside(metric)
	if metric == contract.AnalyticsSeriesMetricTasksCompleted {
		rows, err := q.db().LiveCompletedTaskSeries(q.ctx(), db.LiveCompletedTaskSeriesParams{
			Focus: scope.ProjectIds, Ignored: scope.ExcludeProjectIds, AgentProjects: q.seriesProjects,
			WinFrom: tstz(from), WinTo: tstz(to), AsOf: tstz(asOf),
			AfterTaskID: page.after, AnchorTaskID: page.anchor, OutsideGroup: page.outside, PageSize: analyticsSeriesPageSize + 1,
		})
		if err != nil {
			return nil, err
		}
		out := make([]analyticsSeriesRow, 0, len(rows))
		for _, row := range rows {
			o := seriesCount(row.FromAt.Time, row.ToAt.Time, row.Samples, row.Outside)
			r := analyticsSeriesRow{Kind: row.Kind, Revision: row.Revision, Outside: row.Outside, observation: o, ids: row.TaskIds}
			if focusedCount {
				r.outsideRevision = &row.OutsideRevision
			}
			out = append(out, r)
		}
		return out, nil
	}
	rows, err := q.db().LiveExecutionSeries(q.ctx(), db.LiveExecutionSeriesParams{
		Metric: string(metric), Focus: scope.ProjectIds, Ignored: scope.ExcludeProjectIds, AgentProjects: q.seriesProjects,
		WinFrom: tstz(from), WinTo: tstz(to), AsOf: tstz(asOf),
		AfterExecutionID: page.after, AnchorExecutionID: page.anchor, OutsideGroup: page.outside, PageSize: analyticsSeriesPageSize + 1,
	})
	if err != nil {
		return nil, err
	}
	out := make([]analyticsSeriesRow, 0, len(rows))
	for _, row := range rows {
		o, err := executionSeriesObservation(metric, row)
		if err != nil {
			return nil, err
		}
		r := analyticsSeriesRow{Kind: row.BKind, Revision: row.Revision, Outside: row.Outside, observation: o, ids: row.ExecutionIds}
		if focusedCount {
			r.outsideRevision = &row.OutsideRevision
		}
		out = append(out, r)
	}
	return out, nil
}

func seriesCount(from, to time.Time, count, outside int64) contract.AnalyticsSeriesObservation {
	out := contract.AnalyticsSeriesObservation{
		FromMs: from.UnixMilli(), ToMs: to.UnixMilli(),
		Coverage: contract.AnalyticsSeriesCoverageComplete, Value: ptr(float64(count)), SampleCount: &count,
	}
	if outside > 0 {
		out.Outside = &outside
	}
	return out
}

func executionSeriesObservation(metric contract.AnalyticsSeriesMetric, row db.LiveExecutionSeriesRow) (contract.AnalyticsSeriesObservation, error) {
	out := seriesCount(row.BFromAt.Time, row.BToAt.Time, row.Known, row.Outside)
	switch metric {
	case contract.AnalyticsSeriesMetricTokensStarted, contract.AnalyticsSeriesMetricTokensObserved:
		out.Tokens = &contract.AnalyticsSeriesTokens{}
		if err := decodeSeriesEvidence(row.Usage, out.Tokens); err != nil {
			return out, err
		}
		if metric == contract.AnalyticsSeriesMetricTokensStarted {
			out.UntimedTokens = &contract.AnalyticsSeriesTokens{}
			if err := decodeSeriesEvidence(row.Untimed, out.UntimedTokens); err != nil {
				return out, err
			}
		}
		in, output := out.Tokens.Input, out.Tokens.Output
		if in != nil || output != nil {
			out.Value = ptr(float64(deref64(in)) + float64(deref64(output)))
		} else if row.Incomplete > 0 || row.Known > 0 {
			out.Value = nil
		}
	case contract.AnalyticsSeriesMetricSpendStarted, contract.AnalyticsSeriesMetricSpendObserved:
		out.Value = nil // The bases have different meanings and cannot be added.
		out.Money = &contract.AnalyticsSeriesMoney{}
		if err := decodeSeriesEvidence(row.Money, out.Money); err != nil {
			return out, err
		}
		if metric == contract.AnalyticsSeriesMetricSpendStarted {
			out.UntimedMoney = &contract.AnalyticsSeriesMoney{}
			if err := decodeSeriesEvidence(row.UntimedMoney, out.UntimedMoney); err != nil {
				return out, err
			}
		}
	}
	if row.Incomplete > 0 {
		out.Coverage = contract.AnalyticsSeriesCoveragePartial
		out.Reason = ptr("incomplete_source")
		if metric == contract.AnalyticsSeriesMetricTokensObserved {
			out.Reason = ptr("usage_time_incomplete")
		}
		if metric == contract.AnalyticsSeriesMetricSpendObserved {
			out.Reason = ptr("spend_coverage_incomplete")
		}
		if row.Known == 0 {
			out.Coverage = contract.AnalyticsSeriesCoverageMissing
			out.SampleCount = nil
		}
	}
	return out, nil
}

func decodeSeriesEvidence(raw []byte, out any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("analytics series evidence: %w", err)
	}
	return nil
}

func analyticsSeriesPoint(seriesKey string, row analyticsSeriesRow) contract.AnalyticsSeriesPoint {
	key := seriesKey + ":" + strconv.FormatInt(row.observation.FromMs, 10)
	point := contract.AnalyticsSeriesPoint{
		Observation: row.observation, EvidenceKey: key, Revision: payloadSHA([]byte(key + ":" + row.Revision)),
	}
	if row.outsideRevision != nil {
		point.OutsideRevision = ptr(payloadSHA([]byte(key + ":outside:" + *row.outsideRevision)))
	}
	return point
}
