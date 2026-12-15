package main

import (
	"regexp"
	"strings"
)

// experimentVerdictMissing: the parts an experiment task's hand-in lacks (specq engineering/task-planning.md#experiment-tasks).
// The one owner of this decision; worker_done calls it for a task whose completionRequirements.experiment is true.
func experimentVerdictMissing(summary string) []string {
	line := func(label string) string {
		m := regexp.MustCompile(`(?im)^[\s*_>#-]*` + label + `[\s*_]*:[\s*_]*(.*)$`).FindStringSubmatch(summary)
		if m == nil {
			return ""
		}
		return strings.TrimSpace(m[1])
	}
	var missing []string
	verdict := strings.ToLower(line("Verdict"))
	word, _, _ := strings.Cut(verdict, " ")
	word = strings.Trim(word, ".,;:—-*_`")
	switch word {
	case "confirmed", "refuted", "inconclusive":
		if strings.TrimSpace(strings.TrimPrefix(verdict, word)) == "" {
			missing = append(missing, "evidence against the decision rule on the Verdict line")
		}
		if word == "inconclusive" && line("Missing evidence") == "" {
			missing = append(missing, "Missing evidence: line (what is missing and how to get it)")
		}
	default:
		missing = append(missing, "Verdict: confirmed, refuted or inconclusive, with evidence against the decision rule")
	}
	if line("Recommendation") == "" {
		missing = append(missing, "Recommendation: line")
	}
	if line("Next tasks") == "" {
		missing = append(missing, "Next tasks: line (none is allowed)")
	}
	return missing
}
