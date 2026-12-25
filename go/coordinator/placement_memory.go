package main

import (
	"fmt"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

const placementMemoryPercentile = 0.90

var placementMemoryHistoryDays = int(envInt64("FLEET_PLACEMENT_MEMORY_HISTORY_DAYS", 30))

type placementProfile struct{ project, profile string }

type placementMemory struct {
	estimates map[placementProfile]db.DispMemoryEstimatesRow
	projects  []string
	assigned  map[string][]db.DispAssignedMemoryRunsRow
}

func (m *placementMemory) load(q *Request) error {
	rows, err := q.db().DispMemoryEstimates(q.ctx(), db.DispMemoryEstimatesParams{
		Since:      pgtype.Timestamptz{Time: time.Now().UTC().AddDate(0, 0, -placementMemoryHistoryDays), Valid: true},
		Percentile: placementMemoryPercentile,
	})
	if err != nil {
		return err
	}
	m.estimates = make(map[placementProfile]db.DispMemoryEstimatesRow, len(rows))
	m.projects = make([]string, 0, len(rows))
	for _, row := range rows {
		m.estimates[placementProfile{row.ProjectID, row.ProfileID}] = row
		if row.ProfileID == "" {
			m.projects = append(m.projects, row.ProjectID)
		}
	}
	return m.refreshAssigned(q)
}

func (m *placementMemory) refreshAssigned(q *Request) error {
	if len(m.projects) == 0 {
		return nil
	}
	rows, err := q.db().DispAssignedMemoryRuns(q.ctx(), m.projects)
	if err != nil {
		return err
	}
	m.assigned = make(map[string][]db.DispAssignedMemoryRunsRow)
	for _, row := range rows {
		m.assigned[row.HostID] = append(m.assigned[row.HostID], row)
	}
	return nil
}

// estimate is the figure of the run's own profile in its project; a profile without measurements takes the project's.
func (m *placementMemory) estimate(project, profile string) db.DispMemoryEstimatesRow {
	if row, ok := m.estimates[placementProfile{project, profile}]; ok {
		return row
	}
	return m.estimates[placementProfile{project: project}]
}

func (m *placementMemory) reserved(host string, observedAt int64, project, profile string) (assigned, candidate float64) {
	for _, run := range m.assigned[host] {
		estimate := m.estimate(run.ProjectID, run.ProfileID)
		if run.StartedAt == nil || observedAt == 0 || observedAt-run.StartedAt.UnixMilli() < estimate.NearPeakMs {
			assigned += float64(estimate.PeakBytes)
		}
	}
	return assigned, float64(m.estimate(project, profile).PeakBytes)
}

// wait applies the reservation gate to every placement route. Pinned and
// default scripts bypass general pressure checks under their existing policy.
func (m *placementMemory) wait(host string, load *hostLoadObservation, now int64, project, profile string, active, slots int64, checkPressure bool) string {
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
	assigned, candidate := m.reserved(host, load.memorySampleAt(now), project, profile)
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
	if !hasMemory && assigned+candidate > 0 {
		return host + " cannot check memory reservations (free memory is unknown)"
	}
	if checkPressure {
		return hostOverloadWithMemory(host, load, now, assigned, candidate)
	}
	if hasMemory && assigned+candidate > 0 {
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
