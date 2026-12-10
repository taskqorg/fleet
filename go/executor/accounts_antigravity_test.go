package main

import (
	"errors"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: agy /usage (agy 1.5.10, live answer of 2026-11-25) becomes limit windows: used percent, period, model
// group and reset; an unstarted window (reset at the epoch) has no reset time; other lines are ignored.
// Risk: the Antigravity quota stays unknown, or remaining is shown as used.
func TestAntigravityUsageWindows(t *testing.T) {
	text := "Gemini Models\tWeekly Limit Remaining\t64%\t2026-12-01T00:44:59Z\n" +
		"Gemini Models\tFive Hour Limit Remaining\t100%\t2026-11-25T11:21:16Z\n" +
		"Claude and GPT models\tWeekly Limit Remaining\t100%\t1970-01-01T00:00:00Z\n" +
		"Claude and GPT models\tFive Hour Limit Remaining\t100%\t1970-01-01T00:00:00Z\n" +
		"Some banner line\n"
	w := antigravityUsageWindows(text)
	if len(w) != 4 {
		t.Fatalf("windows: %+v", w)
	}
	if w[0].Period != "weekly-gemini-models" || *w[0].Pct != 36 || *w[0].Model != "gemini-models" || w[0].ResetsAt == nil || *w[0].ResetsAt != 1796085899000 {
		t.Fatalf("gemini weekly: %+v", w[0])
	}
	if w[1].Period != "5h-gemini-models" || *w[1].Pct != 0 {
		t.Fatalf("gemini 5h: %+v", w[1])
	}
	if w[2].Period != "weekly-claude-and-gpt-models" || w[3].Period != "5h-claude-and-gpt-models" || w[2].ResetsAt != nil || w[3].ResetsAt != nil {
		t.Fatalf("claude weekly: %+v", w[2])
	}
	if len(antigravityUsageWindows("Remaining credits\t0\n")) != 0 {
		t.Fatal("a credits line is not a window")
	}
}

// Requirement: an ACP quota/rate-limit error emits a rejected limit_reading event with resetsAt so placement fails over.
// Risk: quota exhaustion causes repeated failures on the same account instead of failover.
func TestAntigravityQuotaRejection(t *testing.T) {
	s := &acpSession{stage: 5, profile: M{"harness": "antigravity", "model": "gemini-4-neon-medium"}}
	resetsAt := float64(1796085899000)
	_, ev, _, err := s.Receive(M{
		"jsonrpc": "2.0",
		"id":      5,
		"error": M{
			"code":    429,
			"message": "Resource exhausted: quota exceeded",
			"data":    M{"resetsAt": resetsAt},
		},
	})
	if err == nil {
		t.Fatal("expected error for 429 ACP response")
	}
	if ev == nil || ev["type"] != "limit_reading" {
		t.Fatalf("expected limit_reading event, got %+v", ev)
	}
	readings, ok := ev["readings"].([]contract.LimitWindow)
	if !ok || len(readings) != 1 || readings[0].Period != "5h-gemini-models" || readings[0].Status == nil || *readings[0].Status != "rejected" {
		t.Fatalf("expected rejected reading, got %+v", ev["readings"])
	}
	if readings[0].ResetsAt == nil || *readings[0].ResetsAt != int64(resetsAt) {
		t.Fatalf("expected resetsAt %d, got %v", int64(resetsAt), readings[0].ResetsAt)
	}
}

// Requirement: agy's chunked quota banner overrides end_turn for the selected model group.
// Risk: the same exhausted group keeps receiving work after a falsely successful turn.
func TestAntigravityQuotaAnswer(t *testing.T) {
	for _, model := range []string{"gemini-4-neon-medium", "gpt-example"} {
		t.Run(model, func(t *testing.T) {
			s := &acpSession{stage: 5, session: "s", profile: M{"harness": "antigravity", "model": model}}
			for _, chunk := range []string{"Individual quota rea", "ched for this model. Resets in 36m", "22s."} {
				s.Receive(M{"method": "session/update", "params": M{"sessionId": "s",
					"update": M{"sessionUpdate": "agent_message_chunk", "content": M{"type": "text", "text": chunk}}}})
			}
			duration := (36*time.Minute + 22*time.Second).Milliseconds()
			before := nowMs()
			_, event, done, err := s.Receive(j(`{"id":5,"result":{"stopReason":"end_turn"}}`))
			after := nowMs()
			var quota antigravityQuotaError
			if done || !errors.As(err, &quota) || quota.reset == nil || *quota.reset < before+duration || *quota.reset > after+duration {
				t.Fatalf("quota outcome: done=%t event=%v error=%v", done, event, err)
			}
			windows := typed[contract.LimitReading](event).Readings
			if len(windows) != 1 || windows[0].Period != "5h-"+contract.AntigravityQuotaGroup(model) || str0(windows[0].Status) != "rejected" {
				t.Fatalf("windows: %+v", windows)
			}
		})
	}
}
