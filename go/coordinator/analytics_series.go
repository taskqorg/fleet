package main

import (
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
	rows, err := readCompletedTaskSeries(q, scope, from, to, asOf, nil)
	if err != nil {
		return out, err
	}
	out = contract.AnalyticsSeriesReply{
		Version: 1, Scope: scope, Metric: req.Metric, Unit: "tasks", Source: "task",
		FromMs: from.UnixMilli(), ToMs: req.ToMs, AsOfMs: asOf.UnixMilli(),
		Points: make([]contract.AnalyticsSeriesPoint, 0, req.Hours),
	}
	focused := len(scope.ProjectIds) > 0
	key := analyticsSeriesKey(scope, req.Metric)
	var revisions strings.Builder
	for _, row := range rows {
		switch row.Kind {
		case "hour":
			point := completedTaskPoint(key, focused, row)
			out.Points = append(out.Points, point)
			revisions.WriteString(point.Revision)
			revisions.WriteByte(':')
			revisions.WriteString(strconv.FormatInt(row.Outside, 10))
			revisions.WriteByte('\n')
		case "current":
			out.Current = completedTaskObservation(row, focused)
			out.Current.Coverage = contract.AnalyticsSeriesCoveragePartial
			out.Current.Reason = ptr("open_hour")
		case "recent":
			out.Recent15m = completedTaskObservation(row, focused)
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
	rows, err := readCompletedTaskSeries(q, scope, from, to, asOf, ptr(deref(req.AfterTaskId)))
	if err != nil {
		return out, err
	}
	row := rows[0] // Expansion queries exactly one closed-hour interval, including empty hours.
	point := completedTaskPoint(analyticsSeriesKey(scope, req.Metric), len(scope.ProjectIds) > 0, row)
	if point.Revision != req.Revision {
		return out, fail(409, "Point revision changed. Reread analytics_series.")
	}
	out = contract.AnalyticsSeriesExpandReply{
		Point: point, AsOfMs: asOf.UnixMilli(), Tasks: make([]contract.AnalyticsSeriesTaskRef, 0, min(len(row.TaskIds), analyticsSeriesPageSize)),
	}
	for i, id := range row.TaskIds {
		if i == analyticsSeriesPageSize {
			out.NextAfterTaskId = &row.TaskIds[i-1]
			break
		}
		out.Tasks = append(out.Tasks, contract.AnalyticsSeriesTaskRef{TaskId: id})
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

func readCompletedTaskSeries(q *Request, scope contract.AnalyticsSeriesScope, from, to, asOf time.Time, after *string) ([]db.LiveCompletedTaskSeriesRow, error) {
	return q.db().LiveCompletedTaskSeries(q.ctx(), db.LiveCompletedTaskSeriesParams{
		Focus: scope.ProjectIds, Ignored: scope.ExcludeProjectIds, AgentProjects: q.seriesProjects,
		WinFrom: tstz(from), WinTo: tstz(to), AsOf: tstz(asOf),
		AfterTaskID: after, PageSize: analyticsSeriesPageSize + 1,
	})
}

func completedTaskObservation(row db.LiveCompletedTaskSeriesRow, focused bool) contract.AnalyticsSeriesObservation {
	out := contract.AnalyticsSeriesObservation{
		FromMs: row.FromAt.Time.UnixMilli(), ToMs: row.ToAt.Time.UnixMilli(),
		Coverage: contract.AnalyticsSeriesCoverageComplete, Value: ptr(float64(row.Samples)), SampleCount: &row.Samples,
	}
	if focused {
		out.Outside = &row.Outside
	}
	return out
}

func completedTaskPoint(seriesKey string, focused bool, row db.LiveCompletedTaskSeriesRow) contract.AnalyticsSeriesPoint {
	observation := completedTaskObservation(row, focused)
	key := seriesKey + ":" + strconv.FormatInt(observation.FromMs, 10)
	return contract.AnalyticsSeriesPoint{
		Observation: observation, EvidenceKey: key, Revision: payloadSHA([]byte(key + ":" + row.Revision)),
	}
}
