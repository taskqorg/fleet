package main

import (
	"math"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	liveHostBucket  = 5 * time.Minute
	liveHostBuckets = 12
)

func init() { op("live_host_history", liveHostHistory) }

func liveHostHistory(q *Request, _ *contract.LiveHostHistoryRequest) (contract.LiveHostHistoryReply, error) {
	until := time.Now().UTC().Truncate(time.Minute)
	from := until.Add(-liveHostBuckets * liveHostBucket)
	reply := contract.LiveHostHistoryReply{
		FromMs: from.UnixMilli(), BucketMs: liveHostBucket.Milliseconds(), Hosts: []contract.LiveHostHistory{},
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
	for id, show := range visible {
		if show {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return reply, nil
	}
	byHost := make(map[string][]contract.LiveHostBucket, len(ids))
	for _, id := range ids {
		buckets := make([]contract.LiveHostBucket, liveHostBuckets)
		reply.Hosts = append(reply.Hosts, contract.LiveHostHistory{HostId: id, Buckets: buckets})
		byHost[id] = buckets
	}
	rows, err := q.db().LiveHostStarts(q.ctx(), db.LiveHostStartsParams{
		Hosts: ids, FromAt: pgtype.Timestamptz{Time: from, Valid: true}, UntilAt: pgtype.Timestamptz{Time: until, Valid: true},
	})
	if err != nil {
		return reply, err
	}
	for _, row := range rows {
		if row.HostID != nil {
			buckets := byHost[*row.HostID]
			index := int(row.Bucket.Time.Sub(from) / liveHostBucket)
			if index >= 0 && index < len(buckets) {
				buckets[index].Starts = row.Starts
			}
		}
	}

	// Retained projectless system telemetry requires full access. Scoped starts remain available to other callers.
	if !fullAccess(q.person) {
		reply.ResourceError = ptr("Resource history requires full access")
		return reply, nil
	}
	if spanStore == nil {
		reply.ResourceError = ptr("Resource history unavailable")
		return reply, nil
	}
	points, err := readLiveHostPoints(q.ctx(), ids, from.UnixMilli(), until.UnixMilli())
	if err != nil {
		reply.ResourceError = ptr("Resource history unavailable")
		return reply, nil
	}
	swapFirst := map[string]float64{} // by host, the first reading of the hour
	for _, p := range points {
		buckets := byHost[p.Host]
		index := (p.Stamp - from.UnixMilli()) / liveHostBucket.Milliseconds()
		if p.Stamp >= from.UnixMilli() && index < int64(len(buckets)) {
			recordLiveHostPoint(&buckets[index], p)
			recordLiveSwap(&buckets[index], p, swapFirst)
		}
	}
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
	if validLiveReading(p.Load) && p.Cpus != nil && *p.Cpus > 0 {
		value := 100 * *p.Load / float64(*p.Cpus)
		if !math.IsInf(value, 0) && (b.CpuLoadPct == nil || value > *b.CpuLoadPct) {
			b.CpuLoadPct = &value
		}
	}
	if validLiveReading(p.MemFree) && validLiveReading(p.MemTotal) && *p.MemTotal > 0 && *p.MemFree <= *p.MemTotal {
		value := 100 * (1 - *p.MemFree / *p.MemTotal)
		if b.RamUsedPct == nil || value > *b.RamUsedPct {
			b.RamUsedPct = &value
		}
	}
	if validLiveReading(p.DiskFree) && (b.DiskFreeBytes == nil || *p.DiskFree <= *b.DiskFreeBytes) {
		b.DiskFreeBytes, b.DiskTotalBytes = p.DiskFree, nil
		if validLiveReading(p.DiskTotal) && *p.DiskTotal > 0 && *p.DiskFree <= *p.DiskTotal {
			b.DiskTotalBytes = p.DiskTotal
		}
		b.DiskSeverity = nil
		// Live history also judges a reading without a total, against the floor's lower bound.
		total := b.DiskTotalBytes
		if total == nil {
			total = ptr(max(float64(contract.HostDiskFloorBytes), *p.DiskFree))
		}
		if level := diskLevel(p.Host, *p.DiskFree, total); level != nil && *level == contract.HostDiskCapacityLevelFailure {
			b.DiskSeverity = ptr("danger")
		} else if level != nil {
			b.DiskSeverity = ptr("attention")
		}
	}
}
