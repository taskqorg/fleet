package main

import (
	"testing"

	"fleet/contract"
)

// A person's time zone is an IANA name or empty; Local (the coordinator's own zone) and junk are refused.
func TestKnownZone(t *testing.T) {
	for tz, want := range map[string]bool{"": true, "Asia/Bangkok": true, "Europe/Nicosia": true, "UTC": true, "Local": false, "Mars/Olympus": false, "../etc/passwd": false} {
		if got := knownZone(tz); got != want {
			t.Errorf("knownZone(%q) = %v, want %v", tz, got, want)
		}
	}
}

// Requirement: T-FLT-845 — setting a non-empty timezone through person_settings_set requires timezoneExplicit: true,
// so stale browser tabs running an older bundle's automatic page-load write cannot overwrite a profile's timezone
// (including site-agents after migration restoration). Clearing with "" remains allowed without the flag.
func TestPersonSettingsTimezoneRequiresExplicit(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()

	// Stale/automatic write without timezoneExplicit is refused and leaves timezone unset.
	if code, _ := e.callJSON(t, "POST", "/api/ops/person_settings_set", doc{"timezone": "Asia/Bangkok"}, h); code != 400 {
		t.Fatalf("implicit timezone write: got status %d, want 400", code)
	}
	var got contract.PersonSettings
	e.opInto(t, "person_settings_get", doc{}, h, &got)
	if got.Timezone != "" {
		t.Fatalf("timezone after refused implicit write = %q, want empty", got.Timezone)
	}

	// Explicit write with timezoneExplicit: true succeeds.
	e.opInto(t, "person_settings_set", doc{"timezone": "Asia/Bangkok", "timezoneExplicit": true}, h, &got)
	if got.Timezone != "Asia/Bangkok" {
		t.Fatalf("timezone after explicit write = %q, want Asia/Bangkok", got.Timezone)
	}

	// Clearing with "" succeeds without timezoneExplicit.
	e.opInto(t, "person_settings_set", doc{"timezone": ""}, h, &got)
	if got.Timezone != "" {
		t.Fatalf("timezone after clear = %q, want empty", got.Timezone)
	}

	// Combined settings write (not the legacy timezone-only auto-save shape) succeeds.
	e.opInto(t, "person_settings_set", doc{"timezone": "UTC", "telegramNotify": doc{"quietHours": doc{}}}, h, &got)
	if got.Timezone != "UTC" {
		t.Fatalf("timezone after combined write = %q, want UTC", got.Timezone)
	}
}
