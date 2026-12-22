package main

import "testing"

// Requirement: a finite condition distinguishes nonselection from bad evidence.
// Risk: truthy values, missing answers or undeclared enum strings silently skip qualified work.
func TestPipelineConditionDecision(t *testing.T) {
	boolean := doc{"kind": "boolean", "source": doc{"step": "route", "path": []any{"result", "review"}}, "equals": true}
	enum := doc{"kind": "enum", "source": doc{"step": "route", "path": []any{"action"}}, "domain": []any{"retain_candidate", "qualified_review"}, "equals": "qualified_review"}
	for _, c := range []struct {
		name, outcome, reason string
		rule                  doc
		output                any
	}{
		{"true", "selected", "condition_true", boolean, doc{"result": doc{"review": true}}},
		{"false", "not_selected", "condition_false", boolean, doc{"result": doc{"review": false}}},
		{"missing", "blocked", "condition_missing", boolean, doc{"result": doc{}}},
		{"null", "blocked", "condition_null", boolean, doc{"result": doc{"review": nil}}},
		{"string-false", "blocked", "condition_type", boolean, doc{"result": doc{"review": "false"}}},
		{"numeric-zero", "blocked", "condition_type", boolean, doc{"result": doc{"review": float64(0)}}},
		{"bad-parent", "blocked", "condition_type", boolean, doc{"result": []any{true}}},
		{"enum-true", "selected", "condition_true", enum, doc{"action": "qualified_review"}},
		{"enum-false", "not_selected", "condition_false", enum, doc{"action": "retain_candidate"}},
		{"enum-unknown", "blocked", "condition_domain", enum, doc{"action": "probably"}},
		{"unconditional", "selected", "unconditional", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			when, err := parsePipelineWhen(c.rule)
			if err != nil {
				t.Fatal(err)
			}
			d := pipelineConditionDecision(when, c.output, 123)
			if string(d.Outcome) != c.outcome || string(d.Reason) != c.reason || d.EvaluatedAtMs != 123 || !labSha.MatchString(d.RuleSha256) {
				t.Fatalf("decision: %#v", d)
			}
			if c.name == "false" && (d.ObservedBoolean == nil || *d.ObservedBoolean) {
				t.Fatal("false observation was omitted or changed")
			}
		})
	}
	negative := doc{"kind": "boolean", "source": doc{"step": "route", "path": []any{"review"}}, "equals": false}
	when, _ := parsePipelineWhen(negative)
	if d := pipelineConditionDecision(when, doc{"review": false}, 1); d.Outcome != "selected" {
		t.Fatal("exact equality to false was treated as nonselection", d)
	}
}
