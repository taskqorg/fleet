package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

func testPlacementLoad() *contract.HostLoad {
	const gib = 1 << 30
	return &contract.HostLoad{MemTotal: ptr(30.0 * gib), MemFree: ptr(15.0 * gib)}
}

func TestStalePlacementRequiresMemoryAndSlotRoom(t *testing.T) {
	const host = "memory-host"
	const now, gib = int64(2 * hostLoadStaleMs), 1 << 30
	stale := hostLoadFromContract(&contract.HostLoad{MemFree: ptr(4.0 * gib), MemTotal: ptr(30.0 * gib)}, now-hostLoadStaleMs)
	noMemory := hostLoadFromContract(&contract.HostLoad{Cpus: ptr(int64(24))}, now-hostLoadStaleMs)
	consumerOnly := hostLoadFromContract(&contract.HostLoad{TopCpu: []contract.HostCPUConsumer{{Command: "fixture"}}}, now)
	noHeadroom := *stale
	noHeadroom.MemFree = ptr(0.0)
	for _, tc := range []struct {
		name          string
		load          *hostLoadObservation
		active, slots int64
		want          string
	}{
		{"first observation", nil, 0, 24, "waiting for its first load observation"},
		{"consumer diagnostics only", consumerOnly, 0, 24, "waiting for its first load observation"},
		{"stale with capacity", stale, 1, 24, ""},
		{"missing cap", stale, 0, 0, "observation is stale and its concurrency limit is unknown"},
		{"full cap", stale, 24, 24, "observation is stale and its concurrency limit is reached"},
		{"missing memory", noMemory, 0, 24, "observation is stale and free memory is unknown"},
		{"below floor without estimates", &noHeadroom, 0, 24, "below the 1.50 GiB free-memory floor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := placementMemory{}
			for _, checkPressure := range []bool{true, false} {
				got := memory.wait(host, tc.load, now, "", tc.active, tc.slots, checkPressure)
				if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
					t.Fatalf("checkPressure=%v: got %q, want %q", checkPressure, got, tc.want)
				}
			}
		})
	}
}
