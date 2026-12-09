package main

import (
	"testing"
	"time"
)

func TestForgeLoginRetryRecheck(t *testing.T) {
	if forgeLoginRetryRecheck >= forgeLoginRecheck {
		t.Fatalf("expected retry recheck (%v) < normal recheck (%v)", forgeLoginRetryRecheck, forgeLoginRecheck)
	}
	if forgeLoginRetryRecheck > time.Minute {
		t.Fatalf("expected retry recheck <= 1m, got %v", forgeLoginRetryRecheck)
	}
}
