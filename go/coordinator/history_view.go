package main

// History (history_view, docs/designs/fleet-history.md): the activity entries fleet_activity() writes, read as one list
// for every scope. The global feed, a section's history and an object's history differ only in the request's filters.
// Repeated turns fold across the page. Other repeats fold when consecutive (OR-58).

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

func init() {
	op("history_view", historyView)
}

const historyLimit, historyMaxLimit = 50, 200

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
	out := contract.HistoryViewReply{Entries: []contract.HistoryEntry{}}
	if slices.Contains(r.ProjectIds, "") {
		return out, fail(400, "projectIds: an empty id; '-' is work outside projects")
	}
	limit := historyLimit
	if r.Limit != nil {
		limit = min(max(int(*r.Limit), 1), historyMaxLimit)
	}
	var before int64
	if r.Before != nil {
		before = *r.Before
	}
	// The scope chip's name: the one object the request narrows to, read once on the first page.
	if before == 0 && (r.TaskId != nil || r.SessionId != nil || r.ExperimentId != nil || r.BotId != nil || r.HostId != nil) {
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
	raw := limit*historyRaw + 1
	sql, args := sqlHistoryPage(r, before, raw)
	donePage := historyStage(q, "page") // query and row scan
	rows, err := q.tx.Query(q.ctx(), sql, args...)
	if err != nil {
		donePage(err)
		return out, err
	}
	defer rows.Close()
	type stored struct {
		e     contract.HistoryEntry
		group string
	}
	var all []stored
	var scanErr error // the page stage ends once, with the first error of the scan
	for scanErr == nil && rows.Next() {
		var s stored
		var detail []byte
		if err := rows.Scan(&s.e.Seq, &s.e.At, &s.e.Kind, &s.e.Verb, &s.e.Outcome, &s.e.Section, &s.e.Subject, &s.e.Title, &s.e.Actor,
			&s.e.ProjectId, &s.e.TaskId, &s.e.SessionId, &s.e.HostId, &s.e.BotId, &s.e.ExperimentId, &s.group, &detail); err != nil {
			scanErr = err
			break
		}
		if len(detail) > 0 {
			if err := json.Unmarshal(detail, &s.e.Detail); err != nil {
				scanErr = err
				break
			}
		}
		if jsonGiven(s.e.Detail["agentConnectionId"]) {
			var tool string
			if json.Unmarshal(s.e.Detail["tool"], &tool) == nil && tool != "" {
				s.e.Title = "Outside agent · " + tool
				var d string
				if json.Unmarshal(s.e.Detail["detail"], &d) == nil && d != "" && strings.HasPrefix(tool, "youtrack_") {
					s.e.Title += " · " + d
				}
			}
		}
		s.e.FirstAt, s.e.N = s.e.At, 1
		all = append(all, s)
	}
	if scanErr == nil {
		scanErr = rows.Err()
	}
	donePage(scanErr)
	if scanErr != nil {
		return out, scanErr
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
			all[i-1].e.Verb == e.Verb && all[i-1].e.Outcome == e.Outcome {
			index = previous
			out.Entries[index].N++
			out.Entries[index].FirstAt = e.At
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
	if err := resolveHistoryBotActors(q, out.Entries); err != nil {
		return out, err
	}
	if err := resolveHistoryRunTitles(q, out.Entries); err != nil {
		return out, err
	}
	return out, nil
}

// statedNameChar: what a name that a client states keeps in a row, so it cannot pass for a stored actor ("bot:",
// "execution:") or hide the person.
var statedNameChar = regexp.MustCompile(`[^\p{L}\p{N} ._/-]`)

func statedName(name string) string {
	runes := []rune(strings.TrimSpace(statedNameChar.ReplaceAllString(name, "")))
	return strings.TrimSpace(string(runes[:min(len(runes), 24)]))
}

// outsideSession: who acted in an entry of an outside agent. A call states its own program and subagent; any other entry
// names only the session (hubFleetCall.session).
type outsideSession struct {
	connection, number, claim, subagent, email string
}

func outsideSessionOf(e contract.HistoryEntry) (s outsideSession, ok bool) {
	if jsonGiven(e.Detail["agentConnectionId"]) {
		for key, into := range map[string]*string{"agentConnectionId": &s.connection, "mcpSessionId": &s.number, "clientClaim": &s.claim, "subagent": &s.subagent} {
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

// name: the session as the rows show it: its stated title, else the program it says it is, the start of the number Fleet
// issued to it, and the person it works for. The person alone would read as that person's own act.
func (s outsideSession) name(q *Request, title string) string {
	program, _, _ := strings.Cut(s.claim, " ")
	name := firstString(title, statedName(program), "outside agent") + " session"
	if number := strings.TrimPrefix(s.number, "ms_"); number != "" {
		name += " " + number[:min(len(number), 4)]
	}
	if s.subagent != "" {
		name += " (" + s.subagent + ")"
	}
	if p := q.peopleSnapshot().person(s.email); p != nil && p.Name != "" {
		s.email = p.Name
	}
	return name + ", for " + s.email
}

func resolveHistoryRunTitles(q *Request, entries []contract.HistoryEntry) error {
	var seqs []int64
	for _, e := range entries {
		if e.Kind == "run" && (e.ExperimentId == nil && e.SessionId != nil ||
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

// resolveHistoryBotActors resolves actor names in the caller's scope. The stored identity remains available as a filter.
func resolveHistoryBotActors(q *Request, entries []contract.HistoryEntry) error {
	var botIDs, executionIDs, connections, titleTargets []string
	for _, e := range entries {
		actor := deref(e.Actor)
		if session, ok := outsideSessionOf(e); ok {
			connections = append(connections, session.connection)
			titleTargets = append(titleTargets, session.titleTarget())
		} else if id, ok := strings.CutPrefix(actor, "execution:"); ok {
			executionIDs = append(executionIDs, id)
		} else if id := historyBotActorID(e); id != "" {
			botIDs = append(botIDs, id)
		}
	}
	botNames, executionNames := map[string]string{}, map[string]string{}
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
		done(err)
		if err != nil {
			return err
		}
		for _, row := range rows {
			name := row.BotName
			if name == "" {
				if person := q.peopleSnapshot().person(row.DirectedBy); person != nil {
					name = person.Name
				}
			}
			executionNames[row.ID] = name
		}
	}
	outside, titles := map[string]db.HistoryOutsideSessionsRow{}, map[string]string{}
	if len(connections) > 0 {
		done := historyStage(q, "outside_sessions")
		// A project member sees who acted in it, as with the person's name before; the connection row itself is private.
		err := unscopedNoVal(q, func() error {
			rows, err := q.db().HistoryOutsideSessions(q.ctx(), connections)
			if err != nil {
				return err
			}
			for _, row := range rows {
				outside[row.ID] = row
			}
			stated, err := q.db().HistorySessionStated(q.ctx(), db.HistorySessionStatedParams{Targets: titleTargets, Field: "title"})
			for _, row := range stated {
				titles[row.Target] = row.Stated
			}
			return err
		})
		done(err)
		if err != nil {
			return err
		}
	}
	for i := range entries {
		e := &entries[i]
		if session, ok := outsideSessionOf(*e); ok {
			if known := outside[session.connection]; session.email == "" { // a call states its own
				session.claim, session.email = known.ClientClaim, known.PersonEmail
			}
			e.Actor = ptr(session.name(q, titles[session.titleTarget()]))
		} else if id, ok := strings.CutPrefix(deref(e.Actor), "execution:"); ok {
			name := executionNames[id]
			if name == "" {
				name = "Agent"
			}
			e.Actor = &name
		} else if id := historyBotActorID(*e); id != "" {
			name := botNames[id]
			if name == "" {
				name = "Bot"
			}
			e.Actor = &name
		}
	}
	return nil
}

// outsideActs: who acted in the given tasks and their questions, where an outside session did, by "<subject> <verb>" as
// History shows it. The rows themselves keep the person, whom authority checks compare. An approval card stores the
// asking connection itself: such stored values are named too, by the value.
func outsideActs(q *Request, taskIDs, questionIDs []string, stored ...*string) (map[string]string, error) {
	var keys []string
	var entries []contract.HistoryEntry
	add := func(key, actor string) {
		keys, entries = append(keys, key), append(entries, contract.HistoryEntry{Actor: &actor})
	}
	for _, s := range stored {
		if strings.HasPrefix(deref(s), outsideSessionPrefix) {
			add(*s, *s)
		}
	}
	if len(taskIDs)+len(questionIDs) > 0 {
		questions := make([]string, len(questionIDs))
		for i, id := range questionIDs {
			questions[i] = "question:" + id
		}
		rows, err := q.db().HistoryOutsideActs(q.ctx(), db.HistoryOutsideActsParams{TaskIds: taskIDs, Questions: questions})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			add(row.Subject+" "+row.Verb, row.Actor)
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	if err := resolveHistoryBotActors(q, entries); err != nil {
		return nil, err
	}
	names := map[string]string{}
	for i, key := range keys {
		names[key] = deref(entries[i].Actor)
	}
	return names, nil
}

// personOr: the outside session that did act for the person whom a row names, else the row's own value.
func personOr(stored *string, names map[string]string, act string) *string {
	name := names[deref(stored)]
	if strings.Contains(deref(stored), "@") {
		name = names[act]
	}
	if name == "" {
		return stored
	}
	return &name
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
	if e.Kind != "run" || jsonGiven(e.Detail["agentConnectionId"]) {
		return "", ""
	}
	if e.ExperimentId != nil {
		return "experiment", *e.ExperimentId
	}
	if string(e.Detail["executionKind"]) == `"host_job"` {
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
}

func (g *historyRuns) add(entry *contract.HistoryEntry, e contract.HistoryEntry) {
	if g.seen[e.Subject] {
		return
	}
	g.seen[e.Subject] = true
	entry.FirstAt = e.At
	switch e.Outcome {
	case "failed":
		g.failed++
	case "stopped":
		g.stopped++
	case "ok":
		g.finished++
	}
}

func (g *historyRuns) finish(e *contract.HistoryEntry) {
	e.N = int64(len(g.seen))
	switch {
	case g.failed > 0:
		e.Outcome, e.Verb = "failed", "failed"
	case g.stopped > 0:
		e.Outcome, e.Verb = "stopped", "stopped"
	}
	if g.trials {
		e.Verb = "trials"
		e.Detail = map[string]json.RawMessage{"trials": jsonBytes(e.N), "finished": jsonBytes(g.finished),
			"failed": jsonBytes(g.failed), "stopped": jsonBytes(g.stopped), "running": jsonBytes(0)}
	}
}
