package main

import (
	"fleet/coordinator/db"
	"testing"
)

func TestExternalHandoffPrincipalReplayFence(t *testing.T) {
	person := &Person{Email: "operator@trial.test"}
	q := &Request{person: person}
	original := "operator@trial.test"
	other := "other@trial.test"
	for _, tc := range []struct {
		name, actor string
		principal   *string
		want        bool
	}{
		{"bound execution", "execution:run", &original, true},
		{"reassigned execution", "execution:run", &other, false},
		{"legacy execution", "execution:run", nil, false},
		{"legacy direct", "operator@trial.test", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := handoffReceiptPrincipalMatches(q, db.ExternalHandoffRequest{Actor: tc.actor, Principal: tc.principal}); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}
