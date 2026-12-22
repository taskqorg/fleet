package main

import (
	"testing"
)

func TestClassifyCauseString(t *testing.T) {
	if code, _ := ClassifyCauseString("placement:review:binding"); code != RefusalPlacementReviewBinding {
		t.Fatalf("expected RefusalPlacementReviewBinding, got %q", code)
	}
	if def, ok := LookupRefusalCause(RefusalPlacementReviewBinding); !ok || def.Class != ClassDefect {
		t.Fatalf("expected placement:review:binding to be ClassDefect, got %+v", def)
	}
	// A zero share is a wait, not a setting refusal: a pipeline reviewer or Lab step must not fail on it.
	if code, _ := ClassifyCauseString(balanceSharesCause); code != RefusalPlacementBalanceShares || !passingCause(balanceSharesCause) {
		t.Fatalf("expected the zero-share cause to be passing, got %q", code)
	}
	if code, _ := ClassifyCauseString("placement:unknown:extra:parts"); code != "" {
		t.Fatalf("unknown placement cause should not default to intended, got %q", code)
	}
}
