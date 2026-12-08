package main

import (
	"testing"
	"time"
)

func TestExecutionMemoryNearPeakUsesFinalPeak(t *testing.T) {
	start := time.Now()
	l := &live{started: start}
	if got := buildExecutionResourceSummary(l); got.PeakMemoryBytes != nil || got.MemoryNearPeakMs != nil {
		t.Fatalf("unmeasured memory reported as measured: %+v", got)
	}
	for i, bytes := range []uint64{55, 76, 50, 90, 91, 100, 35} {
		l.sampleMemory(bytes, start.Add(time.Duration(i)*time.Second))
	}
	got := buildExecutionResourceSummary(l)
	if got.PeakMemoryBytes == nil || *got.PeakMemoryBytes != 100 || got.MemoryNearPeakMs == nil || *got.MemoryNearPeakMs != 3000 {
		t.Fatalf("memory = %v/%v, want peak 100 first near peak at 3000 ms", got.PeakMemoryBytes, got.MemoryNearPeakMs)
	}
}
