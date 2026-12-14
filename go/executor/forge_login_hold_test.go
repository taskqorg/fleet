package main

import (
	"testing"

	"fleet/contract"
	"fleet/projectpublisher"
)

// T-FLT-1066: an inconclusive App probe never drops a verified route, however long it lasts; a confirmed refusal does.
func TestForgeLoginHoldKeepsAppRouteThroughUnknown(t *testing.T) {
	appRoutePassed = map[string]bool{}
	const passed, unknown, failed = contract.ReadinessProbeStatePassed, contract.ReadinessProbeStateUnknown, contract.ReadinessProbeStateFailed
	app := projectpublisher.Mode
	if got := forgeLoginHold("k", app, unknown); got != unknown {
		t.Fatalf("never-passed route held: %q", got)
	}
	forgeLoginHold("k", app, passed)
	for i := 0; i < 20; i++ { // well past any clock bound
		if got := forgeLoginHold("k", app, unknown); got != passed {
			t.Fatalf("unknown #%d = %q, want passed", i, got)
		}
	}
	if got := forgeLoginHold("k", app, failed); got != failed {
		t.Fatalf("failed = %q, want failed", got)
	}
	// A refusal ends the hold: the next timeout must not restore the route.
	if got := forgeLoginHold("k", app, unknown); got != unknown {
		t.Fatalf("unknown after a refusal = %q, want unknown", got)
	}
	if got := forgeLoginHold("g", "github", unknown); got != unknown {
		t.Fatalf("other provider held: %q", got)
	}
}

func TestAppProbeState(t *testing.T) {
	for _, tt := range []struct {
		name string
		r    projectpublisher.Readiness
		want contract.ReadinessProbeState
	}{
		{"ready", projectpublisher.Readiness{Ready: true}, contract.ReadinessProbeStatePassed},
		{"unreachable", projectpublisher.Readiness{Reason: "publisher-service-unavailable"}, contract.ReadinessProbeStateUnknown},
		{"no answer", projectpublisher.Readiness{}, contract.ReadinessProbeStateUnknown},
		{"installation refused", projectpublisher.Readiness{Reason: "publisher-installation-binding-unverified"}, contract.ReadinessProbeStateFailed},
		{"repository access lost", projectpublisher.Readiness{Reason: "publisher-repository-scope-unverified"}, contract.ReadinessProbeStateFailed},
		{"provider identity check inconclusive", projectpublisher.Readiness{Reason: "publisher-app-identity-unverified"}, contract.ReadinessProbeStateUnknown},
	} {
		if got := appProbeState(tt.r); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
