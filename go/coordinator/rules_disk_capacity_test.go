package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

const GB = 1e9

func diskRows(total float64, swept uint8, free ...float64) []diskHeartbeat {
	// newest first, five minutes apart
	now := int64(10 * diskHourMs)
	rows := make([]diskHeartbeat, len(free))
	for i, f := range free {
		rows[i] = diskHeartbeat{HostID: "h", TraceID: "t", Source: "v", At: now - int64(i)*5*60_000, Free: f, Total: total, Swept: swept}
	}
	return rows
}

func TestDiskCapacityLevels(t *testing.T) {
	now := int64(10 * diskHourMs)
	for _, c := range []struct {
		name         string
		total, free  float64
		swept        uint8
		level        contract.HostDiskCapacityLevel
		finding      bool
		textContains string
	}{
		{"40 GB free on 500 GB warns after the sweep", 500 * GB, 40 * GB, 1, contract.HostDiskCapacityLevelWarning, true, "running low"},
		{"25 GB free is placement refused", 500 * GB, 25 * GB, 1, contract.HostDiskCapacityLevelFailure, true, "Placement refused for disk"},
		{"40 GB free on 1 TB is already below the 5% floor", 1000 * GB, 40 * GB, 1, contract.HostDiskCapacityLevelFailure, true, "Placement refused for disk"},
		{"refused before the sweep finished opens nothing", 500 * GB, 25 * GB, 0, contract.HostDiskCapacityLevelFailure, false, ""},
		{"warning before the sweep finished opens nothing", 500 * GB, 40 * GB, 0, contract.HostDiskCapacityLevelWarning, false, ""},
		{"exactly at the floor is placement refused", 500 * GB, 30 * GB, 1, contract.HostDiskCapacityLevelFailure, true, "Placement refused for disk"},
		{"recovered sweep opens nothing", 500 * GB, 150 * GB, 0, "", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			readings, findings := diskCapacityByHost(diskRows(c.total, c.swept, c.free), now)
			r := readings["h"]
			if c.level == "" && r.Warning != nil || c.level != "" && (r.Warning == nil || *r.Warning != c.level) {
				t.Fatalf("level = %v, want %q", r.Warning, c.level)
			}
			if (len(findings) == 1) != c.finding {
				t.Fatalf("findings = %v", findings)
			}
			if c.finding && !strings.Contains(*findings[0].Text, c.textContains) {
				t.Fatalf("text = %q", *findings[0].Text)
			}
		})
	}
}

func TestDiskCapacityForecastIsTimeToRefusal(t *testing.T) {
	now := int64(10 * diskHourMs)
	// 100 GB free an hour ago, 80 GB now on 500 GB (floor 30 GB): 20 GB/h, 50 GB above the floor = 2.5 h.
	rows := []diskHeartbeat{
		{HostID: "h", TraceID: "n", Source: "v", At: now, Free: 80 * GB, Total: 500 * GB, Swept: 1},
		{HostID: "h", TraceID: "b", Source: "v", At: now - diskHourMs, Free: 100 * GB, Total: 500 * GB},
	}
	readings, findings := diskCapacityByHost(rows, now)
	r := readings["h"]
	if r.HoursToRefusal == nil || *r.HoursToRefusal < 2.49 || *r.HoursToRefusal > 2.51 {
		t.Fatalf("hours to refusal = %v", r.HoursToRefusal)
	}
	if r.TotalBytes == nil || *r.TotalBytes != 500*GB || *r.RefusalFloorBytes != 30*GB {
		t.Fatalf("total/floor = %v/%v", r.TotalBytes, r.RefusalFloorBytes)
	}
	if r.Warning == nil || *r.Warning != contract.HostDiskCapacityLevelWarning || len(findings) != 0 {
		t.Fatalf("warning = %v findings = %v", r.Warning, findings)
	}
}

func TestDiskGrowthCountsOther(t *testing.T) {
	ev := func(other float64) contract.DiskGrowthEvidence {
		var e contract.DiskGrowthEvidence
		e.Baseline.Values = map[string]float64{"sessions_worktree": 10 * GB, "other": 100 * GB}
		e.Current.Values = map[string]float64{"sessions_worktree": 10 * GB, "other": other}
		return e
	}
	if _, ok := diskGrowthFinding("h", ev(458*GB)); !ok {
		t.Fatal("358 GB of growth in other must trigger disk-growth")
	}
	if _, ok := diskGrowthFinding("h", ev(101*GB)); ok {
		t.Fatal("small growth must not trigger")
	}
}

func TestDiskGrowthIgnoresUnknownOther(t *testing.T) {
	var e contract.DiskGrowthEvidence
	e.Baseline.Values = map[string]float64{"sessions_worktree": 10 * GB}
	e.Current.Values = map[string]float64{"sessions_worktree": 10 * GB, "other": 100 * GB}
	if _, ok := diskGrowthFinding("h", e); ok {
		t.Fatal("a first other reading must not read as growth")
	}
}

func TestHoldDiskProblemWhenFloorUnknown(t *testing.T) {
	r := contract.HostDiskCapacity{BurnBytesPerHour: ptr(1.0), FreeBytes: 25 * GB}
	if holdDiskCapacityProblem("problem:host:h:disk-capacity", map[string]bool{"h": true}, map[string]contract.HostDiskCapacity{"h": r}) == nil {
		t.Fatal("an open problem must not clear while the floor is unknown")
	}
}

func TestHoldDiskProblemWhileSweepPending(t *testing.T) {
	total := 500 * GB
	for free, hold := range map[float64]bool{40 * GB: true, 150 * GB: false} {
		r := contract.HostDiskCapacity{BurnBytesPerHour: ptr(1.0), FreeBytes: free, TotalBytes: &total, RefusalFloorBytes: ptr(30 * GB)}
		got := holdDiskCapacityProblem("problem:host:h:disk-capacity", map[string]bool{"h": true}, map[string]contract.HostDiskCapacity{"h": r})
		if (got != nil) != hold {
			t.Fatalf("free %v: hold = %v, want %v", free, got != nil, hold)
		}
	}
}
