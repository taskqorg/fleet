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
	if got := forgeLoginHold("g", "github", unknown, now); got != unknown {
		t.Fatalf("other provider held: %q", got)
	}
}
