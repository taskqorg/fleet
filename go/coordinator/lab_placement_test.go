package main

import (
	"testing"
)

// A candidate list where every skip needs a changed setting refuses; a passing cause (offline, an update, a limit)
// keeps the work waiting.
func TestSettingsRefuse(t *testing.T) {
	roots := &candidate{Host: "owner-mac", Skipped: "checkout outside FLEET_PROJECT_ROOTS", Cause: "host:owner-mac:roots:dam"}
	forge := &candidate{Host: "windows", Skipped: "project forge connection unavailable", Cause: "host:windows:forge"}
	offline := &candidate{Host: "pds18", Skipped: "pds18 is offline", Cause: "host:pds18:offline"}
	if !settingsRefuse([]*candidate{roots, forge}) || !settingsRefuse(nil) {
		t.Fatal("settings-only skips must refuse")
	}
	if settingsRefuse([]*candidate{roots, offline}) || settingsRefuse([]*candidate{roots, {Host: "x"}}) {
		t.Fatal("a passing cause or a usable candidate must not refuse")
	}
}

// Requirement: a run pinned to a host with no subscription of its harness bound there fails with that reason.
// Risk: placement skips it on every pass and it waits in preparing for days (two reviewer runs pinned to pds18-native,
// 2026-11-27); a subscription that exists and is at its limit, or a run without a pin, must keep waiting.
func TestPinnedHostLacks(t *testing.T) {
	run := func(host string) *dispatchExecution {
		return &dispatchExecution{Dispatch: &dispatchSpec{Harness: "claude", Host: strPtr(host)}}
	}
	none := &candidate{Host: "pds18-native", Skipped: "no claude subscription of site-agents is bound to pds18-native (claude-owner on windows)", Cause: "host:pds18-native:subscription:claude"}
	limit := &candidate{Host: "pds18-native", Skipped: "claude-owner is over its weekly limit", Cause: "subscription:s1:limit"}
	if !pinnedHostLacks(run("pds18-native"), []*candidate{none}) {
		t.Fatal("a pinned host without the subscription must fail the run")
	}
	if pinnedHostLacks(run("pds18-native"), []*candidate{limit}) || pinnedHostLacks(run("pds18-native"), []*candidate{none, limit}) ||
		pinnedHostLacks(run(""), []*candidate{none}) || pinnedHostLacks(run("pds18-native"), nil) || pinnedHostLacks(&dispatchExecution{}, []*candidate{none}) {
		t.Fatal("a limit on a bound subscription, a run without a pin or without candidates must keep waiting")
	}
}
