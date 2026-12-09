package main

import (
	"fleet/contract"
)

// deriveTaskPlainState derives the two task facts (delivery, proof) and the
// four plain states (moving, waiting_for_you, delivered, lost) from the
// underlying lifecycle state, delivery stage, and verification evidence.
func deriveTaskPlainState(
	state string,
	openQuestions int64,
	stage *contract.DeliveryStage,
	hasLiveCheckGap bool,
	liveCheckGapReason string,
	hasVerifiedCheck bool,
) (delivery string, proof string, proofReason *string, plainState string) {
	delivery = "not_delivered"
	if stage != nil {
		switch *stage {
		case contract.DeliveryStageInstalled:
			delivery = "installed"
		case contract.DeliveryStageMerged, contract.DeliveryStageReleasing, contract.DeliveryStageInstalling:
			delivery = "merged"
		}
	} else if state == "completed" {
		delivery = "installed"
	}

	if hasVerifiedCheck || (state == "completed" && !hasLiveCheckGap) {
		proof = "proven"
	} else if hasLiveCheckGap {
		proof = "cannot_be_proven"
		if liveCheckGapReason != "" {
			r := liveCheckGapReason
			proofReason = &r
		}
	} else {
		proof = "not_yet_proven"
	}

	switch {
	case delivery == "merged" || delivery == "installed" || state == "completed":
		plainState = "delivered"
	case state == "paused" || state == "held" || (state == "waiting" && openQuestions > 0):
		plainState = "waiting_for_you"
	case state == "failed" || state == "cancelled":
		plainState = "lost"
	default:
		plainState = "moving"
	}
	return delivery, proof, proofReason, plainState
}

func populateTaskPlainStates(rows []contract.TaskRow) {
	for i := range rows {
		d, p, r, ps := deriveTaskPlainState(
			rows[i].State,
			rows[i].OpenQuestions,
			rows[i].Stage,
			false,
			"",
			false,
		)
		rows[i].Delivery = &d
		rows[i].Proof = &p
		rows[i].ProofReason = r
		rows[i].PlainState = &ps
	}
}
