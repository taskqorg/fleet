package main

import (
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

const placementMemoryPercentile = 0.90

var placementMemoryHistoryDays = int(envInt64("FLEET_PLACEMENT_MEMORY_HISTORY_DAYS", 30))

type placementMemory struct {
	estimates map[string]db.DispMemoryEstimatesRow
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
	m.estimates = make(map[string]db.DispMemoryEstimatesRow, len(rows))
	m.projects = make([]string, 0, len(rows))
	for _, row := range rows {
		m.estimates[row.ProjectID] = row
		m.projects = append(m.projects, row.ProjectID)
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

func (m *placementMemory) reserved(host string, observedAt int64, project string) (assigned, candidate float64) {
	for _, run := range m.assigned[host] {
		estimate := m.estimates[run.ProjectID]
		if run.StartedAt == nil || observedAt == 0 || observedAt-run.StartedAt.UnixMilli() < estimate.NearPeakMs {
			assigned += float64(estimate.PeakBytes)
		}
	}
	return assigned, float64(m.estimates[project].PeakBytes)
}

func (m *placementMemory) overload(host string, load *hostLoadObservation, now int64, project string) string {
	if !usableHostLoad(load, now) {
		return ""
	}
	assigned, candidate := m.reserved(host, load.memorySampleAt(now), project)
	return hostOverloadWithMemory(host, load, now, assigned, candidate)
}

func (m *placementMemory) scriptWait(host string, load *hostLoadObservation, now int64, project string) scriptPlacementWait {
	if usableHostLoad(load, now) {
		assigned, candidate := m.reserved(host, load.memorySampleAt(now), project)
		if reason := hostMemoryReservation(load, assigned, candidate); reason != "" {
			return scriptPlacementWait(host + " is overloaded (" + reason + ")")
		}
	}
	return ""
}

func (load *hostLoadObservation) memorySampleAt(now int64) int64 {
	if load.MemTimeUncertain || now-load.MemSampleAt >= hostLoadStaleMs {
		return 0
	}
	return load.MemSampleAt
}
