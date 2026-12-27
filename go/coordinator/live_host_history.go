package main

import (
	"math"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	liveHostBucket  = 5 * time.Minute
	liveHostBuckets = 12
)

func init() { op(liveHostHistoryOperation, liveHostHistory) }

func liveHostHistory(q *Request, req *contract.LiveHostHistoryRequest) (contract.LiveHostHistoryReply, error) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	until := now.Truncate(time.Minute)
	from := until.Add(-liveHostBuckets * liveHostBucket)
	reply := contract.LiveHostHistoryReply{
		FromMs: from.UnixMilli(), BucketMs: liveHostBucket.Milliseconds(), Hosts: []contract.LiveHostHistory{},
	}
	hourly := req.Hours != nil || req.ToMs != nil || req.HostId != nil
	if hourly {
		if strings.TrimSpace(valueOr(req.HostId)) == "" {
			return reply, fail(400, "Specify hostId for hourly history")
		}
		var err error
		from, until, err = liveSeriesBounds(valueOr(req.Hours), valueOr(req.ToMs), now, req.ToMs != nil)
		if err != nil {
			return reply, err
		}
		reply.FromMs, reply.BucketMs = from.UnixMilli(), time.Hour.Milliseconds()
	}

	useSavedFocus := !hourly && !byAgent(q) && !bodyKeys(q)["projectIds"]
	scope, err := resolveAnalyticsFocusScope(q, req.ProjectIds, req.ExcludeProjectIds, useSavedFocus)
	if err != nil {
		return reply, err
	}
	records, err := hostRecords(q)
	if err != nil {
		return reply, err
	}
	observations, err := hostObservations(q)
	if err != nil {
		return reply, err
	}
	visible := make(map[string]bool, len(records)+len(observations))
	for _, h := range observations {
		visible[h.ID] = true
	}
	for _, h := range records {
		visible[h.ID] = !h.removed()
	}
	var ids []string
	if hourly {
		if !visible[*req.HostId] {
			return reply, fail(404, "Unknown host")
		}
		ids = []string{*req.HostId}
	} else {
		for id, show := range visible {
			if show {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
	}
	if len(ids) == 0 {
		return reply, nil
	}
	focused := len(scope.ProjectIds) > 0 || useSavedFocus && scope.ProjectIds != nil
	var focus []string
	if focused {
		focus = scope.ProjectIds
	}
	args := db.LiveHostStartsParams{
		Hosts: ids, FromAt: tstz(from), UntilAt: tstz(until), BucketSeconds: int32(reply.BucketMs / 1000),
		Focus: focus, Ignored: scope.ExcludeProjectIds, AgentProjects: q.seriesProjects,
	}
	if hourly {
		args.CurrentFrom, args.RecentFrom, args.AsOf = tstz(now.Truncate(time.Hour)), tstz(now.Add(-15*time.Minute)), tstz(now)
		return liveHostHourly(q, reply, args, focused, records, observations)
	}

	byHost := make(map[string][]contract.LiveHostBucket, len(ids))
	for _, id := range ids {
		buckets := make([]contract.LiveHostBucket, liveHostBuckets)
		if focused {
			for i := range buckets {
				buckets[i].OutsideStarts = ptr(int64(0))
			}
		}
		reply.Hosts = append(reply.Hosts, contract.LiveHostHistory{HostId: id, Buckets: buckets})
		byHost[id] = buckets
	}
	rows, err := q.db().LiveHostStarts(q.ctx(), args)
	if err != nil {
		return reply, err
	}
	for _, row := range rows {
		buckets := byHost[row.HostID]
		index := int(row.Bucket.Time.Sub(from) / liveHostBucket)
		buckets[index].Starts += row.Starts
		if focused {
			*buckets[index].OutsideStarts += row.Outside
		}
	}

	points := liveHostResources(q, &reply, args)
	aggregateDone := startReadPhase(q.ctx(), "host-history.aggregate")
	swapFirst := map[string]float64{} // by host, the first reading of the hour
	for _, p := range points {
		buckets := byHost[p.Host]
		index := (p.Stamp - from.UnixMilli()) / liveHostBucket.Milliseconds()
		if p.Stamp >= from.UnixMilli() && index < int64(len(buckets)) {
			recordLiveHostPoint(&buckets[index], p)
			recordLiveSwap(&buckets[index], p, swapFirst)
		}
	}
	aggregateDone(nil)
	return reply, nil
}

func validLiveReading(v *float64) bool {
	return v != nil && *v >= 0 && !math.IsInf(*v, 0)
}

// recordLiveSwap keeps the bucket's highest swap use and says whether it is trouble (contract LiveHostBucket): swap in use
// alone is not, since a host keeps what it once moved out long after its memory is free again.
func recordLiveSwap(b *contract.LiveHostBucket, p liveHostPoint, first map[string]float64) {
	if !validLiveReading(p.SwapUsed) || !validLiveReading(p.SwapTotal) || *p.SwapTotal <= 0 || *p.SwapUsed > *p.SwapTotal {
		return
	}
	if _, ok := first[p.Host]; !ok {
		first[p.Host] = *p.SwapUsed
	}
	if b.SwapUsedBytes != nil && *p.SwapUsed < *b.SwapUsedBytes {
		return
	}
	b.SwapUsedBytes, b.SwapTotalBytes, b.SwapPressure = p.SwapUsed, p.SwapTotal, nil
	switch {
	case !swapOccupancyPressure(p.Platform, p.MemoryPressureLevel):
	case *p.SwapUsed > ruleSwapUsedShare*(*p.SwapTotal):
		b.SwapPressure = ptr("high")
	case *p.SwapUsed-first[p.Host] >= liveSwapGrowth*(*p.SwapTotal):
		b.SwapPressure = ptr("growing")
	}
}

func recordLiveHostPoint(b *contract.LiveHostBucket, p liveHostPoint) {
	reading := liveHostReading(p)
	if reading.CpuLoadPct != nil && (b.CpuLoadPct == nil || *reading.CpuLoadPct > *b.CpuLoadPct) {
		b.CpuLoadPct = reading.CpuLoadPct
	}
	if reading.RamUsedPct != nil && (b.RamUsedPct == nil || *reading.RamUsedPct > *b.RamUsedPct) {
		b.RamUsedPct = reading.RamUsedPct
	}
	if reading.DiskFreeBytes != nil && (b.DiskFreeBytes == nil || *reading.DiskFreeBytes <= *b.DiskFreeBytes) {
		b.DiskFreeBytes, b.DiskTotalBytes = reading.DiskFreeBytes, reading.DiskTotalBytes
		b.DiskSeverity = nil
		// Live history also judges a reading without a total, against the floor's lower bound.
		total := b.DiskTotalBytes
		if total == nil {
			total = ptr(max(float64(contract.HostDiskFloorBytes), *b.DiskFreeBytes))
		}
		if level := diskLevel(p.Host, *b.DiskFreeBytes, total); level != nil && *level == contract.HostDiskCapacityLevelFailure {
			b.DiskSeverity = ptr("danger")
		} else if level != nil {
			b.DiskSeverity = ptr("attention")
		}
	}
}

func liveHostReading(p liveHostPoint) contract.LiveHostLatest {
	out := contract.LiveHostLatest{AtMs: p.Stamp}
	if validLiveReading(p.Load) && p.Cpus != nil && *p.Cpus > 0 {
		out.CpuLoadPct = ptr(100 * (*p.Load / float64(*p.Cpus)))
		if !validLiveReading(out.CpuLoadPct) {
			out.CpuLoadPct = nil
		}
	}
	if validLiveReading(p.MemFree) && validLiveReading(p.MemTotal) && *p.MemTotal > 0 && *p.MemFree <= *p.MemTotal {
		out.RamUsedPct = ptr(100 * (1 - *p.MemFree / *p.MemTotal))
	}
	if validLiveReading(p.DiskFree) {
		out.DiskFreeBytes, out.DiskSource = p.DiskFree, p.DiskSource
		if validLiveReading(p.DiskTotal) && *p.DiskTotal > 0 && *p.DiskFree <= *p.DiskTotal {
			out.DiskTotalBytes = p.DiskTotal
		}
	}
	return out
}
