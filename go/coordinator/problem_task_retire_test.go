package main

import (
	"strings"
	"testing"

	"fleet/coordinator/db"
)

// The brief stays inside the 4,000 code point limit however many problems link; it names Fleet-project codes only.
func TestProblemTaskBriefFitsLimit(t *testing.T) {
	var open []db.ProblemsOpenOfWorkRow
	long := strings.Repeat("x", 3000)
	other := "other-project"
	for i := 0; i < 600; i++ {
		p := db.ProblemsOpenOfWorkRow{Seq: int64(100000 + i), Text: long, ProjectID: ptr(ciProject)}
		if i%2 == 1 {
			p.ProjectID = &other
		}
		open = append(open, p)
	}
	for _, n := range []int{1, 2, 7, 600} {
		b := problemTaskBrief(open[:n])
		if len([]rune(b)) > problemTaskBriefMax || !strings.Contains(b, "P-100000") {
			t.Fatalf("%d problems: %d code points", n, len([]rune(b)))
		}
	}
	if b := problemTaskBrief(open[1:2]); strings.Contains(b, "P-100001") {
		t.Fatalf("another project's problem must not be named: %q", b)
	}
}
