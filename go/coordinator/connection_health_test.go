package main

import (
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestConnectionHealthStaleness(t *testing.T) {
	for _, tc := range []struct {
		age   time.Duration
		state contract.AccessState
		text  string
	}{
		{23*time.Hour + 59*time.Minute, contract.AccessStateWorks, "Works"},
		{25 * time.Hour, contract.AccessStateUnknown, "Unknown, last evidence 25 h ago"},
	} {
		var item contract.AccessItem
		setCallHealth(&item, db.AccessLastCallsRow{HealthState: "succeeded", HealthStartedAt: time.Now().Add(-tc.age).UnixMilli()})
		if item.State != tc.state || item.StateText != tc.text {
			t.Fatalf("evidence aged %s: %+v", tc.age, item)
		}
	}
}
