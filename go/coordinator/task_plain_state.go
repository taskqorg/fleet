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

func populateTaskPlainStates(q *Request, rows []contract.TaskRow) {
	if len(rows) == 0 {
		return
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].Id
	}
	gaps := map[string]string{}
	verified := map[string]bool{}
	if q != nil && q.db() != nil {
		if gapRows, err := typedRows[struct {
			TaskID string `db:"task_id"`
			Reason string `db:"reason"`
		}](q, `SELECT split_part(cause, ':', 2) AS task_id, coalesce(nullif(note, ''), detail, '')::text AS reason
			FROM problem WHERE state = 'open' AND cause LIKE 'delivery-verification-gap:%'
			AND split_part(cause, ':', 2) = ANY($1::text[])`, []any{ids}); err == nil {
			for _, g := range gapRows {
				gaps[g.TaskID] = g.Reason
			}
		}
		if verRows, err := typedRows[struct {
			TaskID string `db:"task_id"`
		}](q, `SELECT DISTINCT v.task_id FROM task_delivery_verification v
			JOIN execution e ON e.id = v.execution_id
			WHERE v.task_id = ANY($1::text[]) AND e.outcome = 'succeeded' AND e.tombstoned_at IS NULL`, []any{ids}); err == nil {
			for _, v := range verRows {
				verified[v.TaskID] = true
			}
		}
	}
	for i := range rows {
		gapReason, hasGap := gaps[rows[i].Id]
		d, p, r, ps := deriveTaskPlainState(
			rows[i].State,
			rows[i].OpenQuestions,
			rows[i].Stage,
			hasGap,
			gapReason,
			verified[rows[i].Id],
		)
		rows[i].Delivery = &d
		rows[i].Proof = &p
		rows[i].ProofReason = r
		rows[i].PlainState = &ps
	}
}
