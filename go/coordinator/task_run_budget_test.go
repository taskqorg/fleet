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

func TestTaskRunBudgetNumberForms(t *testing.T) {
	for raw, want := range map[string]float64{"2.0": 2, "2e0": 2, "0e0": 0, "15": 15} {
		if f, ok := jsonNumber([]byte(raw)); !ok || f != want || f != float64(int(f)) {
			t.Errorf("%s: %v %v", raw, f, ok)
		}
	}
}
