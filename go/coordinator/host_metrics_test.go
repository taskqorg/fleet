package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Requirement: host history reads raw samples for the requested host and window, preserving missing fields.
// Risk: the read crosses the system scope or fabricates paging readings on old or non-Linux samples.
func TestHostMetricsSeries(t *testing.T) {
	var queryTo atomic.Int64
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(query), executorHeartbeat) || !strings.Contains(string(query), "host_id = {host:String}") ||
			!strings.Contains(string(query), hostOnsetColumns) || !strings.Contains(string(query), "ORDER BY start") ||
			r.URL.Query().Get("param_host") != "sample-host" {
			t.Errorf("unexpected ClickHouse request: %q %v", query, r.URL.Query())
		}
		to, err := strconv.ParseInt(r.URL.Query().Get("param_to"), 10, 64)
		if err != nil || !strings.Contains(string(query), "start <= fromUnixTimestamp64Milli({to:Int64})") {
			t.Errorf("history has no fixed end: %q %v", query, r.URL.Query())
		}
		queryTo.Store(to)
		switch r.URL.Query().Get("param_hours") {
		case "1":
			fmt.Fprintln(w, `{"at":"2026-12-03 08:01:02.123456","load1":1.5,"cpus":4,"memFree":20,"memTotal":40,"swapUsed":0,"swapTotal":10,"swapInPages":null,"swapOutPages":0}`)
			fmt.Fprintln(w, `{"at":"2026-12-03 08:02:02.123456","swapInPages":42,"memoryStallSomeUs":0,"memoryOnset":"retained","memoryOnsetMissing":"cgroup charge fields incomplete","memoryOnsetTraceId":"a123456789abcdefa123456789abcdef"}`)
		case "6":
		case "24":
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected hours: %v", r.URL.Query())
		}
	}))
	oldStore := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() { spanStore = oldStore; ch.Close() })

	const name = "host_metrics_series"
	if err := declaredAuth(&Request{person: &Person{}}, name); err == nil {
		t.Fatal("system history allowed for a restricted person")
	}
	q := &Request{person: &Person{Owner: true}, body: json.RawMessage(`{"hostId":"sample-host"}`)}
	call := func() (contract.HostMetricsSeriesReply, error) {
		got, err := longOperations[name](q)
		if err != nil {
			return contract.HostMetricsSeriesReply{}, err
		}
		return got.(contract.HostMetricsSeriesReply), nil
	}
	got, err := call()
	if err != nil || got.Window != "1h" || got.To == 0 || got.To != queryTo.Load() || len(got.Points) != 2 {
		t.Fatalf("default history: %+v, %v", got, err)
	}
	first, second := got.Points[0], got.Points[1]
	if first.At != "2026-12-03T08:01:02.123456Z" || first.SwapInPages != nil ||
		first.SwapOutPages == nil || *first.SwapOutPages != 0 || second.SwapInPages == nil || *second.SwapInPages != 42 || second.Cpus != nil ||
		first.MemoryStallSomeUs != nil || first.MemoryOnset != nil || first.MemoryOnsetTraceId != nil || first.MemoryOnsetMissing != nil ||
		second.MemoryStallSomeUs == nil || *second.MemoryStallSomeUs != 0 || second.MemoryStallFullUs != nil ||
		deref(second.MemoryOnset) != "retained" || deref(second.MemoryOnsetMissing) != "cgroup charge fields incomplete" ||
		deref(second.MemoryOnsetTraceId) != "a123456789abcdefa123456789abcdef" {
		t.Fatalf("history points: %+v", got.Points)
	}
	q.body = json.RawMessage(`{"hostId":"sample-host","window":"6h"}`)
	if got, err := call(); err != nil || got.Window != "6h" || got.Points == nil || len(got.Points) != 0 {
		t.Fatalf("empty history: %+v, %v", got, err)
	}
	q.body = json.RawMessage(`{"hostId":"sample-host","window":"24h"}`)
	if _, err := call(); err == nil || err.(*HTTPError).Code != 503 {
		t.Fatalf("unavailable history: %v", err)
	}
	q.body = json.RawMessage(`{"hostId":"sample-host","window":"7d"}`)
	if _, err := call(); err == nil || err.(*HTTPError).Code != 400 {
		t.Fatalf("unsupported window: %v", err)
	}
}

// The latest CPU ranking can arrive through either the poll or the independently paced heartbeat.
func TestHostLoadCPUConsumerSources(t *testing.T) {
	rank := []contract.HostCPUConsumer{{Pid: 17, User: "fixture", Command: "worker", AgeSeconds: 30, CpuPct: 167, Fleet: true}}
	poll := hostLoadFromContract(&contract.HostLoad{TopCpu: rank}, 1000)
	span := spanHostLoad(&obs.Span{Attrs: consumerAttrs(rank...)}, 1000)
	if poll == nil || span == nil || !slices.Equal(poll.TopCpu, rank) || !slices.Equal(span.TopCpu, rank) {
		t.Fatalf("CPU rankings lost: poll %+v, heartbeat %+v", poll, span)
	}
}

func consumerAttrs(consumers ...contract.HostCPUConsumer) map[string]string {
	data, _ := json.Marshal(consumers)
	return map[string]string{"fleet.top_cpu.0": string(data[:len(data)/2]), "fleet.top_cpu.1": string(data[len(data)/2:])}
}

var pressureTestTime = time.Date(2026, 12, 3, 8, 10, 30, 0, time.UTC)

func makeHostPressureBeats() []hostPressureBeat {
	beats := make([]hostPressureBeat, 5)
	for i := range beats {
		beats[i] = hostPressureBeat{
			HostID: "sample-host", TraceID: fmt.Sprint("trace", i), Top: "vm:20480,postgres:2048*,node:1024,fourth:512", Workers: "null",
			HostMetricsPoint: contract.HostMetricsPoint{At: pressureTestTime.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339),
				SwapInPages: ptr(int64(4100)), SwapOutPages: ptr(int64(2000))},
			CPUAttrs: consumerAttrs(contract.HostCPUConsumer{
				Pid: 123, User: "sys", Command: "postgres", CpuPct: 110, AgeSeconds: float64(600 - 60*i), Fleet: true,
			}),
		}
	}
	return beats
}

// Requirement: five fresh comparable beats establish a sustained non-worker CPU hog or two-way swap flow.
// Risk: a worker, recycled PID, rotated hogs, stale data, or swap occupancy alone fires the wrong problem.
func TestHostActivityFindings(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func([]hostPressureBeat)
		want []string
	}{
		{"both", func([]hostPressureBeat) {}, []string{hostCPUHogRule, hostSwapThrashRule}},
		{"worker", func(b []hostPressureBeat) { b[2].Workers = "[123]" }, []string{hostSwapThrashRule}},
		{"recycled PID", func(b []hostPressureBeat) {
			p := parseHostTopCPU(b[2].CPUAttrs)[0]
			p.AgeSeconds -= 200
			b[2].CPUAttrs = consumerAttrs(p)
		}, []string{hostSwapThrashRule}},
		{"rotated hog", func(b []hostPressureBeat) {
			p := parseHostTopCPU(b[2].CPUAttrs)[0]
			p.Pid++
			b[2].CPUAttrs = consumerAttrs(p)
		}, []string{hostSwapThrashRule}},
		{"CPU spike", func(b []hostPressureBeat) {
			p := parseHostTopCPU(b[2].CPUAttrs)[0]
			p.CpuPct = 79
			b[2].CPUAttrs = consumerAttrs(p)
		}, []string{hostSwapThrashRule}},
		{"no page-in", func(b []hostPressureBeat) { b[2].SwapInPages = ptr(int64(0)) }, []string{hostCPUHogRule}},
		{"unknown page-out", func(b []hostPressureBeat) { b[2].SwapOutPages = nil }, []string{hostCPUHogRule}},
		{"gap", func(b []hostPressureBeat) {
			b[0].At = pressureTestTime.Add(-time.Second).Format(time.RFC3339)
		}, nil},
		{"stale", func(b []hostPressureBeat) {
			for i := range b {
				b[i].At = pressureTestTime.Add(-time.Duration(i+3) * time.Minute).Format(time.RFC3339)
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beats := makeHostPressureBeats()
			tc.edit(beats)
			var rules []string
			for _, f := range hostPressureFindings(beats, pressureTestTime) {
				rules = append(rules, f.Rule)
				if f.HostId == nil || *f.HostId != beats[0].HostID ||
					!slices.Equal(f.Exemplars, []string{beats[0].TraceID}) ||
					!strings.Contains(*f.Text, "postgres 110% (fleet)") || !strings.Contains(*f.Text, "vm 20 GB (external)") {
					t.Errorf("missing finding evidence: %+v text=%q", f, *f.Text)
				}
			}
			if !slices.Equal(rules, tc.want) {
				t.Errorf("rules = %v, want %v", rules, tc.want)
			}
		})
	}
}
