package main

import (
	"errors"
	"slices"
	"testing"

	"fleet/contract"
)

func TestMachineReviewStartProfile(t *testing.T) {
	q := &Request{person: &Person{Roles: []string{"operator"}, MachineProjects: []string{"fleet"}}}
	settings := agentView[rawObject](doc{"roles": doc{"reviewer": claudeReviewProfile, "worker": "coding-worker"}})
	review := &preset{ID: "review", Role: "reviewer", Access: "read"}
	chooser := &contract.SessionStartRequest{Reviewer: ptr(reviewAuto)}
	for _, tc := range []struct {
		name, role, profile string
		pre                 *preset
		request             *contract.SessionStartRequest
		review, allowed     bool
	}{
		{"configured reviewer with picker", "reviewer", claudeReviewProfile, review, chooser, true, true},
		{"unmapped reviewer", "reviewer", codexReviewProfile, review, chooser, true, false},
		{"mapped worker override", "worker", "coding-worker", review, chooser, true, false},
		{"explicit profile override", "reviewer", claudeReviewProfile, review, &contract.SessionStartRequest{ProfileId: ptr(claudeReviewProfile)}, true, false},
		{"task conversation with picker", "reviewer", claudeReviewProfile, nil, chooser, false, false},
		{"task conversation with unmapped profile", "worker", "unmapped", nil, &contract.SessionStartRequest{}, false, false},
		{"task conversation with mapped profile", "worker", "coding-worker", nil, &contract.SessionStartRequest{}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := machineRequestProfile(q, settings, tc.role, tc.profile, tc.pre, tc.request, tc.review)
			var denied *HTTPError
			if tc.allowed && err != nil || !tc.allowed && (!errors.As(err, &denied) || denied.Code != 403) {
				t.Fatalf("session_start profile = %v, allowed = %t", err, tc.allowed)
			}
		})
	}
}

func TestMachineOperationDiscovery(t *testing.T) {
	operator := &Person{Roles: []string{"operator"}, Grants: []personGrant{{"project", "fleet"}}}
	machine := *operator
	machine.MachineProjects = []string{"fleet"}
	got := agentTools(&machine, false)
	if !slices.Equal(got, agentTools(operator, false)) || !slices.Contains(got, "task_reconcile_live_check") ||
		slices.Contains(got, "connections_key_add") {
		t.Fatalf("machine tools differ from the same role or violate the secret boundary")
	}
}
