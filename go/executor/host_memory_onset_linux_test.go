//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"fleet/obs"
)

// A normal heartbeat retains growth before the first reclaim interval and keeps
// the later paging attributed to the displaced group. Synthetic names and paths
// must stay private and hierarchically charged descendants must count only once.
func TestHostMemoryOnsetHeartbeat(t *testing.T) {
	base := t.TempDir()
	source := memoryOnsetSource{filepath.Join(base, "proc"), filepath.Join(base, "cgroup"), "invented-boot-id"}
	write := func(path, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGroup := func(dir string, charge, out int) {
		path := filepath.Join(source.cgroups, dir)
		write(filepath.Join(path, "memory.current"), fmt.Sprint(charge))
		write(filepath.Join(path, "memory.swap.current"), "0")
		write(filepath.Join(path, "memory.stat"), fmt.Sprintf(
			"anon %d\nfile 0\npswpin 0\npswpout %d\npgscan 0\npgsteal 0\nworkingset_refault_anon 0\nworkingset_refault_file 0\n", charge, out))
		write(filepath.Join(path, "memory.events.local"), "high 0\nmax 0\noom 0\noom_kill 0\n")
	}
	write(filepath.Join(source.cgroups, "cgroup.controllers"), "cpu memory io")
	fixtureGroup("system.slice", 900, 1)
	fixtureGroup("system.slice/postgresql@invented-instance.service/child", 20, 0)
	fixtureGroup("user.slice/user@invented.service", 300, 5)
	const postgres = "system.slice/postgresql@invented-instance.service"
	const executor = "user.slice/user@invented.service/app.slice/fleet-executor.service"

	var onset hostMemoryOnset
	var before memoryEndpoint
	start := time.Now().Add(-75 * time.Second)
	for i := 0; i <= 15; i++ {
		charge, pages := 100, 0
		if i >= 13 {
			charge = 150
		}
		if i >= 14 {
			pages = 7
		}
		fixtureGroup(postgres, charge, 0)
		fixtureGroup(executor, 100-pages, pages)
		var vmstat strings.Builder
		fmt.Fprintf(&vmstat, "pswpin 0\npswpout %d\n", pages)
		for _, key := range hostReclaim {
			fmt.Fprintf(&vmstat, "%s %d\n", key, pages)
		}
		write(filepath.Join(source.proc, "vmstat"), vmstat.String())
		write(filepath.Join(source.proc, "pressure/memory"), fmt.Sprintf("some total=%d\nfull total=0\n", pages))
		after := source.read()
		after.end = start.Add(time.Duration(i) * memoryCadence)
		after.start = after.end.Add(-time.Millisecond)
		if len(after.groups) != 2 || after.cgroupGap != "" {
			t.Fatalf("expected two readable non-overlapping workloads, got %d (%s)", len(after.groups), after.cgroupGap)
		}
		onset.add(memoryInterval{before, after})
		before = after
		if i == 0 || i == 12 {
			var quiet obs.Span
			onset.record(context.Background(), &quiet, after.end)
			wantStatus, wantGap := "", "no previous sample"
			if i == 12 {
				wantStatus, wantGap = "quiet", ""
			}
			if quiet.Attrs["fleet.memory_onset"] != wantStatus || quiet.Attrs["missing.memory_onset"] != wantGap {
				t.Fatalf("heartbeat before onset: %v", quiet.Attrs)
			}
		}
	}
	var heartbeatSpan *obs.Span
	var samples []*obs.Span
	obs.SetSink(func(s *obs.Span) {
		switch s.Name {
		case "host.heartbeat":
			heartbeatSpan = s
		case "host.memory.sample":
			samples = append(samples, s)
		}
	})
	defer obs.SetSink(nil)
	heartbeat(base, map[int]float64{}, &hostMemoryActivity{}, &onset, &hostCPUSampler{})
	if heartbeatSpan == nil || heartbeatSpan.Attrs["fleet.memory_onset"] != "retained" ||
		heartbeatSpan.Attrs["fleet.memory_onset_samples"] != "14" ||
		heartbeatSpan.Attrs["missing.memory_onset"] != "" || len(samples) != 14 {
		t.Fatalf("heartbeat %+v, got %d samples", heartbeatSpan, len(samples))
	}

	cgroupKey := regexp.MustCompile(`^fleet\.memory\.cgroup\.[0-9a-f]{32}\.charge$`)
	for _, s := range samples {
		if !obs.Valid(s) || s.ParentSpanID != heartbeatSpan.SpanID || s.TraceID != heartbeatSpan.TraceID ||
			s.Attrs["fleet.memory.read_us"] != "1000" || s.Attrs["fleet.memory.interval_us"] != "5000000" ||
			len(s.Attrs["fleet.memory.boot"]) != 32 {
			t.Fatalf("unexpected aligned sample: %+v", s)
		}
		for k, v := range s.Attrs {
			if strings.Contains(k+" "+v, "invented") || strings.Contains(k+" "+v, base) {
				t.Fatal("identity leaked in a sample")
			}
		}
	}
	growth, reclaim := samples[len(samples)-3], samples[len(samples)-2]
	var sourceFound, victimFound bool
	for k, v := range growth.Attrs {
		if !cgroupKey.MatchString(k) {
			continue
		}
		sourceFound = sourceFound || v == `["postgresql",150,150,0,0,50,50,0,0]`
		if v == `["fleet-executor",100,100,0,0,0,0,0,0]` {
			activity := strings.TrimSuffix(k, ".charge") + ".activity"
			victimFound = reclaim.Attrs[activity] == `[0,7,0,0,0,0,0,0,0,0]`
		}
	}
	if !sourceFound || !victimFound || growth.Attrs["fleet.memory.pgscan_direct"] != "0" ||
		reclaim.Attrs["fleet.memory.pgscan_direct"] != "7" || reclaim.Attrs["fleet.memory.psi_some_us"] != "7" {
		t.Fatalf("growth = %v, reclaim = %v", growth.Attrs, reclaim.Attrs)
	}
	onset.record(context.Background(), &obs.Span{}, time.Now())
	if len(samples) != 14 {
		t.Fatal("heartbeat emitted the retained interval twice")
	}
}

// A reset, partial observation or replacement cannot produce a fake delta.
func TestHostMemoryOnsetUnknown(t *testing.T) {
	start := time.Now().Add(-memoryCadence)
	before := memoryEndpoint{start: start.Add(-time.Millisecond), end: start, host: memoryValues{"pswpout": 20},
		groups: map[string]cgroupMemory{"old": {class: "other", values: memoryValues{"current": 70, "pswpout": 20}}}}
	after := memoryEndpoint{start: start.Add(memoryCadence - time.Millisecond), end: start.Add(memoryCadence),
		host: memoryValues{"pswpout": 10}, groups: map[string]cgroupMemory{"new": {class: "other", values: memoryValues{"current": 50, "pswpout": 10}}}}
	var sample *obs.Span
	obs.SetSink(func(s *obs.Span) { sample = s })
	defer obs.SetSink(nil)
	frame := memoryInterval{before, after}
	frame.record(context.Background())
	if sample.Attrs["missing.memory.pswpout"] != "counter reset" ||
		sample.Attrs["missing.memory.psi_some_us"] != "unavailable or invalid counter" ||
		sample.Attrs["missing.memory.cgroup.old"] != "not visible at current endpoint" ||
		sample.Attrs["missing.memory.cgroups"] != "visible cgroup membership changed" ||
		sample.Attrs["fleet.memory.cgroup.new.charge"] != `["other",50,null,null,null,null,null,null,null]` ||
		sample.Attrs["fleet.memory.cgroup.new.activity"] != `[null,null,null,null,null,null,null,null,null,null]` {
		t.Fatalf("unexpected partial sample: %v", sample.Attrs)
	}
	frame.after.end = start.Add(2 * memoryCadence)
	frame.after.start = frame.after.end.Add(-time.Millisecond)
	frame.after.host["pswpout"] = 30
	frame.record(context.Background())
	if sample.Attrs["fleet.memory.pswpout"] != "" || sample.Attrs["missing.memory.pswpout"] != "sample interval is stale" {
		t.Fatalf("unexpected stale sample: %v", sample.Attrs)
	}
	frame.after.start = frame.after.end.Add(-memoryCadence)
	frame.record(context.Background())
	if sample.Attrs["fleet.memory.cgroup.new.charge"] != `["other",null,null,null,null,null,null,null,null]` {
		t.Fatalf("overlong sample exposed stale gauges: %v", sample.Attrs)
	}
	var onset hostMemoryOnset
	onset.add(frame)
	var hb obs.Span
	onset.record(context.Background(), &hb, frame.after.end.Add(2*memoryCadence))
	if hb.Attrs["missing.memory_onset"] != "no fresh synchronized sample" {
		t.Fatalf("stale heartbeat status: %v", hb.Attrs)
	}
}
