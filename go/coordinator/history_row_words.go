package main

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

func historyKindWords(kind contract.HistoryKind) string {
	switch kind {
	case "call":
		return contract.Vocabulary.Glossary["externalAgent"].Label
	case "run", "conversation":
		return strings.ToLower(contract.Vocabulary.Glossary[string(kind)].Label)
	case "lab":
		return "experiment"
	case "access":
		return "access grant"
	default:
		return string(kind)
	}
}

func historyOutcomeWords(outcome contract.HistoryOutcome) string {
	switch outcome {
	case "ok":
		return "done"
	case "running":
		return "working"
	case "info":
		return "asleep"
	default:
		return string(outcome)
	}
}

var historyFailureWords = map[string]string{
	"nothing_delivered": "nothing delivered", "query-refused": "query refused", "bad-query": "query refused",
}
var historySQLWords = map[string]string{
	"42703": "unknown column", "42P01": "unknown table", "42883": "unknown function", "42501": "no permission",
	"42601": "syntax error", "22P02": "invalid value",
}
var historyStatusWords = map[string]string{
	"400": "wrong input", "401": "no access", "403": "no access", "404": "not found", "409": "conflict",
	"413": "too large", "429": "too many calls", "500": "internal error", "502": "service failed",
	"503": "service unavailable", "504": "timed out",
}

var historyModelVersion = regexp.MustCompile(`-(\d+)-(\d+)$`)
var historyProblemLink = regexp.MustCompile(`:?\s*https?://.*$`)
var historyProblemCounts = regexp.MustCompile(`,\s*\d[\d,]* failures? in .*$`)
var historyProblemCode = regexp.MustCompile(`^P-\d+ `)

// historyRowWords receives the already scoped, redacted and attributed entry.
// Only human-facing labels and selected detail fields contribute words.
func historyRowWords(e contract.HistoryEntry, host string) string {
	row := historyRowSentence(e, host)
	if e.Signature != nil {
		row += " " + e.Signature.Work + " " + e.Signature.Whom + " " + historyAgentLabel(deref(e.Signature.Agent))
	}
	if e.Kind == "call" {
		external := contract.Vocabulary.Glossary["externalAgent"]
		row += " " + external.Label + " " + strings.Join(external.Aliases, " ")
		if e.Outcome == "ok" && string(e.Detail["reads"]) == "false" {
			row += " changed"
		}
		if e.Outcome == "failed" {
			row += " " + historySQLWords[jsonPathString(jsonBytes(e.Detail), "sqlState")]
		}
	}
	return row + " " + deref(e.Actor) + " " + historyOutcomeWords(e.Outcome)
}

// The row's time marker has a compact visible age and an exact local tooltip.
func historyTimeWords(at float64, now time.Time, zone *time.Location) string {
	event := time.UnixMilli(int64(at)).In(zone)
	age := max(0, now.Sub(event))
	exact := event.Format("2 Jan 2006 15:04")
	switch {
	case age < 5*time.Second:
		return exact + " just now"
	case age < time.Minute:
		return exact + " " + strconv.FormatInt(int64(age/time.Second), 10) + "s"
	case age < time.Hour:
		return exact + " " + strconv.FormatInt(int64(age/time.Minute), 10) + "m"
	case age < 24*time.Hour:
		return exact + " " + strconv.FormatInt(int64(age/time.Hour), 10) + "h"
	case age < 7*24*time.Hour:
		return exact + " " + strconv.FormatInt(int64(age/(24*time.Hour)), 10) + "d"
	default:
		return exact
	}
}

// historyRowSentence is the coordinator's History sentence used by search.
// History's existing client keeps its compatible presentation until the search UI is connected.
func historyRowSentence(e contract.HistoryEntry, host string) string {
	detail := func(key string) string {
		value, _ := jsonText(e.Detail[key])
		return value
	}
	what := firstString(e.Title, historyKindWords(e.Kind))
	on := ""
	if host != "" {
		on = " on " + host
	}
	reason := detail("reason")
	if reason == "fplan" {
		reason = "waits for the owner's agreement round (fplan)"
	}
	why := ""
	if reason != "" {
		why = ": " + reason
	}
	switch e.Kind {
	case "task":
		switch {
		case detail("field") == "live_check_attached":
			value, _ := jsonAs[struct {
				Outcome, Observed string
				Counted           bool
			}](e.Detail["value"])
			counted := "not counted"
			if value.Counted {
				counted = "counted as proof"
			}
			return what + ": live check made outside Fleet " + value.Outcome + ", " + counted + ": " + value.Observed
		case detail("field") == "review-replan":
			value, _ := jsonAs[struct {
				Dropped, FollowUps []string
				DroppedTotal       int
				Change             string
			}](e.Detail["value"])
			total := max(value.DroppedTotal, len(value.Dropped))
			replan := "Nothing dropped."
			if total > 0 {
				replan = "Dropped " + strconv.Itoa(total) + "."
			}
			if len(value.FollowUps) != 0 {
				replan += " Follow-up: " + strings.Join(value.FollowUps, ", ") + "."
			}
			for _, line := range value.Dropped {
				if len([]rune(line)) > 60 {
					line = truncateRunes(line, 59) + "…"
				}
				replan += " " + line
			}
			if more := total - len(value.Dropped); more > 0 && len(value.Dropped) > 0 {
				replan += " and " + strconv.Itoa(more) + " more"
			}
			return what + ": replan applied by Fleet. " + replan + " " + value.Change
		case e.Verb == "edited":
			fields, _ := jsonAs[[]string](e.Detail["value"])
			for i, field := range fields {
				fields[i] = plainField(field)
			}
			return what + " edited " + strings.Join(fields, ", ")
		case e.Verb == "dependency changed":
			from, to := detail("from"), detail("to")
			if to == "" {
				return what + " no longer waits for " + firstString(from, "another task") + why
			}
			change := " waits for " + to
			if from != "" {
				change += " instead of " + from
			}
			return what + change + why
		}
		verb := e.Verb
		switch {
		case string(e.Detail["held"]) == "true" && verb == "created":
			verb = "created, held"
		case string(e.Detail["held"]) == "true":
			verb = "held"
		case verb == "in_progress":
			verb = "in progress"
		case verb == "completed":
			verb = "done"
		}
		return what + " " + verb + why
	case "release":
		if detail("field") == "update" {
			return what + on + " " + e.Verb + why
		}
	case "delivery":
		return what + " " + e.Verb + why
	case "question":
		return "Question " + e.Verb + ": " + what
	case "problem":
		verb := e.Verb
		if how := detail("value"); verb == "closed" && how != "" {
			verb += ", " + strings.ReplaceAll(how, "-", " ")
		}
		return "Problem " + verb + ": " + historyProblemTitle(what)
	case "conversation":
		if e.Verb == "wrote" {
			return "Message in " + what + ": " + detail("text")
		}
		return "Conversation " + e.Verb + ": " + what
	case "call":
		verb := e.Verb
		if e.Outcome == "failed" {
			status := firstString(detail("status"), string(e.Detail["status"]))
			failure := firstString(historyFailureWords[firstString(detail("errorCode"), detail("problem"))], historyStatusWords[status])
			if failure != "" && historySQLWords[detail("sqlState")] != "" {
				failure += ": " + historySQLWords[detail("sqlState")]
			}
			verb += " " + detail("asked") + " " + failure
		}
		return what + " " + verb
	case "run":
		if detail("executionKind") == "host_job" {
			title := "Host job"
			if e.Title != "" && e.Title != title {
				title = e.Title + " · host job"
			}
			return title + " " + e.Verb + on
		}
		harness := detail("harness")
		if e.Verb == "placed" || e.Verb == "not placed" {
			model := historyModelVersion.ReplaceAllString(strings.TrimPrefix(detail("model"), "claude-"), "-${1}.${2}")
			agent := strings.TrimSpace(historyAgentLabel(harness) + " " + model)
			if agent != "" {
				agent = " with " + agent
			}
			return what + " " + e.Verb + on + agent + why
		}
		verb := e.Verb
		if e.Outcome == "info" && on != "" {
			verb = strings.Replace(verb, "start failed", "start failed"+on, 1)
		}
		if e.Title == "" && harness != "" {
			what = harness + " run"
		}
		return what + " " + verb
	}
	return what + " " + e.Verb
}

func historyProblemTitle(title string) string {
	code := historyProblemCode.FindString(title)
	body := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(title, code), "Agents lack something:"))
	for i := range body {
		if body[i] == '.' && (i+1 == len(body) || strings.ContainsRune(" \t\r\n", rune(body[i+1]))) {
			if stem := body[:i]; !strings.HasSuffix(stem, "e.g") && !strings.HasSuffix(stem, "i.e") {
				body = strings.TrimSpace(stem)
				break
			}
		}
	}
	short := firstString(historyProblemLink.ReplaceAllString(historyProblemCounts.ReplaceAllString(body, ""), ""), body)
	if runes := []rune(short); len(runes) > 90 {
		short = string(runes[:87])
		if last := strings.LastIndexAny(short, " \t\r\n"); last >= 0 {
			short = short[:last]
		}
	}
	return code + short
}
