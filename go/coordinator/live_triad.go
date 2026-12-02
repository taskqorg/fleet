package main

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func liveTriad(q *Request, from, to time.Time, project *string) ([]contract.LiveLeadPoint, []contract.LiveWastePoint, error) {
	d, ctx := q.db(), q.ctx()
	tasks, err := liveIndexQuery(ctx, "LiveLeadTasks", func(ctx context.Context) ([]db.LiveLeadTasksRow, error) {
		return d.LiveLeadTasks(ctx, db.LiveLeadTasksParams{WinFrom: from, WinTo: to, ProjectID: project})
	})
	if err != nil {
		return nil, nil, err
	}
	spend, err := liveIndexQuery(ctx, "LiveWasteSpend", func(ctx context.Context) ([]db.LiveWasteSpendRow, error) {
		return d.LiveWasteSpend(ctx, db.LiveWasteSpendParams{WinFrom: from, WinTo: to, ProjectID: project})
	})
	if err != nil {
		return nil, nil, err
	}
	releases := liveReleaseCoverage{}
	if (project == nil || *project == ciProject) && deliveryMay(q) == nil {
		releases, err = readLiveReleaseCoverage(q)
		if err != nil {
			return nil, nil, err
		}
	}
	return liveLeadPoints(tasks), liveWastePoints(from, to, spend, releases), nil
}

func liveLeadPoints(rows []db.LiveLeadTasksRow) []contract.LiveLeadPoint {
	out := []contract.LiveLeadPoint{}
	for len(rows) > 0 {
		hour := rows[0].HourAt
		end := 1
		for end < len(rows) && rows[end].HourAt.Equal(hour) {
			end++
		}
		out = append(out, liveLeadPoint(hour, rows[:end]))
		rows = rows[end:]
	}
	return out
}

func liveLeadPoint(hour time.Time, rows []db.LiveLeadTasksRow) contract.LiveLeadPoint {
	var queued, agent, human, delivery, elapsed, cycle []float64
	var first, classified float64
	for _, row := range rows {
		if row.Attempt == "first" {
			first++
		}
		if row.Attempt == "first" || row.Attempt == "retry" {
			classified++
		}
		if !row.TimingKnown {
			continue
		}
		queued = append(queued, max(0, row.TotalMs-row.AgentMs-row.HumanMs-row.DeliveryMs))
		agent = append(agent, row.AgentMs)
		human = append(human, row.HumanMs)
		delivery = append(delivery, row.DeliveryMs)
		elapsed = append(elapsed, row.TotalMs)
		cycle = append(cycle, row.TotalMs-row.HumanMs)
	}
	out := contract.LiveLeadPoint{From: hour.UTC().Format(time.RFC3339), FirstPass: liveRatio(first, classified)}
	if len(elapsed) == 0 {
		return out
	}

	for _, series := range [][]float64{queued, agent, human, delivery, elapsed, cycle} {
		slices.Sort(series)
	}
	lead := contract.LiveLeadStats{
		QueuedMs: liveQuantile(queued, .5), AgentMs: liveQuantile(agent, .5),
		HumanMs: liveQuantile(human, .5), DeliveryMs: liveQuantile(delivery, .5),
		P50Ms: liveQuantile(elapsed, .5), P90Ms: liveQuantile(elapsed, .9),
	}
	system := lead
	system.HumanMs = 0
	system.P50Ms, system.P90Ms = liveQuantile(cycle, .5), liveQuantile(cycle, .9)
	out.Lead, out.Cycle = &lead, &system
	return out
}

func liveQuantile(sorted []float64, p float64) float64 {
	return sorted[int(math.Ceil(p*float64(len(sorted))))-1]
}

type liveReleaseCoverage struct {
	historyFrom, historyThrough time.Time
	site                        []db.DeliverySiteObservation
	releases                    []contract.DeliveryRelease
}

func readLiveReleaseCoverage(q *Request) (liveReleaseCoverage, error) {
	d, ctx := q.db(), q.ctx()
	var out liveReleaseCoverage
	history, err := liveIndexQuery(ctx, "DeliveryHistoryState", d.DeliveryHistoryState)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if err == nil && history.Backfilled && history.Problem == "" {
		out.historyFrom, _ = time.Parse(time.RFC3339, history.InstallsFrom)
		out.historyThrough, _ = time.Parse(time.RFC3339, history.RefreshedAt)
	}
	out.site, err = liveIndexQuery(ctx, "DeliverySiteObservations", d.DeliverySiteObservations)
	if err != nil {
		return out, err
	}
	rows, err := liveIndexQuery(ctx, "DeliveryReleasePayloads", d.DeliveryReleasePayloads)
	out.releases = decodeDeliveryRecords[contract.DeliveryRelease](rows)
	return out, err
}

func (c liveReleaseCoverage) during(hour time.Time) (*int64, string) {
	end := hour.Add(time.Hour)
	if c.historyFrom.IsZero() || hour.Before(c.historyFrom) || end.After(c.historyThrough) {
		return nil, "Release history unavailable for this hour"
	}
	observed := false
	for _, sighting := range c.site {
		if sighting.CoveredFrom == nil {
			if sighting.FirstSeen.Before(end) && sighting.LastSeen.After(hour) {
				return nil, "Site observation gap"
			}
			continue
		}
		if !sighting.CoveredFrom.After(hour) && !sighting.LastSeen.Before(end) {
			observed = true
		}
	}
	if !observed {
		return nil, "Site observation incomplete"
	}
	tags := map[string]bool{}
	latestBefore := ""
	for _, release := range c.releases {
		at, err := time.Parse(time.RFC3339, deref(release.UiOnSite))
		if err != nil || isTrue(release.TimingUnknown) {
			continue
		}
		if at.Before(hour) {
			latestBefore = max(latestBefore, release.Published)
		} else if at.Before(end) {
			tags[release.Tag] = true
		}
	}
	for _, release := range c.releases {
		if (release.UiOnSite == nil || isTrue(release.TimingUnknown)) && release.Published >= latestBefore &&
			release.Published < end.Format(time.RFC3339) {
			return nil, "Release site timing unavailable"
		}
	}
	return ptr(int64(len(tags))), ""
}

func liveWastePoints(from, to time.Time, spend []db.LiveWasteSpendRow, releases liveReleaseCoverage) []contract.LiveWastePoint {
	byHour := map[time.Time][]db.LiveWasteSpendRow{}
	for _, row := range spend {
		hour := row.HourAt.UTC()
		byHour[hour] = append(byHour[hour], row)
	}
	out := []contract.LiveWastePoint{}
	for hour := from.UTC(); hour.Before(to); hour = hour.Add(time.Hour) {
		n, reason := releases.during(hour)
		p := contract.LiveWastePoint{From: hour.Format(time.RFC3339), Releases: n, ReleaseCoverageReason: reason}
		groups := map[string]*float64{}
		for _, row := range byHour[hour] {
			if row.ExternalSpend {
				p.Releases, p.ReleaseCoverageReason = nil, "Release coverage missing for some spend"
			}
			if row.KnownRuns > 0 || row.IncompleteRuns == 0 {
				groups[row.Category] = ptr(row.Usd)
			}
			p.IncompleteRuns += row.IncompleteRuns
		}
		known := func(category string) *float64 {
			value := groups[category]
			if value == nil && p.IncompleteRuns == 0 {
				return ptr(0.0)
			}
			return value
		}
		p.DeliveredUsd, p.InProgressUsd, p.FailedUsd = known("delivered"), known("progress"), known("failed")
		p.UnattributedUsd = groups["unattributed"]
		out = append(out, p)
	}
	return out
}
