package main

// History (history_view, docs/designs/fleet-history.md): the activity entries fleet_activity() writes, read as one list
// for every scope. The global feed, a section's history and an object's history differ only in the request's filters.
// Repeated turns fold across the page. Other repeats fold when consecutive (OR-58).

import (
	"encoding/json"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("history_view", historyView)
}

const historyLimit, historyMaxLimit = 50, 200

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
		done := phase(q.ctx(), "scope_title")
		t, err := q.db().HistoryObjectTitle(q.ctx(), db.HistoryObjectTitleParams{TaskID: r.TaskId, SessionID: r.SessionId,
			ExperimentID: r.ExperimentId, BotID: r.BotId, HostID: r.HostId})
		done()
		if err != nil {
			return out, err
		}
		if t != "" {
			out.ScopeTitle = &t
		}
	}
	raw := limit*historyRaw + 1
	sql, args := sqlHistoryPage(r, before, raw)
	donePage := phase(q.ctx(), "page") // query and row scan
	rows, err := q.tx.Query(q.ctx(), sql, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	type stored struct {
		e     contract.HistoryEntry
		group string
	}
	var all []stored
	for rows.Next() {
		var s stored
		var detail []byte
		if err := rows.Scan(&s.e.Seq, &s.e.At, &s.e.Kind, &s.e.Verb, &s.e.Outcome, &s.e.Section, &s.e.Subject, &s.e.Title, &s.e.Actor,
			&s.e.ProjectId, &s.e.TaskId, &s.e.SessionId, &s.e.HostId, &s.e.BotId, &s.e.ExperimentId, &s.group, &detail); err != nil {
			return out, err
		}
		if len(detail) > 0 {
			if err := json.Unmarshal(detail, &s.e.Detail); err != nil {
				return out, err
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
	if err := rows.Err(); err != nil {
		return out, err
	}
	donePage()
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
	done := phase(q.ctx(), "bot_actors")
	err = resolveHistoryBotActors(q, out.Entries)
	done()
	if err != nil {
		return out, err
	}
	done = phase(q.ctx(), "run_titles")
	err = resolveHistoryRunTitles(q, out.Entries)
	done()
	if err != nil {
		return out, err
	}
	return out, nil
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
	rows, err := q.db().HistoryRunTitles(q.ctx(), seqs)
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
	var botIDs, executionIDs []string
	for _, e := range entries {
		actor := deref(e.Actor)
		if id, ok := strings.CutPrefix(actor, "execution:"); ok {
			executionIDs = append(executionIDs, id)
		} else if id := historyBotActorID(e); id != "" {
			botIDs = append(botIDs, id)
		}
	}
	botNames, executionNames := map[string]string{}, map[string]string{}
	if len(botIDs) > 0 {
		rows, err := q.db().HistoryBotNames(q.ctx(), botIDs)
		if err != nil {
			return err
		}
		for _, row := range rows {
			botNames[row.ID] = row.Name
		}
	}
	if len(executionIDs) > 0 {
		rows, err := q.db().HistoryExecutionActors(q.ctx(), executionIDs)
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
	for i := range entries {
		e := &entries[i]
		if id, ok := strings.CutPrefix(deref(e.Actor), "execution:"); ok {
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
