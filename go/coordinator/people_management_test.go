package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

func TestHumanGrantAndPromotionAuthority(t *testing.T) {
	const email = "architect@trial.test"
	const machineAlias = "invented-machine-client-id"
	raw := []byte(`[
		{"email":"owner@trial.test","roles":["architect"],"owner":true},
		{"email":"machine-test","roles":["operator"],"AccessCommonName":"invented-machine-client-id","grants":[{"kind":"*"}]}
	]`)
	base := &contract.PeopleUpdateRequest{Email: email, Roles: []string{"architect"}, Projects: []string{"*"}, PersonalLab: ptr(true)}
	next, err := updateHuman(nil, raw, email, base)
	if err != nil {
		t.Fatal(err)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(next, &rows); err != nil || len(rows) != 3 {
		t.Fatalf("unexpected roster: %s, %v", next, err)
	}
	p, err := personRow(rows[2])
	if err != nil {
		t.Fatal(err)
	}
	if fullAccess(p) || !hasPersonalLab(p) || !mayAccessProjectID(p, "future-project") || scopeOf(p).ProjectIDs != "*" {
		t.Fatalf("wrong architect authority: %+v", p)
	}
	if err := labPromotionAuthority(&Request{person: p}); err != nil {
		t.Fatal(err)
	}
	machine, err := personRow(rows[1])
	if err != nil || machine.AccessCommonName != machineAlias {
		t.Fatalf("the machine mapping changed: %v", err)
	}
	if err := labPromotionAuthority(&Request{person: machine}); err == nil {
		t.Fatal("full-access grant substituted for the architect role")
	}
	if strings.Contains(string(jsonBytes(redactPeople(next))), machineAlias) {
		t.Fatal("redaction missed the case-insensitive machine mapping")
	}
	base.Roles = []string{"operator"}
	updated, err := updateHuman(nil, raw, email, base)
	if err != nil {
		t.Fatalf("operator wildcard could not be set: %v", err)
	}
	var saved []json.RawMessage
	if err := json.Unmarshal(updated, &saved); err != nil {
		t.Fatal(err)
	}
	operator, err := personRow(saved[len(saved)-1])
	if err != nil || !hasAllProjects(operator) || fullAccess(operator) {
		t.Fatalf("operator wildcard expanded past project authority: %v", err)
	}
	// Full access (site-agents) manages humans, never the owner's row.
	ownerRow, _ := personRow(rows[0])
	ownerEdit := &contract.PeopleUpdateRequest{Email: "owner@trial.test", Roles: []string{"operator"}, BaseVersion: peopleRowVersion(ownerRow)}
	if _, err := updateHuman(ownerRow, raw, ownerEdit.Email, ownerEdit); err == nil || !strings.Contains(err.Error(), "managed separately") {
		t.Fatalf("edited the owner's row: %v", err)
	}
}
