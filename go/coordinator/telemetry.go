// Telemetry (docs/designs/fleet-telemetry.md): the coordinator's own spans, the span route hosts post to, and the
// telemetry operations, among them telemetry_query (§5, Questions about the past). Spans wait in a file on this disk until ClickHouse has them; with no ClickHouse configured they
// are dropped and counted.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
		if h := pds18Host(); h != "" {
			obs.HostID = h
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
		// Start once in the owned background loop. The profiler keeps its own cadence until shutdown.
		everyWake(ctx, "", 0, ctx.Done(), true, func(ctx context.Context, _ bool) error {
			obs.RunGoProfiles(ctx)
			return nil
		})
		every(ctx, "", time.Minute, func(context.Context) error {
			a.store.meter.writeOut()
			if err := drainSpanFiles(); err != nil {
				log.Printf("telemetry: span files: %v", err)
			}
			return nil
		})
		every(ctx, "atlas.formations", time.Minute, func(ctx context.Context) error {
			return recordAtlasFormations(ctx, a)
		})
	}
}

func init() {
	// Spans from executors and gateways (fleet-telemetry.md §4). Under /api/hosts/ for host-secret auth; rows naming
	// another host, or an execution not on this host, are refused (counted in skipped).
	hostRoute(contract.RouteSpans, replyOf[contract.SpanBatchRequest, contract.SpanBatchReply](hostSpans))
	op("telemetry_summary", telemetrySummary)
	op("telemetry_trace", telemetryTrace)
	op("telemetry_query", telemetryQuery)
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
	return s == "executor" || s == "gateway" || s == "fleet-update" || s == "publisher" || strings.HasPrefix(s, "harness:")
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

// setHTTPSpanAttr tags the request's server span; values are fixed words, or ids and numbers the coordinator takes
// itself, never request text.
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

const (
	liveHostHistoryOperation = "live_host_history"
	resultBytesRoute         = "GET /api/results/{id}"
	hubGetRoute              = "GET /mcp" // only its file download has phases
)

func readLatencyTrace(operation string) bool {
	return operation == liveHostHistoryOperation || operation == resultBytesRoute || operation == hubGetRoute
}

func startReadPhase(ctx context.Context, name string) func(error) {
	operation, _ := ctx.Value(dbPoolOperationKey{}).(string)
	var span *obs.Span
	if readLatencyTrace(operation) && obs.From(ctx) != nil {
		_, span = obs.Start(ctx, name, obs.KindInternal)
		return func(err error) {
			if err != nil {
				code, _, he := errorAnswer(err)
				if outcome, _ := obs.HTTPOutcome(code, httpErrorRefused(code, he)); outcome == obs.Refused {
					span.Outcome = obs.Refused
				}
			}
			span.End(err)
		}
	}
	return span.End
}

// requestPhase is observePhase for a stage that runs inside a request's transaction: the statements that fn issues
// through its request count on the stage's span.
func requestPhase(q *Request, name string, fn func(*Request) error) error {
	if q.r == nil {
		return fn(q)
	}
	return observePhase(q.ctx(), name, func(ctx context.Context) error {
		sub := *q
		sub.r = q.r.WithContext(ctx)
		return fn(&sub)
	})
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

// The server span of POST /api/hosts/spans says where its time went (fleet-telemetry.md, host route delivery): the wait
// for the body, the decoding after it and the handling, with the sending host and the batch's size. The span's own host_id
// is the coordinator's.
type timedReader struct {
	r    io.Reader
	n    int
	wait time.Duration
}

func (t *timedReader) Read(p []byte) (int, error) {
	start := time.Now()
	n, err := t.r.Read(p)
	t.wait += time.Since(start)
	t.n += n
	return n, err
}

func timeSpanBody(q *Request, r io.Reader) (io.Reader, func()) {
	t := &timedReader{r: r}
	return t, func() {
		q.bodyReadAt = time.Now()
		setHTTPSpanAttr(q.ctx(), "fleet.sender_host", q.host.HostID)
		setHTTPSpanAttr(q.ctx(), "fleet.body_read_ms", durationMs(t.wait))
		setHTTPSpanAttr(q.ctx(), "fleet.body_bytes", strconv.Itoa(t.n))
	}
}

func durationMs(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

func storeReportServerSpan(q *Request) *obs.Span {
	if q.r.Method == http.MethodPost && q.r.URL.Path == contract.RouteStoresReport.Path {
		if s := obs.From(q.ctx()); s != nil && s.Kind == obs.KindServer {
			return s
		}
	}
	return nil
}

func timeStoreReportStage(q *Request, stage string) func() {
	if span := storeReportServerSpan(q); span != nil {
		start := time.Now()
		return func() {
			span.Set("fleet.store_report."+stage+"_us", strconv.FormatInt(time.Since(start).Microseconds(), 10))
		}
	}
	return func() {}
}

func hostSpans(q *Request, b *contract.SpanBatchRequest) (any, error) {
	start := time.Now()
	if !q.bodyReadAt.IsZero() {
		setHTTPSpanAttr(q.ctx(), "fleet.decode_ms", durationMs(start.Sub(q.bodyReadAt)))
	}
	setHTTPSpanAttr(q.ctx(), "fleet.spans", strconv.Itoa(len(b.Spans)))
	defer func() { setHTTPSpanAttr(q.ctx(), "fleet.handle_ms", durationMs(time.Since(start))) }()
	// The host drops a batch only for a refusal that says batchId (executor/spans.go: spanBatchRefused).
	if b.BatchId == "" || len(b.Spans) > 5000 {
		return nil, fail(400, "Expected batchId and at most 5000 spans")
	}
	host := hostOf(q)
	type run struct {
		project, task, experiment, account *string
		role                               string
	}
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
			execs[r.ID] = &run{r.ProjectID, r.TaskID, r.ExperimentID, r.AccountID, r.Role}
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
		clearUpdaterEvidence(s.Attrs)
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
			if s.Name == "execution" {
				s.Set("fleet.role", r.role) // tells a review from the work in the task's chain
			}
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
		stored := time.Now()
		err := spanWriter.AddBatch(host+":"+b.BatchId, accepted, buf.Bytes())
		setHTTPSpanAttr(q.ctx(), "fleet.store_ms", durationMs(time.Since(stored))) // the disk store, part of handle_ms
		if err != nil {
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
	if n, err := strconv.ParseFloat(s.Attrs["fleet.psi.memory_some_avg10"], 64); err == nil && n >= 0 && n <= 100 {
		l.MemorySomeAvg10 = &n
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

// spanScope: the SQL filter and parameters of the caller's spans: none with full access, else only rows of the projects
// databaseScopeOf gives the person (system spans have no project and never match).
func spanScope(p *Person, params map[string]string) string {
	if fullAccess(p) {
		return "1"
	}
	ids := databaseScopeOf(p).ProjectIDs
	if ids == "*" {
		return "project_id != ''"
	}
	params["scope"] = clickhouseStrings(strings.Split(ids, ","))
	return "project_id IN {scope:Array(String)}"
}

const exclusiveDiskProjectAttribute = "fleet.disk.project_scope"

// decisionOnlyBound: this attribute is a service decision, and a project or Hub reader can see it only on a span with a
// project. The span itself stays visible to whoever may read it: every request's root span carries a decision.
func (q *Request) decisionOnlyBound(key string) bool {
	return strings.HasPrefix(key, obs.DecisionPrefix) && (q.hubSpanProjects != nil || !fullAccess(q.person))
}

// spanHasAttr: the SQL test that the caller can see the attribute {param} (named key) on a span, so a decision that is
// withheld never selects a span or adds to an aggregate.
func (q *Request) spanHasAttr(param, key string) string {
	if updaterEvidenceAttr(key) {
		return "0"
	}
	has := "mapContains(attrs, {" + param + ":String})"
	if q.decisionOnlyBound(key) {
		has += " AND notEmpty(ifNull(project_id, ''))"
	}
	return has
}

// spanOf is the span as the caller can see it.
func (q *Request) spanOf(x *spanRow) contract.Span {
	if x.ProjectID == "" {
		maps.DeleteFunc(x.Attrs, func(key, _ string) bool { return q.decisionOnlyBound(key) })
	}
	return x.span()
}

// spanFilter keeps span queries to the caller's projects and the hub's grant.
// Only full-system readers can read the legacy disk spans, whose project ID
// could be the first owner charged for shared bytes.
func (q *Request) spanFilter(params map[string]string) string {
	where := spanScope(q.person, params)
	if q.hubSpanProjects != nil {
		params["hub"] = clickhouseStrings(q.hubSpanProjects)
		where = "(" + where + ") AND (project_id IS NULL OR project_id IN {hub:Array(String)})"
	}
	if !fullHostDiskAccess(q) {
		where = "(" + where + ") AND (name NOT IN ('host.disk', 'host.disk.allocation') OR " +
			"(name = 'host.disk' AND project_id IS NOT NULL AND attrs['" + exclusiveDiskProjectAttribute + "'] = 'exclusive'))"
	}
	return where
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
	if fullAccess(q.person) { // hosts are system data; others keep the coordinator's own sum
		dropped, err := droppedSpansIn(q.ctx(), params["w"], out.DroppedSpans)
		if err != nil {
			return fail(err)
		}
		out.DroppedSpans = dropped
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

// droppedSpansIn is the losses first reported in the window: the growth of the loss counters that each host's heartbeat and
// the coordinator's db.meter row carry, and what the coordinator (lost: its count now) lost since its last row. A counter
// that fell began again with its process. A value counts only from an earlier one: the sample before it, up to a week
// before the window, or zero for an executor process that started in the window. Without either nothing is counted.
func droppedSpansIn(ctx context.Context, seconds string, lost int64) (int64, error) {
	var rows []struct {
		Counter       string
		Dropped, Last int64
	}
	if err := spanStore.Query(ctx, `SELECT c AS Counter, toInt64(sumIf(if(v >= before, v - before, v), at >= now64() - toIntervalSecond({w:UInt32}))) AS Dropped,
	toInt64(argMax(v, at)) AS Last FROM (
	SELECT host_id, c, start AS at, toInt64OrZero(attrs[c]) AS v,
	if(c IN ('fleet.span_outbox_dropped', 'fleet.span_staging_dropped'), attrs['fleet.process_started'], '') AS process,
	lagInFrame(v, 1, if(toInt64OrZero(process) >= toUnixTimestamp64Milli(now64(3)) - {w:UInt32} * toInt64(1000), 0, v)) OVER (PARTITION BY host_id, c, process ORDER BY start ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS before
	FROM span ARRAY JOIN ['`+meterDroppedAttr+`', 'fleet.span_outbox_dropped', 'fleet.span_staging_dropped', 'fleet.span_staging_cap_dropped'] AS c
	WHERE name IN ('host.heartbeat', '`+statementMeterSpan+`') AND kind = 'check' AND mapContains(attrs, c)
	AND start >= now64() - toIntervalSecond({w:UInt32}) - toIntervalDay(7)
	) GROUP BY host_id, c`, map[string]string{"w": seconds}, &rows); err != nil {
		return 0, err
	}
	total := int64(0)
	for _, r := range rows {
		total += r.Dropped
		if r.Counter == meterDroppedAttr {
			total += max(lost-r.Last, 0)
		}
	}
	return total, nil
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
	where := q.spanFilter(params)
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
	check, err := telemetryCheckRun(q)
	if err != nil {
		return contract.TelemetryTraceReply{Spans: []contract.Span{}}, err
	}
	out, err := telemetryTraceRead(q, r)
	if err != nil || check == nil {
		return out, err
	}
	m := contract.TelemetryMeasurement{Operation: "telemetry_trace", Count: int64(len(out.Spans))}
	switch {
	case out.Hidden > 0:
		m.Reason = ptr("The trace holds spans outside the task's project.")
	case valueOr(out.Truncated):
		m.Reason = ptr("The trace is truncated.")
	}
	var from, to time.Time
	for _, s := range out.Spans {
		m.Versions = addVersion(m.Versions, deref(s.Version))
		start, _ := time.Parse(time.RFC3339Nano, s.Start)
		if from.IsZero() || start.Before(from) {
			from = start
		}
		if end, _ := time.Parse(time.RFC3339Nano, deref(s.End)); end.After(to) {
			to = end
		}
	}
	out.Measurement, err = saveTelemetryMeasurement(q, check, m, from, to, r, out)
	return out, err
}

func telemetryTraceRead(q *Request, r *contract.TelemetryTraceRequest) (contract.TelemetryTraceReply, error) {
	return telemetryTraceFrom(q, r, readProtectedUpdaterBatch)
}

func telemetryTraceFrom(q *Request, r *contract.TelemetryTraceRequest, readUpdaterBatch updaterBatchReader) (contract.TelemetryTraceReply, error) {
	out := contract.TelemetryTraceReply{Spans: []contract.Span{}}
	traceID := deref(r.TraceId)
	if r.TaskId != nil {
		if r.TraceId != nil || r.ExecutionId != nil || r.DeliveryWindow != nil || r.Pass != nil || r.StoreWindow != nil {
			return out, fail(400, "Specify one telemetry trace selector")
		}
		id, err := telemetryTarget(q, r.TaskId, nil, nil)
		if err != nil {
			return out, err
		}
		if spanStore == nil {
			return out, fail(503, "Span store unavailable")
		}
		// The task's chain: its states, waits and delivery stages, and its runs.
		const limit = 500
		if err := readTraceSpans(q, &out, "task_id = {task:String} AND (startsWith(name, 'task.') OR name = 'execution')", map[string]string{"task": id}, limit+1, nil); err != nil {
			return out, fail(503, "Span store unavailable")
		}
		if len(out.Spans) > limit {
			out.Spans, out.Truncated = out.Spans[:limit], ptr(true)
		}
		return out, nil
	}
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
		if err := readTraceSpans(q, &out, filter, params, limit+1, nil); err != nil {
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
				return fail(400, "No execution "+deref(r.ExecutionId))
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
	params, filter := map[string]string{"t": traceID}, "trace_id = {t:String}"
	if e := deref(r.ExecutionId); e != "" { // runs that follow one another share a trace: one run's question returns that run
		params["e"] = e
		filter += " AND (execution_id = {e:String} OR execution_id IS NULL AND parent_span_id IN (SELECT span_id FROM span WHERE trace_id = {t:String} AND execution_id = {e:String}))"
	}
	var updaterBatch updaterBatchReader
	if r.TraceId != nil && r.ExecutionId == nil && q.hubSpanProjects == nil && q.person != nil && fullAccess(q.person) {
		updaterBatch = readUpdaterBatch
	}
	if err := readTraceSpans(q, &out, filter, params, 10000, updaterBatch); err != nil {
		if r.Pass != nil {
			return out, fail(503, "Span store unavailable")
		}
		return out, fail(503, "Span store: "+err.Error())
	}
	return out, nil
}

// spanColumns is one span as telemetry_trace and telemetry_query read it; %s is the attribute map they return.
const spanColumns = `trace_id AS TraceID, span_id AS SpanID, parent_span_id AS Parent, service AS Service, host_id AS HostID, version AS Version,
	name AS Name, toString(kind) AS Kind, toString(start) AS Start, if(` + statementFailed + `, 'error', toString(outcome)) AS Outcome, error_class AS ErrorClass,
	ifNull(project_id, '') AS ProjectID, ifNull(task_id, '') AS TaskID, ifNull(execution_id, '') AS ExecutionID, duration_ns AS DurationNs,
	items AS Items, load1 AS Load1, mem_free AS MemFree, disk_free AS DiskFree, store_free AS StoreFree,
	cpu_seconds AS CPU, rss_bytes AS RSS, peak_rss_bytes AS Peak, open_files AS Files, pg_calls AS PgCalls, pg_ms AS PgMs, %s AS Attrs`

type spanRow struct {
	TraceID, SpanID, Parent, Service, HostID, Version, Name, Kind, Start, Outcome, ErrorClass, Actor string
	ProjectID, TaskID, ExecutionID                                                                   string
	DurationNs                                                                                       uint64
	Items, RSS, Peak, Files                                                                          *int64
	Load1, MemFree, DiskFree, StoreFree, CPU                                                         *float64
	Attrs                                                                                            map[string]string
	Visible                                                                                          uint8
	PgCalls                                                                                          *uint32
	PgMs                                                                                             *float64
}

func (x *spanRow) span() contract.Span {
	clearUpdaterEvidence(x.Attrs)
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	if x.PgCalls != nil && x.PgMs != nil { // the span's database work reads as attributes
		if x.Attrs == nil {
			x.Attrs = map[string]string{}
		}
		x.Attrs["db.calls"] = strconv.FormatUint(uint64(*x.PgCalls), 10)
		x.Attrs["db.ms"] = strconv.FormatFloat(*x.PgMs, 'f', 1, 64)
	}
	s := contract.Span{TraceId: x.TraceID, SpanId: x.SpanID, ParentSpanId: opt(x.Parent), Service: x.Service, HostId: ptr(x.HostID), Version: opt(x.Version),
		Name: x.Name, Kind: contract.SpanKind(x.Kind), Start: chTime(x.Start), DurationMs: float64(x.DurationNs) / 1e6, Outcome: contract.SpanOutcome(x.Outcome),
		ErrorClass: opt(x.ErrorClass), ProjectId: opt(x.ProjectID), TaskId: opt(x.TaskID), ExecutionId: opt(x.ExecutionID), Items: x.Items,
		Load1: x.Load1, MemFree: x.MemFree, DiskFree: x.DiskFree, StoreFree: x.StoreFree, CpuSeconds: x.CPU, RssBytes: x.RSS, PeakRssBytes: x.Peak,
		OpenFiles: x.Files, Attrs: x.Attrs}
	if t, err := time.Parse(obs.TimeFormat, x.Start); err == nil {
		s.End = ptr(t.Add(time.Duration(x.DurationNs)).Format(time.RFC3339Nano))
	}
	return s
}

// queryTraceRows accepts only fixed predicates and binds caller inputs separately.
func queryTraceRows(q *Request, filter string, params map[string]string, limit int) ([]spanRow, error) {
	where := q.spanFilter(params)
	params["limit"] = strconv.Itoa(limit)
	var rows []spanRow
	err := spanStore.Query(q.ctx(), `SELECT `+fmt.Sprintf(spanColumns, "attrs")+`, (`+where+`) AS Visible
	FROM span WHERE `+filter+` ORDER BY start, trace_id, span_id LIMIT {limit:UInt32}`, params, &rows)
	return rows, err
}

func readTraceSpans(q *Request, out *contract.TelemetryTraceReply, filter string, params map[string]string, limit int, updaterBatch updaterBatchReader) error {
	rows, err := queryTraceRows(q, filter, params, limit)
	if err != nil {
		return err
	}
	var evidence *obs.Span
	if updaterBatch != nil && len(rows) < limit && !slices.ContainsFunc(rows, func(row spanRow) bool { return row.Visible != 1 }) {
		var reason contract.UpdaterEvidenceReason
		evidence, reason = verifiedUpdaterEvidence(q, params["t"], rows, updaterBatch)
		if reason != "" {
			out.UpdaterEvidenceReason = ptr(reason)
		}
	}
	for _, x := range rows {
		if x.Visible == 0 {
			out.Hidden++
			continue
		}
		span := q.spanOf(&x)
		if evidence != nil && span.SpanId == evidence.SpanID {
			if span.Attrs == nil {
				span.Attrs = make(map[string]string)
			}
			span.Attrs[updaterSource] = "pds18-root-spool"
			span.Attrs[updaterState] = evidence.Attrs[updaterState]
			if digest := evidence.Attrs[updaterSHA]; digest != "" {
				span.Attrs[updaterSHA] = digest
			}
		}
		out.Spans = append(out.Spans, span)
	}
	return nil
}

const taskSpanChannel = "fleet_task_span"

// emitTaskSpan writes one ended state or wait of a task, as fleet_task_span or, for a run's wait, fleet_execution_wait
// (schema/functions.sql) queued it. The kind is
// check: an observation, outside the latency summary and rules.
func emitTaskSpan(payload string) {
	var v struct {
		Name, Task, Project, Execution string
		Start, End                     int64
		Attrs                          map[string]any
	}
	if err := json.Unmarshal([]byte(payload), &v); err != nil {
		log.Printf("telemetry: task span: %v", err)
		return
	}
	ctx := obs.WithRun(context.Background(), obs.Run{TaskID: v.Task, ProjectID: v.Project, ExecutionID: v.Execution})
	_, s := obs.StartAt(ctx, v.Name, obs.KindCheck, time.UnixMicro(v.Start))
	chain := sha256.Sum256([]byte("task:" + v.Task)) // one trace per task
	s.TraceID, s.ParentSpanID = hex.EncodeToString(chain[:16]), ""
	for key, value := range v.Attrs {
		s.Set(key, fmt.Sprint(value))
	}
	s.DurationNs = uint64(max(v.End-v.Start, 0)) * 1000
	s.EndReading()
}

// telemetryTarget turns a task code into the task's id and refuses a task, project or execution that does not exist for
// the caller: an empty reply would read as "nothing happened".
func telemetryTarget(q *Request, task, project, execution *string) (string, error) {
	id := deref(task)
	if task == nil && project == nil && execution == nil {
		return id, nil
	}
	err := q.app.store.Read(q.ctx(), q, func(tq *Request) error {
		if task != nil {
			if codePattern.MatchString(id) {
				code := strings.ToUpper(id)
				found, err := resolveCodes(tq, []string{code})
				if err != nil {
					return err
				}
				id = found[code].Id
			}
			if _, err := tq.db().TaskGet(tq.ctx(), id); errors.Is(err, pgx.ErrNoRows) {
				return fail(400, "No task "+*task)
			} else if err != nil {
				return err
			}
		}
		if project != nil {
			if ok, err := tq.db().TelemetryProjectExists(tq.ctx(), *project); err != nil {
				return err
			} else if !ok {
				return fail(400, "No project "+*project)
			}
		}
		if execution != nil {
			if _, err := tq.db().TelemetryExecutionTraceparent(tq.ctx(), *execution); errors.Is(err, pgx.ErrNoRows) {
				return fail(400, "No execution "+*execution)
			} else if err != nil {
				return err
			}
		}
		return nil
	})
	return id, err
}

// telemetryQueryLimits are set on every statement of a question, so that none can hurt the server.
var telemetryQueryLimits = map[string]string{
	"readonly":         "2", // reads only; the other settings of this request still apply
	"max_memory_usage": "1000000000", "max_threads": "2", "max_execution_time": "20", "timeout_overflow_mode": "throw",
	"max_rows_to_read": "400000000", "read_overflow_mode": "throw",
	"wait_end_of_query":                            "1", // a limit reached late is an error, never half a reply
	"cancel_http_readonly_queries_on_client_close": "1",
}

// telemetryQuerySlots bounds the questions that run at once: each may take 1 GB of the span store's memory.
var telemetryQuerySlots = make(chan struct{}, 2)

const (
	telemetryQueryRows  = 500
	telemetryQueryBytes = 60 << 10 // the telemetry query reply budget, so rows are left out whole
	// telemetryReadings are the rows written once a minute, a total or an instant of that minute: their duration is no
	// interval of work. readingAge is how long one stands for after its start. Every other span counts by its interval.
	telemetryReadings = "(startsWith(name, '" + statementSpan + "') OR startsWith(name, '" + obs.GoProfilePrefix + "') OR name IN ('" + statementMeterSpan + "', 'host.heartbeat', 'process.reading'))"
	readingAge        = time.Minute
	// statementFailed: a statement's row of a minute with failed calls (db_meter.go). Its outcome is error for every reader.
	statementFailed = "mapContains(attrs, 'db.statement.errors')"
	longestCall     = "toUInt64OrZero(attrs['db.statement.longest_us'])"

	narrowQuestion = "Narrow the question: a shorter time range, or a name, namePrefix, service, host or minDurationMs filter."
)

const spanEndSQL = "addMicroseconds(start, intDiv(duration_ns, 1000))"

// telemetryMoment: the predicate of at, or of [from, to). Every branch bounds the end of a span by the expression of
// end_idx (schema.sql), which finds a long span that began before the range without reading the whole retention.
func telemetryMoment(r *contract.TelemetryQueryRequest, out *contract.TelemetryQueryReply, params map[string]string) ([]string, error) {
	const end = spanEndSQL
	parse := func(name string, s *string) (time.Time, error) {
		t, err := time.Parse(time.RFC3339, deref(s))
		if err != nil {
			return t, fail(400, name+" must be an RFC 3339 time")
		}
		return t.UTC().Truncate(time.Microsecond), nil
	}
	param := func(key string, t time.Time) string {
		params[key] = t.Format(obs.TimeFormat)
		return "{" + key + ":DateTime64(6, 'UTC')}"
	}
	if r.At != nil {
		if r.From != nil || r.To != nil {
			return nil, fail(400, "Give either at, or from and to")
		}
		at, err := parse("at", r.At)
		if err != nil {
			return nil, err
		}
		out.At = ptr(at.Format(time.RFC3339Nano))
		a, since := param("at", at), param("since", at.Add(-readingAge))
		return []string{"start <= " + a, end + " >= " + since,
			"if(" + telemetryReadings + ", start > " + since + ", " + end + " >= " + a + ")"}, nil
	}
	if r.From == nil || r.To == nil {
		return nil, fail(400, "Give either at, or from and to")
	}
	from, err := parse("from", r.From)
	if err != nil {
		return nil, err
	}
	to, err := parse("to", r.To)
	if err != nil {
		return nil, err
	}
	if !from.Before(to) {
		return nil, fail(400, "from must be before to")
	}
	out.From, out.To = ptr(from.Format(time.RFC3339Nano)), ptr(to.Format(time.RFC3339Nano))
	f := param("from", from)
	return []string{"start < " + param("to", to), end + " >= " + f, "(NOT " + telemetryReadings + " OR start >= " + f + ")"}, nil
}

// telemetryWhere is the whole predicate of a question: the caller's projects, the time and the filters.
func telemetryWhere(q *Request, r *contract.TelemetryQueryRequest, out *contract.TelemetryQueryReply, params map[string]string) (string, error) {
	where, err := telemetryMoment(r, out, params)
	if err != nil {
		return "", err
	}
	where = append(where, "("+q.spanFilter(params)+")")
	equal := func(column, key string, value *string) {
		if value != nil {
			params[key] = *value
			where = append(where, column+" = {"+key+":String}")
		}
	}
	equal("service", "service", r.Service)
	equal("host_id", "host", r.Host)
	equal("name", "name", r.Name)
	equal("error_class", "errorClass", r.ErrorClass)
	equal("project_id", "project", r.ProjectId)
	equal("execution_id", "execution", r.ExecutionId)
	equal("task_id", "task", r.TaskId)
	if r.Kind != nil {
		equal("kind", "kind", ptr(string(*r.Kind)))
	}
	failures := r.Outcome != nil && *r.Outcome == "error"
	if failures {
		where = append(where, "(outcome = 'error' OR "+statementFailed+")")
	} else if r.Outcome != nil {
		equal("outcome", "outcome", ptr(string(*r.Outcome)))
		where = append(where, "NOT "+statementFailed)
	}
	if r.NamePrefix != nil {
		params["prefix"] = *r.NamePrefix
		where = append(where, "startsWith(name, {prefix:String})")
	}
	if r.Kind == nil && r.Name == nil && r.NamePrefix == nil {
		if failures {
			where = append(where, "(NOT "+telemetryReadings+" OR "+statementFailed+")") // a failed statement is a failure
		} else {
			where = append(where, "NOT "+telemetryReadings) // readings are not work
		}
	}
	if r.MinDurationMs != nil {
		params["minNs"] = strconv.FormatUint(uint64(max(*r.MinDurationMs, 0)*1e6), 10)
		where = append(where, "duration_ns >= {minNs:UInt64}")
	}
	for i, a := range r.Where {
		if a.Key == "" {
			return "", fail(400, "where needs a key")
		}
		k := "w" + strconv.Itoa(i)
		params[k] = a.Key
		// A statement's row names its largest caller in fleet.operation and every caller in an attribute of its own.
		if a.Key == "fleet.operation" && a.Value != nil {
			params[k+"v"], params[k+"o"] = *a.Value, statementOperationAttr+*a.Value
			where = append(where, "(attrs[{"+k+":String}] = {"+k+"v:String} OR mapContains(attrs, {"+k+"o:String}))")
			continue
		}
		where = append(where, q.spanHasAttr(k, a.Key))
		if a.Value != nil {
			params[k+"v"] = *a.Value
			where = append(where, "attrs[{"+k+":String}] = {"+k+"v:String}")
		}
	}
	return strings.Join(where, " AND "), nil
}

// readAtlasSpanRows returns the latest distinct observations before applying the display projection.
func readAtlasSpanRows(q *Request, where, selector string, params map[string]string) ([]spanRow, error) {
	const attrs = `mapFilter((k,v) -> k IN ('fleet.tool', 'fleet.mcp.tool', 'fleet.operation',
		'fleet.decision.version', 'fleet.decision.outcome', 'fleet.decision.reason', 'http.response.status_code'), attrs)`
	limit := ""
	if params["limit"] != "" {
		limit = " LIMIT {limit:UInt32}"
	}
	var rows []spanRow
	err := spanStore.QueryWith(q.ctx(), `SELECT `+fmt.Sprintf(spanColumns, attrs)+`, actor AS Actor FROM span
	WHERE (`+where+`) AND (`+selector+`) AND start < {to:DateTime64(6, 'UTC')}
	AND `+spanEndSQL+` >= {from:DateTime64(6, 'UTC')}
	AND `+spanEndSQL+` < {to:DateTime64(6, 'UTC')}
	ORDER BY `+spanEndSQL+` DESC, trace_id, span_id LIMIT 1 BY trace_id, span_id`+limit,
		params, telemetryQueryLimits, &rows)
	return rows, err
}

func telemetryQuery(q *Request, r *contract.TelemetryQueryRequest) (contract.TelemetryQueryReply, error) {
	out := contract.TelemetryQueryReply{Spans: []contract.Span{}, Groups: []contract.TelemetryGroup{}}
	if r.MeasurementId != nil {
		if !reflect.DeepEqual(*r, contract.TelemetryQueryRequest{MeasurementId: r.MeasurementId}) {
			return out, fail(400, "Give measurementId alone")
		}
		return readTelemetryMeasurement(q, *r.MeasurementId)
	}
	check, err := telemetryCheckRun(q)
	if err != nil {
		return out, err
	}
	view := deref(r.View)
	if view == "" {
		view = "spans"
	}
	orders := map[string]string{"longest": "duration_ns DESC, start, span_id", "start": "start, span_id",
		"newest": "start DESC, span_id", "call": longestCall + " DESC, duration_ns DESC, start, span_id"}
	order := "longest"
	if view == "groups" {
		orders = map[string]string{"total": "sum(duration_ns) DESC", "p95": "quantileTDigest(0.95)(duration_ns) DESC", "max": "max(duration_ns) DESC", "count": "count() DESC",
			"call": "max(" + longestCall + ") DESC", "newest": "max(start) DESC"}
		order = "total"
	} else if view != "spans" {
		return out, fail(400, "view must be spans or groups")
	}
	if r.Order != nil {
		order = *r.Order
	}
	if orders[order] == "" {
		return out, fail(400, "order of view=spans is longest, start, newest or call; of view=groups total, p95, max, call, count or newest")
	}
	limit := int64(50)
	if r.Limit != nil {
		limit = *r.Limit
	}
	if limit < 1 || limit > telemetryQueryRows {
		return out, fail(400, "limit must be 1 to "+strconv.Itoa(telemetryQueryRows))
	}
	if r.StepSeconds != nil && (view != "groups" || *r.StepSeconds < 1 || *r.StepSeconds > 90*86400) {
		return out, fail(400, "stepSeconds needs view=groups and is 1 to "+strconv.Itoa(90*86400))
	}
	offset := uint64(0)
	if r.Cursor != nil {
		n, err := strconv.ParseUint(*r.Cursor, 10, 32)
		if err != nil {
			return out, fail(400, "cursor must be the next of an earlier reply to the same question")
		}
		offset = n
	}
	params := map[string]string{"offset": strconv.FormatUint(offset, 10)}
	taskID, err := telemetryTarget(q, r.TaskId, r.ProjectId, r.ExecutionId)
	if err != nil {
		return out, err
	}
	if r.TaskId != nil {
		asked := *r
		asked.TaskId, r = &taskID, &asked
	}
	where, err := telemetryWhere(q, r, &out, params)
	if err != nil {
		return out, err
	}
	// A check's window after the installation counts only work that began on it, not what was still running then.
	if from, err := time.Parse(time.RFC3339, deref(r.From)); check != nil && err == nil && !check.subject.installedAt.IsZero() && !from.Before(check.subject.installedAt) {
		params["installed"] = check.subject.installedAt.UTC().Format(obs.TimeFormat)
		where += " AND start >= {installed:DateTime64(6, 'UTC')}"
	}
	if spanStore == nil {
		return out, fail(503, "Span store unavailable")
	}
	select {
	case telemetryQuerySlots <- struct{}{}:
		defer func() { <-telemetryQuerySlots }()
	default:
		out.Refused, out.Narrow = ptr("Other questions are running"), ptr("Ask again in a few seconds.")
		return out, nil
	}
	params["limit"] = strconv.FormatInt(limit+1, 10)
	if view == "groups" {
		by, step := orders[order]+", service, name", ""
		if r.StepSeconds != nil {
			params["step"] = strconv.FormatInt(*r.StepSeconds, 10)
			step = "toString(toStartOfInterval(start, toIntervalSecond({step:UInt32}), 'UTC'))"
			if order == "newest" {
				by = "stepStart DESC, sum(duration_ns) DESC, service, name"
			} else {
				by = "stepStart, " + by
			}
		}
		err = telemetryGroups(q, &out, r.Attributes, where, step, by, params)
	} else {
		attrs := "attrs"
		if r.Attributes != nil {
			params["keys"] = clickhouseStrings(r.Attributes)
			attrs = "mapFilter((k, v) -> has({keys:Array(String)}, k), attrs)"
		}
		var rows []spanRow
		err = spanStore.QueryWith(q.ctx(), `SELECT `+fmt.Sprintf(spanColumns, attrs)+` FROM span WHERE `+where+
			` ORDER BY `+orders[order]+`, trace_id LIMIT {limit:UInt32} OFFSET {offset:UInt32}`, params, telemetryQueryLimits, &rows)
		for _, x := range rows {
			s := q.spanOf(&x)
			for _, k := range []string{"db.calls", "db.ms"} { // made from columns, so the SQL filter does not see them
				if r.Attributes != nil && !slices.Contains(r.Attributes, k) {
					delete(s.Attrs, k)
				}
			}
			out.Spans = append(out.Spans, s)
		}
	}
	if hit := obs.LimitHit(err); hit != "" {
		out.Spans, out.Groups = []contract.Span{}, []contract.TelemetryGroup{}
		out.Refused, out.Narrow = ptr("The question reached its "+hit+" limit; nothing is returned"), ptr(narrowQuestion)
		return out, nil
	} else if err != nil {
		return out, fail(503, "Span store: "+err.Error())
	}
	if len(out.Spans)+len(out.Groups) == 0 && offset == 0 && len(r.Where) > 0 {
		if err := telemetryUnknownKeys(q, r, &out, params); err != nil {
			return out, fail(503, "Span store: "+err.Error())
		}
	}
	cutTelemetryReply(&out, int(limit), int(offset), view == "spans" && r.Attributes == nil, len(r.Attributes) > 0)
	if check == nil {
		return out, nil
	}
	m := contract.TelemetryMeasurement{Operation: "telemetry_query", Count: int64(len(out.Spans))}
	for _, s := range out.Spans {
		m.Versions = addVersion(m.Versions, deref(s.Version))
	}
	for _, g := range out.Groups {
		m.Count += g.Count
	}
	switch {
	case out.Truncated:
		m.Reason = ptr("The reply is truncated.")
	case offset > 0:
		m.Reason = ptr("The reply is a later page, not the whole answer.")
	}
	from, _ := time.Parse(time.RFC3339, deref(r.From))
	to, _ := time.Parse(time.RFC3339, deref(r.To))
	out.Measurement, err = saveTelemetryMeasurement(q, check, m, from, to, r, out)
	return out, err
}

func addVersion(versions []string, v string) []string {
	if v == "" || slices.Contains(versions, v) {
		return versions
	}
	return append(versions, v)
}

// telemetryUnknownKeys names in narrow the where keys that no span of the asked time has, whatever the other filters say:
// without that a typing error reads as "nothing happened". A lookup over its limit says that the keys were not checked.
func telemetryUnknownKeys(q *Request, r *contract.TelemetryQueryRequest, out *contract.TelemetryQueryReply, params map[string]string) error {
	moment, err := telemetryMoment(r, &contract.TelemetryQueryReply{}, params)
	if err != nil {
		return err
	}
	asked := make([]string, 0, len(r.Where))
	for _, a := range r.Where {
		if !updaterEvidenceAttr(a.Key) {
			asked = append(asked, a.Key)
		}
	}
	if len(asked) == 0 {
		return nil
	}
	params["asked"] = clickhouseStrings(asked)
	var rows []struct{ K string }
	err = spanStore.QueryWith(q.ctx(), `SELECT DISTINCT arrayJoin(arrayIntersect(mapKeys(attrs), {asked:Array(String)})) AS K FROM span WHERE `+
		strings.Join(append(moment, "("+q.spanFilter(params)+")"), " AND "), params, telemetryQueryLimits, &rows)
	if hit := obs.LimitHit(err); hit != "" {
		for i := range asked {
			asked[i] = strconv.Quote(asked[i])
		}
		out.Narrow = ptr("Whether a span has the attribute key " + strings.Join(asked, ", ") + " that where names was not checked: the lookup reached its " + hit + " limit. A shorter time range lets it be checked.")
		return nil
	} else if err != nil {
		return err
	}
	var unknown []string
	for _, key := range asked {
		// db.calls and db.ms are spelled right and no span holds them: they are made from columns.
		if key != "db.calls" && key != "db.ms" && !slices.ContainsFunc(rows, func(x struct{ K string }) bool { return x.K == key }) && !slices.Contains(unknown, strconv.Quote(key)) {
			unknown = append(unknown, strconv.Quote(key))
		}
	}
	if len(unknown) > 0 {
		out.Narrow = ptr("No span of the asked time has the attribute key " + strings.Join(unknown, ", ") + " that where names. Check the spelling.")
	}
	return nil
}

// cutTelemetryReply keeps whole rows within the row and byte limits, says what was left out and gives the cursor of the
// rows after them. all: spans with every attribute; named: the question named attributes.
func cutTelemetryReply(out *contract.TelemetryQueryReply, limit, offset int, all, named bool) {
	var cut []string
	found := len(out.Spans) + len(out.Groups)
	more := found > limit
	if len(out.Spans) > limit || len(out.Groups) > limit {
		out.Spans, out.Groups = out.Spans[:min(limit, len(out.Spans))], out.Groups[:min(limit, len(out.Groups))]
		cut = append(cut, fmt.Sprintf("More than %d rows follow in the asked order (limit is at most %d).", limit, telemetryQueryRows))
	}
	size := 0
	fits := func(row any) bool {
		b, _ := json.Marshal(row)
		size += len(b) + 1
		return size <= telemetryQueryBytes
	}
	advice := ""
	if named {
		advice = " Naming fewer attributes fits more rows."
	} else if all {
		advice = " Naming the attributes you need fits more rows."
	}
	stripped := false
	for i := range out.Spans {
		if i == 0 {
			if b, _ := json.Marshal(out.Spans[0]); len(b) >= telemetryQueryBytes {
				out.Spans[0].Attrs, stripped = nil, true
			}
		}
		if !fits(out.Spans[i]) {
			cut = append(cut, fmt.Sprintf("The reply holds %d rows at its size limit.", i)+advice)
			out.Spans = out.Spans[:i]
			break
		}
	}
	for i := range out.Groups {
		if !fits(out.Groups[i]) {
			cut = append(cut, fmt.Sprintf("The reply holds %d groups at its size limit.", i)+advice)
			out.Groups = out.Groups[:i]
			break
		}
	}
	if stripped {
		cut = append(cut, "The attributes of the first span do not fit a reply and are left out; name the ones you need.")
	}
	// Rows are left out only when some were kept or none fits: without a row there is no place to go on from.
	if kept := len(out.Spans) + len(out.Groups); len(cut) > 0 && kept > 0 && (more || kept < found) {
		out.Next = ptr(strconv.Itoa(offset + kept))
		cut = append(cut, "Ask the same question with cursor "+*out.Next+" for the rows that follow. "+narrowQuestion)
	}
	if len(cut) > 0 {
		out.Truncated, out.Narrow = true, ptr(strings.Join(cut, " "))
	}
}

// telemetryGroups reads one row per service and name; each asked attribute adds its count and, where numeric, its sum,
// median, p95 and maximum.
func telemetryGroups(q *Request, out *contract.TelemetryQueryReply, keys []string, where, step, order string, params map[string]string) error {
	columns, by := "", "service, name"
	if step != "" {
		columns, by = ", "+step+" AS stepStart", "stepStart, service, name"
	}
	for i, key := range keys {
		n := strconv.Itoa(i)
		params["a"+n] = key
		has := q.spanHasAttr("a"+n, key)
		v := "toFloat64OrNull(if(" + has + ", attrs[{a" + n + ":String}], ''))"
		columns += ", [toFloat64(countIf(" + has + ")), toFloat64(count(" + v + ")), ifNull(sum(" + v + "), 0), " +
			"ifNull(toFloat64(quantileTDigest(0.5)(" + v + ")), 0), ifNull(toFloat64(quantileTDigest(0.95)(" + v + ")), 0), ifNull(max(" + v + "), 0)] AS A" + n
	}
	var rows []map[string]json.RawMessage
	// errors of a statement's rows are its failed calls, as items are its calls.
	if err := spanStore.QueryWith(q.ctx(), `SELECT service AS service, name AS name, count() AS count,
	countIf(outcome = 'error' AND NOT `+statementFailed+`) + sum(toUInt64OrZero(attrs['db.statement.errors'])) AS errors,
	nullIf(max(`+longestCall+`), 0) / 1000 AS maxCallMs,
	countIf(outcome = 'refused') AS refused, sum(ifNull(items, 0)) AS items, sum(duration_ns) / 1e6 AS sumMs,
	quantileTDigest(0.5)(duration_ns / 1e6) AS p50Ms, quantileTDigest(0.95)(duration_ns / 1e6) AS p95Ms, max(duration_ns) / 1e6 AS maxMs,
	argMax(trace_id, duration_ns) AS maxTraceId,
	arrayDistinct(arrayMap(x -> x.2, groupArraySorted(5)((-toInt64(duration_ns), toString(trace_id))))) AS traceIds`+columns+`
	FROM span WHERE `+where+` GROUP BY `+by+` ORDER BY `+order+` LIMIT {limit:UInt32} OFFSET {offset:UInt32}`, params, telemetryQueryLimits, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		var g contract.TelemetryGroup
		b, _ := json.Marshal(row) // the attribute columns are not fields of the group and are ignored
		if err := json.Unmarshal(b, &g); err != nil {
			return err
		}
		if g.StepStart != nil {
			g.StepStart = ptr(chTime(*g.StepStart))
		}
		for i, key := range keys {
			var v []float64
			if err := json.Unmarshal(row["A"+strconv.Itoa(i)], &v); err != nil || len(v) != 6 {
				return fmt.Errorf("attribute %s: unreadable aggregate: %v", key, err)
			}
			a := contract.TelemetryAttributeStats{Key: key, Count: int64(v[0])}
			if v[1] > 0 {
				a.Sum, a.P50, a.P95, a.Max = &v[2], &v[3], &v[4], &v[5]
			}
			g.Attributes = append(g.Attributes, a)
		}
		out.Groups = append(out.Groups, g)
	}
	return nil
}
