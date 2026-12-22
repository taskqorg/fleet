package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// Both thresholds are checked. Missing and stale disk observations cannot
// assert pressure, and a known zero is full.
func TestHostOverloadAfterDiskSweep(t *testing.T) {
	for _, tc := range []struct {
		free, total *float64
		want        bool
	}{
		{ptr(29e9), ptr(100e9), true},
		{ptr(35e9), ptr(1000e9), true},
		{ptr(0.0), ptr(100e9), true},
		{ptr(30e9), ptr(600e9), false},
		{nil, ptr(100e9), false},
	} {
		load := hostLoadFromContract(&contract.HostLoad{DiskFree: tc.free, DiskTotal: tc.total}, 1000)
		if got := strings.Contains(hostOverloadReason("fixture", load, 1000), "free disk"); got != tc.want {
			t.Fatalf("post-sweep reason=%v, want %v", got, tc.want)
		}
		if got := hostOverloadReason("fixture", load, 1000+hostLoadStaleMs); got != "" {
			t.Fatalf("stale disk reading prevented placement: %q", got)
		}
	}
}
