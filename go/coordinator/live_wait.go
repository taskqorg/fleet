package main

import (
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
)

type liveWaitRow struct {
	TaskID     string  `db:"task_id"`
	Facts      []byte  `db:"facts"`
	AnsweredBy *string `db:"answered_by"`
	Dependency *string `db:"dependency"`
}

// sqlLiveWaits: per task, its latest open blocking question (an older one's facts are outdated) and one predecessor
// that still gates it. It reads in the caller's scope, so a question or predecessor they cannot read is absent.
const sqlLiveWaits = `SELECT t.id AS task_id, q.facts, q.answered_by, dep.code AS dependency
FROM task t
LEFT JOIN LATERAL (SELECT oq.data->'wait' AS facts,
   CASE WHEN oq.addressed_to LIKE 'bot:%' THEN 'bot' WHEN oq.class='coordinator' THEN 'coordinator' END AS answered_by
  FROM question oq WHERE oq.task_id=t.id AND oq.state='open' AND oq.tombstoned_at IS NULL
   AND question_blocks_work(oq.holds_work, oq.id, oq.task_id, oq.data)
  ORDER BY oq.seq DESC LIMIT 1) q ON true
LEFT JOIN LATERAL (SELECT b.code FROM task_dependency d JOIN task b ON b.id=d.depends_on_task_id
  WHERE d.task_id=t.id AND d.kind='blocks' AND NOT task_result_ready(b.id) ORDER BY d.depends_on_task_id LIMIT 1) dep ON true
WHERE t.id = ANY($1) AND (q.facts IS NOT NULL OR q.answered_by IS NOT NULL OR dep.code IS NOT NULL)`

// liveWaits adds the wait facts to Live's open rows with one read.
func liveWaits(q *Request, rows []contract.TaskRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].Id
	}
	found, err := typedRows[liveWaitRow](q, sqlLiveWaits, []any{ids})
	if err != nil {
		return err
	}
	byTask := make(map[string]*contract.TaskWait, len(found))
	for _, r := range found {
		wait := &contract.TaskWait{DependencyCode: r.Dependency}
		if r.AnsweredBy != nil {
			wait.AnsweredBy = ptr(contract.TaskWaitAnsweredBy(*r.AnsweredBy))
		}
		var facts contract.WaitFacts
		if lenientDecode(r.Facts, &facts) == nil && facts.Condition != "" {
			wait.Facts = &facts
		}
		byTask[r.TaskID] = wait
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
