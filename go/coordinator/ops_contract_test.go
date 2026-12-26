package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/mcpserve"
)

// Requirement C13 (contracts/ops-<domain>.schema.json is the list of operations the app and agents call). Risk: an operation
// renamed, dropped or added in Go while the app's typed op calls still compile against the old name.
func TestOperationsMatchContract(t *testing.T) {
	for name, op := range operations {
		c, ok := contract.Operations[name]
		_, long := longOperations[name]
		switch {
		case !ok:
			t.Errorf("%s is registered but missing from contracts/ops-<domain>.schema.json", name)
		case c.Long != long || (c.Read && !c.Long) != op.read: // a long read opens its own transactions
			t.Errorf("%s: contract read=%v long=%v, registry read=%v long=%v", name, c.Read, c.Long, op.read, long)
		}
	}
	for name := range contract.Operations {
		if _, ok := operations[name]; !ok {
			t.Errorf("%s is in contracts/ops-<domain>.schema.json but not registered", name)
		}
	}

	t.Run("db_explain discovery and refusal", func(t *testing.T) {
		var accepted []string
		for name := range operations {
			// A request without a person reaches authorization only after the handler accepts the view.
			_, err := dbExplain(&Request{}, &contract.DbExplainRequest{View: name})
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || (httpErr.Code != 400 && httpErr.Code != 403) {
				t.Fatalf("db_explain view %q returned %v, want 400 or 403", name, err)
			}
			if httpErr.Code == 403 {
				accepted = append(accepted, name)
			}
		}
		slices.Sort(accepted)
		want := "Accepted view values are " + strings.Join(accepted, ", ") + "."
		description := mcpserve.List([]string{"db_explain"}, true)[0].Description
		if !strings.HasSuffix(description, want) {
			t.Errorf("discovery: got %q, want suffix %q", description, want)
		}
		_, err := dbExplain(&Request{}, &contract.DbExplainRequest{View: "not_a_view"})
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Code != 400 || !strings.HasSuffix(httpErr.Msg, want) {
			t.Errorf("refusal: got %v, want HTTP 400 ending with %q", err, want)
		}
	})
}
