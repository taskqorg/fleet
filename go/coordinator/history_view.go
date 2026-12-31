package main

// History (history_view, docs/designs/fleet-history.md): the activity entries fleet_activity() writes, read as one list
// for every scope. The global feed, a section's history and an object's history differ only in the request's filters.
// Every stored entry is a row. With fold, repeated turns fold across the page and other repeats when consecutive.

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("history_view", historyView)
	op("history_summary", historySummary)
	op("history_suggestions", historySuggestions)
}

const historyLimit, historyMaxLimit = 50, 200
const historyIntervals = 60

type historyAccess struct {
	owner, roster bool
	limited       bool
	groups        []string
	actors        []string
	savedScope    func() (db.TxScopeRow, error)
}

func historyReadAccess(q *Request, r *contract.HistoryViewRequest) (historyAccess, error) {
	access := historyAccess{
		owner:      q.person != nil && q.person.Owner && q.hubReader == nil,
		roster:     fullAccess(q.person),
		limited:    scopeOf(q.person) != nil,
		actors:     historyActorsAsked(q, r.Actor),
		savedScope: sync.OnceValues(func() (db.TxScopeRow, error) { return q.db().TxScope(q.ctx()) }),
	}
	if slices.Contains(r.ProjectIds, "") {
		return access, fail(400, "projectIds: an empty id; '-' is work outside projects")
	}
	if err := historyObjects(q, r); err != nil {
		return access, err
	}
	readsGroups := (len(r.Kinds) == 0 || slices.Contains(r.Kinds, contract.HistoryKindAccess)) &&
		!slices.Contains(r.ExcludeKinds, contract.HistoryKindAccess)
	if !access.owner && readsGroups {
		var err error
		access.groups, err = groupAuditTargets(q)
		if err != nil {
			return access, err
		}
	}
	return access, nil
}

func historySummary(q *Request, r *contract.HistorySummaryRequest) (contract.HistorySummaryReply, error) {
	out := contract.HistorySummaryReply{Intervals: []contract.HistoryInterval{}}
	filter := r.Filter
	match := newHistoryMatch(&filter, false)
	out.Period = match.period
	if filter.Since != nil && filter.Until != nil {
		if *filter.Until <= *filter.Since {
			return out, fail(400, "until must be after since")
		}
		out.Intervals = make([]contract.HistoryInterval, historyIntervals)
	}
	access, err := historyReadAccess(q, &filter)
	if err != nil {
		return out, err
	}
	var matched []int64
	releases := historyReadsHostReleases(q)
	if match.active() {
		matched = []int64{}
		if err := walkHistoryMatches(q, &filter, access, releases, match, 0, func(row historyStored, _ []historyValue) bool {
			matched = append(matched, row.e.Seq)
			return true
		}); err != nil {
			return out, err
		}
	}
	sql, args := sqlHistorySummary(&filter, access.owner, access.roster, releases, access.groups, access.actors, matched)
	read := func() (struct{}, error) {
		rows, err := q.tx.Query(q.ctx(), sql, args...)
		if err != nil {
			return struct{}{}, err
		}
		var bucket int
		var count contract.HistoryInterval
		_, err = pgx.ForEachRow(rows, []any{&bucket, &count.Events, &count.Errors}, func() error {
			out.Events += count.Events
			out.Errors += count.Errors
			if bucket >= 0 {
				out.Intervals[bucket] = count
			}
			return nil
		})
		return struct{}{}, err
	}
	if releases {
		_, err = unscopedFrom(q, access.savedScope, read)
	} else {
		_, err = read()
	}
	return out, err
}

// Host releases have no project. The Fleet Hub includes them for a reader
// with full access; names and details still use the caller's ordinary scope.
func historyReadsHostReleases(q *Request) bool {
	return q.hubProject == contract.ProductionBrowserProject && q.hubReader != nil && fullAccess(q.hubReader)
}

// historyStage times one stage of the request twice: a Server-Timing phase on the response and a child span of the
// request's trace (so telemetry_trace attributes a slow call afterwards). Fixed names only: no filters, ids or values.
// The returned func ends both with the stage's error; a stage that does not run is never started.
func historyStage(q *Request, name string) func(error) {
	donePhase := phase(q.ctx(), name)
	_, span := obs.Start(q.baseCtx(), "history_view."+name, obs.KindInternal)
	return func(err error) { donePhase(); span.End(err) }
}

// historyRaw: how many stored entries one page reads per folded entry it returns, at most.
const historyRaw = 4

func historyView(q *Request, r *contract.HistoryViewRequest) (contract.HistoryViewReply, error) {
	return historyViewLimit(q, r, historyMaxLimit)
}

func historyViewLimit(q *Request, r *contract.HistoryViewRequest, maxLimit int) (contract.HistoryViewReply, error) {
	out := contract.HistoryViewReply{Entries: []contract.HistoryEntry{}}
	filter := *r
	r = &filter
	match := newHistoryMatch(r, false)
	out.Period = match.period
	if r.Since != nil && r.Until != nil && *r.Since >= *r.Until {
		return out, fail(400, "until must be after since")
	}
	access, err := historyReadAccess(q, r)
	if err != nil {
		return out, err
	}
	limit := historyLimit
	if r.Limit != nil {
		limit = min(max(int(*r.Limit), 1), maxLimit)
	}
	var before int64
	if r.Before != nil {
		before = *r.Before
	}
	// The scope chip's name: the one object the request narrows to, read once on the first page.
	object := before == 0 && (r.TaskId != nil || r.SessionId != nil || r.ExperimentId != nil || r.BotId != nil || r.HostId != nil)
	if object {
		done := historyStage(q, "scope_title")
		t, err := q.db().HistoryObjectTitle(q.ctx(), db.HistoryObjectTitleParams{TaskID: r.TaskId, SessionID: r.SessionId,
			ExperimentID: r.ExperimentId, BotID: r.BotId, HostID: r.HostId})
		done(err)
		if err != nil {
			return out, err
		}
		if t != "" {
			out.ScopeTitle = &t
		}
	}
	fold, raw := r.Fold != nil && *r.Fold, limit+1
	if fold {
		raw = limit*historyRaw + 1
	}
	// A host's release belongs to no project: the hub reads it under project fleet, for a person with full access. The wider
	// row scope holds for this one query.
	releases := historyReadsHostReleases(q)
	var all []historyStored
	var sessions map[int64]string
	if valueOr(r.Inspect) {
		sessions = map[int64]string{}
	}
	if match.active() {
		err = walkHistoryMatches(q, r, access, releases, match, before, func(row historyStored, vals []historyValue) bool {
			if sessions != nil {
				for _, v := range vals {
					if v.field == contract.HistoryFieldSession {
						sessions[row.e.Seq] = v.value
						break
					}
				}
			}
			all = append(all, row)
			return len(all) < raw
		})
	} else {
		sql, args := sqlHistoryPage(r, before, raw, access.owner, access.roster, releases, access.groups, access.actors)
		if valueOr(r.EventTime) {
			sql, args = sqlHistorySearchPage(r, before, raw, access, releases)
		}
		all, err = readHistoryRows(q, access, releases, sql, args)
		if err == nil {
			err = prepareHistoryRows(q, all, access.limited, fold && valueOr(r.FoldCalls))
		}
	}
	if err != nil {
		return out, err
	}
	if object && len(all) == 0 && out.ScopeTitle == nil && !match.active() {
		return out, fail(400, "Nothing that you can read has this id. Give the code, such as T-FLT-42, or the exact id")
	}
	doneFold := phase(q.ctx(), "fold")
	// Consume a contiguous prefix so the cursor always leaves the next unseen group on the next page.
	more := len(all) == raw
	if more {
		all = all[:raw-1]
	}
	type runGroup struct {
		project, scope, id string
	}
	runs := map[runGroup]*historyRuns{}
	consumed, previous := 0, -1
	for i, s := range all {
		e := s.e
		if !fold {
			out.Entries, consumed = append(out.Entries, e), i+1
			continue
		}
		index := -1
		if scope, id := historyRunScope(e); scope != "" {
			key := runGroup{deref(e.ProjectId), scope, id}
			group := runs[key]
			if group == nil {
				if len(out.Entries) == limit {
					break
				}
				group = &historyRuns{index: len(out.Entries), trials: scope == "experiment", seen: map[string]bool{}}
				runs[key] = group
				out.Entries = append(out.Entries, e)
			}
			group.add(&out.Entries[group.index], e)
		} else if i > 0 && previous >= 0 && all[i-1].group == s.group &&
			all[i-1].e.Kind == e.Kind && deref(all[i-1].e.ProjectId) == deref(e.ProjectId) &&
			all[i-1].e.Verb == e.Verb && all[i-1].e.Outcome == e.Outcome &&
			string(all[i-1].e.Detail["reason"]) == string(e.Detail["reason"]) {
			index = previous
			out.Entries[index].N++
			out.Entries[index].FirstAt, out.Entries[index].FirstSeq = e.At, &e.Seq
		} else {
			if len(out.Entries) == limit {
				break
			}
			index = len(out.Entries)
			out.Entries = append(out.Entries, e)
		}
		previous, consumed = index, i+1
	}
	for _, group := range runs {
		group.finish(&out.Entries[group.index])
	}
	if more || consumed < len(all) {
		cursor := all[consumed-1].e.Seq
		out.NextCursor = &cursor
	}
	doneFold()
	if !match.active() {
		if sessions != nil {
			// Presentation replaces the stored actor with the signature.
			for _, e := range out.Entries {
				sessions[e.Seq] = historySessionValue(e)
			}
		}
		reads := newHistoryActorReads(access.savedScope)
		err = reads.presentEntries(q, out.Entries)
	}
	if err == nil && sessions != nil {
		err = inspectHistoryEntries(q, out.Entries, sessions)
	}
	return out, err
}

// The card uses the same filter identities as suggestions, with no legacy login or project facet.
func inspectHistoryEntries(q *Request, entries []contract.HistoryEntry, sessions map[int64]string) error {
	var hosts []string
	for _, e := range entries {
		if e.HostId != nil {
			hosts = append(hosts, *e.HostId)
		}
	}
	labels := map[string]string{}
	if len(hosts) != 0 {
		names, err := q.db().HistoryChangedNames(q.ctx(), hosts)
		if err != nil {
			return err
		}
		for _, n := range names {
			if id, ok := strings.CutPrefix(n.Target, "host:"); ok {
				labels[id] = n.Name
			}
		}
	}
	for i := range entries {
		e := &entries[i]
		if e.Kind == "run" && e.Outcome == "failed" {
			code, _ := jsonText(e.Detail["problem"])
			if failure := contract.PlainCause(code, ""); failure != nil && failure.Cause != "unreported" {
				if host := deref(e.HostId); host != "" && failure.Cause == "out-of-memory" {
					failure.Text = strings.Replace(failure.Text, "The host", firstString(labels[host], host), 1)
				}
				e.Detail["failure"] = jsonBytes(failure.Text)
			}
		}
		for _, v := range historyValues(*e, labels[deref(e.HostId)], sessions[e.Seq], "") {
			if v.field != contract.HistoryFieldActor && v.field != contract.HistoryFieldProject {
				e.Filters = append(e.Filters, contract.HistoryEventFilter{Field: v.field, Value: v.value, Label: v.label})
			}
		}
	}
	return resolveHistoryCallFacts(q, entries, true)
}

type historyStored struct {
	e     contract.HistoryEntry
	group string
}

func readHistoryRows(q *Request, access historyAccess, releases bool, sql string, args []any) ([]historyStored, error) {
	readPage := func() ([]historyStored, error) {
		rows, err := q.tx.Query(q.ctx(), sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(row pgx.CollectableRow) (s historyStored, err error) {
			var detail []byte
			var text *string
			if err = row.Scan(&s.e.Seq, &s.e.At, &s.e.Kind, &s.e.Verb, &s.e.Outcome, &s.e.Section, &s.e.Subject, &s.e.Title, &s.e.Actor,
				&s.e.ProjectId, &s.e.TaskId, &s.e.SessionId, &s.e.HostId, &s.e.BotId, &s.e.ExperimentId, &s.group, &detail, &text); err == nil && len(detail) > 0 {
				err = json.Unmarshal(detail, &s.e.Detail)
			}
			if text != nil {
				s.e.Detail = map[string]json.RawMessage{"text": jsonBytes(messageLine(*text))}
			}
			return s, err
		})
	}
	donePage := historyStage(q, "page") // query and row scan
	var all []historyStored
	var err error
	if releases {
		all, err = unscopedFrom(q, access.savedScope, readPage)
	} else {
		all, err = readPage()
	}
	donePage(err)
	return all, err
}

func prepareHistoryRows(q *Request, all []historyStored, limited, foldCalls bool) error {
	for i := range all {
		s := &all[i]
		if s.e.Verb == "placed" || s.e.Verb == "not placed" {
			code, _ := jsonText(s.e.Detail["waitCode"])
			delete(s.e.Detail, "waitCode")
			if limited { // the reason names hosts, accounts and limits of others: the route and the plain cause, as on Live
				reason, _ := jsonText(s.e.Detail["reason"])
				delete(s.e.Detail, "reason")
				if label := placementStallLabel(RefusalCode(code), reason); label != "" {
					s.e.Detail["reason"] = jsonBytes(label)
				}
			}
		}
		if jsonGiven(s.e.Detail["agentConnectionId"]) {
			var tool string
			if json.Unmarshal(s.e.Detail["tool"], &tool) == nil && tool != "" {
				s.e.Title = contract.Vocabulary.Glossary["externalAgent"].Label + " · " + tool
				var d string
				if json.Unmarshal(s.e.Detail["detail"], &d) == nil && d != "" && strings.HasPrefix(tool, "youtrack_") {
					s.e.Title += " · " + d
				}
			}
			if reads, known := callReads(tool); known {
				s.e.Detail["reads"] = jsonBytes(reads)
			}
			if foldCalls && s.e.Outcome != "failed" { // equal calls of one session are repeats; each failure stays a row
				if session, ok := outsideSessionOf(s.e); ok {
					s.group = session.titleTarget() + " " + s.e.Title
				}
			}
		}
		s.e.FirstAt, s.e.N = s.e.At, 1
	}
	read := make([]*contract.HistoryEntry, len(all))
	for i := range all {
		read[i] = &all[i].e
	}
	return wordHistory(q, read)
}

func (r *historyActorReads) presentEntries(q *Request, entries []contract.HistoryEntry) error {
	for i := range entries {
		entries[i].ActorId = historyActorID(q, entries[i].Actor) // the signature takes the actor's place below
	}
	if err := r.resolve(q, entries); err != nil {
		return err
	}
	if err := resolveHistoryRunTitles(q, entries); err != nil {
		return err
	}
	return resolveHistoryCallFacts(q, entries, false)
}

// historyActorID: the stored actor as a reader gets it and the actor filter takes it. A person is the name in their
// signature, never the login; a shared login has no name.
func historyActorID(q *Request, stored *string) *string {
	actor := deref(stored)
	if !strings.Contains(actor, "@") && q.peopleSnapshot().person(actor) == nil {
		return stored
	}
	if name := whomOf(q, actor, ""); name != "" && name != "unnamed" {
		return &name
	}
	return nil
}

// historyActorsAsked: the stored actors that the actor filter's value means: the logins of the people with that name
// (historyActorID), else the value itself.
func historyActorsAsked(q *Request, actor *string) []string {
	if actor == nil {
		return nil
	}
	if fleetActor(*actor) || strings.ContainsAny(*actor, "@:") || slices.Contains(localAgentHarnesses, *actor) {
		return []string{*actor}
	}
	var logins []string
	for _, p := range q.peopleSnapshot().list() {
		if !p.machine() && strings.EqualFold(whomOf(q, p.Email, ""), *actor) {
			logins = append(logins, p.Email)
		}
	}
	if len(logins) == 0 {
		return []string{*actor}
	}
	return logins
}

// messageLine: the first line of a message that says something, without the credential shapes that Fleet knows. A
// password in plain words is not one. A row shows its whole sentence, so the line is short.
func messageLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(contract.RedactSecrets(text)), "\n")
	return truncateRunes(strings.TrimSpace(line), 160)
}

// historyObjects puts the id in the place of a code: a task, conversation, bot or experiment can be asked for by either.
// An empty value asks for nothing.
func historyObjects(q *Request, r *contract.HistoryViewRequest) error {
	if deref(r.HostId) == "" {
		r.HostId = nil
	}
	for kind, id := range map[string]**string{"T": &r.TaskId, "C": &r.SessionId, "B": &r.BotId, "E": &r.ExperimentId} {
		code := strings.ToUpper(strings.TrimSpace(deref(*id)))
		if code == "" {
			*id = nil
		}
		if code == "" || codePattern.FindString(code) != code {
			continue
		}
		found, err := resolveCodes(q, []string{code})
		if err != nil {
			return err
		}
		if found[code].Type != kind {
			return fail(400, "Nothing that you can read has the code "+code+" here")
		}
		*id = ptr(found[code].Id)
	}
	return nil
}

// callReads: whether an outside agent's call of tool only read, as the table that declares the tool says: the operations'
// contract, the hub's own tools or the providers' catalogue. known is false where the record alone cannot say it: a site
// call reads or writes by the site's own operation, project_readiness by its mode.
func callReads(tool string) (reads, known bool) {
	if op, ok := contract.Operations[tool]; ok {
		return op.Read || slices.Contains(generalBotReads, tool), tool != projectReadinessTool && tool != siteCallTool
	}
	if tool == hubConnectionTools || hubToolClass(tool, false) == "read" {
		return true, true
	}
	name := strings.TrimPrefix(strings.TrimPrefix(tool, "youtrack_"), "bugsink_")
	reads = true
	for id, provider := range gatewayProviders {
		if t, ok := provider.Tools[name]; ok {
			known = id != contract.ProjectHTTPProvider
			reads = reads && (t.Method == http.MethodGet || string(t.Rest["reads"]) == "true")
		}
	}
	return reads, known
}

// statedNameChar: what a name that a client states keeps in a row, so it cannot pass for a stored actor ("bot:",
// "execution:") or hide the person.
var statedNameChar = regexp.MustCompile(`[^\p{L}\p{N} ._/-]`)

func statedName(name string) string {
	runes := []rune(strings.TrimSpace(statedNameChar.ReplaceAllString(oneForm(name), "")))
	return strings.TrimSpace(string(runes[:min(len(runes), 24)]))
}

// outsideSession: who acted in an entry of an outside agent. A call states its own program; any other entry names only
// the session (hubFleetCall.session).
type outsideSession struct {
	connection, number, claim, email string
}

func outsideSessionOf(e contract.HistoryEntry) (s outsideSession, ok bool) {
	if jsonGiven(e.Detail["agentConnectionId"]) {
		for key, into := range map[string]*string{"agentConnectionId": &s.connection, "mcpSessionId": &s.number, "clientClaim": &s.claim} {
			_ = json.Unmarshal(e.Detail[key], into)
		}
		s.number, _, _ = strings.Cut(s.number, ".")
		s.email = deref(e.Actor)
		return s, true
	}
	name, ok := strings.CutPrefix(deref(e.Actor), outsideSessionPrefix)
	s.connection, s.number, _ = strings.Cut(name, "/")
	return s, ok
}

func (s outsideSession) titleTarget() string {
	return sessionTitleTarget(s.connection + "/" + s.number)
}

func resolveHistoryRunTitles(q *Request, entries []contract.HistoryEntry) error {
	var seqs []int64
	for _, e := range entries {
		if e.Kind == "run" && string(e.Detail["executionKind"]) != `"pipeline_step"` && (e.ExperimentId == nil && e.SessionId != nil ||
			e.ExperimentId != nil && (e.Title == "" || e.Title == "Conversation")) {
			seqs = append(seqs, e.Seq)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	done := historyStage(q, "run_titles")
	rows, err := q.db().HistoryRunTitles(q.ctx(), seqs)
	done(err)
	if err != nil {
		return err
	}
	titles := make(map[int64]string, len(rows))
	for _, row := range rows {
		titles[row.Seq] = row.Title
	}
	for i := range entries {
		if title := titles[entries[i].Seq]; title != "" {
			entries[i].Title = title
		}
	}
	return nil
}

// resolveHistoryCallFacts gives a failed call of an outside agent its status and the code it asked for.
func resolveHistoryCallFacts(q *Request, entries []contract.HistoryEntry, inspect bool) error {
	calls := map[string]contract.HistoryEntry{}
	for _, e := range entries {
		if (inspect || e.Outcome == "failed") && e.Kind == "call" && jsonGiven(e.Detail["agentConnectionId"]) {
			calls[strings.TrimPrefix(e.Subject, "execution:")] = e
		}
	}
	if len(calls) == 0 {
		return nil
	}
	rows, err := q.db().HistoryCallFacts(q.ctx(), slices.Collect(maps.Keys(calls)))
	for _, row := range rows {
		e := calls[row.ID]
		if status, err := strconv.Atoi(row.Status); err == nil && status >= 100 && status <= 599 {
			e.Detail["status"] = jsonBytes(row.Status)
		}
		if e.Outcome == "failed" && row.Asked != "" {
			e.Detail["asked"] = jsonBytes(row.Asked)
		}
		if inspect {
			if ms, err := strconv.ParseInt(row.Ms, 10, 64); err == nil && ms >= 0 {
				e.Detail["ms"] = jsonBytes(ms)
			}
		}
	}
	return err
}

func resolveHistoryActors(q *Request, entries []contract.HistoryEntry) error {
	reads := newHistoryActorReads(func() (db.TxScopeRow, error) { return q.db().TxScope(q.ctx()) })
	return reads.resolve(q, entries)
}

// historyActorReads reuses actor lookups within a History read snapshot.
type historyActorReads struct {
	savedScope func() (db.TxScopeRow, error)
	outside    map[string]db.HistoryOutsideSessionsRow
	stated     map[string][]db.SessionStatedRow
	logins     map[string]string
}

func newHistoryActorReads(savedScope func() (db.TxScopeRow, error)) historyActorReads {
	return historyActorReads{
		savedScope: savedScope,
		outside:    map[string]db.HistoryOutsideSessionsRow{},
		stated:     map[string][]db.SessionStatedRow{},
		logins:     map[string]string{},
	}
}

// resolve gives each entry the signature of who acted, in the caller's scope. The stored identity remains a filter.
func (r *historyActorReads) resolve(q *Request, entries []contract.HistoryEntry) error {
	var botIDs, executionIDs, connections, targets []string
	for _, e := range entries {
		if session, ok := outsideSessionOf(e); ok {
			if _, seen := r.outside[session.connection]; !seen {
				r.outside[session.connection] = db.HistoryOutsideSessionsRow{}
				connections = append(connections, session.connection)
			}
			target := session.titleTarget()
			if _, seen := r.stated[target]; !seen {
				r.stated[target] = nil
				targets = append(targets, target)
			}
		} else if id := historyExecutionActorID(e); id != "" {
			executionIDs = append(executionIDs, id)
		} else if id := historyBotActorID(e); id != "" {
			botIDs = append(botIDs, id)
		}
	}
	botNames, executions := map[string]string{}, map[string]db.HistoryExecutionActorsRow{}
	if len(botIDs) > 0 {
		done := historyStage(q, "bot_names")
		rows, err := q.db().HistoryBotNames(q.ctx(), botIDs)
		done(err)
		if err != nil {
			return err
		}
		for _, row := range rows {
			botNames[row.ID] = row.Name
		}
	}
	if len(executionIDs) > 0 {
		done := historyStage(q, "execution_actors")
		rows, err := q.db().HistoryExecutionActors(q.ctx(), executionIDs)
		var fleets []string
		if err == nil {
			fleets, err = q.db().LabFleetRuns(q.ctx(), executionIDs)
		}
		done(err)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if slices.Contains(fleets, row.ID) {
				row.DirectedBy = "" // whose rights the trial has, not who it works for
			}
			executions[row.ID] = row
		}
	}
	if len(connections)+len(targets) > 0 {
		done := historyStage(q, "outside_sessions")
		// A project member sees who acted in it, as with the person's name before; the connection row itself is private.
		_, err := unscopedFrom(q, r.savedScope, func() (struct{}, error) {
			if len(connections) > 0 {
				rows, err := q.db().HistoryOutsideSessions(q.ctx(), connections)
				if err != nil {
					return struct{}{}, err
				}
				for _, row := range rows {
					r.outside[row.ID] = row
				}
			}
			if len(targets) > 0 {
				history, err := q.db().SessionStated(q.ctx(), targets)
				if err != nil {
					return struct{}{}, err
				}
				for _, row := range history {
					r.stated[row.Target] = append(r.stated[row.Target], row)
				}
			}
			return struct{}{}, nil
		})
		done(err)
		if err != nil {
			return err
		}
	}
	for i := range entries {
		e := &entries[i]
		actor := deref(e.Actor)
		var s contract.Signature
		if session, ok := outsideSessionOf(*e); ok {
			if known := r.outside[session.connection]; session.email == "" { // a call states its own
				session.claim, session.email = known.ClientClaim, known.PersonEmail
			}
			s = session.signature(q, r.stated[session.titleTarget()], e.At)
		} else if id := historyExecutionActorID(*e); id != "" {
			s = executionSignature(q, executions[id])
		} else if id := historyBotActorID(*e); id != "" {
			s = signatureOf("", firstString(signatureWord(botNames[id], 0), "Bot"), "")
		} else if p := q.peopleSnapshot().person(actor); p != nil && p.machine() {
			s = signatureOf("", "unnamed", "") // the act keeps no host
		} else if actor == "lab:gate" || actor == "youtrack" || actor != "" && actor != "operator" && fleetActor(actor) {
			s = signatureOf("", "Fleet", "")
		} else if login, ok := strings.CutPrefix(actor, "github:"); ok { // the author of a merge outside Fleet: no session is known
			if _, seen := r.logins[login]; !seen {
				who, err := unscopedFrom(q, r.savedScope, func() (string, error) { return q.db().PersonByGithubLogin(q.ctx(), login) })
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				r.logins[login] = firstString(who, login)
			}
			var agent string
			_ = json.Unmarshal(e.Detail["harness"], &agent)
			if s = signatureOf("", "", whomOf(q, r.logins[login], "unnamed")); agent != "" {
				s = signatureOf(agent, "Session", s.Whom)
			}
		} else if strings.Contains(actor, "@") {
			s = signatureOf("", "", whomOf(q, actor, ""))
		} else if actor != "" {
			s = signatureOf("", "unnamed", "")
		} else {
			continue
		}
		e.Actor, e.Signature = &s.Text, &s
	}
	return nil
}

// executionSignature: a run is named by its task and its number there, one without a task by its bot, else as a session.
func executionSignature(q *Request, x db.HistoryExecutionActorsRow) contract.Signature {
	bot := signatureWord(x.BotName, 0)
	switch {
	case x.ID == "":
		return signatureOf("", "Agent", "")
	case x.TaskCode == "" && x.BotTalk && bot != "":
		return signatureOf(x.Harness, bot, "")
	case x.TaskCode == "":
		return signatureOf(x.Harness, "Session", firstString(bot, whomOf(q, x.DirectedBy, "Fleet")))
	}
	work := x.TaskCode
	if x.Number > 1 {
		work += "/" + strconv.FormatInt(x.Number, 10)
	}
	return signatureOf(x.Harness, work, firstString(bot, whomOf(q, x.DirectedBy, "Fleet")))
}

// outsideActs: who acted in the given tasks and their questions, and in the given subjects (questions and access grants),
// where an outside session or a run did, by "<subject> <verb>" as History shows it. The rows themselves keep the person, whom authority checks compare. The stored values are named too,
// each by itself.
func outsideActs(q *Request, taskIDs, subjects []string, stored ...*string) (map[string]string, error) {
	var keys []string
	var entries []contract.HistoryEntry
	add := func(key, actor string, at float64) {
		keys, entries = append(keys, key), append(entries, contract.HistoryEntry{Actor: &actor, At: at})
	}
	for _, s := range stored {
		if deref(s) != "" {
			add(*s, *s, 0)
		}
	}
	if len(taskIDs)+len(subjects) > 0 {
		rows, err := q.db().HistoryOutsideActs(q.ctx(), db.HistoryOutsideActsParams{TaskIds: taskIDs, Subjects: subjects})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			add(row.Subject+" "+row.Verb, row.Actor, float64(row.At.Time.UnixMilli()))
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	if err := resolveHistoryActors(q, entries); err != nil {
		return nil, err
	}
	names := map[string]string{}
	for i, key := range keys {
		names[key] = deref(entries[i].Actor)
	}
	return names, nil
}

// personOr: the outside session or the run that did act for the person whom a row names, else the name of the row's own value.
func personOr(stored *string, names map[string]string, act string) *string {
	name := names[deref(stored)]
	if session := names[act]; session != "" && strings.Contains(deref(stored), "@") {
		name = session
	}
	if name == "" {
		return stored
	}
	return &name
}

// historyExecutionActorID: the execution that acted: an agent run in its own entry, else the entry's stored actor.
func historyExecutionActorID(e contract.HistoryEntry) string {
	if id, ok := strings.CutPrefix(deref(e.Actor), "execution:"); ok {
		return id
	}
	if e.Kind == "run" && string(e.Detail["executionKind"]) == `"agent_run"` {
		return strings.TrimPrefix(e.Subject, "execution:")
	}
	return ""
}

func historyBotActorID(e contract.HistoryEntry) string {
	actor := deref(e.Actor)
	if actor == "" {
		return deref(e.BotId)
	}
	id, prefixed := strings.CutPrefix(actor, "bot:")
	if prefixed || id == deref(e.BotId) || botIDPattern.MatchString(strings.ToLower(id)) {
		return id
	}
	return ""
}

func historyRunScope(e contract.HistoryEntry) (scope, id string) {
	if e.Kind != "run" {
		return "", ""
	}
	if e.Outcome == "info" || e.Outcome == "waiting" { // a start that waits, or failed on one host, and whose run goes on: no turn, no trial and no end of either
		return "", ""
	}
	if e.ExperimentId != nil {
		return "experiment", *e.ExperimentId
	}
	if e.Verb == "started" { // a turn under way is no completed turn
		return "", ""
	}
	if kind := string(e.Detail["executionKind"]); kind == `"host_job"` || kind == `"pipeline_step"` {
		return "", ""
	}
	if e.TaskId != nil {
		return "task", *e.TaskId
	}
	if e.SessionId != nil {
		return "session", *e.SessionId
	}
	return "", ""
}

type historyRuns struct {
	index                     int
	trials                    bool
	seen                      map[string]bool
	finished, failed, stopped int64
	running                   int64 // started, and no end seen after it
}

func (g *historyRuns) add(entry *contract.HistoryEntry, e contract.HistoryEntry) {
	if g.seen[e.Subject] {
		return
	}
	g.seen[e.Subject] = true
	if entry.FirstAt = e.At; e.Seq != entry.Seq {
		entry.FirstSeq = &e.Seq
	}
	switch e.Outcome {
	case "failed":
		if g.failed == 0 { // the row says how the worst run ended: the newest such run signs it
			entry.Subject, entry.Actor = e.Subject, e.Actor
			entry.ActorId, entry.Signature = e.ActorId, e.Signature
		}
		g.failed++
	case "stopped":
		if g.failed+g.stopped == 0 {
			entry.Subject, entry.Actor = e.Subject, e.Actor
			entry.ActorId, entry.Signature = e.ActorId, e.Signature
		}
		g.stopped++
	case "ok":
		g.finished++
	case "running":
		g.running++
	}
}

func (g *historyRuns) finish(e *contract.HistoryEntry) {
	e.N = int64(len(g.seen))
	switch {
	case e.N == 1: // the one run keeps its own words
	case g.failed > 0:
		e.Outcome, e.Verb = "failed", "failed"
	case g.stopped > 0:
		e.Outcome, e.Verb = "stopped", "stopped"
	}
	if g.trials {
		e.Verb = "trials"
		e.Detail = map[string]json.RawMessage{"trials": jsonBytes(e.N), "finished": jsonBytes(g.finished),
			"failed": jsonBytes(g.failed), "stopped": jsonBytes(g.stopped), "running": jsonBytes(g.running)}
	}
}
