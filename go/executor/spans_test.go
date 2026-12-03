package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fleet/contract"

	"fleet/obs"
)

func TestPsTime(t *testing.T) {
	for in, want := range map[string]float64{"0:01.50": 1.5, "12:03.00": 723, "01:02:03": 3723, "2-00:00:01": 172801} {
		if got := psTime(in); got != want {
			t.Fatal(in, got)
		}
	}
}

// A heartbeat writes host readings; they leave through the outbox as one batch, and the file is removed once queued.
func TestHeartbeatShips(t *testing.T) {
	root := t.TempDir()
	spanDir = filepath.Join(root, "spans")
	os.MkdirAll(spanDir, 0o700)
	obs.SetSink(appendSpan)
	defer obs.SetSink(nil)
	prev := map[int]float64{}
	var memoryActivity hostMemoryActivity
	heartbeat(root, prev, &memoryActivity, &hostCPUSampler{})
	b, _ := os.ReadFile(filepath.Join(spanDir, "current.jsonl"))
	var hb obs.Span
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var s obs.Span
		json.Unmarshal([]byte(l), &s)
		if s.Name == "host.heartbeat" {
			hb = s
		}
	}
	if hb.MemFree == nil || hb.DiskFree == nil || hb.Load1 == nil || hb.Attrs["fleet.cpus"] == "" || hb.Kind != "check" {
		t.Fatalf("heartbeat %s", b)
	}
	got := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			BatchId string
			Spans   []json.RawMessage
		}
		json.NewDecoder(r.Body).Decode(&req)
		got += len(req.Spans)
		w.Write([]byte(`{"accepted":1,"skipped":0}`))
	}))
	defer srv.Close()
	db := journal(t)
	queueSpans(db)
	if left, _ := filepath.Glob(filepath.Join(spanDir, "*")); len(left) != 0 || count(db, "outbox") != 1 {
		t.Fatal("the batch is queued and its file removed", left)
	}
	if err := flush(db, srv.URL, "t", "host"); err != nil || got == 0 || count(db, "outbox") != 0 {
		t.Fatal(err, got)
	}
}

// Requirement: a heartbeat reports up to five consumers by interval CPU, with complete names and metadata.
// Risk: lifetime CPU time, a reused PID, or the attribute size boundary corrupts the ranking in history.
func TestHostCPUTelemetry(t *testing.T) {
	start := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	var sampler hostCPUSampler
	var before, after []hostProcessSample
	for i := 1; i <= 7; i++ {
		p := hostProcessSample{HostCPUConsumer: contract.HostCPUConsumer{Pid: int64(i), User: "worker", Command: "compiler",
			MemBytes: float64(i * 1000), AgeSeconds: 600}, cpuSeconds: 500}
		before = append(before, p)
		p.AgeSeconds += 60
		p.cpuSeconds += float64(i * 12)
		if i == 7 {
			p.AgeSeconds = 12
		}
		if i == 6 {
			p.Command = strings.Repeat("界", 100)
			before[i-1].Command = p.Command
		}
		after = append(after, p)
	}
	var initial, latest contract.HostLoad
	sampler.rank(&initial, before, start)
	sampler.rank(&latest, after, start.Add(time.Minute))
	if len(initial.TopCpu) != 0 || len(latest.TopCpu) != 5 || latest.TopCpu[0].Pid != 6 ||
		latest.TopCpu[0].CpuPct != 120 || latest.TopCpu[4].Pid != 2 || latest.Top[0].Pid != 7 {
		t.Fatalf("initial CPU=%+v, latest CPU=%+v RAM=%+v", initial.TopCpu, latest.TopCpu, latest.Top)
	}
	var hb obs.Span
	recordHostCPU(&hb, latest.TopCpu, []int64{6})
	var data strings.Builder
	for i := 0; ; i++ {
		part, ok := hb.Attrs["fleet.top_cpu."+strconv.Itoa(i)]
		if !ok {
			break
		}
		if !utf8.ValidString(part) || len(part) > obs.AttrMaxBytes {
			t.Fatalf("invalid span attribute %d", i)
		}
		data.WriteString(part)
	}
	var top []contract.HostCPUConsumer
	if err := json.Unmarshal([]byte(data.String()), &top); err != nil || !slices.Equal(top, latest.TopCpu) ||
		hb.Attrs["fleet.top_cpu_workers"] != "[6]" {
		t.Fatalf("heartbeat CPU=%+v workers=%q err=%v", top, hb.Attrs["fleet.top_cpu_workers"], err)
	}
}
