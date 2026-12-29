package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// One point per original heartbeat. Nullable conversions preserve missing readings and measured zero.
const hostMetricColumns = `toString(start) AS at, load1 AS load1, mem_free AS memFree,
	toInt64OrNull(attrs['fleet.cpus']) AS cpus, toFloat64OrNull(attrs['fleet.mem_total']) AS memTotal,
	toFloat64OrNull(attrs['fleet.swap_used']) AS swapUsed, toFloat64OrNull(attrs['fleet.swap_total']) AS swapTotal,
	toInt64OrNull(attrs['fleet.swap_in_pages']) AS swapInPages, toInt64OrNull(attrs['fleet.swap_out_pages']) AS swapOutPages`

const hostOnsetColumns = `toInt64OrNull(attrs['fleet.memory_stall_some_us']) AS memoryStallSomeUs,
	toInt64OrNull(attrs['fleet.memory_stall_full_us']) AS memoryStallFullUs,
	nullIf(attrs['fleet.memory_onset'], '') AS memoryOnset,
	nullIf(attrs['missing.memory_onset'], '') AS memoryOnsetMissing,
	if(attrs['fleet.memory_onset'] = 'retained', toString(trace_id), NULL) AS memoryOnsetTraceId`

const executorHeartbeat = `service = 'executor' AND name = 'host.heartbeat' AND kind = 'check' AND project_id IS NULL`

func init() { op("host_metrics_series", hostMetricsSeries) }

func hostMetricsSeries(q *Request, r *contract.HostMetricsSeriesRequest) (contract.HostMetricsSeriesReply, error) {
	if strings.TrimSpace(r.HostId) == "" {
		return contract.HostMetricsSeriesReply{}, fail(400, "Specify hostId")
	}
	window := contract.HostMetricsWindow1h
	if r.Window != nil {
		window = *r.Window
	}
	hours := map[contract.HostMetricsWindow]string{
		contract.HostMetricsWindow1h: "1", contract.HostMetricsWindow6h: "6", contract.HostMetricsWindow24h: "24",
	}[window]
	if hours == "" {
		return contract.HostMetricsSeriesReply{}, fail(400, "Specify window as 1h, 6h or 24h")
	}
	if spanStore == nil {
		return contract.HostMetricsSeriesReply{}, fail(503, "Span store unavailable")
	}
	to := nowMs()
	var points []contract.HostMetricsPoint
	if err := spanStore.Query(q.ctx(), `SELECT `+hostMetricColumns+`, `+hostOnsetColumns+` FROM span WHERE `+executorHeartbeat+`
	AND host_id = {host:String} AND start >= fromUnixTimestamp64Milli({to:Int64}) - toIntervalHour({hours:UInt32})
	AND start <= fromUnixTimestamp64Milli({to:Int64})
	ORDER BY start, trace_id, span_id`, map[string]string{"host": r.HostId, "hours": hours, "to": strconv.FormatInt(to, 10)}, &points); err != nil {
		return contract.HostMetricsSeriesReply{}, fail(503, "Span store unavailable")
	}
	if points == nil {
		points = []contract.HostMetricsPoint{}
	}
	for i := range points {
		points[i].At = chTime(points[i].At)
	}
	return contract.HostMetricsSeriesReply{HostId: r.HostId, Window: window, Points: points, To: to}, nil
}

type liveHostPoint struct {
	Host                                         string
	Stamp                                        int64
	Cpus                                         *int64
	Load, MemFree, MemTotal, DiskFree, DiskTotal *float64
	SwapUsed, SwapTotal                          *float64
	Platform, MemoryPressureLevel                *string
	DiskSource                                   *string
}

func readLiveHostPoints(ctx context.Context, ids []string, from, until, liveFrom, liveUntil int64) ([]liveHostPoint, error) {
	return obs.QueryObservedRows[liveHostPoint](ctx, spanStore, `SELECT host_id AS host, toUnixTimestamp64Milli(start) AS stamp,
		load1 AS load, toInt64OrNull(attrs['fleet.cpus']) AS cpus,
		mem_free AS memFree, toFloat64OrNull(attrs['fleet.mem_total']) AS memTotal,
		disk_free AS diskFree, toFloat64OrNull(attrs['fleet.disk_total']) AS diskTotal,
		nullIf(attrs['fleet.disk.source'], '') AS diskSource,
		toFloat64OrNull(attrs['fleet.swap_used']) AS swapUsed, toFloat64OrNull(attrs['fleet.swap_total']) AS swapTotal,
		nullIf(attrs['fleet.platform'], '') AS platform, nullIf(attrs['fleet.memory_pressure_level'], '') AS memoryPressureLevel
		FROM span WHERE `+executorHeartbeat+` AND host_id IN {hosts:Array(String)}
		AND ((start >= fromUnixTimestamp64Milli({from:Int64}) AND start < fromUnixTimestamp64Milli({until:Int64}))
		  OR (start >= fromUnixTimestamp64Milli({liveFrom:Int64}) AND start < fromUnixTimestamp64Milli({liveUntil:Int64})))
		ORDER BY start, trace_id, span_id LIMIT 1 BY host_id, start`,
		map[string]string{
			"hosts": clickhouseStrings(ids), "from": strconv.FormatInt(from, 10), "until": strconv.FormatInt(until, 10),
			"liveFrom": strconv.FormatInt(liveFrom, 10), "liveUntil": strconv.FormatInt(liveUntil, 10),
		})
}

const (
	hostSaturationRule = "host-saturation"
	hostCPUHogRule     = "host-cpu-hog"
	hostSwapThrashRule = "host-swap-thrash"
)

var (
	ruleHostCPUPct    = envFloat("FLEET_RULE_HOST_CPU_PCT", 80)
	ruleHostSwapPages = envFloat("FLEET_RULE_HOST_SWAP_PAGES", 1024)
)

func swapThrashing(in, out *int64) bool {
	return in != nil && out != nil && *in > 0 && *out > 0 &&
		float64(*in) >= ruleHostSwapPages && float64(*out) >= ruleHostSwapPages
}

type hostPressureBeat struct {
	contract.HostMetricsPoint
	HostID, TraceID, Top, Workers string
	Platform, MemoryPressureLevel *string
	CPUAttrs                      map[string]string
}

func readHostPressureFindings(ctx context.Context) ([]contract.Finding, error) {
	var samples []hostPressureBeat
	if err := spanStore.Query(ctx, `SELECT `+hostMetricColumns+`, host_id AS HostID, trace_id AS TraceID,
		attrs['fleet.top'] AS Top, attrs['fleet.top_cpu_workers'] AS Workers,
		nullIf(attrs['fleet.platform'], '') AS Platform,
		nullIf(attrs['fleet.memory_pressure_level'], '') AS MemoryPressureLevel,
		mapFilter((k, v) -> startsWith(k, 'fleet.top_cpu.'), attrs) AS CPUAttrs
	FROM (
		SELECT * FROM (
			SELECT * FROM span WHERE `+executorHeartbeat+`
				AND start >= now64() - toIntervalMinute(30) AND start <= now64()
			ORDER BY start DESC, trace_id DESC, span_id DESC LIMIT 1 BY host_id, start
		)
		ORDER BY start DESC LIMIT {beats:UInt32} BY host_id
	) ORDER BY host_id, start DESC`, map[string]string{"beats": strconv.Itoa(ruleSaturationBeats)}, &samples); err != nil {
		return nil, err
	}
	var out []contract.Finding
	now := time.Now()
	for len(samples) > 0 {
		n := 1
		for n < len(samples) && samples[n].HostID == samples[0].HostID {
			n++
		}
		out = append(out, hostPressureFindings(samples[:n], now)...)
		samples = samples[n:]
	}
	return out, nil
}

func hostPressureFindings(beats []hostPressureBeat, now time.Time) []contract.Finding {
	if len(beats) < ruleSaturationBeats {
		return nil
	}
	latest := beats[0]
	topCPU := parseHostTopCPU(latest.CPUAttrs)
	consumers := hostConsumerSummary(topCPU, parseHostTop(latest.Top))
	finding := func(rule, cause string, value float64, message string) contract.Finding {
		return contract.Finding{Rule: rule, Subject: latest.HostID, Value: value,
			Cause: "problem:host:" + latest.HostID + ":" + cause, HostId: &latest.HostID,
			Exemplars: []string{latest.TraceID}, Text: ptr(message + consumers)}
	}
	var out []contract.Finding
	if maxLoad, message := hostSaturation(beats); message != "" {
		out = append(out, finding(hostSaturationRule, "saturated", maxLoad, message))
	}
	starts, consecutive := consecutiveHostBeats(beats, now)
	if !consecutive {
		return out
	}
	if hog, ok := sustainedHostCPU(beats, starts, topCPU); ok {
		message := fmt.Sprintf("Host %s had %s (PID %d, %s) use at least %.3g%% of a logical CPU across %d heartbeats. Latest CPU use was %.3g%%.",
			latest.HostID, hog.Command, hog.Pid, hostConsumerAttribution(hog.Fleet), ruleHostCPUPct, len(beats), hog.CpuPct)
		out = append(out, finding(hostCPUHogRule, "cpu-hog", hog.CpuPct, message))
	}
	if !slices.ContainsFunc(beats, func(b hostPressureBeat) bool {
		return !swapThrashing(b.SwapInPages, b.SwapOutPages)
	}) {
		message := fmt.Sprintf("Host %s actively thrashed swap. At least %.0f pages moved in each direction in each of the last %d heartbeats. Latest paging was %d pages in and %d out.",
			latest.HostID, ruleHostSwapPages, len(beats), *latest.SwapInPages, *latest.SwapOutPages)
		out = append(out, finding(hostSwapThrashRule, "swap-thrash", float64(min(*latest.SwapInPages, *latest.SwapOutPages)), message))
	}
	return out
}

func hostSaturation(beats []hostPressureBeat) (float64, string) {
	var loadHot, memHot, swapHot int
	var maxLoad float64
	for _, b := range beats {
		overLoad := b.Load1 != nil && b.Cpus != nil && *b.Cpus > 0 && *b.Load1 > float64(*b.Cpus)
		lowMem := b.MemFree != nil && b.MemTotal != nil && *b.MemTotal > 0 && *b.MemFree < ruleMemFreeShare*(*b.MemTotal)
		overSwap := hostSwapOccupied(b)
		if !overLoad && !lowMem && !overSwap {
			return 0, ""
		}
		if overLoad {
			loadHot++
		}
		if lowMem {
			memHot++
		}
		if overSwap {
			swapHot++
		}
		if b.Load1 != nil {
			maxLoad = max(maxLoad, *b.Load1)
		}
	}
	latest := beats[0]
	message := fmt.Sprintf("Host %s is saturated. In the last %d heartbeats, one-minute load exceeded the CPU count in %d, free memory fell below %.3g%% in %d, and swap use exceeded %.3g%% in %d.",
		latest.HostID, len(beats), loadHot, ruleMemFreeShare*100, memHot, ruleSwapUsedShare*100, swapHot)
	if hostSwapOccupied(latest) {
		message += fmt.Sprintf(" Latest swap use %s/%s GB.", gb(*latest.SwapUsed), gb(*latest.SwapTotal))
	}
	return maxLoad, message
}

func hostSwapOccupied(b hostPressureBeat) bool {
	return swapOccupancyPressure(b.Platform, b.MemoryPressureLevel) && b.SwapUsed != nil && b.SwapTotal != nil && *b.SwapTotal > 0 && *b.SwapUsed > ruleSwapUsedShare*(*b.SwapTotal)
}

func consecutiveHostBeats(beats []hostPressureBeat, now time.Time) ([]time.Time, bool) {
	starts := make([]time.Time, len(beats))
	for i, b := range beats {
		at, err := time.Parse(time.RFC3339Nano, chTime(b.At))
		if err != nil || i == 0 && (at.After(now) || now.Sub(at) >= ruleHostSilent) ||
			i > 0 && (!starts[i-1].After(at) || starts[i-1].Sub(at) > 90*time.Second) {
			return nil, false
		}
		starts[i] = at
	}
	return starts, true
}

func parseHostTopCPU(attrs map[string]string) []contract.HostCPUConsumer {
	var data strings.Builder
	for i := 0; ; i++ {
		part, ok := attrs["fleet.top_cpu."+strconv.Itoa(i)]
		if !ok {
			break
		}
		data.WriteString(part)
	}
	var top []contract.HostCPUConsumer
	if err := json.Unmarshal([]byte(data.String()), &top); err != nil || len(top) > 5 {
		return nil
	}
	return top
}

func sustainedHostCPU(beats []hostPressureBeat, starts []time.Time, latest []contract.HostCPUConsumer) (contract.HostCPUConsumer, bool) {
	candidates := append([]contract.HostCPUConsumer(nil), latest...)
	for i, b := range beats {
		var workers []int64
		if json.Unmarshal([]byte(b.Workers), &workers) != nil {
			return contract.HostCPUConsumer{}, false
		}
		top := latest
		if i > 0 {
			top = parseHostTopCPU(b.CPUAttrs)
		}
		elapsed := starts[0].Sub(starts[i]).Seconds()
		candidates = slices.DeleteFunc(candidates, func(c contract.HostCPUConsumer) bool {
			// The guest that runs our CI jobs is a worker, which no run marker shows.
			return c.User == "fleet-ci-vm" || slices.Contains(workers, c.Pid) || !slices.ContainsFunc(top, func(p contract.HostCPUConsumer) bool {
				return p.Pid > 0 && p.Pid == c.Pid && p.User == c.User && p.Command == c.Command && p.CpuPct > 0 && p.CpuPct >= ruleHostCPUPct &&
					math.Abs(c.AgeSeconds-p.AgeSeconds-elapsed) <= 2
			})
		})
		if len(candidates) == 0 {
			return contract.HostCPUConsumer{}, false
		}
	}
	if len(candidates) == 0 {
		return contract.HostCPUConsumer{}, false
	}
	return candidates[0], true
}

func hostConsumerAttribution(fleet bool) string {
	if fleet {
		return "fleet"
	}
	return "external"
}

func hostConsumerSummary(cpu []contract.HostCPUConsumer, ram []contract.HostConsumer) string {
	cpuText, ramText := make([]string, 0, 3), make([]string, 0, 3)
	for _, p := range cpu[:min(3, len(cpu))] {
		cpuText = append(cpuText, fmt.Sprintf("%s %.3g%% (%s)", p.Command, p.CpuPct, hostConsumerAttribution(p.Fleet)))
	}
	for _, p := range ram[:min(3, len(ram))] {
		ramText = append(ramText, fmt.Sprintf("%s %s GB (%s)", p.Command, gb(p.MemBytes), hostConsumerAttribution(p.Fleet != nil && *p.Fleet)))
	}
	summary := ""
	if len(cpuText) > 0 {
		summary += " Latest top CPU consumers: " + strings.Join(cpuText, ", ") + "."
	}
	if len(ramText) > 0 {
		summary += " Latest top RAM consumers: " + strings.Join(ramText, ", ") + "."
	}
	return summary
}

// The host and time bounds are parameters. One row per original sample time prevents duplicate delivery from
// supplying extra evidence. Choose one observation deterministically when duplicates disagree.
func readHostHealth(ctx context.Context, host string, from, to int64) ([]hostHealthSample, error) {
	var rows []hostHealthSample
	if spanStore == nil {
		return nil, fmt.Errorf("span store unavailable")
	}
	err := spanStore.Query(ctx, `SELECT toString(start) AS at, host_id AS HostID, toString(trace_id) AS TraceID,
		nullIf(attrs['fleet.platform'], '') AS platform,
		mem_free AS memFree, toFloat64OrNull(attrs['fleet.mem_total']) AS memTotal,
		toFloat64OrNull(attrs['fleet.swap_used']) AS swapUsed, toFloat64OrNull(attrs['fleet.swap_total']) AS swapTotal,
		disk_free AS diskFree, toFloat64OrNull(attrs['fleet.work_disk_free']) AS workDiskFree,
		nullIf(attrs['fleet.memory_pressure_level'], '') AS memoryPressureLevel,
		toFloat64OrNull(attrs['fleet.psi.memory_some_avg10']) AS memorySomeAvg10,
		toFloat64OrNull(attrs['fleet.psi.memory_full_avg10']) AS memoryFullAvg10,
		toFloat64OrNull(attrs['fleet.psi.cpu_some_avg10']) AS cpuSomeAvg10,
		toFloat64OrNull(attrs['fleet.psi.io_some_avg10']) AS ioSomeAvg10,
		toFloat64OrNull(attrs['fleet.psi.io_full_avg10']) AS ioFullAvg10,
		arrayMap(i -> attrs[concat('fleet.top_rss.', toString(i))], range(5)) AS Consumers
	FROM span WHERE `+executorHeartbeat+`
		AND ({host:String} = '' OR host_id = {host:String})
		AND start >= fromUnixTimestamp64Milli({from:Int64}) AND start < fromUnixTimestamp64Milli({to:Int64}) + INTERVAL 1 MILLISECOND
	ORDER BY host_id, start, trace_id, span_id LIMIT 1 BY host_id, start`, map[string]string{
		"host": host, "from": strconv.FormatInt(from, 10), "to": strconv.FormatInt(to, 10),
	}, &rows)
	for i := range rows {
		rows[i].At = chTime(rows[i].At)
		for _, raw := range rows[i].Consumers {
			var consumer contract.HostRSSConsumer
			if json.Unmarshal([]byte(raw), &consumer) == nil && consumer.Command != "" && consumer.ResidentBytes >= 0 {
				rows[i].TopRss = append(rows[i].TopRss, consumer)
			}
		}
	}
	return rows, err
}
