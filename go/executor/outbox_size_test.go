package main

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// Requirement: an event over the coordinator's body cap is cut to fit and says so; risk: 1-4 MB events (a long context
// handoff, a long tool output) were refused 400 and lost (2026-11-25, owner-mac and windows).
func TestShrinkEventsFitsTheCap(t *testing.T) {
	big := strings.Repeat("контекст ", 300_000) // about 5 MB of two-byte runes
	value := M{"hostId": "h", "executionId": "x", "events": []any{
		map[string]any{"id": "e1", "type": "thread.started", "data": map[string]any{"native": map[string]any{"text": big}, "fleetNormalized": map[string]any{"lifecycle": "thread.started"}}},
		map[string]any{"id": "e2", "type": "item.completed", "data": map[string]any{"text": "small"}},
	}}
	shrinkEvents(value, maxRequestBytes)
	out := enc(value)
	if len(out) > maxRequestBytes || !utf8.ValidString(out) {
		t.Fatalf("batch %d bytes, valid utf8 %v", len(out), utf8.ValidString(out))
	}
	var back struct {
		Events []struct {
			Data map[string]any `json:"data"`
		} `json:"events"`
	}
	if err := json.Unmarshal([]byte(out), &back); err != nil || back.Events[0].Data["fleetTruncated"] == nil || back.Events[1].Data["text"] != "small" {
		t.Fatalf("events %v %v", err, back)
	}
	if !strings.Contains(out, "Fleet cut") {
		t.Fatal("no cut marker")
	}
}
