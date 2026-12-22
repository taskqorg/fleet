package main

import "testing"

// Requirement: a terminal receipt of a start that the host received corrects the abandonment. Risk: a run that Fleet
// gave up but the host finished loses its result, or a receipt changes a run that already ended another way.
func TestLateStartReceipt(t *testing.T) {
	handed := ptr(true)
	for _, c := range []struct {
		name    string
		command agentCommand
		receipt string
		want    bool
	}{
		{"started", agentCommand{Kind: "start", Status: "started"}, "completed", true},
		{"abandoned after the hand-over", agentCommand{Kind: "start", Status: "stopped", StopDetail: "abandoned", HandedOut: handed}, "completed", true},
		{"abandoned before the hand-over", agentCommand{Kind: "start", Status: "stopped", StopDetail: "abandoned"}, "completed", false},
		{"expired", agentCommand{Kind: "start", Status: "stopped", StopDetail: "expired", HandedOut: handed}, "completed", false},
		{"ended another way", agentCommand{Kind: "start", Status: "completed", HandedOut: handed}, "failed", false},
		{"the same receipt again", agentCommand{Kind: "start", Status: "completed"}, "completed", true},
		{"not a terminal receipt", agentCommand{Kind: "start", Status: "unknown"}, "accepted", false},
		{"not a start", agentCommand{Kind: "stop", Status: "started"}, "stopped", false},
	} {
		if got := lateStartReceiptCandidate(c.command, c.receipt); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
