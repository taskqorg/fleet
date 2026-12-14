package main

import "testing"

func TestTaskRunBudgetSetting(t *testing.T) {
	s, _, err := projectSettings(doc{})
	if err != nil || string(s["taskRunBudget"]) != "15" {
		t.Fatalf("default: %v %s", err, s["taskRunBudget"])
	}
	if s, _, err := projectSettings(doc{"taskRunBudget": 0}); err != nil || string(s["taskRunBudget"]) != "0" {
		t.Fatalf("off: %v", err)
	}
	for _, bad := range []any{-1, 2.5, "15"} {
		if _, _, err := projectSettings(doc{"taskRunBudget": bad}); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	if got := taskRunBudgetWait(15); got != "run budget reached (15 runs)" {
		t.Fatal(got)
	}
}
