package main

import (
	"fmt"
	"time"

	"fleet/coordinator/db"
)

// The free-memory reading already holds what running agents use. Placement adds only a start amount for the
// candidate and for each assigned run that started less than placementStartFor before the reading.
const (
	placementStartBytes = 2 << 30
	placementStartFor   = 5 * time.Minute
)

type placementMemory struct {
	assigned map[string][]db.DispAssignedMemoryRunsRow
}

func (m *placementMemory) load(q *Request) error {
	rows, err := q.db().DispAssignedMemoryRuns(q.ctx())
	if err != nil {
		return err
	}
	m.assigned = make(map[string][]db.DispAssignedMemoryRunsRow)
	for _, row := range rows {
		m.assigned[row.HostID] = append(m.assigned[row.HostID], row)
	}
	return nil
}

func (m *placementMemory) reserved(host string, observedAt int64) (assigned, candidate float64) {
	for _, run := range m.assigned[host] {
		if run.StartedAt == nil || observedAt == 0 || observedAt-run.StartedAt.UnixMilli() < placementStartFor.Milliseconds() {
			assigned += placementStartBytes
		}
	}
	return assigned, placementStartBytes
}

// wait applies the reservation gate to every placement route. Pinned and
// default scripts bypass general pressure checks under their existing policy.
func (m *placementMemory) wait(host string, load *hostLoadObservation, now, active, slots int64, checkPressure bool) string {
	if !load.hasPlacementObservation() {
		return host + " is waiting for its first load observation"
	}
	stale := load.placementObservationStale(now)
	if stale {
		switch {
		case slots <= 0:
			return host + " observation is stale and its concurrency limit is unknown"
		case active >= slots:
			return fmt.Sprintf("%s observation is stale and its concurrency limit is reached (%d/%d active)", host, active, slots)
		}
	}
	assigned, candidate := m.reserved(host, load.memorySampleAt(now))
	hasMemory := load.MemFree != nil && load.MemTotal != nil && *load.MemTotal > 0
	if stale {
		if !hasMemory {
			return host + " observation is stale and free memory is unknown"
		}
		if reason := hostMemoryReservation(load, assigned, candidate); reason != "" {
			return host + " observation is stale (" + reason + ")"
		}
		if checkPressure && usableHostLoad(load, now) {
			if reason := hostOverloadReason(host, load, now); reason != "" {
				return host + " observation is stale; " + reason
			}
		}
		return ""
	}
	if !hasMemory {
		return host + " cannot check memory reservations (free memory is unknown)"
	}
	if checkPressure {
		return hostOverloadWithMemory(host, load, now, assigned, candidate)
	}
	if hasMemory {
		if reason := hostMemoryReservation(load, assigned, candidate); reason != "" {
			return host + " is overloaded (" + reason + ")"
		}
	}
	return ""
}

func (load *hostLoadObservation) placementObservationStale(now int64) bool {
	if !load.hasPlacementObservation() || !usableHostLoad(load, now) || load.MemTimeUncertain {
		return true
	}
	memAt := load.MemPressureAt
	if memAt == 0 {
		memAt = load.MemSampleAt
	}
	return memAt > now || memAt > 0 && now-memAt >= hostLoadStaleMs
}

func (load *hostLoadObservation) hasPlacementObservation() bool {
	return load != nil && (load.Cpus != nil || load.Load1 != nil || load.MemFree != nil || load.MemTotal != nil ||
		load.DiskFree != nil || load.DiskTotal != nil)
}

func (load *hostLoadObservation) memorySampleAt(now int64) int64 {
	if load.MemTimeUncertain || load.MemSampleAt > now {
		return 0
	}
	return load.MemSampleAt
}

// busy: more load than cores. Placement prefers another host and does not refuse this one.
func (load *hostLoadObservation) busy(now int64) bool {
	return usableHostLoad(load, now) && load.Cpus != nil && *load.Cpus > 0 && load.Load1 != nil && *load.Load1 > float64(*load.Cpus)
}
