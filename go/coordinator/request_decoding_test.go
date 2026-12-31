package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"fleet/contract"
	"fleet/obs"
	"fleet/updatedrain"
)

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Requirement N5 (the request struct is the contract). Risk: encoding/json matches keys without regard to case and
// reads a missing number as 0, so a body acts on another host or run than the one checked, or a stop budget of 0
// cancels a person's work.
func TestRequestDecoding(t *testing.T) {
	var got string
	status := typedOp(func(_ *Request, r *contract.ExecutionStatusRequest) (string, error) {
		got = r.ExecutionId
		return "", nil
	})
	if _, err := status(&Request{body: json.RawMessage(`{"executionId":"mine","executionid":"other"}`)}); err == nil {
		t.Errorf("a differently cased key reached the handler, which saw %q", got)
	}
	if _, err := status(&Request{body: json.RawMessage(`{"executionId":"mine","extra":1}`)}); err != nil || got != "mine" {
		t.Errorf("exact body: %v, saw %q", err, got)
	}
	budget := typedOp(func(*Request, *contract.BudgetSetRequest) (string, error) { return "", nil })
	if _, err := budget(&Request{body: json.RawMessage(`{"scope":"person","scopeId":"a@b","unit":"wall_ms","action":"stop"}`)}); err == nil {
		t.Error("a budget without its limit was accepted")
	}
	if _, err := budget(&Request{body: json.RawMessage(`{"scope":"person","scopeId":"a@b","unit":"wall_ms","limit":0}`)}); err != nil {
		t.Errorf("a budget with limit 0: %v", err)
	}

	receipt, catalogue := reflect.TypeOf(contract.ChildReceipt{}), reflect.TypeOf(contract.AccountCatalogue{})
	for _, c := range []struct {
		name, body string
		t          reflect.Type
		ok         bool
	}{
		{"host body", `{"hostId":"a","executionId":"e","commandId":"c","delegation":{"input":"i","profileId":"p","requestId":"r"},"extra":1}`, receipt, true},
		{"second hostId in another case", `{"hostId":"a","HostID":"b","executionId":"e","commandId":"c","delegation":{"input":"i","profileId":"p","requestId":"r"}}`, receipt, false},
		{"missing executionId", `{"hostId":"a","commandId":"c","delegation":{"input":"i","profileId":"p","requestId":"r"}}`, receipt, false},
		{"another case in a list element", `{"accountId":"a","bindings":[{"name":"x","NAME":"y","executable":"/e","environment":{},"behaviorApproved":true}]}`, catalogue, false},
	} {
		if err := hostKeys([]byte(c.body), c.t); (err == nil) != c.ok {
			t.Errorf("%s: %v, want ok %v", c.name, err, c.ok)
		}
	}

	// The coordinator's own update opened an error-spike Problem (P-5733): its answer while it drains is a refusal by
	// design. The client still gets the 503 to retry, and any other 503 stays an error.
	t.Run("draining for an update", func(t *testing.T) {
		home, err := os.MkdirTemp("", "drain") // short: a socket path is limited
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		t.Setenv("HOME", home)
		a := &App{}
		idle := func(context.Context) (string, error) { return "", nil }
		if err := updatedrain.Listen(t.Context(), "coordinator", &a.updateDrain, idle, nil); err != nil {
			t.Fatal(err)
		}
		failing := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, fail(http.StatusServiceUnavailable, "Database transaction admission timed out"))
		})
		answer := func() (*httptest.ResponseRecorder, *obs.Span) {
			var server *obs.Span
			w := httptest.NewRecorder()
			obs.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				server = obs.From(r.Context())
				a.trackUpdateRequests(failing).ServeHTTP(w, r)
			}), spanName).ServeHTTP(w, httptest.NewRequest("POST", "/api/ops/tasks_list", nil))
			return w, server
		}
		if w, server := answer(); w.Code != 503 || server.Outcome != obs.Error {
			t.Errorf("a failing 503: %d %s, want 503 %s", w.Code, server.Outcome, obs.Error)
		}
		release, err := updatedrain.Begin(home, "coordinator", false)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if w, server := answer(); w.Code != 503 || w.Header().Get("Retry-After") != "1" ||
			!strings.Contains(w.Body.String(), "draining for an update") || server.Outcome != obs.Refused {
			t.Errorf("while draining: %d %q %s, want 503 with Retry-After, %s", w.Code, w.Body, server.Outcome, obs.Refused)
		}
	})

	t.Run("protected updater trace", checkProtectedUpdaterTrace)

	// A host deletes its spans on a 200: it gets one only for a batch on this disk, and ClickHouse is not asked. While
	// the span table is behind, the rules that read it keep what they found (fleet-telemetry.md#6-rules).
	t.Run("host spans", func(t *testing.T) {
		down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
		defer down.Close()
		store, writer, silent := spanStore, spanWriter, ruleHostSilent
		defer func() { spanStore, spanWriter, ruleHostSilent = store, writer, silent }()
		spanStore = &obs.ClickHouse{URL: down.URL}
		spanWriter = &obs.Writer{CH: spanStore, Path: filepath.Join(t.TempDir(), "spans.sqlite"), Every: time.Millisecond}
		_, span := obs.Start(t.Context(), "run", obs.KindInternal)
		span.Service, span.HostID = "executor", "a"
		span.End(nil)
		q := &Request{host: &authHost{HostID: "a"}}
		batch := &contract.SpanBatchRequest{BatchId: "1", Spans: []json.RawMessage{jsonBytes(span)}}
		if _, err := hostSpans(q, batch); err == nil || !strings.Contains(err.Error(), "unavailable") {
			t.Fatalf("without the store: %v", err)
		}
		ctx, stop := context.WithCancel(t.Context())
		defer func() { stop(); spanWriter.Wait(10 * time.Second) }()
		spanWriter.Run(ctx)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, err := spanWriter.Waiting(); err == nil {
				break
			} else if time.Now().After(deadline) {
				t.Fatal(err)
			}
		}
		for range 2 {
			if reply, err := hostSpans(q, batch); err != nil || reply.(contract.SpanBatchReply).Accepted != 1 {
				t.Fatalf("with ClickHouse down: %+v, %v", reply, err)
			}
		}
		// A stalled upload is no refusal of the body: every cut answers one 504, and only the span tells why (fleet-telemetry.md
		// Service decisions). Both places that give up on a body, the gzip header and the JSON read.
		for _, c := range []struct {
			err             error
			outcome, reason string
		}{
			{context.Canceled, "cancelled", "cancelled"},
			{&net.OpError{Op: "read", Err: errors.New("connection reset")}, "unknown", "unavailable"},
			{os.ErrDeadlineExceeded, "error", "timeout"},
		} {
			for _, encoding := range []string{"", "gzip"} {
				sent := `{"a`
				if encoding == "gzip" {
					sent = "\x1f\x8b" // a cut gzip header
				}
				r := httptest.NewRequest("POST", contract.RouteSpans.Path, io.MultiReader(strings.NewReader(sent), iotest.ErrReader(c.err)))
				r.Header.Set("Content-Encoding", encoding)
				q := &Request{host: &authHost{HostID: "a"}}
				var server *obs.Span
				w := httptest.NewRecorder()
				obs.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					server, q.r = obs.From(r.Context()), r
					writeError(w, (&App{}).readBody(q))
				}), func(*http.Request) string { return "POST body" }).ServeHTTP(w, r)
				got := []string{strconv.Itoa(w.Code), w.Header().Get("Content-Type"), w.Body.String(), server.Outcome, server.ErrorClass,
					server.Attrs["fleet.decision.outcome"], server.Attrs["fleet.decision.reason"], string(q.body)}
				want := []string{"504", "application/json; charset=utf-8", `{"statusCode":504,"error":"Gateway Timeout","message":"Body not received"}` + "\n",
					obs.Error, "http_5xx", c.outcome, c.reason, ""}
				if !slices.Equal(got, want) {
					t.Errorf("%v %q: %q, want %q", c.err, encoding, got, want)
				}
			}
		}
		var he *HTTPError
		if err := (&App{}).readBody(&Request{r: httptest.NewRequest("POST", contract.RouteSpans.Path, strings.NewReader(`{a`))}); !errors.As(err, &he) || he.Code != 400 {
			t.Errorf("a broken body: %v, want 400", err)
		}
		// The request's span says who sent the batch and where the time went (T-FLT-1423): the host's span_id is its own.
		ctx2, server := obs.Start(t.Context(), "", obs.KindServer)
		sent := jsonBytes(batch)
		slow := &Request{host: &authHost{HostID: "a"}, r: httptest.NewRequestWithContext(ctx2, "POST", contract.RouteSpans.Path,
			io.MultiReader(readerFunc(func([]byte) (int, error) { time.Sleep(20 * time.Millisecond); return 0, io.EOF }), bytes.NewReader(sent)))}
		var got contract.SpanBatchRequest
		if err := errors.Join((&App{}).readBody(slow), decode(slow.body, &got)); err != nil {
			t.Fatal(err)
		}
		if _, err := hostSpans(slow, &got); err != nil {
			t.Fatal(err)
		}
		attrs := server.Attrs
		if ms, _ := strconv.Atoi(attrs["fleet.body_read_ms"]); ms < 20 || attrs["fleet.body_bytes"] != strconv.Itoa(len(sent)) ||
			attrs["fleet.sender_host"] != "a" || attrs["fleet.spans"] != "1" ||
			attrs["fleet.decode_ms"] == "" || attrs["fleet.handle_ms"] == "" || attrs["fleet.store_ms"] == "" {
			t.Errorf("the request's span: %v", attrs)
		}
		// A host that only reports telemetry tells of its lost spans too.
		_, gap := obs.Start(t.Context(), "telemetry.gap", obs.KindCheck)
		gap.Service, gap.HostID, gap.Start = "executor", "b", time.Now().UTC().Format(obs.TimeFormat)
		reporter := &Request{host: &authHost{HostID: "b", TelemetryOnly: true}}
		if reply, err := hostSpans(reporter, &contract.SpanBatchRequest{BatchId: "gap", Spans: []json.RawMessage{jsonBytes(gap)}}); err != nil || reply.(contract.SpanBatchReply).Accepted != 1 {
			t.Fatalf("a lost interval: %+v, %v", reply, err)
		}
		if got, err := spanWriter.Waiting(); err != nil || got.Rows != 2 {
			t.Fatalf("waiting %+v, %v; want each batch once", got, err)
		}
		ruleHostSilent = 0
		_, err := spanRules(ctx, &passHistory{})
		_, _, latency := requestLatencyFindings(ctx)
		_, _, inbox := inboxReadBudgetFindings(ctx)
		for _, err := range []error{err, latency, inbox} {
			if err == nil || !strings.Contains(err.Error(), "behind") {
				t.Errorf("a rule judged a table that is behind: %v", err)
			}
		}
		// A running pass is judged by its own longest run, or by the one that its open Problem was opened against (23 December
		// 2026: a pass that never took over 14 s ran for 21 minutes behind a text of its first 69 seconds).
		ruleHostSilent = silent
		dir := updateSpanDir
		defer func() { updateSpanDir = dir }()
		absentSpool := filepath.Join(t.TempDir(), "absent")
		updateSpanDir = absentSpool
		noLongest := false // the store refuses the read of the longest runs, and that one alone
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch sql, _ := io.ReadAll(r.Body); {
			case strings.Contains(string(sql), "'fleet.questions.read'"):
				_, _ = io.WriteString(w, `{"Name":"projects_view","Calls":199,"P95":953}
{"Name":"nav_counts","Calls":199,"P95":90}`)
			case strings.Contains(string(sql), "AS Longest") && noLongest:
				w.WriteHeader(400)
			case strings.Contains(string(sql), "AS Idle"):
				_, _ = io.WriteString(w, `{"Name":"pass.invented","Idle":2400.5}
{"Name":"pass.invented-new","Idle":4000}`)
			case strings.Contains(string(sql), "AS Longest"):
				_, _ = io.WriteString(w, `{"Name":"pass.invented","Longest":13.8}`)
			case strings.Contains(string(sql), "AS ClickHouseClockUs"):
				_, _ = io.WriteString(w, `{"Name":"pass.invented","TraceID":"t"}
{"Name":"pass.invented-new","TraceID":"t"}`)
			case strings.Contains(string(sql), "'telemetry.drops'"):
				_, _ = io.WriteString(w, `{"Service":"gateway","Age":1799}
{"Service":"publisher","Age":1860}`)
			case strings.Contains(string(sql), "'host.heartbeat' GROUP BY") && noLongest:
				_, _ = io.WriteString(w, `{"HostID":"a","Age":3600}`)
			}
		}))
		defer up.Close()
		spanStore = &obs.ClickHouse{URL: up.URL}
		// Few calls open no Problem. An open one clears without calls or within budget, and stays while they are slow.
		found, judged, err := inboxReadBudgetFindings(ctx)
		for name, clean := range map[string]bool{"home_view": true, "nav_counts": true, "projects_view": false} {
			if err != nil || len(found) != 0 || judged[inboxReadBudgetPrefix+name] != clean {
				t.Errorf("read budget of %s with few calls: %v, %v, %v; want clean %v", name, found, judged, err, clean)
			}
		}
		for _, c := range []struct {
			pass    string
			running bool
			ago     time.Duration
			usual   float64
			want    string
		}{
			{"invented", true, 13 * time.Second, 0, ""},
			{"invented", true, 69 * time.Second, 0, "Coordinator pass pass.invented has been running for 69 seconds."},
			{"invented", true, 13 * time.Second, 12, "Coordinator pass pass.invented has been running for 13 seconds."},
			{"invented", false, 21 * time.Minute, 0, "Coordinator pass pass.invented last completed 21 minutes ago."},
			{"invented-new", true, 29 * time.Second, 0, ""},
			{"invented-new", true, 31 * time.Second, 0, "Coordinator pass pass.invented-new has been running for 31 seconds."},
		} {
			passIntervals.Store(c.pass, 10*time.Second)
			passRuns.Lock()
			passRuns.m[c.pass] = passRun{c.running, time.Now().Add(-c.ago)}
			passRuns.Unlock()
			found, err := spanRules(ctx, &passHistory{usual: map[string]float64{"problem:absence:pass." + c.pass: c.usual}})
			got := ""
			for _, f := range found {
				got += deref(f.Text)
			}
			if err != nil || got != c.want {
				t.Errorf("%s %v for %s: %q, %v; want %q", c.pass, c.running, c.ago, got, err, c.want)
			}
			passIntervals.Delete(c.pass)
		}
		// A long pass waits out the rest of its interval after a start: 20 of 60 minutes when its last run ended 40
		// minutes ago. One that is overdue, or has no run on record, runs after the minute, never a full interval later.
		ends, err := readPassLastEnds(ctx)
		for pass, want := range map[string]time.Duration{"pass.invented": 20 * time.Minute, "pass.invented-new": time.Minute, "pass.never": time.Minute} {
			if got := passFirstWait(time.Hour, ends[pass]).Round(time.Minute); err != nil || got != want {
				t.Errorf("first wait of %s after a start: %v, %v; want %v", pass, got, err, want)
			}
		}
		// Checks per hour: an hour counts when it is over, was listed without a gap and all its runs ended. A pull
		// request's cancelled run is no result, a cancelled run on main is a failure (GitHub ends a job past its time
		// limit so), a run counts by its last conclusion, and an hour behind a gap stays unknown, not zero.
		ciHours, ciSeen, ciCoveredFrom, ciListedAt = map[time.Time]ciHourCount{}, map[int64]ciSeenRun{}, time.Time{}, time.Time{}
		day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
		checkRun := func(id float64, at time.Duration, conclusion string) ciRun {
			r := ciRun{ID: &id, Status: "in_progress", Path: ".github/workflows/ci.yml", CreatedAt: day.Add(at).Format(time.RFC3339)}
			if conclusion != "" {
				r.Status, r.Conclusion = "completed", &conclusion
			}
			return r
		}
		at := func(h, m int) time.Duration { return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute }
		replaced, timedOut := checkRun(3, at(10, 30), "cancelled"), checkRun(5, at(10, 40), "cancelled")
		replaced.Event, timedOut.Event = "pull_request", "push"
		first := ciNoteRuns([]ciRun{checkRun(4, at(11, 10), ""), timedOut, replaced, checkRun(2, at(10, 20), "failure"), checkRun(1, at(10, 5), "success")}, day, day.Add(at(12, 10)))
		_, open := first[day.Add(at(11, 0))]
		later := ciNoteRuns([]ciRun{checkRun(4, at(11, 10), "success")}, day, day.Add(at(12, 20)))
		page := make([]ciRun, ciListPage)
		for i := range page {
			page[i] = checkRun(float64(100+i), at(15, 30)+time.Duration(ciListPage-i)*time.Second, "success")
		}
		behind := ciNoteRuns(page, day, day.Add(at(17, 10)))
		_, partial := behind[day.Add(at(15, 0))]
		if first[day.Add(at(10, 0))] != (ciHourCount{Passed: 1, Failed: 2}) || !replaced.stopped("cancelled") || timedOut.stopped("cancelled") || open || len(first) != 11 || later[day.Add(at(11, 0))] != (ciHourCount{Passed: 1}) ||
			partial || behind[day.Add(at(16, 0))] != (ciHourCount{}) || len(behind) != 1 {
			t.Errorf("checks per hour: first %v, after the run ended %v, behind a gap %v", first, later, behind)
		}
		ciHours = nil
		// A failed job is one row: no summary job beside its part, and nothing of a run that a newer push cancelled.
		shown := ciFailedShown([]contract.CiJob{{RunId: 1, Name: ciSummaryJob}, {RunId: 1, Name: "go-test"}, {RunId: 2, Name: ciSummaryJob}, {RunId: 3, Name: "go-build"}}, map[int64]bool{3: true})
		if len(shown) != 2 || shown[0].Name != "go-test" || shown[1].RunId != 2 {
			t.Errorf("failed jobs shown: %+v", shown)
		}
		updateSpanDir = t.TempDir()
		silentOnes, err := spanRules(ctx, &passHistory{})
		silence := ""
		for _, f := range silentOnes {
			silence += f.Cause + " " + deref(f.Text) + "\n"
		}
		const unknown = ". Until it reports again, no recorded errors does not mean that it works.\n"
		if want := "problem:absence:program.fleet-update Program fleet-update has sent no telemetry for at least 7 days" + unknown +
			"problem:absence:program.publisher Program publisher has sent no telemetry for 31 minutes" + unknown; err != nil || silence != want {
			t.Errorf("silent programs: %q, %v; want %q", silence, err, want)
		}
		updateSpanDir = absentSpool
		noLongest = true
		passIntervals.Store("invented", 10*time.Second)
		defer passIntervals.Delete("invented")
		for ago, want := range map[time.Duration][]string{29 * time.Second: {"absence-host"}, 31 * time.Second: {"absence-host", "absence-pass"}} {
			passRuns.Lock()
			passRuns.m["invented"] = passRun{true, time.Now().Add(-ago)}
			passRuns.Unlock()
			history := &passHistory{}
			found, err := spanRules(ctx, history)
			var got []string
			for _, f := range found {
				got = append(got, f.Rule)
			}
			if err != nil || history.err == nil || !slices.Equal(got, want) {
				t.Errorf("without the longest runs, %s: %v, %v, %v; want %v", ago, got, err, history.err, want)
			}
		}
	})

	// A question about the past (fleet-telemetry.md §5): it finds spans that began before the range, keeps to the
	// caller's projects, runs under its limits, and says when it was cut or refused.
	t.Run("span questions", func(t *testing.T) {
		var sql, params string
		reply := `{"Name":"a","DurationNs":1}
{"Name":"b","DurationNs":1}`
		status := 200
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			sql, params = string(b), r.URL.RawQuery
			if status != 200 {
				w.Header().Set("X-ClickHouse-Exception-Code", "159")
				w.WriteHeader(status)
				return
			}
			_, _ = io.WriteString(w, reply)
		}))
		defer fake.Close()
		store := spanStore
		defer func() { spanStore = store }()
		spanStore = &obs.ClickHouse{URL: fake.URL}
		ask := func(r contract.TelemetryQueryRequest) (contract.TelemetryQueryReply, error) {
			return telemetryQuery(&Request{r: httptest.NewRequest("POST", "/", nil), person: &Person{Grants: []personGrant{{"project", "mine"}}},
				hubSpanProjects: []string{"mine"}}, &r)
		}
		from, to := "2026-12-24T14:00:00Z", "2026-12-24T15:00:00Z"
		out, err := ask(contract.TelemetryQueryRequest{From: &from, To: &to, Limit: ptr(int64(1))})
		if err != nil || len(out.Spans) != 1 || !out.Truncated || out.Narrow == nil {
			t.Fatalf("a cut reply: %+v, %v", out, err)
		}
		for _, want := range []string{"start < {to:", "addMicroseconds(start, intDiv(duration_ns, 1000)) >= {from:", "project_id IN {scope:", "project_id IN {hub:", "attrs['fleet.disk.project_scope'] = 'exclusive'"} {
			if !strings.Contains(sql, want) {
				t.Errorf("a range question lacks %q: %s", want, sql)
			}
		}
		var trace contract.TelemetryTraceReply
		reader := &Request{r: httptest.NewRequest("POST", "/", nil), person: &Person{Grants: []personGrant{{"project", "mine"}}}}
		if err := readTraceSpans(reader, &trace, "name = 'host.disk'", map[string]string{}, 1, nil); err != nil ||
			!strings.Contains(sql, "attrs['fleet.disk.project_scope'] = 'exclusive'") {
			t.Errorf("a scoped trace read was missing the exclusive disk filter: %v: %s", err, sql)
		}
		// FLT-117: every request's root span carries a decision. A Hub reader with full access has the span without it, a
		// trace counts what its reader does not see, and a question about decisions counts only spans with a project.
		hub := &Request{r: httptest.NewRequest("POST", "/", nil), person: &Person{Owner: true}, hubSpanProjects: []string{"mine"}}
		reply = `{"Name":"task_get","Kind":"server","Visible":1,"Attrs":{"fleet.decision.version":"1","http.route":"task_get"}}
{"Name":"other"}`
		trace = contract.TelemetryTraceReply{}
		if err := readTraceSpans(hub, &trace, "trace_id = {t:String}", map[string]string{"t": "1"}, 9, nil); err != nil || trace.Hidden != 1 ||
			len(trace.Spans) != 1 || !maps.Equal(trace.Spans[0].Attrs, map[string]string{"http.route": "task_get"}) ||
			!strings.Contains(sql, "FROM span WHERE trace_id = {t:String} ORDER BY") || strings.Contains(sql, "fleet.decision") {
			t.Errorf("a trace read through the Hub: %+v, %v: %s", trace, err, sql)
		}
		question := contract.TelemetryQueryRequest{At: &from, Name: ptr("task_get")}
		if out, err := telemetryQuery(hub, &question); err != nil || len(out.Spans) != 2 || out.Spans[0].Attrs["http.route"] == "" ||
			out.Spans[0].Attrs["fleet.decision.version"] != "" || strings.Contains(sql, "fleet.decision") {
			t.Errorf("a root span read through the Hub: %+v, %v: %s", out, err, sql)
		}
		question.Where = []contract.TelemetryAttributeFilter{{Key: "fleet.decision.version"}}
		if _, err := telemetryQuery(hub, &question); err != nil || !strings.Contains(sql, "mapContains(attrs, {w0:String}) AND notEmpty(ifNull(project_id, ''))") {
			t.Errorf("a question about decisions through the Hub: %v: %s", err, sql)
		}
		if _, err := ask(contract.TelemetryQueryRequest{At: &from}); err != nil || !strings.Contains(sql, "start <= {at:") {
			t.Errorf("a moment: %v: %s", err, sql)
		}
		for _, want := range []string{"readonly=2", "max_memory_usage=1000000000", "max_threads=2", "max_execution_time=20", "max_rows_to_read="} {
			if !strings.Contains(params, want) {
				t.Errorf("a question runs without %s: %s", want, params)
			}
		}
		status = 500
		if out, err := ask(contract.TelemetryQueryRequest{At: &from}); err != nil || out.Refused == nil || out.Narrow == nil {
			t.Errorf("a question over its time limit: %+v, %v", out, err)
		}
		if _, err := ask(contract.TelemetryQueryRequest{At: &from, From: &from, To: &to}); err == nil {
			t.Error("a moment and a range together were accepted")
		}
	})
}

// Exercise the actual spool format, writer queue, host intake and trace reader. The loopback store
// projects the trace rows from the received JSONEachRow insert, with per-case loss or corruption.
func checkProtectedUpdaterTrace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the protected PDS18 updater spool is Linux-only")
	}
	previousStore, previousWriter := spanStore, spanWriter
	previousHost, previousService, previousVersion := obs.HostID, obs.Service, obs.Version
	defer func() {
		spanStore, spanWriter = previousStore, previousWriter
		obs.HostID, obs.Service, obs.Version = previousHost, previousService, previousVersion
	}()
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	spool := filepath.Join(dir, "spans")
	batch := obs.BatchFiles(spool)
	obs.HostID, obs.Service, obs.Version = "fixture-updater", "fleet-update", "1.0.0"
	obs.SetSink(batch.Add)
	finish := obs.Root("update.pds18")
	_, child := obs.Start(t.Context(), "update.self_digest", obs.KindInternal)
	child.Set(updaterState, "current")
	child.Set(updaterSHA, digest)
	child.Set(updaterSource, "from-caller")
	child.End(nil)
	_, step := obs.Start(t.Context(), "update.publisher", obs.KindInternal)
	step.Set("fleet.fixture", "kept")
	step.End(nil)
	finish(nil)
	obs.SetSink(nil)
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	obs.HostID, obs.Service = "fixture-coordinator", "coordinator"
	entries, err := os.ReadDir(spool)
	if err != nil || len(entries) != 1 {
		t.Fatalf("batch files: %v %v", entries, err)
	}
	name := entries[0].Name()
	readFixture := func(name string) ([]byte, bool) { return readUpdaterBatch(dir, "spans", name, uint32(os.Geteuid())) }
	data, _ := readFixture(name)
	if decoded, _ := decodeUpdaterBatch(data); data == nil || decoded == nil {
		t.Fatal("the real updater batch format, including its separate loss trace, was refused")
	}
	if got, _ := readUpdaterBatch(dir, "spans", name, uint32(os.Geteuid())+1); got != nil {
		t.Fatal("file from the wrong owner qualified")
	}
	if got, _ := readUpdaterBatch(dir, "spans", name, 0); os.Geteuid() != 0 && got != nil {
		t.Fatal("non-root file qualified as a root source")
	}

	var original []json.RawMessage
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		original = append(original, json.RawMessage(line))
	}
	footer := original[len(original)-1]
	var loss obs.Span
	if err := json.Unmarshal(footer, &loss); err != nil || loss.TraceID == child.TraceID {
		t.Fatalf("expected the independent loss trace: %v, %v", loss.TraceID, err)
	}
	lost := bytes.Replace(footer, []byte(`"fleet.span_dropped":"0"`), []byte(`"fleet.span_dropped":"1"`), 1)
	withLoss := bytes.Replace(data, footer, lost, 1)
	droppedBatch, _ := decodeUpdaterBatch(withLoss)
	withoutLoss, _ := decodeUpdaterBatch(bytes.TrimSuffix(data, append(slices.Clone(footer), '\n')))
	if bytes.Equal(data, withLoss) || droppedBatch != nil || withoutLoss != nil {
		t.Fatal("lost spans or a missing final loss reading qualified")
	}

	var reply atomic.Value
	reply.Store([]spanRow(nil))
	var lossReply atomic.Value
	lossReply.Store([]spanRow(nil))
	var unavailable atomic.Bool
	var lossUnavailable atomic.Bool
	ready := make(chan struct{}, 1)
	inserted := make(chan []obs.Span, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("query"), "INSERT INTO span ") {
			var spans []obs.Span
			decoder := json.NewDecoder(r.Body)
			for decoder.More() {
				var span obs.Span
				if err := decoder.Decode(&span); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				spans = append(spans, span)
			}
			inserted <- spans
			return
		}
		sql, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(string(sql), "SELECT ") {
			if unavailable.Load() {
				w.WriteHeader(503)
				return
			}
			rows := reply.Load().([]spanRow)
			switch r.URL.Query().Get("param_t") {
			case child.TraceID:
			case loss.TraceID:
				if lossUnavailable.Load() {
					w.WriteHeader(503)
					return
				}
				rows = lossReply.Load().([]spanRow)
			default:
				t.Error("the trace read selected the wrong trace")
			}
			enc := json.NewEncoder(w)
			for _, row := range rows {
				_ = enc.Encode(row)
			}
			return
		}
		select {
		case ready <- struct{}{}: // schema request: the real writer has opened its local queue
		default:
		}
	}))
	defer server.Close()
	spanStore = &obs.ClickHouse{URL: server.URL}
	spanWriter = &obs.Writer{CH: spanStore, Path: filepath.Join(dir, "span-writer.db"), Every: time.Millisecond}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer func() { stop(); spanWriter.Wait(time.Second) }()
	spanWriter.Run(ctx)
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("the writer did not open")
	}
	receive := func() []obs.Span {
		t.Helper()
		select {
		case spans := <-inserted:
			return spans
		case <-ctx.Done():
			t.Fatal("the writer never sent the received rows")
			return nil
		}
	}

	path := filepath.Join(spool, name)
	if err := storeUpdateSpanFile(path, name, readFixture); err != nil {
		t.Fatal(err)
	}
	var rows, lossRows []spanRow
	for _, span := range receive() {
		row := spanRow{Visible: 1, TraceID: span.TraceID, SpanID: span.SpanID, Parent: span.ParentSpanID,
			Service: span.Service, HostID: span.HostID, Version: span.Version, Name: span.Name, Kind: span.Kind,
			Start: span.Start, DurationNs: span.DurationNs, Outcome: span.Outcome, ErrorClass: span.ErrorClass, Attrs: span.Attrs}
		if span.TraceID == loss.TraceID {
			lossRows = append(lossRows, row)
			continue
		}
		rows = append(rows, row)
	}
	req := &contract.TelemetryTraceRequest{TraceId: &child.TraceID}
	q := &Request{r: httptest.NewRequest("POST", "/", nil), person: &Person{Owner: true}}
	check := func(want string, person *Request, readBatch updaterBatchReader) int {
		t.Helper()
		out, err := telemetryTraceFrom(person, req, readBatch)
		if err != nil {
			t.Fatal(err)
		}
		found := ""
		for _, span := range out.Spans {
			if span.SpanId == child.SpanID {
				found = span.Attrs[updaterSHA]
			}
			if source := span.Attrs[updaterSource]; source != "" && (source != "pds18-root-spool" || want == "" || span.SpanId != child.SpanID) {
				t.Fatalf("unexpected source on %s: %q", span.Name, source)
			}
			if span.Name == step.Name && span.Attrs["fleet.fixture"] != "kept" {
				t.Fatal("ordinary span attribute was stripped")
			}
		}
		if found != want {
			t.Fatalf("digest = %q, want %q", found, want)
		}
		return len(out.Spans)
	}
	if len(rows) != 3 || len(lossRows) != 1 {
		t.Fatalf("writer returned %d updater and %d loss rows, want 3 and 1", len(rows), len(lossRows))
	}
	reply.Store(rows)
	lossReply.Store(lossRows)
	check(digest, q, readFixture)
	changedLoss := lossRows[0]
	changedLoss.Attrs = maps.Clone(changedLoss.Attrs)
	changedLoss.Attrs["fleet.span_dropped"] = "1"
	for _, badLoss := range [][]spanRow{nil, {lossRows[0], lossRows[0]}, {changedLoss}} {
		lossReply.Store(badLoss)
		if check("", q, readFixture) != len(rows) {
			t.Fatal("an invalid persisted loss reading hid ordinary updater spans")
		}
	}
	lossReply.Store(lossRows)
	lossUnavailable.Store(true)
	if check("", q, readFixture) != len(rows) {
		t.Fatal("an unavailable loss trace hid ordinary updater spans")
	}
	lossUnavailable.Store(false)
	lossTrace, err := telemetryTraceFrom(q, &contract.TelemetryTraceRequest{TraceId: &loss.TraceID}, readFixture)
	if err != nil || len(lossTrace.Spans) != 1 || lossTrace.Spans[0].Attrs["fleet.span_dropped"] != "0" ||
		lossTrace.Spans[0].Attrs[updaterSource] != "" {
		t.Fatalf("ordinary loss reading: %+v, %v", lossTrace, err)
	}
	check("", q, func(string) ([]byte, bool) { return nil, false })
	if err := os.WriteFile(path, bytes.Replace(data, []byte(digest), []byte(strings.Repeat("a", 64)), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	check("", q, readFixture)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	check(digest, q, readFixture)
	scoped := *q
	scoped.hubSpanProjects = []string{"fixture"}
	check("", &scoped, readFixture)
	scoped.hubSpanProjects, scoped.person = nil, &Person{Grants: []personGrant{{"project", "fixture"}}}
	check("", &scoped, readFixture)
	for _, change := range []func([]spanRow) []spanRow{
		func(rows []spanRow) []spanRow { return rows[:2] },
		func(rows []spanRow) []spanRow { rows[2] = rows[1]; return rows },
		func(rows []spanRow) []spanRow { rows[0].DurationNs++; return rows },
		func(rows []spanRow) []spanRow {
			start, _ := time.Parse(obs.TimeFormat, rows[0].Start)
			rows[0].Start = start.Add(time.Microsecond).Format(obs.TimeFormat)
			return rows
		},
		func(rows []spanRow) []spanRow { rows[1].Visible = 0; return rows },
	} {
		reply.Store(change(slices.Clone(rows)))
		check("", q, readFixture)
	}
	unavailable.Store(true)
	if out, err := telemetryTraceFrom(q, req, readFixture); err == nil || len(out.Spans) != 0 {
		t.Fatalf("unavailable store gave evidence: %+v, %v", out, err)
	}

	host := &Request{host: &authHost{HostID: "fixture-updater"}}
	in := &contract.SpanBatchRequest{BatchId: "fixture", Spans: original}
	out, err := hostSpans(host, in)
	if reply, ok := out.(contract.SpanBatchReply); err != nil || !ok || reply.Accepted != int64(len(original)) {
		t.Fatalf("ordinary upload: %+v, %v", out, err)
	}
	for _, span := range receive() {
		if span.Attrs[updaterSHA] != "" || span.Attrs[updaterSource] != "" || span.Attrs[updaterState] != "" {
			t.Fatal("an ordinary upload kept caller-supplied evidence")
		}
	}
}
