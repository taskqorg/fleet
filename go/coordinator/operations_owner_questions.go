package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	ownerQuestionRule  = "owner-question-routing"
	ownerQuestionCause = digestCausePrefix + ownerQuestionRule + ":"
)

type ownerQuestionSignals struct {
	known                             bool
	day                               string
	asked, technical, withdrawn, open int
	oldest                            time.Duration
	classes                           map[string]int
	findings                          []contract.Finding
}

func readOwnerQuestionSignals(q *Request, at time.Time, project *string) (ownerQuestionSignals, error) {
	owner := ownerEmail(q)
	if owner == "" {
		return ownerQuestionSignals{}, nil
	}
	rows, known, err := readDigestSignal(q, "owner questions", func() ([]db.RulesOwnerQuestionsRow, error) {
		return q.db().RulesOwnerQuestions(q.ctx(), db.RulesOwnerQuestionsParams{
			OwnerEmail: owner, ObservedAt: tstz(at), ProjectID: project, CausePrefix: ownerQuestionCause,
		})
	})
	signals := ownerQuestionSignals{known: known, day: at.UTC().Format(time.DateOnly), classes: map[string]int{}}
	for _, row := range rows {
		technical := row.Blocker == "technical"
		if row.AskedToday {
			signals.asked++
			signals.classes[ownerQuestionClass(row.Blocker, row.Escalation)]++
			if technical {
				signals.technical++
			}
		}
		if isTrue(row.WithdrawnToday) {
			signals.withdrawn++
		}
		if row.IsOpen {
			signals.open++
			signals.oldest = max(signals.oldest, at.Sub(row.AskedAt))
		}
		if isTrue(row.Finding) {
			signals.findings = append(signals.findings, ownerQuestionFinding(row, technical))
		}
	}
	return signals, err
}

func ownerQuestionFinding(row db.RulesOwnerQuestionsRow, technical bool) contract.Finding {
	code := firstString(deref(row.Code), row.ID)
	reason := "was withdrawn unanswered"
	if technical {
		reason = "has a technical blocker"
		if isTrue(row.Withdrawn) {
			reason += " and was withdrawn unanswered"
		}
	}
	message := fmt.Sprintf("Owner-addressed question %s %s. Investigate the routing and track the fix.", code, reason)
	return contract.Finding{
		Rule: ownerQuestionRule, Subject: code, Cause: ownerQuestionCause + row.ID,
		ProjectId: row.ProjectID, Text: &message, Value: 1, Exemplars: []string{code},
	}
}

func ownerQuestionClass(blocker, escalation string) string {
	return firstString(blocker, "unclassified") + "/" + firstString(escalation, "unclassified")
}

func (s ownerQuestionSignals) summary(budget int) string {
	if !s.known {
		return "Owner questions: unknown"
	}
	line := fmt.Sprintf("Owner questions %s UTC: %d asked (%d technical), %d withdrawn unanswered, %d open",
		s.day, s.asked, s.technical, s.withdrawn, s.open)
	if s.open > 0 {
		line += fmt.Sprintf(" (oldest %s)", s.oldest.Round(time.Minute))
	}
	var details strings.Builder
	classes := slices.Sorted(maps.Keys(s.classes))
	for i, class := range classes {
		item := fmt.Sprintf(", %s %d", strings.Join(strings.Fields(class), " "), s.classes[class])
		var reserve int
		if i+1 < len(classes) {
			reserve = len(fmt.Sprintf(", +%d classes", len(classes)-i-1))
		}
		if len(line)+details.Len()+len(item)+reserve > budget {
			more := fmt.Sprintf(", +%d classes", len(classes)-i)
			if len(line)+details.Len()+len(more) <= budget {
				details.WriteString(more)
			}
			break
		}
		details.WriteString(item)
	}
	return line + details.String()
}
