package main

import (
	"testing"

	"fleet/contract"
)

func TestDeriveTaskPlainState(t *testing.T) {
	installed := contract.DeliveryStageInstalled
	merged := contract.DeliveryStageMerged
	prOpen := contract.DeliveryStagePrOpen

	tests := []struct {
		name           string
		state          string
		openQuestions  int64
		stage          *contract.DeliveryStage
		hasGap         bool
		gapReason      string
		hasVerified    bool
		wantDelivery   string
		wantProof      string
		wantPlainState string
	}{
		{
			name:           "queued is moving and not_delivered",
			state:          "queued",
			wantDelivery:   "not_delivered",
			wantProof:      "not_yet_proven",
			wantPlainState: "moving",
		},
		{
			name:           "in_progress with open PR is moving",
			state:          "in_progress",
			stage:          &prOpen,
			wantDelivery:   "not_delivered",
			wantProof:      "not_yet_proven",
			wantPlainState: "moving",
		},
		{
			name:           "waiting on human question is waiting_for_you",
			state:          "waiting",
			openQuestions:  1,
			wantDelivery:   "not_delivered",
			wantProof:      "not_yet_proven",
			wantPlainState: "waiting_for_you",
		},
		{
			name:           "paused is waiting_for_you",
			state:          "paused",
			wantDelivery:   "not_delivered",
			wantProof:      "not_yet_proven",
			wantPlainState: "waiting_for_you",
		},
		{
			name:           "failed with no delivery is lost",
			state:          "failed",
			wantDelivery:   "not_delivered",
			wantProof:      "not_yet_proven",
			wantPlainState: "lost",
		},
		{
			name:           "failed with merged PR is delivered (not yet proven)",
			state:          "failed",
			stage:          &merged,
			wantDelivery:   "merged",
			wantProof:      "not_yet_proven",
			wantPlainState: "delivered",
		},
		{
			name:           "completed with gap is delivered (cannot_be_proven)",
			state:          "completed",
			stage:          &installed,
			hasGap:         true,
			gapReason:      "missing_fixture",
			wantDelivery:   "installed",
			wantProof:      "cannot_be_proven",
			wantPlainState: "delivered",
		},
		{
			name:           "later verified check clears unproven debt",
			state:          "completed",
			stage:          &installed,
			hasGap:         true,
			gapReason:      "missing_fixture",
			hasVerified:    true,
			wantDelivery:   "installed",
			wantProof:      "proven",
			wantPlainState: "delivered",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, p, r, ps := deriveTaskPlainState(tc.state, tc.openQuestions, tc.stage, tc.hasGap, tc.gapReason, tc.hasVerified)
			if d != tc.wantDelivery {
				t.Errorf("delivery = %q, want %q", d, tc.wantDelivery)
			}
			if p != tc.wantProof {
				t.Errorf("proof = %q, want %q", p, tc.wantProof)
			}
			if tc.hasGap && !tc.hasVerified && (r == nil || *r != tc.gapReason) {
				t.Errorf("proofReason = %v, want %q", r, tc.gapReason)
			}
			if ps != tc.wantPlainState {
				t.Errorf("plainState = %q, want %q", ps, tc.wantPlainState)
			}
		})
	}
}
