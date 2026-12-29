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
			var claim, session, tool string
			_ = json.Unmarshal(s.e.Detail["clientClaim"], &claim)
			_ = json.Unmarshal(s.e.Detail["mcpSessionId"], &session)
			s.e.Actor = ptr(outsideSessionName(q, claim, session, deref(s.e.Actor)))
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

// outsideProgramChar: what a client's own name keeps in a row, so it cannot pass for a stored actor ("bot:", "execution:").
var outsideProgramChar = regexp.MustCompile(`[^A-Za-z0-9._/-]`)

// outsideSessionName: an outside session as the rows show it: the program it says it is, the start of the number Fleet
// issued to it, and the person it works for. The person alone would read as that person's own act.
func outsideSessionName(q *Request, claim, session, email string) string {
	program, _, _ := strings.Cut(claim, " ")
	program = outsideProgramChar.ReplaceAllString(program, "")
	name := firstString(program[:min(len(program), 24)], "outside agent") + " session"
	if number := strings.TrimPrefix(session, "ms_"); number != "" {
		name += " " + number[:min(len(number), 4)]
	}
	if p := q.peopleSnapshot().person(email); p != nil && p.Name != "" {
		email = p.Name
	}
	return name + ", for " + email
}

// outsideConnection: the connection and the session number of a stored outside session (hubFleetCall.session), else empty.
func outsideConnection(actor string) (id, session string) {
	if name, ok := strings.CutPrefix(actor, outsideSessionPrefix); ok {
		id, session, _ = strings.Cut(name, "/")
	}
	return id, session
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
	var botIDs, executionIDs, connections []string
	for _, e := range entries {
		actor := deref(e.Actor)
		if id, ok := strings.CutPrefix(actor, "execution:"); ok {
			executionIDs = append(executionIDs, id)
		} else if id, _ := outsideConnection(actor); id != "" {
			connections = append(connections, id)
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
	outside := map[string]db.HistoryOutsideSessionsRow{}
	if len(connections) > 0 {
		done := historyStage(q, "outside_sessions")
		// A project member sees who acted in it, as with the person's name before; the connection row itself is private.
		rows, err := unscoped(q, func() ([]db.HistoryOutsideSessionsRow, error) {
			return q.db().HistoryOutsideSessions(q.ctx(), connections)
		})
		done(err)
		if err != nil {
			return err
		}
		for _, row := range rows {
			outside[row.ID] = row
		}
	}
	for i := range entries {
		e := &entries[i]
		if id, session := outsideConnection(deref(e.Actor)); id != "" {
			e.Actor = ptr(outsideSessionName(q, outside[id].ClientClaim, session, outside[id].PersonEmail))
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
