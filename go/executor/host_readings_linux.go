//go:build linux

package main

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"fleet/contract"
	"fleet/obs"
)

func load1() (float64, bool) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return v, err == nil
}

func physicalMemory() (free, total float64, ok bool) {
	m, ok := meminfo("MemAvailable", "MemTotal")
	free, total = m["MemAvailable"], m["MemTotal"]
	if !ok || total <= 0 {
		return 0, 0, false
	}
	return free, total, true
}

// memory reports the available and total bytes usable within the Linux memory domain.
func memory() (free, total float64, ok bool) {
	free, total, ok = physicalMemory()
	if !ok {
		return 0, 0, false
	}
	const root = "/sys/fs/cgroup"
	membership, _ := os.ReadFile("/proc/self/cgroup")
	for line := range strings.SplitSeq(string(membership), "\n") {
		group, unified := strings.CutPrefix(line, "0::")
		if !unified {
			continue
		}
		for dir := filepath.Join(root, filepath.Clean("/"+group)); ; dir = filepath.Dir(dir) {
			limit := cgroupMemoryBytes(dir, "memory.max")
			if limit >= 0 {
				total = min(total, limit)
				if current := cgroupMemoryBytes(dir, "memory.current"); current >= 0 {
					free = min(free, max(0, limit-current+cgroupInactiveFile(dir)))
				} else {
					return 0, 0, false
				}
			}
			if dir == root {
				break
			}
		}
		break
	}
	return min(free, total), total, true
}

func cgroupMemoryBytes(dir, name string) float64 {
	data, _ := os.ReadFile(filepath.Join(dir, name))
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return -1 // missing or unlimited
	}
	return float64(value)
}

// cgroupInactiveFile is the file cache the kernel gives back first, before it kills
// anything in the group. memory.current counts it as used.
func cgroupInactiveFile(dir string) float64 {
	data, _ := os.ReadFile(filepath.Join(dir, "memory.stat"))
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(line, "inactive_file "); ok {
			n, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return float64(n)
		}
	}
	return 0
}

func (previous *hostMemoryActivity) placement(out *contract.HostLoad) {
	pressure, _ := os.ReadFile("/proc/pressure/memory")
	if value, ok := pressureAverage(string(pressure), "some"); ok {
		out.MemorySomeAvg10 = &value
	}
	vmstat, _ := os.ReadFile("/proc/vmstat")
	current := make(hostMemoryActivity)
	for row, target := range map[string]**int64{"pswpin": &out.SwapInPages, "pswpout": &out.SwapOutPages} {
		if value, ok := kernelCounter(string(vmstat), row, ""); ok {
			current[row] = value
			if last, ok := (*previous)[row]; ok && value >= last && value-last <= math.MaxInt64 {
				*target = new(int64(value - last))
			}
		}
	}
	*previous = current
}

// processEnv: one variable of a process's environment (/proc/<pid>/environ), readable for the executor's own user.
func processEnv(pid int, key string) (string, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return "", false
	}
	for _, kv := range strings.Split(string(b), "\x00") {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

func meminfo(keys ...string) (map[string]float64, bool) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return nil, false
	}
	out := map[string]float64{}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		for _, k := range keys {
			if f[0] == k+":" {
				v, err := strconv.ParseFloat(f[1], 64)
				if err == nil && v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
					out[k] = v * 1024
				}
			}
		}
	}
	return out, len(out) == len(keys)
}

func swap() (used, total float64, ok bool) {
	m, ok := meminfo("SwapTotal", "SwapFree")
	if !ok || m["SwapFree"] > m["SwapTotal"] {
		return 0, 0, false
	}
	return m["SwapTotal"] - m["SwapFree"], m["SwapTotal"], true
}

// hostPressureReadings publishes the averages for stalls measurable on the running kernel.
func hostPressureReadings(hb *obs.Span) {
	for _, resource := range []string{"memory", "cpu", "io"} {
		data, _ := os.ReadFile("/proc/pressure/" + resource)
		for _, row := range []string{"some", "full"} {
			// CPU full has no system-wide meaning.
			if resource == "cpu" && row == "full" {
				continue
			}
			key := resource + "_" + row + "_avg10"
			if value, ok := pressureAverage(string(data), row); ok {
				hb.Set("fleet.psi."+key, strconv.FormatFloat(value, 'f', -1, 64))
			} else {
				hb.Set("missing.psi."+key, "unavailable or invalid")
			}
		}
	}
}

func pressureAverage(data, row string) (float64, bool) {
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != row {
			continue
		}
		for _, field := range fields[1:] {
			if raw, ok := strings.CutPrefix(field, "avg10="); ok {
				value, err := strconv.ParseFloat(raw, 64)
				return value, err == nil && !math.IsNaN(value) && value >= 0 && value <= 100
			}
		}
	}
	return 0, false
}

// hostMemoryActivity holds valid counters from the preceding heartbeat only.
type hostMemoryActivity map[string]uint64

func (previous *hostMemoryActivity) sample(hb *obs.Span) {
	vmstat, vmstatErr := os.ReadFile("/proc/vmstat")
	pressure, pressureErr := os.ReadFile("/proc/pressure/memory")
	if vmstatErr != nil {
		vmstat = nil
	}
	if pressureErr != nil {
		pressure = nil
	}
	counters := []memoryCounter{
		{"swap_in_pages", string(vmstat), "pswpin", ""},
		{"swap_out_pages", string(vmstat), "pswpout", ""},
		{"memory_stall_some_us", string(pressure), "some", "total="},
		{"memory_stall_full_us", string(pressure), "full", "total="},
	}
	if slice := workerSliceFolder.Load(); slice != nil {
		// The slice's own file counts its own limits, without a run that reached its own; a kill counts in the run's scope.
		own, all := cgroupValue(*slice, "memory.events.local"), cgroupValue(*slice, "memory.events")
		counters = append(counters, memoryCounter{"slice_memory_high_events", own, "high", ""},
			memoryCounter{"slice_memory_max_events", own, "max", ""}, memoryCounter{"slice_oom_kills", all, "oom_kill", ""})
		for file, key := range map[string]string{"memory.current": "fleet.slice_memory_current", "memory.max": "fleet.slice_memory_max"} {
			if value := cgroupValue(*slice, file); value != "" {
				hb.Set(key, value)
			}
		}
	}
	previous.record(hb, counters)
}

// memoryCounter: a kernel counter that only grows, by its name in the file's text.
type memoryCounter struct{ suffix, data, row, prefix string }

func (previous *hostMemoryActivity) record(hb *obs.Span, counters []memoryCounter) {
	current := make(hostMemoryActivity)
	for _, counter := range counters {
		value, valid := kernelCounter(counter.data, counter.row, counter.prefix)
		last, hasBaseline := (*previous)[counter.suffix]
		if valid {
			current[counter.suffix] = value
		}
		missing := "missing." + counter.suffix
		switch {
		case !valid:
			hb.Set(missing, "unavailable or invalid counter")
		case !hasBaseline:
			hb.Set(missing, "no previous sample")
		case value < last:
			hb.Set(missing, "counter reset")
		default:
			hb.Set("fleet."+counter.suffix, strconv.FormatUint(value-last, 10))
		}
	}
	*previous = current
}

// kernelCounter reads a single vmstat value or the total= field of a PSI row.
func kernelCounter(data, row, prefix string) (uint64, bool) {
	var raw string
	seen := false
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != row {
			continue
		}
		if seen {
			return 0, false
		}
		seen = true
		if prefix == "" && len(fields) != 2 {
			return 0, false
		}
		found := false
		for _, field := range fields[1:] {
			if value, ok := strings.CutPrefix(field, prefix); ok {
				if found {
					return 0, false
				}
				raw, found = value, true
			}
		}
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	return value, err == nil
}

// compressed: Linux has no compressor reading (zswap is counted in swap).
func compressed() (float64, bool) { return 0, false }

// tmpfs: /tmp use when it is tmpfs (its files are memory, which MemAvailable does not show).
func tmpfs() (used, total float64, ok bool) {
	var st unix.Statfs_t
	if unix.Statfs("/tmp", &st) != nil || st.Type != unix.TMPFS_MAGIC {
		return 0, 0, false
	}
	total = float64(st.Blocks) * float64(st.Bsize)
	return total - float64(st.Bfree)*float64(st.Bsize), total, true
}

// swappedBytes: VmSwap of /proc/<pid>/status.
func swappedBytes(pid int) float64 {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "VmSwap:"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				n, _ := strconv.ParseFloat(f[0], 64)
				return n * 1024
			}
		}
	}
	return 0
}
