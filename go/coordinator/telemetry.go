// Telemetry (docs/designs/fleet-telemetry.md): the coordinator's own spans, the span route hosts post to, and the
// telemetry operations. Spans wait in a file on this disk until ClickHouse has them; with no ClickHouse configured they
// are dropped and counted.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/errtrack"
	"fleet/obs"

	_ "modernc.org/sqlite" // the span store (obs)
)

var (
	spanStore  *obs.ClickHouse // nil: no span store
	spanWriter *obs.Writer
)

// clickhouseFromEnv: FLEET_CLICKHOUSE_URL (default http://127.0.0.1:9480 when the env file exists), credentials from
// FLEET_CLICKHOUSE_ENV (default ~/.config/fleet/clickhouse.env: CLICKHOUSE_DB, CLICKHOUSE_USER, CLICKHOUSE_PASSWORD, the
// file the ClickHouse Quadlet reads). FLEET_CLICKHOUSE_URL=off turns telemetry off.
func clickhouseFromEnv() *obs.ClickHouse {
	u := os.Getenv("FLEET_CLICKHOUSE_URL")
	if u == "off" {
		return nil
	}
	f := os.Getenv("FLEET_CLICKHOUSE_ENV")
	if f == "" {
		h, _ := os.UserHomeDir()
		f = filepath.Join(h, ".config/fleet/clickhouse.env")
	}
	vals := map[string]string{}
	if b, err := os.ReadFile(f); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(l, "export ")), "="); ok {
				vals[k] = strings.Trim(v, `'"`)
			}
		}
		if u == "" {
			u = "http://127.0.0.1:9480"
		}
	}
	if u == "" {
		return nil
	}
	db := vals["CLICKHOUSE_DB"]
	if db == "" {
		db = "fleet"
	}
	return &obs.ClickHouse{URL: u, Database: db, User: vals["CLICKHOUSE_USER"], Password: vals["CLICKHOUSE_PASSWORD"]}
}

// spanStorePath is the file of the spans that wait for ClickHouse. A build without a release uses its own temporary one:
// a trial coordinator on pds18 must never take the released coordinator's file.
func spanStorePath() (string, error) {
	dir := "/home/fleet/data/telemetry"
	if version == "dev" {
		var err error
		if dir, err = os.MkdirTemp("", "fleet-telemetry-"); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "spans.sqlite"), nil
}

// spanDiskLow: placement refuses new work on the host of the span store for its disk (placementDiskFloor).
func spanDiskLow(dir string) bool {
	free, total, err := diskFree(dir)
	return err == nil && placementDiskRefusal(pds18Host(), &free, &total) != ""
}

// stopTelemetry ends the span writer after its last write to the store (main, on SIGTERM).
var stopTelemetry = func() {}

// startTelemetry: called by main before the other starters, so every loop's first span already has the identity and sink.
func startTelemetry(ctx context.Context, a *App) {
	{
		obs.Service, obs.Version, obs.HostID = "coordinator", version, pds18Host()
		if obs.HostID == "" {
			obs.HostID, _ = os.Hostname()
		}
		// Unexpected errors and panics go to Bugsink (docs/designs/fleet-error-tracking.md); no DSN, no events.
		if err := errtrack.Start(os.Getenv("FLEET_BUGSINK_DSN"), "coordinator", obs.HostID, version); err != nil {
			log.Printf("error tracking off: %v", err)
		}
		spanStore = clickhouseFromEnv()
		path, err := spanStorePath()
		if err != nil {
			log.Printf("telemetry store: %v", err)
		}
		spanWriter = &obs.Writer{CH: spanStore, Path: path, DiskLow: func() bool { return spanDiskLow(filepath.Dir(path)) }, Fails: 3,
			OnDown: func() { telemetryProblem(ctx, a, true) },
			OnUp:   func(int64) { telemetryProblem(ctx, a, false) }}
		if spanStore == nil {
			obs.SetSink(func(*obs.Span) { spanWriter.Discard(1) }) // telemetry off: dropped and counted
			return
		}
		wctx, cancel := context.WithCancel(context.Background())
		stopTelemetry = func() { a.store.meter.writeOut(); cancel(); spanWriter.Wait(2 * time.Second) }
		spanWriter.Run(wctx)
		obs.SetSink(spanWriter.Add)
		every(ctx, "", time.Minute, func(context.Context) error { a.store.meter.writeOut(); return nil })
	}
}

func init() {
	// Spans from executors and gateways (fleet-telemetry.md §4). Under /api/hosts/ for host-secret auth; rows naming
	// another host, or an execution not on this host, are refused (counted in skipped).
	hostRoute(contract.RouteSpans, replyOf[contract.SpanBatchRequest, contract.SpanBatchReply](hostSpans))
	op("telemetry_summary", telemetrySummary)
	op("telemetry_trace", telemetryTrace)
}

const telemetryDatabaseCause = "problem:telemetry:clickhouse"

// telemetryProblem opens or closes problem:telemetry:clickhouse (3 failed attempts in a row; closed on the next stored
// group). A loss is its own finding (rule unknown).
func telemetryProblem(ctx context.Context, a *App, open bool) {
	err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if open {
			return problemRaise(q, "direct", Problem{
				Cause: telemetryDatabaseCause, Severity: contract.ProblemSeverityCritical,
				Text: "Telemetry: spans do not reach ClickHouse. They are waiting on the coordinator's disk and go in when ClickHouse and the store work again (telemetry_summary: waiting; the coordinator's log names the error).",
			})
		}
		return problemClose(q, telemetryDatabaseCause)
	})
	if err != nil && ctx.Err() == nil {
		log.Printf("telemetry problem: %v", err)
	}
}

// hostService: the services a host may write spans as.
func hostService(s string) bool {
	return s == "executor" || s == "gateway" || s == "fleet-update" || strings.HasPrefix(s, "harness:")
}

// Attribute the HTTP span only after the host's command/execution binding has been proved.
func bindToolHTTPSpan(q *Request, execution, project, operation string) {
	s := obs.From(q.ctx())
	if s == nil || execution == "" {
		return
	}
	s.ExecutionID, s.ProjectID = &execution, agentOpt(project)
	if _, known := contract.Operations[operation]; known {
		s.Set("fleet.operation", operation)
	}
}

// Caller role and task are coordinator-derived, never taken from tool arguments.
func bindToolCallerSpan(q *Request, task, role string) {
	if s := obs.From(q.ctx()); s != nil {
		s.TaskID = strPtr(task)
		s.Set("fleet.caller_role", firstString(role, "agent"))
	}
}

func nameHTTPSpan(ctx context.Context, name string) {
	if s := obs.From(ctx); s != nil && s.Kind == obs.KindServer {
		s.Set("fleet.operation", name)
	}
}

// setHTTPSpanAttr tags the request's server span; values are fixed words, never request data.
func setHTTPSpanAttr(ctx context.Context, key, value string) {
	if s := obs.From(ctx); s != nil && s.Kind == obs.KindServer {
		s.Set(key, value)
	}
}

// observePhase times one stage of an operation as a child span (stage names, like boot.*, carry no request data).
// Server span time outside its phase spans is the surrounding request handling.
func observePhase(ctx context.Context, name string, f func(context.Context) error) error {
	ctx, span := obs.Start(ctx, name, obs.KindInternal)
	err := f(ctx)
	span.End(err)
	return err
}

// observeBrowserRequestArrival records entry independently of the server span's completion.
func observeBrowserRequestArrival(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if s := obs.From(ctx); s != nil && s.ParentSpanID != "" &&
			r.Header.Get("Sec-Fetch-Site") == "same-origin" && browserArrivalRoute(r) {
			_, arrival := obs.Start(ctx, "browser.request.arrival", obs.KindCheck)
			arrival.End(nil)
		}
		next.ServeHTTP(w, r)
	})
}

func browserArrivalRoute(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost:
		if name, ok := strings.CutPrefix(r.URL.Path, "/api/ops/"); ok {
			_, known := operations[name]
			return known
		}
		return r.URL.Path == "/api/tools"
	case http.MethodGet:
		id, result := strings.CutPrefix(r.URL.Path, "/api/results/")
		return r.URL.Path == "/home" || r.URL.Path == "/ui-release.json" ||
			(result && id != "" && !strings.Contains(id, "/"))
	}
	return false
}

// spanName returns the known operation or the normalized route, after the mux served the request.
func spanName(r *http.Request) string {
	if r.URL.Path == "/api/stream" {
		return "" // a stream lasts as long as the tab: no span, it would only skew latency
	}
	if strings.HasPrefix(r.Pattern, "POST /api/hosts/") {
		return r.Pattern
	}
	switch r.Pattern {
	case "POST /api/ops/{name}", "POST /api/apps/ops/{name}":
		n := r.PathValue("name")
		if _, ok := operations[n]; ok {
			return n
		}
	case "":
		return "unmatched"
	}
	if s := obs.From(r.Context()); s != nil {
		if n := s.Attrs["fleet.operation"]; n != "" {
			return n
		}
	}
	return r.Pattern
}

func hostSpans(q *Request, b *contract.SpanBatchRequest) (any, error) {
	// The host drops a batch only for a refusal that says batchId (executor/spans.go: spanBatchRefused).
	if b.BatchId == "" || len(b.Spans) > 5000 {
		return nil, fail(400, "Expected batchId and at most 5000 spans")
	}
	host := hostOf(q)
	type run struct{ project, task, experiment, account *string }
	// The executions the batch names that run on this host, in one query; any other execution id is skipped.
	ids := []string{}
	for _, raw := range b.Spans {
		var x struct {
			E *string `json:"execution_id"`
		}
		if json.Unmarshal(raw, &x) == nil && x.E != nil {
			ids = append(ids, *x.E)
		}
	}
	execs := map[string]*run{}
	if len(ids) > 0 {
		rs, err := db.New(q.app.store.pool).TelemetryHostExecutions(q.ctx(), db.TelemetryHostExecutionsParams{Ids: ids, HostID: host})
		if err != nil {
			return nil, err // the host retries the batch
		}
		for _, r := range rs {
			execs[r.ID] = &run{r.ProjectID, r.TaskID, r.ExperimentID, r.AccountID}
		}
	}
	var buf bytes.Buffer
	skipped := 0
	for _, raw := range b.Spans {
		var s obs.Span
		if json.Unmarshal(raw, &s) != nil || s.HostID != host || !obs.Valid(&s) || !hostService(s.Service) {
			skipped++
			continue
		}
		if q.host.TelemetryOnly && (s.Service != "executor" || s.Kind != obs.KindCheck ||
			(s.Name != "host.heartbeat" && s.Name != "host.memory.sample" && s.Name != "process.reading" && s.Name != "telemetry.gap") || s.ExecutionID != nil) {
			skipped++
			continue
		}
		// The work identity comes from the execution row, never from the host: a host cannot write into a project's view.
		s.ProjectID, s.TaskID, s.ExperimentID, s.AccountID = nil, nil, nil, nil
		if s.ExecutionID != nil {
			r := execs[*s.ExecutionID]
			if r == nil {
				skipped++
				continue
			}
			s.ProjectID, s.TaskID, s.ExperimentID, s.AccountID = r.project, r.task, r.experiment, r.account
		}
		js, _ := json.Marshal(&s)
		buf.Write(js)
		buf.WriteByte('\n')
		if s.Name == "host.heartbeat" && s.Kind == obs.KindCheck {
			loadObs := spanHostLoad(&s, nowMs())
			if loadObs != nil {
				if q.app != nil && q.app.recordHostLoad(host, loadObs, true) {
					q.app.wakeDispatch()
				}
			}
		}
	}
	accepted := len(b.Spans) - skipped
	if accepted > 0 && spanStore == nil {
		if spanWriter != nil {
			spanWriter.Discard(accepted) // telemetry off: dropped and counted, the host does not retry
		}
	} else if accepted > 0 {
		if err := spanWriter.AddBatch(host+":"+b.BatchId, accepted, buf.Bytes()); err != nil {
			log.Printf("telemetry: host spans: %v", err)
			return nil, fail(503, "Span store unavailable") // the host keeps the batch
		}
	}
	return contract.SpanBatchReply{Accepted: int64(accepted), Skipped: int64(skipped)}, nil
}

func spanHostLoad(s *obs.Span, fallbackNow int64) *hostLoadObservation {
	if s == nil {
		return nil
	}
	atMs := fallbackNow
	var memSampleAt int64
	if t, err := time.Parse(obs.TimeFormat, s.Start); err == nil {
		atMs = t.UnixMilli()
		memSampleAt = atMs
	}
	if sample, err := strconv.ParseInt(s.Attrs["fleet.mem_sample_at"], 10, 64); err == nil && sample > 0 {
		memSampleAt = sample
	}
	l := &hostLoadObservation{Load1: s.Load1, MemFree: s.MemFree, MemSampleAt: memSampleAt, MemPressureAt: memSampleAt,
		MemTimeUncertain: memSampleAt > fallbackNow, DiskFree: s.DiskFree, UpdatedAt: atMs}
	if raw := s.Attrs["fleet.cpus"]; raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			l.Cpus = &n
		}
	}
	if raw := s.Attrs["fleet.mem_total"]; raw != "" {
		if n, err := strconv.ParseFloat(raw, 64); err == nil && n > 0 {
			l.MemTotal = &n
		}
	}
	if l.MemFree == nil || l.MemTotal == nil {
		l.MemSampleAt, l.MemTimeUncertain = 0, false
		l.MemPressureAt = 0
	}
	// Host cleanup readings (docs/designs/fleet-host-cleanup.md#5-readings): bytes; absent when not collected.
	for attr, dst := range map[string]**float64{"fleet.swap_used": &l.SwapUsed, "fleet.swap_total": &l.SwapTotal,
		"fleet.mem_compressed": &l.MemCompressed, "fleet.tmp_used": &l.TmpUsed, "fleet.tmp_total": &l.TmpTotal} {
		if n, err := strconv.ParseFloat(s.Attrs[attr], 64); err == nil && n >= 0 {
			*dst = &n
		}
	}
	l.Top = parseHostTop(s.Attrs["fleet.top"])
	l.TopCpu = parseHostTopCPU(s.Attrs)
	if l.Load1 == nil && l.Cpus == nil && l.MemFree == nil && l.MemTotal == nil && l.DiskFree == nil && l.SwapTotal == nil && l.Top == nil && l.TopCpu == nil {
		return nil
	}
	return l
}

// clickhouseStrings: an Array(String) parameter value (ClickHouse literal syntax).
func clickhouseStrings(ids []string) string {
	q := make([]string, len(ids))
	for i, s := range ids {
		q[i] = "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
	}
	return "[" + strings.Join(q, ",") + "]"
}

// spanLag is how far the span table is behind: the age of the oldest row that waits for it, also when the store takes no writes. From the shortest time a host
// may be silent on, a missing row says nothing any more: the rules get an error and keep what they found before.
func spanLag() (time.Duration, error) {
	w, err := spanWriter.Waiting()
	if err != nil || w.Oldest.IsZero() {
		return 0, err
	}
	lag := max(time.Since(w.Oldest), 0)
	if lag >= ruleHostSilent {
		return lag, errors.Join(fmt.Errorf("span table is %s behind", lag.Round(time.Second)), w.Blocked)
	}
	return lag, nil
}

// spanDeleteExecutions: the spans of purged executions go (system_purge, cleanup.go runPurgeTasks), first those that
// still wait, then the stored ones; without a span store there are none.
func spanDeleteExecutions(ctx context.Context, ids []string) error {
	if spanStore == nil {
		return nil
	}
	if err := spanWriter.Remove(ctx, ids); err != nil {
		return err
	}
	return spanStore.Exec(ctx, "DELETE FROM span WHERE execution_id IN {ids:Array(String)}", map[string]string{"ids": clickhouseStrings(ids)})
}

// spanScope: the SQL filter and parameters of the caller's spans: none with full access, else only rows of granted
// projects (system spans have no project and never match).
func spanScope(p *Person, params map[string]string) string {
	if fullAccess(p) {
		return "1"
	}
	if hasAllProjects(p) {
		return "project_id != ''"
	}
	ids := []string{}
	for _, g := range p.Grants {
		if g.Kind == "project" {
			ids = append(ids, g.ID)
		}
	}
	params["scope"] = clickhouseStrings(ids)
	return "project_id IN {scope:Array(String)}"
}

var windowSeconds = map[contract.TelemetryWindow]int{"5m": 300, "1h": 3600, "24h": 86400, "7d": 7 * 86400}

func readPayloadStorageDiagnostics(writer *obs.Writer) *contract.PayloadStorageDiagnostics {
	rulesMu.Lock()
	read := payloadStorageAbsenceRead
	rulesMu.Unlock()

	writes := writer.PayloadStorageWrites()
	reply := &contract.PayloadStorageDiagnostics{
		Writes: make([]contract.PayloadStorageWrite, 0, len(writes)), AbsenceRead: read,
	}
	for _, write := range writes {
		row := contract.PayloadStorageWrite{
			TraceId: write.TraceID, CompletedUs: write.CompletedUs,
			EnqueueUs: write.EnqueueUs, DequeueUs: write.DequeueUs,
			DispatchUs: write.DispatchUs, ReturnUs: write.ReturnUs,
		}
		if write.InsertErrorClass != "" {
			row.InsertErrorClass = ptr(write.InsertErrorClass)
		}
		reply.Writes = append(reply.Writes, row)
	}
	return reply
}

func telemetrySummary(q *Request, r *contract.TelemetrySummaryRequest) (contract.TelemetrySummaryReply, error) {
	w := contract.TelemetryWindow("1h")
	if r.Window != nil {
		w = *r.Window
	}
	secs, ok := windowSeconds[w]
	if !ok {
		return contract.TelemetrySummaryReply{}, fail(400, "window must be 5m, 1h, 24h or 7d")
	}
	out := contract.TelemetrySummaryReply{Window: w, Enabled: spanStore != nil, Operations: []contract.OperationStats{},
		Hosts: []contract.HostReading{}, Processes: []contract.ProcessReading{}, Runs: []contract.RunReading{}}
	if spanWriter != nil {
		loss := spanWriter.Loss()
		out.DroppedSpans = loss.Dropped()
		if fullAccess(q.person) {
			if waiting, err := spanWriter.Waiting(); err == nil {
				out.Waiting = &contract.TelemetryWaiting{Rows: waiting.Rows, Bytes: waiting.Bytes}
				if waiting.Rows > 0 {
					out.Waiting.OldestAt = ptr(waiting.Oldest.UTC().Format(time.RFC3339Nano))
				}
			}
			diagnostics := &contract.TelemetryWriterLoss{QueueDropped: loss.QueueDropped, BoundDropped: loss.BoundDropped, SetAside: loss.SetAside}
			if !loss.LastQueueDropAt.IsZero() {
				diagnostics.LastQueueDropAt = ptr(loss.LastQueueDropAt.UTC().Format(time.RFC3339Nano))
			}
			if !loss.LastInsertFailureAt.IsZero() {
				diagnostics.LastInsertFailureAt = ptr(loss.LastInsertFailureAt.Format(time.RFC3339Nano))
				diagnostics.LastInsertBatchSize = ptr(loss.LastInsertBatchSize)
				diagnostics.LastInsertErrorClass = ptr(loss.LastInsertErrorClass)
			}
			out.WriterLoss = diagnostics
			if r.PayloadStorageDiagnostics != nil && *r.PayloadStorageDiagnostics {
				out.PayloadStorageDiagnostics = readPayloadStorageDiagnostics(spanWriter)
			}
		}
	}
	rulesMu.Lock()
	if !rulesLast.IsZero() {
		out.RulesLastRun = ptr(rulesLast.UTC().Format(time.RFC3339))
	}
	rulesMu.Unlock()
	if spanStore == nil {
		return out, nil
	}
	params := map[string]string{"w": strconv.Itoa(secs)}
	where := spanScope(q.person, params)
	if r.ProjectId != nil {
		params["project"] = *r.ProjectId
		where += " AND project_id = {project:String}"
	}
	if r.Service != nil {
		params["service"] = *r.Service
		where += " AND service = {service:String}"
	}
	fail := func(err error) (contract.TelemetrySummaryReply, error) {
		out.Error = ptr("span store: " + err.Error())
		return out, nil
	}
	var ops []struct {
		Service, Name                  string
		Count, Errors, Refused, PC, PE int64
		P50, P95                       float64
	}
	if err := spanStore.Query(q.ctx(), `SELECT service AS Service, name AS Name,
	countIf(start >= now64() - toIntervalSecond({w:UInt32})) AS Count,
	countIf(start >= now64() - toIntervalSecond({w:UInt32}) AND outcome = 'error') AS Errors,
	countIf(start >= now64() - toIntervalSecond({w:UInt32}) AND outcome = 'refused') AS Refused,
	countIf(start < now64() - toIntervalSecond({w:UInt32})) AS PC,
	countIf(start < now64() - toIntervalSecond({w:UInt32}) AND outcome = 'error') AS PE,
	quantileIf(0.5)(duration_ns, start >= now64() - toIntervalSecond({w:UInt32})) / 1e6 AS P50,
	quantileIf(0.95)(duration_ns, start >= now64() - toIntervalSecond({w:UInt32})) / 1e6 AS P95
	FROM span WHERE start >= now64() - toIntervalSecond(2 * {w:UInt32}) AND kind IN ('server', 'client', 'internal', 'pass') AND `+where+`
	GROUP BY service, name HAVING Count > 0 ORDER BY service, name`, params, &ops); err != nil {
		return fail(err)
	}
	for _, o := range ops {
		out.Operations = append(out.Operations, contract.OperationStats{Service: o.Service, Name: o.Name, Count: o.Count, Errors: o.Errors,
			Refused: o.Refused, P50Ms: nanTo0(o.P50), P95Ms: nanTo0(o.P95), PreviousCount: ptr(o.PC), PreviousErrors: ptr(o.PE)})
	}
	if fullAccess(q.person) {
		var hs []struct {
			HostID, Version, At      string
			Load1, MemFree, DiskFree *float64
			Cpus, MemTotal           string
			MemoryActivity           [4]string
		}
		if err := spanStore.Query(q.ctx(), `SELECT host_id AS HostID, argMax(version, start) AS Version, toString(max(start)) AS At,
		argMax(load1, start) AS Load1, argMax(mem_free, start) AS MemFree, argMax(disk_free, start) AS DiskFree,
		argMax(attrs['fleet.cpus'], start) AS Cpus, argMax(attrs['fleet.mem_total'], start) AS MemTotal,
		argMax([attrs['fleet.swap_in_pages'], attrs['fleet.swap_out_pages'],
			attrs['fleet.memory_stall_some_us'], attrs['fleet.memory_stall_full_us']], start) AS MemoryActivity
		FROM span WHERE name = 'host.heartbeat' AND start >= now64() - toIntervalDay(7) GROUP BY host_id ORDER BY host_id`, nil, &hs); err != nil {
			return fail(err)
		}
		for _, h := range hs {
			row := contract.HostReading{HostId: h.HostID, At: chTime(h.At), Load1: h.Load1, MemFree: h.MemFree, DiskFree: h.DiskFree}
			if h.Version != "" {
				row.Version = ptr(h.Version)
			}
			if n, err := strconv.ParseInt(h.Cpus, 10, 64); err == nil {
				row.Cpus = &n
			}
			if n, err := strconv.ParseFloat(h.MemTotal, 64); err == nil {
				row.MemTotal = &n
			}
			for i, field := range []**int64{&row.SwapInPages, &row.SwapOutPages, &row.MemoryStallSomeUs, &row.MemoryStallFullUs} {
				if n, err := strconv.ParseUint(h.MemoryActivity[i], 10, 63); err == nil {
					*field = ptr(int64(n))
				}
			}
			out.Hosts = append(out.Hosts, row)
		}
		var ps []struct {
			HostID, Process, At string
			CPU                 *float64
			RSS                 *int64
			Files               *int64
		}
		if err := spanStore.Query(q.ctx(), `SELECT host_id AS HostID, attrs['fleet.process'] AS Process, toString(max(start)) AS At,
		argMax(cpu_seconds, start) AS CPU, argMax(rss_bytes, start) AS RSS, argMax(open_files, start) AS Files
		FROM span WHERE name = 'process.reading' AND start >= now64() - toIntervalDay(1) GROUP BY host_id, Process ORDER BY host_id, Process`, nil, &ps); err != nil {
			return fail(err)
		}
		for _, p := range ps {
			out.Processes = append(out.Processes, contract.ProcessReading{HostId: p.HostID, Process: p.Process, At: chTime(p.At), CpuSeconds: p.CPU, RssBytes: p.RSS, OpenFiles: p.Files})
		}
	}
	var rs []struct {
		ExecutionID, HostID, ProjectID, At, Outcome, TraceID, Orphans string
		DurationMs                                                    float64
		CPU                                                           *float64
		Peak                                                          *int64
	}
	if err := spanStore.Query(q.ctx(), `SELECT assumeNotNull(execution_id) AS ExecutionID, host_id AS HostID, ifNull(project_id, '') AS ProjectID,
	toString(start) AS At, toString(outcome) AS Outcome, trace_id AS TraceID, attrs['fleet.orphans'] AS Orphans,
	duration_ns / 1e6 AS DurationMs, cpu_seconds AS CPU, peak_rss_bytes AS Peak
	FROM span WHERE name = 'execution' AND execution_id IS NOT NULL AND start >= now64() - toIntervalSecond({w:UInt32}) AND `+where+`
	ORDER BY start DESC LIMIT 50`, params, &rs); err != nil {
		return fail(err)
	}
	for _, x := range rs {
		row := contract.RunReading{ExecutionId: x.ExecutionID, HostId: ptr(x.HostID), At: chTime(x.At), DurationMs: ptr(x.DurationMs),
			Outcome: ptr(contract.SpanOutcome(x.Outcome)), CpuSeconds: x.CPU, PeakRssBytes: x.Peak, TraceId: ptr(x.TraceID)}
		if x.ProjectID != "" {
			row.ProjectId = ptr(x.ProjectID)
		}
		if n, err := strconv.ParseInt(x.Orphans, 10, 64); err == nil {
			row.Orphans = &n
		}
		out.Runs = append(out.Runs, row)
	}
	return out, nil
}

func nanTo0(f float64) float64 {
	if f != f {
		return 0
	}
	return f
}

// chTime: a ClickHouse DateTime64 text (UTC) as RFC 3339.
func chTime(s string) string {
	if t, err := time.Parse("2006-01-02 15:04:05.999999", s); err == nil {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return s
}

func completedPassTrace(q *Request, pass *contract.TelemetryPassLookup) (string, error) {
	from, fromErr := time.Parse(time.RFC3339, pass.From)
	until, untilErr := time.Parse(time.RFC3339, pass.Until)
	from, until = from.Truncate(time.Microsecond), until.Truncate(time.Microsecond)
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return "", fail(400, "Specify an increasing RFC 3339 pass start window")
	}
	if !strings.HasPrefix(pass.Name, "pass.") || pass.Name == "pass." {
		return "", fail(400, "Specify the full pass span name")
	}
	order := "duration_ns DESC, start DESC, trace_id"
	root := ""
	if pass.Order != nil {
		switch *pass.Order {
		case "slowest":
		case "earliest":
			root = " AND parent_span_id = ''"
			order = "start ASC, trace_id ASC"
		default:
			return "", fail(400, "Pass order must be slowest or earliest")
		}
	}
	if spanStore == nil {
		return "", fail(503, "Span store unavailable")
	}
	params := map[string]string{"name": pass.Name, "from": from.UTC().Format(obs.TimeFormat), "until": until.UTC().Format(obs.TimeFormat)}
	where := spanScope(q.person, params)
	var rows []struct{ TraceID string }
	if err := spanStore.Query(q.ctx(), `SELECT trace_id AS TraceID FROM span
	WHERE service = 'coordinator' AND kind = 'pass' AND name = {name:String}
	AND start >= {from:DateTime64(6, 'UTC')} AND start < {until:DateTime64(6, 'UTC')} AND `+where+root+`
	ORDER BY `+order+` LIMIT 1`, params, &rows); err != nil {
		return "", fail(503, "Span store unavailable")
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].TraceID, nil
}

func telemetryTrace(q *Request, r *contract.TelemetryTraceRequest) (contract.TelemetryTraceReply, error) {
	out := contract.TelemetryTraceReply{Spans: []contract.Span{}}
	traceID := deref(r.TraceId)
	if w := r.StoreWindow; w != nil {
		if r.TraceId != nil || r.ExecutionId != nil || r.DeliveryWindow != nil || r.Pass != nil {
			return out, fail(400, "Specify one telemetry trace selector")
		}
		if !storeIDPattern.MatchString(w.StoreId) || w.FromMs <= 0 || w.BeforeMs <= w.FromMs {
			return out, fail(400, "storeWindow requires a storeId and 0 < fromMs < beforeMs")
		}
		if !fullAccess(q.person) {
			return out, nil
		}
		if spanStore == nil {
			return out, fail(503, "Span store unavailable")
		}
		params := map[string]string{
			"store": obs.StoreKey(w.StoreId), "from": strconv.FormatInt(w.FromMs, 10), "before": strconv.FormatInt(w.BeforeMs, 10),
		}
		const filter = `project_id IS NULL AND kind = 'check'
			AND ((service = 'executor' AND name = 'store.probe') OR (service = 'coordinator' AND name IN ('store.report', 'store.commit')))
			AND attrs['fleet.store_key'] = {store:String}
			AND start >= fromUnixTimestamp64Milli({from:Int64}) AND start < fromUnixTimestamp64Milli({before:Int64})`
		const limit = 500
		if err := readTraceSpans(q, &out, filter, params, limit+1); err != nil {
			return out, fail(503, "Span store unavailable")
		}
		if len(out.Spans) > limit {
			out.Spans = out.Spans[:limit]
			out.Truncated = ptr(true)
		}
		return out, nil
	}
	if w := r.DeliveryWindow; w != nil {
		if r.TraceId != nil || r.ExecutionId != nil || r.Pass != nil {
			return out, fail(400, "Specify one of traceId, executionId, deliveryWindow or pass")
		}
		if w.FromMs <= 0 || w.BeforeMs <= w.FromMs {
			return out, fail(400, "deliveryWindow requires 0 < fromMs < beforeMs")
		}
		// Delivery is system telemetry and uses the same full-access boundary
		// as a direct trace read. Do not expose even a trace ID outside it.
		if spanStore == nil || !fullAccess(q.person) {
			return out, nil
		}
		var matches []struct{ TraceID string }
		if err := spanStore.Query(q.ctx(), `SELECT trace_id AS TraceID FROM span
		WHERE service = 'coordinator' AND name = 'pass.delivery' AND kind = 'pass' AND project_id IS NULL
		AND start >= fromUnixTimestamp64Milli({from:Int64}) AND start < fromUnixTimestamp64Milli({before:Int64})
		ORDER BY duration_ns DESC, start DESC, trace_id DESC LIMIT 1`,
			map[string]string{"from": strconv.FormatInt(w.FromMs, 10), "before": strconv.FormatInt(w.BeforeMs, 10)}, &matches); err != nil {
			return out, fail(503, "Span store: "+err.Error())
		}
		if len(matches) == 0 {
			return out, nil
		}
		traceID = matches[0].TraceID
	} else if r.Pass != nil {
		if r.TraceId != nil || r.ExecutionId != nil {
			return out, fail(400, "Specify one of traceId, executionId, deliveryWindow or pass")
		}
		var err error
		traceID, err = completedPassTrace(q, r.Pass)
		if err != nil || traceID == "" {
			return out, err
		}
	} else if deref(r.ExecutionId) != "" {
		if traceID != "" {
			return out, fail(400, "Specify traceId or executionId, not both")
		}
		err := q.app.store.Read(q.ctx(), q, func(tq *Request) error {
			tp, err := tq.db().TelemetryExecutionTraceparent(tq.ctx(), deref(r.ExecutionId))
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound
			} else if err != nil {
				return err
			}
			trace, _, ok := obs.ParseTraceparent(tp)
			if !ok {
				return fail(409, "Execution trace context unavailable")
			}
			traceID = trace
			return nil
		})
		if err != nil {
			return out, err
		}
	}
	if len(traceID) != 32 || strings.Trim(traceID, "0123456789abcdef") != "" {
		return out, fail(400, "traceId must be 32 lower-case hex characters")
	}
	out.TraceId = ptr(traceID)
	if spanStore == nil {
		return out, nil
	}
	params := map[string]string{"t": traceID}
	if err := readTraceSpans(q, &out, "trace_id = {t:String}", params, 10000); err != nil {
		if r.Pass != nil {
			return out, fail(503, "Span store unavailable")
		}
		return out, fail(503, "Span store: "+err.Error())
	}
	return out, nil
}

// readTraceSpans accepts only fixed predicates and binds caller inputs separately.
func readTraceSpans(q *Request, out *contract.TelemetryTraceReply, filter string, params map[string]string, limit int) error {
	where := spanScope(q.person, params)
	params["limit"] = strconv.Itoa(limit)
	var rows []struct {
		TraceID, SpanID, Parent, Service, HostID, Name, Kind, Start, Outcome, ErrorClass, ExecutionID string
		DurationMs                                                                                    float64
		CPU                                                                                           *float64
		RSS, Peak                                                                                     *int64
		Attrs                                                                                         map[string]string
		Visible                                                                                       uint8
	}
	if err := spanStore.Query(q.ctx(), `SELECT trace_id AS TraceID, span_id AS SpanID, parent_span_id AS Parent, service AS Service, host_id AS HostID,
	name AS Name, toString(kind) AS Kind, toString(start) AS Start, toString(outcome) AS Outcome, error_class AS ErrorClass,
	ifNull(execution_id, '') AS ExecutionID, duration_ns / 1e6 AS DurationMs, cpu_seconds AS CPU, rss_bytes AS RSS, peak_rss_bytes AS Peak,
	attrs AS Attrs, (`+where+`) AS Visible
	FROM span WHERE `+filter+` ORDER BY start, trace_id, span_id LIMIT {limit:UInt32}`, params, &rows); err != nil {
		return err
	}
	for _, x := range rows {
		if x.Visible == 0 {
			out.Hidden++
			continue
		}
		s := contract.Span{TraceId: x.TraceID, SpanId: x.SpanID, Service: x.Service, HostId: ptr(x.HostID), Name: x.Name, Kind: contract.SpanKind(x.Kind),
			Start: chTime(x.Start), DurationMs: x.DurationMs, Outcome: contract.SpanOutcome(x.Outcome), CpuSeconds: x.CPU, RssBytes: x.RSS, PeakRssBytes: x.Peak, Attrs: x.Attrs}
		if x.Parent != "" {
			s.ParentSpanId = ptr(x.Parent)
		}
		if x.ErrorClass != "" {
			s.ErrorClass = ptr(x.ErrorClass)
		}
		if x.ExecutionID != "" {
			s.ExecutionId = ptr(x.ExecutionID)
		}
		out.Spans = append(out.Spans, s)
	}
	return nil
}
