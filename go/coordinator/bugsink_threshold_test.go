package main

import (
	"encoding/json"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: fleet-error-tracking.md §5: issueEventsState parses issue_events timestamps and fails on read errors,
// missing results, or missing/invalid ingested_at; bugsinkThresholdMet requires at least 5 events within 24 hours.
// Risk: incomplete payloads drop or prematurely open waiting NEW alerts, or spread-out events pass the daily gate.
func TestBugsinkThresholdParsing(t *testing.T) {
	code := func(s string) *string { return &s }
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		line    contract.CallLine
		wantLen int
		wantErr bool
	}{
		"ok": {
			line: contract.CallLine{
				Outcome: contract.CallOutcomeOk,
				Output:  json.RawMessage(`{"results":[{"ingested_at":"2026-12-14T12:00:00Z"},{"ingested_at":"2026-12-14T11:00:00.123456Z"}]}`),
			},
			wantLen: 2,
		},
		"empty results": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":[]}`)},
			wantLen: 0,
		},
		"missing results": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{}`)},
			wantErr: true,
		},
		"null results": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":null}`)},
			wantErr: true,
		},
		"missing ingested_at": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":[{"id":"e1"}]}`)},
			wantErr: true,
		},
		"invalid ingested_at": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":[{"ingested_at":"not-a-time"}]}`)},
			wantErr: true,
		},
		"invalid json": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{bad`)},
			wantErr: true,
		},
		"gateway error": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: code("http-502")},
			wantErr: true,
		},
	} {
		t.Run("parse/"+name, func(t *testing.T) {
			got, err := issueEventsState(tc.line, "issue-1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && len(got) != tc.wantLen {
				t.Fatalf("len=%d want=%d", len(got), tc.wantLen)
			}
		})
	}

	for name, tc := range map[string]struct {
		offsets []time.Duration
		want    bool
	}{
		"four events in an hour":   {[]time.Duration{0, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute}, false},
		"five events exactly 24h":  {[]time.Duration{0, 6 * time.Hour, 12 * time.Hour, 18 * time.Hour, 24 * time.Hour}, true},
		"five events over 24h+1s":  {[]time.Duration{0, 6 * time.Hour, 12 * time.Hour, 18 * time.Hour, 24*time.Hour + time.Second}, false},
		"five in burst plus old":   {[]time.Duration{0, 30 * time.Hour, 31 * time.Hour, 32 * time.Hour, 33 * time.Hour, 34 * time.Hour}, true},
		"unsorted five within 24h": {[]time.Duration{20 * time.Hour, 0, 10 * time.Hour, 5 * time.Hour, 15 * time.Hour}, true},
		"empty":                    {nil, false},
	} {
		t.Run("window/"+name, func(t *testing.T) {
			times := make([]time.Time, 0, len(tc.offsets))
			for _, d := range tc.offsets {
				times = append(times, base.Add(d))
			}
			if got := bugsinkThresholdMet(times, bugsinkOpenThreshold, bugsinkOpenWindow); got != tc.want {
				t.Fatalf("got=%v want=%v", got, tc.want)
			}
		})
	}
}
