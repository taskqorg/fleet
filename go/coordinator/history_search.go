package main

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"fleet/contract"

	"golang.org/x/text/cases"
)

type historyMatch struct {
	words      []string
	conditions []contract.HistoryCondition
	period     *contract.HistoryPeriod
}

func newHistoryMatch(filter *contract.HistoryViewRequest, suggestions bool) historyMatch {
	m := historyMatch{words: historySearchWords(deref(filter.Query)), conditions: filter.Conditions}
	if suggestions || m.active() {
		if filter.Since == nil && filter.Until == nil {
			until := time.Now().UTC()
			filter.Since, filter.Until = ptr(until.AddDate(0, 0, -30).UnixMilli()), ptr(until.UnixMilli())
		}
		m.period = &contract.HistoryPeriod{Since: filter.Since, Until: filter.Until}
	}
	return m
}

func (m historyMatch) active() bool {
	return len(m.words) != 0 || len(m.conditions) != 0
}

func historySearchWords(text string) []string {
	return strings.FieldsFunc(cases.Fold().String(oneForm(text)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	})
}

type historyValue struct {
	field        contract.HistoryField
	value, label string
}

func (m historyMatch) accepts(sentence string, values []historyValue) bool {
	if len(m.words) != 0 {
		words := historySearchWords(sentence)
		for _, word := range m.words {
			if !slices.Contains(words, word) {
				return false
			}
		}
	}
	fields := map[contract.HistoryField]bool{}
	for _, condition := range m.conditions {
		has := slices.ContainsFunc(values, func(v historyValue) bool {
			return v.field == condition.Field && v.value == condition.Value
		})
		if valueOr(condition.Exclude) {
			if has {
				return false
			}
		} else {
			fields[condition.Field] = fields[condition.Field] || has
		}
	}
	for _, hit := range fields {
		if !hit {
			return false
		}
	}
	return true
}

func historyAgentLabel(id string) string {
	for _, h := range contract.Vocabulary.Harnesses {
		if h.ID == id {
			return h.Label
		}
	}
	return id
}

func historyEventTypeLabel(kind contract.HistoryKind) string {
	typeName := contract.Vocabulary.HistoryKinds[kind]
	term := contract.Vocabulary.Glossary[typeName.Term]
	return firstString(typeName.Label, term.Plural, term.Label, string(kind))
}

func historyValues(e contract.HistoryEntry, host, session, storedActor string) []historyValue {
	kind, outcome := string(e.Kind), string(e.Outcome)
	operation, _ := jsonText(e.Detail["tool"])
	sqlState, _ := jsonText(e.Detail["sqlState"])
	vals := []historyValue{
		{contract.HistoryFieldKind, kind, historyEventTypeLabel(e.Kind)},
		{contract.HistoryFieldSection, string(e.Section), string(e.Section)},
		{contract.HistoryFieldActor, storedActor, storedActor},
		{contract.HistoryFieldActor, deref(e.ActorId), deref(e.ActorId)},
		{contract.HistoryFieldProject, firstString(deref(e.ProjectId), "-"), firstString(deref(e.ProjectId), "Outside projects")},
		{contract.HistoryFieldHost, deref(e.HostId), host},
		{contract.HistoryFieldOutcome, outcome, historyOutcomeWords(e.Outcome)},
		{contract.HistoryFieldSqlState, sqlState, sqlState},
		{contract.HistoryFieldOperation, firstString(operation, e.Verb), firstString(operation, e.Verb)},
	}
	if s := e.Signature; s != nil {
		var signature []string
		if s.Agent != nil {
			agent := historyAgentLabel(*s.Agent)
			vals = append(vals, historyValue{contract.HistoryFieldAgent, *s.Agent, agent})
			signature = append(signature, agent)
		}
		if s.Work != "" {
			signature = append(signature, s.Work)
		}
		if s.Whom != "" && s.Whom != "unnamed" {
			signature = append(signature, s.Whom)
		}
		vals = append(vals,
			historyValue{contract.HistoryFieldWork, s.Work, s.Work},
			historyValue{contract.HistoryFieldSession, session, strings.Join(signature, " · ")},
		)
		if s.Whom != "" && s.Whom != "unnamed" {
			vals = append(vals, historyValue{contract.HistoryFieldWhom, s.Whom, s.Whom})
		}
		name := s.Whom
		if name == "" {
			name = s.Work
		}
		if name != "" && name != "unnamed" {
			vals = append(vals, historyValue{contract.HistoryFieldAnyRole, name, name})
			if s.Agent == nil {
				vals = append(vals, historyValue{contract.HistoryFieldNoAgent, name, name})
			}
		}
	}
	return slices.DeleteFunc(vals, func(v historyValue) bool { return v.value == "" || v.label == "" })
}

// historySessionValue identifies a session from its stored key. Exposing the
// opaque value lets equal display names be selected separately.
func historySessionValue(e contract.HistoryEntry) string {
	var key string
	if outside, ok := outsideSessionOf(e); ok && outside.connection != "" && outside.number != "" {
		key = outside.titleTarget()
	} else if e.SessionId != nil {
		key = "session:" + *e.SessionId
	}
	if key == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

// All History search consumers walk the same scoped and presented matches.
// The list stops at a full page. Aggregates and suggestions traverse the period.
func walkHistoryMatches(q *Request, filter *contract.HistoryViewRequest, access historyAccess, releases bool, match historyMatch, before int64, visit func(historyStored, []historyValue) bool) error {
	const batch = 512
	now, zone := time.Now(), time.UTC
	if name := deref(filter.Timezone); name != "" {
		var err error
		zone, err = time.LoadLocation(name)
		if err != nil || name == "Local" {
			return fail(400, "timezone must be an IANA time zone")
		}
	}
	hostLabels := map[string]string{}
	reads := newHistoryActorReads(access.savedScope)
	foldCalls := valueOr(filter.Fold) && valueOr(filter.FoldCalls)
	for {
		sql, args := sqlHistorySearchPage(filter, before, batch, access, releases)
		rows, err := readHistoryRows(q, access, releases, sql, args)
		if err != nil {
			return err
		}
		if err := prepareHistoryRows(q, rows, access.limited, foldCalls); err != nil {
			return err
		}
		entries := make([]contract.HistoryEntry, len(rows))
		var hosts []string
		for i, row := range rows {
			entries[i] = row.e
			if id := deref(row.e.HostId); id != "" && hostLabels[id] == "" {
				hosts = append(hosts, id)
				hostLabels[id] = id
			}
		}
		if len(hosts) > 0 {
			names, err := q.db().HistoryChangedNames(q.ctx(), hosts)
			if err != nil {
				return err
			}
			for _, n := range names {
				if id, ok := strings.CutPrefix(n.Target, "host:"); ok && n.Name != "" {
					hostLabels[id] = n.Name
				}
			}
		}
		if err := reads.presentEntries(q, entries); err != nil {
			return err
		}
		for i, e := range entries {
			host := hostLabels[deref(e.HostId)]
			vals := historyValues(e, host, historySessionValue(rows[i].e), deref(rows[i].e.Actor))
			words := ""
			if len(match.words) != 0 {
				words = historyRowWords(e, host) + " " + historyTimeWords(e.At, now, zone)
			}
			if match.accepts(words, vals) {
				rows[i].e = e
				if !visit(rows[i], vals) {
					return nil
				}
			}
		}
		if len(rows) < batch {
			return nil
		}
		before = rows[len(rows)-1].e.Seq
	}
}

func historySuggestions(q *Request, r *contract.HistorySuggestionsRequest) (contract.HistorySuggestionsReply, error) {
	out := contract.HistorySuggestionsReply{Suggestions: []contract.HistorySuggestion{}}
	filter := r.Filter
	match := newHistoryMatch(&filter, true)
	out.Period = *match.period
	if filter.Since != nil && filter.Until != nil && *filter.Since >= *filter.Until {
		return out, fail(400, "until must be after since")
	}
	access, err := historyReadAccess(q, &filter)
	if err != nil {
		return out, err
	}
	projectLabels := map[string]string{"-": "Outside projects"}
	if r.Field == nil || *r.Field == contract.HistoryFieldProject {
		projects, err := definitionRows(q, "d.kind='project' AND d.deleted_at IS NULL", 0)
		if err != nil {
			return out, err
		}
		for _, project := range projects {
			projectLabels[project.ID] = projectName(project.Content)
		}
	}
	type key struct {
		field contract.HistoryField
		value string
	}
	found := map[key]contract.HistorySuggestion{}
	prefix := historySearchWords(deref(r.Prefix))
	err = walkHistoryMatches(q, &filter, access, historyReadsHostReleases(q), match, 0, func(row historyStored, vals []historyValue) bool {
		for _, v := range vals {
			// These legacy controls offer their own options. A stored actor may be a login.
			if v.field == contract.HistoryFieldActor || v.field == contract.HistoryFieldSection {
				continue
			}
			if r.Field != nil && *r.Field != v.field {
				continue
			}
			if v.field == contract.HistoryFieldProject {
				v.label = projectLabels[v.value]
				if v.label == "" {
					v.label = "Unnamed project"
				}
			}
			k := key{v.field, v.value}
			item := found[k]
			if item.Label == "" && historySuggestionMatches(v, prefix) {
				item.Field, item.Value, item.Label = v.field, v.value, v.label
				if v.field == contract.HistoryFieldSession {
					item.LastAt = ptr(row.e.At)
					for _, fact := range vals {
						if fact.field == contract.HistoryFieldHost {
							item.EventHost = optStr(fact.label)
						}
					}
				}
			}
			item.Count++
			found[k] = item
		}
		return true
	})
	if err != nil {
		return out, err
	}
	for _, item := range found {
		if item.Label != "" {
			out.Suggestions = append(out.Suggestions, item)
		}
	}
	slices.SortFunc(out.Suggestions, func(a, b contract.HistorySuggestion) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Label, b.Label), cmp.Compare(a.Field, b.Field), cmp.Compare(a.Value, b.Value))
	})
	if len(prefix) == 0 {
		// The selected History search opens with 40 options. Keep that many
		// choices per field so narrower requests can discover the tail.
		const perField = 40
		shown := map[contract.HistoryField]int{}
		out.Suggestions = slices.DeleteFunc(out.Suggestions, func(item contract.HistorySuggestion) bool {
			shown[item.Field]++
			return shown[item.Field] > perField
		})
	}
	return out, nil
}

func historySuggestionMatches(v historyValue, prefix []string) bool {
	if historySuggestionPrefix(v.label, prefix) {
		return true
	}
	if v.field != contract.HistoryFieldKind {
		return false
	}
	kind := contract.HistoryKind(v.value)
	term := contract.Vocabulary.Glossary[contract.Vocabulary.HistoryKinds[kind].Term]
	return historySuggestionPrefix(historyKindWords(kind), prefix) ||
		slices.ContainsFunc(term.Aliases, func(alias string) bool { return historySuggestionPrefix(alias, prefix) })
}

func historySuggestionPrefix(label string, prefix []string) bool {
	if len(prefix) == 0 {
		return true
	}
	words := historySearchWords(label)
	for i, term := range prefix {
		if !slices.ContainsFunc(words, func(word string) bool {
			return word == term || i == len(prefix)-1 && strings.HasPrefix(word, term)
		}) {
			return false
		}
	}
	return true
}
