//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
	source := memoryOnsetSource{proc: filepath.Join(base, "proc"), cgroups: filepath.Join(base, "cgroup"), boot: "invented-boot-id"}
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

// Exercise the join from an open launch and worker binding through the
// collector to the retained sample, including gaps that could misattribute it.
func TestHostMemoryOnsetScopeOwnership(t *testing.T) {
	e, base := scriptExecutor(t)
	source := memoryOnsetSource{
		proc: filepath.Join(base, "proc"), cgroups: filepath.Join(base, "cgroup"),
		boot: "invented-boot", root: base, db: e.db,
	}
	const execution = "d28a41eb-9139-44db-9e2c-c61c2910e51c"
	dir := workerDirFor(base, execution)
	unit := workerScope(dir)
	slice := filepath.Join(source.cgroups, "user.slice", "user@invented.service", workerSlice)
	scope := filepath.Join(slice, unit)
	write := func(path, value string) {
		t.Helper()
		noErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
		noErr(t, os.WriteFile(path, []byte(value), 0o600))
	}
	pid := strconv.Itoa(os.Getpid())
	otherPID := strconv.Itoa(os.Getpid() + 1)
	writeBirth := func(pid, birth string) {
		write(filepath.Join(source.proc, pid, "stat"), pid+" (invented) S "+strings.Repeat("0 ", 18)+birth+"\n")
	}
	writeBirth(pid, "100")
	writeBirth(otherPID, "200")
	fixtureGroup := func(path string) {
		write(filepath.Join(path, "memory.current"), "100")
		write(filepath.Join(path, "cgroup.procs"), pid+"\n")
		write(filepath.Join(path, "cgroup.stat"), "nr_descendants 0\nnr_dying_descendants 0\n")
	}
	write(filepath.Join(source.cgroups, "cgroup.controllers"), "memory")
	fixtureGroup(scope)
	// A matching leaf name elsewhere cannot claim the launch.
	fixtureGroup(filepath.Join(source.cgroups, "user.slice", "user@other.service", workerSlice, unit))
	fixtureGroup(filepath.Join(source.cgroups, "system.slice", "fleet-ci-vm.service"))
	noErr(t, os.MkdirAll(dir, 0o700))
	source.writeScopeBinding(dir, scope)
	_, err := e.db.Exec("INSERT INTO commands(id,body) VALUES(?,?)", "cmd", "{}")
	noErr(t, err)
	noErr(t, e.launch(execution, "cmd", "session"))

	info, err := os.Stat(scope)
	noErr(t, err)
	id := memoryGroupID(source.boot, scope, info)
	first := source.read()
	var sample *obs.Span
	obs.SetSink(func(s *obs.Span) { sample = s })
	defer obs.SetSink(nil)
	check := func(before, after memoryEndpoint, want string) {
		t.Helper()
		memoryInterval{before, after}.record(context.Background())
		owners := map[string]string{}
		for k, v := range sample.Attrs {
			if strings.HasSuffix(k, ".execution_id") {
				owners[k] = v
			}
			if strings.Contains(k+" "+v, base) || strings.Contains(k+" "+v, unit) ||
				strings.Contains(k+" "+v, "invented") {
				t.Fatalf("private scope data escaped: %s", k)
			}
		}
		switch {
		case want != "" && len(owners) == 1 && owners["fleet.memory.cgroup."+want+".execution_id"] == execution:
		case want == "" && len(owners) == 0:
		default:
			t.Fatalf("ownership attributes: %v, want execution on group %q", owners, want)
		}
	}

	stable := source.read()
	check(first, stable, id)
	check(memoryEndpoint{}, first, "")
	stale := stable
	stale.start, stale.end = stale.start.Add(2*memoryCadence), stale.end.Add(2*memoryCadence)
	check(first, stale, "")

	write(filepath.Join(scope, "cgroup.procs"), pid+"\n"+otherPID+"\n")
	changed := source.read()
	check(first, changed, "")
	write(filepath.Join(scope, "cgroup.procs"), otherPID+"\n"+pid+"\n")
	check(changed, source.read(), id)
	writeBirth(otherPID, "300") // PID list unchanged, but one member has been replaced.
	check(changed, source.read(), "")
	noErr(t, os.Remove(filepath.Join(source.proc, otherPID, "stat")))
	check(changed, source.read(), "")
	write(filepath.Join(scope, "cgroup.procs"), otherPID+"\n")
	check(changed, source.read(), "")
	fixtureGroup(scope)
	noErr(t, os.Remove(filepath.Join(scope, "memory.current")))
	check(first, source.read(), "")
	fixtureGroup(scope)
	write(filepath.Join(scope, "cgroup.stat"), "nr_descendants 1\nnr_dying_descendants 0\n")
	fixtureGroup(filepath.Join(scope, "child.scope"))
	nested := source.read()
	check(first, nested, "")
	if len(nested.groups) != len(first.groups) {
		t.Fatal("hierarchical cut counted a child scope twice")
	}
	noErr(t, os.RemoveAll(filepath.Join(scope, "child.scope")))
	write(filepath.Join(scope, "cgroup.stat"), "nr_descendants 0\nnr_dying_descendants 1\n")
	check(first, source.read(), "")
	fixtureGroup(scope)

	reboot := source
	reboot.boot = "another-invented-boot"
	check(first, reboot.read(), "")
	check(reboot.read(), reboot.read(), "") // A stale record remains unknown on the new boot.

	// Keep the old directory allocated so the replacement must have a
	// different kernel identity, despite using the same scope name and PID.
	noErr(t, os.Rename(scope, filepath.Join(base, "retired-scope")))
	fixtureGroup(scope)
	replaced := source.read()
	check(first, replaced, "")
	check(replaced, source.read(), "")

	source.writeScopeBinding(dir, scope)
	bound := source.read()
	info, err = os.Stat(scope)
	noErr(t, err)
	replacementID := memoryGroupID(source.boot, scope, info)
	check(replaced, bound, "")
	check(bound, source.read(), replacementID)
	write(filepath.Join(dir, workerMemoryScopeFile), enc(workerMemoryScope{Group: replacementID, PID: os.Getpid(), Birth: "0"}))
	check(bound, source.read(), "")
	source.writeScopeBinding(dir, scope)
	_, err = e.db.Exec("UPDATE commands SET terminal=1 WHERE id='cmd'")
	noErr(t, err)
	check(bound, source.read(), "")
	check(first, stable, id)
}
