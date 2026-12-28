package main

import (
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
)

// liveWaits adds the wait facts to Live's open rows with one read (TaskLiveWaits).
func liveWaits(q *Request, rows []contract.TaskRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].Id
	}
	found, err := q.db().TaskLiveWaits(q.ctx(), ids)
	if err != nil {
		return err
	}
	byTask := make(map[string]*contract.TaskWait, len(found))
	for _, r := range found {
		var question contract.TaskWait
		if err := lenientDecode(r.Question, &question); err != nil {
			return err
		}
		// Unlike the task card, Live names a predecessor only to somebody who can open its project.
		if r.DependencyProject == r.Project || r.DependencyProject != "" && mayAccessProjectID(q.person, r.DependencyProject) {
			question.DependencyCode = strPtr(r.Dependency)
		}
		if question.Facts != nil && question.Facts.Condition == "" {
			question.Facts = nil
		}
		if question.Facts != nil || question.AnsweredBy != nil || question.DependencyCode != nil {
			byTask[r.ID] = &question
		}
	}
	for i := range rows {
		rows[i].Wait = byTask[rows[i].Id]
	}
	return nil
}

// checkWaitFacts bounds what a run states about its wait to one Live line.
func checkWaitFacts(w *contract.WaitFacts) error {
	if strings.TrimSpace(w.Condition) == "" {
		return fail(400, "State the wait condition")
	}
	for _, f := range []struct {
		name, value string
		limit       int
	}{{"condition", w.Condition, 80}, {"observer", deref(w.Observer), 40}, {"nextActor", deref(w.NextActor), 40}, {"nextAction", deref(w.NextAction), 80}} {
		if utf8.RuneCountInString(f.value) > f.limit {
			return fail(400, "Shorten wait."+f.name)
		}
	}
	for _, at := range []*string{w.ReviewAt, w.ObserveUntil} {
		if at != nil {
			if _, err := time.Parse(time.RFC3339, *at); err != nil {
				return fail(400, "Use RFC 3339 for wait.reviewAt and wait.observeUntil")
			}
		}
	}
	return nil
}
