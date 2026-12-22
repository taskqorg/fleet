package main

import (
	"strings"
	"testing"
)

// TestRuleWatchChanges: which merged changes of the PostgreSQL test rule are asked about (fleet.md#tests).
func TestRuleWatchChanges(t *testing.T) {
	const list = "# head\na_test.go\nb_test.go\n"
	const rule = "package main\n\nimport \"testing\"\n\nfunc TestDesignRules(t *testing.T) { designCheckPGTestFiles(t) }\n\n// words\nfunc designCheckPGTestFiles(t *testing.T) { t.Error(1) }\n\nvar designOther = 1\n"
	const ci = "on: push\njobs:\n  reuse:\n    x: 1\n  # Runs the tests.\n  go:\n    needs: [go-test]\n  go-test:\n    steps:\n      - run: scripts/check.sh go-test\n  # The app.\n  app:\n    y: 1\n"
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
		"go job":              {ruleWatchCI, ci, strings.Replace(ci, "needs: [go-test]", "needs: []", 1), []string{"changes the go job"}},
		"go-test job":         {ruleWatchCI, ci, strings.Replace(ci, "check.sh go-test", "check.sh app", 1), []string{"changes the go job"}},
		"go-test job renamed": {ruleWatchCI, ci, strings.Replace(ci, "  go-test:", "  go-tests:", 1), []string{"changes the go job"}},
		"go-test job removed": {ruleWatchCI, ci, strings.Replace(ci, "  go-test:\n    steps:\n      - run: scripts/check.sh go-test\n", "", 1), []string{"changes the go job"}},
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
		map[string]string{ruleWatchList: "one_long_name_of_a_test_file_test.go\n", ruleWatchOwners[0]: "changed"}), 1798000000000)
	if err := validateProductChoiceDetails(nil, ciProject, c); err != nil {
		t.Fatal(err)
	}
	if c.Options[0] != ruleWatchRevert || c.Recommendation.Option != ruleWatchRevert || !strings.Contains(*c.Decision, pr.URL) || strings.HasSuffix(*c.Decision, "…") {
		t.Fatalf("%+v", c)
	}
	if !strings.Contains(*c.OnSilence, "2026 at") {
		t.Fatalf("the card does not say when silence reverts the change: %s", *c.OnSilence)
	}
	never := ruleWatchChoice(pr, []string{"x"}, 0)
	if err := validateProductChoiceDetails(nil, ciProject, never); err != nil || !strings.Contains(*never.OnSilence, "stays on main") {
		t.Fatalf("%v %s", err, *never.OnSilence)
	}
}

// TestRuleWatchUndone: when the change of a merge is gone from main, and which later merge only takes it back.
func TestRuleWatchUndone(t *testing.T) {
	const strict, loose, other = "  go:\n    a: 1\n", "  go:\n    a: 2\n", "  go:\n    a: 3\n"
	before := map[string]string{ruleWatchList: "a_test.go\n", ruleWatchCI: strict}
	after := map[string]string{ruleWatchList: "a_test.go\nb_test.go\n", ruleWatchCI: loose}
	for name, c := range map[string]struct {
		list, ci   string
		gone, undo bool
	}{
		"still there":         {after[ruleWatchList], loose, false, false},
		"entry left":          {after[ruleWatchList], strict, false, true},
		"all back":            {before[ruleWatchList], strict, true, true},
		"back, list shrunk":   {"", strict + "  app:\n    b: 1\n", true, true},
		"another change":      {before[ruleWatchList], other, false, false},
		"back with new entry": {after[ruleWatchList] + "c_test.go\n", strict, false, false},
	} {
		now := map[string]string{ruleWatchList: c.list, ruleWatchCI: c.ci}
		if got := ruleWatchGone(before, after, now); got != c.gone {
			t.Errorf("%s: gone %v", name, got)
		}
		if got := ruleWatchUndoes(before, after, after, now) && c.ci != loose; got != c.undo {
			t.Errorf("%s: undo %v", name, got)
		}
	}
	rules := map[string]string{ruleWatchRules: "| S12 | a |\n"}
	if ruleWatchUndoes(before, after, rules, map[string]string{ruleWatchRules: "| S12 | b |\n"}) {
		t.Error("a merge that changes another part takes nothing back")
	}
}
