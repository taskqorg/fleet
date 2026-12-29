package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"fleet/contract"
)

const (
	diskCapacityRule = "disk-capacity"
	diskHistoryHours = 24
	diskHourMs       = int64(time.Hour / time.Millisecond)
	diskFreshMs      = int64(3 * time.Minute / time.Millisecond)
)

var (
	// Protected by rulesMu and immutable after publication. Replay the last reading as stale on collection failure.
	diskCapacityReadings map[string]contract.HostDiskCapacity
	diskCapacityReadOK   bool
)

type diskHeartbeat struct {
	HostID, TraceID, Source string
	At                      int64
	Free                    float64
	Total                   float64 // 0: the volume's capacity was not reported
	Swept                   uint8   // 1: the executor's urgent sweep had run in this low-space episode
	Unreadable              uint8
}

// nightlyDisk: what the nightly jobs of the coordinator's own host took from its disk at most, of the nights whose backup
// is kept (readNightlyDisk). That host carries the Fleet database. Startup can identify it before the first backup read.
type nightlyDisk struct {
	host  string
	taken float64 // 0: no kept backup recorded it
	day   string  // the night it comes from
}

var databaseHostDisk atomic.Pointer[nightlyDisk]

// placementDiskFloor: placement refuses new work on the host below these free bytes. The database host keeps what its
// nightly jobs take. As long as that is not known, the floor stays the larger one of the cleanup.
func placementDiskFloor(hostID string, total *float64) (floor float64, ok bool) {
	floor, ok = contract.HostDiskFloor(total)
	switch night := databaseHostDisk.Load(); {
	case !ok || night == nil || night.host == hostID && night.taken <= 0:
		return floor, ok
	case night.host == hostID:
		return max(contract.HostDiskFloorBytes, night.taken), true
	}
	return contract.HostDiskFloorBytes, true
}

// placementDiskRefusal says why placement refuses new work on the host for disk; "" when it does not.
func placementDiskRefusal(hostID string, free, total *float64) string {
	floor, ok := placementDiskFloor(hostID, total)
	if !ok || free == nil || !(*free >= 0) || *free > *total || *free >= floor {
		return ""
	}
	return fmt.Sprintf("free disk %.1f GB, below the %.1f GB floor for new work%s", *free/1e9, floor/1e9, floorNight(hostID, floor))
}

// floorNight names the night that sets the host's floor.
func floorNight(hostID string, floor float64) string {
	if night := databaseHostDisk.Load(); night != nil && night.host == hostID && night.taken == floor {
		return ", which the backup of " + night.day + " took"
	}
	return ""
}

// diskLevel: the warning level of free bytes on a host's volume. Critical is the placement refusal (placementDiskFloor),
// warning is free space near that floor: below twice it, and only below the reserve that the executor's cleanup should
// have restored (contract.HostDiskReserve). Unknown capacity has no level.
func diskLevel(hostID string, free float64, total *float64) *contract.HostDiskCapacityLevel {
	floor, ok := placementDiskFloor(hostID, total)
	switch {
	case !ok:
		return nil
	case free <= floor:
		return ptr(contract.HostDiskCapacityLevelFailure)
	case free < contract.HostDiskReserveFactor*floor && contract.HostDiskReclaim(&free, total):
		return ptr(contract.HostDiskCapacityLevelWarning)
	}
	return nil
}

// diskCapacityByHost consumes ordered samples, newest first per host. Hourly points cover the 24 hours up to now.
// The nearest sample to one hour earlier supplies the rate only if it is within 15 minutes of that target.
func diskCapacityByHost(rows []diskHeartbeat, now int64) (map[string]contract.HostDiskCapacity, []contract.Finding) {
	readings := make(map[string]contract.HostDiskCapacity)
	var findings []contract.Finding
	for len(rows) > 0 {
		host := rows[0].HostID
		comparable := rows[0].Unreadable == 0
		reading := contract.HostDiskCapacity{Stale: !comparable, Points: make([]contract.HostDiskCapacityPoint, diskHistoryHours)}
		var current, baseline diskHeartbeat
		best := diskHourMs/4 + 1
		for len(rows) > 0 && rows[0].HostID == host {
			point := rows[0]
			rows = rows[1:]
			if point.Unreadable != 0 {
				comparable = false
				continue
			}
			if current.At == 0 {
				current = point
				reading.At, reading.FreeBytes, reading.TraceId = current.At, current.Free, &current.TraceID
				if floor, ok := placementDiskFloor(host, &current.Total); ok {
					reading.TotalBytes, reading.RefusalFloorBytes = ptr(current.Total), ptr(floor)
				}
				reading.Stale = reading.Stale || now-current.At >= diskFreshMs
				comparable = comparable && current.Source != ""
			}
			bucket := diskHistoryHours - 1 - int((now-point.At)/diskHourMs)
			if reading.Points[bucket].FreeBytes == nil {
				reading.Points[bucket].FreeBytes = ptr(point.Free)
			}
			comparable = comparable && point.Source == current.Source
			if !comparable {
				continue
			}
			delta := current.At - point.At - diskHourMs
			if delta < 0 {
				delta = -delta
			}
			if delta < best {
				baseline, best = point, delta
			}
		}
		if current.At == 0 {
			continue
		}
		if !reading.Stale {
			if baseline.At != 0 {
				rate := (baseline.Free - current.Free) * float64(diskHourMs) / float64(current.At-baseline.At)
				if !math.IsInf(rate, 0) {
					reading.BurnBytesPerHour = ptr(rate)
					reading.BaselineTraceId = ptr(baseline.TraceID)
					if reading.RefusalFloorBytes != nil && rate > 0 {
						// time until placement refuses the host, not until the disk is full
						if hours := max(current.Free-*reading.RefusalFloorBytes, 0) / rate; !math.IsInf(hours, 0) {
							reading.HoursToRefusal = ptr(hours)
						}
					}
				}
			}
			if reading.RefusalFloorBytes != nil && current.Free <= *reading.RefusalFloorBytes {
				reading.HoursToRefusal = ptr(0.0)
			}
			if f, ok := diskCapacityFinding(&reading, current); ok {
				findings = append(findings, f)
			}
		}
		readings[current.HostID] = reading
	}
	return readings, findings
}

// diskCapacityFinding sets the reading's level and returns the finding that opens a Problem. The Problem waits for the
// evidence that the urgent sweep finished and the level still holds; a recovered volume opens none. Only the free space
// counts: one hour's change is a reading on the host's page, not a forecast that raises a level.
func diskCapacityFinding(r *contract.HostDiskCapacity, current diskHeartbeat) (contract.Finding, bool) {
	title := "Disk space running low"
	level := diskLevel(current.HostID, current.Free, r.TotalBytes)
	if level == nil {
		return contract.Finding{}, false
	}
	r.Warning = level
	if *level == contract.HostDiskCapacityLevelFailure {
		title = "Placement refused for disk"
	}
	if current.Swept == 0 || !contract.HostDiskReclaim(&current.Free, r.TotalBytes) {
		// Until the executor's urgent sweep has finished (it starts below the reserve), self-healing may still free space; a
		// volume back at the reserve healed, though its reading can still carry the sweep's marker.
		return contract.Finding{}, false
	}
	f := contract.Finding{Rule: diskCapacityRule, Subject: current.HostID, HostId: ptr(current.HostID),
		Cause: "problem:host:" + current.HostID + ":" + diskCapacityRule, Value: current.Free, Exemplars: []string{current.TraceID}}
	message := fmt.Sprintf("%s on %s. The Fleet data volume has %.3g GB available", title, current.HostID, current.Free/1e9)
	if r.RefusalFloorBytes != nil {
		message += fmt.Sprintf("; placement refuses a host below %.3g GB%s", *r.RefusalFloorBytes/1e9, floorNight(current.HostID, *r.RefusalFloorBytes))
	}
	text(&f, message+".")
	return f, true
}

// diskHolders says what holds a host's volume by its latest inventory: Fleet's three largest folders, and the used bytes
// outside the folders that Fleet measures.
func diskHolders(d contract.HostDisk) string {
	if d.Other == nil || d.Total == nil {
		return ""
	}
	type folder struct {
		name  string
		bytes *float64
	}
	folders := []folder{{"journal", d.Journal}, {"session worktrees", d.SessionsWorktree}, {"other session files", d.SessionsOther},
		{"project caches", d.ProjectGoCache}, {"releases", d.Releases}, {"harnesses", d.Harnesses}, {"release candidates", d.Candidates},
		{"run temp files", d.RunTmp}, {"own files in /tmp", d.TmpOwned}, {"spool", d.Spool}}
	folders = slices.DeleteFunc(folders, func(f folder) bool { return f.bytes == nil })
	slices.SortFunc(folders, func(a, b folder) int { return cmp.Compare(*b.bytes, *a.bytes) })
	var largest []string
	for _, f := range folders[:min(3, len(folders))] {
		largest = append(largest, fmt.Sprintf("%s %.1f GB", f.name, *f.bytes/1e9))
	}
	return fmt.Sprintf("By the last inventory Fleet's largest folders are %s; %.0f of %.0f GB are outside the folders that Fleet measures.",
		strings.Join(largest, ", "), *d.Other/1e9, *d.Total/1e9)
}

// An absent finding is a clean pass only when the host's current bytes were observed.
func holdDiskCapacityProblem(cause string, active map[string]bool, readings map[string]contract.HostDiskCapacity) *Problem {
	host, ok := strings.CutPrefix(cause, "problem:host:")
	if !ok {
		return nil
	}
	host, ok = strings.CutSuffix(host, ":"+diskCapacityRule)
	if !ok || !active[host] {
		return nil
	}
	r, found := readings[host]
	if found && !r.Stale {
		return nil
	}
	return &Problem{Cause: cause, Text: fmt.Sprintf("Disk capacity on %s. Current free space is unavailable.", host), Rule: diskCapacityRule, Data: ruleProblemData{HostID: &host}}
}

func addHostDiskCapacity(reply *contract.HostsListReply) {
	rulesMu.Lock()
	readings, ok := diskCapacityReadings, diskCapacityReadOK
	rulesMu.Unlock()
	for i := range reply.Hosts {
		h := &reply.Hosts[i]
		r, found := readings[h.Id]
		if h.RemovedAt != nil || !found {
			continue
		}
		if !ok || reply.ServerNow-r.At >= diskFreshMs {
			r.Stale, r.BurnBytesPerHour, r.HoursToRefusal, r.Warning = true, nil, nil, nil
			r.BaselineTraceId = nil
		}
		h.DiskCapacity = &r
	}
}

// diskBudgetWait uses the placement floor directly while the ClickHouse reading catches up.
func (k *dispatchContext) diskBudgetWait(host string, now int64) (out []hostRefusal) {
	if load := k.loads[host]; usableHostLoad(load, now) && (load.DiskSampleAt == 0 || now-load.DiskSampleAt < hostLoadStaleMs) {
		if reason := placementDiskRefusal(host, load.DiskFree, load.DiskTotal); reason != "" {
			floor, _ := placementDiskFloor(host, load.DiskTotal)
			out = append(out, hostRefusal{Check: "disk", Text: reason, Value: load.DiskFree, Limit: &floor})
		}
	}
	rulesMu.Lock()
	capacity, known := diskCapacityReadings[host]
	current := diskCapacityReadOK
	rulesMu.Unlock()
	if current && known && !capacity.Stale && now-capacity.At < diskFreshMs && capacity.Warning != nil && *capacity.Warning == contract.HostDiskCapacityLevelFailure {
		out = append(out, hostRefusal{Check: "disk headroom", Text: "Critical physical disk headroom on " + host})
	}
	h, inv := k.hosts[host], k.diskInventory[host]
	if h.Platform == string(contract.PlatformLinux) && h.FleetMaxBytes != nil && inv.freshAllocation(now) && *inv.AllocatedBytes >= *h.FleetMaxBytes {
		held, budget := float64(*inv.AllocatedBytes), float64(*h.FleetMaxBytes)
		out = append(out, hostRefusal{Check: "disk budget", Text: fmt.Sprintf("%s Fleet disk footprint %.3g GB reached its %.3g GB budget", host, held/1e9, budget/1e9), Value: &held, Limit: &budget})
	}
	return out
}

func (s *inventorySummary) freshAllocation(now int64) bool {
	return s != nil && s.AllocatedBytes != nil && s.freshInventory(now)
}

func (s *inventorySummary) freshInventory(now int64) bool {
	// The periodic scan is hourly. Allow one additional interval for the next scan to finish.
	return s.At > 0 && int64(s.At) <= now && now-int64(s.At) < (2*time.Hour).Milliseconds()
}
