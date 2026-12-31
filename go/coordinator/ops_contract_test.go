package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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

	t.Run("atlas label cache masks repeated labels and matches direct redaction", func(t *testing.T) {
		labels := atlasLabels{}
		if got := labels.label(""); got != nil {
			t.Fatalf("empty label = %q, want nil", *got)
		}
		// Invented credential shape matching the shared GitHub token pattern.
		secret := "token ghp_aaaaaaaaaaaaaaaaaaaaaaaa"
		wantSecret := contract.RedactSecrets(secret)
		if strings.Contains(wantSecret, "ghp_") {
			t.Fatalf("expected secret pattern to redact %q, got %q", secret, wantSecret)
		}
		first := labels.label(secret)
		second := labels.label(secret)
		if first == nil || second == nil || *first != wantSecret || *second != wantSecret {
			t.Fatalf("repeated secret label = (%v, %v), want %q", first, second, wantSecret)
		}
		plain := "pds18"
		if a, b := labels.label(plain), labels.label(plain); a == nil || b == nil || *a != plain || *b != plain {
			t.Fatalf("repeated plain label = (%v, %v), want %q", a, b, plain)
		}
		at := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
		since := at.Add(-2 * time.Minute).UnixMilli()
		if got := atlasStart(&contract.AtlasViewRequest{Day: ptr(true), Since: &since}, at); !got.Equal(at.Add(-2 * time.Minute)) {
			t.Fatalf("atlasStart with since = %v, want %v", got, at.Add(-2*time.Minute))
		}
		older := at.Add(-48 * time.Hour).UnixMilli()
		if got := atlasStart(&contract.AtlasViewRequest{Day: ptr(true), Since: &older}, at); !got.Equal(at.Add(-atlasDay)) {
			t.Fatalf("atlasStart with older since = %v, want %v", got, at.Add(-atlasDay))
		}
	})
}
