package main

import (
	"testing"

	"fleet/contract"
)

// Requirement: a project's variants rank by mean score, then trials that succeeded, then fewer failures, then time.
func TestBetterEntry(t *testing.T) {
	one, ninety := 1.0, 0.99
	five, four := int64(300000), int64(240000)
	codex := contract.LabLeaderboardEntry{VariantLabel: "codex", ScoreMean: &ninety, SucceededTrials: 6, WallMsMedian: &five}
	gemini := contract.LabLeaderboardEntry{VariantLabel: "gemini", ScoreMean: &one, SucceededTrials: 3, FailedTrials: 3, WallMsMedian: &four}
	openai := contract.LabLeaderboardEntry{VariantLabel: "openai", ScoreMean: &ninety, SucceededTrials: 6, WallMsMedian: &four}
	cancelled := contract.LabLeaderboardEntry{VariantLabel: "claude"}
	if !betterEntry(gemini, codex) || !betterEntry(openai, codex) || betterEntry(codex, openai) || !betterEntry(codex, cancelled) || betterEntry(cancelled, codex) {
		t.Fatal("rank order")
	}
}
