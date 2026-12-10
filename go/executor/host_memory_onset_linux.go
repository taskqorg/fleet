//go:build linux

package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/errtrack"
	"fleet/obs"

	"golang.org/x/sys/unix"
)

const memoryCadence = 5 * time.Second
const memoryHistory = 2*time.Minute/memoryCadence + 1

var (
	hostPaging  = []string{"pswpin", "pswpout", "psi_some_us", "psi_full_us"}
	hostReclaim = []string{"pgscan_direct", "pgscan_kswapd", "pgsteal_direct", "pgsteal_kswapd",
		"pgscan_anon", "pgscan_file", "pgsteal_anon", "pgsteal_file"}
	cgroupCharges  = []string{"current", "anon", "file", "swap_current"}
	cgroupActivity = []string{"pswpin", "pswpout", "pgscan", "pgsteal", "workingset_refault_anon",
		"workingset_refault_file", "high", "max", "oom", "oom_kill"}
)

type memoryValues map[string]uint64

type cgroupMemory struct {
	class  string
	values memoryValues
	owner  memoryScopeOwner
}

type memoryEndpoint struct {
	start, end time.Time
	host       memoryValues
	groups     map[string]cgroupMemory
	bootTag    string
	cgroupGap  string
}

type memoryInterval struct {
	before, after memoryEndpoint
}

type hostMemoryOnset struct {
	mu                   sync.Mutex
	history              [memoryHistory]memoryInterval
	next, seen, retained int64
}

func (m *hostMemoryOnset) start(root string, db *sql.DB) {
	errtrack.Go("telemetry.memory", func() {
		source := linuxMemoryOnsetSource()
		source.root, source.db = root, db
		var previous memoryEndpoint
		tick := time.NewTicker(memoryCadence)
		defer tick.Stop()
		for {
			current := source.read()
			m.add(memoryInterval{previous, current})
			previous = current
			<-tick.C
		}
	})
}

func (m *hostMemoryOnset) add(interval memoryInterval) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.history[m.next%int64(len(m.history))] = interval
	m.next++
}

// Frames are immutable once added. Take references under the lock and serialize after releasing it.
func (m *hostMemoryOnset) record(ctx context.Context, hb *obs.Span, now time.Time) {
	m.mu.Lock()
	next := m.next
	first := max(int64(0), next-int64(len(m.history)))
	frames := make([]memoryInterval, 0, next-first)
	for i := first; i < next; i++ {
		frames = append(frames, m.history[i%int64(len(m.history))])
	}
	m.mu.Unlock()

	if next <= m.seen || now.Sub(frames[len(frames)-1].after.end) >= 2*memoryCadence {
		hb.Set("missing.memory_onset", "no fresh synchronized sample")
		return
	}
	gap := ""
	if m.seen < first {
		gap = "memory history overwritten before heartbeat"
	}
	onset := next
	for i := max(first, m.seen); i < next; i++ {
		frame := frames[i-first]
		rise, problem := frame.signals()
		if rise {
			onset = min(onset, i)
		}
		if problem != "" && gap == "" {
			gap = problem
		}
	}
	m.seen = next
	if onset < next {
		cutoff := frames[onset-first].after.end.Add(-time.Minute)
		oldest := frames[0]
		if gap == "" && oldest.after.end.After(cutoff) &&
			(oldest.before.end.IsZero() || oldest.before.end.After(cutoff)) {
			gap = "pre-onset window incomplete"
		}
		start := max(first, m.retained)
		for start < onset && frames[start-first].after.end.Before(cutoff) {
			start++
		}
		for i := start; i < next; i++ {
			frames[i-first].record(ctx)
		}
		m.retained = next
		hb.Set("fleet.memory_onset", "retained")
		hb.Set("fleet.memory_onset_samples", strconv.FormatInt(next-start, 10))
	} else if gap == "" {
		hb.Set("fleet.memory_onset", "quiet")
	}
	if gap != "" {
		hb.Set("missing.memory_onset", gap)
	}
}

func (f memoryInterval) gap() string {
	switch {
	case f.after.end.Sub(f.after.start) >= memoryCadence || f.before.end.Sub(f.before.start) >= memoryCadence:
		return "sample read spanned the cadence"
	case f.before.end.IsZero():
		return "no previous sample"
	case f.after.start.Before(f.before.end) || f.after.end.Sub(f.before.end) >= 2*memoryCadence:
		return "sample interval is stale"
	}
	return ""
}

func (f memoryInterval) hostDelta(key string) (uint64, string) {
	if gap := f.gap(); gap != "" {
		return 0, gap
	}
	before, had := f.before.host[key]
	after, has := f.after.host[key]
	switch {
	case !has || !had:
		return 0, "unavailable or invalid counter"
	case after < before:
		return 0, "counter reset"
	}
	return after - before, ""
}

func (f memoryInterval) signals() (rise bool, gap string) {
	gap = f.gap()
	for _, key := range hostPaging {
		delta, missing := f.hostDelta(key)
		rise = rise || delta > 0
		if gap == "" && missing != "" {
			gap = "host paging or PSI unavailable"
		}
	}
	reclaimKnown := true
	for _, key := range hostReclaim {
		delta, missing := f.hostDelta(key)
		rise = rise || delta > 0
		reclaimKnown = reclaimKnown && missing == ""
	}
	if gap == "" && !reclaimKnown {
		gap = "host reclaim counters incomplete"
	}
	if gap == "" {
		gap = f.cgroupGap()
	}
	return rise, gap
}

func (f memoryInterval) cgroupGap() string {
	if f.after.cgroupGap != "" {
		return f.after.cgroupGap
	}
	if f.before.cgroupGap != "" {
		return f.before.cgroupGap
	}
	if len(f.before.groups) != len(f.after.groups) {
		return "visible cgroup membership changed"
	}
	for id, after := range f.after.groups {
		before, ok := f.before.groups[id]
		if !ok {
			return "visible cgroup membership changed"
		}
		for _, key := range cgroupCharges {
			if _, ok := before.values[key]; !ok {
				return "cgroup charge fields incomplete"
			}
			if _, ok := after.values[key]; !ok {
				return "cgroup charge fields incomplete"
			}
		}
		for _, key := range cgroupActivity {
			if counterDelta(before.values, after.values, key) == nil {
				return "cgroup activity fields incomplete"
			}
		}
	}
	return ""
}

func (f memoryInterval) record(ctx context.Context) {
	_, s := obs.Start(ctx, "host.memory.sample", obs.KindCheck)
	s.Set("fleet.memory.read_start", f.after.start.UTC().Format(time.RFC3339Nano))
	s.Set("fleet.memory.read_end", f.after.end.UTC().Format(time.RFC3339Nano))
	s.Set("fleet.memory.read_us", strconv.FormatInt(f.after.end.Sub(f.after.start).Microseconds(), 10))
	if f.after.bootTag != "" {
		s.Set("fleet.memory.boot", f.after.bootTag)
	}
	if !f.before.end.IsZero() {
		s.Set("fleet.memory.previous_read_start", f.before.start.UTC().Format(time.RFC3339Nano))
		s.Set("fleet.memory.previous_read_end", f.before.end.UTC().Format(time.RFC3339Nano))
		s.Set("fleet.memory.interval_us", strconv.FormatInt(f.after.end.Sub(f.before.end).Microseconds(), 10))
	}
	for _, key := range slices.Concat(hostPaging, hostReclaim) {
		if delta, gap := f.hostDelta(key); gap == "" {
			s.Set("fleet.memory."+key, strconv.FormatUint(delta, 10))
		} else {
			s.Set("missing.memory."+key, gap)
		}
	}
	if gap := f.cgroupGap(); gap != "" {
		s.Set("missing.memory.cgroups", gap)
	}
	comparable := f.gap() == ""
	for id, group := range f.after.groups {
		if f.after.end.Sub(f.after.start) >= memoryCadence {
			group.values = nil
		}
		var before memoryValues
		if comparable {
			before = f.before.groups[id].values
		}
		recordCgroupMemory(s, id, group, before)
		if comparable && f.after.bootTag != "" && f.after.bootTag == f.before.bootTag &&
			group.owner.execution != "" && group.owner == f.before.groups[id].owner {
			s.Set("fleet.memory.cgroup."+id+".execution_id", group.owner.execution)
		}
	}
	for id := range f.before.groups {
		if _, ok := f.after.groups[id]; !ok {
			s.Set("missing.memory.cgroup."+id, "not visible at current endpoint")
		}
	}
	// Keep host signals and timestamps even if the visible hierarchy cannot fit in one sample span.
	if size := len(enc(s)); size > maxRequestBytes-4096 {
		for key := range s.Attrs {
			if strings.Contains(key, ".memory.cgroup.") {
				delete(s.Attrs, key)
			}
		}
		s.Set("missing.memory.cgroups", "cgroup evidence exceeds span transport size")
	}
	s.End(nil)
}

func recordCgroupMemory(s *obs.Span, id string, group cgroupMemory, before memoryValues) {
	charge := make([]any, 1+2*len(cgroupCharges))
	charge[0] = group.class
	for i, key := range cgroupCharges {
		if after, ok := group.values[key]; ok {
			charge[1+i] = after
			if previous, ok := before[key]; ok {
				if after < previous {
					charge[1+i+len(cgroupCharges)] = json.Number("-" + strconv.FormatUint(previous-after, 10))
				} else {
					charge[1+i+len(cgroupCharges)] = after - previous
				}
			}
		}
	}
	activity := make([]any, len(cgroupActivity))
	for i, key := range cgroupActivity {
		activity[i] = counterDelta(before, group.values, key)
	}
	key := "fleet.memory.cgroup." + id
	// Bounded by the fixed field count, 21 bytes per integer, and the curated class.
	charges, _ := json.Marshal(charge)
	counters, _ := json.Marshal(activity)
	s.Set(key+".charge", string(charges))
	s.Set(key+".activity", string(counters))
}

func counterDelta(before, after memoryValues, key string) any {
	old, had := before[key]
	value, has := after[key]
	if !had || !has || value < old {
		return nil
	}
	return value - old
}

type memoryOnsetSource struct {
	proc, cgroups, boot string
	root                string
	db                  *sql.DB
}

func linuxMemoryOnsetSource() memoryOnsetSource {
	source := memoryOnsetSource{proc: "/proc"}
	var mount unix.Statfs_t
	if err := unix.Statfs("/sys/fs/cgroup", &mount); err == nil && mount.Type == unix.CGROUP2_SUPER_MAGIC {
		source.cgroups = "/sys/fs/cgroup"
	}
	if text, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		source.boot = strings.TrimSpace(string(text))
	}
	return source
}

func (source memoryOnsetSource) read() memoryEndpoint {
	current := memoryEndpoint{start: time.Now(), host: memoryValues{}, groups: map[string]cgroupMemory{}}
	if source.boot != "" {
		hash := sha256.Sum256([]byte(source.boot))
		current.bootTag = hex.EncodeToString(hash[:16])
	}
	vmstat, err := os.ReadFile(filepath.Join(source.proc, "vmstat"))
	if err == nil {
		readMemoryValues(current.host, string(vmstat), slices.Concat(hostPaging[:2], hostReclaim))
	}
	pressure, err := os.ReadFile(filepath.Join(source.proc, "pressure/memory"))
	if err == nil {
		for _, row := range []string{"some", "full"} {
			if value, ok := kernelCounter(string(pressure), row, "total="); ok {
				current.host["psi_"+row+"_us"] = value
			}
		}
	}
	source.sampleGroups(&current)
	current.end = time.Now()
	return current
}

func (source memoryOnsetSource) sampleGroups(current *memoryEndpoint) {
	if source.cgroups == "" {
		current.cgroupGap = "cgroup v2 mount unavailable"
		return
	}
	controllers, err := os.ReadFile(filepath.Join(source.cgroups, "cgroup.controllers"))
	if err != nil || !slices.Contains(strings.Fields(string(controllers)), "memory") {
		current.cgroupGap = "cgroup v2 memory controller unavailable"
		return
	}
	if source.boot == "" {
		current.cgroupGap = "kernel boot identity unavailable"
		return
	}
	source.readGroups(current, source.cgroups, source.scopeLaunches())
	if len(current.groups) == 0 && current.cgroupGap == "" {
		current.cgroupGap = "no visible memory groups in the cgroup cut"
	}
}

func (source memoryOnsetSource) readGroups(current *memoryEndpoint, path string, launches map[string]string) {
	entries, err := os.ReadDir(path)
	if err != nil {
		current.cgroupGap = "cgroup tree partially unreadable"
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		child := filepath.Join(path, entry.Name())
		if strings.HasSuffix(entry.Name(), ".slice") ||
			strings.HasPrefix(entry.Name(), "user@") && strings.HasSuffix(entry.Name(), ".service") {
			source.readGroups(current, child, launches)
			continue
		}
		if !source.readGroup(current.groups, child, launches[entry.Name()]) {
			current.cgroupGap = "cgroup tree partially unreadable"
		}
	}
}

func (source memoryOnsetSource) readGroup(dest map[string]cgroupMemory, path, execution string) bool {
	root, err := os.OpenRoot(path)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil {
		return false
	}
	id := memoryGroupID(source.boot, path, info)
	owner := source.readScopeOwner(root, path, id, execution)

	values := memoryValues{}
	for _, key := range []string{"current", "swap_current"} {
		data, err := root.ReadFile("memory." + strings.ReplaceAll(key, "_", "."))
		if err == nil {
			if value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
				values[key] = value
			}
		}
	}
	data, err := root.ReadFile("memory.stat")
	if err == nil {
		readMemoryValues(values, string(data), slices.Concat(cgroupCharges[1:3], cgroupActivity[:6]))
	}
	data, err = root.ReadFile("memory.events.local")
	if err == nil {
		readMemoryValues(values, string(data), cgroupActivity[6:])
	}
	if _, ok := values["current"]; !ok || owner.execution != "" && owner.members != owner.binding.members(root, source.proc) {
		owner = memoryScopeOwner{}
	}
	if current, err := os.Stat(path); err != nil || !os.SameFile(info, current) {
		return false
	}
	dest[id] = cgroupMemory{class: memoryGroupClass(filepath.Base(path)), values: values, owner: owner}
	return true
}

func memoryGroupID(boot, path string, info os.FileInfo) string {
	stat := info.Sys().(*syscall.Stat_t)
	hash := hmac.New(sha256.New, []byte(boot))
	fmt.Fprintf(hash, "%d:%d:%s", stat.Dev, stat.Ino, path)
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

func readMemoryValues(dest memoryValues, data string, keys []string) {
	var seen uint64
	for line := range strings.SplitSeq(data, "\n") {
		at := strings.IndexAny(line, " \t")
		if at < 0 {
			at = len(line)
		}
		key, value := line[:at], line[at:]
		if i := slices.Index(keys, key); i >= 0 {
			bit := uint64(1) << i
			n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			if seen&bit != 0 || err != nil {
				delete(dest, key)
			} else {
				dest[key] = n
			}
			seen |= bit
		}
	}
}

func memoryGroupClass(name string) string {
	switch {
	case name == "fleet-executor.service":
		return "fleet-executor"
	case strings.HasPrefix(name, "fleet-launch@") && strings.HasSuffix(name, ".service"):
		return "fleet-launch"
	case name == "fleet-clickhouse.service" || name == "clickhouse-server.service":
		return "clickhouse"
	case strings.HasPrefix(name, "postgresql@") && strings.HasSuffix(name, ".service"):
		return "postgresql"
	case name == "gitlab-runner.service" || strings.HasPrefix(name, "actions.runner."):
		return "ci-runner"
	case name == "fleet-ci-vm.service" || strings.HasPrefix(name, "machine-qemu") && strings.HasSuffix(name, ".scope"):
		return "vm"
	case name == "hermes-gateway.service":
		return "hermes"
	case name == "youtrack.service":
		return "youtrack"
	default:
		return "other"
	}
}
