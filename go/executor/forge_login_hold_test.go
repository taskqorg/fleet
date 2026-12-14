package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

// T-FLT-1066: one unknown App probe must not drop the publishing route; a definite failure and other providers pass through.
func TestForgeLoginHoldKeepsAppRouteThroughUnknown(t *testing.T) {
	appLoginPassedAt = map[string]time.Time{}
	now := time.Now()
	const passed, unknown, failed = contract.ReadinessProbeStatePassed, contract.ReadinessProbeStateUnknown, contract.ReadinessProbeStateFailed
	app := projectpublisher.Mode
	if got := forgeLoginHold("k", app, unknown, now); got != unknown {
		t.Fatalf("never-passed route held: %q", got)
	}
	forgeLoginHold("k", app, passed, now)
	if got := forgeLoginHold("k", app, unknown, now.Add(time.Minute)); got != passed {
		t.Fatalf("unknown within grace = %q, want passed", got)
	}
	if got := forgeLoginHold("k", app, unknown, now.Add(appLoginGrace+time.Second)); got != unknown {
		t.Fatalf("unknown after grace = %q, want unknown", got)
	}
	if got := forgeLoginHold("k", app, failed, now.Add(time.Minute)); got != failed {
		t.Fatalf("failed = %q, want failed", got)
	}
	// A refusal ends the grace: the next timeout must not restore the route.
	if got := forgeLoginHold("k", app, unknown, now.Add(2*time.Minute)); got != unknown {
		t.Fatalf("unknown after a refusal = %q, want unknown", got)
	}
	if got := forgeLoginHold("g", "github", unknown, now); got != unknown {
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
