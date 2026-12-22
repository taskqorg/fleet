package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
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

func TestHostMemoryReadingKeepsAcquisitionTime(t *testing.T) {
	a := &App{}
	const host = "memory-host"
	const now = 10000
	load := &contract.HostLoad{MemSampleAt: ptr(int64(now + 1000)), MemFree: ptr(15.0), MemTotal: ptr(30.0)}
	a.recordHostLoad(host, hostLoadFromContract(load, now), false)
	a.recordHostLoad(host, hostLoadFromContract(load, now+2000), false)
	got := a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != now+1000 || got.memorySampleAt(now+2000) != 0 {
		t.Fatalf("a repeat made the future-dated sample usable: %+v", got)
	}
	// A heartbeat between the poll's first receipt and its claimed acquisition time
	// must not erase uncertainty when the cached sample repeats.
	hb := &obs.Span{Start: time.UnixMilli(now + 200).UTC().Format(obs.TimeFormat),
		MemFree: ptr(2.0), Attrs: map[string]string{"fleet.mem_total": "30", "fleet.mem_sample_at": "10500"}}
	a.recordHostLoad(host, spanHostLoad(hb, now+2100), true)
	if got := a.effectiveHostLoad(host, nil); got.memorySampleAt(now+2100) != now+500 {
		t.Fatalf("the intervening heartbeat did not replace the uncertain memory reading: %+v", got)
	}
	a.recordHostLoad(host, hostLoadFromContract(load, now+2200), false)
	got = a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != now+1000 || got.memorySampleAt(now+2200) != 0 {
		t.Fatalf("an intervening heartbeat made the future-dated poll usable: %+v", got)
	}
	// The span starts before the cached poll's timestamp, but measures memory after it.
	hb.Attrs["fleet.mem_sample_at"] = "11500"
	a.recordHostLoad(host, spanHostLoad(hb, now+2300), true)
	a.recordHostLoad(host, hostLoadFromContract(load, now+2400), false)
	got = a.effectiveHostLoad(host, nil)
	if got.memorySampleAt(now+2400) != now+1500 || got.MemFree == nil || *got.MemFree != 2 {
		t.Fatalf("the older poll replaced the heartbeat's memory reading: %+v", got)
	}
	legacy := &contract.HostLoad{MemFree: ptr(1.0), MemTotal: ptr(30.0)}
	a.recordHostLoad(host, hostLoadFromContract(legacy, now+2500), false)
	hb.MemFree = ptr(15.0)
	a.recordHostLoad(host, spanHostLoad(hb, now+2600), true)
	got = a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != 0 || !strings.Contains(hostOverloadReason(host, got, now+2600), "free memory") {
		t.Fatalf("the legacy poll's current pressure was discarded: %+v", got)
	}
	// Retaining the legacy bytes must also retain their original receipt time.
	load.MemSampleAt = ptr(int64(now + 2400))
	a.recordHostLoad(host, hostLoadFromContract(load, now+2800), false)
	hb.Attrs["fleet.mem_sample_at"] = "12600"
	a.recordHostLoad(host, spanHostLoad(hb, now+2900), true)
	got = a.effectiveHostLoad(host, nil)
	if got.MemPressureAt != now+2600 || got.MemFree == nil || *got.MemFree != 15 {
		t.Fatalf("a later poll advanced the retained legacy pressure time: %+v", got)
	}
	// A delayed heartbeat cannot replace current pressure even when the current poll has an uncertain clock.
	receivedAt := int64(now + 2*hostLoadStaleMs)
	load.MemSampleAt = ptr(receivedAt + 1000)
	a.recordHostLoad(host, hostLoadFromContract(load, receivedAt), false)
	a.recordHostLoad(host, spanHostLoad(hb, receivedAt), true)
	got = a.effectiveHostLoad(host, nil)
	if got.MemSampleAt != *load.MemSampleAt || got.MemFree == nil || *got.MemFree != 15 {
		t.Fatalf("the delayed heartbeat replaced the current poll: %+v", got)
	}
}
