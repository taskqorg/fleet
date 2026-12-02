package main

import (
	"fmt"
	"math"
	"strings"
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
	ruleDiskWarnBytes     = envFloat("FLEET_RULE_DISK_CAPACITY_WARN_BYTES", 10e9)
	ruleDiskCriticalBytes = envFloat("FLEET_RULE_DISK_CAPACITY_CRITICAL_BYTES", 2e9)
	ruleDiskWarnHours     = envFloat("FLEET_RULE_DISK_CAPACITY_WARN_HOURS", 24)
	ruleDiskCriticalHours = envFloat("FLEET_RULE_DISK_CAPACITY_CRITICAL_HOURS", 1)

	// Protected by rulesMu and immutable after publication. Replay the last reading as stale on collection failure.
	diskCapacityReadings map[string]contract.HostDiskCapacity
	diskCapacityReadOK   bool
)

type diskHeartbeat struct {
	HostID, TraceID, Source string
	At                      int64
	Free                    float64
}

// diskCapacityByHost consumes ordered samples, newest first per host. Hourly points cover the 24 hours up to now.
// The nearest sample to one hour earlier supplies the rate only if it is within 15 minutes of that target.
func diskCapacityByHost(rows []diskHeartbeat, now int64) (map[string]contract.HostDiskCapacity, []contract.Finding) {
	readings := make(map[string]contract.HostDiskCapacity)
	var findings []contract.Finding
	for len(rows) > 0 {
		current := rows[0]
		reading := contract.HostDiskCapacity{At: current.At, FreeBytes: current.Free,
			TraceId: ptr(current.TraceID),
			Stale:   now-current.At >= diskFreshMs, Points: make([]contract.HostDiskCapacityPoint, diskHistoryHours)}
		var baseline diskHeartbeat
		best := diskHourMs/4 + 1
		comparable := current.Source != ""
		for len(rows) > 0 && rows[0].HostID == current.HostID {
			point := rows[0]
			rows = rows[1:]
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
		if !reading.Stale {
			if baseline.At != 0 {
				rate := (baseline.Free - current.Free) * float64(diskHourMs) / float64(current.At-baseline.At)
				if !math.IsInf(rate, 0) {
					reading.BurnBytesPerHour = ptr(rate)
					reading.BaselineTraceId = ptr(baseline.TraceID)
					if rate > 0 {
						if hours := current.Free / rate; !math.IsInf(hours, 0) {
							reading.HoursToFull = ptr(hours)
						}
					}
				}
			}
			if current.Free == 0 {
				reading.HoursToFull = ptr(0.0)
			}
			if f, ok := diskCapacityFinding(&reading, current, baseline); ok {
				findings = append(findings, f)
			}
		}
		readings[current.HostID] = reading
	}
	return readings, findings
}

func diskCapacityFinding(r *contract.HostDiskCapacity, current, baseline diskHeartbeat) (contract.Finding, bool) {
	title := "Disk space running low"
	switch hours := r.HoursToFull; {
	case r.FreeBytes <= ruleDiskCriticalBytes || hours != nil && *hours <= ruleDiskCriticalHours:
		r.Warning = ptr(contract.HostDiskCapacityLevelFailure)
		title = "Disk space critical"
	case r.FreeBytes <= ruleDiskWarnBytes || hours != nil && *hours <= ruleDiskWarnHours:
		r.Warning = ptr(contract.HostDiskCapacityLevelWarning)
	default:
		return contract.Finding{}, false
	}
	f := contract.Finding{Rule: diskCapacityRule, Subject: current.HostID, HostId: ptr(current.HostID),
		Cause: "problem:host:" + current.HostID + ":" + diskCapacityRule, Value: current.Free, Exemplars: []string{current.TraceID}}
	message := fmt.Sprintf("%s on %s. The Fleet data volume has %.3g GB available.", title, current.HostID, current.Free/1e9)
	if r.HoursToFull != nil && current.Free > 0 {
		message += fmt.Sprintf(" Estimated time to full is %.2g hours at %.3g GB/h.", *r.HoursToFull, *r.BurnBytesPerHour/1e9)
	}
	if baseline.At != 0 {
		f.Baseline = ptr(baseline.Free)
		f.Exemplars = append(f.Exemplars, baseline.TraceID)
	}
	text(&f, message)
	return f, true
}

// An absent finding is a clean pass only when the host's current bytes and depletion rate were both observed.
func holdDiskCapacityProblem(cause string, active map[string]bool, readings map[string]contract.HostDiskCapacity) (bool, *string) {
	host, ok := strings.CutPrefix(cause, "problem:host:")
	if !ok {
		return false, nil
	}
	host, ok = strings.CutSuffix(host, ":"+diskCapacityRule)
	if !ok || !active[host] {
		return false, nil
	}
	r, found := readings[host]
	if !found || r.Stale {
		return true, ptr(fmt.Sprintf("Disk capacity on %s. Current free space and forecast are unavailable.", host))
	}
	if r.BurnBytesPerHour == nil {
		return true, ptr(fmt.Sprintf("Disk capacity on %s. The Fleet data volume has %.3g GB available. Forecast unavailable.", host, r.FreeBytes/1e9))
	}
	return false, nil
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
			r.Stale, r.BurnBytesPerHour, r.HoursToFull, r.Warning = true, nil, nil, nil
			r.BaselineTraceId = nil
		}
		h.DiskCapacity = &r
	}
}
