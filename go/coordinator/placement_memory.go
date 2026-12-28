package main

import (
	"errors"
	"fmt"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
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

// wait applies memory reservations and active pressure to every placement route.
// Pinned and default scripts retain their existing disk policy.
func (m *placementMemory) wait(host string, load *hostLoadObservation, now, active, slots int64, checkDisk bool) string {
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
			return host + " cannot admit a new start using the stale observation (" + reason + ")"
		}
		if checkDisk {
			if reason := hostOverloadReason(host, load, now); reason != "" {
				return host + " observation is stale; " + reason
			}
		}
		if reason := load.activePressure(now); reason != "" {
			return host + " is overloaded (" + reason + ")"
		}
		return ""
	}
	if !hasMemory {
		return host + " cannot check memory reservations (free memory is unknown)"
	}
	if checkDisk {
		return hostOverloadWithMemory(host, load, now, assigned, candidate)
	}
	if reason := hostMemoryReservation(load, assigned, candidate); reason != "" {
		return host + " cannot admit a new start (" + reason + ")"
	}
	if reason := load.activePressure(now); reason != "" {
		return host + " is overloaded (" + reason + ")"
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

// Above one runnable task per CPU, prefer another eligible host before reaching the overload gate.
func (load *hostLoadObservation) busy(now int64) bool {
	return usableHostLoad(load, now) && load.Cpus != nil && *load.Cpus > 0 && load.Load1 != nil && *load.Load1 > float64(*load.Cpus)
}

// oomRetry carries the failed host and its last fresh free-memory reading at receipt time.
type oomRetry struct {
	Host string  `json:"host"`
	Free float64 `json:"free"`
}

func (r oomRetry) allows(host string, load *hostLoadObservation, now int64) bool {
	return host != r.Host && !load.placementObservationStale(now) && load.MemFree != nil && *load.MemFree > r.Free
}

func (r oomRetry) noRouteReason() string {
	return fmt.Sprintf("The run on %s ran out of memory. Recovery needs an eligible alternate with a fresh free-memory reading above %.2f GiB", r.Host, r.Free/(1<<30))
}

func automaticOOMRetry(run *agentExecution, started bool) (*oomRetry, error) {
	if run == nil || run.Dispatch == nil || run.State != "failed" {
		return nil, nil
	}
	oom := run.Observation == "confirmed" && run.Error == contract.RunOutOfMemory
	if (oom && run.OOMRetryStarted) || (run.Dispatch.OOMRetry != nil && (oom || !started)) {
		return nil, fail(409, "The automatic retry after running out of memory was already used")
	}
	if !oom {
		return nil, nil
	}
	if run.OOMFree == nil || deref(run.HostID) == "" {
		return nil, fail(409, "The run ran out of memory and its host's free memory at failure is unknown")
	}
	return &oomRetry{Host: *run.HostID, Free: *run.OOMFree}, nil
}

func recordOOMRetry(q *Request, run *agentExecution) error {
	run.OOMRetryStarted = true
	return executionPutSettling(q, run, false)
}

func lastStartedTaskTurn(q *Request, taskID, sessionID *string) (*agentExecution, error) {
	id, err := q.db().TaskLastStartedTurn(q.ctx(), db.TaskLastStartedTurnParams{TaskID: taskID, SessionID: sessionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return executionMaybe(q, id)
}

func taskRecoveryOOMSource(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow) (*agentExecution, *oomRetry, error) {
	run, err := executionMaybe(q, latest.ID)
	if err != nil {
		return nil, nil, err
	}
	return automaticOOMSource(q, run, t.ID, latest.StartedAt != nil)
}

func automaticOOMSource(q *Request, run *agentExecution, taskID string, started bool) (*agentExecution, *oomRetry, error) {
	retry, err := automaticOOMRetry(run, started)
	if err != nil || retry != nil || run == nil || run.Dispatch == nil || started || run.State != "failed" {
		return run, retry, err
	}
	previous, err := lastStartedTaskTurn(q, &taskID, &run.SessionID)
	if err != nil {
		return nil, nil, err
	}
	retry, err = automaticOOMRetry(previous, true)
	return previous, retry, err
}
