package main

import (
	"testing"
	"time"
)

func TestKitBusyDelayDoublesToPeriod(t *testing.T) {
	for n, want := range []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, time.Second, time.Second} {
		if got := kitBusyDelay(time.Second, n); got != want {
			t.Fatalf("kitBusyDelay(1s, %d) = %s, want %s", n, got, want)
		}
	}
	if got := kitBusyDelay(time.Hour, 1000); got != time.Hour {
		t.Fatalf("kitBusyDelay(1h, 1000) = %s, want 1h", got)
	}
}
