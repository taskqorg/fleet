package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

const (
	hPassed  = contract.ReadinessProbeStatePassed
	hUnknown = contract.ReadinessProbeStateUnknown
	hFailed  = contract.ReadinessProbeStateFailed
)

func resetAppRouteHold() {
	appRoutePassedAt, appServiceDownSince = map[string]time.Time{}, map[string]time.Time{}
}

// T-FLT-1066: a timeout inside 5 minutes of the last pass keeps the App route.
func TestForgeLoginHoldKeepsRouteThroughTimeoutWithinFiveMinutes(t *testing.T) {
	resetAppRouteHold()
	app, t0 := projectpublisher.Mode, time.Unix(1_800_000_000, 0)
	if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-unavailable", t0); got != hUnknown {
		t.Fatalf("never-passed route held: %q", got)
	}
	forgeLoginHold("k", app, hPassed, "", t0)
	for _, d := range []time.Duration{30 * time.Second, 2 * time.Minute, 4*time.Minute + 59*time.Second} {
		if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-http-503", t0.Add(d)); got != hPassed {
			t.Fatalf("timeout at +%s = %q, want passed", d, got)
		}
	}
	// The publisher itself timing out is held the same way while within the bound.
	if got := forgeLoginHold("k", app, hUnknown, appServiceUnavailable, t0.Add(4*time.Minute)); got != hPassed {
		t.Fatalf("service timeout inside the hold = %q, want passed", got)
	}
	if got := forgeLoginHold("g", "github", hUnknown, "", t0); got != hUnknown {
		t.Fatalf("other provider held: %q", got)
	}
}

// T-FLT-1066: the hold ends 5 minutes after the last passed probe when only unknowns followed.
func TestForgeLoginHoldExpiresAfterFiveMinutesOfUnknown(t *testing.T) {
	resetAppRouteHold()
	app, t0 := projectpublisher.Mode, time.Unix(1_800_000_000, 0)
	forgeLoginHold("k", app, hPassed, "", t0)
	for d := 30 * time.Second; d < appRouteHold; d += 30 * time.Second {
		if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-rate-limited", t0.Add(d)); got != hPassed {
			t.Fatalf("unknown at +%s = %q, want passed", d, got)
		}
	}
	if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-rate-limited", t0.Add(appRouteHold)); got != hUnknown {
		t.Fatalf("unknown at +5m = %q, want unknown", got)
	}
	if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-rate-limited", t0.Add(appRouteHold+30*time.Second)); got != hUnknown {
		t.Fatalf("expired hold restored: %q", got)
	}
	// A new pass restarts the hold.
	forgeLoginHold("k", app, hPassed, "", t0.Add(10*time.Minute))
	if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-unavailable", t0.Add(11*time.Minute)); got != hPassed {
		t.Fatalf("hold after a new pass = %q, want passed", got)
	}
}

// T-FLT-1066: a definite refusal drops the route at once, and a later timeout does not restore it.
func TestForgeLoginHoldDropsRouteOnRefusal(t *testing.T) {
	for _, reason := range []string{"publisher-app-visibility-unverified", "publisher-app-identity-unverified",
		"publisher-installation-token-unverified", "publisher-repository-token-unverified", "publisher-installation-binding-unverified"} {
		resetAppRouteHold()
		app, t0 := projectpublisher.Mode, time.Unix(1_800_000_000, 0)
		forgeLoginHold("k", app, hPassed, "", t0)
		st := appProbeState(projectpublisher.Readiness{Reason: reason})
		if got := forgeLoginHold("k", app, st, reason, t0.Add(10*time.Second)); got != hFailed {
			t.Fatalf("%s = %q, want failed", reason, got)
		}
		if got := forgeLoginHold("k", app, hUnknown, "publisher-provider-unavailable", t0.Add(40*time.Second)); got != hUnknown {
			t.Fatalf("%s: timeout after a refusal = %q, want unknown", reason, got)
		}
	}
}

// T-FLT-1066: a publisher service that stays unreachable for 5 minutes reads failed.
func TestForgeLoginHoldPersistentServiceUnavailableFails(t *testing.T) {
	resetAppRouteHold()
	app, t0 := projectpublisher.Mode, time.Unix(1_800_000_000, 0)
	forgeLoginHold("k", app, hPassed, "", t0)
	if got := forgeLoginHold("k", app, hUnknown, appServiceUnavailable, t0.Add(time.Minute)); got != hPassed {
		t.Fatalf("first service miss = %q, want passed", got)
	}
	if got := forgeLoginHold("k", app, hUnknown, appServiceUnavailable, t0.Add(6*time.Minute)); got != hFailed {
		t.Fatalf("service down 5m = %q, want failed", got)
	}
	// An answer from the publisher resets the outage clock.
	forgeLoginHold("k", app, hPassed, "", t0.Add(7*time.Minute))
	if got := forgeLoginHold("k", app, hUnknown, appServiceUnavailable, t0.Add(8*time.Minute)); got != hPassed {
		t.Fatalf("service miss after recovery = %q, want passed", got)
	}
}

func TestAppProbeState(t *testing.T) {
	for _, tt := range []struct {
		name string
		r    projectpublisher.Readiness
		want contract.ReadinessProbeState
	}{
		{"ready", projectpublisher.Readiness{Ready: true}, hPassed},
		{"publisher unreachable", projectpublisher.Readiness{Reason: "publisher-service-unavailable"}, hUnknown},
		{"no answer", projectpublisher.Readiness{}, hUnknown},
		{"verification still running", projectpublisher.Readiness{Reason: "publisher-installation-verification-pending"}, hUnknown},
		{"provider timeout", projectpublisher.Readiness{Reason: "publisher-provider-unavailable"}, hUnknown},
		{"provider 502", projectpublisher.Readiness{Reason: "publisher-provider-http-502"}, hUnknown},
		{"provider rate limit", projectpublisher.Readiness{Reason: "publisher-provider-rate-limited"}, hUnknown},
		{"installation refused", projectpublisher.Readiness{Reason: "publisher-installation-binding-unverified"}, hFailed},
		{"repository access lost", projectpublisher.Readiness{Reason: "publisher-repository-scope-unverified"}, hFailed},
		{"App visibility", projectpublisher.Readiness{Reason: "publisher-app-visibility-unverified"}, hFailed},
		{"App identity mismatch", projectpublisher.Readiness{Reason: "publisher-app-identity-unverified"}, hFailed},
		{"token permission mismatch", projectpublisher.Readiness{Reason: "publisher-repository-token-unverified"}, hFailed},
		{"provider 404", projectpublisher.Readiness{Reason: "publisher-provider-http-404"}, hFailed},
	} {
		if got := appProbeState(tt.r); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
