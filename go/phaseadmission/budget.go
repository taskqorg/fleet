package phaseadmission

import "time"

const (
	ImpossibleCondition  = "demand exceeds host or work group ceiling"
	AwaitMemoryCondition = "await available memory"
)

// HostSampleMaxAge is the executor's admission sample window. Older executors
// report only ObservedAt for Busy and use the same window.
const HostSampleMaxAge = 2 * time.Minute

// Sample is sourced on the actual host under its reservation fence. Ceiling
// is the smallest known hard bound in bytes, or zero when none is known.
type Sample struct {
	At        time.Time
	Free      uint64
	Ceiling   uint64
	LimitedBy string
	// LimitPath identifies the exact limiting cgroup on the measuring host.
	// A physical memory limit has no cgroup path.
	LimitPath string
	// Charged is the lower bound present in every headroom reading. The meter
	// must attribute an exclusive scope to at most one ticket. Missing is zero.
	Charged map[Ticket]uint64
}

func Unreserved(free, demand, charged uint64) uint64 {
	pending := demand - min(demand, charged)
	return free - min(free, pending)
}

func Fit(demand Demand, live map[Ticket]Demand, sample Sample, now time.Time, maxAge time.Duration) HostResult {
	out := HostResult{ObservedAt: sample.At, Free: sample.Free, LimitedBy: sample.LimitedBy}
	age := now.Sub(sample.At)
	switch {
	case sample.At.IsZero() || maxAge <= 0 || age < 0 || age > maxAge:
		out.Result, out.Condition = Unmeasured, "await fresh host and work group sample"
	case demand.Bytes == 0:
		out.Result, out.Condition = Unmeasured, "await a proven upper bound for demand"
	case sample.Ceiling != 0 && demand.Bytes > sample.Ceiling:
		out.Result, out.Condition = Impossible, ImpossibleCondition
	default:
		remaining := sample.Free
		exclusive := demand.Unknown
		for ticket, reservation := range live {
			remaining = Unreserved(remaining, reservation.Bytes, sample.Charged[ticket])
			exclusive = exclusive || reservation.Unknown
		}
		out.Remaining = remaining
		out.FreshUntil = sample.At.Add(maxAge)
		required := demand.Bytes
		if len(live) == 0 && !demand.Unknown {
			required -= demand.Bytes / 4
		}
		switch {
		case exclusive && len(live) != 0:
			out.Result, out.Condition = Busy, "await cleanup before using an uncertain estimate"
		case required > remaining:
			out.Result, out.Condition = Busy, AwaitMemoryCondition
		default:
			out.Result = Prepared
		}
	}
	return out
}
