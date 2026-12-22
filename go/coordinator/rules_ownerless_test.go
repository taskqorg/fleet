package main

import (
	"strings"
	"testing"
)

func TestOwnerlessFindingText(t *testing.T) {
	one, ok := ownerlessFinding([]int64{7})
	if !ok || *one.Text != "1 open Problem has had no owner bot for over 1h0m0s: P-7. Read each with problem_get and give it an actor." {
		t.Fatalf("one = %v %v", ok, one.Text)
	}
	seqs := make([]int64, 23)
	for i := range seqs {
		seqs[i] = int64(i + 1)
	}
	many, _ := ownerlessFinding(seqs)
	if len(many.Exemplars) != 23 || !strings.Contains(*many.Text, "P-20 and 3 more.") || strings.Contains(*many.Text, "P-21") {
		t.Fatalf("many = %s", *many.Text)
	}
	if _, ok := ownerlessFinding(nil); ok {
		t.Fatal("no ownerless Problem, no finding")
	}
}
