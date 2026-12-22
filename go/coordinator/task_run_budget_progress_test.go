package main

import (
	"strings"
	"testing"
)

func TestTaskProgressInputPreservesMessageAndPurpose(t *testing.T) {
	for _, kind := range []string{"writer-request-review", "writer", "review"} {
		result := taskProgressInput("Original owner message", &taskProgressAdmission{Kind: kind, Head: "abc1234"})
		if !strings.HasPrefix(result, "Original owner message") || !strings.Contains(result, "abc1234") || !strings.Contains(result, "review") {
			t.Fatalf("%s: %q", kind, result)
		}
	}
}
