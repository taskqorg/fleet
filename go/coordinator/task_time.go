package main

import (
	"context"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("analytics_task_time", analyticsTaskTime)
}

func analyticsTaskTime(q *Request, r *contract.AnalyticsTaskTimeRequest) (contract.AnalyticsTaskTimeReply, error) {
	out := contract.AnalyticsTaskTimeReply{Tasks: []contract.TaskTimeRow{}}
	from, err := parseAnalyticsBound(r.Window.From)
	if err != nil {
		return out, err
	}
	to, err := parseAnalyticsBound(r.Window.To)
	if err != nil {
		return out, err
	}
	now := time.Now().UTC()
	if to.After(now) {
		to = now
	}
	if from.Year() < 1 || to.Year() > 9999 || !from.Before(to) {
		return out, fail(400, "From must be earlier than To and in the past.")
	}
	// Compute the preceding start without saturating a time.Duration for very long custom periods.
	before := time.UnixMilli(2*from.UnixMilli() - to.UnixMilli()).UTC()
	if before.Year() < 1 || to.Year() > 9999 {
		return out, fail(400, "The comparison window must be within years 1 to 9999.")
	}
	scope, err := analyticsFocusScope(q, r.ProjectIds, r.ExcludeProjectIds)
	if err != nil {
		return out, err
	}
	projects, ignored := liveFocusFilters(scope)
	d, ctx := q.db(), q.ctx()
	if err := d.LiveStatementTimeout(ctx, liveStatementTimeout); err != nil {
		return out, err
	}
	rows, err := liveIndexQuery(ctx, "LiveLeadTasks", func(ctx context.Context) ([]db.LiveLeadTasksRow, error) {
		return d.LiveLeadTasks(ctx, db.LiveLeadTasksParams{
			WinFrom: before, WinTo: to, ProjectIds: projects, ExcludeProjectIds: ignored, TimeView: true,
		})
	})
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		other := row.TotalMs
		for _, elapsed := range row.Stages {
			other -= max(0, elapsed)
		}
		out.Tasks = append(out.Tasks, contract.TaskTimeRow{
			Id: row.TaskID, Code: row.TaskCode, Title: row.Title, At: row.MilestoneAt.UnixMilli(),
			TotalMs: row.TotalMs, Stages: append(row.Stages, max(0, other)), Delays: row.Delays,
		})
	}
	return out, nil
}
