package main

import (
	"errors"
	"testing"

	"fleet/coordinator/db"
)

// Some decisions belong to the signed-in owner in person. An agent that acts with the owner's access, by any of its
// ways in, does not answer or withdraw them; other questions stay open to it.
func TestPersonalDecisionsRefuseAgents(t *testing.T) {
	project := "p"
	all := []personGrant{{Kind: "*", ID: "*"}}
	owner := &Person{Email: "owner@example.com", Owner: true, Roles: []string{"operator"}, Grants: all}
	full := &Person{Email: "full@example.com", Roles: []string{"operator"}, Grants: all}
	service := &Person{Email: "site-agents", Roles: []string{"operator"}, Grants: all}
	people := &peopleSnapshot{byEmail: map[string]*Person{owner.Email: owner, full.Email: full, service.Email: service}}
	const rule, site, choice = `{"ruleWatch":1}`, `{"siteAccessKeys":["k"]}`, `{"productChoice":{"options":["A","B"]}}`
	for _, c := range []struct {
		name, data string
		q          Request
		refused    bool
	}{
		{"test rule, the owner", rule, Request{person: owner}, false},
		{"test rule, a full-access person", rule, Request{person: full}, false},
		{"test rule, the owner's outside agent", rule, Request{person: owner, hubFleet: &hubFleetCall{}, hubProject: project}, true},
		{"test rule, a full-access person's outside agent", rule, Request{person: full, hubFleet: &hubFleetCall{}, hubProject: project}, true},
		{"test rule, the owner's run", rule, Request{person: owner, agent: "execution:x"}, true},
		{"test rule, a service credential", rule, Request{person: service}, true},
		{"site access, the owner", site, Request{person: owner}, false},
		{"site access, a full-access person", site, Request{person: full}, true},
		{"site access, the owner's outside agent", site, Request{person: owner, hubFleet: &hubFleetCall{}, hubProject: project}, true},
		{"site access, the owner's run", site, Request{person: owner, agent: "execution:x"}, true},
		{"ordinary choice, the owner's outside agent", choice, Request{person: owner, hubFleet: &hubFleetCall{}, hubProject: project}, false},
		{"ordinary choice, a service credential", choice, Request{person: service}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			row := db.Question{ID: "q", Kind: db.QuestionKindOperatorDecision, ProjectID: &project, Data: []byte(c.data)}
			c.q.peopleView = people
			refused := false
			func() {
				// There is no database here: a question no check refused goes on to its approval lookup, which panics.
				defer func() { _ = recover() }()
				var denied *HTTPError
				refused = errors.As(questionAnswerAuthority(&c.q, row), &denied) && denied.Code == 403
			}()
			if refused != c.refused {
				t.Fatalf("refused %v, want %v", refused, c.refused)
			}
			if c.data == choice {
				return
			}
			if may, err := mayWithdrawQuestion(&c.q, row); err != nil || may == c.refused {
				t.Fatalf("may withdraw %v (%v), want %v", may, err, !c.refused)
			}
		})
	}
}
