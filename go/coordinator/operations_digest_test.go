package main

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"fleet/coordinator/db"
)

func TestOperationsDigestByteBudget(t *testing.T) {
	long := strings.Repeat("実", 400)
	s := operationsSignals{
		youtrack: 12,
		activity: slices.Repeat([]db.RulesActivityGroupsRow{{Kind: long, GroupKey: long, Title: long, N: 100}}, 3),
		clusters: slices.Repeat([]db.ProblemStuckClustersRow{{Project: long, Source: long, Reason: long, Victims: 2, Examples: []int64{123, 456}}}, 100),
	}
	got := s.digest()
	if !utf8.ValidString(got) || len(got) >= 1000 || !strings.Contains(got, "more clusters") ||
		!strings.Contains(got, "Stuck: 100 clusters, 200 victims") || strings.Count(got, "×100") != 3 ||
		!strings.Contains(got, "Stale YouTrack: 12") || !strings.Contains(got, "Lead coverage unknown") {
		t.Fatalf("digest (%d bytes): %s", len(got), got)
	}
	// The Flow line at its longest keeps the digest within the budget.
	s.flowKnown, s.flow = true, db.RulesFlowRow{
		RunSecs3h: 1e12, RunSecsDay: 1e12, RunSecsWeek: 1e13, ClosedDay: math.MaxInt64, ClosedWeek: math.MaxInt64,
		ClosedWaitShare: 0.99, WaitProjects: math.MaxInt64, WaitWorstShare: 1, Active: math.MaxInt64 / 2, Waiting: math.MaxInt64 / 2,
		Failed: math.MaxInt64, FailedStale: math.MaxInt64, Asked: math.MaxInt64, AskedStale: math.MaxInt64, AskedOldestSecs: 1e12,
	}
	got = s.digest()
	if !utf8.ValidString(got) || len(got) >= 1000 || !strings.Contains(got, "Flow 24h: agents 277777777.8h") ||
		!strings.Contains(got, "worst project 100%") || !strings.Contains(got, fmt.Sprintf("questions over 4h %d", int64(math.MaxInt64))) ||
		!strings.Contains(got, "Stuck: 100 clusters, 200 victims") {
		t.Fatalf("digest with flow (%d bytes): %s", len(got), got)
	}
}
