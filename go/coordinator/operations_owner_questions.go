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
	ownerQuestionCause = digestCausePrefix + ownerQuestionRule
)

type ownerQuestionInstance struct {
	ID        string  `json:"id"`
	Code      string  `json:"code"`
	ProjectID *string `json:"projectId,omitempty"`
	Reason    string  `json:"reason"`
}

type ownerQuestionSignals struct {
	known                                        bool
	day                                          string
	asked, technical, withdrawn, open, infoToday int
	oldest                                       time.Duration
	classes                                      map[string]int
	questionIDs                                  []string
	questionCodes                                []string
	instances                                    []ownerQuestionInstance
	findings                                     []contract.Finding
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
	if infoCount, infoErr := q.db().RulesInformationQuestionsToday(q.ctx(), db.RulesInformationQuestionsTodayParams{
		ObservedAt: tstz(at), ProjectID: project,
	}); infoErr == nil {
		signals.infoToday = int(infoCount)
	}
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
			code := firstString(deref(row.Code), row.ID)
			reason := ownerQuestionReason(row, technical)
			signals.questionIDs = append(signals.questionIDs, row.ID)
			signals.questionCodes = append(signals.questionCodes, code)
			signals.instances = append(signals.instances, ownerQuestionInstance{
				ID: row.ID, Code: code, ProjectID: row.ProjectID, Reason: reason,
			})
		}
	}
	if len(signals.instances) > 0 {
		signals.findings = append(signals.findings, ownerQuestionDefectFinding(signals.instances, signals.questionCodes))
	}
	return signals, err
}

func ownerQuestionReason(row db.RulesOwnerQuestionsRow, technical bool) string {
	if !technical {
		return "was withdrawn unanswered"
	}
	if isTrue(row.Withdrawn) {
		return "has a technical blocker and was withdrawn unanswered"
	}
	return "has a technical blocker"
}

func ownerQuestionDefectFinding(instances []ownerQuestionInstance, codes []string) contract.Finding {
	message := fmt.Sprintf("Owner-addressed %s (%s) routed with a technical blocker or withdrawn unanswered. Investigate the routing and track the fix.",
		pluralWord(len(instances), "question", fmt.Sprintf("%d questions", len(instances))), previewCodes(codes, 6))
	return contract.Finding{
		Rule: ownerQuestionRule, Subject: ownerQuestionRule, Cause: ownerQuestionCause,
		Text: &message, Value: float64(len(instances)), Exemplars: slices.Clone(codes),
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
	if s.infoToday > 0 {
		line += fmt.Sprintf(", %d info", s.infoToday)
	}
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
