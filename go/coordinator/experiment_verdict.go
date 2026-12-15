package main

import (
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The grammar is docs/contracts/task-lifecycle.md (experiment tasks): a labelled line; non-empty means at least one
// letter or digit; Verdict is a status and one more word, with Markdown link URLs dropped. Evidence quality is not judged.
var (
	contentWord = regexp.MustCompile(`[\p{L}\p{N}]+`)
	// Markdown that is not text: autolinks, HTML tags, reference labels and bare URLs.
	markdownNoise = regexp.MustCompile("<[a-zA-Z][a-zA-Z0-9+.-]*:[^>\\s]*>|</?[a-zA-Z][^>\n]*>|\\]\\[[^\\]]*\\]|\\bhttps?://\\S*")
	// An HTML comment, which may span lines or stay unclosed, is removed from the whole report first.
	htmlComment = regexp.MustCompile(`(?s)<!--.*?(?:-->|$)`)
	// A label starts its line after Markdown markers: list bullets or numbers, quotes, headings, emphasis, code.
	labelPrefix = "^[ \t]*(?:(?:[-*+>#_`]|\\d+[.)])[ \t]*)*"
)

// markdownText: a value without Markdown that is not text. A link keeps its text and drops its destination, whose
// parentheses may nest.
func markdownText(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if strings.HasPrefix(v[i:], "](") {
			depth, j := 0, i+1
			for ; j < len(v); j++ {
				if v[j] == '\\' {
					j++ // an escaped character, a parenthesis included, is part of the destination
				} else if v[j] == '(' {
					depth++
				} else if v[j] == ')' {
					if depth--; depth == 0 {
						break
					}
				}
			}
			b.WriteString("] ") // the gap keeps a following link apart from this one
			i = j
			continue
		}
		b.WriteByte(v[i])
	}
	return markdownNoise.ReplaceAllString(b.String(), " ")
}

const (
	experimentVerdictCode   = "experiment_verdict_missing"
	experimentRefusalPrefix = "This is an experiment task: no verdict, no close."
)

// experimentRefused: err is the verdict owner's refusal, with the missing parts in its message.
func experimentRefused(err error) (*HTTPError, bool) {
	var refused *HTTPError
	return refused, errors.As(err, &refused) && refused.Code == 409 && strings.HasPrefix(refused.Msg, experimentRefusalPrefix)
}

// experimentVerdictMissing: the parts an experiment report lacks (specq engineering/task-planning.md#experiment-tasks).
func experimentVerdictMissing(summary string) []string {
	summary = htmlComment.ReplaceAllString(summary, " ")
	// A field's value stays on its own line: a blank field never takes the next line.
	field := func(label string) (string, bool) {
		m := regexp.MustCompile(`(?im)` + labelPrefix + label + "[ \t*_`]*:[ \t*_]*(.*)$").FindStringSubmatch(summary)
		if m == nil {
			return "", false
		}
		return m[1], true
	}
	words := func(label string) []string {
		v, _ := field(label)
		return contentWord.FindAllString(strings.ToLower(markdownText(v)), -1)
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
		stored, err := q.db().TaskLatestSucceededReportSummary(q.ctx(), &taskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		summary = &stored
	}
	if missing := experimentVerdictMissing(deref(summary)); len(missing) > 0 {
		return fail(409, experimentRefusalPrefix+" The work report lacks: "+strings.Join(missing, "; ")+".")
	}
	return nil
}
