package main

import (
	"encoding/json"
	"fmt"
	"time"

	"fleet/contract"
)

// problemImpact reads only the evidence visible in a Problem reply. A source
// without a typed observation keeps its ordinary Problem status on Live.
func problemImpact(row contract.ProblemRow) *contract.ProblemImpact {
	signal := func(kind, symptom string) *contract.ProblemImpact {
		return &contract.ProblemImpact{Kind: kind, Symptom: symptom}
	}
	switch row.Source {
	case "direct":
		if jsonPathString(row.Data, "issueId") != "" && jsonPathString(row.Data, "alertReason") == "REGRESSED" {
			out := signal("regression", "Error returned")
			out.Subject = optStr(jsonPathString(row.Data, "bugsinkProject"))
			return out
		}
	case taskRunBudgetSource:
		var runs taskRunSignal
		if json.Unmarshal(row.Data, &runs) == nil {
			if n := len(runs.idle(time.Time{})); n >= taskRunsIdle {
				return signal("no_progress", fmt.Sprintf("%d runs · last %d unchanged", runs.Count, n))
			}
		}
	case "task-recovery":
		if deliveryRecoveryCode(jsonPathString(row.Data, "code")) == deliveryAuthority {
			return signal("no_access", "Publishing authority unavailable")
		}
		if jsonPathString(row.Data, "stallKind") == deliveryProofStall {
			return signal("unverified", "Waiting for delivery proof")
		}
	case "delivery-verification-gap":
		// Delivered is intentionally absent from the stored snapshot. The stage
		// and install timestamp preserve the observed installation.
		if jsonPathString(row.Data, "delivery.stage") != string(contract.DeliveryStageInstalled) ||
			jsonPathString(row.Data, "delivery.deliveredAt") == "" {
			return nil
		}
		kind := jsonPathString(row.Data, "gapKind")
		if kind == gapRequiredOriginal {
			return signal("unverified", "Original evidence missing")
		}
		if jsonPathString(row.Data, "liveCheck") == "" {
			return nil
		}
		switch {
		case contract.LiveCheckGap(jsonPathString(row.Data, "liveCheckGap")).Valid():
			return signal("unverified", "Live evidence missing")
		case kind == gapRecoveryLease:
			return signal("unverified", "Recovery window expired")
		case kind == gapCheckNotAdmitted:
			return signal("unverified", "Live check not admitted")
		}
	}
	return nil
}
