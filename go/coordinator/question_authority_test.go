package main

import (
	"errors"
	"testing"

	"fleet/coordinator/db"
)

// Questions that carry an owner-only decision refuse everyone below that authority, whatever project access they hold.
func TestOwnerOnlyQuestionsRefuseOthers(t *testing.T) {
	project := "p"
	fullAccessPerson := &Person{Email: "full@example.com", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "*"}}}
	projectPerson := &Person{Email: "op@example.com", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}}}
	for _, c := range []struct {
		name, data, agent string
		person            *Person
	}{
		{"site access, full access", `{"siteAccessKeys":["k"]}`, "", fullAccessPerson},
		{"site access, project operator", `{"siteAccessKeys":["k"]}`, "", projectPerson},
		{"design offer, project operator", `{"designOffer":{}}`, "", projectPerson},
		{"experiment budget, project operator", `{"experimentId":"e","budget":{"usd":1}}`, "", projectPerson},
		{"test rule, agent with full access", `{"ruleWatch":1}`, "execution:x", fullAccessPerson},
	} {
		t.Run(c.name, func(t *testing.T) {
			row := db.Question{ID: "q", Kind: db.QuestionKindOperatorDecision, ProjectID: &project, Data: []byte(c.data)}
			defer func() {
				if r := recover(); r != nil { // no database here: a missed check goes on to the approval lookup
					t.Fatal("the question was not refused")
				}
			}()
			var denied *HTTPError
			if err := questionAnswerAuthority(&Request{person: c.person, agent: c.agent}, row); !errors.As(err, &denied) || denied.Code != 403 {
				t.Fatalf("got %v, want a 403", err)
			}
		})
	}
}
