package main

import (
	"maps"
	"testing"

	"fleet/obs"
)

// Requirement: Linux heartbeats distinguish measured zeros, first samples, gaps and resets.
// Risk: reusing an old baseline across a gap or reset reports activity for the wrong interval.
func TestHeartbeatMemoryActivity(t *testing.T) {
	const (
		first = "no previous sample"
		bad   = "unavailable or invalid counter"
		reset = "counter reset"
	)
	var previous hostMemoryActivity
	for _, beat := range []struct {
		name, vmstat, pressure string
		want                   map[string]string
	}{
		{"first", "pswpin 9007199254740992\npswpout 20", "some avg10=0.00 total=1000\nfull avg10=0.00 total=90",
			map[string]string{"missing.swap_in_pages": first, "missing.swap_out_pages": first, "missing.memory_stall_some_us": first, "missing.memory_stall_full_us": first}},
		{"activity", "pswpout 21\npgpgin 100\npswpin 9007199254740995", "full avg60=0.01 total=124584\nsome avg10=0.02 total=126169",
			map[string]string{"fleet.swap_in_pages": "3", "fleet.swap_out_pages": "1", "fleet.memory_stall_some_us": "125169", "fleet.memory_stall_full_us": "124494"}},
		{"partial and reset", "pswpin -1\npswpout 2", "some total=126169\nfull avg10=0.00",
			map[string]string{"missing.swap_in_pages": bad, "missing.swap_out_pages": reset, "fleet.memory_stall_some_us": "0", "missing.memory_stall_full_us": bad}},
		{"recovery", "pswpin 9007199254741000\npswpout 2", "some total=1\nfull total=124590",
			map[string]string{"missing.swap_in_pages": first, "fleet.swap_out_pages": "0", "missing.memory_stall_some_us": reset, "missing.memory_stall_full_us": first}},
		{"file unavailable", "", "some total=2\nfull total=124591",
			map[string]string{"missing.swap_in_pages": bad, "missing.swap_out_pages": bad, "fleet.memory_stall_some_us": "1", "fleet.memory_stall_full_us": "1"}},
		{"malformed and duplicate", "pswpin 18446744073709551616\npswpout 4\npswpout 5", "some total=1.5\nfull total=4 total=5",
			map[string]string{"missing.swap_in_pages": bad, "missing.swap_out_pages": bad, "missing.memory_stall_some_us": bad, "missing.memory_stall_full_us": bad}},
	} {
		t.Run(beat.name, func(t *testing.T) {
			var hb obs.Span
			previous.record(&hb, beat.vmstat, beat.pressure)
			if !maps.Equal(hb.Attrs, beat.want) {
				t.Fatalf("attrs = %v, want %v", hb.Attrs, beat.want)
			}
		})
	}
}
