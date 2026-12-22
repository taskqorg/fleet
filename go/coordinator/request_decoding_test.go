package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"fleet/contract"
)

// Requirement N5 (the request struct is the contract). Risk: encoding/json matches keys without regard to case and
// reads a missing number as 0, so a body acts on another host or run than the one checked, or a stop budget of 0
// cancels a person's work.
func TestRequestDecoding(t *testing.T) {
	var got string
	status := typedOp(func(_ *Request, r *contract.ExecutionStatusRequest) (string, error) {
		got = r.ExecutionId
		return "", nil
	})
	if _, err := status(&Request{body: json.RawMessage(`{"executionId":"mine","executionid":"other"}`)}); err == nil {
		t.Errorf("a differently cased key reached the handler, which saw %q", got)
	}
	if _, err := status(&Request{body: json.RawMessage(`{"executionId":"mine","extra":1}`)}); err != nil || got != "mine" {
		t.Errorf("exact body: %v, saw %q", err, got)
	}
	budget := typedOp(func(*Request, *contract.BudgetSetRequest) (string, error) { return "", nil })
	if _, err := budget(&Request{body: json.RawMessage(`{"scope":"person","scopeId":"a@b","unit":"wall_ms","action":"stop"}`)}); err == nil {
		t.Error("a budget without its limit was accepted")
	}
	if _, err := budget(&Request{body: json.RawMessage(`{"scope":"person","scopeId":"a@b","unit":"wall_ms","limit":0}`)}); err != nil {
		t.Errorf("a budget with limit 0: %v", err)
	}

	receipt, catalogue := reflect.TypeOf(contract.ChildReceipt{}), reflect.TypeOf(contract.AccountCatalogue{})
	for _, c := range []struct {
		name, body string
		t          reflect.Type
		ok         bool
	}{
		{"host body", `{"hostId":"a","executionId":"e","commandId":"c","delegation":{"input":"i","profileId":"p","requestId":"r"},"extra":1}`, receipt, true},
		{"second hostId in another case", `{"hostId":"a","HostID":"b","executionId":"e","commandId":"c","delegation":{"input":"i","profileId":"p","requestId":"r"}}`, receipt, false},
		{"missing executionId", `{"hostId":"a","commandId":"c","delegation":{"input":"i","profileId":"p","requestId":"r"}}`, receipt, false},
		{"another case in a list element", `{"accountId":"a","bindings":[{"name":"x","NAME":"y","executable":"/e","environment":{},"behaviorApproved":true}]}`, catalogue, false},
	} {
		if err := hostKeys([]byte(c.body), c.t); (err == nil) != c.ok {
			t.Errorf("%s: %v, want ok %v", c.name, err, c.ok)
		}
	}
}
