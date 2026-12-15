package main

import (
	"errors"
	"regexp"
	"strings"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The grammar is docs/contracts/task-lifecycle.md (experiment tasks): a labelled line; non-empty means at least one
// letter or digit; Verdict is a status and one more word, with Markdown link URLs dropped. Evidence quality is not judged.
var (
	contentWord     = regexp.MustCompile(`[\p{L}\p{N}]+`)
	linkDestination = regexp.MustCompile(`\]\([^)]*\)`)
)

const experimentVerdictCode = "experiment_verdict_missing"

// experimentVerdictMissing: the parts an experiment report lacks (specq engineering/task-planning.md#experiment-tasks).
func experimentVerdictMissing(summary string) []string {
	// A field's value stays on its own line: a blank field never takes the next line.
	field := func(label string) (string, bool) {
		m := regexp.MustCompile(`(?im)^[ \t*_>#-]*` + label + `[ \t*_]*:[ \t*_]*(.*)$`).FindStringSubmatch(summary)
		if m == nil {
			return "", false
		}
		return m[1], true
	}
	words := func(label string) []string {
		v, _ := field(label)
		return contentWord.FindAllString(strings.ToLower(linkDestination.ReplaceAllString(v, "]")), -1)
	}
	var missing []string
	verdict := words("Verdict")
	switch status := append(verdict, "")[0]; status {
	case "confirmed", "refuted", "inconclusive":
		if len(verdict) < 2 {
			missing = append(missing, "evidence against the decision rule on the Verdict line")
		}
		if status == "inconclusive" && len(words("Missing evidence")) == 0 {
			missing = append(missing, "Missing evidence: line (what is missing and how to get it)")
		}
	default:
		missing = append(missing, "Verdict: confirmed, refuted or inconclusive, with evidence against the decision rule")
	}
	if len(words("Recommendation")) == 0 {
		missing = append(missing, "Recommendation: line")
	}
	if _, ok := field("Next tasks"); !ok { // present and empty is an empty list
		missing = append(missing, "Next tasks: line (none is allowed)")
	}
	return missing
}

// experimentRefusal: the one owner of "no verdict, no close" for every route (worker_done, acceptance, delivery
// reconciliation, completion with gap). incoming is the report being submitted; nil reads the task's latest succeeded
// agent work report. A task that is not an experiment, or a report with the verdict, returns nil.
func experimentRefusal(q *Request, taskID string, incoming *string) error {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	if req, _ := taskAcceptancePolicy(t); !req.Experiment {
		return nil
	}
	summary := incoming
	if summary == nil {
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID, ImplementationReport: true, Earlier: true})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			e, err := getExecution(q, latest.ID)
			if err != nil {
				return err
			}
			if e.Report != nil && e.Report.Outcome == "succeeded" {
				summary = e.Report.Summary
			}
		}
	}
	if missing := experimentVerdictMissing(deref(summary)); len(missing) > 0 {
		return fail(409, "This is an experiment task: no verdict, no close. The work report lacks: "+strings.Join(missing, "; ")+".")
	}
	return nil
}
