package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"fleet/contract"
)

var (
	telegramChooseOne            = regexp.MustCompile(`(?i)(?:^|[[:space:]])(?:choose (?:one|an option)|select (?:one|an option)|выберите (?:один вариант|вариант|один)):[[:space:]]*`)
	telegramChoiceNumber         = regexp.MustCompile(`(?:^|[[:space:]])([1-9][0-9]*)[.)][[:space:]]+`)
	telegramChoiceRecommendation = regexp.MustCompile(`(?i)(?:^|[[:space:]])(?:I recommend option|recommendation:[[:space:]]*option|рекомендую вариант|рекомендация:[[:space:]]*вариант)[[:space:]]+([1-9][0-9]*)(?:[[:space:].,:!?]|$)`)
	telegramInternalRef          = regexp.MustCompile(`(?i)\b(?:(?:execution|bot):[a-z0-9_-]+|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})\b`)
	telegramISODate              = regexp.MustCompile(`\b[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:\.[0-9]+)?)?(?:Z|[+-][0-9]{2}:[0-9]{2})`)
	telegramAcceptancePrompt     = regexp.MustCompile(`(?i)^(?:(?:delivered|outcome|результат):[[:space:]]*)?(?:do you accept (?:the |this )?(?:delivered )?result|accept the result|принять (?:ли )?(?:предложенный )?результат)`)
)

type telegramNumberedChoice struct {
	summary        string
	options        []string
	recommendation *contract.QuestionRecommendation
}

// Only an explicit choose-one instruction and a complete sequential list
// provide answer values. Incidental numbering in a free-text prompt stays prose.
func telegramNumberedQuestion(kind, text string, stored []string) telegramNumberedChoice {
	var out telegramNumberedChoice
	if kind != "agent_question" || len(stored) != 0 {
		return out
	}
	start := telegramChooseOne.FindStringIndex(text)
	if start == nil {
		return out
	}
	tail := strings.TrimSpace(text[start[1]:])
	rec := telegramChoiceRecommendation.FindStringSubmatchIndex(tail)
	var reason, recommended string
	if rec != nil {
		recommended = tail[rec[2]:rec[3]]
		reason = strings.TrimLeftFunc(tail[rec[3]:], func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(".,:!?—", r) })
		tail = strings.TrimSpace(tail[:rec[0]])
	}
	markers := telegramChoiceNumber.FindAllStringSubmatchIndex(tail, -1)
	if len(markers) < 2 || markers[0][0] != 0 {
		return out
	}
	options := make([]string, 0, len(markers))
	for i, mark := range markers {
		if tail[mark[2]:mark[3]] != strconv.Itoa(i+1) {
			return out
		}
		end := len(tail)
		if i+1 < len(markers) {
			end = markers[i+1][0]
		}
		value := strings.TrimSpace(tail[mark[1]:end])
		if value == "" || len([]rune(value)) > 4000 || slices.Contains(options, value) {
			return out
		}
		options = append(options, value)
	}
	out.options = options
	out.summary = strings.TrimSpace(text[:start[0]])
	if n, err := strconv.Atoi(recommended); err == nil && n <= len(options) {
		out.recommendation = &contract.QuestionRecommendation{Option: options[n-1], Reason: reason}
	}
	return out
}

// A token that does not fit stays behind the Fleet link with the rest of the
// source. An ellipsis never replaces only part of a word.
func telegramCardExcerpt(text string, limit int) string {
	text = strings.TrimSpace(text)
	r := []rune(text)
	if len(r) <= limit {
		return text
	}
	for i := limit - 1; i > 0; i-- {
		if unicode.IsSpace(r[i]) {
			return strings.TrimSpace(string(r[:i])) + "…"
		}
	}
	return "…"
}

func telegramCardSection(lang, key, body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	return "**" + say(lang, key, "") + "**\n" + body
}

func telegramCardParagraphs(lines []string) string {
	return strings.Join(slices.DeleteFunc(lines, func(line string) bool { return strings.TrimSpace(line) == "" }), "\n\n")
}

func telegramCardTime(at time.Time, lang, zone string) string {
	loc := time.UTC
	if zone != "" && zone != "Local" {
		if l, err := time.LoadLocation(zone); err == nil {
			loc = l
		}
	}
	t := at.In(loc)
	date := t.Format("2 Jan 2006, 15:04")
	if lang == "ru" {
		months := [...]string{"января", "февраля", "марта", "апреля", "мая", "июня", "июля", "августа", "сентября", "октября", "ноября", "декабря"}
		date = fmt.Sprintf("%d %s %d, %s", t.Day(), months[t.Month()-1], t.Year(), t.Format("15:04"))
	}
	if loc == time.UTC {
		// Prefix the zone so rich Markdown does not turn the time alone into a date-time for today.
		date = strings.Replace(date, ", ", ", UTC ", 1)
	}
	return date
}

func telegramCardText(text, lang string) string {
	clean := func(text string) string {
		text = telegramInternalRef.ReplaceAllString(text, say(lang, "decisionInternalRef", ""))
		return telegramISODate.ReplaceAllStringFunc(text, func(value string) string {
			at, err := time.Parse(time.RFC3339, value)
			if err != nil {
				at, err = time.Parse("2006-01-02T15:04Z07:00", value)
			}
			if err != nil {
				return say(lang, "decisionUnknownTime", "")
			}
			return telegramCardTime(at, lang, "")
		})
	}
	var out strings.Builder
	end := 0
	for _, link := range mdLink.FindAllStringSubmatchIndex(text, -1) {
		out.WriteString(clean(text[end:link[3]]))
		out.WriteString(text[link[3]:link[1]])
		end = link[1]
	}
	out.WriteString(clean(text[end:]))
	return out.String()
}

func telegramAnswerHistory(q *Request, answer, actor string, at *time.Time, lang, zone string) string {
	who := say(lang, "decisionUnknownActor", "")
	switch {
	case actor == "fleet":
		who = "Fleet"
	case strings.HasPrefix(actor, "execution:"), strings.HasPrefix(actor, "bot:"):
		who = say(lang, "decisionAgentActor", "")
	case actor != "":
		if p := q.peopleSnapshot().person(actor); p != nil {
			who = firstString(telegramCardText(p.Name, lang), say(lang, "decisionPersonActor", ""))
		} else if telegramInternalRef.MatchString(actor) {
			who = say(lang, "decisionAgentActor", "")
		}
	}
	when := say(lang, "decisionUnknownTime", "")
	if at != nil {
		when = telegramCardTime(*at, lang, zone)
	}
	return "✓ " + say(lang, "decisionAnswered", strings.Join([]string{
		telegramCardExcerpt(telegramCardText(answer, lang), 300), who, when,
	}, " · "))
}

func telegramAcceptanceOutcome(text string) string {
	text = strings.TrimSpace(text)
	if telegramAcceptancePrompt.MatchString(text) {
		// A restated question supplies no outcome. Keep any following outcome
		// paragraph in older offers that bundled the prompt and report.
		if i := strings.IndexAny(text, "?\n"); i >= 0 {
			text = strings.TrimSpace(text[i+1:])
		} else {
			return ""
		}
	}
	return text
}
