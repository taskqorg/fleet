package main

import (
	"encoding/json"
	"testing"
)

// TestPinsTrialOutcome: done when every variant has a terminal trial; passed only when each succeeded and its check passed.
func TestPinsTrialOutcome(t *testing.T) {
	v := func(s string) *string { return &s }
	runs := []*labRun{{ID: "1", Variant: v("a"), State: "succeeded"}, {ID: "2", Variant: v("b"), State: "succeeded"}}
	pass := []labScore{{Form: "pass_fail", Value: json.RawMessage("true"), TrialIDs: []string{"1"}}, {Form: "pass_fail", Value: json.RawMessage("true"), TrialIDs: []string{"2"}}}
	if st := pinsTrialOutcome([]string{"a", "b"}, runs, pass); !st.Done || !st.Passed {
		t.Fatalf("%+v", st)
	}
	if st := pinsTrialOutcome([]string{"a", "b", "c"}, runs, pass); st.Done || st.Passed {
		t.Fatalf("missing trial: %+v", st)
	}
	if st := pinsTrialOutcome([]string{"a", "b"}, runs, pass[:1]); !st.Done || st.Passed || len(st.Failures) != 1 {
		t.Fatalf("failed check: %+v", st)
	}
	runs[0].State = "failed"
	if st := pinsTrialOutcome([]string{"a", "b"}, runs, pass); !st.Done || st.Passed {
		t.Fatalf("failed run: %+v", st)
	}
}

// TestPinsNoTrialNoPass: an experiment without trials is never done and never passed.
func TestPinsNoTrialNoPass(t *testing.T) {
	if st := pinsTrialOutcome(nil, nil, nil); st.Done || st.Passed {
		t.Fatalf("%+v", st)
	}
}

// TestPinsReview: a CLI proposal may change only config/harness-pins.json.
func TestPinsReview(t *testing.T) {
	if f := pinsReview([]pinsFile{{"config/harness-pins.json", "modified"}}, "cli"); len(f) != 0 {
		t.Fatal(f)
	}
	for name, files := range map[string][]pinsFile{
		"extra file": {{"config/harness-pins.json", "modified"}, {"go/x.go", "added"}},
		"other kind": {{"config/tool-pins.json", "modified"}},
		"removed":    {{"config/harness-pins.json", "removed"}},
		"empty":      nil,
	} {
		if f := pinsReview(files, "cli"); len(f) == 0 {
			t.Errorf("%s: no finding", name)
		}
	}
}
