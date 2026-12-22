package main

import (
	"testing"
)

func TestLateStartReceiptCanCorrectAbandonment(t *testing.T) {
	for _, tc := range []struct {
		command agentCommand
		status  string
		want    bool
	}{
		{agentCommand{Kind: "start", Status: "started"}, "completed", true},
		{agentCommand{Kind: "start", Status: "stopped", StopDetail: "abandoned", HandedOut: ptr(true)}, "failed", true},
		{agentCommand{Kind: "start", Status: "stopped", StopDetail: "abandoned"}, "completed", false},
		{agentCommand{Kind: "start", Status: "stopped", StopDetail: "expired", HandedOut: ptr(true)}, "completed", false},
		{agentCommand{Kind: "start", Status: "completed", HandedOut: ptr(true)}, "failed", false},
		{agentCommand{Kind: "start", Status: "completed"}, "completed", true},
		{agentCommand{Kind: "start", Status: "unknown"}, "accepted", false},
		{agentCommand{Kind: "stop", Status: "started"}, "stopped", false},
		{agentCommand{Kind: "teardown", Status: "started"}, "completed", false},
	} {
		if got := lateStartReceiptCandidate(tc.command, tc.status); got != tc.want {
			t.Errorf("command %+v, status %q: got %t, want %t", tc.command, tc.status, got, tc.want)
		}
	}
}
