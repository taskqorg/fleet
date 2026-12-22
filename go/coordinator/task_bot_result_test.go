package main

import (
	"testing"

	"fleet/coordinator/db"
)

const conditionalDiagnosticDestination = "Retained byte-verified report on this task and, if code changes, the reviewed Fleet pull request linked to P-572."

// A diagnostic report can finish bot work without opening a person's result inbox.
func TestNonPRBotDiagnosticAutoAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, requirements, destination               string
		noBot, projectOptOut, reportless, unconfirmed bool
		want                                          bool
	}{
		{name: "bot diagnostic", requirements: "{}", want: true},
		{name: "human acceptance", requirements: `{"acceptance":"human"}`},
		{name: "explicit human requirement", requirements: `{"visualImpact":"nonvisual","acceptance":"human"}`},
		{name: "visual result", requirements: `{"visualImpact":"visual"}`},
		{name: "unknown impact", requirements: `{"visualImpact":"unknown"}`},
		{name: "minor UI result", requirements: `{"visualImpact":"minor-ui"}`},
		{name: "task opt-out", requirements: `{"autoAccept":false}`},
		{name: "PR required", requirements: `{"pullRequest":true}`},
		{name: "PR destination", destination: "https://github.com/taskqorg/fleet/pull/1"},
		{name: "PR deliverable", destination: "Reviewed Fleet PR and byte-verified report"},
		{name: "optional PR", destination: "Byte-verified Fleet report and any reviewed PR", want: true},
		{name: "conditional PR", requirements: `{"visualImpact":"nonvisual"}`,
			destination: conditionalDiagnosticDestination, want: true},
		{name: "conditional PR with mandatory PR elsewhere", destination: "The reviewed PR and, if code changes, a second pull request."},
		{name: "mandatory PR with conditional diagnosis PR elsewhere",
			destination: "The reviewed migration PR and a separate PR if a defect is reproduced."},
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

func TestFormatRecoveryDeliveryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   deliveryMergedPR
		want string
	}{
		{
			name: "gitlab-deployed",
			pr: deliveryMergedPR{
				Repo: "cs/app", Number: 177, URL: "https://gitlab.example.com/cs/app/-/merge_requests/177",
				MergedAt: "2026-12-10T12:08:00Z", DeliveredAt: "2026-12-10T12:14:00Z", Stage: "installed",
				GitLab: &gitLabInstallation{At: "2026-12-10T12:14:00Z"},
			},
			want: "MR !177 (cs/app), merged 2026-12-10T12:08:00Z, deployed 2026-12-10T12:14:00Z",
		},
		{
			name: "merge-only-never-claims-deployed",
			pr: deliveryMergedPR{
				Repo: "example/repo", Number: 42, URL: "https://github.com/example/repo/pull/42",
				MergedAt: "2026-12-10T12:08:00Z", DeliveredAt: "2026-12-10T12:08:00Z", Stage: "merged",
			},
			want: "PR #42 (example/repo), merged 2026-12-10T12:08:00Z",
		},
		{
			name: "closed-gitlab-mr-keeps-mr-prefix",
			pr: deliveryMergedPR{
				Repo: "cs/app", Number: 180, URL: "https://gitlab.example.com/cs/app/-/merge_requests/180",
				ClosedAt: "2026-12-10T12:30:00Z", Stage: "closed",
			},
			want: "MR !180 (cs/app)",
		},
		{
			name: "fleet-installed-release",
			pr: deliveryMergedPR{
				Repo: "taskqorg/fleet", Number: 1867, URL: "https://github.com/taskqorg/fleet/pull/1867",
				MergedAt: "2026-12-10T13:16:00Z", DeliveredAt: "2026-12-10T13:20:00Z",
				Stage: "installed", Release: "v1.261210.19",
			},
			want: "PR #1867 (taskqorg/fleet), merged 2026-12-10T13:16:00Z, installed v1.261210.19 (published 2026-12-10T13:20:00Z)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatRecoveryDeliveryEvidence(tc.pr); got != tc.want {
				t.Fatalf("formatRecoveryDeliveryEvidence = %q, want %q", got, tc.want)
			}
		})
	}
}
