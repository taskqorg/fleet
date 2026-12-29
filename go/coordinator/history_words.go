package main

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"fleet/contract"
)

// historyThings: the word before the name of what a stored change is about.
var historyThings = map[string]string{
	"access-grant": "Access grant", "access-server": "Server", "account": contract.Vocabulary.Glossary["account"].Label, "agent-connection": contract.Vocabulary.Glossary["connection"].Label,
	"apps-edge": "Apps gateway", "bot": "Bot", "budget": "Budget", "connection": "Connection", "connection-key": "Connection key",
	"deleted-account": contract.Vocabulary.Glossary["account"].Label, "deleted-connection": "Connection", "host": "Host", "people": "People", "person-group": "Group",
	"project": "Project", "project-app": "Project app", "service-grant": "Service grant", "telegram-room": "Telegram room", "trigger": "Trigger",
}

// historyWords: what happened, by the kind of the thing and the changed field, and by the new value where that value has
// words of its own. The part after | is for a value that is absent, false or empty. {value} is the new value, {from} and
// {to} are " from <previous>" and " to <new>", {set} is changed, set or removed, and {arg} is what the field itself names.
// A field that is not here reads as its own words.
var historyWords = map[string]string{
	"access-grant state":              "{value}",
	"access-grant state asked":        "requested",
	"access-grant state provisioning": "being set up",
	"access-grant state revoking":     "being revoked",
	"access-server hostKey":           "host key recorded",
	"account holder":                  "holder changed",
	"account switchPct":               "quota line {set}{from}{to}",
	"account take":                    "projects changed",
	"agent-connection connected":      "connected",
	"agent-connection renewed-again":  "connected again",
	"agent-connection revoked":        "revoked",
	"apps-edge state":                 "{value}",
	"bot avatar":                      "picture changed",
	"bot identity":                    "look changed",
	"bot paused":                      "paused|resumed",
	"bot settingsRevision":            "settings saved as revision {value}",
	"budget limit":                    "limit raised",
	"connection access":               "access changed",
	"connection http":                 "site calls changed",
	"connection key":                  "key changed{from}{to}",
	"connection tools":                "tools changed",
	"connection-key connection":       "moved{from}{to}",
	"definition deletedAt":            "deleted",
	"definition revision":             "saved as revision {value}",
	"deleted-account account":         "removed",
	"deleted-connection connection":   "removed",
	"host autoUpdate off":             "automatic updates turned off",
	"host autoUpdate on":              "automatic updates turned on",
	"host harnesses":                  "agents changed",
	"host maxConcurrent":              "run limit {set}{from}{to}",
	"host paused":                     "paused|resumed",
	"host release":                    "updated{from}{to}",
	"host state":                      "{value}",
	"installation capacity":           "capacity numbers changed",
	"installation harnessPreferences": "preference for {arg} changed",
	"installation modelPreferences":   "preference for {arg} changed",
	"installation weights":            "shares changed",
	"people cloudflare-access":        "sign-in access changed",
	"people people":                   "changed",
	"person agentConnectionsRevoked":  strings.ToLower(contract.Vocabulary.Glossary["connection"].Plural) + " revoked",
	"person harnessPreferences":       "preference for {arg} {set}",
	"person-group deleted":            "deleted",
	"person-group member":             "member {arg} added|member {arg} removed",
	"person-group project":            "given project {arg}|no longer has project {arg}",
	"project checkoutPreparation":     "checkout preparation started",
	"project deletedAt":               "deleted",
	"project gitRead":                 "repository read access given to a run",
	"project only":                    "allowed hosts and agents changed|allowed hosts and agents no longer limited",
	"project purge":                   "erased with its records",
	"project-app key":                 "key created",
	"project-app state":               "{value}",
	"publishing cancel_merge_request": "merge cancelled",
	"publishing mark_ready":           "marked ready",
	"publishing publish_draft":        "published as a draft",
	"publishing record_code_review":   "review recorded",
	"publishing request_merge":        "merge requested",
	"service-grant credentialsTaken":  "credentials taken",
	"service-grant enrolled":          "enrolled",
	"service-grant renewal":           "renewal {value}",
	"service-grant renewalPaused":     "renewal paused|renewal resumed",
	"service-grant revoked":           "revoked",
	"telegram-person telegramUserId":  "Telegram linked|Telegram unlinked",
	"telegram-room projectHint":       "assigned to project {value}|no longer assigned to a project",
	"trigger deleted":                 "deleted",
	"trigger revision":                "saved as revision {value}",
	"trigger youtrackBindingRevision": "YouTrack connection changed",
	"trigger youtrackDisconnected":    "disconnected from YouTrack",
	"trigger youtrackProject":         "connected to a YouTrack project",
}

var (
	historySlug  = regexp.MustCompile(`^[a-z0-9][a-z0-9./-]*$`)
	historyPlain = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._/-]{0,39}$`)
	historyUUID  = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-`)
	historyUpper = regexp.MustCompile(`[A-Z]`)
)

const historyTitleStored = 300 // fleet_activity() cuts a title there

// wordHistory gives each entry of a changed setting or access, a host's release and Fleet's own delivery steps its
// sentence: the name of the thing as the title, what happened as the verb. The caller's scope decides which names it
// finds; a thing without a readable name is only its kind, never its id (OR-38). A title cut when stored says so.
func wordHistory(q *Request, entries []*contract.HistoryEntry) error {
	var changed []*contract.HistoryEntry
	var ids, saved []string
	for _, e := range entries {
		if utf8.RuneCountInString(e.Title) == historyTitleStored {
			e.Title += "…"
		}
		field, _ := jsonText(e.Detail["field"])
		space, id, _ := strings.Cut(e.Subject, ":")
		if field == "" || field == "update" || space == "publishing-merge" ||
			!slices.Contains([]contract.HistoryKind{contract.HistoryKindSettings, contract.HistoryKindAccess, contract.HistoryKindRelease, contract.HistoryKindDelivery}, e.Kind) {
			continue
		}
		changed, ids = append(changed, e), append(ids, id)
		if space == "definition" {
			saved = append(saved, id+" "+string(e.Detail["value"]), id+" "+string(e.Detail["previous"]))
		}
	}
	if len(changed) == 0 {
		return nil
	}
	done := historyStage(q, "changed_names")
	rows, err := q.db().HistoryChangedNames(q.ctx(), ids)
	done(err)
	if err != nil {
		return err
	}
	names := make(map[string]string, len(rows))
	for _, row := range rows {
		names[row.Target] = row.Name
	}
	contents := map[string]map[string]any{}
	if len(saved) > 0 {
		revisions, err := q.db().HistoryRevisions(q.ctx(), saved)
		if err != nil {
			return err
		}
		for _, row := range revisions {
			contents["definition:"+row.Saved] = definitionFields(row.Content)
		}
	}
	for _, e := range changed {
		wordHistoryChange(q, e, names[e.Subject])
		field, _ := jsonText(e.Detail["field"])
		what := ""
		switch {
		case field == "revision" && strings.HasPrefix(e.Subject, "definition:"):
			from, to := contents[e.Subject+" "+string(e.Detail["previous"])], contents[e.Subject+" "+string(e.Detail["value"])]
			if from != nil && to != nil {
				what = fieldWords(changedFields(from, to))
			}
		case field == "harnesses" && strings.HasPrefix(e.Subject, "host:"):
			from, _ := jsonAs[map[string]any](e.Detail["previous"])
			to, _ := jsonAs[map[string]any](e.Detail["value"])
			agents := changedFields(from, to)
			for i, agent := range agents {
				if now, ok := jsonAs[struct{ Allowed *bool }](jsonBytes(to[agent])); ok && now.Allowed != nil {
					agents[i] += map[bool]string{true: " allowed", false: " not allowed"}[*now.Allowed]
				}
			}
			what = strings.Join(agents, ", ")
		case e.Subject == installationBalanceTarget:
			what = balancingWords(field, e.Detail["previous"], e.Detail["value"])
		}
		if what != "" {
			e.Verb += ": " + what
		}
	}
	return nil
}

// balancingWords: what balancing had for the whole installation and what it has now: "normal to prefer".
func balancingWords(field string, previous, value json.RawMessage) string {
	if field == capacityField {
		return capacityWords(previous, value)
	}
	say := func(raw json.RawMessage) string {
		if field == "weights" {
			var shares []string
			weights, _ := jsonAs[[]int64](raw)
			for i, weight := range weights[:min(len(weights), len(balanceWeightKinds))] {
				if weight > 0 {
					shares = append(shares, balanceWeightKinds[i]+" "+strconv.FormatInt(weight, 10))
				}
			}
			return firstString(strings.Join(shares, ", "), "none")
		}
		p, _ := jsonAs[contract.BalancePreferenceSetting](raw)
		if p.Value == "" || p.Value == contract.BalancePreferenceDefault {
			return "normal"
		}
		return string(p.Value)
	}
	if from, to := say(previous), say(value); from != to {
		return from + " to " + to
	}
	return ""
}

// definitionFields: the fields of a saved definition, those of a project's settings by their own names. A name that both have
// (contextFiles: the texts outside, the paths in the settings) stands for both.
func definitionFields(content string) map[string]any {
	var fields map[string]any
	if json.Unmarshal([]byte(content), &fields) != nil {
		return nil
	}
	if settings, ok := fields["settings"].(map[string]any); ok {
		delete(fields, "settings")
		for name, value := range settings {
			if outer, both := fields[name]; both {
				value = []any{outer, value}
			}
			fields[name] = value
		}
	}
	return fields
}

func changedFields(from, to map[string]any) []string {
	var changed []string
	for field := range to {
		if !reflect.DeepEqual(from[field], to[field]) {
			changed = append(changed, field)
		}
	}
	for field := range from {
		if _, kept := to[field]; !kept {
			changed = append(changed, field)
		}
	}
	slices.Sort(changed)
	return changed
}

// fieldWords: field names as words, at most four of them: "live check, repos".
func fieldWords(fields []string) string {
	words := make([]string, 0, 5)
	for _, field := range fields[:min(len(fields), 4)] {
		words = append(words, plainField(field))
	}
	if more := len(fields) - 4; more > 0 {
		words = append(words, strconv.Itoa(more)+" more")
	}
	return strings.Join(words, ", ")
}

func plainField(field string) string {
	return strings.TrimSpace(strings.NewReplacer("_", " ", "-", " ").Replace(historyUpper.ReplaceAllStringFunc(field, func(x string) string { return " " + strings.ToLower(x) })))
}

func wordHistoryChange(q *Request, e *contract.HistoryEntry, name string) {
	person := func(email string) string {
		if p := q.peopleSnapshot().person(email); p != nil {
			return firstString(p.Name, email)
		}
		return email
	}
	space, id, _ := strings.Cut(e.Subject, ":")
	field, _ := jsonText(e.Detail["field"])
	arg := ""
	if i := strings.IndexAny(field, ":."); i > 0 {
		field, arg = field[:i], field[i+1:]
	}
	if strings.Contains(arg, "@") {
		arg = person(arg)
	}
	thing := historyThings[space]
	switch space {
	case "definition":
		kind, of, _ := strings.Cut(id, "/")
		thing, id = strings.ToUpper(kind[:min(len(kind), 1)])+kind[min(len(kind), 1):], of
	case "person", "telegram-person":
		name = person(id)
	case "deleted-account": // only its last entry still has the name
		name = historyPlainValue(e.Detail["previous"])
	case "installation":
		name = "Balancing" // the one subject of its settings: installationBalanceTarget
	case "people":
		if arg != "" {
			thing, name = "", arg
		}
	case "publishing":
		change, _ := jsonAs[struct {
			Title  string
			Number int64
		}](e.Detail["value"])
		if thing, name = "A change in", id; change.Number > 0 {
			thing, name = "", strings.TrimPrefix(change.Title, "Draft: ")
			if name != "" {
				name += " · "
			}
			name += id + "#" + strconv.FormatInt(change.Number, 10)
		}
	}
	if name == "" && historySlug.MatchString(id) && !historyUUID.MatchString(id) {
		name = id
	}
	value, previous := e.Detail["value"], e.Detail["previous"]
	to, from := historyPlainValue(value), historyPlainValue(previous)
	key := space + " " + field
	words := firstString(historyWords[key+" "+to], historyWords[key],
		plainField(field)+" {set}{from}{to}")
	set := "changed"
	if !historyGiven(value) {
		set, from = "removed", ""
	} else if !historyGiven(previous) {
		set = "set"
	}
	if on, off, two := strings.Cut(words, "|"); two {
		if words = off; historyGiven(value) {
			words = on
		}
	}
	after := func(word, s string) string {
		if s == "" {
			return ""
		}
		return " " + word + " " + s
	}
	e.Title = strings.TrimSpace(thing + " " + name)
	e.Verb = strings.TrimSpace(strings.NewReplacer("{value}", to, "{from}", after("from", from), "{to}", after("to", to), "{set}", set, "{arg}", arg).Replace(words))
}

// historyGiven: the stored value says something: not absent, null, false or empty.
func historyGiven(raw json.RawMessage) bool {
	s := string(raw)
	return s != "" && s != "null" && s != "false" && s != `""`
}

// historyPlainValue: a stored text or number that a person can read in a sentence; an id, a list or a record is "".
func historyPlainValue(raw json.RawMessage) string {
	s := strings.Trim(string(raw), `"`)
	if !historyGiven(raw) || s == "true" || !historyPlain.MatchString(s) || historyUUID.MatchString(s) {
		return ""
	}
	return s
}
