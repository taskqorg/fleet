package main

// Cleanup rules (docs/designs/fleet-host-cleanup.md#13-rules): disk-growth and orphan over spans, leftovers,
// personal-output, cleanup-failing and run-frequency over Postgres state. Each finding becomes a problem with a bot
// owner like every other rule's. The factors are settings (FLEET_RULE_*), permissive by default.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
)

var (
	ruleDiskGrowthShare = envFloat("FLEET_RULE_DISK_GROWTH_SHARE", 0.5)
	ruleDiskGrowthBytes = envFloat("FLEET_RULE_DISK_GROWTH_BYTES", 5e9)
	ruleFrequencyFactor = envFloat("FLEET_RULE_RUN_FREQUENCY_FACTOR", 5)
	ruleFrequencyMin    = envFloat("FLEET_RULE_RUN_FREQUENCY_MIN", 50)
	ruleFrequencyEvery  = 10 * time.Minute // the frequency query reads 7 days of starts: not every minute
)

func envFloat(k string, d float64) float64 {
	if v, err := strconv.ParseFloat(envOr(k, ""), 64); err == nil && v >= 0 {
		return v
	}
	return d
}

// diskKeys: the host.disk attributes that add up to Fleet's bytes on a host.
var diskKeys = []string{"sessions_worktree", "sessions_other", "run_tmp", "tmp_owned", "releases", "harnesses", "journal", "candidates", "spool", "project_go_cache"}

// diskGrowthKeys: disk-growth watches Fleet's categories and "other" (used bytes outside every Fleet category).
var diskGrowthKeys = append(append([]string{}, diskKeys...), "other")

// diskGrowthFinding: the host's watched bytes (Fleet's categories plus "other") grew past both limits over the window.
func diskGrowthFinding(host string, evidence contract.DiskGrowthEvidence) (contract.Finding, bool) {
	var before, current float64
	_, hadBefore := evidence.Baseline.Values["other"]
	_, hasNow := evidence.Current.Values["other"]
	includeOther := hadBefore && hasNow
	for _, k := range diskGrowthKeys {
		if k == "other" && !includeOther {
			continue // an unreadable or older sample is unknown, not zero
		}
		before += evidence.Baseline.Values[k]
		current += evidence.Current.Values[k]
	}
	d := current - before
	if d <= ruleDiskGrowthBytes || d <= ruleDiskGrowthShare*before {
		return contract.Finding{}, false
	}
	evidence.Baseline.Start = chTime(evidence.Baseline.Start)
	evidence.Current.Start = chTime(evidence.Current.Start)
	f := contract.Finding{
		Rule: "disk-growth", Subject: host, Value: d, Baseline: ptr(before),
		Cause: "problem:host:" + host + ":disk-growth", HostId: ptr(host),
		Exemplars: []string{evidence.Current.TraceId, evidence.Baseline.TraceId}, DiskGrowth: &evidence,
	}
	scope := "Fleet's measured categories"
	if includeOther {
		scope += " and other files on the volume"
	}
	text(&f, fmt.Sprintf("Disk use on %s grew from %s to %s GB in a day, counting %s.", host, gb(before), gb(current), scope))
	return f, true
}

// cleanupSpanRules: disk-growth and orphan over the span table.
func cleanupSpanRules(ctx context.Context) ([]contract.Finding, error) {
	var out []contract.Finding
	names := append(append([]string{}, diskGrowthKeys...), "sessions_worktree_count", "sessions_other_count")
	keys, values := make([]string, len(names)), make([]string, len(names))
	for i, k := range names {
		keys[i] = "'" + k + "'"
		values[i] = "toFloat64OrNull(attrs['fleet.disk." + k + "'])"
	}
	var growth []struct {
		HostID string
		contract.DiskGrowthEvidence
	}
	if err := spanStore.Query(ctx, `SELECT host_id AS HostID,
	argMin(sample, tuple(start, trace_id, span_id)) AS baseline,
	argMax(sample, tuple(start, trace_id, span_id)) AS current
	FROM (SELECT host_id, start, trace_id, span_id,
		CAST(tuple(trace_id, span_id, toString(start),
			mapFilter((k, v) -> ifNull(isFinite(v), 0), mapFromArrays([`+strings.Join(keys, ", ")+`], [`+strings.Join(values, ", ")+`])))
			AS Tuple(traceId String, spanId String, start String, values Map(String, Nullable(Float64)))) AS sample
		FROM span
		WHERE name = 'host.disk' AND project_id IS NULL AND start >= now64() - toIntervalHour(25))
	GROUP BY host_id HAVING min(start) <= now64() - toIntervalHour(20)
	SETTINGS output_format_json_named_tuples_as_objects = 1`, nil, &growth); err != nil {
		return nil, err
	}
	for _, g := range growth {
		if f, ok := diskGrowthFinding(g.HostID, g.DiskGrowthEvidence); ok {
			out = append(out, f)
		}
	}
	// orphan: a run's processes outlived it (docs/designs/fleet-telemetry.md#6-rules); the run-end cleanup killed them.
	var orphans []struct {
		ExecutionID, HostID, ProjectID, TraceID string
		Orphans                                 float64
	}
	if err := spanStore.Query(ctx, `SELECT assumeNotNull(execution_id) AS ExecutionID, host_id AS HostID, ifNull(project_id, '') AS ProjectID,
	trace_id AS TraceID, toFloat64OrZero(attrs['fleet.orphans']) AS Orphans
	FROM span WHERE name = 'execution' AND execution_id IS NOT NULL AND start >= now64() - toIntervalHour(1)
		AND toFloat64OrZero(attrs['fleet.orphans']) > 0
	ORDER BY start DESC LIMIT 50`, nil, &orphans); err != nil {
		return nil, err
	}
	for _, o := range orphans {
		id := o.ExecutionID
		f := contract.Finding{Rule: "orphan", Subject: id, Value: o.Orphans, Cause: "problem:execution:" + id + ":orphans", ExecutionId: ptr(id), HostId: ptr(o.HostID), Exemplars: []string{o.TraceID}}
		if o.ProjectID != "" {
			f.ProjectId = ptr(o.ProjectID)
		}
		text(&f, fmt.Sprintf("Execution %s left %d processes running after it ended on %s; the run-end cleanup killed them.", id, int(o.Orphans), o.HostID))
		out = append(out, f)
	}
	return out, nil
}

var (
	frequencyMu       sync.Mutex
	frequencyAt       time.Time
	frequencyFindings []contract.Finding
)

// diskBudgetFinding: Fleet's bytes still reach the host's configured budget after a sweep (overDiskWatermark).
func diskBudgetFinding(h string, s inventorySummary, budget *int64) (contract.Finding, bool) {
	if budget == nil || *s.AllocatedBytes < *budget {
		return contract.Finding{}, false
	}
	f := contract.Finding{Rule: "disk-budget", Subject: h, Value: float64(*s.AllocatedBytes),
		Cause: "problem:host:" + h + ":disk-budget", HostId: &h, Exemplars: []string{}}
	text(&f, fmt.Sprintf("Fleet disk use on %s still reaches its budget of %.3g GB after a guarded sweep (%.3g GB allocated, %.3g GB eligible for cleanup).",
		h, float64(*budget)/1e9, f.Value/1e9, float64(s.IdleBytes)/1e9))
	return f, true
}

// leftoversFinding: two recorded inventories name the same cleanup candidates, and these hold at least the bytes that
// count as growth (disk-growth): teardown keeps failing or the coordinator does not know the directories. A worktree kept
// by cleanup.keepWhen is not a fault.
func leftoversFinding(h string, s inventorySummary) (contract.Finding, bool) {
	if s.Repeated == 0 || s.RepeatedBytes < ruleDiskGrowthBytes {
		return contract.Finding{}, false
	}
	f := contract.Finding{Rule: "leftovers", Subject: h, Value: float64(s.Repeated), Cause: "problem:host:" + h + ":leftovers", HostId: ptr(h), Exemplars: []string{}}
	text(&f, fmt.Sprintf("Recurring worktree cleanup candidates on %s (%d, %s GB). The coordinator classified each candidate as teardown or unknown in both of the host's last two recorded inventories. Host receipt and removal require separate evidence.",
		h, s.Repeated, gb(s.RepeatedBytes)))
	return f, true
}

// cleanupStateRules: leftovers, personal-output, cleanup-failing and run-frequency over Postgres. holders is what holds
// each host's volume (diskHolders), for the text of its disk-capacity Problem.
func cleanupStateRules(ctx context.Context, a *App) (out []contract.Finding, holders map[string]string, err error) {
	holders = map[string]string{}
	err = a.store.Read(ctx, nil, func(q *Request) error {
		personalFailures, err := q.db().RulesPersonalScriptFailures(q.ctx())
		if err != nil {
			return err
		}
		failedUploads := make(map[string]int64, len(personalFailures))
		for _, r := range personalFailures {
			failedUploads[r.ProjectID] = r.N
		}
		invs, err := q.db().RulesInventories(q.ctx())
		if err != nil {
			return err
		}
		for _, r := range invs {
			var s inventorySummary
			if json.Unmarshal(r.Inventory, &s) != nil {
				continue
			}
			h := r.HostID
			holders[h] = diskHolders(s.Disk)
			if s.BudgetSwept && s.freshAllocation(nowMs()) {
				host, err := liveHost(q, h)
				if err != nil {
					return err
				}
				if host != nil {
					if f, ok := diskBudgetFinding(h, s, host.FleetMaxBytes); ok {
						out = append(out, f)
					}
				}
			}
			if f, ok := leftoversFinding(h, s); ok {
				out = append(out, f)
			}
			for project, n := range s.Personal {
				f := contract.Finding{Rule: "personal-output", Subject: project, Value: float64(n), Cause: "problem:project:" + project + ":personal-output", ProjectId: ptr(project), HostId: ptr(h), Exemplars: append([]string{}, s.PersonalOutputTraces[project]...)}
				msg := fmt.Sprintf("%d worktrees of personal project %s on %s still hold run results (output/).", n, project, h)
				if failed := failedUploads[project]; failed > 0 {
					msg += fmt.Sprintf(" Uploads failed for %d of the project's script jobs in the last day.", failed)
					// The project-level upload finding remains visible if the host goes offline.
					f.HostId = nil
					delete(failedUploads, project)
				}
				text(&f, msg)
				out = append(out, f)
			}
		}
		for project, n := range failedUploads {
			f := contract.Finding{Rule: "personal-output", Subject: project, Value: float64(n), Cause: "problem:project:" + project + ":personal-output", ProjectId: ptr(project), Exemplars: []string{}}
			text(&f, fmt.Sprintf("Uploads failed for %d personal script jobs in %s in the last day.", n, project))
			out = append(out, f)
		}
		failing, err := q.db().RulesCleanupFailing(q.ctx())
		if err != nil {
			return err
		}
		for _, r := range failing {
			h := r.HostID
			f := contract.Finding{Rule: "cleanup-failing", Subject: h, Value: float64(r.N), Cause: "problem:host:" + h + ":cleanup-failing", HostId: ptr(h), Exemplars: []string{}}
			text(&f, fmt.Sprintf("%d worktree teardowns on %s reported a cleanup or recovery gap in the last day.", r.N, h))
			out = append(out, f)
		}
		frequencyMu.Lock()
		defer frequencyMu.Unlock()
		if time.Since(frequencyAt) >= ruleFrequencyEvery {
			rows, err := q.db().RulesRunFrequency(q.ctx())
			if err != nil {
				return err
			}
			var fs []contract.Finding
			for _, r := range rows {
				if float64(r.N) < ruleFrequencyMin || float64(r.N) <= ruleFrequencyFactor*r.Median {
					continue
				}
				subject := cleanName(r.Subject)
				f := contract.Finding{Rule: "run-frequency", Subject: subject, Value: float64(r.N), Baseline: ptr(r.Median), Cause: "problem:frequency:" + subject, Exemplars: []string{}}
				text(&f, fmt.Sprintf("%s started %d runs in the last hour; its usual hour has %.0f.", r.Subject, r.N, r.Median))
				fs = append(fs, f)
			}
			frequencyAt, frequencyFindings = time.Now(), fs
		}
		out = append(out, frequencyFindings...)
		return nil
	})
	return out, holders, err
}

func init() {
	op("telemetry_disk", telemetryDisk)
}

// telemetryDisk: the daily maximum of each host.disk reading (docs/designs/fleet-host-cleanup.md#12-disk-readings), for
// trends; host spans carry no project, so the span scope of the caller applies as in telemetry_summary.
func telemetryDisk(q *Request, r *contract.TelemetryDiskRequest) (contract.TelemetryDiskReply, error) {
	out := contract.TelemetryDiskReply{Points: []contract.TelemetryDiskPoint{}}
	if spanStore == nil {
		return out, nil
	}
	days := int64(30)
	if r.Days != nil {
		days = min(*r.Days, 365)
	}
	params := map[string]string{"d": strconv.FormatInt(days, 10)}
	where := q.spanFilter(params)
	if r.Host != nil {
		params["host"] = *r.Host
		where += " AND host_id = {host:String}"
	}
	names := append(append([]string{}, diskGrowthKeys...), "sessions_worktree_count", "sessions_other_count", "free", "total",
		"sessions_go_cache", "sessions_logs", "sessions_worktree_files", "sessions_egm", "sessions_input",
		"session_go_cache_count", "sessions_without_worktree_older_than_two_hours")
	cols := make([]string, 0, len(names))
	for _, k := range names {
		cols = append(cols, "max(toFloat64OrNull(attrs['fleet.disk."+k+"']))")
	}
	var rows []struct {
		HostID, Day string
		Values      []*float64
	}
	if fullHostDiskAccess(q) {
		if err := spanStore.Query(q.ctx(), `SELECT host_id AS HostID, toString(toDate(start)) AS Day, [`+strings.Join(cols, ", ")+`] AS Values
	FROM span WHERE name = 'host.disk' AND project_id IS NULL AND start >= now64() - toIntervalDay({d:UInt32}) AND `+where+`
	GROUP BY host_id, Day ORDER BY host_id, Day`, params, &rows); err != nil {
			return out, fail(400, "span store: "+err.Error())
		}
	}
	for _, x := range rows {
		p := contract.TelemetryDiskPoint{HostId: x.HostID, Day: x.Day, Values: map[string]float64{}}
		for i, v := range x.Values {
			if i < len(names) && v != nil {
				p.Values[names[i]] = *v
			}
		}
		out.Points = append(out.Points, p)
	}
	if err := readDiskProjectTrends(q, where, params, &out); err != nil {
		return out, fail(400, "span store: "+err.Error())
	}
	// Run-end spans carry a project: a project-scoped reader would get a part of the host's figures as their total.
	if r.Host == nil || !fullHostDiskAccess(q) {
		return out, nil
	}
	if err := freedAndKept(q.ctx(), where, params, &out); err != nil {
		return out, fail(400, "span store: "+err.Error())
	}
	return out, nil
}

// buildCategories: the fleet.cleanup.bytes.<category> names that are build caches (the executor's cache_sweep.go and
// trimUserGoCache).
var buildCategories = []string{"build", "user-go-build", "path", "modules", "xdg", "npm", "pnpm-store", "playwright"}

// freedAndKept reads one host's host.cleanup spans (docs/designs/fleet-host-cleanup.md#freed-and-kept): the bytes of
// the last 24 hours by kind, and the kept counts of the latest hourly sweep. where and params carry the caller's scope
// and the host. Every hourly sweep writes a span; one older than two hours is not current.
func freedAndKept(ctx context.Context, where string, params map[string]string, out *contract.TelemetryDiskReply) error {
	builds := make([]string, len(buildCategories))
	for i, c := range buildCategories {
		builds[i] = "toFloat64OrZero(attrs['fleet.cleanup.bytes." + c + "'])"
	}
	var freed []struct{ Spans, Bytes, Builds, Conversations float64 }
	if err := spanStore.Query(ctx, `SELECT toFloat64(countIf(mapContains(attrs, 'fleet.cleanup.bytes'))) AS Spans,
	sum(toFloat64OrZero(attrs['fleet.cleanup.bytes'])) AS Bytes,
	sum(`+strings.Join(builds, " + ")+`) AS Builds,
	sum(toFloat64OrZero(attrs['fleet.cleanup.bytes.transcripts'])) AS Conversations
	FROM span WHERE name = 'host.cleanup' AND start >= now64() - toIntervalHour(24) AND `+where, params, &freed); err != nil {
		return err
	}
	if len(freed) == 1 && freed[0].Spans > 0 {
		f := freed[0]
		out.Freed = &contract.TelemetryDiskFreed{Builds: f.Builds, Conversations: f.Conversations, Other: max(f.Bytes-f.Builds-f.Conversations, 0)}
	}
	var sweeps []struct{ Attrs map[string]string }
	if err := spanStore.Query(ctx, `SELECT attrs AS Attrs FROM span
	WHERE name = 'host.cleanup' AND attrs['fleet.cleanup.trigger'] = 'sweep' AND start >= now64() - toIntervalHour(2) AND `+where+`
	ORDER BY start DESC LIMIT 1`, params, &sweeps); err != nil {
		return err
	}
	for _, s := range sweeps {
		for k, v := range s.Attrs {
			reason, ok := strings.CutPrefix(k, "fleet.cleanup.worktrees_kept.")
			if n, err := strconv.ParseInt(v, 10, 64); ok && err == nil && n > 0 {
				if out.Kept == nil {
					out.Kept = map[string]int64{}
				}
				out.Kept[reason] = n
			}
		}
	}
	return nil
}

// Aggregate the same heartbeat observations for the chart and the short-window forecast.
// The recent five-minute buckets preserve a baseline close to one hour before the latest reading.
func readDiskHeartbeats(ctx context.Context, now int64) ([]diskHeartbeat, error) {
	var rows []diskHeartbeat
	err := spanStore.Query(ctx, `WITH
	{now:Int64} - toUnixTimestamp64Milli(start) AS age,
	if(age < 7200000, intDiv(age, 300000) * 300000, intDiv(age, 3600000) * 3600000) AS bucket,
	tuple(start, trace_id, span_id) AS sample_order,
	1 - ifNull(disk_free >= 0 AND isFinite(disk_free), 0) AS Unreadable
SELECT host_id AS HostID, attrs['fleet.disk.source'] AS Source, toUnixTimestamp64Milli(max(start)) AS At,
	Unreadable, argMax(if(Unreadable = 0, ifNull(disk_free, 0), 0), sample_order) AS Free,
	argMax(trace_id, sample_order) AS TraceID,
	argMax(ifNull(toFloat64OrNull(attrs['fleet.disk_total']), 0), sample_order) AS Total,
	argMax(attrs['fleet.disk.urgent_sweep_at'] != '', sample_order) AS Swept
FROM span
WHERE service = 'executor' AND name = 'host.heartbeat'
	AND start >= fromUnixTimestamp64Milli({since:Int64}) AND start <= fromUnixTimestamp64Milli({now:Int64})
GROUP BY host_id, bucket, Source, Unreadable ORDER BY HostID, max(start) DESC, TraceID DESC`, map[string]string{
		"now": strconv.FormatInt(now, 10), "since": strconv.FormatInt(now-diskHistoryHours*diskHourMs+1, 10),
	}, &rows)
	return rows, err
}

// Compare the latest recent inventory with prior hourly observations in the 14-day rolling window.
// This telemetry is advisory and never participates in dispatch or Problem creation.
func readDiskProjectTrends(q *Request, where string, params map[string]string, out *contract.TelemetryDiskReply) error {
	current := map[string]int64{}
	err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		hosts, err := q.db().HostLastSeen(q.ctx())
		if err != nil {
			return err
		}
		now := nowMs()
		online := map[string]bool{}
		for _, host := range hosts {
			seen := q.app.effectiveHostSeen(host.ID, timeMs(host.LastSeenAt))
			online[host.ID] = seen > 0 && now-int64(seen) < onlineMs
		}
		inventories, err := q.db().RulesInventories(q.ctx())
		if err != nil {
			return err
		}
		for _, row := range inventories {
			var snapshot inventorySummary
			if online[row.HostID] && json.Unmarshal(row.Inventory, &snapshot) == nil && snapshot.freshAllocation(now) {
				current[row.HostID] = int64(snapshot.At)
			}
		}
		return nil
	})
	if err != nil || len(current) == 0 {
		return err
	}
	var rows []struct {
		contract.DiskProjectTrend
		ReportAt int64
	}
	params["projectDiskHosts"] = clickhouseStrings(slices.Sorted(maps.Keys(current)))
	if err := spanStore.Query(q.ctx(), `WITH readings AS (
		SELECT host_id, assumeNotNull(project_id) AS project, toStartOfHour(start) AS hour,
			argMax(tuple(
				toInt64OrZero(attrs['fleet.disk.worktrees']) + toInt64OrZero(attrs['fleet.disk.sessions']) +
				toInt64OrZero(attrs['fleet.disk.project_go_cache']) + toInt64OrZero(attrs['fleet.disk.base_checkouts']),
				trace_id, toInt64OrZero(attrs['fleet.inventory.at']), attrs['fleet.disk.coverage'] = 'partial'),
				tuple(start, trace_id, span_id)) AS sample
		FROM span WHERE name = 'host.disk' AND attrs['fleet.disk.scope'] = 'project' AND project_id IS NOT NULL
			AND host_id IN {projectDiskHosts:Array(String)}
			AND start >= now64() - INTERVAL 14 DAY AND (`+where+`)
		GROUP BY host_id, project, hour
	), history AS (
		SELECT host_id, project, max(hour) AS latest, argMax(sample, hour) AS current,
			groupArrayIf(tuple(hour, sample.1), NOT sample.4) AS series
		FROM readings GROUP BY host_id, project
	), compared AS (
		SELECT host_id, project, current, arrayMap(x -> x.2, arrayFilter(x -> x.1 < latest, series)) AS prior
		FROM history WHERE NOT current.4 AND latest > toStartOfHour(now()) - INTERVAL 2 HOUR
	)
	SELECT host_id AS hostId, project AS projectId, current.1 AS allocatedBytes,
		arrayReduce('medianExact', prior) AS medianBytes, current.2 AS traceId, current.3 AS ReportAt,
		toBool(allocatedBytes > 2 * medianBytes AND allocatedBytes - medianBytes >= 1000000000) AS anomalous
	FROM compared WHERE length(prior) > 0 ORDER BY hostId, projectId
	SETTINGS output_format_json_quote_64bit_integers = 0, output_format_json_quote_64bit_floats = 0`, params, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		if at := current[row.HostId]; at != 0 && at == row.ReportAt {
			out.Projects = append(out.Projects, row.DiskProjectTrend)
		}
	}
	return nil
}
