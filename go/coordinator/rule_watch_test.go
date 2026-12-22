package main

import (
	"strings"
	"testing"
)

// TestRuleWatchChanges: which merged changes of the PostgreSQL test rule are asked about (fleet.md#tests).
func TestRuleWatchChanges(t *testing.T) {
	const list = "# head\na_test.go\nb_test.go\n"
	const rule = "package main\n\nimport \"testing\"\n\nfunc TestDesignRules(t *testing.T) { designCheckPGTestFiles(t) }\n\n// words\nfunc designCheckPGTestFiles(t *testing.T) { t.Error(1) }\n\nvar designOther = 1\n"
	const ci = "on: push\njobs:\n  reuse:\n    x: 1\n  # Runs the tests.\n  go:\n    steps:\n      - run: scripts/check.sh go\n  # The app.\n  app:\n    y: 1\n"
	for name, c := range map[string]struct {
		path, before, after string
		want                []string // the start of each change
	}{
		"shrink":              {ruleWatchList, list, "a_test.go\n", nil},
		"list comment":        {ruleWatchList, list, "# other\na_test.go\nb_test.go\n", nil},
		"question code added": {ruleWatchList, list, "a_test.go # Q-FLT-7\nb_test.go\n", nil},
		"swap":                {ruleWatchList, list, "a_test.go\nc_test.go # Q-FLT-7\n", []string{"lets more tests use the test database: c_test.go (names Q-FLT-7)"}},
		"four added":          {ruleWatchList, list, list + "c_test.go\nd_test.go\ne_test.go\nf_test.go\n", []string{"lets more tests use the test database: c_test.go, d_test.go and 2 more"}},
		"rule comment":        {ruleWatchTest, rule, strings.Replace(rule, "// words", "// other", 1), nil},
		"other design code":   {ruleWatchTest, rule, strings.Replace(rule, "Other = 1", "Other = 2", 1), nil},
		"rule weakened":       {ruleWatchTest, rule, strings.Replace(rule, "t.Error(1)", "t.Log(1)", 1), []string{"changes the check"}},
		"rule not called":     {ruleWatchTest, rule, strings.Replace(rule, "{ designCheckPGTestFiles(t) }", "{}", 1), []string{"changes the check"}},
		"rule not built":      {ruleWatchTest, rule, "//go:build never\n\n" + rule, []string{"changes the check"}},
		"rule file removed":   {ruleWatchTest, rule, "", []string{"changes the check"}},
		"rule row":            {ruleWatchRules, "| S11 | a |\n| S12 | b |\n", "| S11 | a |\n| S12 | c |\n", []string{"changes the check"}},
		"other rule row":      {ruleWatchRules, "| S11 | a |\n| S12 | b |\n", "| S11 | d |\n| S12 | b |\n", nil},
		"app job":             {ruleWatchCI, ci, strings.Replace(ci, "y: 1", "y: 2", 1), nil},
		"go job comments":     {ruleWatchCI, ci, strings.Replace(ci, "    steps:", "    # note\n\n    steps:", 1), nil},
		"go job":              {ruleWatchCI, ci, strings.Replace(ci, "check.sh go", "check.sh app", 1), []string{"changes the go job"}},
		"go job removed":      {ruleWatchCI, ci, strings.Replace(ci, "  go:", "  went:", 1), []string{"changes the go job"}},
		"CODEOWNERS":          {ruleWatchOwners[0], "true", "changed", []string{"changes CODEOWNERS"}},
	} {
		got := ruleWatchChanges(map[string]string{c.path: c.before}, map[string]string{c.path: c.after})
		ok := len(got) == len(c.want)
		for i := range min(len(got), len(c.want)) {
			ok = ok && strings.HasPrefix(got[i], c.want[i])
		}
		if !ok {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// TestRuleWatchSides: a watched file exists on the sides its status says; a rename away is a removal.
func TestRuleWatchSides(t *testing.T) {
	got := ruleWatchSides([]ghCommitFile{
		{Name: "moved.txt", Status: "renamed", Previous: ruleWatchList},
		{Name: ruleWatchCI, Status: "modified"}, {Name: ruleWatchOwners[0], Status: "added"}, {Name: "go/x.go", Status: "modified"},
	})
	if len(got) != 3 || got[ruleWatchList] != [2]bool{true, false} || got[ruleWatchCI] != [2]bool{true, true} || got[ruleWatchOwners[0]] != [2]bool{false, true} {
		t.Fatalf("%v", got)
	}
}

// TestRuleWatchCard: the owner's card keeps the limits of a structured choice and offers Revert first, as the default.
func TestRuleWatchCard(t *testing.T) {
	pr := ghPull{Number: 123456, URL: "https://github.com/taskqorg/fleet/pull/123456"}
	c := ruleWatchChoice(pr, ruleWatchChanges(
		map[string]string{ruleWatchTest: "package a\n\nvar designPGSeeds = 1\n", ruleWatchCI: "  go:\n    a: 1\n"},
		map[string]string{ruleWatchList: "one_long_name_of_a_test_file_test.go\n", ruleWatchOwners[0]: "changed"}))
	if err := validateProductChoiceDetails(nil, ciProject, c); err != nil {
		t.Fatal(err)
	}
	if c.Options[0] != ruleWatchRevert || c.Recommendation.Option != ruleWatchRevert || !strings.Contains(*c.Decision, pr.URL) || strings.HasSuffix(*c.Decision, "…") {
		t.Fatalf("%+v", c)
	}
}
