package main

import (
	"testing"
)

func TestWorkStallCause(t *testing.T) {
	for _, c := range []struct {
		kind, observation, host, wait, want string
		placed, refused, capacity, defect   bool
	}{
		{"preparing", "preparing", "", "placement", "start_refused", true, true, false, false}, {"preparing", "preparing", "", "placement", "start_pending", false, false, false, false},
		// Full or busy hosts, spent quota, a pause or an update drain are a fleet at its limit: a wait for capacity, never a
		// refusal (OR-56). Without a host fault recorded, a start placement ran for is not refused either.
		{"preparing", "preparing", "", "placement", "start_capacity", true, false, true, false}, {"preparing", "preparing", "", "placement", "start_capacity", true, true, true, false},
		{"preparing", "preparing", "", "placement", "start_capacity", true, false, false, false},
		{"preparing", "preparing", "mac", "placement", "start_handout", true, true, true, false},
		{"preparing", "preparing", "mac", "placement", "start_handout", true, false, false, false},
		// A gate before placement is named for what it waits on, never a host refusal, even with an appended refusal text.
		{"preparing", "preparing", "", "permission", "start_permission", true, true, true, false}, {"preparing", "preparing", "", "auth", "start_access", true, true, false, false},
		{"waiting", "waiting", "mac", "", "run_waiting", false, false, false, false}, {"host_offline", "host_offline", "mac", "", "host_offline", false, false, false, false},
		{"idle", "", "", "", "idle", false, false, false, false}, {"delivery_proof", "", "", "", "delivery_proof", false, false, false, false}, {"made_up", "", "", "", "other", false, false, false, false},
		// A placement defect is a fault even when no host is named (no route at all): refused, never a prerequisite or
		// capacity wait (T-FLT-1233 review 3 finding 2). A host taking the start still hands it out.
		{"preparing", "preparing", "", "placement", "start_refused", false, false, false, true},
		{"preparing", "preparing", "", "placement", "start_refused", true, false, true, true},
		{"preparing", "preparing", "mac", "placement", "start_handout", true, false, false, true},
	} {
		if got := workStallCause(c.kind, c.observation, c.host, c.wait, c.placed, c.refused, c.capacity, c.defect); got != c.want {
			t.Errorf("%+v: got %s", c, got)
		}
	}
}

func TestRefusingHosts(t *testing.T) {
	a := map[string]string{"mac": "Overloaded: load 13", "windows": "Overloaded: disk", "pds": "no Claude"}
	b := map[string]string{"mac": "Overloaded: load 13", "windows": "Overloaded: disk"}
	got := refusingHosts([]map[string]string{a, b})
	if len(got) != 2 || got["mac"] != "Overloaded: load 13" || got["windows"] != "Overloaded: disk" {
		t.Fatalf("hosts listed in every wait: %v", got)
	}
	// A start with no host list (gated before placement) is not refused by a named host.
	if got := refusingHosts([]map[string]string{a, nil}); len(got) != 0 {
		t.Fatalf("a start without a host list clears the state: %v", got)
	}
	if got := refusingHosts(nil); len(got) != 0 {
		t.Fatalf("no waiting start, no refusing host: %v", got)
	}
	// The sole eligible host refusing the only start is recorded even when the summary names it (no appendix).
	one := hostRefusalMap([]*candidate{{Host: "mac", Skipped: "mac is overloaded (free disk 12.0 GB (0.6%))", Cause: "host:mac:overloaded"}})
	if got := refusingHosts([]map[string]string{one}); got["mac"] == "" {
		t.Fatalf("summary-only refusal lost: %v", got)
	}
}

// A host that is full, at its limit, out of quota or budget, or paused works as intended: placement skips it, but it
// never refuses starts (T-FLT-1233 review: a saturated fleet read red "Refuses starts"). Only host faults are recorded.
func TestHostRefusalMapSkipsCapacity(t *testing.T) {
	got := hostRefusalMap([]*candidate{
		{Host: "mac", Skipped: "mac is at concurrency limit (8/8 active)", Cause: "host:mac:concurrency"},
		{Host: "pds", Skipped: "Subscription fleet-primary quota: resets 15:10", Cause: "subscription:s1:limit"},
		{Host: "pds", Skipped: "Budget reached", Cause: "budget:b1:reached"},
		{Host: "win", Skipped: "win is Paused", Cause: "host:win:paused"},
		{Host: "upd", Skipped: "upd is updating to v2", Cause: "host:upd:updating"},
		// A host busy with its own runs (CPU load, memory reserved for them, a stale reading at its limit) is not at fault.
		{Host: "cpu", Skipped: "cpu is overloaded (load 13.20 on 12 cores)", Cause: "host:cpu:overloaded"},
		{Host: "ram", Skipped: "ram is overloaded (free memory 9.00 GiB minus 6.00 GiB reserved for assigned runs and 2.00 GiB for this run leaves 1.00 GiB, below the 3.20 GiB free-memory floor)", Cause: "host:ram:overloaded"},
		{Host: "old", Skipped: "old observation is stale and its concurrency limit is reached (4/4 active)", Cause: "host:old:overloaded"},
		{Host: "lin", Skipped: "lin is overloaded (free disk 12.0 GB (0.6%))", Cause: "host:lin:overloaded"},
		{Host: "lin", Skipped: "lin is at concurrency limit (4/4 active)", Cause: "host:lin:concurrency"},
		{Host: "off", Skipped: "off is offline", Cause: "host:off:offline"},
		// A host not eligible for this run (an intended setting), a readiness verification or a sandbox measurement in
		// progress is no fault either; an unreported memory reading and a missing tool are.
		{Host: "mac", Skipped: "Fleet Design requires a Linux executor", Cause: "host:mac:design-platform"},
		{Host: "mac", Skipped: "mac has no checkout path", Cause: "host:mac:path-missing"},
		{Host: "ver", Skipped: "Waiting for project readiness verification on ver", Cause: "host:ver:preparation"},
		{Host: "ag", Skipped: "sandbox write: measuring since 10:00", Cause: antigravitySandboxMeasuringCause("ag")},
		{Host: "mem", Skipped: "mem cannot check memory reservations (free memory is unknown)", Cause: "host:mem:overloaded"},
	})
	if len(got) != 3 || got["lin"] != "lin is overloaded (free disk 12.0 GB (0.6%))" || got["off"] != "off is offline" || got["mem"] == "" {
		t.Fatalf("only host faults (low disk, offline) are refusals, without capacity skips: %v", got)
	}
	if got := hostRefusalMap([]*candidate{{Host: "mac", Skipped: "mac is at concurrency limit (8/8 active)", Cause: "host:mac:concurrency"}}); got != nil {
		t.Fatalf("a full host records no refusal: %v", got)
	}
}
