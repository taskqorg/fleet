package main

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func liveTriad(q *Request, from, to time.Time, projects, ignored []string, includeReleases bool) ([]contract.LiveLeadPoint, []contract.LiveWastePoint, error) {
	d, ctx := q.db(), q.ctx()
	tasks, err := liveIndexQuery(ctx, "LiveLeadTasks", func(ctx context.Context) ([]db.LiveLeadTasksRow, error) {
		return d.LiveLeadTasks(ctx, db.LiveLeadTasksParams{WinFrom: from, WinTo: to, ProjectIds: projects, ExcludeProjectIds: ignored})
	})
	if err != nil {
		return nil, nil, err
	}
	spend, err := liveIndexQuery(ctx, "LiveWasteSpend", func(ctx context.Context) ([]db.LiveWasteSpendRow, error) {
		return d.LiveWasteSpend(ctx, db.LiveWasteSpendParams{WinFrom: from, WinTo: to, ProjectIds: projects, ExcludeProjectIds: ignored})
	})
	if err != nil {
		return nil, nil, err
	}
	releases := liveReleaseCoverage{}
	if includeReleases {
		releases, err = readLiveReleaseCoverage(q)
		if err != nil {
			return nil, nil, err
		}
	}
	return liveLeadPoints(tasks), liveWastePoints(from, to, spend, releases), nil
}

func liveLeadPoints(rows []db.LiveLeadTasksRow) []contract.LiveLeadPoint {
	// The query orders by task ID. Group by hour while keeping that order for percentile ties.
	rows = slices.Clone(rows)
	slices.SortStableFunc(rows, func(a, b db.LiveLeadTasksRow) int {
		return a.HourAt.Compare(b.HourAt)
	})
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
	var milestones contract.LiveLeadMilestones
	var releases []db.LiveLeadTasksRow
	for _, row := range rows {
		switch row.Milestone {
		case "on_site":
			milestones.OnSite++
			if row.ReleaseSample {
				releases = append(releases, row)
			}
		case "merged":
			milestones.Merged++
		case "done":
			milestones.Done++
		}
	}
	all := liveLeadSummary(rows)
	point := contract.LiveLeadPoint{
		From: hour.UTC().Format(time.RFC3339), FirstPass: all.FirstPass, SampleCount: &all.SampleCount,
		Lead: all.Lead, Cycle: all.Cycle, Milestones: &milestones,
	}
	if len(releases) > 0 {
		if len(releases) == len(rows) {
			point.ReleasesOnly = &all
		} else {
			summary := liveLeadSummary(releases)
			point.ReleasesOnly = &summary
		}
	}
	return point
}

func liveLeadSummary(rows []db.LiveLeadTasksRow) contract.LiveLeadSummary {
	var samples []contract.LiveLeadStats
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
		sample := contract.LiveLeadStats{
			QueuedMs: max(0, row.TotalMs-row.AgentMs-row.HumanMs-row.DeliveryMs),
			AgentMs:  row.AgentMs, HumanMs: row.HumanMs, P50Ms: row.TotalMs,
			Milestone: optStr(row.Milestone),
		}
		if row.DeliveryKnown {
			sample.DeliveryMs = ptr(row.DeliveryMs)
		}
		samples = append(samples, sample)
	}
	out := contract.LiveLeadSummary{
		FirstPass: liveRatio(first, classified), SampleCount: int64(len(samples)),
	}
	if len(samples) == 0 {
		return out
	}

	lead := liveLeadStats(slices.Clone(samples))
	for i := range samples {
		samples[i].P50Ms -= samples[i].HumanMs
		samples[i].HumanMs = 0
	}
	cycle := liveLeadStats(samples)
	out.Lead, out.Cycle = &lead, &cycle
	return out
}

func liveLeadStats(samples []contract.LiveLeadStats) contract.LiveLeadStats {
	slices.SortStableFunc(samples, func(a, b contract.LiveLeadStats) int { return cmp.Compare(a.P50Ms, b.P50Ms) })
	stats := samples[(len(samples)-1)/2]
	stats.P90Ms = samples[int(math.Ceil(.9*float64(len(samples))))-1].P50Ms
	return stats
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

// during returns the confirmed count and, when the exact count is unknown, its coverage gap.
func (c liveReleaseCoverage) during(hour time.Time) (int64, string) {
	end := hour.Add(time.Hour)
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
	confirmed := int64(len(tags))
	if c.historyFrom.IsZero() || hour.Before(c.historyFrom) || end.After(c.historyThrough) {
		return confirmed, "Release history unavailable for this hour"
	}
	observed := false
	for _, sighting := range c.site {
		if sighting.CoveredFrom == nil {
			if sighting.FirstSeen.Before(end) && sighting.LastSeen.After(hour) {
				return confirmed, "Site observation gap"
			}
			continue
		}
		if !sighting.CoveredFrom.After(hour) && !sighting.LastSeen.Before(end) {
			observed = true
		}
	}
	if !observed {
		return confirmed, "Site observation incomplete"
	}
	for _, release := range c.releases {
		if (release.UiOnSite == nil || isTrue(release.TimingUnknown)) && release.Published >= latestBefore &&
			release.Published < end.Format(time.RFC3339) {
			return confirmed, "Release site timing unavailable"
		}
	}
	return confirmed, ""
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
		p := contract.LiveWastePoint{From: hour.Format(time.RFC3339), ReleaseCoverageReason: reason}
		groups := map[string]*float64{}
		var billed float64
		var billedKnown, unknown bool
		for _, row := range byHour[hour] {
			if row.ExternalSpend {
				p.ReleaseCoverageReason = "Release coverage missing for some spend"
			}
			groups[row.Category] = nil
			if row.KnownRuns > 0 || row.IncompleteRuns == 0 {
				groups[row.Category] = ptr(row.Usd - row.BilledUsd)
				billed += row.BilledUsd
				billedKnown = true
			} else {
				unknown = true
			}
			p.IncompleteRuns += row.IncompleteRuns
		}
		if p.ReleaseCoverageReason == "" {
			p.Releases = ptr(n)
		} else if n > 0 {
			p.ConfirmedReleases = ptr(n)
		}
		known := func(category string) *float64 {
			value, present := groups[category]
			if !present {
				return ptr(0.0)
			}
			return value
		}
		p.DeliveredUsd, p.InProgressUsd, p.FailedUsd = known("delivered"), known("progress"), known("failed")
		p.UnattributedUsd = groups["unattributed"]
		if billedKnown || !unknown {
			p.BilledUsd = ptr(billed)
		}
		out = append(out, p)
	}
	return out
}
