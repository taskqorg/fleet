package main

import (
	"cmp"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// hostPressure: the readings beside free memory that show what holds a host (docs/designs/fleet-host-cleanup.md#5-readings):
// swap, the macOS compressor, /tmp when it is tmpfs, and the top memory and CPU consumers. Unreadable values stay absent.
func hostPressure(out *contract.HostLoad, cpu *hostCPUSampler) []int64 {
	if used, total, ok := swap(); ok {
		out.SwapUsed, out.SwapTotal = &used, &total
	}
	if c, ok := compressed(); ok {
		out.MemCompressed = &c
	}
	if used, total, ok := tmpfs(); ok {
		out.TmpUsed, out.TmpTotal = &used, &total
	}
	return cpu.sample(out)
}

type hostCPUSampler struct {
	at     time.Time
	prev   map[int64]hostProcessSample
	topRSS []contract.HostRSSConsumer
}

type hostProcessSample struct {
	contract.HostCPUConsumer
	cpuSeconds float64
	rssBytes   float64
}

func (s *hostCPUSampler) sample(out *contract.HostLoad) []int64 {
	// comm is last so a macOS executable path with spaces stays whole.
	user := "user="
	if runtime.GOOS == "linux" {
		user = "user:32="
	}
	at := time.Now()
	b, err := obs.Command("/bin/ps", "-axww", "-o", "pid=,"+user+",rss=,etime=,time=,comm=").Output()
	if err != nil {
		*s = hostCPUSampler{}
		return nil
	}
	s.topRSS = nil
	var samples []hostProcessSample
	for _, line := range strings.Split(string(b), "\n") {
		if p, ok := psConsumer(line); ok {
			p.MemBytes += swappedBytes(int(p.Pid))
			samples = append(samples, p)
		}
	}
	slices.SortStableFunc(samples, func(a, b hostProcessSample) int { return cmp.Compare(b.rssBytes, a.rssBytes) })
	for _, p := range samples[:min(5, len(samples))] {
		s.topRSS = append(s.topRSS, contract.HostRSSConsumer{Command: p.Command, ResidentBytes: p.rssBytes})
	}
	s.rank(out, samples, at)
	marked := make(map[int64]bool)
	fleet := func(pid int64, user, command string) bool {
		if _, seen := marked[pid]; !seen {
			_, marked[pid] = processEnv(int(pid), runMarkerKey)
		}
		return marked[pid] || isFleetProgram(command) || strings.HasPrefix(user, "fleet")
	}
	for i := range out.Top {
		p := &out.Top[i]
		owned := fleet(p.Pid, *p.User, p.Command)
		p.Fleet = &owned
	}
	var workers []int64
	for i := range out.TopCpu {
		p := &out.TopCpu[i]
		p.Fleet = fleet(p.Pid, p.User, p.Command)
		if marked[p.Pid] {
			workers = append(workers, p.Pid)
		}
	}
	return workers
}

func (s *hostCPUSampler) rank(out *contract.HostLoad, samples []hostProcessSample, at time.Time) {
	interval := at.Sub(s.at).Seconds()
	prev := s.prev
	s.at, s.prev = at, make(map[int64]hostProcessSample, len(samples))
	for _, p := range samples {
		s.prev[p.Pid] = p
		prior, ok := prev[p.Pid]
		if !ok || interval <= 0 || p.Command != prior.Command || p.User != prior.User ||
			math.Abs(p.AgeSeconds-prior.AgeSeconds-interval) > 2 || p.cpuSeconds < prior.cpuSeconds {
			continue
		}
		p.CpuPct = 100 * (p.cpuSeconds - prior.cpuSeconds) / interval
		out.TopCpu = append(out.TopCpu, p.HostCPUConsumer)
	}
	slices.SortStableFunc(out.TopCpu, func(a, b contract.HostCPUConsumer) int {
		return cmp.Compare(b.CpuPct, a.CpuPct)
	})
	out.TopCpu = out.TopCpu[:min(5, len(out.TopCpu))]
	slices.SortStableFunc(samples, func(a, b hostProcessSample) int {
		return cmp.Compare(b.MemBytes, a.MemBytes)
	})
	for _, p := range samples[:min(5, len(samples))] {
		out.Top = append(out.Top, contract.HostConsumer{Pid: p.Pid, User: &p.User, Command: p.Command,
			MemBytes: p.MemBytes, AgeSeconds: &p.AgeSeconds})
	}
}

func isFleetProgram(command string) bool {
	for _, names := range fleetProcesses {
		if slices.Contains(names, command) {
			return true
		}
	}
	return false
}

// topAttr: the consumers as "command:MB" (a trailing * marks Fleet's), largest first, for the heartbeat span.
func topAttr(top []contract.HostConsumer) string {
	parts := make([]string, 0, len(top))
	for _, c := range top {
		s := c.Command + ":" + strconv.FormatFloat(c.MemBytes/(1<<20), 'f', 0, 64)
		if c.Fleet != nil && *c.Fleet {
			s += "*"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ",")
}

// psConsumer reads PID, user, RSS in KiB, elapsed time, CPU time and the executable name.
func psConsumer(line string) (hostProcessSample, bool) {
	rest := strings.TrimSpace(line)
	var fields [5]string
	for i := range fields {
		j := strings.IndexAny(rest, " \t")
		if j < 0 {
			return hostProcessSample{}, false
		}
		fields[i], rest = rest[:j], strings.TrimSpace(rest[j:])
	}
	pid, pidErr := strconv.ParseInt(fields[0], 10, 64)
	rss, rssErr := strconv.ParseUint(fields[2], 10, 64)
	if rest == "" || pidErr != nil || pid <= 0 || rssErr != nil {
		return hostProcessSample{}, false
	}
	return hostProcessSample{
		HostCPUConsumer: contract.HostCPUConsumer{Pid: pid, User: fields[1],
			Command: strings.TrimSuffix(filepath.Base(rest), ":"), MemBytes: float64(rss) * 1024, AgeSeconds: psTime(fields[3])},
		cpuSeconds: psTime(fields[4]),
		rssBytes:   float64(rss) * 1024,
	}, true
}
