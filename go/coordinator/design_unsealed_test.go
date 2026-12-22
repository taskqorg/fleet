package main

import (
	"testing"
)

func TestDesignChoiceAuthorityFollowsTheGrant(t *testing.T) {
	full := &Person{Email: "site-agents", Grants: []personGrant{{Kind: "*"}}}
	for name, c := range map[string]struct {
		q    *Request
		want bool
	}{
		"the owner":                        {&Request{person: &Person{Email: "owner@example.com", Owner: true}}, true},
		"a machine with a full grant":      {&Request{person: full}, true},
		"an agent acting under that grant": {&Request{person: full, agent: "execution:x"}, true},
		"an architect":                     {&Request{person: &Person{Email: "builder@example.com", Roles: []string{"architect"}}}, false},
		"no authenticated person":          {&Request{}, false},
	} {
		if got := designChoiceAuthority(c.q); got != c.want {
			t.Errorf("%s: authority %v, want %v", name, got, c.want)
		}
	}
}
