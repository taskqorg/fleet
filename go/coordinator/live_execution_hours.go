package main

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	liveExecutionHourVersion = 1
	liveExecutionBackfill    = 24
)

var liveExecutionHoursOn = os.Getenv("FLEET_LIVE_EXECUTION_HOURS") != "off"

func init() {
	onStart(func(ctx context.Context, a *App) {
		if liveExecutionHoursOn {
			every(ctx, "live-execution-hours", 5*time.Second, func(ctx context.Context) error {
				return prepareLiveExecutionHours(ctx, a)
			})
		}
		every(ctx, "live-execution-hours-retention", time.Minute, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, nil, func(q *Request) error {
				return q.db().LiveExecutionHoursPrune(q.ctx())
			})
		})
	})
}

func prepareLiveExecutionHours(ctx context.Context, a *App) error {
	var hours []pgtype.Timestamptz
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		hours, err = q.db().LiveExecutionHoursDue(q.ctx(), db.LiveExecutionHoursDueParams{
			Version: liveExecutionHourVersion, BatchSize: liveExecutionBackfill,
		})
		return err
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, hour := range hours {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if err := prepareLiveExecutionHour(ctx, a, hour); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func prepareLiveExecutionHour(ctx context.Context, a *App, hour pgtype.Timestamptz) error {
	ctx, span := obs.Start(ctx, "live.execution_hour.refresh", obs.KindInternal)
	var lagMs int64
	err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		// Retired project data stays usable if that project is restored. The
		// reader still applies the source's current RLS and deletion policy.
		if err := showDeleted(q); err != nil {
			return err
		}
		d := q.db()
		if err := d.LiveExecutionHourEnsure(q.ctx(), db.LiveExecutionHourEnsureParams{
			Hour: hour, Version: liveExecutionHourVersion,
		}); err != nil {
			return err
		}
		// Fence concurrent rebuilds of the same hour before the refresh takes
		// its source snapshot. Ingest never locks the summary row.
		if _, err := d.LiveExecutionHourLock(q.ctx(), hour); err != nil {
			return err
		}
		var err error
		lagMs, err = d.LiveExecutionHourRefresh(q.ctx(), db.LiveExecutionHourRefreshParams{
			Hour: hour, Version: liveExecutionHourVersion,
		})
		return err
	})
	if err == nil && lagMs >= 0 {
		span.Set("fleet.live.dirty_lag_ms", strconv.FormatInt(lagMs, 10))
	}
	span.End(err)
	return err
}

func readLiveExecutionClockSeries(q *Request, metric contract.AnalyticsSeriesMetric, scope contract.AnalyticsSeriesScope, from, to, asOf time.Time, page analyticsSeriesPage) ([]analyticsSeriesRow, error) {
	ctx, span := obs.Start(q.ctx(), "live.execution_clock_series.sql", obs.KindInternal)
	rows, err := q.db().LiveExecutionClockSeries(ctx, db.LiveExecutionClockSeriesParams{
		Metric: string(metric), Focus: scope.ProjectIds, Ignored: scope.ExcludeProjectIds, AgentProjects: q.seriesProjects,
		WinFrom: tstz(from), WinTo: tstz(to), AsOf: tstz(asOf), UsePrepared: liveExecutionHoursOn,
		Version: liveExecutionHourVersion, AfterExecutionID: page.after, AnchorExecutionID: page.anchor,
		OutsideGroup: page.outside, PageSize: analyticsSeriesPageSize + 1,
	})
	if err != nil {
		span.End(err)
		return nil, err
	}
	out := make([]analyticsSeriesRow, 0, len(rows))
	var prepared, historical int
	for _, row := range rows {
		if row.BKind == "hour" {
			historical++
			if row.BPreparedAt.Valid {
				prepared++
			}
		}
		point := analyticsSeriesRow{
			Kind: row.BKind, Revision: row.Revision, Outside: row.Outside, ids: row.ExecutionIds,
			observation: seriesCount(row.BFromAt.Time, row.BToAt.Time, row.Samples, row.Outside),
		}
		if len(scope.ProjectIds) > 0 {
			point.outsideRevision = &row.OutsideRevision
		}
		out = append(out, point)
	}
	span.Set("fleet.live.prepared_hours", strconv.Itoa(prepared))
	span.Set("fleet.live.historical_hours", strconv.Itoa(historical))
	span.End(nil)
	return out, nil
}
