package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestServiceGrantReadinessExpiresWithObservation(t *testing.T) {
	now := time.Now()
	row := db.ServiceGrant{TokenID: ptr("invented"), CheckedAt: ptr(now.Add(-3 * time.Hour)), ProviderCheck: ptr(""),
		BindingCheck: ptr(""), ExpiresAt: ptr(now.Add(time.Hour))}
	status := serviceGrantViewOf(row, now)
	if status.ProviderReadiness != "unknown" || status.BindingReadiness != "unknown" || status.LastConfirmedExpiry == nil {
		t.Fatalf("stale observation: %+v", status)
	}
}
