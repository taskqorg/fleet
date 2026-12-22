package main

import (
	"testing"

	"fleet/coordinator/db"
)

func TestFlowReceiptSummary(t *testing.T) {
	for _, tc := range []struct {
		signals operationsSignals
		want    string
	}{
		{operationsSignals{}, "receipts unknown"},
		{operationsSignals{receiptsKnown: true}, "no ended runs for receipt rate"},
		{operationsSignals{receiptsKnown: true, receipts: []db.RulesFlowReceiptRatesRow{
			{Ended: 9, Confirmed: 8, Relabelled: 1}, {Ended: 1, Relabelled: 1, Restored: 1},
		}}, "receipts 8/10 (80.0%), 2 relabelled, 1 restored late"},
	} {
		if got := tc.signals.receiptSummary(); got != tc.want {
			t.Errorf("receipt summary = %q, want %q", got, tc.want)
		}
	}
}
