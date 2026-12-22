package main

import (
	"strings"
	"testing"
)

func TestZeroShareKeepsStopBudgetAndMarksLimitRoute(t *testing.T) {
	c := &candidate{Skipped: "busy", Cause: "host:x:concurrency", stopBudget: &budgetStop{"b1", "Budget reached"}}
	excludeShare(c)
	if !c.Stop || !strings.HasPrefix(c.Cause, "budget:") || c.Skipped != "Budget reached" {
		t.Errorf("stop budget lost: %+v", c)
	}
	c = &candidate{Skipped: "limit", Cause: "subscription:s:limit"}
	if shareExcludable(c) {
		t.Error("a limit wait keeps its own cause")
	}
}
