package main

import (
	"testing"
)

func TestBalancePausedWithoutName(t *testing.T) {
	if got := balancePausedWithout("Subscription fleet-primary is Paused until Dec 15, 15:10 UTC"); got != "Subscription paused until Dec 15, 15:10 UTC" {
		t.Errorf("got %q", got)
	}
	if got := balancePausedWithout("Subscription x is Paused"); got != "Subscription paused" {
		t.Errorf("got %q", got)
	}
}
