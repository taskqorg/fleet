package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: retained heartbeat evidence connects the history read, existing Problem findings
// and execution overlap. Risk: gaps and unavailable samples create a false positive.
func TestHostHealthPressureEvidence(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	start := now.Add(-5 * time.Minute)
	const host = "test-host-health"
	var samples []obs.Span
	var samplesMu sync.Mutex
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		samplesMu.Lock()
		defer samplesMu.Unlock()
		if query := r.URL.Query().Get("query"); strings.Contains(query, "INSERT INTO span") {
			for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
				var s obs.Span
				if err := json.Unmarshal([]byte(line), &s); err != nil {
					t.Error(err)
					return
				}
				samples = append(samples, s)
			}
			return
		}
		args := r.URL.Query()
		if query := string(body); !strings.Contains(query, executorHeartbeat) || !strings.Contains(query, "LIMIT 1 BY host_id, start") {
			t.Errorf("unscoped health query: %s", query)
		}
		from, _ := strconv.ParseInt(args.Get("param_from"), 10, 64)
		to, _ := strconv.ParseInt(args.Get("param_to"), 10, 64)
		for _, sample := range samples {
			at, _ := time.Parse(obs.TimeFormat, sample.Start)
			if at.UnixMilli() < from || at.UnixMilli() > to || (args.Get("param_host") != "" && args.Get("param_host") != sample.HostID) {
				continue
			}
			row := hostHealthSample{HostHealthPoint: contract.HostHealthPoint{At: sample.Start}, HostID: sample.HostID, TraceID: sample.TraceID}
			if pressure, err := strconv.ParseFloat(sample.Attrs["fleet.psi.memory_some_avg10"], 64); err == nil {
				row.MemorySomeAvg10 = &pressure
			}
			if err := json.NewEncoder(w).Encode(row); err != nil {
				t.Error(err)
			}
		}
	}))
	oldStore := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() { spanStore = oldStore; ch.Close() })

	var batch contract.SpanBatchRequest
	batch.BatchId = "test-host-health-heartbeats"
	for i := 0; i < 5; i++ {
		at := start.Add(time.Duration(i) * time.Minute)
		var span obs.Span
		_, s := obs.StartAt(context.Background(), "host.heartbeat", obs.KindCheck, at)
		span = *s
		span.HostID, span.Service, span.Start = host, "executor", at.Format(obs.TimeFormat)
		span.Set("fleet.psi.memory_some_avg10", "12")
		batch.Spans = append(batch.Spans, jsonBytes(span))
	}
	q := &Request{host: &authHost{HostID: host, TelemetryOnly: true}, person: &Person{Owner: true}}
	if got, err := hostSpans(q, &batch); err != nil || got.(contract.SpanBatchReply).Accepted != 5 {
		t.Fatalf("synthetic heartbeat ingest = %+v, %v", got, err)
	}

	from, to := start.Add(90*time.Second), start.Add(150*time.Second)
	got, err := hostHealth(q, &contract.HostHealthRequest{HostId: host, FromMs: from.UnixMilli(), ToMs: to.UnixMilli()})
	want := contract.HostPressureWindow{Signal: contract.HostPressureSignalMemory, FromMs: from.UnixMilli(), ToMs: to.UnixMilli()}
	if err != nil || len(got.Points) != 1 || got.Points[0].SwapUsed != nil ||
		!slices.Equal(got.Pressure, []contract.HostPressureWindow{want}) {
		t.Fatalf("health read = %+v, %v", got, err)
	}
	output, _ := json.Marshal(got)
	t.Logf("synthetic host_health reply %s", output)

	findings, recovered, err := readHostHealthFindings(context.Background(), now)
	if err != nil || len(findings) != 1 || recovered[findings[0].Cause] || findings[0].Cause != fmt.Sprintf("problem:host:%s:health-memory", host) {
		t.Fatalf("host findings = %+v, %v", findings, err)
	}
	work := workHostPressure(context.Background(), host, &from, &to, true)
	if !slices.Equal(work.Pressure, got.Pressure) ||
		work.Unavailable != nil {
		t.Fatalf("execution overlap = %+v", work)
	}
	for _, missing := range []string{"absent", "zero", "gap"} {
		t.Run(missing, func(t *testing.T) {
			samplesMu.Lock()
			saved := samples
			t.Cleanup(func() {
				samplesMu.Lock()
				samples = saved
				samplesMu.Unlock()
			})
			samples = slices.Clone(samples)
			switch missing {
			case "absent":
				samples[4].Attrs = nil
			case "zero":
				samples[4].Attrs = map[string]string{"fleet.psi.memory_some_avg10": "0"}
			case "gap":
				samples = slices.Delete(samples, 2, 3)
			}
			samplesMu.Unlock()
			findings, recovered, err := readHostHealthFindings(context.Background(), now)
			cause := hostHealthCause(host, contract.HostPressureSignalMemory)
			if err != nil || len(findings) != 0 || recovered[cause] != (missing == "zero") {
				t.Fatalf("findings = %+v, recovery = %v, err = %v", findings, recovered, err)
			}
			if got := workHostPressure(context.Background(), host, &from, &to, true); len(got.Pressure) != 0 {
				t.Fatalf("incomplete streak overlapped = %+v", got)
			}
		})
	}
}

// A ClickHouse failure settles a valid host batch and contributes to the same outage and loss count as local flushes.
func TestHostSpansDropsOnClickHouseFailure(t *testing.T) {
	const host = "test-host-span-loss"
	up := make(chan struct{})
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("insert_deduplication_token") != host+":fixture" {
			t.Error("host batch lost its deduplication token")
		}
		select {
		case <-up:
		default:
			http.Error(w, "fixture memory limit", http.StatusInternalServerError)
		}
	}))
	defer ch.Close()

	oldStore, oldWriter := spanStore, spanWriter
	t.Cleanup(func() { spanStore, spanWriter = oldStore, oldWriter })
	spanStore = &obs.ClickHouse{URL: ch.URL}
	down, recovered := make(chan struct{}, 1), make(chan int64, 1)
	writer := &obs.Writer{CH: spanStore, OnDown: func() { down <- struct{}{} }, OnUp: func(n int64) { recovered <- n }}
	spanWriter = writer
	ctx, cancel := context.WithCancel(context.Background())
	writer.Run(ctx)
	defer func() { cancel(); writer.Wait(time.Second) }()

	_, valid := obs.Start(context.Background(), "host.heartbeat", obs.KindCheck)
	valid.HostID, valid.Service = host, "executor"
	valid.Start = time.Now().UTC().Format(obs.TimeFormat)
	wrongHost := *valid
	wrongHost.HostID = "other-fixture-host"
	batch := contract.SpanBatchRequest{BatchId: "fixture", Spans: []json.RawMessage{jsonBytes(valid), jsonBytes(wrongHost)}}
	q := &Request{host: &authHost{HostID: host}}
	for range 3 {
		got, err := hostSpans(q, &batch)
		if err != nil || got != (contract.SpanBatchReply{Accepted: 1, Skipped: 1}) {
			t.Fatalf("host ingest = %+v, %v", got, err)
		}
	}
	select {
	case <-down:
	case <-time.After(time.Second):
		t.Fatal("host insert failures did not open the telemetry Problem")
	}
	if loss := writer.Loss(); loss.InsertDropped != 3 || loss.LastInsertBatchSize != 1 || loss.LastInsertErrorClass != "http_5xx" {
		t.Fatalf("host insert losses = %+v", loss)
	}
	close(up)
	if got, err := hostSpans(q, &batch); err != nil || got != (contract.SpanBatchReply{Accepted: 1, Skipped: 1}) {
		t.Fatalf("recovered host ingest = %+v, %v", got, err)
	}
	select {
	case lost := <-recovered:
		if lost != 3 || writer.Dropped() != 3 {
			t.Fatalf("recovery counted %d, writer total %d", lost, writer.Dropped())
		}
	case <-time.After(time.Second):
		t.Fatal("successful host insert did not close the telemetry Problem")
	}
}
