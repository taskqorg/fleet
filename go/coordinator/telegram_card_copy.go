package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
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

var (
	telegramCardHeading = regexp.MustCompile(`(?im)^[ \t*#]*(?:Суть|Варианты|Последствия|Рекомендация|Summary|Options|Consequences|Recommendation)[ \t*:]*$`)
	telegramOptionRef   = regexp.MustCompile(`(?i)(?:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|[0-9a-f]{7,}|(?:[a-z][a-z0-9+.-]*://|/(?:results|artifacts)/)[^\s<>]+)`)
	telegramCardEmoji   = regexp.MustCompile(`[\x{1F000}-\x{1FAFF}\x{2600}-\x{27BF}\x{FE0F}\x{200D}]`)
)

func telegramCardContext(text string) string {
	return strings.TrimSpace(telegramCardHeading.ReplaceAllString(telegramCardEmoji.ReplaceAllString(text, ""), ""))
}

func telegramCardOptionText(text string) string {
	// Consume embedded JSON as a unit. Its values must not reach any text sink.
	var clean strings.Builder
	for {
		i := strings.IndexAny(text, "{[")
		if i < 0 {
			clean.WriteString(text)
			break
		}
		clean.WriteString(text[:i])
		decoder := json.NewDecoder(strings.NewReader(text[i:]))
		var raw json.RawMessage
		if decoder.Decode(&raw) == nil {
			text = text[i+int(decoder.InputOffset()):]
			clean.WriteByte(' ')
		} else {
			clean.WriteByte(text[i])
			text = text[i+1:]
		}
	}
	text = mdLink.ReplaceAllString(clean.String(), "$1")
	text = telegramOptionRef.ReplaceAllString(text, "")
	return strings.Join(strings.Fields(tgPlain(telegramCardContext(text))), " ")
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
	text = decisionCardCopy(text)
	clean := func(text string) string {
		text = telegramInternalRef.ReplaceAllString(text, "")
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

func telegramKeyRequestCopy(options []byte, lang string) string {
	var key struct{ Connection string }
	if json.Unmarshal(options, &key) == nil && connName.MatchString(key.Connection) {
		return say(lang, "decisionAddKey", key.Connection)
	}
	return say(lang, "decisionAct", "")
}

func telegramAnswerCopy(kind, answer, lang string) string {
	if kind == "secret" {
		if answer == "decline" {
			return say(lang, "decisionKeyDeclined", "")
		}
		var key struct{ Connection, State string }
		if json.Unmarshal([]byte(answer), &key) == nil && key.State == "active" && connName.MatchString(key.Connection) {
			return say(lang, "decisionKeyActive", key.Connection)
		}
		return say(lang, "decisionAnswerDetails", "")
	}
	if jsonText := strings.TrimSpace(answer); strings.HasPrefix(jsonText, "{") || strings.HasPrefix(jsonText, "[") {
		if json.Valid([]byte(jsonText)) {
			return say(lang, "decisionAnswerDetails", "")
		}
	}
	return telegramCardExcerpt(telegramCardText(answer, lang), 300)
}

func telegramAnswerHistory(q *Request, question, kind, answer, actor string, at *time.Time, lang, zone string) (*telegramCardAnswer, error) {
	who := say(lang, "decisionUnknownActor", "")
	by, err := answererOf(q, question, actor)
	if err != nil {
		return nil, err
	}
	who = firstString(by, who)
	when := say(lang, "decisionUnknownTime", "")
	if at != nil {
		when = telegramCardTime(*at, lang, zone)
	}
	return &telegramCardAnswer{Value: answer, Copy: telegramAnswerCopy(kind, answer, lang), Actor: who, When: when}, nil
}

func telegramCloseCard(q *Request, spec *telegramCardSpec, x db.TelegramQuestionsEndedRow, email string) error {
	spec.QuestionVersion = ""
	if x.State != "answered" {
		spec.Withdrawn = true
		return nil
	}
	zone := ""
	if email != "" {
		settings, err := personSettings(q, email)
		if err != nil {
			return err
		}
		zone = settings.Timezone
	}
	var err error
	if spec.Answer, err = telegramAnswerHistory(q, x.ID, x.Kind, x.Answer, x.AnsweredBy, x.AnsweredAt, spec.Language, zone); err != nil {
		return err
	}
	receipts, err := answerReceipts(q, []string{x.ID})
	if err != nil {
		return err
	}
	if row, ok := receipts[x.ID]; ok {
		// A reply to a receipt retries the version that was answered.
		stored, _ := jsonAs[storedQuestionReceipt](row.Receipt)
		spec.QuestionVersion = telegramQuestionRevision(questionVersionTime(x.ID, stored.Version))
		receipt := questionReceiptView(row)
		lang := spec.Language
		facts := []string{say(lang, "decisionRecorded", "")}
		if receipt.OnBehalfOf != nil {
			facts = append(facts, say(lang, "decisionOnBehalf", *receipt.OnBehalfOf))
		}
		switch deref(receipt.Channel) {
		case "hub":
			facts = append(facts, "Hub")
		case "telegram":
			facts = append(facts, "Telegram")
		case "web":
			facts = append(facts, "Web")
		case "agent":
			facts = append(facts, "Fleet")
		default:
			facts = append(facts, say(lang, "decisionUnknownChannel", ""))
		}
		if isTrue(receipt.AgentParticipationUnknown) {
			facts = append(facts, say(lang, "decisionAgentUnconfirmed", ""))
		}
		switch receipt.DeliveryState {
		case "delivered":
			facts = append(facts, say(lang, "decisionTransferred", deref(receipt.Recipient)+" · "+telegramCardTime(*row.DeliveredAt, lang, zone)))
		case "read":
			facts = append(facts, say(lang, "decisionRead", ""))
		case "pending":
			facts = append(facts, say(lang, "decisionAwaitingDelivery", ""))
		case "undelivered":
			delivery := say(lang, "decisionUndelivered", "")
			if row.Status == "no task worker or PM session" {
				delivery += " · " + say(lang, "decisionNoRecipient", "")
			}
			facts = append(facts, delivery)
		case "unknown":
			facts = append(facts, say(lang, "decisionDeliveryUnknown", ""))
		}
		if receipt.ReworkNote == nil {
			facts = append(facts, say(lang, "decisionNoNote", ""))
		} else {
			note := *receipt.ReworkNote
			label := say(lang, "decisionRemark", "")
			if utf8.RuneCountInString(note) > 300 {
				label += " · " + say(lang, "decisionRemarkShortened", "")
				spec.FleetURL = telegramFleetLink("/questions/", firstString(spec.Code, x.ID))
			}
			facts = append(facts, label+" · “"+clip(note, 300)+"”")
		}
		spec.Answer.Receipt = " · " + strings.Join(facts, " · ")
	}
	return nil
}

func telegramAcceptanceOutcome(text string) string {
	text = strings.TrimSpace(text)
	for _, prefix := range []string{"Результат:", "Исходное описание результата:", "Delivered:", "Outcome:"} {
		if strings.HasPrefix(strings.ToLower(text), strings.ToLower(prefix)) {
			text = strings.TrimSpace(text[len(prefix):])
			break
		}
	}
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

var telegramSentenceEnd = regexp.MustCompile(`[.!?][”»"]?\s+\p{Lu}`)

func telegramCardSubstance(text string) string { return telegramCardSentences(text, 2) }

// telegramCardSummary: a work-stall card keeps everything through its cause line, wherever sentence ends fall in the title.
func telegramCardSummary(text string, stall bool) string {
	if stall {
		for _, lang := range []string{"en", "ru"} {
			label := strings.SplitN(telegramWords[lang]["stall_cause"], "%s", 2)[0]
			if i := strings.Index(text, label); i >= 0 {
				end := len(text)
				if j := strings.Index(text[i:], "\n"); j >= 0 {
					end = i + j
				}
				return telegramCardExcerpt(strings.Join(strings.Fields(text[:end]), " "), 400)
			}
		}
	}
	return telegramCardSubstance(text)
}

// telegramCardSentences keeps the first n sentences.
func telegramCardSentences(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	if ends := telegramSentenceEnd.FindAllStringIndex(text, n); len(ends) == n {
		end := ends[n-1]
		for _, r := range text[end[0]:end[1]] {
			if unicode.IsSpace(r) {
				break
			}
			end[0] += len(string(r))
		}
		text = text[:end[0]]
	}
	return telegramCardExcerpt(text, 400)
}

func telegramWaitingCopy(waiting []string, task, lang string) string {
	if len(waiting) == 0 {
		return ""
	}
	others := slices.DeleteFunc(slices.Clone(waiting), func(code string) bool { return code == task })
	if len(others) == 0 {
		return say(lang, "decisionCurrentTaskWaiting", "")
	}
	return say(lang, "decisionWaiting", strings.Join(others, ", "))
}

func telegramMaterialWait(text, lang string) string {
	switch choiceCopyKey(text) {
	case choiceCopyKey(say(lang, "decisionWait", "")), "the decision stays open", "the design stays open",
		"without an answer, this decision stays open",
		"решение останется открытым", "выбор дизайна останется открытым":
		return ""
	default:
		return text
	}
}

func telegramAcceptanceSummary(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang string) (string, error) {
	withNotice := func(summary string) string {
		if data.FailedCheckExecutionID == "" {
			return summary
		}
		failed := telegramCardExcerpt(strings.TrimSpace(data.FailedCheckSummary), 400)
		if failed == "" {
			return summary
		}
		notice := "not checked: " + failed
		if strings.Contains(summary, notice) {
			return summary
		}
		if summary == "" {
			return notice
		}
		return summary + "\n" + notice
	}
	if p := data.presentation(lang); p != nil {
		if summary := telegramAcceptanceOutcome(p.Summary); summary != "" {
			return withNotice(telegramCardSubstance(summary)), nil
		}
	}
	offered, err := q.db().TaskAcceptanceContext(q.ctx(), []string{row.ID})
	if err != nil {
		return "", err
	}
	var summary string
	if len(offered) > 0 {
		o := offered[0]
		report := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(o.Report), deref(row.TaskCode)))
		report = strings.TrimLeft(report, ".: \t\r\n")
		summary, _ = acceptanceReport(report)
		if strings.HasPrefix(strings.ToLower(strings.TrimLeft(report, "#* ")), "delivered the diagnosis-only outcome") {
			if i := strings.IndexAny(report, ".\n"); i >= 0 {
				substance, _ := acceptanceReport(report[i+1:])
				summary = firstString(substance, summary)
			}
		}
		summary = firstString(telegramAcceptanceOutcome(summary), telegramAcceptanceOutcome(acceptanceExcerpt(o.ArtifactSummary)))
	}
	if data.Delivery != nil {
		summary = firstString(summary, telegramAcceptanceOutcome(data.Delivery.Title))
	}
	source := telegramAcceptanceOutcome(row.Text)
	if strings.Trim(source, " .:\t\r\n") == deref(row.TaskCode) {
		source = ""
	}
	summary = telegramCardSubstance(firstString(summary, source))
	if summary == "" {
		if row.TaskOutcome == "" {
			return withNotice(say(lang, "decisionNoOutcome", "")), nil
		}
		summary = say(lang, "decisionExpected", telegramCardSubstance(row.TaskOutcome))
	}
	if lang == "ru" {
		summary += " (" + say(lang, "decisionSourceLanguage", "") + ")"
	}
	return withNotice(summary), nil
}
