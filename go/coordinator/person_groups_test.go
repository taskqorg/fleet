package main

import (
	"testing"

	"fleet/contract"
)

func TestPersonGroupAudience(t *testing.T) {
	group := contract.PersonGroupSummary{Id: "team", Name: "Team"}
	for _, test := range []struct {
		name        string
		people      []string
		groups      []contract.PersonGroupSummary
		allowed     bool
		direct, via bool
	}{
		{name: "direct", people: []string{"MEMBER@trial.test"}, allowed: true, direct: true},
		{name: "through a group", groups: []contract.PersonGroupSummary{group}, allowed: true, via: true},
		{name: "both", people: []string{"member@trial.test"}, groups: []contract.PersonGroupSummary{group}, allowed: true, direct: true, via: true},
		{name: "member removed"},
		{name: "group no longer exists", groups: []contract.PersonGroupSummary{{Id: "other", Name: "Team"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &Person{Email: "member@trial.test", Groups: test.groups, Grants: []personGrant{{Kind: "project", ID: "cs"}}}
			g := accessGrant{accessGrantPayload: accessGrantPayload{People: test.people, Groups: []string{group.Id}}}
			g.ProjectID, g.Level = "cs", "read"
			source := grantAccessSource(g, p)
			if grantAudienceAllows(g, p) != test.allowed || source.Direct != test.direct ||
				(len(source.Groups) != 0) != test.via || source.Project {
				t.Fatalf("effective source: %+v", source)
			}
		})
	}
}
