package main

import (
	"math/bits"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func liveHostHourly(q *Request, reply contract.LiveHostHistoryReply, args db.LiveHostStartsParams, focused bool, records []hostRecord, observations []hostObservation) (contract.LiveHostHistoryReply, error) {
	host := args.Hosts[0]
	asOf := args.AsOf.Time
	first, end := args.FromAt.Time, args.UntilAt.Time
	hourly := &contract.LiveHostHourly{
		HostId: host, AsOfMs: asOf.UnixMilli(),
		StartsSource: "execution.started_at", ResourceSource: "host.heartbeat",
		Points:    make([]contract.LiveHostInterval, int(end.Sub(first)/time.Hour)),
		Current:   liveHostInterval(args.CurrentFrom.Time, asOf, focused),
		Recent15m: liveHostInterval(args.RecentFrom.Time, asOf, focused),
	}
	reply.Hourly = hourly
	for i := range hourly.Points {
		from := first.Add(time.Duration(i) * time.Hour)
		hourly.Points[i] = liveHostInterval(from, from.Add(time.Hour), focused)
	}
	rows, err := q.db().LiveHostStarts(q.ctx(), args)
	if err != nil {
		return reply, err
	}
	for _, row := range rows {
		var interval *contract.LiveHostInterval
		switch row.WindowKind {
		case "closed":
			interval = &hourly.Points[int(row.Bucket.Time.Sub(first)/time.Hour)]
		case "current":
			interval = &hourly.Current
		case "recent":
			interval = &hourly.Recent15m
		}
		interval.Starts += row.Starts
		if row.Starts > 0 {
			interval.StartsByHarness[row.Harness] = row.Starts
		}
		if focused {
			*interval.OutsideStarts += row.Outside
			if row.Outside > 0 {
				interval.OutsideStartsByHarness[row.Harness] = row.Outside
			}
		}
	}
	if fullAccess(q.person) {
		hourly.Capacity, err = liveHostCapacity(q, host, asOf.UnixMilli(), records, observations)
		if err != nil {
			return reply, err
		}
	}
	points := liveHostResources(q, &reply, args)
	aggregateDone := startReadPhase(q.ctx(), "host-history.aggregate")
	applyLiveHostResources(hourly, points)
	aggregateDone(nil)
	return reply, nil
}

func liveHostInterval(from, to time.Time, focused bool) contract.LiveHostInterval {
	out := contract.LiveHostInterval{
		FromMs: from.UnixMilli(), ToMs: to.UnixMilli(),
		ExpectedMinutes: int64((to.Sub(from) + time.Minute - time.Millisecond) / time.Minute),
		StartsByHarness: make(map[string]int64),
	}
	if focused {
		out.OutsideStarts = ptr(int64(0))
		out.OutsideStartsByHarness = make(map[string]int64)
	}
	return out
}

func liveHostResources(q *Request, reply *contract.LiveHostHistoryReply, args db.LiveHostStartsParams) []liveHostPoint {
	if !fullAccess(q.person) {
		reply.ResourceError = ptr("Resource history requires full access")
		return nil
	}
	var liveFrom, liveUntil int64
	if args.AsOf.Valid {
		liveFrom = min(args.CurrentFrom.Time.UnixMilli(), args.RecentFrom.Time.UnixMilli())
		liveUntil = args.AsOf.Time.UnixMilli()
	}
	if spanStore != nil {
		points, err := readLiveHostPoints(q.ctx(), args.Hosts, args.FromAt.Time.UnixMilli(), args.UntilAt.Time.UnixMilli(), liveFrom, liveUntil)
		if err == nil {
			return points
		}
	}
	reply.ResourceError = ptr("Resource history unavailable")
	return nil
}

func applyLiveHostResources(h *contract.LiveHostHourly, points []liveHostPoint) {
	closed := make([]liveHostCoverage, len(h.Points))
	var current, recent liveHostCoverage
	from, until := h.Points[0].FromMs, h.Points[len(h.Points)-1].ToMs
	for _, point := range points {
		p := liveHostReading(point)
		if p.AtMs >= from && p.AtMs < until {
			i := (p.AtMs - from) / time.Hour.Milliseconds()
			closed[i].add(&h.Points[i], p)
		}
		if p.AtMs >= h.Current.FromMs && p.AtMs < h.AsOfMs {
			current.add(&h.Current, p)
		}
		if p.AtMs >= h.Recent15m.FromMs && p.AtMs < h.AsOfMs {
			recent.add(&h.Recent15m, p)
			if h.AsOfMs-p.AtMs < hostLoadStaleMs && (h.Latest == nil || p.AtMs > h.Latest.AtMs) {
				h.Latest = &p
			}
		}
	}
}

// One bit per minute cell. Repeated samples in a cell can change its extremum but cannot fill another cell.
type liveHostCoverage struct{ cpu, ram, disk uint64 }

func (c *liveHostCoverage) add(x *contract.LiveHostInterval, p contract.LiveHostLatest) {
	cell := uint64(1) << ((p.AtMs - x.FromMs) / time.Minute.Milliseconds())
	recordHostExtremum(&x.CpuLoadPct, p.CpuLoadPct, p.AtMs, cell, &c.cpu, false)
	recordHostExtremum(&x.RamUsedPct, p.RamUsedPct, p.AtMs, cell, &c.ram, false)
	if recordHostExtremum(&x.DiskFreeBytes, p.DiskFreeBytes, p.AtMs, cell, &c.disk, true) {
		x.DiskTotalBytes, x.DiskSource = p.DiskTotalBytes, p.DiskSource
	}
}

func recordHostExtremum(dst **contract.LiveHostExtremum, value *float64, at int64, cell uint64, coverage *uint64, minimum bool) bool {
	if value == nil {
		return false
	}
	*coverage |= cell
	count := int64(bits.OnesCount64(*coverage))
	if *dst == nil || minimum && *value < (*dst).Value || !minimum && *value > (*dst).Value {
		*dst = &contract.LiveHostExtremum{Value: *value, AtMs: at, ObservedMinutes: count}
		return true
	}
	(*dst).ObservedMinutes = count
	return false
}

func liveHostCapacity(q *Request, host string, now int64, records []hostRecord, observations []hostObservation) (*contract.LiveHostCapacity, error) {
	rows, err := q.db().RunningByHostHarness(q.ctx())
	if err != nil {
		return nil, err
	}
	slots := &contract.LiveHostCapacity{}
	for _, r := range rows {
		if r.HostID == host {
			slots.OccupiedSlots += int64(r.N)
		}
	}
	i := slices.IndexFunc(records, func(r hostRecord) bool { return r.ID == host })
	var configuredLimit *int64
	if i >= 0 {
		configuredLimit = records[i].MaxConcurrent
	}
	j := slices.IndexFunc(observations, func(o hostObservation) bool { return o.ID == host })
	var load *contract.HostLoadReading
	if j >= 0 {
		obs := observations[j]
		seen := q.app.effectiveHostSeen(host, valueOr(obs.LastSeenAt))
		if seen > 0 && float64(now)-seen < hostStaleMs {
			if reading := q.app.effectiveHostLoad(host, obs.Load); usableHostLoad(reading, now) {
				load = &contract.HostLoadReading{Cpus: reading.Cpus}
			}
		}
	}
	slots.SlotLimit = hostSlotLimit(configuredLimit, i >= 0, load)
	if slots.SlotLimit != nil {
		slots.FreeSlots = ptr(max(0, *slots.SlotLimit-slots.OccupiedSlots))
	}
	return slots, nil
}
