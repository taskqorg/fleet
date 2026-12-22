package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestAccountAuthWatchdogEligibilityAndTransientBackoff(t *testing.T) {
	at := nowMs()
	h := accountHost{ID: "windows", Eligible: true, OnboardingSupported: true, Connectivity: "online"}
	b := accountBinding{Binding: ptr("native"), HostID: &h.ID, Readiness: ptr("ready")}
	view := func(bindings ...accountBinding) contract.AccessItem {
		a := accountRec{Harness: "codex", Intake: "all"}
		for _, b := range bindings {
			a.Bindings = append(a.Bindings, jsonBytes(b))
		}
		return accessSubscription(a, contract.LimitPeriod{}, nil)
	}
	if !accountAuthDue(b, &h, at) || view(b).State != contract.AccessStateUnknown {
		t.Fatal("registry-only readiness must be unverified and eligible for its first check")
	}
	b.AuthVerifiedAt = at
	if accountAuthDue(b, &h, at) || view(b).State != contract.AccessStateWorks {
		t.Fatal("freshly verified readiness should defer another check")
	}
	at += accountAuthInterval.Milliseconds()
	if !accountAuthDue(b, &h, at) {
		t.Fatal("stale ready binding needs a check")
	}
	h.Connectivity = "offline"
	if accountAuthDue(b, &h, at) {
		t.Fatal("offline binding was eligible")
	}
	h.Connectivity = "online"
	b.Login = &contract.AccountLoginPrompt{State: "waiting", StartedAt: at}
	if accountAuthDue(b, &h, at) {
		t.Fatal("watchdog would interfere with active sign-in")
	}
	b.Login = nil
	for _, want := range []time.Duration{2 * accountAuthInterval, 4 * accountAuthInterval} {
		out := accountBindingOut{ObservedAt: at, Readiness: "unknown", LastCheck: accountLastCheck{Reason: "auth-failed"}}
		applyAccountAuthObservation(&out, &b, "codex", at)
		b.accountAuthState, b.Readiness = out.accountAuthState, &out.Readiness
		if out.AuthFailedAt != 0 || out.AuthRetryAt != at+want.Milliseconds() ||
			accountAuthDue(b, &h, out.AuthRetryAt-1) || !accountAuthDue(b, &h, out.AuthRetryAt) ||
			view(b).State != contract.AccessStateUnknown {
			t.Fatalf("transient check produced a false state or wrong backoff: %+v", out)
		}
		at = out.AuthRetryAt
	}
	old := b
	old.AuthFailedAt = at
	old.Readiness = ptr("unavailable")
	old.LastCheck = jsonBytes(accountLastCheck{Reason: "auth-expired", AuthCause: contract.AccountAuthExpired})
	if got := view(old); got.State != contract.AccessStateNeedsLogin || !strings.Contains(got.StateText, h.ID) {
		t.Fatalf("expired only host: %+v", got)
	}
	stale := accountBindingOut{ObservedAt: at + 10, Readiness: "ready", LastCheck: accountLastCheck{Reason: "auth-verified"}}
	if applyAccountAuthObservation(&stale, &old, "codex", at-1) {
		t.Fatalf("older proof was accepted over a newer failure: %+v", stale)
	}
	fresh := accountBindingOut{ObservedAt: at + 10, Readiness: "ready", LastCheck: accountLastCheck{Reason: "auth-verified"}}
	applyAccountAuthObservation(&fresh, &old, "codex", at+1)
	if fresh.AuthFailedAt != 0 || fresh.AuthRetryAt != 0 || fresh.AuthVerifiedAt != at+10 {
		t.Fatalf("newer proof did not recover the binding: %+v", fresh)
	}
}
