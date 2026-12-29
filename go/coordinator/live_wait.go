package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() { op("task_wait_set", taskWaitSet) }

// statedWait is a run's statement of what its task waits for, kept in that run's data (taskWait). TaskLiveWaits
// decides how long it holds: with a questionId while that question is open, else until the task's next primary run.
type statedWait struct {
	Facts      *contract.WaitFacts `json:"facts,omitempty"`
	QuestionId string              `json:"questionId,omitempty"`
	At         int64               `json:"at"`
	Applied    map[string]string   `json:"applied"` // requestId -> what it stated: a late repeat undoes nothing
}

// stateTaskWait records one statement of the run: a repeated requestId changes nothing, a new one replaces the facts.
func stateTaskWait(q *Request, executionID, requestID, questionID string, facts *contract.WaitFacts) error {
	e, err := getExecution(q, executionID)
	if err != nil {
		return err
	}
	var w statedWait
	if raw := e.rest["taskWait"]; raw != nil {
		if err := json.Unmarshal(raw, &w); err != nil {
			return err
		}
	}
	stated := string(jsonBytes(statedWait{Facts: facts, QuestionId: questionID}))
	if old, ok := w.Applied[requestID]; ok {
		if old != stated {
			return fail(409, "Wait identity conflict: use a new requestId for new facts")
		}
		return nil
	}
	if w.Applied == nil {
		w.Applied = map[string]string{}
	}
	w.Applied[requestID] = stated
	w.Facts, w.QuestionId, w.At = facts, questionID, nowMs()
	// One key, not the whole record: a statement about the wait moves nothing else, also of a run that has ended.
	return q.db().TaskWaitSet(q.ctx(), db.TaskWaitSetParams{Wait: jsonBytes(w), ExecutionID: executionID})
}

// taskWaitSet states or ends a wait that has no question of its own, for the asking run's own task.
func taskWaitSet(q *Request, r *contract.TaskWaitSetRequest) (contract.TaskWaitSetReply, error) {
	var none contract.TaskWaitSetReply
	eid := r.ExecutionId
	if eid == "" || q.agent != "execution:"+eid {
		return none, fail(403, "A task wait requires the task's own execution")
	}
	if r.RequestId == "" {
		return none, fail(400, "Expected requestId")
	}
	if r.Wait != nil {
		if err := checkWaitFacts(r.Wait); err != nil {
			return none, err
		}
	}
	if err := lockExecutionTask(q, eid); err != nil {
		return none, err
	}
	link, err := q.db().TaskExecutionLink(q.ctx(), eid)
	if err != nil {
		return none, err
	}
	taskID := deref(link.TaskID)
	if taskID == "" {
		return none, fail(400, "A task wait requires a task-bound execution")
	}
	task, err := taskLoad(q, taskID)
	if err != nil {
		return none, err
	}
	if !openTask[string(task.State)] {
		return none, fail(409, "Task is closed")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if latest.ID != eid {
		return none, fail(409, "Only the task's latest worker run states its wait")
	}
	if err := stateTaskWait(q, eid, r.RequestId, "", r.Wait); err != nil {
		return none, err
	}
	return contract.TaskWaitSetReply{TaskId: taskID, Wait: r.Wait}, nil
}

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
