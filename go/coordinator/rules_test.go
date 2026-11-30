package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: absence-pass measures time without a completed pass and links the last trace.
// Risk: slow but continuous single-flight work opens periodic false absence findings.
func TestPassAbsenceUsesLastCompletion(t *testing.T) {
	const trace = "12345678901234567890123456789012"
	const successor = "22345678901234567890123456789012"
	var age atomic.Int32
	age.Store(261)
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		query, params := string(body), r.URL.Query()
		switch {
		case strings.Contains(query, "name LIKE 'pass.%'"):
			fmt.Fprintf(w, "{\"Name\":\"pass.placement-fixture\",\"Age\":%d,\"Duration\":104,\"TraceID\":%q}\n", age.Load(), trace)
		case strings.Contains(query, "name = {name:String}"):
			if strings.Contains(query, "project_id IN") {
				return // the system root is invisible to a project-only reader
			}
			if params.Get("param_name") == "pass.dispatch" && params.Get("param_from") == "2026-11-30 18:00:00.000001" &&
				strings.Contains(query, "start >= {from:") && strings.Contains(query, "start < {until:") {
				switch {
				case strings.Contains(query, "parent_span_id = ''") && strings.Contains(query, "ORDER BY start ASC, trace_id ASC LIMIT 1"):
					fmt.Fprintf(w, "{\"TraceID\":%q}\n", successor)
				case strings.Contains(query, "ORDER BY duration_ns DESC, start DESC, trace_id LIMIT 1"):
					fmt.Fprintf(w, "{\"TraceID\":%q}\n", trace)
				}
			}
		case params.Get("param_t") == successor || params.Get("param_t") == trace:
			fmt.Fprintf(w, "{\"TraceID\":%q,\"SpanID\":\"0123456789abcdef\",\"Service\":\"coordinator\",\"Name\":\"pass.dispatch\",\"Kind\":\"pass\",\"Start\":\"2026-11-30 18:00:04.000001\",\"Outcome\":\"ok\",\"DurationMs\":200,\"Visible\":1}\n", params.Get("param_t"))
		}
	}))
	t.Cleanup(ch.Close)
	oldStore := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() { spanStore = oldStore })
	passIntervals.Store("placement-fixture", time.Minute)
	t.Cleanup(func() { passIntervals.Delete("placement-fixture") })

	was := processStarted
	processStarted = nowMs() - time.Hour.Milliseconds()
	t.Cleanup(func() { processStarted = was })
	findings, err := spanRules(context.Background())
	if err != nil || len(findings) != 0 {
		t.Fatalf("157 seconds since completion: findings=%+v err=%v", findings, err)
	}
	age.Store(290)
	findings, err = spanRules(context.Background())
	if err != nil || len(findings) != 1 || findings[0].Value != 186 || len(findings[0].Exemplars) != 1 || findings[0].Exemplars[0] != trace {
		t.Fatalf("186 seconds since completion: findings=%+v err=%v", findings, err)
	}
	// A coordinator that started 30 s ago (a release) has had no time to run the pass: no finding.
	processStarted = nowMs() - 30_000
	if findings, err = spanRules(context.Background()); err != nil || len(findings) != 0 {
		t.Fatalf("30 s after a restart: findings=%+v err=%v", findings, err)
	}

	t.Run("successor lookup", func(t *testing.T) {
		pass := &contract.TelemetryPassLookup{Name: "pass.dispatch", From: "2026-11-30T18:00:00.000001Z", Until: "2026-11-30T18:01:00Z"}
		req := &contract.TelemetryTraceRequest{Pass: pass}
		owner := &Request{person: &Person{Owner: true}}
		if got, err := telemetryTrace(owner, req); err != nil || deref(got.TraceId) != trace {
			t.Fatalf("default lookup = %+v, %v", got, err)
		}
		pass.Order = ptr("earliest")
		got, err := telemetryTrace(owner, req)
		if err != nil || deref(got.TraceId) != successor || len(got.Spans) != 1 {
			t.Fatalf("successor lookup = %+v, %v", got, err)
		}
		s := got.Spans[0]
		if s.Name != "pass.dispatch" || s.ParentSpanId != nil || s.Start != "2026-11-30T18:00:04.000001Z" || s.DurationMs != 200 || s.Outcome != "ok" {
			t.Fatalf("successor root = %+v", s)
		}
		for _, person := range []*Person{owner.person, {}} {
			pass.Name = "pass.empty"
			if person != owner.person {
				pass.Name = "pass.dispatch"
			}
			if got, err := telemetryTrace(&Request{person: person}, req); err != nil || got.TraceId != nil || got.Spans == nil || len(got.Spans) != 0 || got.Hidden != 0 {
				t.Fatalf("no visible match = %+v, %v", got, err)
			}
		}
		spanStore = nil
		if got, err := telemetryTrace(owner, req); got.TraceId != nil || err == nil || !strings.Contains(err.Error(), "Span store unavailable") {
			t.Fatalf("unavailable store = %+v, %v", got, err)
		}
	})
}

// Requirement: one finding per saturated host gives threshold counts, latest swap and the top three memory consumers
// (docs/designs/fleet-host-cleanup.md#6-host-saturation).
// Risk: a mixed window hides the trigger or the reader treats the memory ranking as CPU evidence.
func TestHostSaturationNamesSwapAndTopConsumers(t *testing.T) {
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, _ := io.ReadAll(r.Body)
		if strings.Contains(string(query), "AS Hot") {
			fmt.Fprintf(w, "{\"HostID\":\"owner-mac\",\"Beats\":5,\"Hot\":5,\"LoadHot\":4,\"MemHot\":0,\"SwapHot\":2,\"MaxLoad\":9,\"Exemplar\":\"t1\",\"SwapUsed\":%d,\"SwapTotal\":%d,\"Top\":%q}\n",
				37<<30, 38<<30, "com.apple.Virtualization.VirtualMachine:20480,postgres:2048*,node:1024,go:512")
		}
	}))
	t.Cleanup(ch.Close)
	oldStore := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() { spanStore = oldStore })
	findings, err := spanRules(context.Background())
	if err != nil || len(findings) != 1 || findings[0].Rule != "host-saturation" || findings[0].Text == nil {
		t.Fatalf("findings=%+v err=%v", findings, err)
	}
	want := "Host owner-mac is saturated. In the last 5 heartbeats, one-minute load exceeded the CPU count in 4, free memory fell below 5% in 0, and swap use exceeded 80% in 2. Latest swap use 37/38 GB. Latest top memory consumers were com.apple.Virtualization.VirtualMachine 20 GB, postgres 2 GB (fleet), node 1 GB."
	if *findings[0].Text != want {
		t.Fatalf("text = %q, want %q", *findings[0].Text, want)
	}
}
