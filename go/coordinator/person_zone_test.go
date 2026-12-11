package main

import "testing"

// A person's time zone is an IANA name or empty; Local (the coordinator's own zone) and junk are refused.
func TestKnownZone(t *testing.T) {
	for tz, want := range map[string]bool{"": true, "Asia/Bangkok": true, "Europe/Nicosia": true, "UTC": true, "Local": false, "Mars/Olympus": false, "../etc/passwd": false} {
		if got := knownZone(tz); got != want {
			t.Errorf("knownZone(%q) = %v, want %v", tz, got, want)
		}
	}
}

// Requirement: T-FLT-845 — meReply distinguishes shared/agent (machine) identities from human people so clients
// never treat shared or agent accounts as individual human profiles. Risk: shared/agent identities look like
// ordinary people and get personal browser defaults written to their settings.
func TestMeReplyMachineFlag(t *testing.T) {
	cases := []struct {
		name    string
		person  *Person
		machine bool
	}{
		{name: "shared site-agents", person: &Person{Email: "site-agents", Name: "Site agents", Roles: []string{"operator", "architect"}}, machine: true},
		{name: "service-token machine", person: &Person{Email: "bot@example.test", Name: "Bot", AccessCommonName: "token.access", Roles: []string{"operator"}}, machine: true},
		{name: "human person", person: &Person{Email: "alex@example.test", Name: "Alex", Roles: []string{"operator", "architect"}}, machine: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := meReply(&Request{person: tc.person})
			if reply.Machine == nil || *reply.Machine != tc.machine {
				t.Fatalf("meReply(%s).Machine = %v, want %v", tc.person.Email, reply.Machine, tc.machine)
			}
		})
	}
}
