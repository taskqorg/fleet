package main

import (
	"testing"

	"fleet/coordinator/db"
)

// A diagnostic report can finish bot work without opening a person's result inbox.
func TestNonPRBotDiagnosticAutoAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, requirements, destination               string
		noBot, projectOptOut, reportless, unconfirmed bool
		want                                          bool
	}{
		{name: "bot diagnostic", requirements: "{}", want: true},
		{name: "human acceptance", requirements: `{"acceptance":"human"}`},
		{name: "task opt-out", requirements: `{"autoAccept":false}`},
		{name: "PR required", requirements: `{"pullRequest":true}`},
		{name: "PR destination", destination: "https://github.com/taskqorg/fleet/pull/1"},
		{name: "PR deliverable", destination: "Reviewed Fleet PR and byte-verified report"},
		{name: "optional PR", destination: "Byte-verified Fleet report and any reviewed PR", want: true},
		{name: "live check", requirements: `{"liveCheck":"Read back delivery"}`},
		{name: "project opt-out", projectOptOut: true},
		{name: "human-created and managed", noBot: true},
		{name: "missing worker report", reportless: true},
		{name: "unconfirmed exit", unconfirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destination := firstString(tc.destination, "Internal Fleet diagnostic report")
			task := db.Task{CompletionRequirements: []byte(tc.requirements), ResultDestination: &destination}
			run := db.TaskAcceptanceExecutionRow{Kind: db.ExecutionKindAgentRun,
				State: db.ExecutionStateSucceeded, Observation: db.ObservationConfirmed, Outcome: "succeeded"}
			bot := "diagnostic-bot"
			if tc.noBot {
				bot = ""
			}
			if tc.reportless {
				run.Outcome = ""
			}
			if tc.unconfirmed {
				run.Observation = ""
			}
			if got := canAutoAcceptNonPRBotResult(task, run, bot, !tc.projectOptOut); got != tc.want {
				t.Errorf("auto-accept = %t, want %t", got, tc.want)
			}
		})
	}
}
